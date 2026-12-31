package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

// findHighestSegmentNumber scans the output directory for segment files and returns the highest segment number found
// Returns -1 if no segments are found
func (m *HLSManager) findHighestSegmentNumber(session *HLSSession) int {
	return m.highestSegmentSince(session, time.Time{})
}

// highestSegmentSince does the same for segments written since then. Runs of a
// Cast session before a seek may have left higher ones.
func (m *HLSManager) highestSegmentSince(session *HLSSession, since time.Time) int {
	highest := -1

	// Check for both .ts and .m4s segment files
	patterns := []string{
		filepath.Join(session.OutputDir, "segment*.ts"),
		filepath.Join(session.OutputDir, "segment*.m4s"),
		filepath.Join(session.OutputDir, "segment*.mp4"),
	}

	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}

		for _, match := range matches {
			base := filepath.Base(match)
			// Extract number from "segment<N>.ts" or "segment<N>.m4s"
			var num int
			_, err = fmt.Sscanf(base, "segment%d.", &num)
			if err != nil || num <= highest {
				continue
			}
			if !since.IsZero() {
				if info, statErr := os.Stat(match); statErr != nil || info.ModTime().Before(since) {
					continue
				}
			}
			highest = num
		}
	}

	return highest
}

// logProcessCPU attempts to read CPU usage from /proc/{pid}/stat
func (m *HLSManager) logProcessCPU(sessionID string, pid int) {
	statPath := fmt.Sprintf("/proc/%d/stat", pid)
	data, err := os.ReadFile(statPath)
	if err != nil {
		// /proc not available (not on Linux) or process ended
		return
	}

	// Parse stat file - fields are space-separated
	// We want utime (14th field) and stime (15th field) in clock ticks
	fields := strings.Fields(string(data))
	if len(fields) < 15 {
		return
	}

	var utime, stime int64
	fmt.Sscanf(fields[13], "%d", &utime) // user time
	fmt.Sscanf(fields[14], "%d", &stime) // system time

	totalTicks := utime + stime
	// CPU usage in seconds (assuming 100 ticks per second)
	cpuSeconds := float64(totalTicks) / 100.0

	log.Printf("[hls] session %s: FFmpeg CPU usage - pid=%d utime=%d stime=%d total_cpu_sec=%.2f",
		sessionID, pid, utime, stime, cpuSeconds)
}

// GetSession retrieves a session by ID and updates last access time
func (m *HLSManager) GetSession(sessionID string) (*HLSSession, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	session, exists := m.sessions[sessionID]
	if exists {
		session.mu.Lock()
		session.LastAccess = time.Now()
		session.mu.Unlock()
	}

	return session, exists
}

