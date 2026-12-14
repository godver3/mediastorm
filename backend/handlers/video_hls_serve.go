package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"novastream/internal/requestsecurity"
	"novastream/models"

	"github.com/gorilla/mux"
)

// ServeHLSSegment serves an HLS segment for a session
func (h *VideoHandler) ServeHLSSegment(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]
	segmentName := vars["segment"]

	if sessionID == "" || segmentName == "" {
		http.Error(w, "missing session ID or segment name", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	h.hlsManager.ServeSegment(w, r, sessionID, segmentName)
}

// ServeHLSSubtitles serves the sidecar VTT subtitle file for an HLS session
func (h *VideoHandler) ServeHLSSubtitles(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]

	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	h.hlsManager.ServeSubtitles(w, r, sessionID)
}

// ServeHLSSubtitlePlaylist serves the subtitle rendition playlist for a session.
func (h *VideoHandler) ServeHLSSubtitlePlaylist(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]
	trackStr := vars["track"]

	if sessionID == "" || trackStr == "" {
		http.Error(w, "missing session ID or subtitle track", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	track, err := strconv.Atoi(trackStr)
	if err != nil || track < 0 {
		http.Error(w, "invalid subtitle track", http.StatusBadRequest)
		return
	}

	h.hlsManager.ServeSubtitlePlaylist(w, r, sessionID, track)
}

// ServeHLSSubtitleTrack serves a specific HLS subtitle sidecar track.
func (h *VideoHandler) ServeHLSSubtitleTrack(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]
	trackStr := vars["track"]

	if sessionID == "" || trackStr == "" {
		http.Error(w, "missing session ID or subtitle track", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	track, err := strconv.Atoi(trackStr)
	if err != nil || track < 0 {
		http.Error(w, "invalid subtitle track", http.StatusBadRequest)
		return
	}

	h.hlsManager.ServeSubtitleTrack(w, r, sessionID, track, true)
}

// ServeHLSLiveCaptions serves the WebVTT captions extracted from EIA-608 CC for a live session
func (h *VideoHandler) ServeHLSLiveCaptions(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]

	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	h.hlsManager.ServeLiveCaptions(w, r, sessionID)
}

// GetHLSLiveCCStatus returns the CC detection status for a live session
func (h *VideoHandler) GetHLSLiveCCStatus(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]

	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	h.hlsManager.ServeLiveCCStatus(w, r, sessionID)
}

// KeepAliveHLSSession extends the idle timeout for a paused HLS session
func (h *VideoHandler) KeepAliveHLSSession(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]

	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	h.hlsManager.KeepAlive(w, r, sessionID)
}

