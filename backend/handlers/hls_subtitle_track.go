package handlers

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (m *HLSManager) ServeSubtitleTrack(w http.ResponseWriter, r *http.Request, sessionID string, requestedTrack int, waitForCue bool) {
	session, exists := m.GetSession(sessionID)
	if !exists {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	// All subtitle tracks are now extracted upfront to subtitles_<streamIndex>.vtt
	// This naming is consistent for both initially selected and switched tracks
	vttPath := filepath.Join(session.OutputDir, fmt.Sprintf("subtitles_%d.vtt", requestedTrack))

	// For the same-pass synced subtitle (web overlay), the main transcode writes this exact file
	// in the video's timeline. Skip the separate on-demand extraction, which would produce an
	// out-of-sync VTT and race with the transcode's output.
	session.mu.RLock()
	syncedSamePass := session.UsesSubtitleRendition && requestedTrack == session.SubtitleTrackIndex
	syncedSamePassWriting := syncedSamePass && !session.Completed
	session.mu.RUnlock()

	// Check if file exists - for fMP4/DV sessions, all tracks should be pre-extracted
	// If not found, fall back to on-demand extraction (for MPEG-TS or edge cases)
	if _, err := os.Stat(vttPath); os.IsNotExist(err) && !syncedSamePass {
		// Use per-track extraction tracking to prevent duplicates without blocking the session
		// This avoids a deadlock where subtitle extraction holds session.mu while the
		// transcoding pipeline waits for session.mu.RLock at startup
		var (
			extractCtx    context.Context
			extractCancel context.CancelFunc
			extractID     int64
			startExtract  bool
		)

		session.subtitleExtractionMu.Lock()
		if session.subtitleExtracting == nil {
			session.subtitleExtracting = make(map[int]bool)
		}
		if session.subtitleExtractCancelFunc == nil {
			session.subtitleExtractCancelFunc = make(map[int]context.CancelFunc)
		}
		if session.subtitleExtractIDs == nil {
			session.subtitleExtractIDs = make(map[int]int64)
		}
		if session.subtitleExtractOffsets == nil {
			session.subtitleExtractOffsets = make(map[int]float64)
		}
		alreadyExtracting := session.subtitleExtracting[requestedTrack]
		if !alreadyExtracting {
			// Double-check file doesn't exist after acquiring lock
			if _, err := os.Stat(vttPath); os.IsNotExist(err) {
				session.subtitleExtractSeq++
				extractID = session.subtitleExtractSeq
				session.subtitleExtracting[requestedTrack] = true
				extractCtx, extractCancel = context.WithCancel(context.Background())
				session.subtitleExtractCancelFunc[requestedTrack] = extractCancel
				session.subtitleExtractIDs[requestedTrack] = extractID
				startExtract = true
			}
		}
		session.subtitleExtractionMu.Unlock()

		if alreadyExtracting {
			// Another request is already extracting this track, wait and retry
			log.Printf("[hls] subtitle track %d extraction already in progress for session %s, waiting", requestedTrack, sessionID)
		} else if startExtract {
			log.Printf("[hls] starting subtitle track %d extraction on demand for session %s", requestedTrack, sessionID)
			go func() {
				extractErr := m.extractSubtitleTrackToVTT(extractCtx, session, requestedTrack, vttPath)
				session.subtitleExtractionMu.Lock()
				if session.subtitleExtractIDs != nil && session.subtitleExtractIDs[requestedTrack] == extractID {
					delete(session.subtitleExtractCancelFunc, requestedTrack)
					delete(session.subtitleExtracting, requestedTrack)
					delete(session.subtitleExtractIDs, requestedTrack)
				}
				session.subtitleExtractionMu.Unlock()
				if extractErr != nil {
					log.Printf("[hls] subtitle track %d extraction failed for session %s: %v", requestedTrack, sessionID, extractErr)
					return
				}
				log.Printf("[hls] subtitle track %d extraction complete for session %s", requestedTrack, sessionID)
			}()
		}
	}

	// Check if file exists (might not be ready yet or no subtitles selected)
	var (
		stat    os.FileInfo
		content []byte
		err     error
	)
	if waitForCue {
		stat, content, err = waitForSubtitleFile(vttPath, true, 10*time.Second)
	} else {
		stat, content, err = waitForSubtitleFile(vttPath, true, 2*time.Second)
	}
	if os.IsNotExist(err) {
		// Return empty VTT header if file doesn't exist yet
		// This allows the frontend to poll without errors
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("X-Subtitle-Timestamp-Base", fmt.Sprintf("%.3f", session.subtitleTimestampBase()))
		if session.subtitleExtractionInProgress(requestedTrack) || syncedSamePass {
			// For synced same-pass subtitles the transcode is still writing the file; signal
			// "extracting" so the overlay polls quickly instead of waiting the long interval.
			w.Header().Set("X-Subtitle-Extracting", "true")
		}
		if syncedSamePass {
			// Muxed in the video's timeline — the overlay must use a zero offset, NOT the
			// separate-extraction start offset (which can leak a stale 0 and break sync).
			w.Header().Set("X-Subtitle-Synced", "true")
		} else if offset, ok := session.subtitleExtractionOffset(requestedTrack); ok {
			w.Header().Set("X-Subtitle-Start-Offset", fmt.Sprintf("%.3f", offset))
		}
		w.Write([]byte("WEBVTT\n\n"))
		return
	} else if err != nil {
		http.Error(w, "failed to check subtitle file", http.StatusInternalServerError)
		return
	}

	// Read the current contents of the VTT file
	// Note: FFmpeg writes progressively, so the file may still be growing
	if content == nil {
		content, err = os.ReadFile(vttPath)
		if err != nil {
			http.Error(w, "failed to read subtitle file", http.StatusInternalServerError)
			return
		}
	}

	// If we read 0 bytes immediately after extraction, retry once
	// (filesystem buffering race condition)
	if len(content) == 0 && stat.Size() > 0 {
		time.Sleep(50 * time.Millisecond) // Reduced from 100ms
		content, _ = os.ReadFile(vttPath)
	}

	// Post-process VTT to merge karaoke character cues (from ASS conversion).
	processedContent := mergeKaraokeCues(string(content))
	if syncedSamePass && !session.CastMode {
		// With negative timestamps left enabled for this output, FFmpeg preserves the
		// correct relative timeline but may serialize the start of a cue spanning the
		// seek point as an invalid negative WebVTT timestamp. Its visible portion starts
		// at zero; later cue timestamps must remain unchanged.
		processedContent = clampNegativeSyncedWebVTTCueStarts(processedContent)
	}
	processedContent = withWebVTTTimestampMap(processedContent, session.subtitleTimestampBase())

	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache") // Don't cache since file is growing
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("X-Subtitle-Timestamp-Base", fmt.Sprintf("%.3f", session.subtitleTimestampBase()))
	if session.subtitleExtractionInProgress(requestedTrack) || syncedSamePassWriting {
		w.Header().Set("X-Subtitle-Extracting", "true")
	}
	if syncedSamePass {
		w.Header().Set("X-Subtitle-Synced", "true")
	} else if offset, ok := session.subtitleExtractionOffset(requestedTrack); ok {
		w.Header().Set("X-Subtitle-Start-Offset", fmt.Sprintf("%.3f", offset))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(processedContent)))

	w.Write([]byte(processedContent))
	log.Printf("[hls] served subtitles for session %s track %d, size=%d bytes", sessionID, requestedTrack, len(processedContent))
}

