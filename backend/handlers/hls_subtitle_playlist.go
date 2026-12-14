package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (m *HLSManager) ServeSubtitlePlaylist(w http.ResponseWriter, r *http.Request, sessionID string, subtitleTrack int) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	session.mu.Lock()
	session.LastSegmentRequest = time.Now()
	session.mu.Unlock()

	subtitleStreams := m.getSessionSubtitleStreams(session)
	var selectedStream *subtitleStreamInfo
	for i := range subtitleStreams {
		if subtitleStreams[i].Index == subtitleTrack {
			selectedStream = &subtitleStreams[i]
			break
		}
	}
	if selectedStream == nil {
		http.Error(w, "subtitle track not found", http.StatusNotFound)
		return
	}

	duration := session.Duration - session.TranscodingOffset
	if duration <= 0 {
		duration = session.Duration
	}
	if duration <= 0 {
		duration = hlsSegmentDuration
	}

	authToken := r.URL.Query().Get("token")
	if authToken == "" {
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			authToken = strings.TrimPrefix(authHeader, "Bearer ")
		}
	}

	targetDuration := int(math.Ceil(duration))
	if targetDuration < 1 {
		targetDuration = 1
	}

	playlistContent := fmt.Sprintf(
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:%.3f,\nsubtitles-%d.vtt?reload=%d\n",
		targetDuration,
		duration,
		subtitleTrack,
		time.Now().UnixNano(),
	)
	playlistContent = appendAuthTokenToPlaylist(playlistContent, hlsChildAuthQuery(r, authToken))

	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Range, Content-Type")
	_, _ = w.Write([]byte(playlistContent))
}

func (m *HLSManager) restartCastTranscodingForSegment(session *HLSSession, requestedSegment int) {
	session.restartMu.Lock()
	defer session.restartMu.Unlock()
	highestAvailable := m.findHighestSegmentNumber(session)
	plan, shouldRestart := castSegmentRestartPlan(session, requestedSegment, highestAvailable)
	if !shouldRestart {
		return
	}

	ext := ".ts"
	if session.usesStableCopyTimeline() && session.CopyPlan.FMP4 {
		ext = ".mp4"
	}
	segmentPath := filepath.Join(session.OutputDir, fmt.Sprintf("segment%d%s", requestedSegment, ext))
	if _, err := os.Stat(segmentPath); err == nil &&
		(!session.usesStableCopyTimeline() || m.stableCopySegmentComplete(session, requestedSegment)) {
		return
	}

	session.mu.Lock()
	// Another segment request may already have moved the active run close
	// enough to satisfy this request sequentially. (Not for stable copy: its
	// plan already accounts for segments the run has passed or that were
	// cleaned up, which the nearby check cannot see.)
	if !session.usesStableCopyTimeline() && !session.Completed &&
		((requestedSegment >= session.SegmentStartNumber &&
			requestedSegment <= session.SegmentStartNumber+castOnDemandLeadSegments) ||
			(session.LastSegmentServed >= 0 &&
				requestedSegment > session.LastSegmentServed &&
				requestedSegment <= session.LastSegmentServed+castOnDemandLeadSegments)) {
		session.mu.Unlock()
		return
	}

	log.Printf("[hls] session %s: stable Cast timeline jump to segment %d (media %.3fs, source %.3fs, highest available=%d)",
		session.ID, plan.SegmentStartNumber, plan.OutputTimestampOffset, plan.TranscodingOffset, highestAvailable)
	session.mu.Unlock()

	m.restartCastTranscodingAt(session, plan)
}

