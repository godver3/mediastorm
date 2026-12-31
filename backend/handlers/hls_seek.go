package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Seek seeks within an existing HLS session by restarting transcoding from a new offset
// This is faster than creating a new session since it reuses the existing session structure
// Query param: time=<seconds> specifies the target seek position in absolute media time
func (m *HLSManager) Seek(w http.ResponseWriter, r *http.Request, sessionID string) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	// Parse target time from query parameter
	timeStr := r.URL.Query().Get("time")
	if timeStr == "" {
		http.Error(w, "missing time parameter", http.StatusBadRequest)
		return
	}

	targetTime, err := strconv.ParseFloat(timeStr, 64)
	if err != nil || targetTime < 0 {
		http.Error(w, "invalid time parameter", http.StatusBadRequest)
		return
	}

	session.mu.RLock()
	duration := session.Duration
	playbackTarget := session.PlaybackTarget
	subtitleTrackIndex := session.SubtitleTrackIndex
	youtubeVideoURL := session.YouTubeVideoURL
	youtubeAudioURL := session.YouTubeAudioURL
	youtubeProxyURL := session.YouTubeProxyURL
	session.mu.RUnlock()

	if requestedTarget := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("target"))); requestedTarget != "" {
		playbackTarget = requestedTarget
	}
	if requestedSubtitleTrack := strings.TrimSpace(r.URL.Query().Get("subtitleTrack")); requestedSubtitleTrack != "" {
		if parsed, err := strconv.Atoi(requestedSubtitleTrack); err == nil && parsed >= -1 {
			subtitleTrackIndex = parsed
		}
	}

	// Clamp target time to valid range
	if duration > 0 && targetTime >= duration {
		targetTime = duration - 1
	}
	if targetTime < 0 {
		targetTime = 0
	}

	log.Printf("[hls] session %s: seek requested to %.2fs (current offset: %.2fs)", sessionID, targetTime, session.StartOffset)

	// Mark seek in progress to prevent recovery logic from triggering
	session.mu.Lock()
	session.SeekInProgress = true
	if session.Cancel != nil {
		log.Printf("[hls] session %s: cancelling current transcoding for seek", sessionID)
		session.Cancel()
	}
	session.mu.Unlock()

	// Wait briefly for FFmpeg to stop (reduced from 50ms)
	time.Sleep(25 * time.Millisecond)

	// Clear all existing segments since they're at the old time offset
	if err := m.clearSessionSegments(session); err != nil {
		log.Printf("[hls] session %s: warning: failed to clear segments for seek: %v", sessionID, err)
	}

	// Skip keyframe probing - FFmpeg will find the nearest keyframe automatically with -noaccurate_seek
	// Since subtitles are extracted in the same FFmpeg pipeline with the same -ss, they'll be in sync.
	// Actual start offset will be parsed from fMP4 tfdt box after first segment is ready.
	log.Printf("[hls] session %s: seek to %.3fs (skipping keyframe probe for faster seek)", sessionID, targetTime)

	// Reset session state for the new seek position
	session.mu.Lock()
	session.FFmpegCmd = nil
	session.FFmpegPID = 0
	session.Completed = false
	session.FinalSegmentCount = -1         // Reset since we're restarting transcoding from new position
	session.StartOffset = targetTime       // User's new position (for frontend display)
	session.TranscodingOffset = targetTime // FFmpeg will seek to nearest keyframe
	session.ActualStartOffset = targetTime // Will be updated from fMP4 tfdt after first segment
	session.SeekGeneration++
	session.CreatedAt = time.Now()
	session.LastSegmentRequest = time.Now()
	session.SegmentsCreated = 0
	session.MinSegmentRequested = -1
	session.MaxSegmentRequested = -1
	session.LastPlaybackSegment = 0
	session.EarliestBufferedSegment = 0
	session.PlaybackTarget = playbackTarget
	session.SubtitleTrackIndex = subtitleTrackIndex
	if !session.StableCopy {
		session.SegmentStartNumber = 0 // a recovery or restart on the Cast timeline may have moved it
	}
	session.RecoveryAttempts = 0 // Reset recovery attempts for new seek position
	session.sourceHealth.restarted()
	session.SeekInProgress = false // Clear seek flag now that we're starting fresh
	cachedForceAAC := session.forceAAC
	session.mu.Unlock()

	// Create a new context for the restarted transcoding
	newCtx, newCancel := context.WithCancel(context.Background())
	session.mu.Lock()
	session.Cancel = newCancel
	session.mu.Unlock()

	// Start transcoding from the new offset in background.
	if playbackTarget == "youtube" && youtubeVideoURL != "" && youtubeAudioURL != "" {
		go func() {
			if err := m.startYouTubeTranscoding(newCtx, session, youtubeVideoURL, youtubeAudioURL, youtubeProxyURL); err != nil {
				if errors.Is(err, context.Canceled) {
					log.Printf("[hls-youtube] session %s: seek transcoding cancelled", sessionID)
					return
				}
				log.Printf("[hls-youtube] session %s: seek transcoding failed: %v", sessionID, err)
				session.mu.Lock()
				session.Completed = true
				session.FatalError = err.Error()
				session.FatalErrorTime = time.Now()
				session.mu.Unlock()
			}
		}()
	} else {
		go func() {
			if err := m.startTranscoding(newCtx, session, cachedForceAAC); err != nil {
				log.Printf("[hls] session %s: seek transcoding failed: %v", sessionID, err)
				session.mu.Lock()
				session.Completed = true
				session.mu.Unlock()
			}
		}()
	}

	// Start background keyframe probe for subtitle sync correction
	// This runs in parallel and updates ActualStartOffset when done
	// Frontend will pick up the correction on next keepalive poll
	session.mu.RLock()
	sessionPath := session.Path
	probeData := session.ProbeData
	probePlaybackTarget := session.PlaybackTarget
	probeSubtitleTrack := session.SubtitleTrackIndex
	probeSubtitleStreams := []subtitleStreamInfo(nil)
	if probeData != nil {
		probeSubtitleStreams = probeData.SubtitleStreams
	}
	session.mu.RUnlock()

	if shouldUseAccurateRequestedSeekForWebSubtitle(probePlaybackTarget, probeData, probeSubtitleStreams, probeSubtitleTrack) {
		log.Printf("[hls] session %s: skipping background keyframe probe for accurate web video+subtitle seek", sessionID)
	} else {
		go func() {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer probeCancel()

			keyframePos := m.probeKeyframePosition(probeCtx, sessionPath, targetTime)
			delta := keyframePos - targetTime

			session.mu.Lock()
			session.ActualStartOffset = keyframePos
			session.mu.Unlock()

			log.Printf("[hls] session %s: background keyframe probe complete: requested=%.3fs actual=%.3fs delta=%.3fs",
				sessionID, targetTime, keyframePos, delta)
		}()
	}

	// Wait for the playlist file to be created before returning
	// This prevents the player from trying to load a non-existent playlist
	waitStart := time.Now()
	if ready, size := m.waitForPlaylistReady(session, 10*time.Second); ready {
		log.Printf("[hls] session %s: playlist ready after %v (%d bytes)", sessionID, time.Since(waitStart), size)
	} else {
		log.Printf("[hls] session %s: warning: timed out waiting for playlist after %v", sessionID, time.Since(waitStart))
	}

	// Build playlist URL (without /api/ prefix - frontend adds it)
	playlistURL := m.buildSessionPlaylistURL(session)

	// NOTE: We skip keyframe probing for faster seeks. Since we use -start_at_zero,
	// the fMP4 tfdt box contains 0 (not the actual keyframe position), so parsing it
	// would give wrong results. Instead, we report ActualStartOffset = targetTime
	// and KeyframeDelta = 0. The actual keyframe position may differ by a few hundred
	// milliseconds, but this is acceptable for subtitle sync and much faster than probing.
	log.Printf("[hls] session %s: seek completed, requested=%.2fs (keyframe probe skipped for speed)",
		sessionID, targetTime)

	response := SeekResponse{
		SessionID:         sessionID,
		StartOffset:       targetTime,
		ActualStartOffset: targetTime, // Use requested time (no probe = no exact keyframe info)
		KeyframeDelta:     0,          // Unknown without probe, assume negligible
		Duration:          duration,
		PlaylistURL:       playlistURL,
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// clearSessionSegments removes all segment files from a session's output directory
func (m *HLSManager) clearSessionSegments(session *HLSSession) error {
	session.mu.RLock()
	outputDir := session.OutputDir
	session.mu.RUnlock()

	session.subtitleExtractionMu.Lock()
	activeSubtitleExtractions := len(session.subtitleExtractCancelFunc)
	for _, cancel := range session.subtitleExtractCancelFunc {
		cancel()
	}
	session.subtitleExtractSeq++
	session.subtitleExtracting = make(map[int]bool)
	session.subtitleExtractCancelFunc = make(map[int]context.CancelFunc)
	session.subtitleExtractIDs = make(map[int]int64)
	session.subtitleExtractOffsets = make(map[int]float64)
	session.subtitleExtractionMu.Unlock()

	// Remove all segment files (.ts, .m4s) and VTT subtitle files
	// VTT files MUST be cleared on seek to prevent stale subtitle timing
	// The web subtitle endpoint will regenerate VTT from the new seek position on demand.
	patterns := []string{
		filepath.Join(outputDir, "segment*.ts"),
		filepath.Join(outputDir, "segment*.m4s"),
		filepath.Join(outputDir, "init.mp4"),
		filepath.Join(outputDir, "stream.m3u8"),
		// Includes the same-pass synced subtitles_<index>.vtt, regenerated from the new offset.
		filepath.Join(outputDir, "subtitles_*.vtt"),
	}

	var removeCount int
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			if err := os.Remove(match); err == nil {
				removeCount++
			}
		}
	}

	log.Printf("[hls] session %s: cleared %d segment files for seek, canceled %d subtitle extractions", session.ID, removeCount, activeSubtitleExtractions)
	return nil
}

