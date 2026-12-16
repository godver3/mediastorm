package handlers

import (
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ServePlaylist serves the HLS playlist file with API key in segment URLs
func (m *HLSManager) ServePlaylist(w http.ResponseWriter, r *http.Request, sessionID string) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	// Update last activity time (playlist requests indicate active playback)
	session.mu.Lock()
	session.LastSegmentRequest = time.Now()
	session.mu.Unlock()
	m.noteCastReceiverPlaylist(session, r)

	playlistPath := filepath.Join(session.OutputDir, "stream.m3u8")

	// Wait for playlist to be created (up to 60 seconds)
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, statErr := os.Stat(playlistPath); statErr == nil {
			break
		} else if os.IsNotExist(statErr) {
			if livePlaylistStartupFailed(session) {
				log.Printf("[hls] live playlist failed before becoming ready for session %s", sessionID)
				http.Error(w, "live stream failed", http.StatusBadGateway)
				return
			}
			if time.Now().After(deadline) {
				log.Printf("[hls] playlist still not ready for session %s after 60s", sessionID)
				http.Error(w, "playlist not ready", http.StatusGatewayTimeout)
				return
			}
			time.Sleep(25 * time.Millisecond)
			continue
		} else {
			log.Printf("[hls] failed to stat playlist for session %s: %v", sessionID, statErr)
			http.Error(w, "playlist not ready", http.StatusInternalServerError)
			return
		}
	}

	// Read the playlist file. Do not serve an initial empty playlist (header but
	// no media segments yet): native HLS clients (Safari) stall on it and never
	// re-poll. The window between FFmpeg starting and the first segment landing
	// makes this race common for VOD sessions too, not just live.
	var content []byte
	for {
		var err error
		content, err = os.ReadFile(playlistPath)
		if err != nil {
			log.Printf("[hls] failed to read playlist for session %s: %v", sessionID, err)
			http.Error(w, "playlist not ready", http.StatusInternalServerError)
			return
		}
		hasMinSegments := playlistHasMediaSegment(content)
		if session != nil && session.IsLive {
			session.mu.RLock()
			isInitialStartup := session.MaxSegmentRequested < 0
			session.mu.RUnlock()
			if isInitialStartup && playlistSegmentCount(content) < 3 && time.Since(session.StreamStartTime) < 8*time.Second {
				hasMinSegments = false
			}
		}
		if hasMinSegments {
			break
		}
		if livePlaylistStartupFailed(session) {
			log.Printf("[hls] live playlist completed without media segments for session %s", sessionID)
			http.Error(w, "live stream failed", http.StatusBadGateway)
			return
		}
		if time.Now().After(deadline) {
			log.Printf("[hls] playlist has no media segments for session %s after 60s", sessionID)
			http.Error(w, "playlist not ready", http.StatusGatewayTimeout)
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	log.Printf("[hls] playlist file read successfully for session %s, size=%d bytes", sessionID, len(content))

	// NOTE: We no longer filter the playlist when segments are deleted.
	// Modifying EXT-X-MEDIA-SEQUENCE causes players to re-sync and stutter.
	// Since we only delete segments the player has already watched (based on keepalive reports),
	// the player won't request them anyway. If it does (e.g., seek back), it gets a 404 which is fine.

	// Get auth token from request
	authToken := r.URL.Query().Get("token")
	if authToken == "" {
		// Try Authorization header
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			authToken = strings.TrimPrefix(authHeader, "Bearer ")
		}
	}

	// Rewrite segment URLs to include auth token and inject HLS tags
	playlistContent := string(content)
	session.mu.RLock()
	seekGeneration := session.SeekGeneration
	tonemappedToSDR := session.TonemappedToSDR
	stableCastMode := session.usesStableCastTimeline()
	stableCopyMode := session.usesStableCopyTimeline()
	sessionDuration := session.Duration
	sourceGrowing := session.SourceGrowing
	sessionCompleted := session.Completed
	session.mu.RUnlock()

	growingCopy := stableCopyMode && session.growingCopyOpen()
	if growingCopy {
		// A running recording's copy timeline follows the file; once the
		// recording stops it gets its duration and an ENDLIST.
		m.extendGrowingCopy(r.Context(), session, false)
		session.mu.RLock()
		sessionDuration = session.Duration
		session.mu.RUnlock()
		growingCopy = session.growingCopyOpen()
	}
	if stableCopyMode && (sessionDuration > 0 || growingCopy) {
		playlistContent = buildStableCopyPlaylist(session)
	} else if stableCastMode && sessionDuration > 0 {
		playlistContent = buildStableCastPlaylist(session)
	}

	if session.IsLive {
		playlistContent = m.buildSeamlessLivePlaylist(session, playlistContent)
	}

	// Build header tags to inject after #EXTM3U
	var headerTags []string

	if session.IsLive && !strings.Contains(playlistContent, "#EXT-X-START") {
		// The start lies in the live part: after the backlog, and after segments copied before a
		// switch to the encode.
		session.mu.RLock()
		liveFrom := session.liveEncodedFrom
		session.mu.RUnlock()
		if startTag := livePlaylistStartTagAfterBacklog(playlistContent, max(session.liveBacklogEnd(), liveFrom)); startTag != "" {
			headerTags = append(headerTags, startTag)
		}
	}
	// Inject EXT-X-VIDEO-RANGE for HDR/DV content - tells iOS AVPlayer to enable HDR mode
	// Without this, iOS treats HDR content as SDR causing color banding and incorrect display.
	// Skip when the source was tone mapped down to SDR for the web player — the
	// stream is genuinely SDR H.264 and must not be advertised as PQ.
	if (session.HasDV || session.HasHDR) && !tonemappedToSDR && !session.usesStableCopyTimeline() && !strings.Contains(playlistContent, "#EXT-X-VIDEO-RANGE") {
		headerTags = append(headerTags, "#EXT-X-VIDEO-RANGE:PQ")
	}

	// Inject EXT-X-START:TIME-OFFSET=0 to tell iOS to start VOD/EVENT playlists
	// from the beginning. Do not inject this for live IPTV playlists; live playback
	// needs to stay near the moving live edge.
	// Only do this for cold starts (StartOffset=0) - warm starts have their own seek logic
	if !session.IsLive && session.StartOffset == 0 && !strings.Contains(playlistContent, "#EXT-X-START") {
		headerTags = append(headerTags, "#EXT-X-START:TIME-OFFSET=0,PRECISE=YES")
	}

	// Insert all header tags after #EXTM3U
	if len(headerTags) > 0 {
		injection := "#EXTM3U\n" + strings.Join(headerTags, "\n") + "\n"
		playlistContent = strings.Replace(playlistContent, "#EXTM3U\n", injection, 1)
	}

	// Convert EVENT playlist to VOD when we know the duration
	// This makes iOS show a progress bar in PiP mode instead of "LIVE"
	// We pre-generate entries for all expected segments so the player knows the full duration
	// Segment requests for not-yet-transcoded segments will block until ready
	// A recording still being written stays EVENT (see hls_growing.go).
	if sourceGrowing && !stableCopyMode {
		playlistContent = growingPlaylistContent(playlistContent, sessionCompleted)
	} else if sessionDuration > 0 && !strings.Contains(playlistContent, "#EXT-X-ENDLIST") {
		playlistContent = strings.Replace(playlistContent, "#EXT-X-PLAYLIST-TYPE:EVENT", "#EXT-X-PLAYLIST-TYPE:VOD", 1)

		// Calculate total expected segments and find highest existing segment
		effectiveDuration := session.Duration - session.TranscodingOffset
		totalSegments := int(math.Ceil(effectiveDuration / hlsSegmentDuration))

		// If transcoding completed early (e.g., actual content shorter than metadata duration),
		// limit playlist to actual segments that were created to avoid 404 errors
		session.mu.RLock()
		completed := session.Completed
		finalSegmentCount := session.FinalSegmentCount
		session.mu.RUnlock()
		if completed && finalSegmentCount >= 0 {
			actualTotalSegments := finalSegmentCount + 1
			if actualTotalSegments < totalSegments {
				log.Printf("[hls] session %s: limiting playlist to %d actual segments (expected %d from metadata)",
					sessionID, actualTotalSegments, totalSegments)
				totalSegments = actualTotalSegments
			}
		}

		// Find the highest segment number in the current playlist
		highestExisting := -1
		lines := strings.Split(playlistContent, "\n")
		// The extension the plan actually chose. Deriving it from flags here is what broke direct
		// Cast: it remuxes to MPEG-TS yet matches none of the fMP4 exclusions below, so this
		// synthesised `.m4s` entries for files that were never written and the receiver stalled on
		// the first one. The playlist itself is the fallback, because it names real segments.
		segmentExt := resolveSegmentExt(session, lines)
		for _, line := range lines {
			name := strings.TrimSpace(line)
			if strings.HasPrefix(name, "segment") && strings.HasSuffix(name, segmentExt) {
				// Extract segment number from "segment0.m4s" or "segment0.ts"
				numStr := strings.TrimPrefix(name, "segment")
				numStr = strings.TrimSuffix(numStr, segmentExt)
				if num, err := strconv.Atoi(numStr); err == nil && num > highestExisting {
					highestExisting = num
				}
			}
		}

		// Add entries for remaining segments that haven't been transcoded yet
		var extraSegments strings.Builder
		for i := highestExisting + 1; i < totalSegments; i++ {
			// Calculate duration for this segment (last segment may be shorter)
			segDuration := hlsSegmentDuration
			segEndTime := float64(i+1) * hlsSegmentDuration
			if segEndTime > effectiveDuration {
				segDuration = effectiveDuration - float64(i)*hlsSegmentDuration
				if segDuration < 0.1 {
					continue // Skip very short final segments
				}
			}
			extraSegments.WriteString(fmt.Sprintf("#EXTINF:%.6f,\nsegment%d%s\n", segDuration, i, segmentExt))
		}

		if extraSegments.Len() > 0 {
			// Insert extra segments before any existing ENDLIST or at the end
			playlistContent = strings.TrimRight(playlistContent, "\n") + "\n" + extraSegments.String()
		}

		// Add ENDLIST to mark playlist as complete
		playlistContent = strings.TrimRight(playlistContent, "\n") + "\n#EXT-X-ENDLIST\n"
	}

	playlistContent = appendAuthTokenToPlaylist(playlistContent, hlsChildAuthQuery(r, authToken))
	playlistContent = appendSegmentCacheBusterToPlaylist(playlistContent, seekGeneration)

	if liveStreamEnded(session) {
		w.Header().Set("X-Live-Ended", "true")
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Range, Content-Type")
	w.Write([]byte(playlistContent))

	videoRange := "SDR"
	if (session.HasDV || session.HasHDR) && !tonemappedToSDR {
		videoRange = "PQ"
	}
	log.Printf("[hls] served playlist for session %s, VIDEO-RANGE=%s, auth token=%v", sessionID, videoRange, authToken != "")
}

// liveStreamEnded reports that nothing continues a live session any more. Its
// playlist still lists the last segments, so a player only learns it by them
// running out; the Plex bridge starts a new session.
func liveStreamEnded(session *HLSSession) bool {
	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.IsLive && session.liveSupervisorDone
}

func livePlaylistStartupFailed(session *HLSSession) bool {
	if session == nil {
		return false
	}
	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.IsLive && session.Completed && session.FatalError != ""
}

func playlistSegmentCount(content []byte) int {
	count := 0
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		// .mp4: the raw segments a stable copy fMP4 session lists (see hls_fmp4copy.go).
		if strings.HasPrefix(line, "segment") && (strings.HasSuffix(line, ".ts") || strings.HasSuffix(line, ".m4s") || strings.HasSuffix(line, ".mp4")) {
			count++
		}
	}
	return count
}

