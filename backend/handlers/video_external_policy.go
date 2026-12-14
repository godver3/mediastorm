package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"novastream/internal/auth"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/streaming"
)

// configuredExternalHostPolicy permits explicitly configured private provider
// origins and the server's advanced private-media origin allowlist.
func (h *VideoHandler) configuredExternalHostPolicy() requestsecurity.RestrictedHostPolicy {
	return configuredProviderHostPolicy(h.configManager)
}

func (h *VideoHandler) requireAllowedExternalPath(w http.ResponseWriter, r *http.Request, source string) bool {
	source = strings.TrimSpace(source)
	if !strings.HasPrefix(source, "http://") && !strings.HasPrefix(source, "https://") {
		return true
	}
	if err := requestsecurity.ValidateOutboundURL(r.Context(), source, h.configuredExternalHostPolicy()); err != nil {
		http.Error(w, "external media URL is not allowed", http.StatusBadRequest)
		return false
	}
	return true
}

func (h *VideoHandler) applyExternalUsenetWebDAVAuth(req *http.Request) {
	if h == nil || h.configManager == nil {
		return
	}
	applyExternalUsenetWebDAVAuthFromConfig(h.configManager, req)
}

func (h *VideoHandler) externalUsenetWebDAVAuthHeader(rawURL string) string {
	if h == nil || h.configManager == nil {
		return ""
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	settings, err := h.configManager.Load()
	if err != nil {
		return ""
	}
	for _, engine := range settings.UsenetEngines {
		if !engine.Enabled || strings.TrimSpace(engine.WebDAVBaseURL) == "" {
			continue
		}
		if !externalURLMatchesBase(parsed, engine.WebDAVBaseURL) {
			continue
		}
		if engine.WebDAVUsername == "" && engine.WebDAVPassword == "" {
			return ""
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(engine.WebDAVUsername + ":" + engine.WebDAVPassword))
		return "Authorization: Basic " + encoded + "\r\n"
	}
	return ""
}

func externalURLMatchesBase(candidate *url.URL, baseRaw string) bool {
	if candidate == nil {
		return false
	}
	base, err := url.Parse(strings.TrimSpace(baseRaw))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return false
	}
	if !strings.EqualFold(candidate.Scheme, base.Scheme) || !strings.EqualFold(candidate.Host, base.Host) {
		return false
	}
	basePath := strings.TrimRight(base.EscapedPath(), "/")
	if basePath == "" {
		return true
	}
	candidatePath := strings.TrimRight(candidate.EscapedPath(), "/")
	return candidatePath == basePath || strings.HasPrefix(candidatePath+"/", basePath+"/")
}

// GetDirectURL returns the direct download URL for a given path.
// This is useful for external players like Infuse that don't need our proxy.
// For debrid paths, this unrestricts the link and returns the CDN URL.
func (h *VideoHandler) GetDirectURL(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.HandleOptions(w, r)
		return
	}

	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireLibraryStreamAccess(w, r, path) {
		return
	}
	// A direct URL starts a playback the backend never proxies, so it must
	// respect the same concurrent stream limits as proxied playback.
	if !h.enforceVODStreamLimits(w, r, path) {
		return
	}

	// Check if provider supports direct URLs
	directProvider, ok := h.streamer.(streaming.DirectURLProvider)
	if !ok {
		http.Error(w, "direct URL not supported for this path", http.StatusNotImplemented)
		return
	}

	directURL, err := directProvider.GetDirectURL(r.Context(), path)
	if err != nil {
		if err == streaming.ErrNotFound {
			http.Error(w, "path not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, streaming.ErrStaleTorrent) {
			log.Printf("[video] GetDirectURL: stale torrent for path=%q", path)
			http.Error(w, "debrid torrent expired or deleted — please re-resolve", http.StatusGone)
			return
		}
		log.Printf("[video] GetDirectURL error for path=%q: %v", path, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	videoTracef("[video] GetDirectURL: path=%q resolved direct URL", path)
	GetStreamTracker().RecordDirectURLIssued(path, auth.GetAccountID(r))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"url": directURL,
	})
}

