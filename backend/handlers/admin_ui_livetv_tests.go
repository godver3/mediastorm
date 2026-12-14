package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
	"novastream/internal/netproxy"
)

// TestLiveTV tests a Live TV source connection (M3U or Xtream)
func (h *AdminUIHandler) TestLiveTV(w http.ResponseWriter, r *http.Request) {
	var req TestLiveTVRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	client, err := netproxy.NewHTTPClient(15*time.Second, req.ProxyURL)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Invalid proxy URL: %v", err),
		})
		return
	}

	if req.Mode == "hdhomerun" {
		lineup, err := config.HDHomeRunURL(req.HDHomeRunHost, "/lineup.m3u")
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		req.PlaylistURL = lineup
		req.Mode = "m3u"
	}
	switch req.Mode {
	case "m3u":
		if req.PlaylistURL == "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Playlist URL is required",
			})
			return
		}
		resp, _, err := testLiveGetWithUserAgents(r.Context(), client, req.PlaylistURL, []string{liveStreamUserAgent, liveBrowserUserAgent})
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Playlist fetch returned HTTP %d", resp.StatusCode),
			})
			return
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to read playlist response: %v", err),
			})
			return
		}
		content := strings.TrimLeft(string(body), "\xef\xbb\xbf \t\r\n") // strip BOM and whitespace
		if strings.HasPrefix(content, "#EXTM3U") || strings.Contains(content, "#EXTINF") {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "Valid M3U playlist",
			})
		} else {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Response is not a valid M3U playlist (missing #EXTM3U header or #EXTINF entries)",
			})
		}

	case "xtream":
		if req.XtreamHost == "" || req.XtreamUsername == "" || req.XtreamPassword == "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Host, username, and password are required for Xtream",
			})
			return
		}
		host := strings.TrimRight(req.XtreamHost, "/")
		url := fmt.Sprintf("%s/player_api.php?username=%s&password=%s&action=get_live_categories",
			host, url.QueryEscape(req.XtreamUsername), url.QueryEscape(req.XtreamPassword))
		resp, workingUA, err := testLiveGetWithUserAgents(r.Context(), client, url, xtreamUserAgents)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Xtream API returned HTTP %d", resp.StatusCode),
			})
			return
		}
		var categories []interface{}
		if err := json.NewDecoder(resp.Body).Decode(&categories); err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid response from Xtream server (not valid JSON)",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected (%d categories, %s)", len(categories), workingUA),
		})

	case "stremio":
		if req.ManifestURL == "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Manifest URL is required for Stremio",
			})
			return
		}
		base := normalizeStremioBaseURL(req.ManifestURL)
		resp, _, err := testLiveGetWithUserAgents(r.Context(), client, base+"/manifest.json", []string{liveStreamUserAgent, liveBrowserUserAgent})
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Manifest fetch returned HTTP %d", resp.StatusCode),
			})
			return
		}
		var manifest struct {
			Name     string `json:"name"`
			Catalogs []struct {
				ID string `json:"id"`
			} `json:"catalogs"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid response (not a valid Stremio manifest)",
			})
			return
		}
		if len(manifest.Catalogs) == 0 {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Addon manifest has no catalogs to build channels from",
			})
			return
		}
		name := strings.TrimSpace(manifest.Name)
		if name == "" {
			name = "Stremio addon"
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected to %s (%d catalogs)", name, len(manifest.Catalogs)),
		})

	case "stalker":
		probeCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		genreCount, err := probeStalkerPortal(probeCtx, stalkerSourceConfig{
			PortalURL: req.StalkerPortalURL, MAC: req.StalkerMAC,
			SerialNumber: req.StalkerSerialNumber, DeviceID: req.StalkerDeviceID,
			DeviceID2: req.StalkerDeviceID2, Signature: req.StalkerSignature,
			Model: req.StalkerModel, ProxyURL: req.ProxyURL,
		})
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": fmt.Sprintf("Connection failed: %v", err)})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": fmt.Sprintf("Connected and authenticated (%d genres)", genreCount)})

	default:
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "No Live TV mode configured",
		})
	}
}

func testLiveGetWithUserAgents(ctx context.Context, client *http.Client, requestURL string, userAgents []string) (*http.Response, string, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if len(userAgents) == 0 {
		userAgents = []string{liveStreamUserAgent}
	}

	var lastErr error
	for _, userAgent := range userAgents {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return nil, "", lastErr
			}
			return nil, "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(requestURL), nil)
		if err != nil {
			return nil, "", err
		}
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}

		resp, err := apiusage.Do(client, "Live TV", "Source fetch", req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= http.StatusBadRequest && len(userAgents) > 1 {
			lastErr = fmt.Errorf("request returned status %d with User-Agent %q", resp.StatusCode, userAgent)
			resp.Body.Close()
			continue
		}
		return resp, userAgent, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no User-Agent candidates configured")
	}
	return nil, "", lastErr
}

func testOpenSubtitlesCredentials(username, password string) (bool, string) {
	// OpenSubtitles.org's XML-RPC API is deprecated and no longer accepts
	// accounts created on OpenSubtitles.com, so log in through the same
	// subliminal OpenSubtitles.com REST provider that searches and downloads use.
	success, msg := testOpenSubtitlesSubliminal(username, password)
	if success {
		if msg == "" {
			msg = "OpenSubtitles.com login successful"
		}
		return true, msg
	}
	if msg == "" || msg == "unknown error" {
		msg = "Login failed - check your OpenSubtitles.com credentials"
	}
	return false, msg
}

func testSubDLAPIKey(apiKey string) (bool, string) {
	endpoint := "https://api.subdl.com/api/v1/subtitles?" + url.Values{
		"api_key":       {apiKey},
		"imdb_id":       {"tt1375666"},
		"languages":     {"EN"},
		"type":          {"movie"},
		"subs_per_page": {"1"},
	}.Encode()
	return testSubtitleJSONEndpoint(endpoint, nil, "SubDL")
}

func testSubSourceAPIKey(apiKey string) (bool, string) {
	endpoint := "https://api.subsource.net/api/v1/movies/search?" + url.Values{
		"searchType": {"imdb"},
		"imdb":       {"tt1375666"},
	}.Encode()
	return testSubtitleJSONEndpoint(endpoint, map[string]string{"X-API-Key": apiKey}, "SubSource")
}

func testSubtitleJSONEndpoint(endpoint string, headers map[string]string, provider string) (bool, string) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Sprintf("Failed to create request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "mediastorm/1.0")
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := apiusage.Do(client, provider, "Subtitle API test", req)
	if err != nil {
		return false, fmt.Sprintf("Connection failed: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return false, fmt.Sprintf("Failed to read response: %v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &errResp) == nil {
			if errResp.Message != "" {
				return false, errResp.Message
			}
			if errResp.Error != "" {
				return false, errResp.Error
			}
		}
		return false, fmt.Sprintf("%s API returned HTTP %d", provider, resp.StatusCode)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return false, fmt.Sprintf("Failed to parse %s response", provider)
	}
	if success, ok := result["success"].(bool); ok && !success {
		if msg, ok := result["message"].(string); ok && msg != "" {
			return false, msg
		}
		if msg, ok := result["error"].(string); ok && msg != "" {
			return false, msg
		}
		return false, fmt.Sprintf("%s API rejected the key", provider)
	}
	if status, ok := result["status"].(bool); ok && !status {
		if msg, ok := result["message"].(string); ok && msg != "" {
			return false, msg
		}
		if msg, ok := result["error"].(string); ok && msg != "" {
			return false, msg
		}
		return false, fmt.Sprintf("%s API rejected the key", provider)
	}

	return true, provider + " API key valid"
}
