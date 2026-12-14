package debrid

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// DeleteTorrent removes a torrent from Torbox.
func (c *TorboxClient) DeleteTorrent(ctx context.Context, torrentID string) error {
	if c.apiKey == "" {
		return fmt.Errorf("torbox API key not configured")
	}

	trimmedID := strings.TrimSpace(torrentID)
	if trimmedID == "" {
		return fmt.Errorf("torrent ID is required")
	}

	id, err := strconv.Atoi(trimmedID)
	if err != nil {
		return fmt.Errorf("invalid torrent ID: %w", err)
	}

	endpoint := fmt.Sprintf("%s/torrents/controltorrent", c.baseURL)

	payload := map[string]interface{}{
		"torrent_id": id,
		"operation":  "delete",
	}

	jsonBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal delete request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(jsonBody)))
	if err != nil {
		return fmt.Errorf("build delete torrent request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := c.doRequest(req)
	if err != nil {
		return fmt.Errorf("delete torrent request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("torbox authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response body: %w", err)
	}

	var result torboxResponse[interface{}]
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("decode delete response: %w", err)
	}

	if !result.Success {
		return fmt.Errorf("delete torrent failed: %s (error: %s)", result.Detail, result.Error)
	}

	log.Printf("[torbox] torrent %s deleted", torrentID)
	return nil
}

// UnrestrictLink converts a Torbox link reference to an actual download URL.
// For Torbox, the "link" is in format "torrent_id:file_id" and we call requestdl.
func (c *TorboxClient) UnrestrictLink(ctx context.Context, link string) (*UnrestrictResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("torbox API key not configured")
	}

	trimmedLink := strings.TrimSpace(link)
	if trimmedLink == "" {
		return nil, fmt.Errorf("link is required")
	}

	// Parse torrent_id:file_id format
	parts := strings.SplitN(trimmedLink, ":", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid link format, expected torrent_id:file_id, got: %s", link)
	}

	torrentID := parts[0]
	fileID := parts[1]

	// Build requestdl URL
	endpoint := fmt.Sprintf("%s/torrents/requestdl?token=%s&torrent_id=%s&file_id=%s",
		c.baseURL, url.QueryEscape(c.apiKey), torrentID, fileID)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build requestdl request: %w", err)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, fmt.Errorf("requestdl request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("torbox authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	// Try parsing as object response first
	var result torboxResponse[interface{}]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode requestdl response: %w", err)
	}

	if !result.Success {
		return nil, fmt.Errorf("requestdl failed: %s (error: %s)", result.Detail, result.Error)
	}

	// The data field can be a string (the URL directly) or an object with "link" field
	var downloadURL string
	switch data := result.Data.(type) {
	case string:
		downloadURL = data
	case map[string]interface{}:
		if link, ok := data["link"].(string); ok {
			downloadURL = link
		}
	}

	if downloadURL == "" {
		return nil, fmt.Errorf("no download URL returned from Torbox")
	}

	log.Printf("[torbox] unrestricted link for torrent %s file %s: %s", torrentID, fileID, safeURLForLog(downloadURL))

	return &UnrestrictResult{
		ID:          fmt.Sprintf("%s:%s", torrentID, fileID),
		DownloadURL: downloadURL,
	}, nil
}

// listTorrents returns all torrents in the user's Torbox account.
func (c *TorboxClient) listTorrents(ctx context.Context) ([]torboxTorrent, error) {
	endpoint := fmt.Sprintf("%s/torrents/mylist", c.baseURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build list torrents request: %w", err)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, fmt.Errorf("list torrents request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	var result torboxResponse[[]torboxTorrent]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode list torrents response: %w", err)
	}

	if !result.Success {
		return nil, fmt.Errorf("list torrents failed: %s", result.Detail)
	}

	return result.Data, nil
}

// clearDownloadingTorrents deletes all non-cached torrents (downloading, queued, etc.)
// to free up slots when hitting the active download limit.
func (c *TorboxClient) clearDownloadingTorrents(ctx context.Context) (int, error) {
	torrents, err := c.listTorrents(ctx)
	if err != nil {
		return 0, fmt.Errorf("list torrents: %w", err)
	}

	cleared := 0
	for _, t := range torrents {
		// Skip cached/completed torrents - only delete actively downloading ones
		state := strings.ToLower(t.DownloadState)
		if state == "cached" || state == "completed" {
			continue
		}

		log.Printf("[torbox] clearing downloading torrent: id=%d name=%s state=%s", t.ID, t.Name, t.DownloadState)
		if err := c.DeleteTorrent(ctx, strconv.Itoa(t.ID)); err != nil {
			log.Printf("[torbox] failed to delete torrent %d: %v", t.ID, err)
			continue
		}
		cleared++
	}

	log.Printf("[torbox] cleared %d downloading torrents", cleared)
	return cleared, nil
}