func playlistHasMediaSegment(content []byte) bool {
	return playlistSegmentCount(content) > 0
}

func buildStableCastPlaylist(session *HLSSession) string {
	session.mu.RLock()
	duration := session.Duration
	startOffset := session.StartOffset
	session.mu.RUnlock()

	effectiveDuration := duration - startOffset
	if effectiveDuration < 0 {
		effectiveDuration = 0
	}
	totalSegments := int(math.Ceil(effectiveDuration / hlsSegmentDuration))

	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n")
	playlist.WriteString("#EXT-X-VERSION:3\n")
	playlist.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", int(math.Ceil(hlsSegmentDuration))))
	playlist.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	playlist.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	playlist.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	for segmentNum := 0; segmentNum < totalSegments; segmentNum++ {
		segmentDuration := hlsSegmentDuration
		segmentEnd := float64(segmentNum+1) * hlsSegmentDuration
		if segmentEnd > effectiveDuration {
			segmentDuration = effectiveDuration - float64(segmentNum)*hlsSegmentDuration
		}
		if segmentDuration < 0.1 {
			continue
		}
		playlist.WriteString(fmt.Sprintf("#EXTINF:%.6f,\nsegment%d.ts\n", segmentDuration, segmentNum))
	}
	playlist.WriteString("#EXT-X-ENDLIST\n")
	return playlist.String()
}

