package handlers

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// parseSRTTimestamp parses "HH:MM:SS,mmm" to milliseconds
func parseSRTTimestamp(h, m, s, ms string) int {
	hours, _ := strconv.Atoi(h)
	mins, _ := strconv.Atoi(m)
	secs, _ := strconv.Atoi(s)
	millis, _ := strconv.Atoi(ms)
	return hours*3600000 + mins*60000 + secs*1000 + millis
}

// cleanSRT deduplicates roll-up CC lines, trims whitespace, and outputs clean SRT.
// Keeps <i> and other formatting tags that KSPlayer/SRT parsers handle natively.
// EIA-608 roll-up captions produce cues where line 1 repeats the previous cue's last line.
// We strip confirmed duplicates while preserving legitimate multi-line cues.
func cleanSRT(srtContent string) string {
	srtContent = strings.TrimPrefix(srtContent, "\xef\xbb\xbf")

	// Normalize line endings: ccextractor outputs \r\n (Windows), convert to \n
	srtContent = strings.ReplaceAll(srtContent, "\r\n", "\n")
	srtContent = strings.ReplaceAll(srtContent, "\r", "\n")

	if strings.Contains(srtContent, "\\h") {
		log.Printf("[hls-cc] cleanSRT stripping lingering \\h markers from served captions")
		srtContent = strings.ReplaceAll(srtContent, "\\h", " ")
	}

	type cue struct {
		startMs int
		endMs   int
		lines   []string
	}

	var cues []cue
	blocks := strings.Split(strings.TrimSpace(srtContent), "\n\n")
	for _, block := range blocks {
		blockLines := strings.Split(strings.TrimSpace(block), "\n")
		if len(blockLines) < 2 {
			continue
		}
		var tsLine string
		var textStart int
		for i, line := range blockLines {
			if srtTimestampLineRe.MatchString(line) {
				tsLine = line
				textStart = i + 1
				break
			}
		}
		if tsLine == "" {
			continue
		}
		m := srtTimestampLineRe.FindStringSubmatch(tsLine)
		if m == nil {
			continue
		}
		startMs := parseSRTTimestamp(m[1], m[2], m[3], m[4])
		endMs := parseSRTTimestamp(m[5], m[6], m[7], m[8])

		var textLines []string
		for _, tl := range blockLines[textStart:] {
			trimmed := strings.TrimSpace(tl)
			if trimmed != "" {
				textLines = append(textLines, trimmed)
			}
		}
		if len(textLines) > 0 {
			cues = append(cues, cue{startMs: startMs, endMs: endMs, lines: textLines})
		}
	}

	var b strings.Builder
	cueNum := 0
	var prevLastLine string
	for _, c := range cues {
		dedupedLines := c.lines
		if len(dedupedLines) > 1 && prevLastLine != "" && dedupedLines[0] == prevLastLine {
			dedupedLines = dedupedLines[1:]
		}

		text := strings.Join(dedupedLines, "\n")
		if text == prevLastLine {
			continue
		}

		cueNum++
		fmt.Fprintf(&b, "%d\n", cueNum)
		fmt.Fprintf(&b, "%s --> %s\n", formatSRTTimestamp(c.startMs), formatSRTTimestamp(c.endMs))
		b.WriteString(text)
		b.WriteString("\n\n")

		prevLastLine = c.lines[len(c.lines)-1]
	}

	return b.String()
}

// formatSRTTimestamp formats milliseconds as "HH:MM:SS,mmm"
func formatSRTTimestamp(totalMs int) string {
	if totalMs < 0 {
		totalMs = 0
	}
	h := totalMs / 3600000
	totalMs %= 3600000
	m := totalMs / 60000
	totalMs %= 60000
	s := totalMs / 1000
	ms := totalMs % 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, ms)
}

// ServeLiveCaptions serves SRT captions for a live session.
// Extraction is started lazily on first request (when enabled and CC was detected).
// Called on GET /video/hls/{sessionID}/captions.srt
func (m *HLSManager) ServeLiveCaptions(w http.ResponseWriter, r *http.Request, sessionID string) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	session.mu.RLock()
	isLive := session.IsLive
	enabled := session.LiveCCExtractionEnabled
	hasCaptions := session.HasClosedCaptions
	outputDir := session.OutputDir
	session.mu.RUnlock()

	if !isLive {
		http.Error(w, "captions only available for live sessions", http.StatusBadRequest)
		return
	}

	emptySRT := func() {
		w.Header().Set("Content-Type", "application/x-subrip; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Write([]byte(""))
	}

	if !enabled || !hasCaptions {
		emptySRT()
		return
	}

	// Lazy start: only run ccextractor/ffmpeg once the player asks for captions.
	session.mu.Lock()
	if session.ccExtractor == nil {
		firstLive := 0
		if session.liveBacklog != nil {
			firstLive = len(session.liveBacklog.segments)
		}
		ext, err := startCCExtraction(context.Background(), outputDir, firstLive)
		if err != nil {
			session.mu.Unlock()
			log.Printf("[hls-cc] failed to start CC extraction for session %s: %v", sessionID, err)
			emptySRT()
			return
		}
		session.ccExtractor = ext
		log.Printf("[hls-cc] session %s: lazy-started %s CC extraction", sessionID, ext.mode)
	}
	srtPath := session.ccExtractor.outputPath
	session.mu.Unlock()

	srtData, err := os.ReadFile(srtPath)
	if err != nil {
		emptySRT()
		return
	}

	cleaned := cleanSRT(string(srtData))

	w.Header().Set("Content-Type", "application/x-subrip; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write([]byte(cleaned))
}

// detectAndSetClosedCaptions sniffs local segments for CC and updates the session.
// Does NOT start continuous extraction — that is lazy on ServeLiveCaptions.
func (m *HLSManager) detectAndSetClosedCaptions(session *HLSSession) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()

		session.mu.RLock()
		sessionID := session.ID
		outputDir := session.OutputDir
		enabled := session.LiveCCExtractionEnabled
		session.mu.RUnlock()

		if !enabled {
			session.mu.Lock()
			session.HasClosedCaptions = false
			session.CCDetectionDone = true
			session.mu.Unlock()
			return
		}

		log.Printf("[hls-cc] detecting closed captions for session %s", sessionID)
		hasCC := detectClosedCaptionsInSegments(ctx, outputDir, m.ffmpegPath)

		session.mu.Lock()
		session.HasClosedCaptions = hasCC
		session.CCDetectionDone = true
		session.mu.Unlock()

		if hasCC {
			log.Printf("[hls-cc] session %s: closed captions DETECTED — extraction will start on first captions request", sessionID)
		} else {
			log.Printf("[hls-cc] session %s: no closed captions found", sessionID)
		}
	}()
}

// GetCCStatus returns the CC detection status for a live session
func (m *HLSManager) GetCCStatus(sessionID string) (hasCaptions bool, detectionDone bool) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		return false, false
	}

	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.HasClosedCaptions, session.CCDetectionDone
}

// ServeLiveCCStatus handles GET /video/hls/{sessionID}/cc-status
// Returns the CC detection status so the frontend can poll for it
func (m *HLSManager) ServeLiveCCStatus(w http.ResponseWriter, r *http.Request, sessionID string) {
	hasCaptions, detectionDone := m.GetCCStatus(sessionID)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-cache")
	fmt.Fprintf(w, `{"hasClosedCaptions":%s,"detectionDone":%s}`,
		strconv.FormatBool(hasCaptions), strconv.FormatBool(detectionDone))
}
