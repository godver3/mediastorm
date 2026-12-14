package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

func requestHeaderValue(headers map[string]string, name string) string {
	for key, value := range headers {
		if strings.EqualFold(strings.TrimSpace(key), name) && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func parseOptionalStremioStreamIndex(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return -1
	}
	index, err := strconv.Atoi(raw)
	if err != nil || index < 0 {
		return -1
	}
	return index
}

// fetchStremioChannels returns the channel list for a Stremio addon, building
// channels from every catalog the addon advertises. Results are cached in
// memory for stremioChannelsTTL.
func (h *LiveHandler) fetchStremioChannels(ctx context.Context, manifestURL, proxyURL string) ([]LiveChannel, error) {
	manifestURL = strings.TrimSpace(manifestURL)
	if manifestURL == "" {
		return nil, fmt.Errorf("stremio: empty manifest url")
	}
	if _, err := h.parseRemoteURL(ctx, manifestURL); err != nil {
		return nil, fmt.Errorf("stremio: manifest URL is not allowed")
	}

	cacheKey := manifestURL + "|" + strings.TrimSpace(proxyURL)
	h.stremioMu.Lock()
	if entry, ok := h.stremioCache[cacheKey]; ok {
		age := time.Since(entry.fetched)
		if age < stremioChannelsTTL {
			h.stremioMu.Unlock()
			return entry.channels, nil
		}
		if age < stremioChannelsMaxStale {
			if !entry.refreshing {
				entry.refreshing = true
				h.stremioCache[cacheKey] = entry
				go h.refreshStremioChannels(cacheKey, manifestURL, proxyURL)
			}
			h.stremioMu.Unlock()
			return entry.channels, nil
		}
	}
	h.stremioMu.Unlock()
	return h.loadStremioChannels(ctx, cacheKey, manifestURL, proxyURL)
}

// refreshStremioChannels replaces a stale list in the background. A failure
// keeps the stale list and lets the next request try again.
func (h *LiveHandler) refreshStremioChannels(cacheKey, manifestURL, proxyURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), stremioRefreshTimeout)
	defer cancel()
	started := time.Now()
	channels, err := h.loadStremioChannels(ctx, cacheKey, manifestURL, proxyURL)
	if err != nil {
		h.stremioMu.Lock()
		if entry, ok := h.stremioCache[cacheKey]; ok {
			entry.refreshing = false
			h.stremioCache[cacheKey] = entry
		}
		h.stremioMu.Unlock()
		log.Printf("[live][stremio] background refresh failed after %s, keeping the stale list: %v", time.Since(started).Round(time.Millisecond), err)
		return
	}
	log.Printf("[live][stremio] background refresh: %d channels in %s", len(channels), time.Since(started).Round(time.Millisecond))
}

