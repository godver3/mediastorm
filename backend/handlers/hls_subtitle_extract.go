package handlers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/streaming"
)

// extractSubtitleTrackToVTT extracts a specific subtitle track to a VTT file on-demand
// This allows switching subtitle tracks without recreating the HLS session
// trackIndex is the absolute ffprobe stream index (same as session.SubtitleTrackIndex)
func (m *HLSManager) extractSubtitleTrackToVTT(ctx context.Context, session *HLSSession, trackIndex int, outputPath string) error {
	// Probe subtitle streams to map absolute stream index to relative subtitle index
	subtitleStreams, err := m.probeSubtitleStreams(ctx, session.Path)
	if err != nil {
		return fmt.Errorf("failed to probe subtitle streams: %w", err)
	}

	// Find which subtitle stream matches the requested absolute stream index
	// This is the same logic used in HLS session creation (lines 1350-1356)
	relativeIndex := -1
	var actualStreamIndex int
	var codec string

	for pos, stream := range subtitleStreams {
		if stream.Index == trackIndex {
			relativeIndex = pos
			actualStreamIndex = stream.Index
			codec = stream.Codec
			break
		}
	}

	if relativeIndex < 0 {
		return fmt.Errorf("subtitle stream index %d not found (have %d subtitle streams)", trackIndex, len(subtitleStreams))
	}

	log.Printf("[hls] extracting subtitle track (absoluteIndex=%d relativeIndex=%d streamIndex=%d codec=%s) to %s",
		trackIndex, relativeIndex, actualStreamIndex, codec, outputPath)

	// Text-based subtitle codecs that can be converted to WebVTT
	// Using a whitelist approach to avoid unknown bitmap codecs slipping through
	textSubtitleCodecs := map[string]bool{
		"subrip": true, "srt": true, "ass": true, "ssa": true,
		"webvtt": true, "vtt": true, "mov_text": true, "text": true,
		"ttml": true, "sami": true, "microdvd": true, "jacosub": true,
		"mpl2": true, "pjs": true, "realtext": true, "stl": true,
		"subviewer": true, "subviewer1": true, "vplayer": true,
	}

	// Check for unsupported subtitle codecs (bitmap-based or unknown)
	if !textSubtitleCodecs[codec] {
		return fmt.Errorf("unsupported subtitle codec: %q (bitmap-based or unknown subtitles cannot be converted to VTT)", codec)
	}

	// Get the stream URL (convert virtual path to direct URL if needed)
	// Use getDirectURL which has WebDAV fallback for usenet streams
	streamURL, hasURL := m.getDirectURL(ctx, session)
	if !hasURL {
		// No direct URL available (not debrid, no WebDAV) - cannot extract subtitles
		return fmt.Errorf("no direct URL available for subtitle extraction (usenet streams require WebDAV)")
	}
	log.Printf("[hls] using URL for subtitle extraction: %s", requestsecurity.URLForLog(streamURL))

	// Build ffmpeg command to extract subtitle track to VTT
	// If the session has a StartOffset (warm start/seek), we need to:
	// 1. Seek to the start offset so subtitles align with the HLS stream
	// 2. Use -start_at_zero to normalize timestamps to start at 0
	// This matches the behavior of the main transcoding pipeline
	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
	}

	// Add input seeking if session has a start offset. Match the main HLS
	// transcoding input seek, not the background keyframe probe result. Some
	// MP4 files have a positive container start_time; FFmpeg includes that
	// lead-in in the HLS media timeline, so sidecar subtitles must start from
	// the same earlier source position and let the web overlay apply the offset.
	seekOffset := session.TranscodingOffset
	if seekOffset <= 0 {
		seekOffset = session.StartOffset
	}
	if session.StableCopy {
		// A stable copy's player seeks anywhere in the title within the
		// session: its subtitles cover the whole title, on the title clock.
		seekOffset = 0
	}
	mediaLeadIn := 0.0
	if session.ProbeData != nil && session.ProbeData.StartTime > 0 {
		mediaLeadIn = session.ProbeData.StartTime
		seekOffset = math.Max(0, seekOffset-mediaLeadIn)
	}
	session.setSubtitleExtractionOffset(trackIndex, seekOffset)
	if seekOffset > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", seekOffset))
		log.Printf("[hls] session %s: subtitle extraction using -ss %.3fs for sync (requested was %.3fs, media lead-in %.3fs, actual probe %.3fs)",
			session.ID, seekOffset, session.StartOffset, mediaLeadIn, session.ActualStartOffset)
	}

	args = append(args, "-i", streamURL)

	// Normalize output timestamps to start at 0 (matches main transcoding pipeline)
	if seekOffset > 0 {
		args = append(args, "-start_at_zero")
	}

	args = append(args,
		"-map", fmt.Sprintf("0:%d", actualStreamIndex),
		"-c", "webvtt",
		"-f", "webvtt",
		"-flush_packets", "1",
		outputPath,
	)

	cmd := exec.CommandContext(ctx, m.ffmpegPath, args...)

	// Run extraction synchronously (should be fast for most subtitle tracks)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg extraction failed: %w (output: %s)", err, string(output))
	}

	log.Printf("[hls] successfully extracted subtitle track %d to %s", trackIndex, outputPath)
	return nil
}

