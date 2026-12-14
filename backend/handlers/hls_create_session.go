package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/internal/transcodepolicy"
	"novastream/services/streaming"
)

// buildLocalWebDAVURLFromPath builds a WebDAV URL from just a path (no session required).
// This is used for probing usenet content where we don't have a session yet.
func (m *HLSManager) buildLocalWebDAVURLFromPath(path string) (string, bool) {
	if isRemoteMediaProviderPath(path) {
		return "", false
	}

	m.localAccessMu.RLock()
	base := m.localWebDAVBaseURL
	prefix := m.localWebDAVPrefix
	m.localAccessMu.RUnlock()

	if base == "" || prefix == "" {
		return "", false
	}

	path = strings.TrimSpace(path)
	if path == "" {
		return "", false
	}

	// Normalize path to start with /
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	// If path starts with /webdav, use it directly; otherwise prepend the prefix
	if !strings.HasPrefix(path, prefix) {
		path = prefix + path
	}

	full := strings.TrimRight(base, "/") + path
	log.Printf("[hls] built local WebDAV URL from path: %s", requestsecurity.URLForLog(full))
	return full, true
}

// CreateSession starts a new HLS transcoding session
func (m *HLSManager) CreateSession(ctx context.Context, path string, originalPath string, hasDV bool, dvProfile string, hasHDR bool, forceAAC bool, startOffset float64, transcodingOffset float64, audioTrackIndex int, subtitleTrackIndex int, profileID string, profileName string, clientIP string, castMode bool, prequeueType string, playbackTarget string, durationHint float64, castReceiverHost string) (*HLSSession, error) {
	sessionID := generateSessionID()
	outputDir := filepath.Join(m.baseDir, sessionID)

	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, fmt.Errorf("create session directory: %w", err)
	}

	// Use background context so transcoding continues after HTTP response
	// The original ctx is only used for the initial setup
	bgCtx, cancel := context.WithCancel(context.Background())

	// Check if the path is an external URL (e.g., from AIOStreams pre-resolved streams)
	isExternalURL := strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://")

	// For external URLs (like Comet/AIOstreams), resolve redirects upfront to get the actual
	// debrid CDN URL. This is critical because Comet URLs are API endpoints that redirect,
	// and repeatedly following redirects during probing causes timeouts.
	if isExternalURL {
		resolvedURL, err := m.resolveExternalURL(ctx, path)
		if err != nil {
			if errors.Is(err, errExternalStreamPlaceholder) {
				cancel()
				_ = os.RemoveAll(outputDir)
				return nil, err
			}
			log.Printf("[hls] session %s: failed to resolve external URL, using original: %v", sessionID, err)
			// Continue with original URL - ffmpeg/ffprobe can follow redirects
		} else if resolvedURL != path {
			log.Printf("[hls] session %s: using resolved URL for probing and FFmpeg: %s", sessionID, requestsecurity.URLForLog(resolvedURL))
			path = resolvedURL
		}
	}

	// Unified probe: extract duration, color metadata, audio/subtitle streams in a single ffprobe call
	// This replaces 4 separate ffprobe invocations with 1, significantly reducing playback start time
	var duration float64
	metadataDuration := durationHint
	if durationProvider, ok := m.streamer.(streaming.DurationProvider); ok {
		if providerDuration, durationErr := durationProvider.GetDuration(ctx, path); durationErr == nil && providerDuration > 0 {
			metadataDuration = providerDuration
		}
	}
	var probeData *UnifiedProbeResult
	if m.ffprobePath != "" && (m.streamer != nil || isExternalURL) {
		log.Printf("[hls] running unified probe for session %s path=%q", sessionID, path)
		if pd, probeErr := m.probeAllMetadata(ctx, path); probeErr != nil && errors.Is(probeErr, streaming.ErrStaleTorrent) {
			cancel()
			os.RemoveAll(outputDir)
			return nil, probeErr
		} else if probeErr == nil && pd != nil {
			probeData = pd
			duration = pd.Duration
			log.Printf("[hls] unified probe for session %s: duration=%.2fs startTime=%.3fs colorTransfer=%q audioStreams=%d",
				sessionID, duration, pd.StartTime, pd.ColorTransfer, len(pd.AudioStreams))

			// Check for incorrect color tagging on DV Profile 8 content
			// Some re-encodes (e.g., YTS) have DV RPU data but wrong color metadata (bt709 instead of smpte2084)
			// The DV RPU's color transforms are designed for HDR base layer, causing saturated colors when applied to bt709
			// NOTE: Only apply this check for Profile 8 (dvhe.08.xx) with explicit bt709 tagging
			// Profile 5 (dvhe.05.xx) uses dual-layer and may have empty color metadata - that's expected
			isProfile8 := strings.HasPrefix(dvProfile, "dvhe.08")
			if hasDV && isProfile8 && pd.ColorTransfer == "bt709" {
				log.Printf("[hls] session %s: WARNING - DV Profile 8 content has bt709 color tagging, disabling DV to prevent saturated colors", sessionID)
				hasDV = false
				hasHDR = true // DV Profile 8 has HDR10 fallback, enable HDR mode
			}
		} else if probeErr != nil {
			log.Printf("[hls] failed unified probe for session %s: %v", sessionID, probeErr)
		}
	}
	duration = resolvedSessionDuration(duration, metadataDuration)

	// A running recording is still being written: whatever duration the
	// partial file probes to (or the schedule hints) is not its length. Keep
	// the duration unknown so the playlist stays EVENT and FFmpeg is not cut
	// off with -t; the session follows the file instead (hls_growing.go).
	growingSource := m.sourceIsGrowing(ctx, path)
	writtenDuration := 0.0
	if growingSource {
		log.Printf("[hls] session %s: source is still being written (probed duration %.2fs); following it as it grows", sessionID, duration)
		writtenDuration = duration
		duration = 0
	}

	if math.IsNaN(startOffset) || math.IsInf(startOffset, 0) || startOffset < 0 {
		startOffset = 0
	}
	if duration > 0 && startOffset >= duration {
		startOffset = math.Max(duration-4, 0)
	}

	normalizedPlaybackTarget := strings.ToLower(strings.TrimSpace(playbackTarget))

	// "web-stable" asks for a browser playlist covering the whole title, where
	// any point can be seeked to directly. Browser-compatible H.264 with a
	// readable keyframe index is copied (stable copy timeline); anything else
	// falls back to the stable Cast-style compatibility transcode.
	var copySegmentStarts []float64
	var copyPlan stableCopyPlan
	var growingIndex *growingCopyIndex
	clientCaps := hlsClientCapsFrom(ctx)
	// Video transcoding disabled server-wide: every session copies its video. Cast needs the
	// compatibility encode and does not play; a browser session gets a copy timeline, as the
	// Jellyfin bridge's own switch does (a title that cannot be copied fails there).
	allow := transcodepolicy.From(ctx)
	noVideoEncode := m.videoTranscodingDisabled() && !allow.Video
	if noVideoEncode {
		if castMode {
			cancel()
			_ = os.RemoveAll(outputDir)
			return nil, fmt.Errorf("%w: casting needs the video encoded", errTranscodingDisabled)
		}
		forced := HLSClientCaps{}
		if clientCaps != nil {
			forced = *clientCaps
		}
		forced.ForceVideoCopy, forced.NoVideoCopy = true, false
		clientCaps = &forced
	}
	// The /watch player plays a title its stable copy cannot take as an ordinary web session,
	// which copies too (startTranscoding), instead of being refused.
	refuseUncopyable := clientCaps.forceVideoCopy() && !(noVideoEncode && clientCaps.webFallback())
	if normalizedPlaybackTarget == "web-stable" && growingSource {
		// A copyable recording still being written gets a copy timeline
		// that grows with the file (hls_growing_copy.go). Otherwise it plays
		// as an ordinary web session that follows the file.
		normalizedPlaybackTarget = "web"
		if plan, ok := stableCopyEligible(probeData, hasDV, dvProfile, hasHDR, writtenDuration, clientCaps); ok {
			starts, index, planErr := m.planGrowingCopySegments(ctx, path, originalPath, probeData, writtenDuration)
			if planErr != nil {
				log.Printf("[hls] session %s: growing copy timeline unavailable (%v); following the file without one", sessionID, planErr)
			} else {
				copyPlan, copySegmentStarts, growingIndex = plan, starts, index
				log.Printf("[hls] session %s: growing copy timeline with %d keyframe-aligned segments so far (up to %.1fs) codec=%s fmp4=%v",
					sessionID, len(starts), starts[len(starts)-1], plan.Codec, plan.FMP4)
			}
		}
		if copySegmentStarts == nil && clientCaps.webFallback() {
			// Following the file as a web session: the browser gets AAC (MPEG-TS segments), as
			// for a finished recording without a stable copy below.
			forceAAC = true
		}
	} else if normalizedPlaybackTarget == "web-stable" {
		normalizedPlaybackTarget = "web"
		if plan, ok := stableCopyEligible(probeData, hasDV, dvProfile, hasHDR, duration, clientCaps); ok {
			copyPlan = plan
			log.Printf("[hls] session %s: stable copy plan codec=%s range=%s fmp4=%v tag=%q dv=%q colorfix=%q output=%s rebuildConfig=%v",
				sessionID, plan.Codec, plan.RangeType, plan.FMP4, plan.Tag, plan.DV, plan.ColorFix, plan.OutputRange, plan.RebuildConfig)
			starts, planErr := m.planStableCopySegments(ctx, path, originalPath, probeData, duration, clientCaps.forceVideoCopy())
			if planErr != nil && refuseUncopyable {
				cancel()
				_ = os.RemoveAll(outputDir)
				return nil, fmt.Errorf("%w: transcoding is disabled and the stream cannot be copied: %v", errTranscodingDisabled, planErr)
			} else if planErr != nil {
				log.Printf("[hls] session %s: stable copy unavailable (%v); using stable transcode", sessionID, planErr)
			} else {
				copySegmentStarts = starts
				logStableCopyPlan(sessionID, starts, duration)
			}
		} else {
			codec := ""
			if probeData != nil {
				codec = probeData.VideoCodec
			}
			if refuseUncopyable {
				cancel()
				_ = os.RemoveAll(outputDir)
				return nil, fmt.Errorf("%w: transcoding is disabled and %q cannot be copied", errTranscodingDisabled, codec)
			}
			log.Printf("[hls] session %s: stable copy not possible (codec=%q dv=%v hdr=%v duration=%.1f); using stable transcode",
				sessionID, codec, hasDV, hasHDR, duration)
		}
		if copySegmentStarts == nil && clientCaps.webFallback() {
			log.Printf("[hls] session %s: no stable copy; playing as a web session (client fallback)", sessionID)
			// A browser's web session gets AAC (MPEG-TS segments): the client asked for
			// forceAAC only in case of a stable copy, which converts just what it must.
			forceAAC = true
		} else {
			castMode = copySegmentStarts == nil
		}
	}

	requestedDirectCastMode := castMode && isDirectCastTarget(normalizedPlaybackTarget, "")
	// Refused for now, whatever the receiver can decode: copying the video is unsafe while
	// playlists assume a fixed segment duration.
	//
	// A copied stream can only be cut at the source's own keyframes, so its segments run whatever
	// length the GOP dictates — 10.4s, 1.6s, 1.1s, 9.8s measured on an ordinary x264 rip. This
	// package derives the segment count as duration/hlsSegmentDuration and synthesises missing
	// entries at that flat duration, so against variable segments the count is roughly double
	// reality and the durations are invented: a receiver plays the real segments, reaches the
	// fiction and stalls, while the server serves instantly and looks healthy.
	//
	// Re-encoding forces a keyframe every hlsSegmentDuration, which is what makes that model
	// true, so the compatibility transcode remains correct. Lifting this means teaching the
	// playlist layer to carry real per-segment durations; the copy envelope below stays intact
	// and tested for that day. Downgrading here rather than deeper keeps DirectCastMode false,
	// so the session is built as compatibility throughout instead of half-converted.
	const directCastPlaylistsSupportVariableSegments = false
	directCastMode := directCastPlaylistsSupportVariableSegments &&
		requestedDirectCastMode &&
		canAttemptDirectCastCopyVideo(probeData, m.lookupCastCapabilities(castReceiverHost))
	if requestedDirectCastMode && !directCastMode {
		// Say so at creation. The startTranscoding-side guard cannot log this
		// case: the session is already built as compatibility by then, so
		// without this line a downgraded direct request is indistinguishable
		// from one the client sent as compatibility.
		codec, width, height := "", 0, 0
		if probeData != nil {
			codec, width, height = probeData.VideoCodec, probeData.VideoWidth, probeData.VideoHeight
		}
		log.Printf("[hls] session %s: direct Cast requested but %s %dx%d is outside the receiver copy envelope (receiver=%q); using compatibility transcode",
			sessionID, codec, width, height, castReceiverHost)
		normalizedPlaybackTarget = "web"
	}
	stableCastMode := castMode && !directCastMode
	subtitleStreamsForSeek := []subtitleStreamInfo(nil)
	if probeData != nil {
		subtitleStreamsForSeek = probeData.SubtitleStreams
	}

	now := time.Now()
	// Use provided transcodingOffset if valid, otherwise default to startOffset
	// transcodingOffset may differ from startOffset when probed keyframe position is used
	actualTranscodingOffset := initialTranscodingOffset(startOffset, transcodingOffset, stableCastMode)
	if startOffset > 0 && shouldPreferRequestedTranscodingOffset(normalizedPlaybackTarget, probeData, subtitleStreamsForSeek, subtitleTrackIndex) {
		actualTranscodingOffset = startOffset
		log.Printf("[hls] session %s: using requested start %.3fs instead of probed keyframe %.3fs for accurate web subtitle seek",
			sessionID, startOffset, transcodingOffset)
	}

	session := &HLSSession{
		ID:                      sessionID,
		Path:                    path,
		OriginalPath:            originalPath,
		OutputDir:               outputDir,
		CreatedAt:               now,
		LastAccess:              now,
		Cancel:                  cancel,
		HasDV:                   hasDV,
		DVProfile:               dvProfile,
		HasHDR:                  hasHDR,
		Duration:                duration,
		StartOffset:             startOffset,
		TranscodingOffset:       actualTranscodingOffset, // May differ from StartOffset if keyframe-aligned
		ActualStartOffset:       actualTranscodingOffset, // For subtitle sync
		ProfileID:               profileID,
		ProfileName:             profileName,
		ClientIP:                clientIP,
		AudioTrackIndex:         audioTrackIndex,
		SubtitleTrackIndex:      subtitleTrackIndex,
		StreamStartTime:         now,
		LastSegmentRequest:      now,       // Initialize to now to avoid immediate timeout
		MinSegmentRequested:     -1,        // Initialize to -1 (no segments requested yet)
		MaxSegmentRequested:     -1,        // Initialize to -1 (no segments requested yet)
		LastPlaybackSegment:     -1,        // Initialize to -1 (no keepalive time reported yet)
		LastSegmentServed:       -1,        // Initialize to -1 (no segments served yet)
		EarliestBufferedSegment: -1,        // Initialize to -1 (no buffer info reported yet)
		FinalSegmentCount:       -1,        // Initialize to -1 (transcoding still running)
		ProbeData:               probeData, // Cache unified probe results for startTranscoding
		subtitleExtractOffsets:  make(map[int]float64),
		CastMode:                castMode,
		DirectCastMode:          directCastMode,
		PrequeueType:            prequeueType, // "", "details", or "next_episode"
		PlaybackTarget:          normalizedPlaybackTarget,
		CastReceiverHost:        castReceiverHost,
		StableCopy:              copySegmentStarts != nil,
		CopySegmentStarts:       copySegmentStarts,
		copyIndex:               growingIndex,
		ClientCaps:              clientCaps,
		CopyPlan:                copyPlan,
		NoVideoEncode:           noVideoEncode,
		NoAudioEncode:           m.audioTranscodingDisabled() && !allow.Audio && !castMode, // Cast keeps its AAC: receivers decode few surround codecs
		GrowingSource:           growingSource,
		SourceGrowing:           growingSource,
	}
	if session.StableCopy {
		// The playlist always covers the whole title; a requested start just
		// begins FFmpeg at the segment containing it.
		startNumber := session.stableCopySegmentIndex(startOffset)
		segmentStart, _ := session.stableCopySegmentStart(startNumber)
		session.SegmentStartNumber = startNumber
		session.TranscodingOffset = segmentStart
		session.ActualStartOffset = segmentStart
		session.SubtitleTrackIndex = -1 // subtitles are delivered as sidecars
	}

	m.mu.Lock()
	m.sessions[sessionID] = session
	m.mu.Unlock()

	// Start FFmpeg transcoding in background with background context
	go func() {
		if err := m.startTranscoding(bgCtx, session, forceAAC); err != nil {
			log.Printf("[hls] session %s transcoding failed: %v", sessionID, err)
			session.mu.Lock()
			session.Completed = true
			session.mu.Unlock()
		}
	}()

	log.Printf("[hls] created session %s for path %q (DV=%v, duration=%.2fs, startOffset=%.2fs)", sessionID, path, hasDV, duration, startOffset)

	// Web warm starts (resume) previously returned before any segment existed. That races the
	// browser attaching hls.js to a not-yet-stable first segment and has been observed to
	// buffer forever without canplay. In-session seek waits for the playlist — do the same
	// for web create-with-offset. Cold starts (offset 0) and native clients still return
	// immediately so startup latency stays low.
	if actualTranscodingOffset > 0 && isWebBrowserPlaybackTarget(normalizedPlaybackTarget) {
		if waited, size := m.waitForPlaylistReady(session, 10*time.Second); waited {
			log.Printf("[hls] session %s: web warm-start playlist ready (%d bytes)", sessionID, size)
		} else {
			log.Printf("[hls] session %s: web warm-start timed out waiting for playlist; returning anyway", sessionID)
		}
	} else {
		// Return immediately - modern HLS players (AVPlayer, ExoPlayer) handle empty playlists
		// by polling until segments are available. This eliminates the 5-6 second blocking wait.
		log.Printf("[hls] session %s: returning immediately, FFmpeg transcoding in background", sessionID)
	}

	// Note: FFmpeg always numbers segments from 0 for the remaining timeline after -ss.
	// session.StartOffset is the absolute timeline position for UI/progress only; the
	// player must keep media currentTime near 0 (hlsPlaybackOffset holds the absolute base).
	return session, nil
}

