package handlers

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/streaming"
)

// SubtitleExtractSession represents an active subtitle extraction session
type SubtitleExtractSession struct {
	ID             string
	Path           string
	SubtitleTrack  int
	StartOffset    float64 // Resume position in seconds for seeking
	OutputFormat   string
	OutputDir      string
	VTTPath        string
	OutputPath     string
	CreatedAt      time.Time
	LastAccess     time.Time
	cmd            *exec.Cmd
	cancel         context.CancelFunc
	mu             sync.Mutex
	extractionDone bool
	extractionErr  error
	FirstCueTime   float64        // Time of first extracted cue (for subtitle sync)
	firstCueParsed bool           // Internal: tracks if we've parsed the first cue
	batch          *subtitleBatch // Non-nil for pre-extraction sessions sharing one ffmpeg/output dir
}

// subtitleBatch is the shared state of a pre-extraction batch: one ffmpeg process
// and one output directory serve several sessions, so they are only torn down
// when the last session of the batch is cleaned up.
type subtitleBatch struct {
	mu     sync.Mutex
	refs   int
	closed bool
	dir    string
	cancel context.CancelFunc
}

// setCancel stores the ffmpeg cancel func; if the batch was already torn down it cancels immediately.
func (b *subtitleBatch) setCancel(cancel context.CancelFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		cancel()
		return
	}
	b.cancel = cancel
}

// release drops one session reference and tears the batch down when none remain.
func (b *subtitleBatch) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.refs--
	if b.refs > 0 {
		return
	}
	b.closed = true
	if b.cancel != nil {
		b.cancel()
	}
	if b.dir != "" {
		os.RemoveAll(b.dir)
	}
}

// SubtitleExtractManager manages subtitle extraction sessions
type SubtitleExtractManager struct {
	sessions    map[string]*SubtitleExtractSession
	mu          sync.RWMutex
	baseDir     string // Persistent output directory for VTT files
	ffmpegPath  string
	ffprobePath string
	streamer    streaming.Provider
	cleanupDone chan struct{}

	// WebDAV URL building (for usenet paths)
	webdavMu     sync.RWMutex
	webdavBase   string
	webdavPrefix string
}

// NewSubtitleExtractManager creates a new subtitle extraction manager
func NewSubtitleExtractManager(baseDir, ffmpegPath, ffprobePath string, streamer streaming.Provider) *SubtitleExtractManager {
	if baseDir == "" {
		baseDir = filepath.Join(os.TempDir(), "strmr-subtitles")
	}
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		log.Printf("[subtitle-extract] failed to create base directory %q: %v", baseDir, err)
	}
	m := &SubtitleExtractManager{
		sessions:    make(map[string]*SubtitleExtractSession),
		baseDir:     baseDir,
		ffmpegPath:  ffmpegPath,
		ffprobePath: ffprobePath,
		streamer:    streamer,
		cleanupDone: make(chan struct{}),
	}
	go m.cleanupLoop()
	return m
}

// ConfigureLocalWebDAVAccess configures WebDAV URL building for usenet paths
func (m *SubtitleExtractManager) ConfigureLocalWebDAVAccess(baseURL, prefix, username, password string) {
	m.webdavMu.Lock()
	defer m.webdavMu.Unlock()

	if baseURL == "" || prefix == "" {
		return
	}

	parsed, err := url.Parse(baseURL)
	if err != nil {
		log.Printf("[subtitle-extract] invalid WebDAV base URL %q: %v", baseURL, err)
		return
	}

	if username != "" && password != "" {
		parsed.User = url.UserPassword(username, password)
	}

	m.webdavBase = strings.TrimRight(parsed.String(), "/")
	m.webdavPrefix = prefix
	log.Printf("[subtitle-extract] configured WebDAV access: base=%q prefix=%q", requestsecurity.URLForLog(m.webdavBase), m.webdavPrefix)
}

