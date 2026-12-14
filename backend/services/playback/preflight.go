package playback

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/database"
	"novastream/internal/mediaresolve"
	"novastream/models"
	"novastream/services/usenetengine"
)

type nzbProcessOutcome struct {
	storagePath string
	err         error
}

// processNZBWithPreflight lets a definitive missing-article verdict interrupt
// the full importer while it is still running. The previous implementation did
// not inspect the verdict until the synchronous importer returned, which made
// the advertised early rejection ineffective for the slow/dead releases it was
// intended to accelerate.
func processNZBWithPreflight(processCtx context.Context, cancelProcess context.CancelFunc, probe *preflightProbe, process func() (string, error)) (string, error) {
	if probe == nil {
		return process()
	}

	done := make(chan nzbProcessOutcome, 1)
	go func() {
		storagePath, err := process()
		done <- nzbProcessOutcome{storagePath: storagePath, err: err}
	}()

	select {
	case outcome := <-done:
		return outcome.storagePath, outcome.err
	case <-probe.rejected:
		// A completed successful import is stronger evidence than the sampled
		// probe. Prefer it if both outcomes became ready together; otherwise stop
		// the in-flight importer immediately and reject the candidate.
		select {
		case outcome := <-done:
			if outcome.err == nil {
				return outcome.storagePath, nil
			}
		default:
		}
		cancelProcess()
		return "", ErrUsenetProbeRejected
	case <-processCtx.Done():
		cancelProcess()
		return "", processCtx.Err()
	}
}

// PrepareTorrentCandidates enriches torrent-file-only debrid results with their
// metainfo hashes without changing candidate order.
func (s *Service) PrepareTorrentCandidates(ctx context.Context, candidates []models.NZBResult) []models.NZBResult {
	if s == nil || s.debrid == nil {
		return candidates
	}
	return s.debrid.PrepareTorrentCandidates(ctx, candidates)
}

// preflightVerdictGrace bounds how long a failed full resolve waits for a
// still-running probe verdict: a definitive rejection arriving within the grace
// window beats the resolve error (it is the cheap, decisive signal and feeds
// bad-stream marking); after the grace window the resolve error is surfaced.
// Only reached when the resolve failed faster than the probe — the common cases
// (healthy verdict or rejection while the resolve is still grinding) never wait.
const preflightVerdictGrace = 2 * time.Second

// preflightProbe is the availability probe running concurrently with the
// full resolve. rejected receives (buffered, never blocks) when the probe
// delivers a definitive missing-segments verdict; done closes when the probe
// goroutine exits (verdict known or aborted); cancel tears down the probe's
// context (and its NNTP connections) once the resolve outcome is decided.
type preflightProbe struct {
	rejected chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
}

// startUsenetPreflight launches the availability probe in the background and
// returns its handle, or nil when no probe applies (no checker wired, or the candidate
// is headed to an external usenet engine). The probe runs with its own budget
// (UsenetPreflightProbeSec) under parent, so it can never outlive the resolve
// attempt or its caller.
func (s *Service) startUsenetPreflight(parent context.Context, cfg config.Settings, downloadURL string, nzbBytes []byte, fileName string, candidate models.NZBResult, externalUsenetEnabled bool) *preflightProbe {
	if s.usenetHealth == nil || externalUsenetEnabled {
		return nil
	}
	probeCtx, cancel := context.WithCancel(parent)
	p := &preflightProbe{
		rejected: make(chan struct{}, 1),
		done:     make(chan struct{}),
		cancel:   cancel,
	}
	go func() {
		defer close(p.done)
		defer cancel()
		if s.probeUsenetAvailability(probeCtx, cfg, downloadURL, nzbBytes, fileName, candidate) {
			select {
			case p.rejected <- struct{}{}:
			default:
			}
		}
	}()
	return p
}

// preflightProbeRejectedAfter reports whether the probe rejected the release,
// waiting up to grace only while the probe is still running. When the probe has
// already finished without a rejection (healthy/inconclusive), it returns false
// immediately — a resolve failure is never delayed by a settled probe.
func preflightProbeRejectedAfter(p *preflightProbe, grace time.Duration) bool {
	select {
	case <-p.rejected:
		return true
	default:
	}
	select {
	case <-p.done:
		return false // settled without a rejection; none is coming
	case <-p.rejected:
		return true
	case <-time.After(grace):
	}
	select {
	case <-p.rejected:
		return true
	default:
		return false
	}
}

