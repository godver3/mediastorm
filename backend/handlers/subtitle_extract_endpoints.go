package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/streaming"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

// StartSubtitleExtract is the HTTP handler to start/get a subtitle extraction session
func (h *VideoHandler) StartSubtitleExtract(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.HandleOptions(w, r)
		return
	}

	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireLibraryStreamAccess(w, r, path) {
		return
	}

	// Clean the path
	cleanPath := path
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}

	subtitleTrackStr := strings.TrimSpace(r.URL.Query().Get("subtitleTrack"))
	if subtitleTrackStr == "" {
		http.Error(w, "missing subtitleTrack parameter", http.StatusBadRequest)
		return
	}

	subtitleTrack, err := strconv.Atoi(subtitleTrackStr)
	if err != nil || subtitleTrack < 0 {
		http.Error(w, "invalid subtitleTrack parameter", http.StatusBadRequest)
		return
	}

	// Parse optional startOffset for resume position
	var startOffset float64
	if startOffsetStr := r.URL.Query().Get("startOffset"); startOffsetStr != "" {
		startOffset, _ = strconv.ParseFloat(startOffsetStr, 64)
	}
	format := normalizeSubtitleExtractFormat(r.URL.Query().Get("format"))

	log.Printf("[subtitle-extract] StartSubtitleExtract request: path=%s subtitleTrack=%d startOffset=%.1f format=%s", cleanPath, subtitleTrack, startOffset, format)

	if h.subtitleExtractManager == nil {
		http.Error(w, "subtitle extraction not configured", http.StatusServiceUnavailable)
		return
	}

	session, err := h.subtitleExtractManager.getOrCreateSession(r.Context(), cleanPath, subtitleTrack, startOffset, format)
	if err != nil {
		log.Printf("[subtitle-extract] failed to create session: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Get first cue time if available
	session.mu.Lock()
	firstCueTime := session.FirstCueTime
	session.mu.Unlock()

	// Return session info
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"sessionId":    session.ID,
		"subtitleUrl":  fmt.Sprintf("/api/video/subtitles/%s/%s", session.ID, subtitleExtractOutputFileName(session.OutputFormat)),
		"format":       session.OutputFormat,
		"firstCueTime": firstCueTime,
	})
}

// ServeExtractedSubtitles serves the VTT file for a subtitle extraction session
func (h *VideoHandler) ServeExtractedSubtitles(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.HandleOptions(w, r)
		return
	}

	vars := mux.Vars(r)
	sessionID := vars["sessionID"]
	if sessionID == "" {
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}

	if h.subtitleExtractManager == nil {
		http.Error(w, "subtitle extraction not configured", http.StatusServiceUnavailable)
		return
	}

	h.subtitleExtractManager.mu.RLock()
	session, exists := h.subtitleExtractManager.sessions[sessionID]
	h.subtitleExtractManager.mu.RUnlock()

	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	h.subtitleExtractManager.ServeSubtitles(w, r, session)
}

// SubtitleExtractionDone reports whether the extraction session has finished
// (successfully or not). Unknown sessions report true so callers stop waiting.
func (h *VideoHandler) SubtitleExtractionDone(sessionID string) bool {
	if h.subtitleExtractManager == nil {
		return true
	}
	h.subtitleExtractManager.mu.RLock()
	session, exists := h.subtitleExtractManager.sessions[sessionID]
	h.subtitleExtractManager.mu.RUnlock()
	if !exists {
		return true
	}
	return session.IsExtractionComplete() || session.GetExtractionError() != nil
}

// IsExtractionComplete returns whether the extraction has finished
func (s *SubtitleExtractSession) IsExtractionComplete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.extractionDone
}

// GetExtractionError returns the extraction error, if any
func (s *SubtitleExtractSession) GetExtractionError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.extractionErr
}

// isTextBasedSubtitle checks if a codec is a text-based subtitle format
func isTextBasedSubtitle(codec string) bool {
	codec = strings.ToLower(codec)
	switch codec {
	case "subrip", "srt", "ass", "ssa", "webvtt", "vtt", "mov_text", "text", "dvd_subtitle", "dvdsub":
		return true
	default:
		return false
	}
}