// ForceLiveEncodeHLSSession switches a web live session from copying the channel's video to
// encoding it (POST /video/hls/{sessionID}/live-encode), for a browser that cannot decode the copy.
func (h *VideoHandler) ForceLiveEncodeHLSSession(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}
	sessionID := mux.Vars(r)["sessionID"]
	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}
	switched, encodedFrom, err := h.hlsManager.ForceLiveVideoEncode(sessionID)
	switch {
	case errors.Is(err, errLiveEncodeNoSession):
		http.Error(w, "session not found", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// encodedFrom: a playlist whose media sequence starts here or later lists only encoded segments.
	_ = json.NewEncoder(w).Encode(map[string]any{"switched": switched, "encodedFrom": encodedFrom})
}

// StopHLSSession explicitly stops and cleans up an HLS session.
// Called by the frontend when the player exits to immediately free resources.
func (h *VideoHandler) StopHLSSession(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]

	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	log.Printf("[hls] explicit stop requested for session %s", sessionID)
	h.hlsManager.CleanupSession(sessionID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"stopped":true}`))
}

// GetHLSSessionStatus returns the current status of an HLS session
// Used by the frontend to poll for errors during playback
func (h *VideoHandler) GetHLSSessionStatus(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]

	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	h.hlsManager.GetSessionStatus(w, r, sessionID)
}

// SeekHLSSession seeks within an existing HLS session by restarting transcoding from a new offset
// This is faster than creating a new session since it reuses the existing session structure
func (h *VideoHandler) SeekHLSSession(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]

	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	if !h.requireHLSSessionAccess(w, r, sessionID) {
		return
	}

	h.hlsManager.Seek(w, r, sessionID)
}

// Shutdown gracefully shuts down the video handler and cleans up resources
func (h *VideoHandler) Shutdown() {
	if h.hlsManager != nil {
		log.Printf("[video] shutting down HLS manager")
		h.hlsManager.Shutdown()
	}
}

// ConfigureLocalWebDAVAccess passes local WebDAV connection info to the HLS manager
// and stores it for ffprobe seekable access on usenet paths.
func (h *VideoHandler) ConfigureLocalWebDAVAccess(baseURL, prefix, username, password string) {
	if h == nil {
		return
	}

	// Store locally for ffprobe WebDAV URL building and localhost media access.
	base := strings.TrimSpace(baseURL)
	if base != "" {
		if localParsed, err := url.Parse(base); err == nil {
			localParsed.User = nil
			localParsed.Path = ""
			localParsed.RawQuery = ""
			localParsed.Fragment = ""

			h.webdavMu.Lock()
			h.localBaseURL = strings.TrimRight(localParsed.String(), "/")
			h.webdavMu.Unlock()
		}

		if parsed, err := url.Parse(base); err == nil {
			if username != "" {
				parsed.User = url.UserPassword(username, password)
			}
			parsed.Path = ""
			parsed.RawQuery = ""
			parsed.Fragment = ""

			h.webdavMu.Lock()
			h.webdavBaseURL = strings.TrimRight(parsed.String(), "/")
			h.webdavPrefix = "/" + strings.Trim(prefix, "/")
			h.webdavMu.Unlock()

			log.Printf("[video] configured WebDAV access for ffprobe: base=%q prefix=%q", requestsecurity.URLForLog(h.webdavBaseURL), h.webdavPrefix)
		}
	}

	// Pass to HLS manager as well
	if h.hlsManager != nil {
		h.hlsManager.ConfigureLocalWebDAVAccess(baseURL, prefix, username, password)
	}

	// Pass to subtitle extract manager as well
	if h.subtitleExtractManager != nil {
		h.subtitleExtractManager.ConfigureLocalWebDAVAccess(baseURL, prefix, username, password)
	}
}

func (h *VideoHandler) SetLocalBaseURL(baseURL string) {
	if h == nil {
		return
	}
	base := strings.TrimSpace(baseURL)
	if base == "" {
		return
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return
	}
	parsed.User = nil
	parsed.Path = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	h.webdavMu.Lock()
	h.localBaseURL = strings.TrimRight(parsed.String(), "/")
	h.webdavMu.Unlock()
}

// GetHLSManager returns the HLS manager for admin/monitoring purposes.
func (h *VideoHandler) GetHLSManager() *HLSManager {
	if h == nil {
		return nil
	}
	return h.hlsManager
}

// GetStreamPoolStats returns current stream pool memory and slot stats.
func (h *VideoHandler) GetStreamPoolStats() PoolStats {
	if h == nil || h.streamPool == nil {
		return PoolStats{}
	}
	return h.streamPool.Stats()
}

func (h *VideoHandler) resolveLiveStreamTarget(profileID string) liveStreamTarget {
	return h.resolveLiveStreamTargetForSource(profileID, "")
}

func (h *VideoHandler) resolveLiveStreamTargetForSource(profileID, sourceID string) liveStreamTarget {
	if h == nil || h.configManager == nil {
		return liveStreamTarget{Provider: "m3u", MaxStreams: 0, BucketKey: "m3u:default", BucketName: "M3U shared"}
	}

	settings, err := h.configManager.Load()
	if err != nil {
		return liveStreamTarget{Provider: "m3u", MaxStreams: 0, BucketKey: "m3u:default", BucketName: "M3U shared"}
	}
	var userSettings *models.UserSettings
	if profileID != "" && h.userSettingsSvc != nil {
		if us, userErr := h.userSettingsSvc.Get(profileID); userErr == nil && us != nil {
			userSettings = us
		}
	}
	targets := resolveProfileLiveStreamTargets(settings, profileID, userSettings, liveAccountForProfile(h.usersSvc, profileID))
	return pickLiveStreamTarget(targets, sourceID)
}

func (h *VideoHandler) buildLiveUsageSummary(target liveStreamTarget) LiveUsageSummary {
	var hls *HLSManager
	if h != nil {
		hls = h.hlsManager
	}
	current, _ := liveBucketUsage(collectLiveSlots(hls, h.liveRecordingResolver()), target, "")
	return liveUsageSummaryFor(target, current)
}

// admitLiveTune checks target's provider limit and, when the tune may go
// ahead, reserves its slot. A tune that joins a connection already open on
// this channel takes no new slot and is always admitted.
func (h *VideoHandler) admitLiveTune(target liveStreamTarget, upstreamKey string, joinsShared bool, profileID, profileName string) (LiveUsageSummary, bool, string) {
	var hls *HLSManager
	if h != nil {
		hls = h.hlsManager
	}
	liveAdmissionMu.Lock()
	defer liveAdmissionMu.Unlock()
	current, held := liveBucketUsage(collectLiveSlots(hls, h.liveRecordingResolver()), target, upstreamKey)
	usage := liveUsageSummaryFor(target, current)
	if target.MaxStreams > 0 && usage.AtLimit && !joinsShared && !held {
		return usage, false, ""
	}
	id := liveDirectStreams.reserve(liveDirectEntry{
		Provider: target.Provider, BucketKey: target.BucketKey, UpstreamKey: upstreamKey,
		ProfileID: profileID, ProfileName: profileName,
	})
	return usage, true, id
}

func (h *VideoHandler) liveRecordingResolver() liveRecordingResolver {
	if h == nil || h.configManager == nil {
		return nil
	}
	return newLiveRecordingResolver(h.configManager, h.usersSvc, h.userSettingsSvc)
}