func isMatroskaPath(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".mkv", ".mk3d", ".webm", ".mka":
		return true
	default:
		return false
	}
}

func isTSLikePath(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".ts", ".m2ts", ".mts", ".mpg", ".mpeg", ".vob":
		return true
	default:
		return false
	}
}

func supportsPipeRange(path string) bool {
	return isMatroskaPath(path) || isTSLikePath(path)
}

func normalizeWebDAVPrefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	trimmed = strings.TrimRight(trimmed, "/")
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

func (m *HLSManager) fetchHeaderPrefix(ctx context.Context, path string, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}

	resp, err := m.streamer.Stream(ctx, streaming.Request{
		Path:        path,
		Method:      http.MethodGet,
		RangeHeader: fmt.Sprintf("bytes=0-%d", length-1),
	})
	if err != nil {
		return nil, err
	}
	defer resp.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, length))
	if err != nil {
		return nil, err
	}

	return data, nil
}

func alignMatroskaCluster(r io.Reader, maxScanBytes int64) (io.Reader, int64, error) {
	if maxScanBytes <= 0 {
		return r, 0, nil
	}

	pattern := []byte{0x1F, 0x43, 0xB6, 0x75} // Cluster element ID
	buffer := make([]byte, 0, maxScanBytes)
	tmp := make([]byte, 64*1024)
	var totalRead int64

	for totalRead < maxScanBytes {
		n, err := r.Read(tmp)
		if n > 0 {
			buffer = append(buffer, tmp[:n]...)
			totalRead += int64(n)
			if idx := bytes.Index(buffer, pattern); idx >= 0 {
				remaining := append([]byte(nil), buffer[idx:]...)
				return io.MultiReader(bytes.NewReader(remaining), r), int64(idx), nil
			}
		}

		if err != nil {
			if err == io.EOF {
				break
			}
			remaining := append([]byte(nil), buffer...)
			return io.MultiReader(bytes.NewReader(remaining), r), 0, err
		}
	}

	remaining := append([]byte(nil), buffer...)
	return io.MultiReader(bytes.NewReader(remaining), r), 0,
		fmt.Errorf("matroska cluster sync not found within %d bytes", maxScanBytes)
}