// parseFirstVTTCueTime parses the first cue from a VTT file and returns its start time in seconds.
// This is used for subtitle sync - the first cue time indicates where FFmpeg actually started extracting.
// Returns -1 if no cue is found or if parsing fails.
func parseFirstVTTCueTime(vttPath string) float64 {
	content, err := os.ReadFile(vttPath)
	if err != nil {
		return -1
	}

	lines := strings.Split(string(content), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		// Look for timestamp line (contains "-->")
		if strings.Contains(line, "-->") {
			// Parse start time from "HH:MM:SS.mmm --> HH:MM:SS.mmm" or "MM:SS.mmm --> MM:SS.mmm"
			parts := strings.Split(line, "-->")
			if len(parts) < 2 {
				continue
			}
			startStr := strings.TrimSpace(parts[0])
			// Remove any positioning info after timestamp
			if idx := strings.Index(startStr, " "); idx > 0 {
				startStr = startStr[:idx]
			}

			// Parse the timestamp
			timeParts := strings.Split(startStr, ":")
			if len(timeParts) == 3 {
				// HH:MM:SS.mmm
				hours, _ := strconv.ParseFloat(timeParts[0], 64)
				minutes, _ := strconv.ParseFloat(timeParts[1], 64)
				seconds, _ := strconv.ParseFloat(timeParts[2], 64)
				return hours*3600 + minutes*60 + seconds
			} else if len(timeParts) == 2 {
				// MM:SS.mmm
				minutes, _ := strconv.ParseFloat(timeParts[0], 64)
				seconds, _ := strconv.ParseFloat(timeParts[1], 64)
				return minutes*60 + seconds
			}
		}
	}
	return -1
}

// StartPreExtraction starts extraction for all text-based subtitle tracks using ONE ffmpeg process
// This is much more efficient than spawning one ffmpeg per track (which overwhelms debrid providers)
// startOffset is the seek position in seconds (0 to start from beginning)
// Returns a map of track index -> session
func (m *SubtitleExtractManager) StartPreExtraction(ctx context.Context, path string, tracks []SubtitleTrackInfo, startOffset float64) map[int]*SubtitleExtractSession {
	sessions := make(map[int]*SubtitleExtractSession)

	// Filter to text-based subtitles only
	var textTracks []SubtitleTrackInfo
	for _, track := range tracks {
		if isTextBasedSubtitle(track.Codec) {
			textTracks = append(textTracks, track)
		} else {
			log.Printf("[subtitle-extract] skipping non-text track %d (codec=%s)", track.Index, track.Codec)
		}
	}

	if len(textTracks) == 0 {
		log.Printf("[subtitle-extract] no text-based subtitle tracks to extract")
		return sessions
	}

	// Create a shared output directory for all tracks using baseDir
	batchID := uuid.New().String()
	outputDir := filepath.Join(m.baseDir, "batch-"+batchID)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		log.Printf("[subtitle-extract] failed to create batch output dir: %v", err)
		return sessions
	}

	batch := &subtitleBatch{refs: len(textTracks), dir: outputDir}

	// Create session objects for each track (all share the same output dir)
	for _, track := range textTracks {
		vttPath := filepath.Join(outputDir, fmt.Sprintf("subtitles_%d.vtt", track.Index))
		sessionID := uuid.New().String()

		session := &SubtitleExtractSession{
			ID:            sessionID,
			Path:          path,
			SubtitleTrack: track.Index,
			StartOffset:   startOffset,
			OutputFormat:  "vtt",
			OutputDir:     outputDir,
			VTTPath:       vttPath,
			OutputPath:    vttPath,
			CreatedAt:     time.Now(),
			LastAccess:    time.Now(),
			batch:         batch,
		}

		m.mu.Lock()
		m.sessions[sessionID] = session
		m.mu.Unlock()

		sessions[track.Index] = session
		log.Printf("[subtitle-extract] created pre-extraction session %s for track %d (lang=%s)", sessionID, track.Index, track.Language)
	}

	// Start ONE ffmpeg process to extract all tracks
	go m.startBatchExtraction(path, outputDir, textTracks, sessions, startOffset)

	log.Printf("[subtitle-extract] batch pre-extraction started for %d tracks with one ffmpeg process", len(textTracks))
	return sessions
}