// clampNegativeSyncedWebVTTCueStarts repairs only the first edge case produced by an accurate
// mid-file seek: a cue that began before the new media origin but ends after it. FFmpeg can emit
// that cue with a malformed negative start (for example 00:-2.-50). Clamping that start retains
// the visible tail without shifting any subsequent cues.
func clampNegativeSyncedWebVTTCueStarts(content string) string {
	lines := strings.Split(content, "\n")
	changed := false
	for i, line := range lines {
		parts := strings.SplitN(line, "-->", 2)
		if len(parts) != 2 || !strings.Contains(strings.TrimSpace(parts[0]), "-") {
			continue
		}
		indent := parts[0][:len(parts[0])-len(strings.TrimLeft(parts[0], " \t"))]
		lines[i] = indent + "00:00.000 -->" + parts[1]
		changed = true
	}
	if !changed {
		return content
	}
	return strings.Join(lines, "\n")
}

// subtitleTimestampBase reports where this session's MPEG-TS clock starts, in seconds.
func (s *HLSSession) subtitleTimestampBase() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.SubtitleTimestampBaseSeconds
}

// withWebVTTTimestampMap states the WebVTT-to-MPEG-TS alignment inside the cue file, which is the
// only way an HLS client can learn it.
//
// Our own overlay is told the same thing out of band, through `X-Subtitle-Start-Offset`, but a
// Cast receiver never sees our headers: it reads the playlist and the VTT and nothing else. With
// no `X-TIMESTAMP-MAP` it assumes WebVTT zero is TS zero, and since the muxer's clock starts at
// 1.4s every cue lands 1.4s early — visible on screen, and worse on a stable cast timeline where
// the offset is a whole run of segments.
//
// Left alone when the file already carries a map, or when it has no header to attach one to.
func withWebVTTTimestampMap(content string, baseSeconds float64) string {
	if baseSeconds <= 0 || strings.Contains(content, "X-TIMESTAMP-MAP") {
		return content
	}
	trimmed := strings.TrimLeft(content, "\ufeff")
	if !strings.HasPrefix(trimmed, "WEBVTT") {
		return content
	}
	rest := trimmed[len("WEBVTT"):]
	// 90kHz is the MPEG-TS clock WebVTT maps onto, fixed by the container.
	mapping := fmt.Sprintf("\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:%d", int64(math.Round(baseSeconds*90000)))
	return "WEBVTT" + mapping + rest
}

func (s *HLSSession) subtitleExtractionOffset(track int) (float64, bool) {
	s.subtitleExtractionMu.Lock()
	defer s.subtitleExtractionMu.Unlock()
	if s.subtitleExtractOffsets == nil {
		return 0, false
	}
	offset, ok := s.subtitleExtractOffsets[track]
	return offset, ok
}

func (s *HLSSession) setSubtitleExtractionOffset(track int, offset float64) {
	s.subtitleExtractionMu.Lock()
	defer s.subtitleExtractionMu.Unlock()
	if s.subtitleExtractOffsets == nil {
		s.subtitleExtractOffsets = make(map[int]float64)
	}
	s.subtitleExtractOffsets[track] = offset
}

func (s *HLSSession) subtitleExtractionInProgress(track int) bool {
	s.subtitleExtractionMu.Lock()
	defer s.subtitleExtractionMu.Unlock()
	return s.subtitleExtracting != nil && s.subtitleExtracting[track]
}
