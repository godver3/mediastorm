package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/streaming"

	"github.com/google/uuid"
)

// getOrCreateSession gets an existing session or creates a new one
func (m *SubtitleExtractManager) getOrCreateSession(ctx context.Context, path string, subtitleTrack int, startOffset float64, format string) (*SubtitleExtractSession, error) {
	format = normalizeSubtitleExtractFormat(format)
	// Create a session key based on path and track
	sessionKey := fmt.Sprintf("%s:%d:%s", path, subtitleTrack, format)

	m.mu.Lock()

	// Check for existing session
	for id, session := range m.sessions {
		if session.Path == path && session.SubtitleTrack == subtitleTrack && session.OutputFormat == format {
			// Calculate offset difference
			offsetDiff := startOffset - session.StartOffset

			// If requested startOffset is significantly different from existing session's startOffset,
			// we need a new session:
			// - Backward seek: existing VTT doesn't have earlier cues
			// - Forward seek: extraction may not have reached that point yet
			// Use 60s threshold to allow normal playback progress but catch seeks
			if offsetDiff < -10 || offsetDiff > 60 {
				log.Printf("[subtitle-extract] existing session %s has startOffset=%.1f but requested %.1f (diff=%.1f), creating new session",
					id, session.StartOffset, startOffset, offsetDiff)
				// Clean up old session
				m.cleanupSessionLocked(session)
				delete(m.sessions, id)
				break // Create new session below
			}
			session.mu.Lock()
			session.LastAccess = time.Now()
			session.mu.Unlock()
			m.mu.Unlock()
			log.Printf("[subtitle-extract] reusing session %s (startOffset=%.1f covers requested %.1f, diff=%.1f)",
				id, session.StartOffset, startOffset, offsetDiff)
			return session, nil
		}
	}

	// Create new session using baseDir for persistent output
	sessionID := uuid.New().String()
	outputDir := filepath.Join(m.baseDir, sessionID)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to create output dir: %w", err)
	}

	vttPath := filepath.Join(outputDir, "subtitles.vtt")
	outputFormat := format
	outputPath := filepath.Join(outputDir, subtitleExtractOutputFileName(format))

	session := &SubtitleExtractSession{
		ID:            sessionID,
		Path:          path,
		SubtitleTrack: subtitleTrack,
		StartOffset:   startOffset,
		OutputFormat:  outputFormat,
		OutputDir:     outputDir,
		VTTPath:       vttPath,
		OutputPath:    outputPath,
		CreatedAt:     time.Now(),
		LastAccess:    time.Now(),
	}

	m.sessions[sessionID] = session
	m.mu.Unlock()

	// Start extraction in background
	go m.startExtraction(session)

	log.Printf("[subtitle-extract] created session %s for path=%s track=%d startOffset=%.1f key=%s", sessionID, path, subtitleTrack, startOffset, sessionKey)
	return session, nil
}