// startBatchExtraction extracts all subtitle tracks in ONE ffmpeg invocation
// This uses a single ffmpeg process with multiple outputs to avoid overwhelming
// debrid providers with parallel connections (which causes rate limiting)
// startOffset is the seek position in seconds (0 to start from beginning)
func (m *SubtitleExtractManager) startBatchExtraction(path, outputDir string, tracks []SubtitleTrackInfo, sessions map[int]*SubtitleExtractSession, startOffset float64) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Store cancel func in all sessions so they can be cancelled
	for _, session := range sessions {
		session.mu.Lock()
		session.cancel = cancel
		if session.batch != nil {
			session.batch.setCancel(cancel)
		}
		session.mu.Unlock()
	}

	markAllDone := func(err error) {
		for _, session := range sessions {
			session.mu.Lock()
			session.extractionDone = true
			session.extractionErr = err
			session.mu.Unlock()
		}
	}

	// Pre-create all VTT files with headers so frontend doesn't get 404s
	// and can start polling immediately
	for _, track := range tracks {
		vttPath := filepath.Join(outputDir, fmt.Sprintf("subtitles_%d.vtt", track.Index))
		if err := os.WriteFile(vttPath, []byte("WEBVTT\n\n"), 0644); err != nil {
			log.Printf("[subtitle-extract] failed to create initial VTT file for track %d: %v", track.Index, err)
		}
	}

	// Get stream URL
	var streamURL string
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		streamURL = path
	} else if directProvider, ok := m.streamer.(streaming.DirectURLProvider); ok {
		url, err := directProvider.GetDirectURL(ctx, path)
		if err == nil && url != "" {
			streamURL = url
		} else {
			webdavURL := m.buildWebDAVURL(path)
			if webdavURL != "" {
				streamURL = webdavURL
			} else {
				log.Printf("[subtitle-extract] batch extraction: failed to get URL: %v", err)
				markAllDone(fmt.Errorf("failed to get stream URL: %w", err))
				return
			}
		}
	} else {
		webdavURL := m.buildWebDAVURL(path)
		if webdavURL != "" {
			streamURL = webdavURL
		} else {
			markAllDone(fmt.Errorf("no URL provider available"))
			return
		}
	}

	// Build a SINGLE ffmpeg command with multiple outputs
	// This opens only ONE connection to the source, avoiding rate limiting
	// Pattern: ffmpeg -y -ss OFFSET -i URL -map 0:3 -c webvtt out1.vtt -map 0:4 -c webvtt out2.vtt ...
	args := []string{
		"-y", // Overwrite output files without asking (we pre-create empty VTT files)
		"-hide_banner",
		"-loglevel", "warning",
	}

	// Add seek offset if specified (must be before -i for input seeking)
	// Use -copyts to preserve original timestamps so VTT cues match video position
	if startOffset > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", startOffset), "-copyts")
		log.Printf("[subtitle-extract] batch: seeking to %.3f seconds with -copyts to preserve timestamps", startOffset)
	}

	args = append(args, "-i", streamURL)

	// Add output for each subtitle track
	for _, track := range tracks {
		vttPath := filepath.Join(outputDir, fmt.Sprintf("subtitles_%d.vtt", track.Index))
		// Use AbsoluteIndex (ffprobe stream index) for -map
		args = append(args,
			"-map", fmt.Sprintf("0:%d", track.AbsoluteIndex),
			"-c", "webvtt",
			"-f", "webvtt",
			"-flush_packets", "1",
			vttPath,
		)
		log.Printf("[subtitle-extract] batch: adding output for track %d (stream %d, codec=%s, lang=%s) -> %s",
			track.Index, track.AbsoluteIndex, track.Codec, track.Language, vttPath)
	}

	log.Printf("[subtitle-extract] batch extraction starting: %d tracks from %s (single ffmpeg process)", len(tracks), requestsecurity.URLForLog(streamURL))

	cmd := exec.CommandContext(ctx, m.ffmpegPath, args...)

	// Capture stderr for logging
	stderr, _ := cmd.StderrPipe()

	if err := cmd.Start(); err != nil {
		log.Printf("[subtitle-extract] batch: failed to start ffmpeg: %v", err)
		markAllDone(fmt.Errorf("ffmpeg start failed: %w", err))
		return
	}

	// Log stderr in background
	go func() {
		if stderr != nil {
			buf := make([]byte, 4096)
			for {
				n, readErr := stderr.Read(buf)
				if n > 0 {
					log.Printf("[subtitle-extract] batch ffmpeg: %s", strings.TrimSpace(string(buf[:n])))
				}
				if readErr != nil {
					break
				}
			}
		}
	}()

	// Wait for completion
	if err := cmd.Wait(); err != nil {
		if ctx.Err() == context.Canceled {
			log.Printf("[subtitle-extract] batch: extraction cancelled")
		} else {
			log.Printf("[subtitle-extract] batch: ffmpeg error: %v", err)
			markAllDone(fmt.Errorf("ffmpeg failed: %w", err))
			return
		}
	}

	// Parse first cue time for each session for subtitle sync
	for _, session := range sessions {
		firstCueTime := parseFirstVTTCueTime(session.VTTPath)
		session.mu.Lock()
		session.FirstCueTime = firstCueTime
		session.firstCueParsed = true
		session.mu.Unlock()
		log.Printf("[subtitle-extract] batch: session %s firstCueTime=%.3f", session.ID, firstCueTime)
	}

	log.Printf("[subtitle-extract] batch extraction completed for %d tracks", len(tracks))
	markAllDone(nil)
}

// GetSession retrieves a session by ID
func (m *SubtitleExtractManager) GetSession(sessionID string) (*SubtitleExtractSession, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session, exists := m.sessions[sessionID]
	return session, exists
}

// Shutdown cleans up all subtitle extraction sessions
func (m *SubtitleExtractManager) Shutdown() {
	close(m.cleanupDone)

	m.mu.Lock()
	defer m.mu.Unlock()

	for id, session := range m.sessions {
		log.Printf("[subtitle-extract] shutting down session %s", id)
		m.cleanupSessionLocked(session)
	}
	m.sessions = make(map[string]*SubtitleExtractSession)
}
