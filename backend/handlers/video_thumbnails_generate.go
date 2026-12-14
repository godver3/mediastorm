package handlers

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/config"
)

func thumbnailRateLimited(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "429") || strings.Contains(text, "too many requests") || strings.Contains(text, "rate limit")
}

func (c *thumbnailRateLimitCooldown) wait(key, cleanPath string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	waitFor := time.Until(c.until)
	c.mu.Unlock()
	if waitFor <= 0 {
		return
	}
	log.Printf("[thumbnails] rate-limit cooldown key=%s wait=%s path=%q", key, waitFor.Round(time.Second), cleanPath)
	timer := time.NewTimer(waitFor)
	defer timer.Stop()
	<-timer.C
}

func (c *thumbnailRateLimitCooldown) recordRateLimit() time.Duration {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delay := c.nextDelay
	if delay <= 0 {
		delay = thumbnailRateLimitInitial
	} else {
		delay *= 2
		if delay > thumbnailRateLimitMax {
			delay = thumbnailRateLimitMax
		}
	}
	c.nextDelay = delay
	c.until = time.Now().Add(delay)
	return delay
}

func (c *thumbnailRateLimitCooldown) recordSuccess() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.nextDelay = 0
	c.until = time.Time{}
	c.mu.Unlock()
}

func (m *ThumbnailManager) start(cleanPath, sourceURL, authHeader string, durationSec float64, intervalSec int, workerCount int, toneMapMode thumbnailToneMapMode, dvProfile string, chapterTimes []float64, providers ...func() bool) (string, bool, error) {
	if m == nil {
		return "", false, fmt.Errorf("thumbnail manager unavailable")
	}
	key := thumbnailKey(cleanPath)
	if manifest, err := m.readManifest(key); err == nil {
		manifestMode := thumbnailToneMapMode(strings.TrimSpace(manifest.ToneMapMode))
		if manifestMode == "" {
			if manifest.ToneMapped {
				manifestMode = thumbnailToneMapFFmpeg
			} else {
				manifestMode = thumbnailToneMapNone
			}
		}
		compatible := manifest.Phase == "seekr" || manifestMode == toneMapMode && strings.EqualFold(strings.TrimSpace(manifest.DVProfile), strings.TrimSpace(dvProfile)) && manifest.FilterVer == thumbnailFilterVersion
		if compatible && manifest.Status == "ready" && m.manifestFilesComplete(manifest) {
			return key, false, nil
		}
		if !compatible || manifest.Status == "failed" || manifest.Status == "ready" {
			if err := os.RemoveAll(filepath.Join(m.baseDir, key)); err != nil {
				return "", false, fmt.Errorf("failed to clear stale thumbnail cache for regeneration: %w", err)
			}
		}
	} else if err != nil && !os.IsNotExist(err) {
		if err := os.RemoveAll(filepath.Join(m.baseDir, key)); err != nil {
			return "", false, fmt.Errorf("failed to clear stale thumbnail cache for regeneration: %w", err)
		}
	}

	m.mu.Lock()
	if _, exists := m.inFlight[key]; exists {
		m.mu.Unlock()
		return key, false, nil
	}
	m.inFlight[key] = struct{}{}
	m.mu.Unlock()
	m.removeSharedSourceCache(key)
	m.pruneSharedSourceCache(time.Now())

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.inFlight, key)
			m.mu.Unlock()
		}()
		for _, provider := range providers {
			if provider() {
				return
			}
		}
		m.generate(key, cleanPath, sourceURL, authHeader, durationSec, intervalSec, workerCount, toneMapMode, dvProfile, chapterTimes)
	}()

	return key, true, nil
}