// probeUsenetAvailability runs the probe on an already-fetched NZB payload
// and reports whether the release should be rejected. Rejection is a definitive
// verdict only: at least one sampled segment is missing from every enabled
// provider. Anything inconclusive (checker error, no providers, budget timeout,
// healthy sample) returns false so the caller falls through to the full resolve
// — the probe must never reject a release it could not actually check.
func (s *Service) probeUsenetAvailability(ctx context.Context, cfg config.Settings, downloadURL string, nzbBytes []byte, fileName string, candidate models.NZBResult) bool {
	budget := time.Duration(cfg.Streaming.UsenetPreflightProbeSec) * time.Second
	if budget <= 0 {
		budget = 5 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	start := time.Now()
	result, err := s.usenetHealth.CheckHealthWithNZB(probeCtx, candidate, nzbBytes, fileName)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || probeCtx.Err() == context.DeadlineExceeded {
			log.Printf("[playback] availability probe inconclusive (budget %s) downloadURLHash=%q title=%q: %v — proceeding with full resolve", budget, shortSHA256String(downloadURL), strings.TrimSpace(candidate.Title), err)
		} else {
			log.Printf("[playback] availability probe inconclusive downloadURLHash=%q title=%q: %v — proceeding with full resolve", shortSHA256String(downloadURL), strings.TrimSpace(candidate.Title), err)
		}
		return false
	}
	if result == nil {
		log.Printf("[playback] availability probe inconclusive downloadURLHash=%q title=%q: probe returned nil result — proceeding with full resolve", shortSHA256String(downloadURL), strings.TrimSpace(candidate.Title))
		return false
	}
	if result.Healthy {
		log.Printf("[playback] availability probe healthy title=%q checked=%d total=%d sampled=%t probeMs=%d — proceeding with full resolve",
			strings.TrimSpace(candidate.Title), result.CheckedSegments, result.TotalSegments, result.Sampled, time.Since(start).Milliseconds())
		return false
	}
	log.Printf("[playback] availability probe REJECTED title=%q missing=%d checked=%d total=%d probeMs=%d downloadURLHash=%q",
		strings.TrimSpace(candidate.Title), len(result.MissingSegments), result.CheckedSegments, result.TotalSegments, time.Since(start).Milliseconds(), shortSHA256String(downloadURL))
	return true
}

func (s *Service) buildInternalPlaybackResolution(cfg config.Settings, candidate models.NZBResult, storagePath, sourceNZBPath string, fileSize int64, healthStatus string) (*models.PlaybackResolution, error) {
	finalPath := storagePath
	scanPath := storagePath
	needsScan := s.isLikelyDirectory(storagePath)
	if s.metadataSvc != nil && !needsScan && resolvedFileConflictsWithTargetEpisode(storagePath, candidate) {
		// Older resolved-cache entries may contain the arbitrary first file from
		// a season archive. Re-scan its containing directory so the requested
		// episode wins without requiring the NZB to be downloaded again.
		scanPath = path.Dir(storagePath)
		needsScan = true
		log.Printf("[playback] cached media file conflicts with target episode; rescanning directory: file=%q directory=%q", storagePath, scanPath)
	}
	if s.metadataSvc != nil && needsScan && path.Clean(scanPath) == "/" {
		// The WebDAV root contains files from every imported NZB. Searching it
		// for a matching SxxExx can silently substitute an unrelated show's
		// episode (for example, Monster S01E07 with The Studio S01E07).
		return nil, fmt.Errorf("refusing to select media from shared WebDAV root for %q", strings.TrimSpace(candidate.Title))
	}
	if s.metadataSvc != nil && needsScan {
		log.Printf("[playback] scanning storage directory for media files: %q", scanPath)
		hints := buildSelectionHintsFromCandidate(candidate, scanPath)
		mediaFile, findErr := s.findBestMediaFile(scanPath, hints)
		if findErr != nil {
			return nil, fmt.Errorf("directory contains no playable media files: %w", findErr)
		}
		if mediaFile != "" {
			finalPath = mediaFile
			log.Printf("[playback] selected media file from directory: %q", finalPath)
		}
	}
	if isNonContentMediaPath(finalPath) {
		return nil, fmt.Errorf("resolved media path appears to be a sample/extras file: %s", path.Base(finalPath))
	}
	if err := s.validateResolvedMediaFile(finalPath, storagePath, candidate); err != nil {
		return nil, err
	}
	if healthStatus == "" {
		healthStatus = "healthy"
	}

	webdavPath := fmt.Sprintf("%s%s", strings.TrimRight(cfg.WebDAV.Prefix, "/"), finalPath)
	resolution := &models.PlaybackResolution{
		HealthStatus:  healthStatus,
		FileSize:      fileSize,
		SourceNZBPath: sourceNZBPath,
		WebDAVPath:    webdavPath,
	}
	log.Printf("[playback] NZB processed and ready for playback, webdavPath=%q", webdavPath)
	return resolution, nil
}

