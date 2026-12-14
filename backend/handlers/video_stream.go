package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/streaming"
)

// DetectCredits triggers async credits detection for a video path.
func (h *VideoHandler) DetectCredits(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.HandleOptions(w, r)
		return
	}

	if h.creditsDetector == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "disabled"})
		return
	}

	streamPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if streamPath == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireAllowedExternalPath(w, r, streamPath) {
		return
	}
	if !h.requireLibraryStreamAccess(w, r, streamPath) {
		return
	}

	durationStr := strings.TrimSpace(r.URL.Query().Get("duration"))
	if durationStr == "" {
		http.Error(w, "missing duration parameter", http.StatusBadRequest)
		return
	}
	duration, err := strconv.ParseFloat(durationStr, 64)
	if err != nil || duration <= 0 {
		http.Error(w, "invalid duration parameter", http.StatusBadRequest)
		return
	}

	// Get direct URL for the video
	directProvider, ok := h.streamer.(streaming.DirectURLProvider)
	if !ok {
		http.Error(w, "direct URL not supported for this path", http.StatusNotImplemented)
		return
	}

	directURL, err := directProvider.GetDirectURL(r.Context(), streamPath)
	if err != nil {
		log.Printf("[credits] failed to get direct URL for path=%q: %v", streamPath, err)
		http.Error(w, "failed to resolve video URL", http.StatusInternalServerError)
		return
	}

	h.creditsDetector.DetectAsync(r.Context(), streamPath, directURL, duration)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"status": "detecting"})
}

// GetCreditsStatus returns the cached credits detection result for a video path.
func (h *VideoHandler) GetCreditsStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.HandleOptions(w, r)
		return
	}

	if h.creditsDetector == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "disabled"})
		return
	}

	streamPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if streamPath == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}

	result := h.creditsDetector.Get(streamPath)
	w.Header().Set("Content-Type", "application/json")

	if result == nil {
		if h.creditsDetector.IsInflight(streamPath) {
			json.NewEncoder(w).Encode(map[string]string{"status": "detecting"})
		} else {
			json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
		}
		return
	}

	resp := map[string]interface{}{
		"status":   "complete",
		"detected": result.Detected,
	}
	if result.Detected {
		resp["creditsStartSec"] = result.CreditsStartSec
	}
	json.NewEncoder(w).Encode(resp)
}

// resolveAccountID resolves a profile ID from the request into an account ID.
func (h *VideoHandler) resolveAccountID(r *http.Request) string {
	if h.usersSvc == nil {
		return ""
	}
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		profileID = r.URL.Query().Get("userId")
	}
	if profileID == "" {
		return ""
	}
	if user, ok := h.usersSvc.Get(profileID); ok {
		return user.AccountID
	}
	return ""
}

// UpdateSharePlaybackProgress accepts live playback heartbeats from one-time
// share-link sessions. It updates only in-memory stream tracker state for the
// dashboard and never writes to watch history.
func (h *VideoHandler) UpdateSharePlaybackProgress(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}
	if !auth.IsShareLinkRequest(r) {
		http.Error(w, "share-link session required", http.StatusForbidden)
		return
	}

	var update models.PlaybackProgressUpdate
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		http.Error(w, "invalid progress payload", http.StatusBadRequest)
		return
	}
	if update.MediaType == "" || update.ItemID == "" {
		http.Error(w, "mediaType and itemId are required", http.StatusBadRequest)
		return
	}
	if update.Duration < 0 || update.Position < 0 {
		http.Error(w, "position and duration must be non-negative", http.StatusBadRequest)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	profileName := r.URL.Query().Get("profileName")
	matched := GetStreamTracker().UpdateSharePlaybackProgress(
		profileID,
		profileName,
		update,
	)
	if h.hlsManager != nil {
		matched += h.hlsManager.UpdateSharePlaybackProgress(
			r.URL.Query().Get("sessionId"),
			profileID,
			profileName,
			update,
		)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"matched": matched,
	})
}