// buildWebDAVURL constructs a WebDAV URL for the given path
func (m *SubtitleExtractManager) buildWebDAVURL(cleanPath string) string {
	if isRemoteMediaProviderPath(cleanPath) {
		return ""
	}

	m.webdavMu.RLock()
	base := m.webdavBase
	prefix := m.webdavPrefix
	m.webdavMu.RUnlock()

	if base == "" || prefix == "" {
		return ""
	}

	pathToUse := cleanPath
	if !strings.HasPrefix(pathToUse, "/") {
		pathToUse = "/" + pathToUse
	}
	if !strings.HasPrefix(pathToUse, prefix) {
		pathToUse = prefix + pathToUse
	}

	return base + pathToUse
}

// cleanupLoop periodically removes stale sessions and logs debug info
func (m *SubtitleExtractManager) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.logSessionDebugInfo()
			m.cleanupStaleSessions()
		case <-m.cleanupDone:
			return
		}
	}
}

// logSessionDebugInfo logs debug info about active sessions and their VTT files once per minute
func (m *SubtitleExtractManager) logSessionDebugInfo() {
	m.mu.RLock()
	sessionCount := len(m.sessions)
	if sessionCount == 0 {
		m.mu.RUnlock()
		return
	}

	log.Printf("[subtitle-extract] === VTT Debug Dump (once per minute) ===")
	log.Printf("[subtitle-extract] Active sessions: %d", sessionCount)

	for id, session := range m.sessions {
		session.mu.Lock()
		vttPath := session.VTTPath
		startOffset := session.StartOffset
		firstCueTime := session.FirstCueTime
		extractionDone := session.extractionDone
		extractionErr := session.extractionErr
		lastAccess := session.LastAccess
		createdAt := session.CreatedAt
		session.mu.Unlock()

		// Read VTT file and parse cue info
		cueCount := 0
		var firstCueStart, lastCueEnd float64
		var contentStr string
		if content, err := os.ReadFile(vttPath); err == nil {
			contentStr = string(content)
			cueCount, firstCueStart, lastCueEnd = parseVTTCueStats(contentStr)
		}

		// Get file size
		var fileSize int64
		if stat, err := os.Stat(vttPath); err == nil {
			fileSize = stat.Size()
		}

		status := "extracting"
		if extractionDone {
			status = "done"
		}
		if extractionErr != nil {
			status = fmt.Sprintf("error: %v", extractionErr)
		}

		// Detect edge cases
		var warnings []string
		trimmedContent := strings.TrimSpace(contentStr)
		isHeaderOnly := trimmedContent == "WEBVTT" || trimmedContent == "WEBVTT\n"
		hasTimestamps := strings.Contains(contentStr, "-->")
		sessionAge := time.Since(createdAt)

		if isHeaderOnly {
			warnings = append(warnings, "HEADER-ONLY")
		}
		if !hasTimestamps && fileSize > 10 {
			warnings = append(warnings, "NO-TIMESTAMPS")
		}
		if cueCount == 0 && hasTimestamps {
			warnings = append(warnings, "PARSE-FAILED")
		}
		// Warn if extraction is taking too long (>30s and still no cues)
		if !extractionDone && cueCount == 0 && sessionAge > 30*time.Second {
			warnings = append(warnings, fmt.Sprintf("SLOW-EXTRACTION(%s)", sessionAge.Round(time.Second)))
		}
		// Warn if extraction done but no cues
		if extractionDone && cueCount == 0 && extractionErr == nil {
			warnings = append(warnings, "DONE-BUT-EMPTY")
		}

		warningStr := ""
		if len(warnings) > 0 {
			warningStr = fmt.Sprintf(" WARNINGS: [%s]", strings.Join(warnings, ", "))
		}

		log.Printf("[subtitle-extract]   Session %s: status=%s, startOffset=%.1f, firstCueTime=%.1f, age=%s%s",
			id[:8], status, startOffset, firstCueTime, sessionAge.Round(time.Second), warningStr)
		log.Printf("[subtitle-extract]     VTT: %d bytes, %d cues, range: %.2f-%.2fs, lastAccess: %s ago",
			fileSize, cueCount, firstCueStart, lastCueEnd, time.Since(lastAccess).Round(time.Second))
	}
	m.mu.RUnlock()
	log.Printf("[subtitle-extract] === End VTT Debug Dump ===")
}