// liveClosedCaptionExtractionEnabled resolves playback.liveClosedCaptionExtraction
// with global → profile → client precedence. Default is enabled.
func (h *VideoHandler) liveClosedCaptionExtractionEnabled(profileID, clientID string) bool {
	enabled := true

	if h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil {
			enabled = globalSettings.Playback.LiveClosedCaptionExtraction
		}
	}

	if h.userSettingsSvc != nil && profileID != "" {
		if userSettings, err := h.userSettingsSvc.Get(profileID); err == nil && userSettings != nil {
			if userSettings.Playback.LiveClosedCaptionExtraction != nil {
				enabled = *userSettings.Playback.LiveClosedCaptionExtraction
			}
		}
	}

	if h.clientSettingsSvc != nil && clientID != "" && profileID != "" {
		if clientSettings, err := h.clientSettingsSvc.Get(clientID, profileID); err == nil && clientSettings != nil {
			if clientSettings.LiveClosedCaptionExtraction != nil {
				enabled = *clientSettings.LiveClosedCaptionExtraction
			}
		}
	}

	return enabled
}

// getHDRDVPolicy returns the effective HDR/DV policy for a user/client
// Priority: client settings > user settings > global settings > default
func (h *VideoHandler) getHDRDVPolicy(userID, clientID string) models.HDRDVPolicy {
	var policy models.HDRDVPolicy

	// Layer 1: Start with global settings
	if h.configManager != nil {
		globalSettings, err := h.configManager.Load()
		if err == nil {
			policy = models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy)
		}
	}

	// Layer 2: User settings override global
	if h.userSettingsSvc != nil && userID != "" {
		userSettings, err := h.userSettingsSvc.Get(userID)
		if err == nil && userSettings != nil && userSettings.Filtering.HDRDVPolicy != "" {
			policy = userSettings.Filtering.HDRDVPolicy
		}
	}

	// Layer 3: Client settings override user
	if h.clientSettingsSvc != nil && clientID != "" && userID != "" {
		clientSettings, err := h.clientSettingsSvc.Get(clientID, userID)
		if err == nil && clientSettings != nil && clientSettings.HDRDVPolicy != nil {
			policy = *clientSettings.HDRDVPolicy
			log.Printf("[video] Using client-specific HDR/DV policy: %s", policy)
		}
	}

	// Default to allowing all content
	if policy == "" {
		policy = models.HDRDVPolicyIncludeHDRDV
	}

	return policy
}

// parseDVProfileNumber extracts the profile number from a DV profile string like "dvhe.05.06"
func parseDVProfileNumber(dvProfile string) int {
	parts := strings.Split(dvProfile, ".")
	if len(parts) >= 2 {
		profile, _ := strconv.Atoi(parts[1])
		return profile
	}
	return 0
}

// checkDVPolicyViolation checks if the response contains DV profile 5 which is incompatible
// with the user's "hdr" policy (SDR + HDR only). Returns true if there's a violation.
func (h *VideoHandler) checkDVPolicyViolation(response videoMetadataResponse, profileID, clientID string) (bool, string) {
	hdrDVPolicy := h.getHDRDVPolicy(profileID, clientID)
	if hdrDVPolicy != models.HDRDVPolicyIncludeHDR {
		return false, ""
	}

	// Check all video streams for DV profile 5
	for _, vs := range response.VideoStreams {
		if vs.HasDolbyVision && vs.DolbyVisionProfile != "" {
			dvProfileNum := parseDVProfileNumber(vs.DolbyVisionProfile)
			if dvProfileNum == 5 {
				videoTracef("[video] ProbeVideo: DV profile 5 incompatible with 'hdr' policy (no HDR fallback)")
				return true, vs.DolbyVisionProfile
			}
		}
	}
	return false, ""
}

// ===================== Cropdetect endpoint =====================

type cropDetectResponse struct {
	LetterboxTop    float64 `json:"letterboxTop"`
	LetterboxBottom float64 `json:"letterboxBottom"`
}
