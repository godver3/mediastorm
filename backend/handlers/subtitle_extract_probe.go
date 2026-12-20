package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/streaming"
)

// ProbeSubtitleTracks probes a file and returns available subtitle tracks
func (h *VideoHandler) ProbeSubtitleTracks(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.HandleOptions(w, r)
		return
	}

	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}

	// Check if this is a webdav path before cleaning
	isWebDAVPath := strings.HasPrefix(path, "/webdav/") || strings.HasPrefix(path, "webdav/")

	// Clean the path
	cleanPath := path
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}
	if !h.requireLibraryStreamAccess(w, r, cleanPath) {
		return
	}

	if h.subtitleExtractManager == nil {
		http.Error(w, "subtitle extraction not configured", http.StatusServiceUnavailable)
		return
	}

	// Get the stream URL
	var streamURL string
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		streamURL = cleanPath
	} else if isWebDAVPath {
		// For webdav paths (usenet), use the WebDAV URL directly
		webdavURL := h.buildWebDAVURL(cleanPath)
		if webdavURL == "" {
			log.Printf("[subtitle-extract] webdav URL not configured for path: %s", cleanPath)
			http.Error(w, "webdav access not configured", http.StatusServiceUnavailable)
			return
		}
		streamURL = webdavURL
		log.Printf("[subtitle-extract] using WebDAV URL for probe: %s", cleanPath)
	} else if directProvider, ok := h.subtitleExtractManager.streamer.(streaming.DirectURLProvider); ok {
		url, err := directProvider.GetDirectURL(r.Context(), cleanPath)
		if err != nil {
			log.Printf("[subtitle-extract] failed to get direct URL for probe: %v", err)
			http.Error(w, "failed to get stream URL", http.StatusInternalServerError)
			return
		}
		streamURL = url
	} else {
		http.Error(w, "no direct URL provider available", http.StatusServiceUnavailable)
		return
	}

	// Probe subtitle streams
	streams, err := h.subtitleExtractManager.probeSubtitleStreamsWithMetadata(r.Context(), streamURL)
	if err != nil {
		log.Printf("[subtitle-extract] failed to probe subtitles: %v", err)
		http.Error(w, "failed to probe subtitle tracks", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"tracks": streams,
	})
}

// SubtitleTrackInfo represents a subtitle track with metadata for the frontend
type SubtitleTrackInfo struct {
	Index         int    `json:"index"`         // Track index (0-based, for selection in UI)
	AbsoluteIndex int    `json:"absoluteIndex"` // Absolute ffprobe stream index (for ffmpeg -map)
	Language      string `json:"language"`      // Language code (e.g., "eng", "spa")
	Title         string `json:"title"`         // Track title/name
	Codec         string `json:"codec"`         // Codec name
	Forced        bool   `json:"forced"`        // Whether this is a forced subtitle track
}

