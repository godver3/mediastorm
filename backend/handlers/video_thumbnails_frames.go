package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
)

func (m *ThumbnailManager) generateFrame(job thumbnailJob, key, cleanPath, sourceURL, authHeader string, toneMapMode thumbnailToneMapMode, dvProfile string, cooldown *thumbnailRateLimitCooldown) thumbnailResult {
	details := thumbnailDetails{TimeSec: job.TimeSec, File: job.FileName}
	if thumbnailOutputUsable(job.OutputPath) {
		return thumbnailResult{Details: details, OK: true}
	}
	_ = os.Remove(job.OutputPath)

	var output []byte
	var err error
	for attempt := 0; attempt <= thumbnailRateLimitRetries; attempt++ {
		cooldown.wait(key, cleanPath)
		output, err = m.runFrameCommand(job, sourceURL, authHeader, thumbnailFilter(toneMapMode))
		if err == nil || !thumbnailRateLimited(output) {
			break
		}
		delay := cooldown.recordRateLimit()
		log.Printf("[thumbnails] rate limited key=%s time=%.1f attempt=%d/%d cooldown=%s path=%q output=%s", key, job.TimeSec, attempt+1, thumbnailRateLimitRetries+1, delay, cleanPath, strings.TrimSpace(string(output)))
	}
	if err != nil && toneMapMode != thumbnailToneMapNone && !isDolbyVisionProfile5(dvProfile) && !thumbnailInputUnavailable(output) {
		log.Printf("[thumbnails] tone-map frame failed key=%s time=%.1f path=%q err=%v output=%s; retrying without tone map", key, job.TimeSec, cleanPath, err, strings.TrimSpace(string(output)))
		output, err = m.runFrameCommand(job, sourceURL, authHeader, thumbnailFilter(thumbnailToneMapNone))
	}
	if err != nil {
		if thumbnailInputUnavailable(output) {
			log.Printf("[thumbnails] source unavailable key=%s time=%.1f path=%q err=%v output=%s", key, job.TimeSec, cleanPath, err, strings.TrimSpace(string(output)))
		} else {
			log.Printf("[thumbnails] frame failed key=%s time=%.1f path=%q err=%v output=%s", key, job.TimeSec, cleanPath, err, strings.TrimSpace(string(output)))
		}
		return thumbnailResult{}
	}
	if !thumbnailOutputUsable(job.OutputPath) {
		size := int64(-1)
		if info, statErr := os.Stat(job.OutputPath); statErr == nil {
			size = info.Size()
		}
		log.Printf("[thumbnails] frame unusable key=%s time=%.1f path=%q file=%s size=%d", key, job.TimeSec, cleanPath, job.OutputPath, size)
		_ = os.Remove(job.OutputPath)
		return thumbnailResult{}
	}
	cooldown.recordSuccess()
	return thumbnailResult{Details: details, OK: true}
}

func (m *ThumbnailManager) runFrameCommand(job thumbnailJob, sourceURL, authHeader, filter string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), thumbnailFrameTimeout)
	defer cancel()
	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-ss", fmt.Sprintf("%.2f", job.TimeSec),
	}
	sourceURL, authHeader, inputOptions := m.frameInput(thumbnailKeyForOutput(job.OutputPath), sourceURL, authHeader)
	args = append(args, inputOptions...)
	if authHeader != "" {
		args = append(args, "-headers", authHeader)
	}
	args = append(args,
		"-i", sourceURL,
		"-frames:v", "1",
		"-vf", filter,
		"-q:v", "5",
		job.OutputPath,
	)
	cmd := exec.CommandContext(ctx, m.ffmpegPath, args...)
	return cmd.CombinedOutput()
}

func thumbnailKeyForOutput(outputPath string) string {
	return filepath.Base(filepath.Dir(outputPath))
}

func (m *ThumbnailManager) isInflight(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.inFlight[key]
	return ok
}