func resolvedFileConflictsWithTargetEpisode(filePath string, candidate models.NZBResult) bool {
	// Indexers can use different season numbering than the metadata catalog
	// (Monster is indexed as S04 while the catalog exposes it as S01). If the
	// resolved file has an explicit code, compare against the selected release's
	// source-specific episode code instead of the catalog numbering.
	if releaseEpisode, ok := mediaresolve.ExtractEpisodeCode(candidate.Title); ok {
		return !mediaresolve.CandidateMatchesEpisode(filePath, releaseEpisode)
	}

	hints := buildSelectionHintsFromCandidate(candidate, path.Dir(filePath))
	if hints.TargetSeason <= 0 || hints.TargetEpisode <= 0 {
		return false
	}
	if mediaresolve.CandidateMatchesEpisode(filePath, mediaresolve.EpisodeCode{
		Season:  hints.TargetSeason,
		Episode: hints.TargetEpisode,
	}) {
		return false
	}
	if mediaresolve.CandidateMatchesEpisodeAlias(filePath, hints.AlternateEpisodes) {
		return false
	}
	if mediaresolve.CandidateMatchesSelectionAbsolute(filePath, hints) {
		return false
	}
	return true
}

// QueueStatus inspects the importer queue for the given ID and returns the current playback resolution state.
func (s *Service) QueueStatus(ctx context.Context, queueID int64) (*models.PlaybackResolution, error) {
	if res, handled, err := s.externalQueueStatus(ctx, queueID); handled {
		return res, err
	}
	if queueID >= externalQueueIDBase {
		return nil, ErrQueueItemNotFound
	}

	if s.nzbSystem == nil {
		return nil, fmt.Errorf("NZB system not configured")
	}

	importerSvc := s.nzbSystem.ImporterService()
	if importerSvc == nil {
		return nil, fmt.Errorf("importer service not configured")
	}

	queueItem, err := importerSvc.Database().Repository.GetQueueItem(queueID)
	if err != nil {
		return nil, fmt.Errorf("get queue item: %w", err)
	}
	if queueItem == nil {
		return nil, ErrQueueItemNotFound
	}

	meta := parseQueueMetadata(queueItem.Metadata)
	health := queueStatusToHealth(queueItem.Status)
	fileSize := int64(0)
	if queueItem.FileSize != nil {
		fileSize = *queueItem.FileSize
	}

	switch queueItem.Status {
	case database.QueueStatusFailed:
		errMsg := "unknown error"
		if queueItem.ErrorMessage != nil && strings.TrimSpace(*queueItem.ErrorMessage) != "" {
			errMsg = strings.TrimSpace(*queueItem.ErrorMessage)
		}
		return nil, fmt.Errorf("%w: %s", ErrQueueItemFailed, errMsg)
	case database.QueueStatusCompleted:
		resolution, err := s.buildResolutionFromCompletedItem(queueItem, meta)
		if err != nil {
			return nil, err
		}
		return resolution, nil
	default:
		res := &models.PlaybackResolution{
			QueueID:      queueItem.ID,
			HealthStatus: health,
			FileSize:     fileSize,
		}
		if strings.TrimSpace(meta.SourceNZBPath) != "" {
			res.SourceNZBPath = strings.TrimSpace(meta.SourceNZBPath)
		}
		return res, nil
	}
}