// probeSubtitleStreamsWithMetadata probes subtitle streams and returns detailed metadata
func (m *SubtitleExtractManager) probeSubtitleStreamsWithMetadata(ctx context.Context, streamURL string) ([]SubtitleTrackInfo, error) {
	if m.ffprobePath == "" {
		return nil, fmt.Errorf("ffprobe not configured")
	}

	log.Printf("[subtitle-extract] probing subtitle tracks with metadata from: %s", requestsecurity.URLForLog(streamURL))

	probeCtx, probeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-select_streams", "s",
		"-show_entries", "stream=index,codec_name:stream_tags=language,title,forced",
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
			Tags      struct {
				Language string `json:"language"`
				Title    string `json:"title"`
				Forced   string `json:"forced"`
			} `json:"tags"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		log.Printf("[subtitle-extract] failed to parse ffprobe output: %v", err)
		return nil, err
	}

	// Text-based subtitle codecs that can be converted to WebVTT
	// Bitmap subtitles (PGS, DVD, etc.) cannot be displayed in the web player
	textSubtitleCodecs := map[string]bool{
		"subrip": true, "srt": true, "ass": true, "ssa": true,
		"webvtt": true, "vtt": true, "mov_text": true, "text": true,
		"ttml": true, "sami": true, "microdvd": true, "jacosub": true,
		"mpl2": true, "pjs": true, "realtext": true, "stl": true,
		"subviewer": true, "subviewer1": true, "vplayer": true,
	}

	tracks := make([]SubtitleTrackInfo, 0, len(result.Streams))
	trackIndex := 0 // Use separate counter for 0-based track indices
	for _, stream := range result.Streams {
		codecName := strings.ToLower(strings.TrimSpace(stream.CodecName))
		// Skip bitmap/unsupported subtitle formats
		if !textSubtitleCodecs[codecName] {
			log.Printf("[subtitle-extract] skipping non-text subtitle stream %d (codec=%s)", stream.Index, codecName)
			continue
		}
		forced := strings.ToLower(stream.Tags.Forced) == "1" || strings.ToLower(stream.Tags.Forced) == "true"
		tracks = append(tracks, SubtitleTrackInfo{
			Index:         trackIndex,   // Use 0-based index for track selection in UI
			AbsoluteIndex: stream.Index, // Absolute ffprobe stream index for ffmpeg -map
			Language:      stream.Tags.Language,
			Title:         stream.Tags.Title,
			Codec:         codecName,
			Forced:        forced,
		})
		trackIndex++
	}

	log.Printf("[subtitle-extract] probe found %d text-based subtitle tracks (skipped bitmap tracks)", len(tracks))
	return tracks, nil
}

// mergeKaraokeCues post-processes VTT content to merge single-character cues
// that ffmpeg creates when converting ASS karaoke subtitles.
// These cues have overlapping timestamps and single characters that should be combined.
func mergeKaraokeCues(content string) string {
	lines := strings.Split(content, "\n")
	if len(lines) < 3 {
		return content
	}

	// Parse all cues
	type vttCue struct {
		startTime string
		endTime   string
		text      string
	}
	var cues []vttCue
	var header []string

	i := 0
	// Collect header lines (before first timestamp)
	for i < len(lines) && !strings.Contains(lines[i], "-->") {
		header = append(header, lines[i])
		i++
	}

	// Parse cues
	for i < len(lines) {
		line := strings.TrimSpace(lines[i])
		if strings.Contains(line, "-->") {
			parts := strings.Split(line, "-->")
			if len(parts) == 2 {
				startTime := strings.TrimSpace(parts[0])
				// End time may have positioning info after a space, extract just the timestamp
				endPart := strings.TrimSpace(parts[1])
				endFields := strings.Fields(endPart)
				if len(endFields) == 0 {
					i++
					continue
				}
				endTime := endFields[0]

				// Collect text lines
				var textLines []string
				i++
				for i < len(lines) && strings.TrimSpace(lines[i]) != "" && !strings.Contains(lines[i], "-->") {
					textLines = append(textLines, strings.TrimSpace(lines[i]))
					i++
				}

				if len(textLines) > 0 {
					cues = append(cues, vttCue{
						startTime: startTime,
						endTime:   endTime,
						text:      strings.Join(textLines, "\n"),
					})
				}
			} else {
				i++
			}
		} else {
			i++
		}
	}

	// Check if this looks like karaoke (many single-char cues with similar timestamps)
	singleCharCount := 0
	for _, cue := range cues {
		if len([]rune(cue.text)) == 1 {
			singleCharCount++
		}
	}

	// If less than 30% are single-char, don't merge (probably normal subtitles)
	if len(cues) == 0 || float64(singleCharCount)/float64(len(cues)) < 0.3 {
		return content
	}

	log.Printf("[subtitle-extract] detected karaoke VTT (%d/%d single-char cues), applying karaoke cleanup...", singleCharCount, len(cues))

	// Helper to check if text is garbage (drawing commands, random letters, etc.)
	isGarbageText := func(text string) bool {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return true
		}
		// ASS drawings start with "m " or "p " followed by numbers
		if (strings.HasPrefix(trimmed, "m ") || strings.HasPrefix(trimmed, "p ")) && len(trimmed) > 10 {
			numCount := 0
			for _, c := range trimmed {
				if c >= '0' && c <= '9' || c == '.' || c == '-' || c == ' ' {
					numCount++
				}
			}
			if float64(numCount)/float64(len(trimmed)) > 0.5 {
				return true
			}
		}
		return false
	}

	// Strategy: Filter garbage and skip short cues (from karaoke), keep dialogue intact.
	// Also deduplicate identical cues at same timestamp.
	var result strings.Builder
	for _, h := range header {
		result.WriteString(h)
		result.WriteString("\n")
	}

	// Track seen cues to avoid duplicates (same timestamp + text)
	seen := make(map[string]bool)

	outputCount := 0
	for _, cue := range cues {
		text := cue.text

		// Skip garbage text (drawing commands, etc.)
		if isGarbageText(text) {
			continue
		}

		// Skip short cues (karaoke syllables are typically 1-4 chars like "chi", "hyo", "sho")
		// Real dialogue is longer
		runeLen := len([]rune(text))
		if runeLen <= 5 {
			continue
		}

		// Skip text that looks like merged garbage (long strings without spaces or newlines)
		// These are typically from karaoke effects that got concatenated
		if runeLen > 50 && !strings.Contains(text, " ") && !strings.Contains(text, "\n") {
			continue
		}

		// Skip text that contains obvious ASS tag garbage that wasn't stripped
		if strings.Contains(text, "{Kara Effector") || strings.Contains(text, "\\pos(") || strings.Contains(text, "\\fscx") {
			continue
		}

		// Deduplicate identical cues at same timestamp
		key := cue.startTime + "|" + cue.endTime + "|" + text
		if seen[key] {
			continue
		}
		seen[key] = true

		result.WriteString(cue.startTime)
		result.WriteString(" --> ")
		result.WriteString(cue.endTime)
		result.WriteString("\n")
		result.WriteString(text)
		result.WriteString("\n\n")
		outputCount++
	}

	log.Printf("[subtitle-extract] karaoke filter: kept %d cues from %d (removed %d short/garbage/duplicate)", outputCount, len(cues), len(cues)-outputCount)
	return result.String()
}

func stripLingeringSubtitleEscapes(content string, format string, sessionID string) string {
	if format == "sup" {
		return content // binary
	}
	if !strings.Contains(content, "\\h") {
		return content
	}

	log.Printf("[subtitle-extract] serve %s: stripping lingering \\h markers from %s subtitles", sessionID[:8], format)
	return strings.ReplaceAll(content, "\\h", " ")
}

// ServeSubtitles serves the extracted subtitle file for a session.
func (m *SubtitleExtractManager) ServeSubtitles(w http.ResponseWriter, r *http.Request, session *SubtitleExtractSession) {
	session.mu.Lock()
	session.LastAccess = time.Now()
	outputPath := session.OutputPath
	outputFormat := normalizeSubtitleExtractFormat(session.OutputFormat)
	extractionErr := session.extractionErr
	extractionDone := session.extractionDone
	startOffset := session.StartOffset
	sessionID := session.ID
	session.mu.Unlock()

	// Check for extraction error
	if extractionErr != nil {
		log.Printf("[subtitle-extract] serve %s: extraction error: %v", sessionID[:8], extractionErr)
		http.Error(w, fmt.Sprintf("subtitle extraction failed: %v", extractionErr), http.StatusInternalServerError)
		return
	}

	// Check if file exists (might not be ready yet)
	stat, err := os.Stat(outputPath)
	if os.IsNotExist(err) {
		log.Printf("[subtitle-extract] serve %s: subtitle file not ready yet, returning empty %s scaffold", sessionID[:8], outputFormat)
		emptyContent := emptySubtitleExtractContent(outputFormat)
		w.Header().Set("Content-Type", subtitleExtractContentType(outputFormat))
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Length", strconv.Itoa(len(emptyContent)))
		w.Write([]byte(emptyContent))
		return
	}
	if err != nil {
		log.Printf("[subtitle-extract] serve %s: failed to stat subtitle file: %v", sessionID[:8], err)
		http.Error(w, "failed to stat subtitle file", http.StatusInternalServerError)
		return
	}

	// Read and serve the current contents
	content, err := os.ReadFile(outputPath)
	if err != nil {
		log.Printf("[subtitle-extract] serve %s: failed to read subtitle file: %v", sessionID[:8], err)
		http.Error(w, "failed to read subtitle file", http.StatusInternalServerError)
		return
	}

	contentStr := string(content)
	contentLen := len(content)

	status := "extracting"
	if extractionDone {
		status = "done"
	}

	processedContent := stripLingeringSubtitleEscapes(contentStr, outputFormat, sessionID)
	if outputFormat == "vtt" {
		cueCount, firstCueStart, lastCueEnd := parseVTTCueStats(processedContent)
		trimmedContent := strings.TrimSpace(processedContent)
		isHeaderOnly := trimmedContent == "WEBVTT" || trimmedContent == "WEBVTT\n"
		hasTimestamps := strings.Contains(processedContent, "-->")

		if isHeaderOnly {
			log.Printf("[subtitle-extract] serve %s: WARNING - VTT is header-only (%d bytes), extraction may not have started or no cues yet",
				sessionID[:8], contentLen)
		} else if !hasTimestamps && contentLen > 10 {
			log.Printf("[subtitle-extract] serve %s: WARNING - VTT has %d bytes but NO timestamps, possibly truncated/corrupted",
				sessionID[:8], contentLen)
			preview := processedContent
			if len(preview) > 200 {
				preview = preview[:200]
			}
			log.Printf("[subtitle-extract] serve %s: content preview: %q", sessionID[:8], preview)
		} else if cueCount == 0 && hasTimestamps {
			log.Printf("[subtitle-extract] serve %s: WARNING - VTT has timestamps but parsed 0 cues, parse issue?",
				sessionID[:8])
		}

		log.Printf("[subtitle-extract] serve %s: format=%s %d bytes, %d cues, range: %.2f-%.2fs, startOffset: %.1f, status: %s",
			sessionID[:8], outputFormat, stat.Size(), cueCount, firstCueStart, lastCueEnd, startOffset, status)

		processedContent = mergeKaraokeCues(processedContent)
	} else {
		log.Printf("[subtitle-extract] serve %s: format=%s %d bytes, startOffset: %.1f, status: %s",
			sessionID[:8], outputFormat, stat.Size(), startOffset, status)
	}

	w.Header().Set("Content-Type", subtitleExtractContentType(outputFormat))
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Length", strconv.Itoa(len(processedContent)))
	w.Write([]byte(processedContent))
}