// CleanupSession removes a session and its files
func (m *HLSManager) CleanupSession(sessionID string) {
	// Log who is calling cleanup for debugging mysterious directory deletion
	_, file, line, _ := runtime.Caller(1)
	log.Printf("[hls] CleanupSession called for session %s from %s:%d", sessionID, filepath.Base(file), line)

	m.mu.Lock()
	session, exists := m.sessions[sessionID]
	if !exists {
		m.mu.Unlock()
		log.Printf("[hls] CleanupSession: session %s not found, already cleaned up", sessionID)
		return
	}
	delete(m.sessions, sessionID)
	m.mu.Unlock()

	// Mark the session before killing FFmpeg so the transcoding goroutine cannot
	// interpret the forced exit as a recoverable premature completion.
	session.mu.Lock()
	session.Stopped = true
	session.mu.Unlock()
	session.stopLiveBacklog()

	// Log session summary
	session.mu.RLock()
	elapsed := time.Since(session.CreatedAt)
	streamDuration := time.Since(session.StreamStartTime)
	bytesStreamed := session.BytesStreamed
	segmentsCreated := session.SegmentsCreated
	segmentRequestCount := session.SegmentRequestCount
	idleTriggered := session.IdleTimeoutTriggered
	hasFirstSegment := !session.FirstSegmentTime.IsZero()
	var firstSegmentDelay time.Duration
	if hasFirstSegment {
		firstSegmentDelay = session.FirstSegmentTime.Sub(session.StreamStartTime)
	}
	damage := session.liveDamage
	session.mu.RUnlock()

	log.Printf("[hls] SESSION_SUMMARY: id=%s elapsed=%v stream_duration=%v bytes=%d segments_created=%d segments_requested=%d first_segment_delay=%v idle_timeout=%v",
		sessionID, elapsed, streamDuration, bytesStreamed, segmentsCreated, segmentRequestCount, firstSegmentDelay, idleTriggered)
	if summary := damage.summary(); summary != "" {
		log.Printf("[hls] SESSION_SUMMARY: id=%s upstream damage %s", sessionID, summary)
	}

	// Stop ccextractor if running (live TV CC extraction)
	session.mu.Lock()
	if session.ccExtractor != nil {
		log.Printf("[hls] stopping ccextractor for session %s", sessionID)
		session.ccExtractor.stop()
		session.ccExtractor = nil
	}
	session.mu.Unlock()

	// Kill FFmpeg process first (more forceful than context cancellation)
	session.mu.Lock()
	ffmpegCmd := session.FFmpegCmd
	session.mu.Unlock()

	if ffmpegCmd != nil && ffmpegCmd.Process != nil {
		log.Printf("[hls] killing FFmpeg process for session %s (PID=%d)", sessionID, ffmpegCmd.Process.Pid)
		// Use Kill() for immediate termination
		if err := ffmpegCmd.Process.Kill(); err != nil {
			log.Printf("[hls] failed to kill FFmpeg process: %v", err)
		}
		// The transcoding goroutine owns Cmd.Wait and will reap the process.
		// Calling Wait here as well races with that owner and is unsupported.
	}

	// Cancel context after killing process
	if session.Cancel != nil {
		log.Printf("[hls] cancelling context for session %s", sessionID)
		session.Cancel()
	}

	// Remove session directory with retry logic
	maxRetries := 3
	for i := 0; i < maxRetries; i++ {
		if err := os.RemoveAll(session.OutputDir); err != nil {
			if i < maxRetries-1 {
				log.Printf("[hls] failed to remove session directory %q (attempt %d/%d): %v", session.OutputDir, i+1, maxRetries, err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
			log.Printf("[hls] failed to remove session directory %q after %d attempts: %v", session.OutputDir, maxRetries, err)
		} else {
			log.Printf("[hls] removed session directory: %s", session.OutputDir)
			break
		}
	}

	log.Printf("[hls] cleaned up session %s", sessionID)
}

// cleanupLoop periodically removes old sessions
// SampleThroughput refreshes the throughput EWMA for every active HLS session.
// Called by the background throughput sampler so dashboard speeds stay warm even
// when no dashboard is connected.
func (m *HLSManager) SampleThroughput() {
	m.mu.RLock()
	sessions := make([]*HLSSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.mu.RUnlock()

	for _, session := range sessions {
		session.mu.RLock()
		bytes := session.BytesStreamed
		session.mu.RUnlock()
		sampleThroughput(bytes, &session.throughputLastBytes, &session.throughputLastNanos, &session.throughputBps)
	}
}

func (m *HLSManager) cleanupLoop() {
	// Run cleanup every 30 seconds for more aggressive cleanup
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.cleanupOldSessions()
			m.cleanupProbeCache() // Clean expired probe cache entries
		case <-m.cleanupDone:
			log.Printf("[hls] cleanup loop shutting down")
			return
		}
	}
}

// cleanupOldSessions removes sessions that haven't been accessed in 30 minutes
func (m *HLSManager) cleanupOldSessions() {
	now := time.Now()
	var toCleanup []string

	m.mu.RLock()
	sessionCount := len(m.sessions)
	for id, session := range m.sessions {
		session.mu.RLock()
		lastAccess := session.LastAccess
		completed := session.Completed
		session.mu.RUnlock()

		// Clean up sessions that are either:
		// 1. Inactive for 30 minutes
		// 2. Completed but not accessed in 5 minutes
		inactive := now.Sub(lastAccess) > 30*time.Minute
		completedAndStale := completed && now.Sub(lastAccess) > 5*time.Minute

		if inactive || completedAndStale {
			toCleanup = append(toCleanup, id)
		}
	}
	m.mu.RUnlock()

	if len(toCleanup) > 0 {
		log.Printf("[hls] cleaning up %d inactive sessions (total sessions: %d)", len(toCleanup), sessionCount)
		for _, id := range toCleanup {
			log.Printf("[hls] cleaning up inactive session %s", id)
			m.CleanupSession(id)
		}
	}
}

// Shutdown stops the cleanup loop and cleans up all sessions
func (m *HLSManager) Shutdown() {
	log.Printf("[hls] shutting down HLS manager, cleaning up all sessions")

	close(m.cleanupDone)

	m.mu.Lock()
	sessionIDs := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		sessionIDs = append(sessionIDs, id)
	}
	m.mu.Unlock()

	log.Printf("[hls] cleaning up %d active sessions", len(sessionIDs))
	for _, id := range sessionIDs {
		m.CleanupSession(id)
	}

	// Final cleanup: remove base directory if empty
	if entries, err := os.ReadDir(m.baseDir); err == nil && len(entries) == 0 {
		if err := os.Remove(m.baseDir); err == nil {
			log.Printf("[hls] removed empty base directory: %s", m.baseDir)
		}
	}

	log.Printf("[hls] shutdown complete")
}