func (h *VideoHandler) StartThumbnails(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.writeCommonHeaders(w)
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.WriteHeader(http.StatusOK)
		return
	}
	h.writeCommonHeaders(w)

	if h.thumbnailManager == nil {
		http.Error(w, "thumbnail generation unavailable", http.StatusServiceUnavailable)
		return
	}
	cleanPath := cleanVideoPathParam(r.URL.Query().Get("path"))
	if cleanPath == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireLibraryStreamAccess(w, r, cleanPath) {
		return
	}
	thumbnailSettings := h.thumbnailGenerationSettings()
	log.Printf("[thumbnails] start request key=%s enabled=%t workers=%d path=%q", thumbnailKey(cleanPath), thumbnailSettings.Enabled, thumbnailSettings.Workers, cleanPath)
	if !thumbnailSettings.Enabled {
		key := thumbnailKey(cleanPath)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"key":     key,
			"status":  "disabled",
			"started": false,
		})
		return
	}
	durationSec, _ := strconv.ParseFloat(strings.TrimSpace(r.URL.Query().Get("duration")), 64)
	if parseBoolQuery(r.URL.Query().Get("seekrOnly")) {
		key, started := h.thumbnailManager.startSeekrOnly(cleanPath, durationSec, r.URL.Query(), thumbnailSettings)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"key": key, "status": h.thumbnailStatusForKey(key), "started": started})
		return
	}
	intervalSec, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("interval")))
	chapterTimes := parseThumbnailChapterTimes(r.URL.Query()["chapter"])
	if len(chapterTimes) == 0 {
		if metadata := h.getCachedMetadata(cleanPath); metadata != nil {
			for _, chapter := range metadata.Chapters {
				chapterTimes = append(chapterTimes, chapter.Start)
			}
		}
	}
	dvProfile := parseThumbnailDVProfile(r)
	deferStart := parseBoolQuery(r.URL.Query().Get("defer"))
	if deferStart {
		key := thumbnailKey(cleanPath)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"key":     key,
			"status":  h.thumbnailStatusForKey(key),
			"started": false,
		})
		return
	}

	sourceURL, err := h.resolveSeekableURL(r.Context(), cleanPath)
	switch {
	case err == nil && isLocalFileSource(sourceURL):
		// Local library items and recordings: ffmpeg reads the file itself.
		log.Printf("[thumbnails] using local file key=%s path=%q", thumbnailKey(cleanPath), cleanPath)
	case err == nil && sourceURL != "":
		log.Printf("[thumbnails] using seekable direct URL key=%s path=%q", thumbnailKey(cleanPath), cleanPath)
	case h.streamer != nil:
		// Plex/Jellyfin items and anything else without a direct URL are read
		// through the stream provider in process. The access check above has
		// already run for this caller.
		sourceURL = cleanPath
		log.Printf("[thumbnails] using stream provider key=%s path=%q", thumbnailKey(cleanPath), cleanPath)
	default:
		log.Printf("[thumbnails] no seekable URL for %q: %v", cleanPath, err)
		http.Error(w, "no seekable URL available", http.StatusNotImplemented)
		return
	}

	toneMap := parseThumbnailToneMapHint(r, dvProfile) || thumbnailNeedsToneMap(h.getCachedMetadata(cleanPath))
	toneMapMode := h.thumbnailManager.thumbnailToneMapMode(toneMap, dvProfile)
	authHeader := h.externalUsenetWebDAVAuthHeader(sourceURL)
	seekrUnavailable := h.thumbnailManager.seekrRecentlyUnavailable(cleanPath)
	key, started, err := h.thumbnailManager.start(cleanPath, sourceURL, authHeader, durationSec, intervalSec, thumbnailSettings.Workers, toneMapMode, dvProfile, chapterTimes, func() bool {
		return thumbnailSettings.SeekrEnabled && !seekrUnavailable && h.thumbnailManager.loadSeekr(cleanPath, durationSec, r.URL.Query(), thumbnailSettings.SeekrAPIKey) == nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"key":     key,
		"status":  h.thumbnailStatusForKey(key),
		"started": started,
	})
}

