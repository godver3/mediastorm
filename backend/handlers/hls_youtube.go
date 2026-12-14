package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
)

// CreateYouTubeSession starts an HLS session from separate YouTube video/audio URLs.
func (m *HLSManager) CreateYouTubeSession(ctx context.Context, videoURL, audioURL, originalURL, proxyURL, profileID, profileName, clientIP string) (*HLSSession, error) {
	sessionID := generateSessionID()
	outputDir := filepath.Join(m.baseDir, sessionID)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, fmt.Errorf("create session directory: %w", err)
	}

	bgCtx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	session := &HLSSession{
		ID:                      sessionID,
		Path:                    "youtube-hls:" + originalURL,
		OriginalPath:            originalURL,
		OutputDir:               outputDir,
		CreatedAt:               now,
		LastAccess:              now,
		Cancel:                  cancel,
		ProfileID:               profileID,
		ProfileName:             profileName,
		ClientIP:                clientIP,
		AudioTrackIndex:         -1,
		SubtitleTrackIndex:      -1,
		StreamStartTime:         now,
		LastSegmentRequest:      now,
		MinSegmentRequested:     -1,
		MaxSegmentRequested:     -1,
		LastPlaybackSegment:     -1,
		LastSegmentServed:       -1,
		EarliestBufferedSegment: -1,
		FinalSegmentCount:       -1,
		subtitleExtractOffsets:  make(map[int]float64),
		PlaybackTarget:          "youtube",
		YouTubeVideoURL:         videoURL,
		YouTubeAudioURL:         audioURL,
		YouTubeProxyURL:         strings.TrimSpace(proxyURL),
	}

	m.mu.Lock()
	m.sessions[sessionID] = session
	m.mu.Unlock()

	log.Printf("[hls-youtube] created session %s for %s proxy=%v video={%s} audio={%s}",
		sessionID,
		originalURL,
		strings.TrimSpace(proxyURL) != "",
		youtubeMediaURLLogSummary(videoURL),
		youtubeMediaURLLogSummary(audioURL))

	startupErr := make(chan error, 1)
	go func() {
		if err := m.startYouTubeTranscoding(bgCtx, session, videoURL, audioURL, proxyURL); err != nil {
			if errors.Is(err, context.Canceled) {
				log.Printf("[hls-youtube] session %s transcoding cancelled", sessionID)
				return
			}
			log.Printf("[hls-youtube] session %s transcoding failed: %v", sessionID, err)
			session.mu.Lock()
			session.Completed = true
			session.FatalError = err.Error()
			session.FatalErrorTime = time.Now()
			session.mu.Unlock()
			select {
			case startupErr <- err:
			default:
			}
		}
	}()

	// yt-dlp URLs can expire or be rejected by the CDN immediately. If FFmpeg
	// fails during startup, surface that through /youtube/hls/start so callers
	// can fall back before navigating to a playlist that will never exist. When
	// FFmpeg is healthy, wait until the playlist references real media and the
	// first two segments exist so TV players do not mount into an immediate
	// segment-boundary rebuffer.
	cleanupStartupFailure := func() {
		cancel()
		m.mu.Lock()
		delete(m.sessions, sessionID)
		m.mu.Unlock()
	}
	readyTimer := time.NewTimer(youtubeStartupReadyTimeout)
	defer readyTimer.Stop()
	readyTicker := time.NewTicker(youtubeStartupReadyPollInterval)
	defer readyTicker.Stop()
	lastPlaylistBytes := 0
	var lastSegment0Bytes int64
	var lastSegment1Bytes int64

	for {
		playlistBytes, segment0Bytes, segment1Bytes, ready := youtubeStartupMediaReady(session)
		lastPlaylistBytes = playlistBytes
		lastSegment0Bytes = segment0Bytes
		lastSegment1Bytes = segment1Bytes
		if ready {
			log.Printf("[hls-youtube] session %s startup media ready elapsed=%s playlistBytes=%d segment0Bytes=%d segment1Bytes=%d",
				sessionID,
				time.Since(now).Round(time.Millisecond),
				playlistBytes,
				segment0Bytes,
				segment1Bytes)
			break
		}

		select {
		case err := <-startupErr:
			log.Printf("[hls-youtube] session %s startup failed elapsed=%s playlistBytes=%d segment0Bytes=%d segment1Bytes=%d video={%s} audio={%s}: %v",
				sessionID,
				time.Since(now).Round(time.Millisecond),
				lastPlaylistBytes,
				lastSegment0Bytes,
				lastSegment1Bytes,
				youtubeMediaURLLogSummary(videoURL),
				youtubeMediaURLLogSummary(audioURL),
				err)
			cleanupStartupFailure()
			return nil, err
		case <-readyTicker.C:
			continue
		case <-readyTimer.C:
			log.Printf("[hls-youtube] session %s startup readiness timeout elapsed=%s playlistBytes=%d segment0Bytes=%d segment1Bytes=%d rejecting incomplete session",
				sessionID,
				time.Since(now).Round(time.Millisecond),
				lastPlaylistBytes,
				lastSegment0Bytes,
				lastSegment1Bytes)
			cleanupStartupFailure()
			return nil, fmt.Errorf(
				"youtube HLS startup timed out before two segments were ready (playlistBytes=%d segment0Bytes=%d segment1Bytes=%d)",
				lastPlaylistBytes,
				lastSegment0Bytes,
				lastSegment1Bytes,
			)
		case <-ctx.Done():
			cleanupStartupFailure()
			return nil, ctx.Err()
		}
	}

	return session, nil
}

