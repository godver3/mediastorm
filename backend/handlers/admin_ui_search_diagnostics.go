package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
	"novastream/internal/indexerpace"
	"novastream/internal/providerbreaker"

	"novastream/services/debrid"
)

func (h *AdminUIHandler) RunSearchDiagnostics(w http.ResponseWriter, r *http.Request) {
	var req SearchDiagnosticsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		writeJSONError(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	query := strings.TrimSpace(req.Query)
	if query == "" {
		query = "The Matrix"
	}
	mediaType := strings.ToLower(strings.TrimSpace(req.MediaType))
	if mediaType == "" {
		mediaType = "movie"
	}
	imdbID := strings.TrimSpace(req.IMDBID)
	if imdbID == "" && strings.EqualFold(query, "The Matrix") {
		imdbID = "tt0133093"
	}
	year := req.Year
	if year == 0 && strings.EqualFold(query, "The Matrix") {
		year = 1999
	}
	const diagnosticTimeoutSec = 10

	startedAt := time.Now()
	resp := SearchDiagnosticsResponse{
		Query:             query,
		MediaType:         mediaType,
		TimeoutSec:        settings.Streaming.IndexerTimeoutSec,
		DiagnosticTimeout: diagnosticTimeoutSec,
		Sources:           []SearchDiagnosticSourceResult{},
	}
	if resp.TimeoutSec <= 0 {
		resp.TimeoutSec = 5
	}

	for _, idx := range settings.Indexers {
		if !idx.Enabled {
			continue
		}
		result := h.runIndexerSearchDiagnostic(r.Context(), idx, query, diagnosticTimeoutSec)
		resp.TotalResults += result.Count
		resp.Sources = append(resp.Sources, result)
	}

	for _, scraper := range settings.TorrentScrapers {
		if !scraper.Enabled {
			continue
		}
		result := h.runScraperSearchDiagnostic(r.Context(), settings, scraper, query, mediaType, imdbID, year, diagnosticTimeoutSec)
		resp.TotalResults += result.Count
		resp.Sources = append(resp.Sources, result)
	}

	resp.DurationMS = time.Since(startedAt).Milliseconds()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (h *AdminUIHandler) GetConnectionsUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"entries":         apiusage.GetTracker().Snapshot(),
		"outboundEntries": apiusage.GetTracker().SnapshotOutbound(),
	})
}

func (h *AdminUIHandler) runIndexerSearchDiagnostic(ctx context.Context, idx config.IndexerConfig, query string, timeout float64) SearchDiagnosticSourceResult {
	startedAt := time.Now()
	result := SearchDiagnosticSourceResult{
		Name:  displayName(idx.Name, "Indexer"),
		Type:  displayName(idx.Type, "newznab"),
		Group: "usenet",
	}

	if timeout <= 0 {
		timeout = 5
	}
	endpoint := strings.TrimSpace(idx.URL)
	if endpoint == "" {
		result.Error = "missing URL"
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	if !strings.HasSuffix(strings.ToLower(strings.TrimRight(endpoint, "/")), "/api") {
		endpoint = strings.TrimRight(endpoint, "/") + "/api"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		result.Error = "invalid URL: " + err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	params := url.Values{}
	params.Set("apikey", idx.APIKey)
	params.Set("t", "search")
	params.Set("q", query)
	if cats := strings.TrimSpace(idx.Categories); cats != "" {
		params.Set("cat", cats)
	}
	u.RawQuery = params.Encode()

	if err := indexerpace.Wait(ctx, u.Hostname(), indexerpace.Search); err != nil {
		result.Error = "not sent: " + err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout*float64(time.Second)))
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	addBrowserHeaders(httpReq)

	httpClient := &http.Client{Timeout: time.Duration(timeout * float64(time.Second))}
	httpResp, err := apiusage.Do(httpClient, displayName(idx.Name, "Indexer"), "Indexer search diagnostic", httpReq)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode >= 400 {
		if httpResp.StatusCode == http.StatusTooManyRequests && indexerpace.Paced(u.Hostname()) {
			indexerpace.RecordRateLimit(providerbreaker.Shared(), idx.Name, u.Hostname(), httpResp.Header)
		}
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 512))
		result.Error = fmt.Sprintf("%s: %s", httpResp.Status, strings.TrimSpace(string(body)))
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	// A 200 response may still be a newznab/torznab API error (bad key, request
	// limit reached, etc.) rather than a feed. Treat it as a failed source so the
	// diagnostics table shows the reason instead of a healthy "0 results".
	if msg, isErr := parseNewznabError(body); isErr {
		result.Error = msg
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	feed, err := parseNewznabFeed(body)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	result.Success = true
	result.Count = len(feed.Channel.Items)
	result.DurationMS = time.Since(startedAt).Milliseconds()
	return result
}

func (h *AdminUIHandler) runScraperSearchDiagnostic(ctx context.Context, settings config.Settings, scraper config.TorrentScraperConfig, query, mediaType, imdbID string, year int, timeout float64) SearchDiagnosticSourceResult {
	startedAt := time.Now()
	result := SearchDiagnosticSourceResult{
		Name:  displayName(scraper.Name, "Torrent Source"),
		Type:  displayName(scraper.Type, "torrentio"),
		Group: "torrent",
	}

	tmp, err := os.CreateTemp("", "strmr-search-diagnostic-*.json")
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	testSettings := settings
	testSettings.TorrentScrapers = []config.TorrentScraperConfig{scraper}
	testSettings.Streaming.IndexerTimeoutSec = timeout
	mgr := config.NewManager(tmpPath)
	if err := mgr.Save(testSettings); err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	searchSvc := debrid.NewSearchService(mgr)
	if timeout <= 0 {
		timeout = 5
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout*float64(time.Second)))
	defer cancel()

	results, err := searchSvc.Search(reqCtx, debrid.SearchOptions{
		Query:      query,
		MaxResults: 100,
		IMDBID:     imdbID,
		MediaType:  mediaType,
		Year:       year,
		SkipFilter: true,
	})
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	result.Success = true
	result.Count = len(results)
	result.DurationMS = time.Since(startedAt).Milliseconds()
	return result
}

