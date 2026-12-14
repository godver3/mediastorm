package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"novastream/services/castcaps"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/services/streaming"
)

// CropDetect runs ffmpeg cropdetect on a video to detect letterbox bars.
func (h *VideoHandler) CropDetect(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.writeCommonHeaders(w)
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.WriteHeader(http.StatusOK)
		return
	}

	h.writeCommonHeaders(w)

	filePath := strings.TrimSpace(resolveScopedPlaybackPath(r, r.URL.Query().Get("path")))
	if filePath == "" {
		http.Error(w, "Missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireAllowedExternalPath(w, r, filePath) {
		return
	}

	cleanPath := cleanCropDetectPath(filePath)
	if !h.requireLibraryStreamAccess(w, r, cleanPath) {
		return
	}

	// Resolve a seekable URL for the file
	probeURL, err := h.resolveSeekableURL(r.Context(), cleanPath)
	if err != nil || probeURL == "" {
		log.Printf("[cropdetect] no seekable URL for %q: %v", cleanPath, err)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cropDetectResponse{})
		return
	}

	// Get metadata for duration, video dimensions, and HDR status
	var duration float64
	var videoHeight int
	var isHDR bool

	if cached := h.getCachedMetadata(cleanPath); cached != nil {
		duration = cached.DurationSeconds
		if len(cached.VideoStreams) > 0 {
			videoHeight = cached.VideoStreams[0].Height
			ct := strings.ToLower(cached.VideoStreams[0].ColorTransfer)
			isHDR = ct == "smpte2084" || ct == "arib-std-b67"
		}
	}

	// If no cached metadata, run a quick ffprobe
	if duration <= 0 || videoHeight <= 0 {
		probeCtx, probeCancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer probeCancel()
		meta, err := h.runFFProbe(probeCtx, probeURL, nil)
		if err != nil {
			log.Printf("[cropdetect] ffprobe failed for %q: %v", cleanPath, err)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(cropDetectResponse{})
			return
		}
		if meta.Format.Duration != "" {
			duration, _ = strconv.ParseFloat(meta.Format.Duration, 64)
		}
		for _, s := range meta.Streams {
			if strings.ToLower(s.CodecType) == "video" {
				videoHeight = s.Height
				ct := strings.ToLower(s.ColorTransfer)
				isHDR = ct == "smpte2084" || ct == "arib-std-b67"
				break
			}
		}
	}

	if duration <= 0 || videoHeight <= 0 {
		log.Printf("[cropdetect] invalid duration (%.1f) or height (%d) for %q", duration, videoHeight, cleanPath)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cropDetectResponse{})
		return
	}

	log.Printf("[cropdetect] probing %q: duration=%.0f height=%d isHDR=%v", cleanPath, duration, videoHeight, isHDR)

	// Sample at 5 minutes and 30 minutes (or 50% if video is shorter than 60 min)
	var sampleTimes []float64
	if duration > 3600 {
		sampleTimes = []float64{300, 1800}
	} else if duration > 600 {
		sampleTimes = []float64{300, duration * 0.5}
	} else {
		sampleTimes = []float64{duration * 0.25, duration * 0.5}
	}
	type cropResult struct {
		cropW, cropH, cropX, cropY int
	}

	results := make([]cropResult, len(sampleTimes))
	sampleErrors := int32(0)

	// Run all samples in parallel — HTTP seek latency dominates, so parallel cuts wall time in half
	var wg sync.WaitGroup
	for i, seekTime := range sampleTimes {
		wg.Add(1)
		go func(i int, seekTime float64) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()

			// HDR content has near-black letterbox bars (pixel values ~80-100) that
			// the standard threshold=24 misses entirely. Use 100 for HDR.
			cropThreshold := 24
			if isHDR {
				cropThreshold = 100
			}
			args := []string{
				"-ss", fmt.Sprintf("%.2f", seekTime),
			}
			if header := h.externalUsenetWebDAVAuthHeader(probeURL); header != "" {
				args = append(args, "-headers", header)
			}
			args = append(args,
				"-i", probeURL,
				"-an",
				"-vframes", "5",
				"-vf", fmt.Sprintf("cropdetect=%d:16:0", cropThreshold),
				"-f", "null",
				"-",
			)
			cmd := exec.CommandContext(ctx, h.ffmpegPath, args...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr

			if err := cmd.Run(); err != nil {
				atomic.AddInt32(&sampleErrors, 1)
				stderrText := strings.TrimSpace(stderr.String())
				if len(stderrText) > 1200 {
					stderrText = stderrText[len(stderrText)-1200:]
				}
				log.Printf("[cropdetect] ffmpeg failed at %.1fs for %q: %v stderr_tail=%q", seekTime, cleanPath, err, stderrText)
				return
			}

			// Parse the last crop= line from stderr
			stderrText := stderr.String()
			lines := strings.Split(stderrText, "\n")
			for j := len(lines) - 1; j >= 0; j-- {
				if m := cropdetectRegex.FindStringSubmatch(lines[j]); m != nil {
					cw, _ := strconv.Atoi(m[1])
					ch, _ := strconv.Atoi(m[2])
					cx, _ := strconv.Atoi(m[3])
					cy, _ := strconv.Atoi(m[4])
					results[i] = cropResult{cw, ch, cx, cy}
					return
				}
			}
			atomic.AddInt32(&sampleErrors, 1)
			stderrTail := strings.TrimSpace(stderrText)
			if len(stderrTail) > 1200 {
				stderrTail = stderrTail[len(stderrTail)-1200:]
			}
			log.Printf("[cropdetect] no crop line at %.1fs for %q stderr_tail=%q", seekTime, cleanPath, stderrTail)
		}(i, seekTime)
	}
	wg.Wait()

	if int(sampleErrors) >= len(sampleTimes) {
		log.Printf("[cropdetect] all samples failed for %q", cleanPath)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cropDetectResponse{})
		return
	}

	// Collect valid top/bottom fractions
	var topFractions, bottomFractions []float64
	for _, cr := range results {
		if cr.cropH <= 0 || cr.cropH > videoHeight {
			continue
		}
		// Discard outliers: content height < 50% of frame
		if cr.cropH < videoHeight/2 {
			continue
		}
		topFrac := float64(cr.cropY) / float64(videoHeight)
		bottomFrac := float64(videoHeight-cr.cropY-cr.cropH) / float64(videoHeight)
		topFractions = append(topFractions, topFrac)
		bottomFractions = append(bottomFractions, bottomFrac)
	}

	var resp cropDetectResponse
	if len(topFractions) > 0 {
		sort.Float64s(topFractions)
		sort.Float64s(bottomFractions)
		medianTop := topFractions[len(topFractions)/2]

		medianBottom := bottomFractions[len(bottomFractions)/2]

		// Asymmetry check: if top and bottom differ by more than 3%, discard both
		if math.Abs(medianTop-medianBottom) > 0.03 {
			medianTop = 0
			medianBottom = 0
		}

		resp.LetterboxTop = math.Round(medianTop*1000) / 1000
		resp.LetterboxBottom = math.Round(medianBottom*1000) / 1000
	}

	log.Printf("[cropdetect] result for %q: top=%.3f bottom=%.3f (from %d samples)", cleanPath, resp.LetterboxTop, resp.LetterboxBottom, len(topFractions))
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func cleanCropDetectPath(filePath string) string {
	if strings.HasPrefix(filePath, "/webdav/") {
		return strings.TrimPrefix(filePath, "/webdav")
	}
	if strings.HasPrefix(filePath, "webdav/") {
		return "/" + strings.TrimPrefix(filePath, "webdav/")
	}
	return filePath
}

// resolveSeekableURL returns a direct/WebDAV URL suitable for ffmpeg seeking.
// Returns empty string if no seekable URL is available.
func (h *VideoHandler) resolveSeekableURL(ctx context.Context, cleanPath string) (string, error) {
	// External URLs are already seekable
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		return cleanPath, nil
	}

	// Try direct URL (debrid CDN)
	if directProvider, ok := h.streamer.(streaming.DirectURLProvider); ok {
		directURL, err := directProvider.GetDirectURL(ctx, cleanPath)
		if err == nil && directURL != "" {
			return directURL, nil
		}
	}

	// Try WebDAV URL (usenet)

	if webdavURL := h.buildWebDAVURL(cleanPath); webdavURL != "" {
		return webdavURL, nil
	}

	return "", fmt.Errorf("no seekable URL available")
}

func (h *VideoHandler) SetCastCapabilities(store *castcaps.Store) {
	if h == nil {
		return
	}
	h.castCaps = store
	if h.hlsManager != nil {
		h.hlsManager.SetCastCapabilities(store)
	}
}