// restartCastTranscodingAt replaces the running FFmpeg with one that resumes
// the stable Cast timeline at plan.SegmentStartNumber. Callers own the decision
// (timeline jump, quality change); this only performs the swap.
func (m *HLSManager) restartCastTranscodingAt(session *HLSSession, plan castSegmentRestart) {
	session.mu.Lock()
	session.SeekInProgress = true
	if session.Cancel != nil {
		session.Cancel()
	}
	session.FFmpegCmd = nil
	session.FFmpegPID = 0
	session.Completed = false
	session.LastSegmentServed = -1
	session.FinalSegmentCount = -1
	session.TranscodingOffset = plan.TranscodingOffset
	session.SegmentStartNumber = plan.SegmentStartNumber
	if session.usesStableCopyTimeline() {
		// The throttle compares output against the furthest request; after a
		// seek back that high-water mark is stale and would let FFmpeg copy
		// (and download) everything up to it at full speed.
		session.MaxSegmentRequested = plan.SegmentStartNumber
		session.MinSegmentRequested = -1
	}
	session.CreatedAt = time.Now()
	session.LastSegmentRequest = time.Now()
	session.RecoveryAttempts = 0
	session.sourceHealth.restarted()
	cachedForceAAC := session.forceAAC
	youtubeVideoURL := session.YouTubeVideoURL
	youtubeAudioURL := session.YouTubeAudioURL
	youtubeProxyURL := session.YouTubeProxyURL
	session.mu.Unlock()

	// Let the cancelled process release its output files before the replacement
	// process writes the same stable playlist.
	time.Sleep(25 * time.Millisecond)
	if session.usesStableCopyTimeline() {
		// The new run cuts at every start known now; concurrent requests
		// for the old run's open segment must not restart it again.
		session.setCopyRunSegments(len(session.copyStarts()))
		m.resetStableCopyFrom(session, plan.SegmentStartNumber)
	}

	newCtx, newCancel := context.WithCancel(context.Background())
	session.mu.Lock()
	session.Cancel = newCancel
	session.SeekInProgress = false
	session.mu.Unlock()

	go func(segmentStart int) {
		var err error
		if youtubeVideoURL != "" && youtubeAudioURL != "" {
			err = m.startYouTubeTranscoding(newCtx, session, youtubeVideoURL, youtubeAudioURL, youtubeProxyURL)
		} else {
			err = m.startTranscoding(newCtx, session, cachedForceAAC)
		}
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}

		log.Printf("[hls] session %s: stable Cast segment restart failed: %v", session.ID, err)
		session.mu.Lock()
		if session.SegmentStartNumber == segmentStart {
			session.Completed = true
			session.FatalError = err.Error()
			session.FatalErrorTime = time.Now()
		}
		session.mu.Unlock()
	}(plan.SegmentStartNumber)
}

// isChromecastReceiverRequest reports whether a segment request came from the
// Cast receiver itself rather than the sender app warming the backlog. Only the
// receiver's pull rate says anything about the link that has to sustain
// playback.
func isChromecastReceiverRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return strings.Contains(r.Header.Get("User-Agent"), "CrKey")
}

// noteCastSegmentDelivery watches how fast the Cast receiver is actually
// pulling segments and drops a 1080p compatibility transcode to 720p once the
// link has proven it cannot keep up. The switch happens at the next segment the
// receiver will ask for, so the stable Cast timeline stays intact.
func (m *HLSManager) noteCastSegmentDelivery(session *HLSSession, r *http.Request, servedSegment int, segmentBytes int64, serveDuration time.Duration) {
	if session == nil || !session.usesStableCastTimeline() || !isChromecastReceiverRequest(r) {
		return
	}

	session.mu.Lock()
	if servedSegment < session.SegmentStartNumber+castSlowServeWarmupSegments {
		session.castSlowServes = 0
		session.mu.Unlock()
		return
	}
	if !castServeIsSlow(serveDuration, segmentBytes) {
		session.castSlowServes = 0
		session.mu.Unlock()
		return
	}
	session.castSlowServes++
	slowStreak := session.castSlowServes
	capHeight := session.CastMaxHeight
	if !castShouldDropToFallbackHeight(slowStreak, capHeight) {
		session.mu.Unlock()
		log.Printf("[hls] session %s: slow Cast segment delivery %d/%d (segment=%d size=%d serve_time=%v)",
			session.ID, slowStreak, castSlowServeStreak, servedSegment, segmentBytes, serveDuration)
		return
	}
	session.CastMaxHeight = legacyCastHDMaxHeight
	session.castSlowServes = 0
	duration := session.Duration
	startOffset := session.StartOffset
	session.mu.Unlock()

	restartSegment := servedSegment + 1
	timelineOffset := float64(restartSegment) * hlsSegmentDuration
	transcodingOffset := startOffset + timelineOffset
	if duration > 0 && transcodingOffset >= duration {
		log.Printf("[hls] session %s: slow Cast link near end of stream; keeping current quality", session.ID)
		return
	}

	log.Printf("[hls] session %s: Cast receiver cannot sustain 1080p (serve_time=%v for %d bytes); dropping to 720p from segment %d",
		session.ID, serveDuration, segmentBytes, restartSegment)
	session.restartMu.Lock()
	defer session.restartMu.Unlock()
	m.restartCastTranscodingAt(session, castSegmentRestart{
		SegmentStartNumber:    restartSegment,
		TranscodingOffset:     transcodingOffset,
		OutputTimestampOffset: timelineOffset,
	})
}
