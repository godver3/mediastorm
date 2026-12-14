package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"

	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/streaming"
)

// StartHLSSession creates a new HLS transcoding session for Dolby Vision content
func (h *VideoHandler) StartHLSSession(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	path := r.URL.Query().Get("path")
	path = resolveScopedPlaybackPath(r, path)
	if path == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireAllowedExternalPath(w, r, path) {
		return
	}

	// Clean the path
	cleanPath := path
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}
	if !h.requireLibraryStreamAccess(w, r, cleanPath) {
		return
	}
	// An HLS session is a playback like a proxied stream; it takes a VOD slot
	// (hlsVODPlaybackSlots). A restart of the same playback keeps its slot.
	if !h.enforceVODStreamLimits(w, r, cleanPath) {
		return
	}

	// Check for Dolby Vision and HDR10 flags
	hasDV := r.URL.Query().Get("dv") == "true"
	dvProfile := r.URL.Query().Get("dvProfile")
	hasHDR := r.URL.Query().Get("hdr") == "true"
	forceAAC := r.URL.Query().Get("forceAAC") == "true"
	castMode := r.URL.Query().Get("cast") == "true"
	playbackTarget := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("target")))
	castProfile := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("castProfile")))
	if castMode && isDirectCastTarget(playbackTarget, castProfile) {
		playbackTarget = "cast-direct"
	}

	var castReceiverHost string
	if castMode {
		if ip := net.ParseIP(strings.TrimSpace(r.URL.Query().Get("castDeviceIp"))); ip != nil {
			castReceiverHost = ip.String()
		}
	}

	durationHint := 0.0
	if durationParam := strings.TrimSpace(r.URL.Query().Get("durationHint")); durationParam != "" {
		if parsed, err := strconv.ParseFloat(durationParam, 64); err == nil {
			durationHint = parsed
		}
	}
	// Check global setting for forced AAC transcoding (for Bluetooth compatibility)
	if !forceAAC && h.configManager != nil {
		if settings, err := h.configManager.Load(); err == nil {
			forceAAC = settings.Playback.ForceAACTranscoding
		}
	}
	// Check both "startOffset" (frontend) and "start" (legacy) parameter names
	startParam := strings.TrimSpace(r.URL.Query().Get("startOffset"))
	if startParam == "" {
		startParam = strings.TrimSpace(r.URL.Query().Get("start"))
	}

	if hasDV && isDolbyVisionProfile7(dvProfile) {
		videoTracef("[video] Dolby Vision profile 7 detected for path=%q; falling back to HDR10-only HLS output", cleanPath)
		hasDV = false
		dvProfile = ""
		hasHDR = true // DV Profile 7 has HDR10 base layer
	}

	startSeconds := 0.0
	if startParam != "" {
		if parsed, err := strconv.ParseFloat(startParam, 64); err == nil && parsed >= 0 {
			startSeconds = parsed
		} else {
			log.Printf("[video] invalid start offset %q for HLS session; defaulting to 0", startParam)
		}
	}

	// Support percentage-based resume (from Trakt imports where real duration is unknown).
	// If startPercent is provided and startOffset is not, probe the file duration and compute.
	if startSeconds == 0 {
		if pctParam := strings.TrimSpace(r.URL.Query().Get("startPercent")); pctParam != "" {
			if pct, err := strconv.ParseFloat(pctParam, 64); err == nil && pct > 0 && pct < 100 {
				if dur, err := h.hlsManager.probeDuration(r.Context(), cleanPath); err == nil && dur > 0 {
					startSeconds = (pct / 100) * dur
					videoTracef("[video] Resolved startPercent=%.1f%% to startOffset=%.1fs (duration=%.1fs)", pct, startSeconds, dur)
				}
			}
		}
	}

	// Parse selected audio/subtitle track indices
	audioTrackIndex := -1 // -1 means use default (all tracks or first track)
	audioParam := strings.TrimSpace(r.URL.Query().Get("audioTrack"))
	if audioParam != "" {
		if parsed, err := strconv.Atoi(audioParam); err == nil && parsed >= 0 {
			audioTrackIndex = parsed
			videoTracef("[video] HLS session requested audio track: %d", audioTrackIndex)
		}
	}

	subtitleTrackIndex := -1 // -1 means no subtitles
	subtitleParam := strings.TrimSpace(r.URL.Query().Get("subtitleTrack"))
	if subtitleParam != "" {
		if parsed, err := strconv.Atoi(subtitleParam); err == nil && parsed >= 0 {
			subtitleTrackIndex = parsed
			videoTracef("[video] HLS session requested subtitle track: %d", subtitleTrackIndex)
		}
	}

	// Extract profile info from query params
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		profileID = r.URL.Query().Get("userId")
	}
	profileName := r.URL.Query().Get("profileName")
	mediaMetadata := parseStreamMediaMetadata(r)

	// Get clientID from query param or header
	clientID := r.URL.Query().Get("clientId")
	if clientID == "" {
		clientID = r.Header.Get("X-Client-ID")
	}

	// Check DV profile compatibility with user's HDR/DV policy
	if hasDV && dvProfile != "" {
		hdrDVPolicy := h.getHDRDVPolicy(profileID, clientID)
		if hdrDVPolicy == models.HDRDVPolicyIncludeHDR {
			// Parse DV profile number from format like "dvhe.05.06"
			dvProfileNum := parseDVProfileNumber(dvProfile)
			if dvProfileNum == 5 {
				log.Printf("[video] DV profile 5 incompatible with 'hdr' policy (no HDR fallback) for path=%q", cleanPath)
				http.Error(w, "DV_PROFILE_INCOMPATIBLE: profile 5 has no HDR fallback layer", http.StatusBadRequest)
				return
			}
			// Strip DV metadata for profiles 7/8 when policy is "hdr"
			// Use HDR10 base layer for safe playback on non-DV devices
			if dvProfileNum == 7 || dvProfileNum == 8 {
				log.Printf("[video] HDRDVPolicy 'hdr': stripping DV metadata for profile %d, using HDR10 base layer for path=%q", dvProfileNum, cleanPath)
				hasDV = false
				dvProfile = ""
				hasHDR = true
			}
		}
	}

	// For warm start sessions, probe for the actual keyframe position FFmpeg will seek to
	// BEFORE creating the session. Native clients need this so video and sidecar subtitles
	// share the same keyframe anchor.
	//
	// Web/browser is different: in-session /seek intentionally skips this probe and works,
	// while create-with-probed-offset has been observed to buffer HLS segments without ever
	// reaching canplay (MSE stuck). Match the working seek path for web warm starts.
	transcodingOffset := startSeconds
	if startSeconds > 0 {
		if isWebBrowserPlaybackTarget(playbackTarget) || playbackTarget == "web-stable" {
			videoTracef("[video] web warm start: skipping keyframe probe (match seek path) start=%.3fs", startSeconds)
		} else {
			keyframePos := h.hlsManager.probeKeyframePosition(r.Context(), cleanPath, startSeconds)
			transcodingOffset = keyframePos
			videoTracef("[video] warm start: probed keyframe position %.3fs (requested %.3fs, delta %.3fs)",
				keyframePos, startSeconds, keyframePos-startSeconds)
		}
	}

	videoTracef("[video] creating HLS session for path=%q dv=%v dvProfile=%q hdr=%v start=%.3fs transcodingOffset=%.3fs audioTrack=%d subtitleTrack=%d",
		cleanPath, hasDV, dvProfile, hasHDR, startSeconds, transcodingOffset, audioTrackIndex, subtitleTrackIndex)

	createCtx := withHLSClientCaps(r.Context(), parseHLSClientCaps(r.URL.Query().Get("clientCaps")))
	session, err := h.hlsManager.CreateSession(createCtx, cleanPath, path, hasDV, dvProfile, hasHDR, forceAAC, startSeconds, transcodingOffset, audioTrackIndex, subtitleTrackIndex, profileID, profileName, getClientIP(r), castMode, "", playbackTarget, durationHint, castReceiverHost)
	if err != nil {
		log.Printf("[video] failed to create HLS session: %v", err)
		if errors.Is(err, streaming.ErrStaleTorrent) {
			http.Error(w, "debrid torrent expired or deleted — please re-resolve", http.StatusGone)
		} else if errors.Is(err, errExternalStreamPlaceholder) {
			h.invalidatePrequeuesForFailedPath(path)
			http.Error(w, "external stream expired — please re-resolve", http.StatusGone)
		} else if errors.Is(err, errTranscodingDisabled) {
			// Definitive for this stream: retrying cannot copy it either.
			http.Error(w, fmt.Sprintf("failed to create HLS session: %v", err), http.StatusUnprocessableEntity)
		} else {
			http.Error(w, fmt.Sprintf("failed to create HLS session: %v", err), http.StatusInternalServerError)
		}
		return
	}
	session.mu.Lock()
	session.MediaMetadata = mediaMetadata
	session.ClientID = clientID
	session.ViaShareLink = auth.IsShareLinkRequest(r)
	session.mu.Unlock()

	// Correlate with the prequeue request that resolved this stream so the
	// first-frame latency sample covers the whole click→frame path.
	h.linkPreparedSessionToPrequeue(session.ID, cleanPath)

	session.mu.RLock()
	actualStartOffset := session.ActualStartOffset
	session.mu.RUnlock()
	// Delta between actual keyframe position and requested position (negative = keyframe is earlier)
	keyframeDelta := actualStartOffset - startSeconds

	// Return session ID, playlist URL, and duration (if available)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	response := map[string]interface{}{
		"sessionId":          session.ID,
		"playlistUrl":        h.hlsManager.buildSessionPlaylistURL(session),
		"startOffset":        session.StartOffset,
		"actualStartOffset":  actualStartOffset,
		"keyframeDelta":      keyframeDelta,
		"stableCastTimeline": session.usesStableCastTimeline() && session.Duration > 0,
		// The whole title in one playlist with the video copied: the client
		// seeks inside it (the /watch player opts in with clientCaps).
		"stableCopy": session.StableCopy,
	}

	// Include duration if it was successfully probed
	if session.Duration > 0 {
		response["duration"] = session.Duration
	}

	// A running recording: the playlist is EVENT and grows until the recording
	// stops, when ENDLIST is appended (see hls_growing.go).
	if session.sessionSourceGrowing() {
		response["growing"] = true
	}

	if session.Duration > 0 && session.StartOffset > 0 {
		remaining := session.Duration - session.StartOffset
		if remaining < 0 {
			remaining = 0
		}
		response["remainingDuration"] = remaining
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("[video] failed to encode HLS session response: %v", err)
	}

	videoTracef("[video] created HLS session %s (duration=%.2fs)", session.ID, session.Duration)
}