func youtubeStartupMediaReady(session *HLSSession) (int, int64, int64, bool) {
	if session == nil {
		return 0, 0, 0, false
	}

	playlistPath := filepath.Join(session.OutputDir, "stream.m3u8")
	content, err := os.ReadFile(playlistPath)
	if err != nil || !playlistHasMediaSegment(content) {
		return len(content), 0, 0, false
	}

	segment0Info, err := os.Stat(filepath.Join(session.OutputDir, "segment0.ts"))
	if err != nil || segment0Info.Size() <= 0 {
		return len(content), 0, 0, false
	}

	segment1Info, err := os.Stat(filepath.Join(session.OutputDir, "segment1.ts"))
	if err != nil || segment1Info.Size() <= 0 {
		return len(content), segment0Info.Size(), 0, false
	}

	return len(content), segment0Info.Size(), segment1Info.Size(), true
}

func ffmpegHTTPProxyArgs(proxyURL string) []string {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return nil
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		return []string{"-http_proxy", proxyURL}
	default:
		return nil
	}
}

func (m *HLSManager) startYouTubeTranscoding(ctx context.Context, session *HLSSession, videoURL, audioURL, proxyURL string) error {
	if m.ffmpegPath == "" {
		return fmt.Errorf("ffmpeg path not configured")
	}

	playlistPath := filepath.Join(session.OutputDir, "stream.m3u8")
	segmentPattern := filepath.Join(session.OutputDir, "segment%d.ts")
	session.mu.RLock()
	startOffset := session.TranscodingOffset
	session.mu.RUnlock()
	args := youtubeTranscodingArgs(videoURL, audioURL, proxyURL, playlistPath, segmentPattern, startOffset)

	cmd := exec.CommandContext(ctx, m.ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	started := time.Now()
	log.Printf("[hls-youtube] session %s: starting FFmpeg segment-safe HLS proxy=%v video={%s} audio={%s}",
		session.ID,
		strings.TrimSpace(proxyURL) != "",
		youtubeMediaURLLogSummary(videoURL),
		youtubeMediaURLLogSummary(audioURL))
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	session.mu.Lock()
	session.FFmpegCmd = cmd
	session.FFmpegPID = cmd.Process.Pid
	session.mu.Unlock()
	log.Printf("[hls-youtube] session %s: FFmpeg pid=%d started elapsed=%s", session.ID, cmd.Process.Pid, time.Since(started).Round(time.Millisecond))

	err := cmd.Wait()
	if ctx.Err() != nil {
		session.mu.Lock()
		if session.FFmpegCmd == cmd {
			session.FFmpegPID = 0
		}
		session.mu.Unlock()
		return ctx.Err()
	}
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}

	highestSegment := -1
	if files, globErr := filepath.Glob(filepath.Join(session.OutputDir, "segment*.ts")); globErr == nil {
		for _, file := range files {
			var segNum int
			if _, scanErr := fmt.Sscanf(filepath.Base(file), "segment%d.ts", &segNum); scanErr == nil && segNum > highestSegment {
				highestSegment = segNum
			}
		}
	}

	session.mu.Lock()
	if session.FFmpegCmd == cmd {
		session.Completed = true
		session.FinalSegmentCount = highestSegment
		session.FFmpegPID = 0
		if err != nil {
			session.FatalError = strings.TrimSpace(stderr.String())
			if session.FatalError == "" {
				session.FatalError = err.Error()
			}
			session.FatalErrorTime = time.Now()
		}
	}
	session.mu.Unlock()

	if err != nil {
		return fmt.Errorf("ffmpeg exited code=%d after %s: %s", exitCode, time.Since(started).Round(time.Millisecond), sanitizeYouTubeMediaURLsInText(strings.TrimSpace(stderr.String())))
	}

	log.Printf("[hls-youtube] session %s: FFmpeg completed segments=%d elapsed=%s", session.ID, highestSegment+1, time.Since(started).Round(time.Millisecond))
	return nil
}