// CheckInstantAvailability checks if a torrent hash is cached on Torbox.
func (c *TorboxClient) CheckInstantAvailability(ctx context.Context, infoHash string) (bool, error) {
	results, err := c.CheckInstantAvailabilityBulk(ctx, []string{infoHash})
	if err != nil {
		return false, err
	}
	return results[strings.ToLower(strings.TrimSpace(infoHash))], nil
}

// CheckInstantAvailabilityBulk checks if torrent hashes are cached on Torbox.
func (c *TorboxClient) CheckInstantAvailabilityBulk(ctx context.Context, infoHashes []string) (map[string]bool, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("torbox API key not configured")
	}

	normalizedHashes := make([]string, 0, len(infoHashes))
	seen := make(map[string]bool, len(infoHashes))
	for _, infoHash := range infoHashes {
		normalizedHash := strings.ToLower(strings.TrimSpace(infoHash))
		if normalizedHash == "" || seen[normalizedHash] {
			continue
		}
		seen[normalizedHash] = true
		normalizedHashes = append(normalizedHashes, normalizedHash)
	}
	if len(normalizedHashes) == 0 {
		return map[string]bool{}, fmt.Errorf("info hash is required")
	}

	results := make(map[string]bool, len(normalizedHashes))
	for start := 0; start < len(normalizedHashes); start += torboxCheckCachedBatchSize {
		end := start + torboxCheckCachedBatchSize
		if end > len(normalizedHashes) {
			end = len(normalizedHashes)
		}
		batch, err := c.checkCachedBatch(ctx, normalizedHashes[start:end])
		if err != nil {
			return nil, err
		}
		for hash, cached := range batch {
			results[hash] = cached
		}
	}
	return results, nil
}

// torboxCheckCachedBatchSize keeps each checkcached GET well under Torbox's
// URL limit: requests over ~8 KB (around 200 hashes) are rejected with an HTML
// 414, which used to fail the whole quick check for large searches.
const torboxCheckCachedBatchSize = 100

func (c *TorboxClient) checkCachedBatch(ctx context.Context, normalizedHashes []string) (map[string]bool, error) {
	values := url.Values{}
	values.Set("hash", strings.Join(normalizedHashes, ","))
	values.Set("list_files", "true")
	endpoint := fmt.Sprintf("%s/torrents/checkcached?%s", c.baseURL, values.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build check cached request: %w", err)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, fmt.Errorf("check cached request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("torbox authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest && !json.Valid(body) {
		return nil, fmt.Errorf("check cached request failed: HTTP %d for %d hashes", resp.StatusCode, len(normalizedHashes))
	}

	cachedHashes, detail, err := parseTorboxCheckCachedResponse(body)
	if err != nil {
		return nil, err
	}

	if detail != "" {
		// Not an error, just not cached
		log.Printf("[torbox] instant availability check failed: %s", detail)
		return map[string]bool{}, nil
	}

	results := make(map[string]bool, len(normalizedHashes))
	for _, normalizedHash := range normalizedHashes {
		if cachedHashes[normalizedHash] {
			log.Printf("[torbox] instant availability: hash %s is CACHED", normalizedHash)
			results[normalizedHash] = true
		} else {
			log.Printf("[torbox] instant availability: hash %s not cached", normalizedHash)
			results[normalizedHash] = false
		}
	}
	return results, nil
}

func parseTorboxCheckCachedResponse(body []byte) (map[string]bool, string, error) {
	var result torboxResponse[json.RawMessage]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, "", fmt.Errorf("decode check cached response: %w", err)
	}

	if !result.Success {
		return map[string]bool{}, result.Detail, nil
	}

	cachedHashes := make(map[string]bool)
	if len(result.Data) == 0 || string(result.Data) == "null" {
		return cachedHashes, "", nil
	}

	var keyed map[string]torboxCachedItem
	if err := json.Unmarshal(result.Data, &keyed); err == nil {
		for key, item := range keyed {
			hash := strings.ToLower(strings.TrimSpace(item.Hash))
			if hash == "" {
				hash = strings.ToLower(strings.TrimSpace(key))
			}
			if hash != "" {
				cachedHashes[hash] = true
			}
		}
		return cachedHashes, "", nil
	}

	var listed []torboxCachedItem
	if err := json.Unmarshal(result.Data, &listed); err == nil {
		for _, item := range listed {
			hash := strings.ToLower(strings.TrimSpace(item.Hash))
			if hash != "" {
				cachedHashes[hash] = true
			}
		}
		return cachedHashes, "", nil
	}

	var generic map[string]interface{}
	if err := json.Unmarshal(result.Data, &generic); err == nil {
		for key := range generic {
			hash := strings.ToLower(strings.TrimSpace(key))
			if hash != "" {
				cachedHashes[hash] = true
			}
		}
		return cachedHashes, "", nil
	}

	return nil, "", fmt.Errorf("decode check cached data: unsupported response shape")
}

// useHTTPTransport installs rt (the provider's proxy) for all API calls.
func (c *TorboxClient) useHTTPTransport(rt http.RoundTripper) {
	c.httpClient = newProviderAPIClient(rt, "TorBox")
}