// HLSSessionStatus represents the status of an HLS session for frontend polling
type HLSSessionStatus struct {
	SessionID                 string  `json:"sessionId"`
	Status                    string  `json:"status"` // "active", "completed", "error"
	FatalError                string  `json:"fatalError,omitempty"`
	FatalErrorTime            int64   `json:"fatalErrorTime,omitempty"` // Unix timestamp
	Duration                  float64 `json:"duration,omitempty"`
	SegmentsCreated           int     `json:"segmentsCreated"`
	MaxSegmentRequested       int     `json:"maxSegmentRequested"` // Highest segment requested by player
	Paused                    bool    `json:"paused"`              // True if FFmpeg is paused (rate limited)
	BitstreamErrors           int     `json:"bitstreamErrors"`
	HDRMetadataDisabled       bool    `json:"hdrMetadataDisabled"`
	DVDisabled                bool    `json:"dvDisabled"`
	RecoveryAttempts          int     `json:"recoveryAttempts"`
	VideoEncoder              string  `json:"videoEncoder,omitempty"`
	ToneMapper                string  `json:"toneMapper,omitempty"`
	HardwareEncode            bool    `json:"hardwareEncode"`
	HardwareFallbackAttempted bool    `json:"hardwareFallbackAttempted"`
}

// GetSessionStatus returns the current status of an HLS session
func (m *HLSManager) GetSessionStatus(w http.ResponseWriter, r *http.Request, sessionID string) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	session.mu.RLock()
	status := HLSSessionStatus{
		SessionID:                 session.ID,
		Duration:                  session.Duration,
		SegmentsCreated:           session.SegmentsCreated,
		MaxSegmentRequested:       session.MaxSegmentRequested,
		Paused:                    session.Paused,
		BitstreamErrors:           session.BitstreamErrors,
		HDRMetadataDisabled:       session.HDRMetadataDisabled,
		DVDisabled:                session.DVDisabled,
		RecoveryAttempts:          session.RecoveryAttempts,
		VideoEncoder:              session.VideoEncoder,
		ToneMapper:                session.ToneMapper,
		HardwareEncode:            session.HardwareEncode,
		HardwareFallbackAttempted: session.HardwareFallbackAttempted,
	}

	if session.FatalError != "" {
		status.Status = "error"
		status.FatalError = session.FatalError
		status.FatalErrorTime = session.FatalErrorTime.Unix()
	} else if session.Completed {
		status.Status = "completed"
	} else {
		status.Status = "active"
	}
	session.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if err := json.NewEncoder(w).Encode(status); err != nil {
		log.Printf("[hls] session %s: failed to encode status response: %v", sessionID, err)
	}
}

// resolveSegmentExt reports the extension the transcode plan chose for this session's segments.
//
// The recorded value is the truth: the plan wrote it down when it built the FFmpeg arguments.
// When it is missing, because the playlist is served before transcoding starts, the playlist
// lines are the next best source, since they name segments that were really written. The lines
// are compared trimmed so the answer does not depend on the writer's line ending.
func resolveSegmentExt(session *HLSSession, playlistLines []string) string {
	session.mu.RLock()
	recorded := session.SegmentExt
	session.mu.RUnlock()
	if recorded != "" {
		return recorded
	}
	for _, line := range playlistLines {
		name := strings.TrimSpace(line)
		if strings.HasPrefix(name, "segment") && strings.HasSuffix(name, ".ts") {
			return ".ts"
		}
	}
	return ".m4s"
}
