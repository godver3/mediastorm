package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"novastream/internal/apiusage"

	"novastream/services/debrid"
)

// testTorrentioScraper tests torrentio by checking cinemeta and then torrentio endpoints
func (h *AdminUIHandler) testTorrentioScraper(w http.ResponseWriter, options, customURL string, skipNameFiltering bool) {
	client := &http.Client{Timeout: 15 * time.Second}

	// First test cinemeta (used by torrentio)
	cinemetaURL := "https://v3-cinemeta.strem.io/catalog/movie/search=test.json"
	cinemetaReq, err := http.NewRequest(http.MethodGet, cinemetaURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(cinemetaReq)

	resp, err := apiusage.Do(client, "Cinemeta", "Torrentio metadata search", cinemetaReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Cinemeta connection failed: %v", err),
		})
		return
	}
	resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Cinemeta returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Test torrentio with a known IMDB ID (The Matrix)
	// Include options in URL if provided, use custom URL if set
	baseURL := "https://torrentio.strem.fun"
	if u := strings.TrimRight(strings.TrimSpace(customURL), "/"); u != "" {
		baseURL = u
	}
	var torrentioURL string
	options = strings.TrimSpace(options)
	if options != "" {
		torrentioURL = fmt.Sprintf("%s/%s/stream/movie/tt0133093.json", baseURL, options)
	} else {
		torrentioURL = fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL)
	}
	torrentioReq, err := http.NewRequest(http.MethodGet, torrentioURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(torrentioReq)

	resp, err = apiusage.Do(client, "Torrentio", "Stream search", torrentioReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Torrentio connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Torrentio returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Parse response to count streams
	var result struct {
		Streams []sourceTestStream `json:"streams"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Torrentio did not return a Stremio stream response (%v). Check the Torrentio URL/options.", err),
		})
		return
	}

	json.NewEncoder(w).Encode(addonStreamTestResponse("Torrentio", "torrentio", "", result.Streams, skipNameFiltering))
}

// testJackettScraper tests Jackett by fetching capabilities
func (h *AdminUIHandler) testJackettScraper(w http.ResponseWriter, req TestScraperRequest) {
	if req.URL == "" || req.APIKey == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Jackett URL and API key are required",
		})
		return
	}

	client := &http.Client{Timeout: 15 * time.Second}
	baseURL := strings.TrimRight(req.URL, "/")

	// Test by fetching capabilities
	capsURL := fmt.Sprintf("%s/api/v2.0/indexers/all/results/torznab/api?apikey=%s&t=caps", baseURL, req.APIKey)
	capsReq, err := http.NewRequest(http.MethodGet, capsURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}

	resp, err := apiusage.Do(client, "Jackett", "Capabilities", capsReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Jackett connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Invalid API key",
		})
		return
	}

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Jackett returned HTTP %d", resp.StatusCode),
		})
		return
	}
	if capsBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err == nil {
		if msg, isErr := parseNewznabError(capsBody); isErr {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Jackett returned an error: " + msg,
			})
			return
		}
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Jackett is working", req,
		debrid.NewJackettScraper(req.URL, req.APIKey, req.Name, client)))
}

func (h *AdminUIHandler) testProwlarrTorrentSource(w http.ResponseWriter, req TestScraperRequest) {
	if strings.TrimSpace(req.URL) == "" || strings.TrimSpace(req.APIKey) == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Prowlarr URL and API key are required",
		})
		return
	}

	if !isProwlarrPerIndexerURL(req.URL) {
		indexers, err := fetchProwlarrIndexers(context.Background(), req.URL, req.APIKey)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Prowlarr discovery failed: %v", err),
			})
			return
		}
		count := countProwlarrIndexers(indexers, "torrent")
		if count == 0 {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Prowlarr is reachable, but no enabled torrent indexers with search support were found",
			})
			return
		}
		var scrapers []debrid.Scraper
		for _, idx := range indexers {
			if shouldUseProwlarrIndexer(idx, "torrent") {
				scrapers = append(scrapers, debrid.NewProwlarrScraper(joinProwlarrIndexerURL(req.URL, idx.ID), req.APIKey, req.Name, &http.Client{Timeout: 10 * time.Second}))
			}
		}
		json.NewEncoder(w).Encode(sourceTestSearchResponse(fmt.Sprintf("Prowlarr is reachable and %d torrent indexer(s) can be added on save", count), req, scrapers...))
		return
	}

	scraper := debrid.NewProwlarrScraper(req.URL, req.APIKey, req.Name, &http.Client{Timeout: 15 * time.Second})
	if err := scraper.TestConnection(context.Background()); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Prowlarr connection failed: %v", err),
		})
		return
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Prowlarr torrent source is working", req, scraper))
}

func countProwlarrIndexers(indexers []prowlarrIndexerInfo, protocol string) int {
	count := 0
	for _, idx := range indexers {
		if shouldUseProwlarrIndexer(idx, protocol) {
			count++
		}
	}
	return count
}

// testZileanScraper tests a Zilean instance by querying its DMM filtered API
func (h *AdminUIHandler) testZileanScraper(w http.ResponseWriter, req TestScraperRequest) {
	if req.URL == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Zilean URL is required",
		})
		return
	}

	client := &http.Client{Timeout: 15 * time.Second}
	baseURL := strings.TrimRight(req.URL, "/")

	// Test by making a simple query to the DMM filtered endpoint
	testURL := fmt.Sprintf("%s/dmm/filtered?Query=test", baseURL)
	testReq, err := http.NewRequest(http.MethodGet, testURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	testReq.Header.Set("Accept", "application/json")

	resp, err := apiusage.Do(client, "Zilean", "Search test", testReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Zilean connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Zilean returned HTTP %d", resp.StatusCode),
		})
		return
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Zilean is working", req,
		debrid.NewZileanScraper(req.URL, req.Name, client)))
}

// testAIOStreamsScraper tests an AIOStreams instance by fetching its manifest and a test stream
func (h *AdminUIHandler) testAIOStreamsScraper(w http.ResponseWriter, req TestScraperRequest) {
	if req.URL == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "AIOStreams URL is required (full URL including config token)",
		})
		return
	}

	client := &http.Client{Timeout: 30 * time.Second}
	baseURL := strings.TrimRight(req.URL, "/")
	// Strip /manifest.json if user included it
	baseURL = strings.TrimSuffix(baseURL, "/manifest.json")

	// Test by fetching the manifest
	manifestURL := fmt.Sprintf("%s/manifest.json", baseURL)
	manifestReq, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(manifestReq)

	resp, err := apiusage.Do(client, "AIOStreams", "Manifest", manifestReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("AIOStreams connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("AIOStreams returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Try to parse manifest to get addon name
	var manifest struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "AIOStreams responded, but not with a Stremio manifest. " + aioManifestURLHint,
		})
		return
	}
	aioLabel := fmt.Sprintf("AIOStreams (%s v%s)", manifest.Name, manifest.Version)

	// Test a stream query (The Matrix - a known IMDB ID). A misconfigured
	// AIOStreams URL still serves a manifest, so only the stream response
	// proves the source works.
	streamURL := fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL)
	streamReq, err := http.NewRequest(http.MethodGet, streamURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, err.Error()))
		return
	}
	addBrowserHeaders(streamReq)

	streamResp, err := apiusage.Do(client, "AIOStreams", "Stream search", streamReq)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, err.Error()))
		return
	}
	defer streamResp.Body.Close()

	if streamResp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, fmt.Sprintf("HTTP %d", streamResp.StatusCode)))
		return
	}

	var streamResult struct {
		Streams []sourceTestStream `json:"streams"`
	}
	if err := json.NewDecoder(streamResp.Body).Decode(&streamResult); err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, "response was not a Stremio stream list"))
		return
	}

	json.NewEncoder(w).Encode(addonStreamTestResponse(aioLabel, "aiostreams", aioManifestURLHint, streamResult.Streams, req.SkipNameFiltering))
}

// aioManifestURLHint points at the most common AIOStreams misconfiguration:
// entering the server address instead of the configured manifest URL.
const aioManifestURLHint = "Use the full configured manifest URL from AIOStreams (…/stremio/<uuid>/<config>/manifest.json), not just the server address."
