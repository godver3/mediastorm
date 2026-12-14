package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/internal/auth"
	"novastream/internal/requestsecurity"
	"novastream/internal/transcodepolicy"

	"github.com/gorilla/mux"
)

// StartLiveHLSSession creates a new HLS session for live TV streams
func (h *VideoHandler) StartLiveHLSSession(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	liveURL := r.URL.Query().Get("url")
	if liveURL == "" {
		http.Error(w, "missing url parameter", http.StatusBadRequest)
		return
	}

	// Provider resolution below may replace liveURL; share links are bound to this one.
	requestedURL := liveURL

	// Validate URL scheme
	if !strings.HasPrefix(liveURL, "http://") && !strings.HasPrefix(liveURL, "https://") {
		http.Error(w, "invalid url scheme", http.StatusBadRequest)
		return
	}
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if !requireLiveStreamProfile(w, r, h.usersSvc) {
		return
	}
	// A channel stopped from the dashboard can't be tuned again for the block
	// window, so a player's automatic retune gives up with this message.
	if GetStreamTracker().PlaybackBlocked(r) {
		log.Printf("[video] refusing live tune for stopped playback profile=%s", profileID)
		writeLivePlaybackStopped(w)
		return
	}
	hdHomeRunInput, authorizeErr := authorizeLiveStreamURL(r, liveURL, h.configManager, h.liveChannels)
	if authorizeErr != nil {
		http.Error(w, "external media URL is not allowed", http.StatusBadRequest)
		return
	}
	profileName := strings.TrimSpace(r.URL.Query().Get("profileName"))
	if profileName == "" && profileID != "" && h.usersSvc != nil {
		if user, ok := h.usersSvc.Get(profileID); ok {
			profileName = user.Name
		}
	}
	mediaMetadata := parseStreamMediaMetadata(r)
	target := h.resolveLiveStreamTargetForSource(profileID, r.URL.Query().Get("sourceId"))

	// A channel another session already streams (the guide's preview) takes no new provider
	// slot: the direct stream joins that connection (liveUpstreamHub.Join).
	shareAlias := liveShareAlias(r.URL.Query().Get("sourceId"), requestedURL, r.URL.Query().Get("stremioStreamIndex"))
	admissionKey := liveUpstreamShareKey(liveURL, LiveTuningSettings{ProxyURL: target.ProxyURL})
	joinsShared := sharedLiveUpstreams.Streaming(admissionKey, shareAlias)
	// The slot is reserved now, under the admission lock, so a tune racing this one sees it.
	// An HLS tune drops the reservation once its session exists; a direct tune hands it to
	// the stream the client opens (liveSlot), which takes it over.
	usage, admitted, reservationID := h.admitLiveTune(target, admissionKey, joinsShared, profileID, profileName)
	keepReservation := false
	defer func() {
		if !keepReservation {
			liveDirectStreams.remove(reservationID)
		}
	}()
	if !admitted {
		writeLiveStreamLimitReached(w, target, usage)
		return
	}

	var providerRequestHeaders map[string]string
	if normalizeLiveProvider(target.Provider) == "stalker" {
		channelID := strings.TrimSpace(r.URL.Query().Get("channelId"))
		resolvedURL, headers, resolveErr := resolveStalkerChannel(r.Context(), target.Stalker, channelID)
		if resolveErr != nil {
			log.Printf("[video] failed to resolve Stalker channel %q: %v", channelID, resolveErr)
			http.Error(w, "failed to resolve live stream", http.StatusBadGateway)
			return
		}
		liveURL = resolvedURL
		hdHomeRunInput = false
		providerRequestHeaders = headers
		if !h.requireAllowedExternalPath(w, r, liveURL) {
			return
		}
	}

	// A client asking for timeshift gets an HLS session that keeps the admin's window
	// (hls_live_timeshift.go); with timeshift off it is an ordinary tune.
	timeshiftWindow := time.Duration(0)
	forcesTimeshift, sessionTimeshift := liveStartTimeshiftRequest(r.URL.Query())
	if forcesTimeshift {
		timeshiftWindow = h.liveTimeshiftWindow()
	}
	forceHLS := timeshiftWindow > 0 ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "hls") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("target")), "web") ||
		(hdHomeRunInput && strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("target")), "cast"))

	// Determine stream format (default to "hls")
	streamFormat := target.StreamFormat
	if streamFormat == "" {
		streamFormat = "hls"
	}
	// iOS Safari/WebKit cannot play the endless chunked MP4 that direct mode
	// produces via <video src> (fails with MEDIA_ERR_SRC_NOT_SUPPORTED). Clients
	// that explicitly request this HLS endpoint also need the managed HLS path
	// instead of the direct live proxy. HDHomeRun's raw transport stream needs
	// the compatibility HLS transcode for Cast, even when configured direct.
	if streamFormat == "direct" && forceHLS {
		log.Printf("[video] forcing HLS for live client (source configured direct) url=%s", requestsecurity.URLForLog(liveURL))
		streamFormat = "hls"
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	// Direct mode: return a proxy URL using the existing /live/stream endpoint
	if streamFormat == "direct" {
		proxyParams := url.Values{}
		if profileID != "" {
			proxyParams.Set("profileId", profileID)
		}
		if profileName != "" {
			proxyParams.Set("profileName", profileName)
		}
		for _, key := range []string{"sourceId", "channelId"} {
			if value := strings.TrimSpace(r.URL.Query().Get(key)); value != "" {
				proxyParams.Set(key, value)
			}
		}
		if clientID := requestClientID(r); clientID != "" {
			proxyParams.Set("clientId", clientID)
		}
		if reservationID != "" {
			proxyParams.Set("liveSlot", reservationID)
			keepReservation = true
		}
		if targetParam := strings.TrimSpace(r.URL.Query().Get("target")); targetParam != "" {
			proxyParams.Set("target", targetParam)
		}
		// The output container of a transmuxed live stream (see liveTransmuxOutput).
		if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("container")), "ts") {
			proxyParams.Set("container", "ts")
		}
		if streamIndex := strings.TrimSpace(r.URL.Query().Get("stremioStreamIndex")); streamIndex != "" {
			proxyParams.Set("stremioStreamIndex", streamIndex)
		}
		addStreamMediaMetadataParams(proxyParams, mediaMetadata)

		directURL := ""
		if normalizeLiveProvider(target.Provider) == "stalker" {
			ticket := h.registerLiveDirectTarget(liveDirectTarget{
				URL:            liveURL,
				ProxyURL:       target.ProxyURL,
				RequestHeaders: providerRequestHeaders,
				AccountID:      auth.GetAccountID(r),
				Provider:       target.Provider,
				BucketKey:      target.BucketKey,
				ShareAlias:     shareAlias,
				BucketName:     target.BucketName,
				MaxStreams:     target.MaxStreams,
				ProfileID:      profileID,
				ProfileName:    profileName,
				Reservation:    reservationID,
			})
			directURL = fmt.Sprintf("/video/live-direct/%s/stream.ts", ticket)
			if encoded := encodePlayerQuery(proxyParams); encoded != "" {
				directURL += "?" + encoded
			}
		} else {
			proxyParams.Set("url", liveURL)
			directURL = fmt.Sprintf("/live/stream?%s", encodePlayerQuery(proxyParams))
		}

		log.Printf("[video] live session using direct proxy for URL: %s (provider=%s profile=%s)", requestsecurity.URLForLog(liveURL), target.Provider, profileID)

		response := map[string]interface{}{
			"streamUrl": directURL,
			"isLive":    true,
			"isDirect":  true,
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			log.Printf("[video] failed to encode direct live session response: %v", err)
		}
		return
	}

	// A client that keeps its own window on a direct stream (the native Apple apps) asks for
	// the session's only when the tune turns out to be one.
	if timeshiftWindow == 0 && sessionTimeshift {
		timeshiftWindow = h.liveTimeshiftWindow()
	}

	// HLS mode: create a segmented HLS session
	selectedStremioStreamIndex := parseOptionalStremioStreamIndex(r.URL.Query().Get("stremioStreamIndex"))
	stremioRequestHeaders := providerRequestHeaders
	stremioHLSInput := false
	resolvedStremioIndex := -1
	var availableStremioIndexes []int
	if resolved, err := resolveStremioLiveStreamResource(r.Context(), liveURL, target.ProxyURL, selectedStremioStreamIndex); err != nil {
		log.Printf("[video] failed to resolve stremio live HLS stream %q: %v", requestsecurity.URLForLog(liveURL), err)
		http.Error(w, "failed to resolve live stream", http.StatusBadGateway)
		return
	} else {
		stremioRequestHeaders = resolved.RequestHeaders
		stremioHLSInput = resolved.IsHLS
		resolvedStremioIndex = resolved.Index
		availableStremioIndexes = resolved.AvailableIndexes
		if resolved.URL != liveURL {
			log.Printf("[video] resolved stremio live HLS stream resource: %s -> %s", requestsecurity.URLForLog(liveURL), requestsecurity.URLForLog(resolved.URL))
			liveURL = resolved.URL
			hdHomeRunInput = false
		}
	}
	if !hdHomeRunInput && !h.requireAllowedExternalPath(w, r, liveURL) {
		return
	}

	log.Printf("[video] creating live HLS session for URL: %s (provider=%s bucket=%s profile=%s)", requestsecurity.URLForLog(liveURL), target.Provider, target.BucketKey, profileID)

	tuning := LiveTuningSettings{
		ProbeSizeMB:        target.ProbeSizeMB,
		AnalyzeDurationSec: target.AnalyzeDurationSec,
		LowLatency:         target.LowLatency,
		ProxyURL:           target.ProxyURL,
		RequestHeaders:     stremioRequestHeaders,
		ShareAlias:         shareAlias,
		ForceHLSInput:      stremioHLSInput,
		HDHomeRunInput:     hdHomeRunInput,
		// Multiscreen and the HLS fallback ask for format=hls and play it in AVPlayer.
		EncodeMPEG2Video: hdHomeRunInput && strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "hls"),
		TimeshiftWindow:  timeshiftWindow,
		WebVideoCopy:     parseOptionalBool(r.URL.Query().Get("videoCopy")),
		// timeshiftBacklog=0: the window only from the tune-in on (no backlog).
		NoTimeshiftBacklog: strings.TrimSpace(r.URL.Query().Get("timeshiftBacklog")) == "0",
	}
	// The Jellyfin bridge's own switches may allow what the server-wide ones refuse (only an
	// in-process caller can set this).
	allow := transcodepolicy.From(r.Context())
	tuning.AllowVideoEncode, tuning.AllowAudioEncode = allow.Video, allow.Audio
	playbackTarget := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("target")))
	clientID := requestClientID(r)
	liveCCEnabled := h.liveClosedCaptionExtractionEnabled(profileID, clientID)
	session, err := h.hlsManager.CreateLiveSession(r.Context(), liveURL, target.Provider, target.BucketKey, profileID, profileName, getClientIP(r), playbackTarget, tuning, liveCCEnabled)
	if err != nil {
		log.Printf("[video] failed to create live HLS session: %v", err)
		http.Error(w, fmt.Sprintf("failed to create live HLS session: %v", err), http.StatusInternalServerError)
		return
	}
	// The direct stream for this channel finds the session's provider connection through the
	// channel as asked for, since Stalker and Stremio resolve to a fresh URL on every tune.
	sharedLiveUpstreams.Alias(shareAlias, session.LiveUpstreamKey)
	session.mu.Lock()
	session.MediaMetadata = mediaMetadata
	session.ClientID = clientID
	if requestedURL != liveURL {
		session.RequestedSource = requestedURL
	}
	session.mu.Unlock()

	response := map[string]interface{}{
		"sessionId":   session.ID,
		"playlistUrl": fmt.Sprintf("/video/hls/%s/stream.m3u8", session.ID),
		"isLive":      true,
		// CC detection runs async — frontend polls /video/hls/{id}/cc-status
		// Include initial state (always false at creation time since detection is background)
		"hasClosedCaptions": false,
		// Nonzero when this session keeps a timeshift window (asked for with timeshift=1).
		"timeshiftWindowSeconds": int(timeshiftWindow.Seconds()),
	}
	if resolvedStremioIndex >= 0 {
		response["stremioStreamIndex"] = resolvedStremioIndex
		response["stremioStreamIndexes"] = availableStremioIndexes
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("[video] failed to encode live HLS session response: %v", err)
	}

	log.Printf("[video] created live HLS session %s", session.ID)
}