// loadStremioChannels fetches the manifest and its catalogs (several at once)
// and caches the merged list.
func (h *LiveHandler) loadStremioChannels(ctx context.Context, cacheKey, manifestURL, proxyURL string) ([]LiveChannel, error) {
	baseURL := normalizeStremioBaseURL(manifestURL)
	client := h.discoveryClientWide(h.livePlaylistScanHTTPClient(proxyURL), proxyURL, stremioChannelsTTL, stremioCatalogHostSlots)

	manifest, err := fetchStremioManifest(ctx, client, baseURL)
	if err != nil {
		return nil, err
	}

	// Catalogs are fetched concurrently and merged in manifest order, so the
	// channel order and which duplicate wins match a sequential fetch. The
	// discovery transport paces them (stremioCatalogHostSlots per host).
	results := make([][]stremioMeta, len(manifest.Catalogs))
	errs := make([]error, len(manifest.Catalogs))
	var wg sync.WaitGroup
	for i, catalog := range manifest.Catalogs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			metas, err := fetchStremioCatalog(ctx, client, baseURL, catalog)
			if err != nil {
				// A single failing catalog shouldn't sink the whole source.
				log.Printf("[live][stremio] catalog %q (%s) failed: %v", catalog.ID, catalog.Type, err)
				errs[i] = err
				return
			}
			results[i] = metas
		}()
	}
	wg.Wait()

	var allMetas []stremioMeta
	for _, metas := range results {
		allMetas = append(allMetas, metas...)
	}
	h.recordStremioEvents(client, baseURL, allMetas)

	var channels []LiveChannel
	seen := make(map[string]bool)
	for i, catalog := range manifest.Catalogs {
		for _, meta := range results[i] {
			id := strings.TrimSpace(meta.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			group := strings.TrimSpace(catalog.Name)
			if len(meta.Genres) > 0 && strings.TrimSpace(meta.Genres[0]) != "" {
				group = strings.TrimSpace(meta.Genres[0])
			}
			channels = append(channels, LiveChannel{
				SportsMetadata: strings.TrimSpace(meta.Description),
				ID:             id,
				Name:           strings.TrimSpace(meta.Name),
				URL:            stremioStreamResourceURL(baseURL, catalog.Type, id),
				Logo:           strings.TrimSpace(meta.Poster),
				Group:          group,
				TvgID:          id,
			})
		}
	}

	// Every catalog failing is a failed load, not an empty source: report it
	// and keep it out of the cache so the next request tries again.
	if len(channels) == 0 {
		if err := errors.Join(errs...); err != nil {
			return nil, fmt.Errorf("stremio: every catalog failed: %w", err)
		}
	}

	h.stremioMu.Lock()
	h.stremioCache[cacheKey] = stremioChannelsCacheEntry{channels: channels, fetched: time.Now()}
	h.stremioMu.Unlock()

	return channels, nil
}

func fetchStremioManifest(ctx context.Context, client *http.Client, baseURL string) (*stremioManifest, error) {
	var manifest stremioManifest
	if err := getStremioJSON(ctx, client, baseURL+"/manifest.json", &manifest); err != nil {
		return nil, fmt.Errorf("stremio: fetch manifest: %w", err)
	}
	if len(manifest.Catalogs) == 0 {
		return nil, fmt.Errorf("stremio: manifest has no catalogs")
	}
	return &manifest, nil
}

// stremioCatalogFilters builds browse requests for required enumerated filters.
// An advertised All option covers the catalog; otherwise visit each option.
func stremioCatalogFilters(catalog stremioCatalogDef) ([]url.Values, error) {
	filters := []url.Values{{}}
	for _, extra := range catalog.Extra {
		if !extra.IsRequired || extra.Name == "skip" {
			continue
		}
		options := extra.Options
		if len(options) == 0 {
			return nil, fmt.Errorf("stremio: catalog %q requires %q without browse options", catalog.ID, extra.Name)
		}
		for _, option := range options {
			if strings.EqualFold(option, "all") {
				options = []string{option}
				break
			}
		}
		if len(options) > 32/len(filters) {
			return nil, fmt.Errorf("stremio: catalog %q has too many required filter combinations", catalog.ID)
		}
		var next []url.Values
		for _, filter := range filters {
			for _, option := range options {
				values := url.Values{}
				for key, value := range filter {
					values[key] = append([]string(nil), value...)
				}
				values.Set(extra.Name, option)
				next = append(next, values)
			}
		}
		filters = next
	}
	return filters, nil
}

