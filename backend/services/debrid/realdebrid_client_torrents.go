package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// shouldRetryError determines if an HTTP response should be retried.
// Returns (shouldRetry, reason) where reason describes why we're retrying.
func (c *RealDebridClient) shouldRetryError(resp *http.Response) (bool, string) {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true, "rate limited (429)"

	case http.StatusServiceUnavailable:
		// For 503, we need to check if it's a transient error
		// Read a copy of the body to check the error type
		bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 512))
		if err != nil {
			return false, ""
		}
		// Restore the body for the caller
		resp.Body = &replayBody{
			Reader: io.MultiReader(strings.NewReader(string(bodyBytes)), resp.Body),
			closer: resp.Body,
		}

		// Check if this is a "hoster_unavailable" error (error_code 19)
		var errorResp ErrorResponse
		if err := json.Unmarshal(bodyBytes, &errorResp); err == nil {
			if errorResp.Error == "hoster_unavailable" || errorResp.ErrorCode == 19 {
				return true, "hoster unavailable (503)"
			}
		}

		return false, ""

	default:
		return false, ""
	}
}

// calculateRetryDelay calculates the delay before the next retry attempt.
func (c *RealDebridClient) calculateRetryDelay(resp *http.Response, attempt int) time.Duration {
	// Check for Retry-After header (mainly for 429)
	retryAfter := resp.Header.Get("Retry-After")
	if retryAfter != "" {
		// Try to parse as seconds
		if seconds, parseErr := strconv.Atoi(retryAfter); parseErr == nil {
			delay := time.Duration(seconds) * time.Second
			// Cap at 30 seconds for Retry-After
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			return delay
		}
	}

	// Use exponential backoff: 1s, 2s, 4s, 8s, 16s
	delay := time.Duration(1<<uint(attempt)) * time.Second

	// Cap the delay at 30 seconds
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}

	return delay
}

// CheckInstantAvailability always reports ErrInstantAvailabilityUnsupported:
// Real-Debrid disabled /torrents/instantAvailability (403 disabled_endpoint,
// error_code 37), and each refused call still cost ~3.5s.
func (c *RealDebridClient) CheckInstantAvailability(context.Context, string) (bool, error) {
	return false, fmt.Errorf("real-debrid: %w", ErrInstantAvailabilityUnsupported)
}

// addMagnetResponse represents the raw Real-Debrid API response when adding a magnet link.
type addMagnetResponse struct {
	ID  string `json:"id"`
	URI string `json:"uri"`
}

// AddMagnet adds a magnet link to Real-Debrid and returns the torrent ID.
func (c *RealDebridClient) AddMagnet(ctx context.Context, magnetURL string) (*AddMagnetResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("real-debrid API key not configured")
	}

	trimmedMagnet := strings.TrimSpace(magnetURL)
	if trimmedMagnet == "" {
		return nil, fmt.Errorf("magnet URL is required")
	}

	endpoint := fmt.Sprintf("%s/torrents/addMagnet", c.baseURL)

	formData := url.Values{}
	formData.Set("magnet", trimmedMagnet)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formData.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build add magnet request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.doWithRetry(req, 3)
	if err != nil {
		return nil, fmt.Errorf("add magnet request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("real-debrid authentication failed: invalid API key")
	}

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("add magnet failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var result addMagnetResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode add magnet response: %w", err)
	}

	return &AddMagnetResult{
		ID:  result.ID,
		URI: result.URI,
	}, nil
}