// liveTimeshiftWindow is the admin's live pause / rewind window, 0 when off.
// liveStartTimeshiftRequest reads a live start's timeshift ask. "timeshift" wants a window and
// so an HLS session even from a direct source (Android TV, web). "sessionTimeshift" wants one
// only if the tune is an HLS session anyway, leaving a direct source direct.
func liveStartTimeshiftRequest(query url.Values) (forcing, ifSession bool) {
	return parseOptionalBool(query.Get("timeshift")), parseOptionalBool(query.Get("sessionTimeshift"))
}

func (h *VideoHandler) liveTimeshiftWindow() time.Duration {
	if h == nil || h.configManager == nil {
		return 0
	}
	settings, err := h.configManager.Load()
	if err != nil {
		return 0
	}
	return settings.Live.TimeshiftWindow()
}

// encodePlayerQuery uses percent encoding for spaces because the player preserves
// bare plus signs as literal characters while normalizing routed playback URLs.
func encodePlayerQuery(values url.Values) string {
	return strings.ReplaceAll(values.Encode(), "+", "%20")
}

// GetLiveUsage returns current live stream usage and limits for the selected provider.
func (h *VideoHandler) GetLiveUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	target := h.resolveLiveStreamTargetForSource(profileID, r.URL.Query().Get("sourceId"))
	usage := h.buildLiveUsageSummary(target)
	_ = json.NewEncoder(w).Encode(usage)
}