// parseVTTCueStats parses VTT content and returns cue count, first cue start, last cue end
func parseVTTCueStats(content string) (cueCount int, firstCueStart, lastCueEnd float64) {
	lines := strings.Split(content, "\n")
	firstCueStart = -1
	lastCueEnd = -1

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "-->") {
			continue
		}

		parts := strings.Split(line, "-->")
		if len(parts) < 2 {
			continue
		}

		startStr := strings.TrimSpace(parts[0])
		endStr := strings.TrimSpace(parts[1])
		// Remove positioning info
		if idx := strings.Index(startStr, " "); idx > 0 {
			startStr = startStr[:idx]
		}
		if idx := strings.Index(endStr, " "); idx > 0 {
			endStr = endStr[:idx]
		}

		startTime := parseVTTTimestamp(startStr)
		endTime := parseVTTTimestamp(endStr)

		if firstCueStart < 0 {
			firstCueStart = startTime
		}
		lastCueEnd = endTime
		cueCount++
	}
	return
}

// parseVTTTimestamp parses a VTT timestamp string to seconds
func parseVTTTimestamp(ts string) float64 {
	parts := strings.Split(ts, ":")
	if len(parts) == 3 {
		hours, _ := strconv.ParseFloat(parts[0], 64)
		minutes, _ := strconv.ParseFloat(parts[1], 64)
		seconds, _ := strconv.ParseFloat(parts[2], 64)
		return hours*3600 + minutes*60 + seconds
	} else if len(parts) == 2 {
		minutes, _ := strconv.ParseFloat(parts[0], 64)
		seconds, _ := strconv.ParseFloat(parts[1], 64)
		return minutes*60 + seconds
	}
	return 0
}

// cleanupStaleSessions removes sessions that haven't been accessed recently
func (m *SubtitleExtractManager) cleanupStaleSessions() {
	m.mu.Lock()
	defer m.mu.Unlock()

	staleThreshold := 5 * time.Minute
	now := time.Now()

	for id, session := range m.sessions {
		session.mu.Lock()
		lastAccess := session.LastAccess
		session.mu.Unlock()

		if now.Sub(lastAccess) > staleThreshold {
			log.Printf("[subtitle-extract] cleaning up stale session %s (path=%s)", id, session.Path)
			m.cleanupSessionLocked(session)
			delete(m.sessions, id)
		}
	}
}

// cleanupSessionLocked cleans up a session (caller must hold m.mu)
func (m *SubtitleExtractManager) cleanupSessionLocked(session *SubtitleExtractSession) {
	session.mu.Lock()
	defer session.mu.Unlock()

	if session.batch != nil {
		b := session.batch
		session.batch = nil
		b.release()
		return
	}
	if session.cancel != nil {
		session.cancel()
	}
	if session.OutputDir != "" {
		os.RemoveAll(session.OutputDir)
	}
}

func normalizeSubtitleExtractFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "ass", "ssa":
		return "ass"
	case "sup":
		// A PGS track copied out as it is (the Jellyfin bridge's Stream.sup).
		return "sup"
	default:
		return "vtt"
	}
}

func subtitleExtractOutputFileName(format string) string {
	if normalizeSubtitleExtractFormat(format) == "sup" {
		return "subtitles.sup"
	}
	if normalizeSubtitleExtractFormat(format) == "ass" {
		return "subtitles.ass"
	}
	return "subtitles.vtt"
}

func subtitleExtractContentType(format string) string {
	if normalizeSubtitleExtractFormat(format) == "sup" {
		return "application/octet-stream"
	}
	if normalizeSubtitleExtractFormat(format) == "ass" {
		return "text/x-ssa; charset=utf-8"
	}
	return "text/vtt; charset=utf-8"
}

func emptySubtitleExtractContent(format string) string {
	if normalizeSubtitleExtractFormat(format) == "sup" {
		return ""
	}
	if normalizeSubtitleExtractFormat(format) == "ass" {
		return "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n"
	}
	return "WEBVTT\n\n"
}
