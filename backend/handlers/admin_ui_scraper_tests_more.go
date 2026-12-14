package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"novastream/internal/apiusage"

	"novastream/services/debrid"
)

// testNyaaScraper tests Nyaa by querying its RSS feed
func (h *AdminUIHandler) testNyaaScraper(w http.ResponseWriter, req TestScraperRequest) {
	client := &http.Client{Timeout: 15 * time.Second}

	// Test by making a simple RSS query to Nyaa
	baseURL := strings.TrimRight(strings.TrimSpace(req.URL), "/")
	if baseURL == "" {
		baseURL = "https://nyaa.si"
	}
	testURL := baseURL + "/?page=rss&f=0&c=1_0&q=test"
	testReq, err := http.NewRequest(http.MethodGet, testURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	testReq.Header.Set("Accept", "application/rss+xml, application/xml, text/xml")
	testReq.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mediastorm/1.0)")

	resp, err := apiusage.Do(client, "Nyaa", "RSS search", testReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Nyaa connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Nyaa returned HTTP %d", resp.StatusCode),
		})
		return
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Nyaa is reachable", req,
		debrid.NewNyaaScraper(baseURL, req.Name, req.Config["category"], req.Config["filter"], client)))
}

// testCometScraper tests a Comet instance by fetching its manifest and a test stream
func (h *AdminUIHandler) testCometScraper(w http.ResponseWriter, req TestScraperRequest) {
	client := &http.Client{Timeout: 15 * time.Second}

	// Determine base URL
	baseURL := strings.TrimSpace(req.URL)
	if baseURL == "" {
		baseURL = "https://comet.elfhosted.com"
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	baseURL = strings.TrimSuffix(baseURL, "/manifest.json")

	// Build manifest URL with options if present
	options := strings.TrimSpace(req.Options)
	var manifestURL string
	if options != "" {
		manifestURL = fmt.Sprintf("%s/%s/manifest.json", baseURL, options)
	} else {
		manifestURL = fmt.Sprintf("%s/manifest.json", baseURL)
	}

	// Test by fetching manifest
	manifestReq, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(manifestReq)

	resp, err := apiusage.Do(client, "Comet", "Manifest", manifestReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Comet connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Comet returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Parse manifest to verify it's a valid Stremio addon
	var manifest struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to parse manifest: %v", err),
		})
		return
	}

	// Try to fetch a test stream (The Matrix - tt0133093)
	var streamURL string
	if options != "" {
		streamURL = fmt.Sprintf("%s/%s/stream/movie/tt0133093.json", baseURL, options)
	} else {
		streamURL = fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL)
	}

	cometLabel := fmt.Sprintf("Comet (%s v%s)", manifest.Name, manifest.Version)
	const cometHint = "Check the Comet configuration string (options) and its debrid settings."
	streamReq, err := http.NewRequest(http.MethodGet, streamURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, err.Error()))
		return
	}
	addBrowserHeaders(streamReq)

	streamResp, err := apiusage.Do(client, "Comet", "Stream search", streamReq)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, err.Error()))
		return
	}
	defer streamResp.Body.Close()

	if streamResp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, fmt.Sprintf("HTTP %d", streamResp.StatusCode)))
		return
	}

	var streamResult struct {
		Streams []sourceTestStream `json:"streams"`
	}
	if err := json.NewDecoder(streamResp.Body).Decode(&streamResult); err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, "response was not a Stremio stream list"))
		return
	}

	json.NewEncoder(w).Encode(addonStreamTestResponse(cometLabel, "comet", cometHint, streamResult.Streams, req.SkipNameFiltering))
}

// testMediaFusionScraper tests a MediaFusion instance by fetching its manifest and a test playback/stream endpoint.
func (h *AdminUIHandler) testMediaFusionScraper(w http.ResponseWriter, req TestScraperRequest) {
	client := &http.Client{Timeout: 20 * time.Second}

	baseURL := strings.TrimSpace(req.URL)
	if baseURL == "" {
		baseURL = "https://mediafusion.elfhosted.com"
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	baseURL = strings.TrimSuffix(baseURL, "/manifest.json")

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

	resp, err := apiusage.Do(client, "MediaFusion", "Manifest", manifestReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("MediaFusion connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("MediaFusion returned HTTP %d", resp.StatusCode),
		})
		return
	}

	var manifest struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to parse manifest: %v", err),
		})
		return
	}

	testEndpoints := []string{
		fmt.Sprintf("%s/playback/movie/tt0133093.json", baseURL),
		fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL),
	}

	mfLabel := fmt.Sprintf("MediaFusion (%s v%s)", manifest.Name, manifest.Version)
	const mfHint = "Check that the URL is your configured MediaFusion manifest URL and its debrid settings."
	lastFailure := "no test endpoint responded"
	for _, streamURL := range testEndpoints {
		streamReq, err := http.NewRequest(http.MethodGet, streamURL, nil)
		if err != nil {
			lastFailure = err.Error()
			continue
		}
		addBrowserHeaders(streamReq)

		streamResp, err := apiusage.Do(client, "MediaFusion", "Stream search", streamReq)
		if err != nil {
			lastFailure = err.Error()
			continue
		}
		if streamResp.StatusCode >= 400 {
			streamResp.Body.Close()
			lastFailure = fmt.Sprintf("HTTP %d", streamResp.StatusCode)
			continue
		}

		var streamResult struct {
			Streams []sourceTestStream `json:"streams"`
		}
		err = json.NewDecoder(streamResp.Body).Decode(&streamResult)
		streamResp.Body.Close()
		if err != nil {
			lastFailure = "response was not a Stremio stream list"
			continue
		}

		json.NewEncoder(w).Encode(addonStreamTestResponse(mfLabel, "mediafusion", mfHint, streamResult.Streams, req.SkipNameFiltering))
		return
	}

	json.NewEncoder(w).Encode(addonStreamRequestFailure(mfLabel, mfHint, lastFailure))
}

// TestUsenetProviderRequest represents a request to test a usenet provider
type TestUsenetProviderRequest struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	SSL      bool   `json:"ssl"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// TestUsenetEngineRequest represents a request to test an external usenet engine.
type TestUsenetEngineRequest struct {
	Name           string            `json:"name"`
	Type           string            `json:"type"`
	TestMode       string            `json:"testMode"`
	ArtifactURL    string            `json:"artifactUrl"`
	BaseURL        string            `json:"baseUrl"`
	APIPath        string            `json:"apiPath"`
	APIKey         string            `json:"apiKey"`
	Username       string            `json:"username"`
	Password       string            `json:"password"`
	WebDAVBaseURL  string            `json:"webdavBaseUrl"`
	WebDAVUsername string            `json:"webdavUsername"`
	WebDAVPassword string            `json:"webdavPassword"`
	Category       string            `json:"category"`
	Priority       string            `json:"priority"`
	PollInterval   int               `json:"pollIntervalSeconds"`
	Timeout        int               `json:"timeoutSeconds"`
	Config         map[string]string `json:"config"`
}

type testUsenetEngineNZBResult struct {
	Message     string
	ArtifactURL string
}