func (s *Service) resolveExternalUsenet(ctx context.Context, settings config.Settings, candidate models.NZBResult, nzbBytes []byte, fileName string) (*models.PlaybackResolution, error) {
	profileID := strings.TrimSpace(candidate.Attributes["profileId"])
	engines := usenetengine.EnabledEngines(settings, profileID)
	if len(engines) == 0 {
		return nil, nil
	}

	engineSettings := engines[0]
	engine, err := usenetengine.NewFromSettings(engineSettings, s.httpClient)
	if err != nil {
		return nil, fmt.Errorf("configure usenet engine %q: %w", engineSettings.Name, err)
	}

	category := strings.TrimSpace(engineSettings.Category)
	if candidateCategory := strings.TrimSpace(candidate.Attributes["category"]); candidateCategory != "" {
		category = candidateCategory
	}
	priority := strings.TrimSpace(engineSettings.Priority)

	submitNZB := nzbBytes
	submitFileName := fileName
	if strings.EqualFold(strings.TrimSpace(engineSettings.Type), "altmount") {
		submitNZB, submitFileName = prepareAltMountNZBSubmission(candidate, nzbBytes, fileName)
	}
	sourceNZBPath := strings.TrimSpace(submitFileName)
	fileSize := estimateNZBFileSize(submitNZB)
	reuseKey := externalUsenetReuseKey(engineSettings, submitNZB)
	hints := buildSelectionHintsFromCandidate(candidate, "")

	for {
		if res, ok := s.reuseExternalUsenetResolution(ctx, reuseKey, engineSettings, sourceNZBPath, fileSize); ok {
			if !externalResolutionConflictsWithTargetEpisode(res.WebDAVPath, candidate) {
				return res, nil
			}
			// The cached file was selected for another episode of the same
			// release (a season pack). Re-select inside the completed release
			// instead of resubmitting the NZB.
			log.Printf("[playback] external usenet cached resolution is for another episode; reselecting target=%q cached=%q", hints.TargetEpisodeCode, safeURLForLog(res.WebDAVPath))
			existingURL, found, err := s.findExistingExternalUsenetResolution(ctx, engineSettings, candidate, sourceNZBPath, hints)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, fmt.Errorf("%w: %s not found in completed release %q", ErrEpisodeNotInRelease, hints.TargetEpisodeCode, sourceNZBPath)
			}
			return &models.PlaybackResolution{
				WebDAVPath:    existingURL,
				HealthStatus:  "healthy",
				FileSize:      fileSize,
				SourceNZBPath: sourceNZBPath,
			}, nil
		}
		claimed, wait := s.claimExternalSubmission(reuseKey)
		if claimed {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
	defer s.releaseExternalSubmission(reuseKey)

	existingURL, ok, err := s.findExistingExternalUsenetResolution(ctx, engineSettings, candidate, sourceNZBPath, hints)
	if err != nil {
		return nil, err
	}
	if ok {
		log.Printf("[playback] external usenet existing resolution found before submit engine=%q type=%q fileName=%q streamURL=%q; skipping NZB submit", engineSettings.Name, engineSettings.Type, submitFileName, safeURLForLog(existingURL))
		return &models.PlaybackResolution{
			WebDAVPath:    existingURL,
			HealthStatus:  "healthy",
			FileSize:      fileSize,
			SourceNZBPath: sourceNZBPath,
		}, nil
	}

	log.Printf("[playback] external usenet resolve path selected engine=%q type=%q profileID=%q title=%q fileName=%q nzbHash=%q category=%q", engineSettings.Name, engineSettings.Type, profileID, strings.TrimSpace(candidate.Title), submitFileName, shortSHA256Bytes(submitNZB), category)
	log.Printf("[playback] submitting NZB to external usenet engine name=%q type=%q fileName=%q", engineSettings.Name, engineSettings.Type, submitFileName)
	submit, err := engine.SubmitNZB(ctx, usenetengine.SubmitRequest{
		FileName: submitFileName,
		NZB:      submitNZB,
		Category: category,
		Priority: priority,
	})
	if err != nil {
		return nil, fmt.Errorf("submit NZB to external usenet engine: %w", err)
	}

	queueID := s.externalNextID.Add(1)
	if queueID <= 0 {
		queueID = s.externalNextID.Add(1)
	}

	s.externalMu.Lock()
	existingExternalJobs := len(s.externalJobs)
	s.externalJobs[queueID] = &externalUsenetJob{
		ID:             queueID,
		EngineJobID:    submit.JobID,
		Engine:         engineSettings,
		SubmittedTitle: strings.TrimSpace(candidate.Title),
		SourceNZBPath:  sourceNZBPath,
		FileSize:       fileSize,
		CreatedAt:      time.Now(),
		LastStatus:     string(usenetengine.StatusQueued),
		ReuseKey:       reuseKey,
		Hints:          hints,
		Waiters:        1,
	}
	s.externalByKey[reuseKey] = queueID
	s.externalMu.Unlock()

	log.Printf("[playback] external usenet job queued queueID=%d engineJobID=%q engine=%q type=%q fileName=%q nzbHash=%q inMemoryJobsBefore=%d note=%q", queueID, submit.JobID, engine.Name(), engineSettings.Type, submitFileName, shortSHA256Bytes(submitNZB), existingExternalJobs, "external jobs are tracked in memory until completion; resolved NZB cache is not written on submit")
	return &models.PlaybackResolution{
		QueueID:       queueID,
		HealthStatus:  "queued",
		FileSize:      fileSize,
		SourceNZBPath: sourceNZBPath,
	}, nil
}