// AddTorrentFile uploads a .torrent file to Real-Debrid and returns the torrent ID.
// Real-Debrid expects the raw torrent file binary data sent directly in the request body.
func (c *RealDebridClient) AddTorrentFile(ctx context.Context, torrentData []byte, filename string) (*AddMagnetResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("real-debrid API key not configured")
	}

	if len(torrentData) == 0 {
		return nil, fmt.Errorf("torrent data is empty")
	}

	endpoint := fmt.Sprintf("%s/torrents/addTorrent", c.baseURL)

	// Real-Debrid expects raw binary data, not multipart form
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(torrentData))
	if err != nil {
		return nil, fmt.Errorf("build add torrent request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := c.doWithRetry(req, 3)
	if err != nil {
		return nil, fmt.Errorf("add torrent request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("real-debrid authentication failed: invalid API key")
	}

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("add torrent failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var result addMagnetResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode add torrent response: %w", err)
	}

	log.Printf("[realdebrid] torrent file uploaded: id=%s", result.ID)

	return &AddMagnetResult{
		ID:  result.ID,
		URI: result.URI,
	}, nil
}

// TorrentInfo represents detailed information about a torrent.
type TorrentInfo struct {
	ID       string   `json:"id"`
	Filename string   `json:"filename"`
	Hash     string   `json:"hash"`
	Bytes    int64    `json:"bytes"`
	Status   string   `json:"status"` // e.g., "downloaded", "downloading", "queued", "error"
	Added    string   `json:"added"`
	Files    []File   `json:"files,omitempty"`
	Links    []string `json:"links,omitempty"`
	Ended    string   `json:"ended,omitempty"`
}

// File represents a file within a torrent.
type File struct {
	ID       int    `json:"id"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Selected int    `json:"selected"` // 0 = not selected, 1 = selected
}

// GetTorrentInfo retrieves detailed information about a torrent by ID.
func (c *RealDebridClient) GetTorrentInfo(ctx context.Context, torrentID string) (*TorrentInfo, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("real-debrid API key not configured")
	}

	trimmedID := strings.TrimSpace(torrentID)
	if trimmedID == "" {
		return nil, fmt.Errorf("torrent ID is required")
	}

	endpoint := fmt.Sprintf("%s/torrents/info/%s", c.baseURL, trimmedID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build torrent info request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))

	resp, err := c.doWithRetry(req, 3)
	if err != nil {
		return nil, fmt.Errorf("torrent info request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("real-debrid authentication failed: invalid API key")
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("torrent info failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var info TorrentInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("decode torrent info response: %w", err)
	}

	return &info, nil
}

// DeleteTorrent removes a torrent from Real-Debrid.
func (c *RealDebridClient) DeleteTorrent(ctx context.Context, torrentID string) error {
	if c.apiKey == "" {
		return fmt.Errorf("real-debrid API key not configured")
	}

	trimmedID := strings.TrimSpace(torrentID)
	if trimmedID == "" {
		return fmt.Errorf("torrent ID is required")
	}

	endpoint := fmt.Sprintf("%s/torrents/delete/%s", c.baseURL, trimmedID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build delete torrent request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))

	resp, err := c.doWithRetry(req, 3)
	if err != nil {
		return fmt.Errorf("delete torrent request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("real-debrid authentication failed: invalid API key")
	}

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("delete torrent failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return nil
}

// unrestrictLinkResponse represents the raw Real-Debrid API response from unrestricting a link.
type unrestrictLinkResponse struct {
	ID       string `json:"id"`
	Filename string `json:"filename"`
	MimeType string `json:"mimeType"`
	Filesize int64  `json:"filesize"`
	Link     string `json:"link"` // This is the actual direct download URL
	Host     string `json:"host"`
	HostIcon string `json:"host_icon"`
	Chunks   int    `json:"chunks"`
	Download string `json:"download"` // Alternative download URL
}

// UnrestrictLink converts a Real-Debrid restricted link to an actual download URL.
// This is required for /d/ links returned from torrent info.
func (c *RealDebridClient) UnrestrictLink(ctx context.Context, link string) (*UnrestrictResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("real-debrid API key not configured")
	}

	trimmedLink := strings.TrimSpace(link)
	if trimmedLink == "" {
		return nil, fmt.Errorf("link is required")
	}

	endpoint := fmt.Sprintf("%s/unrestrict/link", c.baseURL)

	formData := url.Values{}
	formData.Set("link", trimmedLink)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formData.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build unrestrict request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.doWithRetry(req, 3)
	if err != nil {
		return nil, fmt.Errorf("unrestrict request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("real-debrid authentication failed: invalid API key")
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		bodyText := strings.TrimSpace(string(body))
		providerErr := &ProviderError{
			Provider:   c.Name(),
			Operation:  "unrestrict",
			StatusCode: resp.StatusCode,
			Body:       bodyText,
		}
		var apiErr ErrorResponse
		if err := json.Unmarshal(body, &apiErr); err == nil {
			providerErr.Message = apiErr.Error
			providerErr.Code = apiErr.ErrorCode
		}
		return nil, providerErr
	}

	var result unrestrictLinkResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode unrestrict response: %w", err)
	}

	// Use Download URL if available, otherwise fall back to Link
	downloadURL := result.Download
	if downloadURL == "" {
		downloadURL = result.Link
	}

	return &UnrestrictResult{
		ID:          result.ID,
		Filename:    result.Filename,
		MimeType:    result.MimeType,
		Filesize:    result.Filesize,
		DownloadURL: downloadURL,
	}, nil
}

// SelectFiles selects files in a torrent for download.
// Pass "all" to select all files, or a comma-separated list of file IDs.
func (c *RealDebridClient) SelectFiles(ctx context.Context, torrentID string, files string) error {
	if c.apiKey == "" {
		return fmt.Errorf("real-debrid API key not configured")
	}

	trimmedID := strings.TrimSpace(torrentID)
	if trimmedID == "" {
		return fmt.Errorf("torrent ID is required")
	}

	if files == "" {
		files = "all"
	}

	endpoint := fmt.Sprintf("%s/torrents/selectFiles/%s", c.baseURL, trimmedID)

	formData := url.Values{}
	formData.Set("files", files)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formData.Encode()))
	if err != nil {
		return fmt.Errorf("build select files request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.doWithRetry(req, 3)
	if err != nil {
		return fmt.Errorf("select files request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("real-debrid authentication failed: invalid API key")
	}

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("select files failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return nil
}

// useHTTPTransport installs rt (the provider's proxy) for all API calls.
func (c *RealDebridClient) useHTTPTransport(rt http.RoundTripper) {
	c.httpClient = newProviderAPIClient(rt, "Real-Debrid")
}

// FindTorrentIDByHash returns the newest torrent with infoHash that was added
// at or after addedAfter, or "" when none is found. Only the most recent page
// of torrents is checked: callers look for something added seconds ago.
func (c *RealDebridClient) FindTorrentIDByHash(ctx context.Context, infoHash string, addedAfter time.Time) (string, error) {
	if c.apiKey == "" {
		return "", fmt.Errorf("real-debrid API key not configured")
	}
	hash := strings.ToLower(strings.TrimSpace(infoHash))
	if hash == "" {
		return "", nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/torrents?limit=50", nil)
	if err != nil {
		return "", fmt.Errorf("build torrents list request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))
	resp, err := c.doWithRetry(req, 1)
	if err != nil {
		return "", fmt.Errorf("torrents list request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("torrents list failed with status %d", resp.StatusCode)
	}
	var torrents []TorrentInfo
	if err := json.NewDecoder(resp.Body).Decode(&torrents); err != nil {
		return "", fmt.Errorf("decode torrents list: %w", err)
	}
	for _, t := range torrents {
		if strings.ToLower(t.Hash) != hash {
			continue
		}
		added, err := time.Parse(time.RFC3339, t.Added)
		if err != nil || added.Before(addedAfter) {
			continue
		}
		return t.ID, nil
	}
	return "", nil
}