func (m *ThumbnailManager) generate(key, cleanPath, sourceURL, authHeader string, durationSec float64, requestedInterval int, workerCount int, toneMapMode thumbnailToneMapMode, dvProfile string, chapterTimes []float64) {
	defer m.removeSharedSourceCache(key)
	interval, targets := thumbnailGenerationTargets(durationSec, requestedInterval, chapterTimes)
	workerCount = thumbnailWorkerCountFromSetting(workerCount)
	manifest := &thumbnailManifest{
		Key:         key,
		Status:      "generating",
		Phase:       "chapters",
		PathHash:    key,
		DurationSec: durationSec,
		IntervalSec: interval,
		Total:       len(targets),
		ToneMapped:  toneMapMode != thumbnailToneMapNone,
		ToneMapMode: string(toneMapMode),
		DVProfile:   strings.TrimSpace(dvProfile),
		FilterVer:   thumbnailFilterVersion,
		Thumbnails:  []thumbnailDetails{},
	}
	if err := m.writeManifest(manifest); err != nil {
		log.Printf("[thumbnails] failed to write initial manifest key=%s: %v", key, err)
		return
	}
	if len(targets) == 0 {
		manifest.Status = "failed"
		manifest.Error = "duration too short or unavailable"
		_ = m.writeManifest(manifest)
		return
	}
	if toneMapMode == thumbnailToneMapUnsupported {
		manifest.Status = "failed"
		manifest.Error = "thumbnail tone mapping unsupported by configured ffmpeg"
		_ = m.writeManifest(manifest)
		log.Printf("[thumbnails] unsupported tone-map mode key=%s path=%q dvProfile=%q", key, cleanPath, dvProfile)
		return
	}
	if toneMapMode != thumbnailToneMapNone {
		log.Printf("[thumbnails] tone-map enabled key=%s mode=%s path=%q", key, toneMapMode, cleanPath)
	}

	dir := filepath.Join(m.baseDir, key)
	cooldown := &thumbnailRateLimitCooldown{}
	priorityCount := 0
	for _, target := range targets {
		if target.Priority {
			priorityCount++
		}
	}
	log.Printf("[thumbnails] queue start key=%s chapterJobs=%d sequentialJobs=%d generated=%d/%d", key, priorityCount, len(targets)-priorityCount, manifest.Generated, manifest.Total)
	priorityTargets := targets[:priorityCount]
	deferredTargets := targets[priorityCount:]
	if len(priorityTargets) == 0 {
		manifest.Phase = "deferred"
		_ = m.writeManifest(manifest)
	}
	// Chapter cards are deliberately generated through one reader in timeline
	// order. This makes partial manifests deterministic even when the configured
	// scrubber worker count is higher.
	m.runThumbnailPhase(priorityTargets, 1, dir, key, cleanPath, sourceURL, authHeader, toneMapMode, dvProfile, cooldown, manifest)
	if len(priorityTargets) > 0 && len(deferredTargets) > 0 {
		manifest.Phase = "deferred"
		_ = m.writeManifest(manifest)
		log.Printf("[thumbnails] chapter phase complete key=%s generated=%d/%d; deferring scrubber fill by %s", key, manifest.Generated, manifest.Total, thumbnailDeferredFillDelay)
		timer := time.NewTimer(thumbnailDeferredFillDelay)
		<-timer.C
	}
	m.runThumbnailPhase(deferredTargets, workerCount, dir, key, cleanPath, sourceURL, authHeader, toneMapMode, dvProfile, cooldown, manifest)

	if manifest.Generated == 0 {
		manifest.Status = "failed"
		manifest.Error = "no thumbnails generated"
	} else {
		manifest.Status = "ready"
	}
	manifest.Phase = "complete"
	_ = m.writeManifest(manifest)
	log.Printf("[thumbnails] complete key=%s path=%q generated=%d/%d", key, cleanPath, manifest.Generated, manifest.Total)
}

func (m *ThumbnailManager) runThumbnailPhase(targets []thumbnailTarget, workerCount int, dir, key, cleanPath, sourceURL, authHeader string, toneMapMode thumbnailToneMapMode, dvProfile string, cooldown *thumbnailRateLimitCooldown, manifest *thumbnailManifest) {
	if len(targets) == 0 {
		return
	}
	workerCount = thumbnailWorkerCountFromSetting(workerCount)
	if len(targets) < workerCount {
		workerCount = len(targets)
	}
	results := make(chan thumbnailResult, workerCount)
	jobs := make(chan thumbnailJob)
	var wg sync.WaitGroup
	wg.Add(workerCount)
	for worker := 0; worker < workerCount; worker++ {
		go func() {
			defer wg.Done()
			for job := range jobs {
				results <- m.generateFrame(job, key, cleanPath, sourceURL, authHeader, toneMapMode, dvProfile, cooldown)
			}
		}()
	}
	go func() {
		for _, target := range targets {
			fileName := fmt.Sprintf("thumb-%04d.jpg", target.Index+1)
			jobs <- thumbnailJob{TimeSec: target.TimeSec, FileName: fileName, OutputPath: filepath.Join(dir, fileName)}
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	for result := range results {
		if !result.OK {
			continue
		}
		manifest.Thumbnails = append(manifest.Thumbnails, result.Details)
		sort.Slice(manifest.Thumbnails, func(i, j int) bool {
			return manifest.Thumbnails[i].TimeSec < manifest.Thumbnails[j].TimeSec
		})
		manifest.Generated = len(manifest.Thumbnails)
		_ = m.writeManifest(manifest)
	}
}

func thumbnailWorkerCountFromSetting(workers int) int {
	if workers < 1 {
		return thumbnailDefaultWorkers
	}
	if workers > thumbnailMaxWorkers {
		return thumbnailMaxWorkers
	}
	return workers
}

func (h *VideoHandler) thumbnailGenerationSettings() config.PlaybackThumbnailSettings {
	settings := config.PlaybackThumbnailSettings{Enabled: false, Workers: thumbnailDefaultWorkers}
	if h == nil || h.configManager == nil {
		return settings
	}
	loaded, err := h.configManager.Load()
	if err != nil {
		log.Printf("[thumbnails] failed to load thumbnail settings: %v", err)
		return settings
	}
	settings = loaded.Playback.Thumbnails
	settings.Workers = thumbnailWorkerCountFromSetting(settings.Workers)
	return settings
}

// PrewarmThumbnails resolves the final seekable source and establishes its
// reusable upstream connection while the client is still preparing playback.
// Frame generation remains chapter-driven once metadata reaches StartThumbnails.
func (h *VideoHandler) PrewarmThumbnails(path string) {
	if h == nil || h.thumbnailManager == nil || strings.TrimSpace(path) == "" || !h.thumbnailGenerationSettings().Enabled {
		return
	}
	cleanPath := cleanVideoPathParam(path)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), thumbnailSourcePrewarmTimeout)
		defer cancel()
		sourceURL, err := h.resolveSeekableURL(ctx, cleanPath)
		if err != nil || strings.TrimSpace(sourceURL) == "" {
			log.Printf("[thumbnails] unable to prewarm source key=%s path=%q: %v", thumbnailKey(cleanPath), cleanPath, err)
			return
		}
		h.thumbnailManager.prewarm(cleanPath, sourceURL, h.externalUsenetWebDAVAuthHeader(sourceURL))
	}()
}