// enforceVODStreamLimits applies the global, per-profile and per-account
// concurrent VOD stream limits to a playback request. It writes the rejection
// response and returns false when the request would open a new playback slot
// beyond a limit. Only GET is checked so HEAD metadata probes are never blocked.
func (h *VideoHandler) enforceVODStreamLimits(w http.ResponseWriter, r *http.Request, cleanPath string) bool {
	// Enforce global concurrent stream limit (VOD only).
	if r.Method == http.MethodGet && h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil && globalSettings.Playback.MaxConcurrentStreams > 0 {
			tracker := GetStreamTracker()
			usage, exceeds := tracker.WouldExceedGlobalLimit(r, cleanPath, globalSettings.Playback.MaxConcurrentStreams)
			if exceeds {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"code":           "STREAM_LIMIT_REACHED",
					"message":        fmt.Sprintf("Server stream limit reached (%d/%d)", usage.CurrentStreams, usage.MaxStreams),
					"currentStreams": usage.CurrentStreams,
					"maxStreams":     usage.MaxStreams,
					"scope":          "global",
				})
				return false
			}
		}
	}

	// Enforce per-profile and per-account concurrent stream limits (VOD only).
	// Only check on GET (not HEAD) to avoid blocking metadata probes.
	if r.Method == http.MethodGet && h.usersSvc != nil && h.accountsSvc != nil {
		profileID := r.URL.Query().Get("profileId")
		if profileID == "" {
			profileID = r.URL.Query().Get("userId")
		}
		accountIDForLimit := auth.GetAccountID(r)
		if profileID != "" {
			user, ok := h.usersSvc.Get(profileID)
			if !ok || (!auth.IsMaster(r) && accountIDForLimit != "" && user.AccountID != accountIDForLimit) {
				http.Error(w, "profile not found", http.StatusNotFound)
				return false
			}
			if ok {
				accountIDForLimit = user.AccountID
				// Check per-profile limit first
				if h.userSettingsSvc != nil {
					if settings, err := h.userSettingsSvc.Get(profileID); err == nil && settings != nil {
						if settings.Playback.MaxConcurrentStreams != nil && *settings.Playback.MaxConcurrentStreams > 0 {
							tracker := GetStreamTracker()
							usage, exceeds := tracker.WouldExceedProfileLimit(r, cleanPath, profileID, *settings.Playback.MaxConcurrentStreams)
							if exceeds {
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusTooManyRequests)
								_ = json.NewEncoder(w).Encode(map[string]interface{}{
									"code":           "STREAM_LIMIT_REACHED",
									"message":        fmt.Sprintf("Profile stream limit reached (%d/%d)", usage.CurrentStreams, usage.MaxStreams),
									"currentStreams": usage.CurrentStreams,
									"maxStreams":     usage.MaxStreams,
									"scope":          "profile",
								})
								return false
							}
						}
					}
				}
			}
		}
		// Enforce the authenticated account limit even when optional profile
		// parameters are omitted.
		if accountIDForLimit != "" {
			if account, ok := h.accountsSvc.Get(accountIDForLimit); ok && account.MaxStreams > 0 {
				tracker := GetStreamTracker()
				usage, exceeds := tracker.WouldExceedAccountLimit(r, cleanPath, accountIDForLimit, account.MaxStreams)
				if exceeds {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"code":           "STREAM_LIMIT_REACHED",
						"message":        fmt.Sprintf("Account stream limit reached (%d/%d)", usage.CurrentStreams, usage.MaxStreams),
						"currentStreams": usage.CurrentStreams,
						"maxStreams":     usage.MaxStreams,
						"scope":          "account",
					})
					return false
				}
			}
		}
	}
	return true
}