// KeepAlive updates the last activity time for a session to prevent idle timeout
// This is used by the frontend to keep paused streams alive
// Optional query param: time=<seconds> to report current playback position for rate limiting
func (m *HLSManager) KeepAlive(w http.ResponseWriter, r *http.Request, sessionID string) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	now := time.Now()
	session.mu.Lock()
	session.LastSegmentRequest = now
	session.lastKeepAlive = now
	playbackPosition := session.PlaybackPosition
	hasPlaybackPosition := false

	// If frontend reports playback time, use it to update playback tracking for rate limiting and cleanup
	if timeStr := r.URL.Query().Get("time"); timeStr != "" {
		if playbackTime, err := strconv.ParseFloat(timeStr, 64); err == nil && playbackTime >= 0 {
			playbackPosition = playbackTime
			hasPlaybackPosition = true
			session.PlaybackPosition = playbackTime
			session.PlaybackUpdatedAt = now
		}
	}
	// A live player reports watch time, not a position in segments that are not all
	// hlsSegmentDuration long (copied video is cut at the source's keyframes): mapped to segment
	// numbers it would run ahead of the player, and segment cleanup would delete what it still
	// needs. Live sessions track the segments actually served instead.
	if timeStr := r.URL.Query().Get("time"); timeStr != "" && !session.IsLive {
		if playbackTime, err := strconv.ParseFloat(timeStr, 64); err == nil && playbackTime >= 0 {
			// For warm starts, the frontend reports absolute media time but HLS segments start from 0
			// Adjust for StartOffset to get the actual HLS segment number
			hlsTime := playbackTime - session.StartOffset
			if hlsTime < 0 {
				hlsTime = 0
			}
			// Calculate segment number from HLS stream time
			segmentNum := int(hlsTime / hlsSegmentDuration)
			if session.StableCopy {
				// A stable copy numbers its keyframe-cut segments over the
				// whole title, and the time reported is title time.
				segmentNum = session.stableCopySegmentIndex(playbackTime)
				hlsTime = playbackTime
			}
			if segmentNum > session.MaxSegmentRequested {
				session.MaxSegmentRequested = segmentNum
				log.Printf("[hls] session %s: keepalive updated MaxSegmentRequested to %d (mediaTime=%.1fs, hlsTime=%.1fs, startOffset=%.1fs)",
					sessionID, segmentNum, playbackTime, hlsTime, session.StartOffset)
			}
			// Track actual playback position for segment cleanup (only delete what player has watched)
			if segmentNum > session.LastPlaybackSegment {
				session.LastPlaybackSegment = segmentNum
			}
		}
	}
	if paused, ok := parseOptionalBoolQuery(r, "paused"); ok {
		session.PlaybackPaused = paused
		session.PlaybackUpdatedAt = now
	}
	if buffering, ok := parseOptionalBoolQuery(r, "buffering"); ok {
		session.PlaybackBuffering = buffering
		session.PlaybackUpdatedAt = now
	}
	if ended, ok := parseOptionalBoolQuery(r, "ended"); ok {
		session.PlaybackEnded = ended
		session.PlaybackUpdatedAt = now
	}

	// If frontend reports buffer start time, use it for safe segment cleanup
	// This is the earliest time still in the player's buffer - we must not delete segments at or after this point
	if bufferStartStr := r.URL.Query().Get("bufferStart"); bufferStartStr != "" && !session.IsLive {
		if bufferStartTime, err := strconv.ParseFloat(bufferStartStr, 64); err == nil && bufferStartTime >= 0 {
			// Adjust for StartOffset to get the actual HLS segment number
			hlsBufferStart := bufferStartTime - session.StartOffset
			if hlsBufferStart < 0 {
				hlsBufferStart = 0
			}
			bufferStartSegment := int(hlsBufferStart / hlsSegmentDuration)
			session.EarliestBufferedSegment = bufferStartSegment
		}
	}

	// Capture timing info while we have the lock
	startOffset := session.StartOffset
	actualStartOffset := session.ActualStartOffset
	keyframeDelta := actualStartOffset - startOffset
	duration := session.Duration
	profileID := session.ProfileID
	clientID := session.ClientID
	metadata := session.MediaMetadata
	paused := session.PlaybackPaused
	buffering := session.PlaybackBuffering
	ended := session.PlaybackEnded
	// The internal stream path this session transcodes from. Consumers that have
	// to reach the source again — the p2p auto-seeder re-resolves it to a current
	// URL — cannot recover it from anywhere else on this request.
	sourcePath := session.Path
	sourceGrowing := session.SourceGrowing
	session.mu.Unlock()

	// A receiver that accepted the load and then stalled produces no further
	// segment fetches, so the sender's keepalive is the only clock that can
	// notice the silence.
	m.noteCastKeepalive(session, now)

	if hasPlaybackPosition {
		m.mu.RLock()
		observer := m.playbackObserver
		m.mu.RUnlock()
		if observer != nil && metadata.MediaType != "live" {
			update := enrichPlaybackUpdateFromStream(models.PlaybackProgressUpdate{
				MediaType:         metadata.MediaType,
				ItemID:            metadata.ItemID,
				Position:          playbackPosition,
				Duration:          duration,
				Timestamp:         now,
				IsPaused:          paused,
				IsBuffering:       buffering,
				PlaybackEnded:     ended,
				PlaybackSessionID: "hls:" + sessionID,
				ClientID:          clientID,
				SourcePath:        sourcePath,
			}, metadata)
			percent := 0.0
			if duration > 0 {
				percent = (playbackPosition / duration) * 100
			}
			go observer.HandlePlaybackUpdate(profileID, update, percent)
		}
	}

	log.Printf("[hls] session %s: keepalive received, extended idle timeout", sessionID)

	// Return segment timing info for accurate subtitle sync
	// The frontend can use this to calculate precise media time:
	// mediaTime = startOffset + (segmentIndex * segmentDuration) + positionInSegment
	// keyframeDelta is the offset between actual keyframe and requested position for subtitle sync
	response := struct {
		Status            string  `json:"status"`
		StartOffset       float64 `json:"startOffset"`
		ActualStartOffset float64 `json:"actualStartOffset"`
		KeyframeDelta     float64 `json:"keyframeDelta"`
		SegmentDuration   float64 `json:"segmentDuration"`
		Duration          float64 `json:"duration,omitempty"`
		Growing           bool    `json:"growing,omitempty"`
	}{
		Growing:           sourceGrowing,
		Status:            "ok",
		StartOffset:       startOffset,
		ActualStartOffset: actualStartOffset,
		KeyframeDelta:     keyframeDelta,
		SegmentDuration:   hlsSegmentDuration,
		Duration:          duration,
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func parseOptionalBoolQuery(r *http.Request, key string) (bool, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return false, false
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, false
	}
	return value, true
}

// SeekResponse contains the response data for a seek request
type SeekResponse struct {
	SessionID         string  `json:"sessionId"`
	StartOffset       float64 `json:"startOffset"`
	ActualStartOffset float64 `json:"actualStartOffset"`
	KeyframeDelta     float64 `json:"keyframeDelta"` // Delta between actual keyframe and requested position (negative = earlier)
	Duration          float64 `json:"duration,omitempty"`
	PlaylistURL       string  `json:"playlistUrl"`
}