type youtubeHLSURLs struct {
	videoURL string
	audioURL string
}

type youtubeCaptionTrack struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Language string `json:"language"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind"`
	Ext      string `json:"ext"`
	URL      string `json:"url"`
}

// StartYouTubeHLSSession creates an HLS session from high-quality separate YouTube video/audio streams.
func (h *VideoHandler) StartYouTubeHLSSession(w http.ResponseWriter, r *http.Request) {
	if h.hlsManager == nil {
		http.Error(w, "HLS not enabled", http.StatusServiceUnavailable)
		return
	}

	videoPageURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if videoPageURL == "" {
		http.Error(w, "missing url parameter", http.StatusBadRequest)
		return
	}
	if !isYouTubeURL(videoPageURL) {
		http.Error(w, "only YouTube URLs are supported", http.StatusBadRequest)
		return
	}

	proxyURL := h.ytdlpProxyURL()
	log.Printf("[hls-youtube] start request url=%s proxy=%v", videoPageURL, strings.TrimSpace(proxyURL) != "")
	streams, err := h.extractYouTubeHLSURLs(r.Context(), videoPageURL, true)
	if err != nil {
		log.Printf("[hls-youtube] extract failed url=%s: %v", videoPageURL, err)
		http.Error(w, fmt.Sprintf("failed to extract YouTube streams: %v", err), http.StatusBadGateway)
		return
	}

	type captionResult struct {
		tracks []youtubeCaptionTrack
		err    error
	}
	captionDone := make(chan captionResult, 1)
	go func() {
		tracks, captionErr := h.extractYouTubeCaptionTracks(r.Context(), videoPageURL)
		captionDone <- captionResult{tracks: tracks, err: captionErr}
	}()

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		profileID = r.URL.Query().Get("userId")
	}
	profileName := r.URL.Query().Get("profileName")
	clientIP := getClientIP(r)
	session, err := h.hlsManager.CreateYouTubeSession(r.Context(), streams.videoURL, streams.audioURL, videoPageURL, proxyURL, profileID, profileName, clientIP)
	if err != nil && h.ytdlpCookiesPath() != "" && strings.Contains(err.Error(), "403") {
		log.Printf("[hls-youtube] cookie-backed session failed with 403; retrying without cookies url=%s", videoPageURL)
		retryStreams, retryErr := h.extractYouTubeHLSURLs(r.Context(), videoPageURL, false)
		if retryErr != nil {
			log.Printf("[hls-youtube] no-cookie extract failed url=%s: %v", videoPageURL, retryErr)
		} else {
			retrySession, retryCreateErr := h.hlsManager.CreateYouTubeSession(r.Context(), retryStreams.videoURL, retryStreams.audioURL, videoPageURL, proxyURL, profileID, profileName, clientIP)
			if retryCreateErr == nil {
				streams = retryStreams
				session = retrySession
				err = nil
				log.Printf("[hls-youtube] no-cookie session retry succeeded url=%s session=%s", videoPageURL, session.ID)
			} else {
				log.Printf("[hls-youtube] no-cookie session retry failed url=%s video={%s} audio={%s}: %v",
					videoPageURL,
					youtubeMediaURLLogSummary(retryStreams.videoURL),
					youtubeMediaURLLogSummary(retryStreams.audioURL),
					retryCreateErr)
			}
		}
	}
	if err != nil {
		log.Printf("[hls-youtube] create session failed url=%s video={%s} audio={%s}: %v",
			videoPageURL,
			youtubeMediaURLLogSummary(streams.videoURL),
			youtubeMediaURLLogSummary(streams.audioURL),
			err)
		http.Error(w, fmt.Sprintf("failed to create YouTube HLS session: %v", err), http.StatusInternalServerError)
		return
	}
	session.mu.Lock()
	session.ClientID = requestClientID(r)
	session.MediaMetadata = parseStreamMediaMetadata(r)
	session.mu.Unlock()

	var captionTracks []youtubeCaptionTrack
	select {
	case result := <-captionDone:
		if result.err != nil {
			log.Printf("[hls-youtube] caption extract failed: %v", result.err)
		} else {
			captionTracks = result.tracks
			log.Printf("[hls-youtube] caption extract found %d tracks for %s", len(captionTracks), videoPageURL)
		}
	default:
		log.Printf("[hls-youtube] caption extract still pending for %s; responding without subtitle tracks", videoPageURL)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	response := map[string]interface{}{
		"sessionId":         session.ID,
		"playlistUrl":       h.hlsManager.buildSessionPlaylistURL(session),
		"startOffset":       0,
		"actualStartOffset": 0,
		"keyframeDelta":     0,
	}
	if len(captionTracks) > 0 {
		response["subtitleTracks"] = captionTracks
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("[hls-youtube] failed to encode response: %v", err)
	}
}

func (h *VideoHandler) ytdlpPath() (string, error) {
	ytdlpPath := "/usr/local/bin/yt-dlp"
	if _, err := exec.LookPath(ytdlpPath); err != nil {
		ytdlpPath = "yt-dlp"
		if _, err := exec.LookPath(ytdlpPath); err != nil {
			return "", fmt.Errorf("yt-dlp not found")
		}
	}
	return ytdlpPath, nil
}

func (h *VideoHandler) ytdlpProxyURL() string {
	if h.configManager == nil {
		return ""
	}
	settings, err := h.configManager.Load()
	if err != nil {
		log.Printf("[hls-youtube] failed to load yt-dlp proxy setting: %v", err)
		return ""
	}
	return settings.Playback.YouTubeProxyURL
}