func youtubeTranscodingArgs(videoURL, audioURL, proxyURL, playlistPath, segmentPattern string, startOffset float64) []string {
	args := []string{
		"-nostdin",
		"-y",
		"-loglevel", "error",
		"-protocol_whitelist", "file,http,https,tcp,tls,crypto",
		"-probesize", "1000000",
		"-analyzeduration", "500000",
		"-fflags", "+genpts+discardcorrupt",
	}
	if startOffset > 0 {
		args = append(args, "-noaccurate_seek", "-ss", fmt.Sprintf("%.3f", startOffset))
	}
	args = append(args, ffmpegHTTPProxyArgs(proxyURL)...)
	args = append(args,
		"-user_agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
		"-reconnect", "1",
		"-reconnect_streamed", "1",
		"-reconnect_delay_max", "5",
		"-i", videoURL,
	)
	if startOffset > 0 {
		args = append(args, "-noaccurate_seek", "-ss", fmt.Sprintf("%.3f", startOffset))
	}
	args = append(args, ffmpegHTTPProxyArgs(proxyURL)...)
	args = append(args,
		"-user_agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
		"-reconnect", "1",
		"-reconnect_streamed", "1",
		"-reconnect_delay_max", "5",
		"-i", audioURL,
		"-map", "0:v:0",
		"-map", "1:a:0",
		// Stream-copying arbitrary YouTube GOPs can produce TS segments whose
		// IDR frames do not repeat SPS/PPS. Such segments are not independently
		// decodable even if the playlist advertises EXT-X-INDEPENDENT-SEGMENTS,
		// and KSPlayer/AVPlayer rejects the video track. Re-encode this short
		// trailer path with keyframes aligned to the HLS segment cadence.
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-crf", "21",
		"-profile:v", "high",
		"-level:v", "4.1",
		"-pix_fmt", "yuv420p",
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%.3f)", hlsSegmentDuration),
		"-sc_threshold", "0",
		"-threads", "0",
		"-c:a", "aac",
		"-ac", "2",
		"-b:a", "160k",
		"-ar", "48000",
		"-hls_time", fmt.Sprintf("%.0f", hlsSegmentDuration),
		"-hls_list_size", "0",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_segment_filename", segmentPattern,
		"-f", "hls",
		playlistPath,
	)
	return args
}

// CreateLiveSession creates an HLS session for live TV streams
// Unlike VOD sessions, live sessions don't have a known duration and don't support seeking
func (m *HLSManager) CreateLiveSession(ctx context.Context, liveURL, provider, bucketKey, profileID, profileName, clientIP, playbackTarget string, tuning LiveTuningSettings, liveCCExtractionEnabled bool) (*HLSSession, error) {
	sessionID := generateSessionID()
	outputDir := filepath.Join(m.baseDir, sessionID)

	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, fmt.Errorf("create session directory: %w", err)
	}

	bgCtx, cancel := context.WithCancel(context.Background())

	now := time.Now()
	session := &HLSSession{
		ID:                      sessionID,
		Path:                    liveURL,
		OriginalPath:            liveURL,
		OutputDir:               outputDir,
		CreatedAt:               now,
		LastAccess:              now,
		Cancel:                  cancel,
		IsLive:                  true,
		LiveProvider:            normalizeLiveProvider(provider),
		LiveBucket:              strings.TrimSpace(bucketKey),
		Duration:                0, // Unknown for live
		StartOffset:             0,
		TranscodingOffset:       0,
		StreamStartTime:         now,
		LastSegmentRequest:      now,
		MinSegmentRequested:     -1,
		MaxSegmentRequested:     -1,
		LastPlaybackSegment:     -1,
		LastSegmentServed:       -1,
		EarliestBufferedSegment: -1,
		FinalSegmentCount:       -1, // Initialize to -1 (transcoding still running)
		AudioTrackIndex:         -1, // Use default
		SubtitleTrackIndex:      -1, // No subtitles for live TV
		ProfileID:               profileID,
		ProfileName:             profileName,
		ClientIP:                clientIP,
		PlaybackTarget:          strings.ToLower(strings.TrimSpace(playbackTarget)),
		LiveTuning:              tuning,
		LiveUpstreamKey:         liveUpstreamShareKey(liveURL, tuning),
		LiveCCExtractionEnabled: liveCCExtractionEnabled,
		subtitleExtractOffsets:  make(map[int]float64),
	}

	m.mu.Lock()
	m.sessions[sessionID] = session
	m.mu.Unlock()

	// Start live transcoding in background
	go func() {
		err := m.superviseLiveTranscoding(bgCtx, session)
		session.mu.Lock()
		session.liveSupervisorDone = true
		session.mu.Unlock()
		if err != nil {
			log.Printf("[hls] live session %s transcoding failed: %v", sessionID, err)
			session.mu.Lock()
			session.Completed = true
			if session.SegmentsCreated == 0 && session.FatalError == "" {
				session.FatalError = "Live stream failed before playback started"
				session.FatalErrorTime = time.Now()
			}
			session.mu.Unlock()
		}
	}()

	// Detect closed captions in background when extraction is enabled.
	// Continuous extraction is lazy — starts on first captions.srt request.
	if liveCCExtractionEnabled {
		m.detectAndSetClosedCaptions(session)
	} else {
		session.mu.Lock()
		session.HasClosedCaptions = false
		session.CCDetectionDone = true
		session.mu.Unlock()
		log.Printf("[hls] live session %s: closed caption extraction disabled by settings", sessionID)
	}

	log.Printf("[hls] created live session %s for host %q", sessionID, requestsecurity.URLForLog(liveURL))
	return session, nil
}

func normalizeLiveProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "xtream":
		return "xtream"
	case "stremio":
		return "stremio"
	case "stalker":
		return "stalker"
	default:
		return "m3u"
	}
}