func (m *HLSManager) ServeMasterPlaylist(w http.ResponseWriter, r *http.Request, sessionID string) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	session.mu.Lock()
	session.LastSegmentRequest = time.Now()
	session.mu.Unlock()
	m.noteCastReceiverPlaylist(session, r)

	if !m.shouldServeMasterPlaylist(session) {
		http.Redirect(w, r, fmt.Sprintf("/video/hls/%s/stream.m3u8", sessionID), http.StatusTemporaryRedirect)
		return
	}
	if stableCopyNeedsMaster(session) {
		m.serveStableCopyMaster(w, r, session)
		return
	}

	subtitleStreams := m.getSessionSubtitleStreams(session)
	authToken := r.URL.Query().Get("token")
	if authToken == "" {
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			authToken = strings.TrimPrefix(authHeader, "Bearer ")
		}
	}

	var builder strings.Builder
	builder.WriteString("#EXTM3U\n")
	builder.WriteString("#EXT-X-VERSION:3\n")

	groupID := "subs"
	defaultTrackName := ""
	defaultTrackLanguage := ""
	defaultTrackIndex := -1
	for _, stream := range subtitleStreams {
		selected := session.SubtitleTrackIndex >= 0 && stream.Index == session.SubtitleTrackIndex
		defaultAttr := "NO"
		autoSelectAttr := "NO"
		if selected {
			defaultAttr = "YES"
			autoSelectAttr = "YES"
			defaultTrackIndex = stream.Index
		}

		name := strings.TrimSpace(stream.Title)
		if name == "" {
			name = sanitizeHLSLanguage(stream.Language)
		}
		if selected {
			defaultTrackName = name
			defaultTrackLanguage = sanitizeHLSLanguage(stream.Language)
		}

		builder.WriteString(fmt.Sprintf(
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"%s\",NAME=\"%s\",LANGUAGE=\"%s\",AUTOSELECT=%s,DEFAULT=%s,FORCED=%s,URI=\"subtitle-%d.m3u8\"\n",
			groupID,
			sanitizeHLSName(name),
			sanitizeHLSLanguage(stream.Language),
			autoSelectAttr,
			defaultAttr,
			map[bool]string{true: "YES", false: "NO"}[stream.IsForced],
			stream.Index,
		))
	}

	builder.WriteString(fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d,CLOSED-CAPTIONS=NONE,SUBTITLES=\"%s\"\n", 8000000, groupID))
	builder.WriteString("stream.m3u8\n")

	log.Printf("[hls] session %s: master playlist subtitle selection requested=%d defaultIndex=%d defaultName=%q defaultLanguage=%q totalTextTracks=%d",
		sessionID, session.SubtitleTrackIndex, defaultTrackIndex, defaultTrackName, defaultTrackLanguage, len(subtitleStreams))

	playlistContent := appendAuthTokenToPlaylist(builder.String(), hlsChildAuthQuery(r, authToken))

	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Range, Content-Type")
	_, _ = w.Write([]byte(playlistContent))
}