// waitForPlaylistReady blocks until stream.m3u8 exists with media content, or maxWait elapses.
// Returns whether the playlist was ready and its size in bytes.
func (m *HLSManager) waitForPlaylistReady(session *HLSSession, maxWait time.Duration) (bool, int) {
	if session == nil || maxWait <= 0 {
		return false, 0
	}
	session.mu.RLock()
	outputDir := session.OutputDir
	session.mu.RUnlock()
	playlistPath := filepath.Join(outputDir, "stream.m3u8")
	pollInterval := 25 * time.Millisecond
	waitStart := time.Now()
	for {
		if data, err := os.ReadFile(playlistPath); err == nil && playlistHasMediaSegment(data) {
			return true, len(data)
		}
		if time.Since(waitStart) > maxWait {
			return false, 0
		}
		time.Sleep(pollInterval)
	}
}

func resolvedSessionDuration(probedDuration, durationHint float64) float64 {
	if probedDuration > 0 && !math.IsNaN(probedDuration) && !math.IsInf(probedDuration, 0) {
		return probedDuration
	}
	const maxDurationHint = 7 * 24 * 60 * 60
	if durationHint <= 0 || durationHint > maxDurationHint || math.IsNaN(durationHint) || math.IsInf(durationHint, 0) {
		return 0
	}
	return durationHint
}