// GetStreamUsage returns current VOD stream usage for the requesting profile's account.
func (h *VideoHandler) GetStreamUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	tracker := GetStreamTracker()
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))

	// Try per-profile limit
	if profileID != "" && h.userSettingsSvc != nil {
		if settings, err := h.userSettingsSvc.Get(profileID); err == nil && settings != nil {
			if settings.Playback.MaxConcurrentStreams != nil && *settings.Playback.MaxConcurrentStreams > 0 {
				usage := tracker.GetProfileStreamUsage(profileID, *settings.Playback.MaxConcurrentStreams)
				_ = json.NewEncoder(w).Encode(usage)
				return
			}
		}
	}

	// Try per-account limit
	if profileID != "" && h.usersSvc != nil && h.accountsSvc != nil {
		if user, ok := h.usersSvc.Get(profileID); ok {
			if account, ok := h.accountsSvc.Get(user.AccountID); ok && account.MaxStreams > 0 {
				usage := tracker.GetAccountStreamUsage(user.AccountID, account.MaxStreams)
				_ = json.NewEncoder(w).Encode(usage)
				return
			}
		}
	}

	// Try global limit
	if h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil && globalSettings.Playback.MaxConcurrentStreams > 0 {
			total := tracker.CountPlaybackSlots()
			max := globalSettings.Playback.MaxConcurrentStreams
			available := max - total
			if available < 0 {
				available = 0
			}
			_ = json.NewEncoder(w).Encode(StreamUsageSummary{
				CurrentStreams:   total,
				MaxStreams:       max,
				AvailableStreams: available,
				AtLimit:          total >= max,
			})
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// ServeHLSPlaylist serves the HLS playlist for a session
func (h *VideoHandler) ServeHLSPlaylist(w http.ResponseWriter, r *http.Request) {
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

	h.hlsManager.ServePlaylist(w, r, sessionID)
}

// ServeHLSMasterPlaylist serves the cast-oriented HLS master playlist for a session.
func (h *VideoHandler) ServeHLSMasterPlaylist(w http.ResponseWriter, r *http.Request) {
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

	h.hlsManager.ServeMasterPlaylist(w, r, sessionID)
}