type SearchTimeoutRequest struct {
	TimeoutSec float64 `json:"timeoutSec"`
}

func (h *AdminUIHandler) SaveSearchTimeout(w http.ResponseWriter, r *http.Request) {
	var req SearchTimeoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.TimeoutSec < 0.1 || req.TimeoutSec > 120 {
		writeJSONError(w, "Timeout must be between 0.1 and 120 seconds", http.StatusBadRequest)
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.Streaming.IndexerTimeoutSec = req.TimeoutSec
		return nil
	}, func(err error) {
		writeJSONError(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		writeJSONError(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}
	if h.debridSearchService != nil {
		h.debridSearchService.ReloadScrapers()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":    true,
		"timeoutSec": req.TimeoutSec,
	})
}

// TestScraperRequest represents a request to test the torrentio scraper
type TestScraperRequest struct {
	Name              string            `json:"name"`
	Type              string            `json:"type"`
	URL               string            `json:"url"`
	APIKey            string            `json:"apiKey"`
	Options           string            `json:"options"` // Torrentio URL options
	SkipNameFiltering bool              `json:"skipNameFiltering"`
	Config            map[string]string `json:"config"`
}

// addBrowserHeaders adds browser-like headers to avoid being blocked
func addBrowserHeaders(req *http.Request) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json,text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("DNT", "1")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Cache-Control", "no-cache")
}

// TestScraper tests a torrent scraper by running a test search
func (h *AdminUIHandler) TestScraper(w http.ResponseWriter, r *http.Request) {
	var req TestScraperRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	switch strings.ToLower(req.Type) {
	case "jackett":
		h.testJackettScraper(w, req)
	case "prowlarr":
		h.testProwlarrTorrentSource(w, req)
	case "zilean":
		h.testZileanScraper(w, req)
	case "aiostreams":
		h.testAIOStreamsScraper(w, req)
	case "stremio-direct":
		h.testDirectStremioScraper(w, req)
	case "nyaa":
		h.testNyaaScraper(w, req)
	case "comet":
		h.testCometScraper(w, req)
	case "mediafusion":
		h.testMediaFusionScraper(w, req)
	case "internetarchive":
		h.testInternetArchiveScraper(w, req)
	case "torrentio":
		fallthrough
	default:
		h.testTorrentioScraper(w, req.Options, req.URL, req.SkipNameFiltering)
	}
}

func (h *AdminUIHandler) testDirectStremioScraper(w http.ResponseWriter, req TestScraperRequest) {
	if strings.TrimSpace(req.URL) == "" {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Stremio addon manifest URL is required"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	scraper := debrid.NewDirectStremioScraper(req.URL, req.Name, &http.Client{Timeout: 30 * time.Second})
	results, err := scraper.Search(ctx, debrid.SearchRequest{
		IMDBID:     "tt0133093",
		MaxResults: 3,
		Parsed: debrid.ParsedQuery{
			Title:     "The Matrix",
			MediaType: debrid.MediaTypeMovie,
		},
	})
	if err != nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": fmt.Sprintf("Direct Stremio test failed: %v", err)})
		return
	}
	if len(results) == 0 {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Direct Stremio addon returned no playable streams for the test title (The Matrix). Check the addon's manifest URL and configuration."})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success":                true,
		"message":                fmt.Sprintf("Direct Stremio source is working (%d playable streams)", len(results)),
		"count":                  len(results),
		"nameMatchingSuggestion": sourceTestNameMatchingSuggestion(results, req.SkipNameFiltering),
	})
}

func (h *AdminUIHandler) testInternetArchiveScraper(w http.ResponseWriter, req TestScraperRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	scraper := debrid.NewInternetArchiveScraper(&http.Client{Timeout: 20 * time.Second}, req.URL, req.Name, map[string]string{
		"maxItems":        "3",
		"maxFilesPerItem": "1",
	})
	results, err := scraper.Search(ctx, debrid.SearchRequest{
		Query: "Dragnet",
		Parsed: debrid.ParsedQuery{
			Title:     "Dragnet",
			MediaType: debrid.MediaTypeSeries,
		},
		MaxResults: 3,
	})
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Internet Archive search failed: %v", err),
		})
		return
	}
	if len(results) == 0 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Internet Archive search returned no playable test videos",
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":                true,
		"message":                fmt.Sprintf("Internet Archive is working (%d playable test videos found)", len(results)),
		"nameMatchingSuggestion": sourceTestNameMatchingSuggestion(results, req.SkipNameFiltering),
	})
}