// probeSubtitleStreams gets the list of subtitle streams from a URL
// Uses subtitleStreamInfo type defined in hls.go
func (m *SubtitleExtractManager) probeSubtitleStreams(ctx context.Context, streamURL string) ([]subtitleStreamInfo, error) {
	if m.ffprobePath == "" {
		return nil, fmt.Errorf("ffprobe not configured")
	}

	log.Printf("[subtitle-extract] probing subtitle streams from: %s", requestsecurity.URLForLog(streamURL))

	probeCtx, probeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-select_streams", "s",
		"-show_entries", "stream=index,codec_name",
		"-of", "json",
		"-i", streamURL,
	}

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	output, err := cmd.Output()
	if err != nil {
		log.Printf("[subtitle-extract] ffprobe failed: %v", err)
		return nil, err
	}

	var result struct {
		Streams []struct {
			Index     int    `json:"index"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		log.Printf("[subtitle-extract] failed to parse ffprobe output: %v", err)
		return nil, err
	}

	streams := make([]subtitleStreamInfo, 0, len(result.Streams))
	for _, stream := range result.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		streams = append(streams, subtitleStreamInfo{Index: stream.Index, Codec: codec})
	}

	log.Printf("[subtitle-extract] probe results: %d subtitle streams", len(streams))
	return streams, nil
}

// probeSubtitleStreamsFromProvider probes subtitle streams via the streaming provider
func (m *SubtitleExtractManager) probeSubtitleStreamsFromProvider(ctx context.Context, path string) ([]subtitleStreamInfo, error) {
	if m.ffprobePath == "" {
		return nil, fmt.Errorf("ffprobe not configured")
	}
	if m.streamer == nil {
		return nil, fmt.Errorf("streamer not configured")
	}

	log.Printf("[subtitle-extract] probing subtitle streams from provider path: %s", path)

	request := streaming.Request{
		Path:        path,
		Method:      http.MethodGet,
		RangeHeader: "bytes=0-16777215", // First 16MB should contain stream info
	}

	resp, err := m.streamer.Stream(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to stream for probe: %w", err)
	}
	if resp.Body == nil {
		resp.Close()
		return nil, fmt.Errorf("probe returned empty body")
	}
	defer resp.Close()

	pr, pw := io.Pipe()
	copyDone := make(chan error, 1)

	go func() {
		defer pw.Close()
		buf := make([]byte, 128*1024)
		_, copyErr := io.CopyBuffer(pw, resp.Body, buf)
		copyDone <- copyErr
	}()

	probeCtx, probeCancel := context.WithTimeout(ctx, 30*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-select_streams", "s",
		"-show_entries", "stream=index,codec_name",
		"-of", "json",
		"-i", "pipe:0",
	}

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	cmd.Stdin = pr

	output, err := cmd.Output()
	if err != nil {
		pw.CloseWithError(err)
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}

	var result struct {
		Streams []struct {
			Index     int    `json:"index"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return nil, fmt.Errorf("failed to parse ffprobe output: %w", err)
	}

	streams := make([]subtitleStreamInfo, 0, len(result.Streams))
	for _, stream := range result.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		streams = append(streams, subtitleStreamInfo{Index: stream.Index, Codec: codec})
	}

	log.Printf("[subtitle-extract] probe results: %d subtitle streams", len(streams))
	return streams, nil
}