func fetchStremioCatalog(ctx context.Context, client *http.Client, baseURL string, catalog stremioCatalogDef) ([]stremioMeta, error) {
	filters, err := stremioCatalogFilters(catalog)
	if err != nil {
		return nil, err
	}
	supportsSkip := false
	for _, extra := range catalog.Extra {
		if strings.EqualFold(strings.TrimSpace(extra.Name), "skip") {
			supportsSkip = true
		}
	}
	var all []stremioMeta
	seen := make(map[string]bool)
	var firstErr error
	succeeded := false
	for _, filter := range filters {
		offset := 0
		pageSeen := make(map[string]bool)
		for page := 0; page < stremioMaxCatalogPages; page++ {
			endpoint := fmt.Sprintf("%s/catalog/%s/%s", baseURL, url.PathEscape(catalog.Type), url.PathEscape(catalog.ID))
			if page > 0 {
				filter.Set("skip", strconv.Itoa(offset))
			}
			if len(filter) > 0 {
				endpoint += "/" + strings.ReplaceAll(filter.Encode(), "+", "%20")
			}
			var resp stremioCatalogResponse
			if err := getStremioJSON(ctx, client, endpoint+".json", &resp); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				break // Preserve other filters and already loaded pages.
			}
			succeeded = true
			newItems := 0
			for _, meta := range resp.Metas {
				key := meta.Type + "\x00" + meta.ID
				if strings.TrimSpace(meta.ID) == "" {
					continue
				}
				if !pageSeen[key] {
					pageSeen[key] = true
					newItems++
				}
				if !seen[key] {
					seen[key] = true
					all = append(all, meta)
				}
			}
			// Page sizes vary between addons. Advance by the actual number returned,
			// and stop on empty/repeated pages if an addon ignores skip.
			offset += len(resp.Metas)
			if !supportsSkip || newItems == 0 {
				break
			}
		}
	}
	if !succeeded {
		return nil, firstErr
	}
	return all, nil
}

// resolveStremioStream fetches a stream resource and returns a playable stream.
// selectedIndex < 0 means highest reported quality; explicit indexes are preserved.
func (h *LiveHandler) resolveStremioStream(ctx context.Context, streamResourceURL, proxyURL string, selectedIndex int) (resolvedStremioStream, error) {
	if _, err := h.parseRemoteURL(ctx, streamResourceURL); err != nil {
		return resolvedStremioStream{}, fmt.Errorf("stremio: stream URL is not allowed")
	}
	client := h.liveStreamHTTPClient(proxyURL)
	var resp stremioStreamResponse
	if err := getStremioJSON(ctx, client, streamResourceURL, &resp); err != nil {
		return resolvedStremioStream{}, fmt.Errorf("stremio: resolve stream: %w", err)
	}
	if stream, ok := playableStremioStream(resp.Streams, selectedIndex); ok {
		return maybeRouteStremioStreamThroughAddonRelay(ctx, client, streamResourceURL, stream), nil
	}
	return resolvedStremioStream{}, fmt.Errorf("stremio: no playable stream for %s", streamResourceURL)
}

func (h *LiveHandler) GetStremioStreamOptions(w http.ResponseWriter, r *http.Request) {
	streamResourceURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if streamResourceURL == "" {
		http.Error(w, `{"error":"missing url parameter"}`, http.StatusBadRequest)
		return
	}
	parsed, err := h.parseRemoteURL(r.Context(), streamResourceURL)
	if err != nil {
		http.Error(w, `{"error":"invalid url parameter"}`, http.StatusBadRequest)
		return
	}
	if !isStremioStreamResourceURL(parsed) {
		http.Error(w, `{"error":"not a stremio stream resource"}`, http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	proxy := h.resolveProxyURLForStream(r, parsed)
	client := h.discoveryClient(h.liveStreamHTTPClientWithTimeout(proxy, 30*time.Second), proxy, 15*time.Second)
	var resp stremioStreamResponse
	if err := getStremioJSON(ctx, client, streamResourceURL, &resp); err != nil {
		log.Printf("[live] failed to fetch stremio stream options %q: %v", streamResourceURL, err)
		var upstream *providerMetadataError
		if errors.As(err, &upstream) && upstream.Status == 429 {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(time.Until(upstream.RetryAt).Seconds()))))
			http.Error(w, `{"error":"provider rate limited; retry after cooldown"}`, 429)
		} else {
			http.Error(w, `{"error":"failed to fetch stream options"}`, http.StatusBadGateway)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(StremioStreamOptionsResponse{Streams: playableStremioStreamOptions(resp.Streams)}); err != nil {
		log.Printf("[live] GetStremioStreamOptions JSON encode error: %v", err)
	}
}

func getStremioJSON(ctx context.Context, client *http.Client, endpoint string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", liveStreamUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return metadataResponseError(resp)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
