package handlers

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
)

// ServeSegment serves an HLS segment file
func (m *HLSManager) ServeSegment(w http.ResponseWriter, r *http.Request, sessionID, segmentName string) {
	requestStart := time.Now()
	log.Printf("[hls] segment request: session=%s segment=%s", sessionID, segmentName)

	session, exists := m.GetSession(sessionID)
	if !exists {
		log.Printf("[hls] session not found: %s", sessionID)
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	if segmentName == hlsCuesFile {
		m.serveCues(w, session)
		return
	}

	// Parse segment number from filename (e.g., "segment123.ts" -> 123)
	var segmentNum int
	parsedSegmentOK := false
	if _, err := fmt.Sscanf(segmentName, "segment%d.", &segmentNum); err == nil {
		parsedSegmentOK = true
		// Update tracking for this segment request
		session.mu.Lock()
		if session.MinSegmentRequested < 0 || segmentNum < session.MinSegmentRequested {
			session.MinSegmentRequested = segmentNum
			log.Printf("[hls] session %s: updated MinSegmentRequested to %d", sessionID, segmentNum)
		}
		if segmentNum > session.MaxSegmentRequested {
			session.MaxSegmentRequested = segmentNum
			log.Printf("[hls] session %s: updated MaxSegmentRequested to %d", sessionID, segmentNum)
		}
		session.mu.Unlock()
	}

	// Update last segment request time to prevent idle timeout
	session.mu.Lock()
	session.LastSegmentRequest = time.Now()
	session.SegmentRequestCount++
	requestCount := session.SegmentRequestCount
	session.mu.Unlock()

	// Grade the receiver's own pull rate against what this session is asking it
	// to decode. Nothing here contacts the device; it only reads the timeline
	// the receiver produces by fetching what the user asked to play.
	m.noteCastReceiverFetch(session, r, segmentName)

	log.Printf("[hls] segment request #%d: session=%s segment=%s", requestCount, sessionID, segmentName)

	// Validate segment name to prevent path traversal
	if strings.Contains(segmentName, "..") || strings.Contains(segmentName, "/") {
		log.Printf("[hls] invalid segment name: %s", segmentName)
		http.Error(w, "invalid segment name", http.StatusBadRequest)
		return
	}

	segmentPath := filepath.Join(session.OutputDir, segmentName)
	stableCopyMode := session.usesStableCopyTimeline()
	fmp4Copy := false
	if stableCopyMode && session.CopyPlan.FMP4 {
		if segmentName == "init.mp4" {
			m.serveStableCopyInit(w, r, session)
			return
		}
		if raw, ok := stableCopyFMP4Raw(session.OutputDir, segmentName); ok {
			segmentPath, fmp4Copy = raw, true
		}
	}
	if session.usesStableTimeline() && parsedSegmentOK {
		_, statErr := os.Stat(segmentPath)
		if os.IsNotExist(statErr) || (stableCopyMode && !m.stableCopySegmentComplete(session, segmentNum)) {
			m.restartCastTranscodingForSegment(session, segmentNum)
		}
	}

	// Wait for segment to be created.
	// A timeshift backlog segment is made from the source when a player first asks for it.
	if session.IsLive && parsedSegmentOK && segmentNum < session.liveBacklogEnd() {
		// The player is here now (queued work elsewhere is dropped) and most likely wants the next
		// segments too.
		session.noteLiveBacklogRequest(segmentNum)
		m.prefetchLiveBacklog(session, segmentNum)
		if err := m.ensureLiveBacklogSegment(r.Context(), session, segmentNum, false); err != nil {
			if r.Context().Err() != nil {
				return // the player gave up on it (a seek)
			}
			log.Printf("[hls] live session %s: %s", sessionID, requestsecurity.TextForLog(err.Error()))
			status := http.StatusBadGateway
			if errors.Is(err, errLiveBacklogGone) || errors.Is(err, errLiveBacklogStopped) {
				status = http.StatusNotFound
			}
			http.Error(w, "segment not available", status)
			return
		}
	}

	// Live native transmux: ~15s for first temp_file rename.
	// VOD re-encode: ~30s. Stable Cast jumps may need a fresh FFmpeg start: ~30s.
	maxWaitIters := 1200 // ~30s
	if session.IsLive {
		maxWaitIters = 600 // ~15s
	}
	if session.usesStableTimeline() {
		maxWaitIters = 1200 // cast restart / jump headroom
	}
	waitStart := time.Now()
	segmentReady := false
	var segmentSize int64
	for i := 0; i < maxWaitIters; i++ {
		if stat, err := os.Stat(segmentPath); err == nil && (!stableCopyMode || !parsedSegmentOK || m.stableCopySegmentComplete(session, segmentNum)) {
			segmentSize = stat.Size()
			segmentReady = true

			// Track first segment time
			session.mu.Lock()
			if session.FirstSegmentTime.IsZero() {
				session.FirstSegmentTime = time.Now()
				log.Printf("[hls] session %s: FIRST_SEGMENT ready after %v from stream start",
					sessionID, session.FirstSegmentTime.Sub(session.StreamStartTime))
			}
			session.SegmentsCreated++
			session.mu.Unlock()
			break
		}

		// Check if transcoding has completed - if so, segment will never be created
		// This prevents waiting the full timeout for segments that won't exist (e.g.,
		// when FFmpeg exits early due to shorter actual content than metadata duration)
		if i%20 == 0 { // Check every ~500ms to avoid lock contention
			session.mu.RLock()
			completed := session.Completed
			session.mu.RUnlock()
			if completed {
				log.Printf("[hls] session %s: transcoding completed, segment %s will not be created",
					sessionID, segmentName)
				break
			}
			if r.Context().Err() != nil {
				break // the player dropped the request (a seek): nobody waits for the answer
			}
		}

		time.Sleep(25 * time.Millisecond) // Reduced from 100ms for faster segment delivery
	}

	waitDuration := time.Since(waitStart)
	if !segmentReady {
		// Source health counts segments FFmpeg failed to make in time, not
		// ones past the end of the output or a request the player dropped.
		session.mu.RLock()
		completed := session.Completed
		session.mu.RUnlock()
		if !session.IsLive && !completed && r.Context().Err() == nil {
			session.noteSegmentTimeout()
		}
		log.Printf("[hls] SEGMENT_TIMEOUT: session=%s segment=%s waited=%v isLive=%v target=%q %s | %s",
			sessionID, segmentName, waitDuration, session.IsLive, session.PlaybackTarget,
			summarizeLiveSegmentDir(session.OutputDir),
			summarizeLivePlaylistState(session.OutputDir))
		http.Error(w, "segment not found", http.StatusNotFound)
		return
	}

	log.Printf("[hls] segment ready: session=%s segment=%s size=%d bytes wait=%v",
		sessionID, segmentName, segmentSize, waitDuration)

	var fragment *fmp4Fragment
	if fmp4Copy {
		frag, err := m.stableCopyFragment(session, segmentPath)
		if err != nil {
			log.Printf("[hls] session %s: fMP4 segment %s unusable: %v", sessionID, segmentName, err)
			http.Error(w, "segment unusable", http.StatusInternalServerError)
			return
		}
		fragment, segmentSize = frag, frag.length
	}

	// Set appropriate content type based on file extension
	contentType := "video/mp2t" // Default for .ts files
	if strings.HasSuffix(segmentName, ".m4s") || strings.HasSuffix(segmentName, ".mp4") {
		contentType = "video/mp4"
	} else if strings.HasSuffix(segmentName, ".vtt") || strings.HasSuffix(segmentName, ".webvtt") {
		contentType = "text/vtt"
	} else if strings.HasSuffix(segmentName, ".m3u8") {
		// e.g. stream_vtt.m3u8 (FFmpeg-generated subtitle rendition playlist) hits this handler
		contentType = "application/vnd.apple.mpegurl"
	}

	w.Header().Set("Content-Type", contentType)
	if strings.HasSuffix(segmentName, ".vtt") || strings.HasSuffix(segmentName, ".webvtt") || strings.HasSuffix(segmentName, ".m3u8") {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "no-store, max-age=0")
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if !fmp4Copy { // fragments are assembled per request; no byte ranges
		w.Header().Set("Accept-Ranges", "bytes")
	}

	// Set Content-Length explicitly for fMP4 segments (required by iOS/tvOS)
	w.Header().Set("Content-Length", strconv.FormatInt(segmentSize, 10))

	// Track bytes served
	session.mu.Lock()
	session.BytesStreamed += segmentSize
	session.mu.Unlock()

	// First playback frame: when the first media segment response is about to
	// be written, snapshot t4 and emit the click→first-frame sample. Only
	// actual segment requests (segmentN.ext) count — init.mp4 / captions / VTT
	// playlist fetches do not constitute a playback frame. Emits exactly once
	// per session (FirstSegmentSentAt transitions zero → set).
	emitLatency := false
	if parsedSegmentOK {
		session.mu.Lock()
		if session.FirstSegmentSentAt.IsZero() {
			session.FirstSegmentSentAt = time.Now()
			emitLatency = true
		}
		sentAt := session.FirstSegmentSentAt
		readyAt := session.FirstSegmentTime
		createdAt := session.StreamStartTime
		sessionID := session.ID
		prequeueID := session.PrequeueID
		serviceType := session.ServiceType
		serviceProvider := session.ServiceProvider
		session.mu.Unlock()
		if emitLatency && prequeueID != "" && m.latencyTracker != nil && !sentAt.IsZero() {
			requestedAt, prequeueReadyAt := m.latencyTracker.PrequeueTimes(prequeueID)
			m.latencyTracker.Record(PlaybackLatencySample{
				PrequeueID:          prequeueID,
				SessionID:           sessionID,
				ServiceType:         serviceType,
				ServiceProvider:     serviceProvider,
				ClientRequestedAt:   requestedAt,
				PrequeueReadyAt:     prequeueReadyAt,
				HLSSessionCreatedAt: createdAt,
				FirstSegmentReadyAt: readyAt,
				FirstSegmentSentAt:  sentAt,
			})
		}
	}

	serveStart := time.Now()
	if fmp4Copy {
		_, _ = fragment.WriteTo(w)
	} else {
		http.ServeFile(w, r, segmentPath)
	}
	serveDuration := time.Since(serveStart)

	// Update LastSegmentServed after successful serve (parse segment number again)
	var servedSegmentNum int
	if _, err := fmt.Sscanf(segmentName, "segment%d.", &servedSegmentNum); err == nil {
		session.mu.Lock()
		if servedSegmentNum > session.LastSegmentServed {
			session.LastSegmentServed = servedSegmentNum
		}
		session.mu.Unlock()
	}

	totalDuration := time.Since(requestStart)
	log.Printf("[hls] segment served: session=%s segment=%s size=%d bytes serve_time=%v total_time=%v",
		sessionID, segmentName, segmentSize, serveDuration, totalDuration)

	m.noteCastSegmentDelivery(session, r, servedSegmentNum, segmentSize, serveDuration)

	// Clean up old segments to save disk space.
	// No live session uses FFmpeg's delete_segments (see liveHLSOutputArgs), so every
	// live target — native and compatibility alike — is pruned here, consumption-paced
	// off the served/requested high-water mark with a fixed keep-behind window.
	// VOD uses buffer-aware deleteOldSegments.
	if session.isTimeshiftSession() {
		go m.pruneTimeshiftSegments(session)
	} else if session.IsLive {
		go m.deleteOldLiveTransmuxSegments(session, servedSegmentNum)
	} else {
		go m.deleteOldSegments(session, segmentName)
	}
}

// ServeSubtitles serves the sidecar VTT file for fMP4/HDR sessions
// The VTT file grows progressively as FFmpeg processes the stream, so we serve whatever is available
// Supports ?track=N query parameter to serve a different subtitle track than the one selected when creating the session
func (m *HLSManager) ServeSubtitles(w http.ResponseWriter, r *http.Request, sessionID string) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	// Check if a specific track is requested via query parameter
	requestedTrackStr := r.URL.Query().Get("track")
	requestedTrack := session.SubtitleTrackIndex // Default to session's original track

	if requestedTrackStr != "" {
		if parsed, err := strconv.Atoi(requestedTrackStr); err == nil && parsed >= 0 {
			requestedTrack = parsed
		}
	}

	waitForCue := r.URL.Query().Get("wait") == "1"
	m.ServeSubtitleTrack(w, r, sessionID, requestedTrack, waitForCue)
}