func parseThumbnailChapterTimes(values []string) []float64 {
	times := make([]float64, 0, len(values))
	for _, value := range values {
		timestamp, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err == nil && timestamp >= 0 && !math.IsNaN(timestamp) && !math.IsInf(timestamp, 0) {
			times = append(times, timestamp)
		}
	}
	return times
}

func (h *VideoHandler) GetThumbnailsStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.writeCommonHeaders(w)
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.WriteHeader(http.StatusOK)
		return
	}
	h.writeCommonHeaders(w)

	if h.thumbnailManager == nil {
		http.Error(w, "thumbnail generation unavailable", http.StatusServiceUnavailable)
		return
	}
	cleanPath := cleanVideoPathParam(r.URL.Query().Get("path"))
	if cleanPath == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireLibraryStreamAccess(w, r, cleanPath) {
		return
	}
	key := thumbnailKey(cleanPath)
	resp, err := h.thumbnailStatusResponse(r, key)
	if err != nil {
		resp = &thumbnailStatusResponse{
			Key:    key,
			Status: h.thumbnailStatusForKey(key),
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *VideoHandler) ServeThumbnailImage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.writeCommonHeaders(w)
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.WriteHeader(http.StatusOK)
		return
	}
	h.writeCommonHeaders(w)
	if h.thumbnailManager == nil {
		http.NotFound(w, r)
		return
	}
	vars := mux.Vars(r)
	key := vars["key"]
	file := filepath.Base(vars["file"])
	if !validThumbnailKey(key) || file == "." || !strings.HasSuffix(strings.ToLower(file), ".jpg") {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(h.thumbnailManager.baseDir, key, file)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, path)
}

func (h *VideoHandler) thumbnailStatusForKey(key string) string {
	if h.thumbnailManager == nil {
		return "disabled"
	}
	if manifest, err := h.thumbnailManager.readManifest(key); err == nil && manifest.Status != "" {
		if h.thumbnailManager.isInflight(key) && manifest.Status != "ready" {
			return "generating"
		}
		return manifest.Status
	}
	if h.thumbnailManager.isInflight(key) {
		return "generating"
	}
	if !h.thumbnailGenerationSettings().Enabled {
		return "disabled"
	}
	return "pending"
}

func (h *VideoHandler) thumbnailStatusResponse(r *http.Request, key string) (*thumbnailStatusResponse, error) {
	manifest, err := h.thumbnailManager.readManifest(key)
	if err != nil {
		return nil, err
	}
	status := manifest.Status
	if h.thumbnailManager.isInflight(key) && status != "ready" {
		status = "generating"
	}
	resp := &thumbnailStatusResponse{
		Key:         key,
		Status:      status,
		Phase:       manifest.Phase,
		DurationSec: manifest.DurationSec,
		IntervalSec: manifest.IntervalSec,
		Generated:   manifest.Generated,
		Total:       manifest.Total,
		UpdatedAt:   manifest.UpdatedAt,
		Error:       manifest.Error,
		ToneMapped:  manifest.ToneMapped,
		ToneMapMode: manifest.ToneMapMode,
		DVProfile:   manifest.DVProfile,
		FilterVer:   manifest.FilterVer,
		Thumbnails:  make([]thumbnailURLItem, 0, len(manifest.Thumbnails)),
	}
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	dir := filepath.Join(h.thumbnailManager.baseDir, key)
	for _, thumb := range manifest.Thumbnails {
		file := filepath.Base(thumb.File)
		if !thumbnailOutputUsable(filepath.Join(dir, file)) {
			continue
		}
		u := fmt.Sprintf("/api/video/thumbnails/image/%s/%s", key, file)
		if token != "" {
			u += "?token=" + url.QueryEscape(token)
		}
		resp.Thumbnails = append(resp.Thumbnails, thumbnailURLItem{TimeSec: thumb.TimeSec, URL: u})
	}
	sort.Slice(resp.Thumbnails, func(i, j int) bool {
		return resp.Thumbnails[i].TimeSec < resp.Thumbnails[j].TimeSec
	})
	resp.Generated = len(resp.Thumbnails)
	return resp, nil
}