// StreamVideo serves registered streams via the local provider.
func (h *VideoHandler) StreamVideo(w http.ResponseWriter, r *http.Request) {
	// Handle OPTIONS requests for CORS
	if r.Method == http.MethodOptions {
		h.HandleOptions(w, r)
		return
	}

	// Only allow GET and HEAD
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Get the file path from query parameter
	filePath := r.URL.Query().Get("path")
	if filePath == "" {
		http.Error(w, "Missing path parameter", http.StatusBadRequest)
		return
	}

	// Clean the path: remove /webdav/ prefix but preserve the leading slash for NZB paths
	cleanPath := filePath
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}
	if !h.requireLibraryStreamAccess(w, r, cleanPath) {
		return
	}

	// A playback stopped from the dashboard loses its stream even when the
	// player ignores the heartbeat stop (older native builds): its next range
	// request is refused.
	if GetStreamTracker().PlaybackBlocked(r) {
		log.Printf("[video] refusing stream for stopped playback path=%s", cleanPath)
		http.Error(w, "Playback stopped", http.StatusGone)
		return
	}

	if !h.enforceVODStreamLimits(w, r, cleanPath) {
		return
	}

	// Determine whether transmuxing is desired and possible
	ext := detectContainerExt(cleanPath)
	target := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("target")))
	outputContainer := dlnaStreamProfileFromRequest(r).container()
	shouldTransmux, overrideTransmux, _ := h.shouldTransmux(r, cleanPath, ext)
	if parseDLNAStreamProfile(r.URL.Query().Get("dlnaProfile")) == dlnaProfileAVCTS && (h.videoTranscodingDisabled() || h.audioTranscodingDisabled()) {
		// The avc-ts profile is an H.264/AC-3 encode for legacy DLNA renderers.
		http.Error(w, "transcoding is disabled on this server; this renderer needs H.264 with AC-3", http.StatusUnprocessableEntity)
		return
	}
	forceAAC := target == "web" || target == "browser"
	// Check global setting for forced AAC transcoding (for Bluetooth compatibility)
	if !forceAAC && h.configManager != nil {
		if settings, err := h.configManager.Load(); err == nil {
			forceAAC = settings.Playback.ForceAACTranscoding
		}
	}
	rangeHeader := strings.TrimSpace(r.Header.Get("Range"))
	rangeSummary := rangeHeader
	if rangeSummary == "" {
		rangeSummary = "full"
	}

	// Debug logging for troubleshooting
	videoTracef("[video] request path=%q clean=%q method=%s target=%q range=%s transmux=%t provider=%t", filePath, cleanPath, r.Method, target, rangeSummary, shouldTransmux, h.streamer != nil)

	// Additional detailed logging for range requests (seek operations)
	if rangeHeader != "" {
		videoTracef("[video] SEEK REQUEST detected: range=%q path=%q method=%s", rangeHeader, cleanPath, r.Method)
	}

	if shouldTransmux {
		if h.streamer == nil {
			http.Error(w, "stream provider not configured", http.StatusServiceUnavailable)
			return
		}

		// For transmux streams, ignore range requests and serve full stream
		// Transmuxed streams don't support seeking due to the real-time transcoding pipeline
		if rangeHeader != "" {
			log.Printf("[video] Ignoring range request for transmux stream (seeking not supported) - range=%q path=%q", rangeHeader, cleanPath)
			// Clear the range header so streamWithTransmuxProvider serves the full stream
			r.Header.Del("Range")
		}

		handled, err := h.streamWithTransmuxProvider(w, r, cleanPath, forceAAC, overrideTransmux, outputContainer)
		if handled {
			if err != nil {
				log.Printf("[video] provider transmux error for %q: %v", cleanPath, err)
			}
			return
		}

		if err != nil {
			log.Printf("[video] provider transmux unavailable for %q: %v", cleanPath, err)
		}
	}

	if h.streamer == nil {
		http.Error(w, "stream provider not configured", http.StatusServiceUnavailable)
		return
	}

	handled, err := h.streamViaProvider(w, r, cleanPath)
	if handled {
		if err != nil {
			log.Printf("[video] provider error for %q: %v", cleanPath, err)
		}
		return
	}

	http.Error(w, "stream not found", http.StatusNotFound)
}