// startExtraction starts the ffmpeg extraction process
func (m *SubtitleExtractManager) startExtraction(session *SubtitleExtractSession) {
	session.mu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	session.cancel = cancel
	session.mu.Unlock()

	defer func() {
		session.mu.Lock()
		session.extractionDone = true
		session.mu.Unlock()
	}()

	// Get the stream URL from provider
	var streamURL string
	var useDirectProbe bool
	if strings.HasPrefix(session.Path, "http://") || strings.HasPrefix(session.Path, "https://") {
		streamURL = session.Path
		useDirectProbe = true
	} else if directProvider, ok := m.streamer.(streaming.DirectURLProvider); ok {
		url, err := directProvider.GetDirectURL(ctx, session.Path)
		if err == nil && url != "" {
			streamURL = url
			useDirectProbe = true
		} else {
			// Try WebDAV URL as fallback (for usenet paths)
			webdavURL := m.buildWebDAVURL(session.Path)
			if webdavURL != "" {
				log.Printf("[subtitle-extract] using WebDAV URL for session %s: %s", session.ID, requestsecurity.URLForLog(session.Path))
				streamURL = webdavURL
				useDirectProbe = true
			} else {
				log.Printf("[subtitle-extract] failed to get direct URL for session %s: %v", session.ID, err)
				session.mu.Lock()
				session.extractionErr = err
				session.mu.Unlock()
				return
			}
		}
	} else {
		// No direct provider, try WebDAV URL
		webdavURL := m.buildWebDAVURL(session.Path)
		if webdavURL != "" {
			log.Printf("[subtitle-extract] using WebDAV URL for session %s: %s", session.ID, requestsecurity.URLForLog(session.Path))
			streamURL = webdavURL
			useDirectProbe = true
		} else {
			session.mu.Lock()
			session.extractionErr = fmt.Errorf("no direct URL provider available")
			session.mu.Unlock()
			return
		}
	}

	// Probe subtitle streams to get actual stream indices
	var subtitleStreams []subtitleStreamInfo
	var err error
	if useDirectProbe {
		subtitleStreams, err = m.probeSubtitleStreams(ctx, streamURL)
	} else {
		subtitleStreams, err = m.probeSubtitleStreamsFromProvider(ctx, session.Path)
	}
	if err != nil {
		log.Printf("[subtitle-extract] session %s: failed to probe subtitles: %v", session.ID, err)
		session.mu.Lock()
		session.extractionErr = fmt.Errorf("failed to probe subtitle streams: %w", err)
		session.mu.Unlock()
		return
	}

	// Validate track index
	if len(subtitleStreams) == 0 {
		log.Printf("[subtitle-extract] session %s: no subtitle streams found in file", session.ID)
		// Create an empty VTT file so frontend doesn't get errors
		if err := os.WriteFile(session.VTTPath, []byte("WEBVTT\n\n"), 0644); err != nil {
			log.Printf("[subtitle-extract] session %s: failed to create empty VTT: %v", session.ID, err)
		}
		return
	}

	// DEBUG: log all available subtitle streams for track selection debugging
	for i, ss := range subtitleStreams {
		log.Printf("[subtitle-extract] session %s: available subtitle stream [%d] index=%d codec=%s language=%s title=%s",
			session.ID, i, ss.Index, ss.Codec, ss.Language, ss.Title)
	}

	if session.SubtitleTrack < 0 || session.SubtitleTrack >= len(subtitleStreams) {
		log.Printf("[subtitle-extract] session %s: subtitle track %d out of range (file has %d subtitle streams), using track 0",
			session.ID, session.SubtitleTrack, len(subtitleStreams))
		// Fall back to track 0 instead of erroring
		session.SubtitleTrack = 0
	}

	// Get the actual stream index for the selected track
	actualStreamIndex := subtitleStreams[session.SubtitleTrack].Index
	log.Printf("[subtitle-extract] session %s: SELECTED track %d → stream index %d (codec: %s, language: %s, title: %s)",
		session.ID, session.SubtitleTrack, actualStreamIndex, subtitleStreams[session.SubtitleTrack].Codec, subtitleStreams[session.SubtitleTrack].Language, subtitleStreams[session.SubtitleTrack].Title)

	log.Printf("[subtitle-extract] session %s: starting extraction from %s (startOffset=%.1f)", session.ID, requestsecurity.URLForLog(streamURL), session.StartOffset)

	// Build ffmpeg command to extract the subtitle track in the requested output format.
	// Use the absolute stream index, not the relative subtitle index.
	outputFormat := normalizeSubtitleExtractFormat(session.OutputFormat)
	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
	}

	// Add seek offset if specified (must be before -i for input seeking)
	// Use -copyts to preserve original timestamps so VTT cues match video position
	if session.StartOffset > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", session.StartOffset), "-copyts")
		log.Printf("[subtitle-extract] session %s: seeking to %.3f seconds with -copyts", session.ID, session.StartOffset)
	}

	args = append(args,
		"-i", streamURL,
		"-map", fmt.Sprintf("0:%d", actualStreamIndex),
	)

	switch outputFormat {
	case "ass":
		args = append(args,
			"-c:s", "ass",
			"-f", "ass",
			session.OutputPath,
		)
	case "sup":
		args = append(args,
			"-c:s", "copy",
			"-f", "sup",
			session.OutputPath,
		)
	default:
		args = append(args,
			"-c:s", "webvtt",
			"-f", "webvtt",
			"-flush_packets", "1",
			session.OutputPath,
		)
	}

	cmd := exec.CommandContext(ctx, m.ffmpegPath, args...)

	// Capture stderr for logging
	stderr, _ := cmd.StderrPipe()

	session.mu.Lock()
	session.cmd = cmd
	session.mu.Unlock()

	if err := cmd.Start(); err != nil {
		log.Printf("[subtitle-extract] session %s: failed to start ffmpeg: %v", session.ID, err)
		session.mu.Lock()
		session.extractionErr = err
		session.mu.Unlock()
		return
	}

	// Log stderr in background
	go func() {
		if stderr != nil {
			buf := make([]byte, 4096)
			for {
				n, err := stderr.Read(buf)
				if n > 0 {
					log.Printf("[subtitle-extract] session %s ffmpeg: %s", session.ID, string(buf[:n]))
				}
				if err != nil {
					break
				}
			}
		}
	}()

	// Wait for completion
	if err := cmd.Wait(); err != nil {
		if ctx.Err() == context.Canceled {
			log.Printf("[subtitle-extract] session %s: extraction cancelled", session.ID)
		} else {
			log.Printf("[subtitle-extract] session %s: ffmpeg error: %v", session.ID, err)
			session.mu.Lock()
			session.extractionErr = err
			session.mu.Unlock()
		}
		return
	}

	if outputFormat == "vtt" {
		// Parse first cue time for subtitle sync when VTT timestamps are available.
		firstCueTime := parseFirstVTTCueTime(session.OutputPath)
		session.mu.Lock()
		session.FirstCueTime = firstCueTime
		session.firstCueParsed = true
		session.mu.Unlock()
		log.Printf("[subtitle-extract] session %s: extraction complete, format=%s firstCueTime=%.3f", session.ID, outputFormat, firstCueTime)
		return
	}

	log.Printf("[subtitle-extract] session %s: extraction complete, format=%s", session.ID, outputFormat)
}
