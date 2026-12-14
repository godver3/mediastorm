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
	"novastream/models"
	"novastream/services/usenetengine"
)

func (s *Service) reuseExternalUsenetResolution(ctx context.Context, reuseKey string, engine config.UsenetEngineSettings, sourceNZBPath string, fileSize int64) (*models.PlaybackResolution, bool) {
	now := time.Now()
	s.externalMu.Lock()
	if cached := s.externalReady[reuseKey]; cached != nil {
		if now.Sub(cached.ResolvedAt) <= externalResolutionCacheTTL {
			resolution := cached.Resolution
			s.externalMu.Unlock()
			if s.externalWebDAVURLExists(ctx, engine, resolution.WebDAVPath) {
				resolution.QueueID = 0
				log.Printf("[playback] external usenet completed resolution cache hit reuseKey=%q sourceNZB=%q streamURL=%q", shortHash(reuseKey), sourceNZBPath, safeURLForLog(resolution.WebDAVPath))
				return &resolution, true
			}
			s.externalMu.Lock()
			if current := s.externalReady[reuseKey]; current == cached {
				delete(s.externalReady, reuseKey)
			}
			s.externalMu.Unlock()
			log.Printf("[playback] external usenet completed resolution cache stale reuseKey=%q sourceNZB=%q", shortHash(reuseKey), sourceNZBPath)
			return nil, false
		}
		delete(s.externalReady, reuseKey)
	}
	if queueID := s.externalByKey[reuseKey]; queueID > 0 {
		if job := s.externalJobs[queueID]; job != nil {
			job.Waiters++
			resolution := &models.PlaybackResolution{
				QueueID:       queueID,
				HealthStatus:  firstNonEmpty(job.LastStatus, string(usenetengine.StatusQueued)),
				FileSize:      firstPositiveInt64(job.FileSize, fileSize),
				SourceNZBPath: firstNonEmpty(job.SourceNZBPath, sourceNZBPath),
			}
			s.externalMu.Unlock()
			log.Printf("[playback] external usenet active job reused reuseKey=%q queueID=%d engineJobID=%q sourceNZB=%q", shortHash(reuseKey), queueID, job.EngineJobID, resolution.SourceNZBPath)
			return resolution, true
		}
		delete(s.externalByKey, reuseKey)
	}
	s.externalMu.Unlock()
	return nil, false
}

func (s *Service) claimExternalSubmission(reuseKey string) (bool, <-chan struct{}) {
	s.externalMu.Lock()
	defer s.externalMu.Unlock()
	if wait := s.externalClaims[reuseKey]; wait != nil {
		return false, wait
	}
	wait := make(chan struct{})
	s.externalClaims[reuseKey] = wait
	return true, wait
}

func (s *Service) releaseExternalSubmission(reuseKey string) {
	s.externalMu.Lock()
	wait := s.externalClaims[reuseKey]
	delete(s.externalClaims, reuseKey)
	if wait != nil {
		close(wait)
	}
	s.externalMu.Unlock()
}

func (s *Service) rememberExternalResolution(job *externalUsenetJob, resolution *models.PlaybackResolution) {
	if job == nil || resolution == nil || strings.TrimSpace(resolution.WebDAVPath) == "" {
		return
	}
	copyResolution := *resolution
	entry := &externalResolvedResult{Resolution: copyResolution, ResolvedAt: time.Now()}
	s.externalMu.Lock()
	s.externalDone[job.ID] = entry
	if job.ReuseKey != "" {
		s.externalReady[job.ReuseKey] = entry
	}
	s.externalMu.Unlock()
}

// ResolveExternalUsenetForProbe resolves an external-engine Usenet candidate to
// the same WebDAV stream URL used for playback, without creating a playback
// queue item. The returned authHeader is suitable for ffprobe's -headers flag.
func (s *Service) ResolveExternalUsenetForProbe(ctx context.Context, candidate models.NZBResult, nzbBytes []byte, fileName string) (streamURL string, authHeader string, handled bool, err error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return "", "", false, fmt.Errorf("load settings: %w", err)
	}
	profileID := strings.TrimSpace(candidate.Attributes["profileId"])
	engines := usenetengine.EnabledEngines(settings, profileID)
	if len(engines) == 0 {
		return "", "", false, nil
	}

	engineSettings := engines[0]
	engine, err := usenetengine.NewFromSettings(engineSettings, s.httpClient)
	if err != nil {
		return "", "", true, fmt.Errorf("configure usenet engine %q: %w", engineSettings.Name, err)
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
	hints := buildSelectionHintsFromCandidate(candidate, "")

	existingURL, ok, err := s.findExistingExternalUsenetResolution(ctx, engineSettings, candidate, sourceNZBPath, hints)
	if err != nil {
		return "", "", true, err
	}
	if ok {
		log.Printf("[playback] external usenet probe existing resolution found engine=%q type=%q fileName=%q streamURL=%q", engineSettings.Name, engineSettings.Type, submitFileName, safeURLForLog(existingURL))
		return existingURL, externalWebDAVAuthHeader(engineSettings), true, nil
	}

	log.Printf("[playback] external usenet probe submitting NZB engine=%q type=%q profileID=%q title=%q fileName=%q nzbHash=%q category=%q", engineSettings.Name, engineSettings.Type, profileID, strings.TrimSpace(candidate.Title), submitFileName, shortSHA256Bytes(submitNZB), category)
	submit, err := engine.SubmitNZB(ctx, usenetengine.SubmitRequest{
		FileName: submitFileName,
		NZB:      submitNZB,
		Category: category,
		Priority: priority,
	})
	if err != nil {
		return "", "", true, fmt.Errorf("submit NZB to external usenet engine: %w", err)
	}

	timeout := 300 * time.Second
	if engineSettings.TimeoutSeconds > 0 {
		timeout = time.Duration(engineSettings.TimeoutSeconds) * time.Second
	}
	pollInterval := 2 * time.Second
	if engineSettings.PollIntervalSeconds > 0 {
		pollInterval = time.Duration(engineSettings.PollIntervalSeconds) * time.Second
	}

	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	// The probe owns this job outright: if it exits without a stream URL
	// (superseded, timed out, failed), cancel the job on the engine.
	defer func() {
		if streamURL == "" {
			go s.deleteEngineJob(engineSettings, submit.JobID, fmt.Sprintf("probe abandoned title=%q", strings.TrimSpace(candidate.Title)))
		}
	}()

	for {
		status, statusErr := engine.Status(pollCtx, submit.JobID)
		if statusErr != nil {
			return "", "", true, fmt.Errorf("poll external usenet engine: %w", statusErr)
		}
		if status == nil {
			status = &usenetengine.JobStatus{JobID: submit.JobID, Status: usenetengine.StatusUnknown}
		}

		statusFileName := strings.TrimSpace(status.FileName)
		statusFileNameMatchesSubmission := statusFileName == "" || externalReleaseNameMatchesSubmitted(statusFileName, strings.TrimSpace(candidate.Title), sourceNZBPath)
		log.Printf("[playback] external usenet probe status engineJobID=%q engine=%q type=%q status=%q rawStatus=%q title=%q sourceNZB=%q statusFileName=%q output=%q", submit.JobID, engineSettings.Name, engineSettings.Type, status.Status, status.RawStatus, strings.TrimSpace(candidate.Title), sourceNZBPath, statusFileName, status.OutputPath)

		switch status.Status {
		case usenetengine.StatusFailed:
			errMsg := strings.TrimSpace(status.Error)
			if errMsg == "" {
				errMsg = strings.TrimSpace(status.RawStatus)
			}
			if errMsg == "" {
				errMsg = "external usenet engine reported failure"
			}
			return "", "", true, fmt.Errorf("%w: %s", ErrQueueItemFailed, errMsg)
		case usenetengine.StatusCompleted:
			if statusFileNameMatchesSubmission && externalOutputPathMatchesSubmitted(engineSettings.Type, status.OutputPath, strings.TrimSpace(candidate.Title), sourceNZBPath) {
				resolvedURL, resolveErr := s.resolveExternalWebDAVStream(pollCtx, engineSettings, status.OutputPath, hints)
				if resolveErr != nil {
					return "", "", true, resolveErr
				}
				if resolvedURL != "" {
					return resolvedURL, externalWebDAVAuthHeader(engineSettings), true, nil
				}
			}
			fallbackURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(pollCtx, engineSettings, strings.TrimSpace(candidate.Title), sourceNZBPath, hints)
			if fallbackErr != nil {
				return "", "", true, fallbackErr
			}
			if ok {
				return fallbackURL, externalWebDAVAuthHeader(engineSettings), true, nil
			}
		default:
			fallbackURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(pollCtx, engineSettings, strings.TrimSpace(candidate.Title), sourceNZBPath, hints)
			// A still-running job may not have written the target episode yet.
			if fallbackErr != nil && !errors.Is(fallbackErr, ErrEpisodeNotInRelease) {
				return "", "", true, fallbackErr
			}
			if ok && fallbackErr == nil {
				return fallbackURL, externalWebDAVAuthHeader(engineSettings), true, nil
			}
		}

		select {
		case <-pollCtx.Done():
			return "", "", true, fmt.Errorf("external usenet probe timed out waiting for completion: %w", pollCtx.Err())
		case <-ticker.C:
		}
	}
}

func (s *Service) externalQueueStatus(ctx context.Context, queueID int64) (*models.PlaybackResolution, bool, error) {
	s.externalMu.Lock()
	job := s.externalJobs[queueID]
	completed := s.externalDone[queueID]
	if completed != nil && time.Since(completed.ResolvedAt) > externalResolutionCacheTTL {
		delete(s.externalDone, queueID)
		completed = nil
	}
	s.externalMu.Unlock()
	if job == nil {
		if completed != nil {
			res := completed.Resolution
			return &res, true, nil
		}
		return nil, false, nil
	}

	engine, err := usenetengine.NewFromSettings(job.Engine, s.httpClient)
	if err != nil {
		return nil, true, fmt.Errorf("configure usenet engine %q: %w", job.Engine.Name, err)
	}
	status, err := engine.Status(ctx, job.EngineJobID)
	if err != nil {
		s.rememberExternalJobError(queueID, err)
		// A status request can fail transiently while the engine continues
		// processing the submitted NZB. Returning the error makes prequeue treat
		// the candidate as failed and submit the next release, which can leave
		// several live jobs resolving to duplicate WebDAV entries. Keep the
		// existing job pending; only an explicit terminal failure status below
		// should allow candidate fallback.
		log.Printf("[playback] external usenet status poll failed; keeping existing job pending queueID=%d engineJobID=%q engine=%q type=%q error=%v",
			queueID, job.EngineJobID, job.Engine.Name, job.Engine.Type, err)
		return &models.PlaybackResolution{
			QueueID:       queueID,
			HealthStatus:  firstNonEmpty(job.LastStatus, "processing"),
			FileSize:      job.FileSize,
			SourceNZBPath: strings.TrimSpace(job.SourceNZBPath),
		}, true, nil
	}
	if status == nil {
		status = &usenetengine.JobStatus{JobID: job.EngineJobID, Status: usenetengine.StatusUnknown}
	}

	health := externalHealthStatus(status.Status)
	fileSize := firstPositiveInt64(status.SizeBytes, job.FileSize)
	sourceNZBPath := strings.TrimSpace(job.SourceNZBPath)
	if sourceNZBPath == "" {
		sourceNZBPath = strings.TrimSpace(status.FileName)
	}
	statusFileName := strings.TrimSpace(status.FileName)
	statusFileNameMatchesSubmission := statusFileName == "" || externalStatusFileNameMatchesSubmission(job.Engine.Type, statusFileName, job.SubmittedTitle, sourceNZBPath)
	log.Printf("[playback] external usenet status queueID=%d engineJobID=%q engine=%q type=%q status=%q rawStatus=%q submitted=%q sourceNZB=%q statusFileName=%q output=%q fileSize=%d", queueID, job.EngineJobID, job.Engine.Name, job.Engine.Type, status.Status, status.RawStatus, job.SubmittedTitle, sourceNZBPath, statusFileName, status.OutputPath, fileSize)

	unknownFor := time.Duration(0)
	s.externalMu.Lock()
	if existing := s.externalJobs[queueID]; existing != nil {
		if status.Status == usenetengine.StatusUnknown {
			if existing.UnknownSince.IsZero() {
				existing.UnknownSince = time.Now()
			}
			unknownFor = time.Since(existing.UnknownSince)
		} else {
			existing.UnknownSince = time.Time{}
		}
		existing.LastStatus = health
		existing.LastError = status.Error
		if fileSize > 0 {
			existing.FileSize = fileSize
		}
		if statusFileName != "" && statusFileNameMatchesSubmission {
			existing.SourceNZBPath = statusFileName
		}
	}
	s.externalMu.Unlock()

	if unknownFor > externalUnknownJobGrace {
		log.Printf("[playback] external usenet job lost by engine queueID=%d engineJobID=%q engine=%q unknownFor=%s; dropping job so the next attempt resubmits",
			queueID, job.EngineJobID, job.Engine.Name, unknownFor.Round(time.Second))
		s.deleteExternalJob(queueID)
		return nil, true, fmt.Errorf("%w: engine %q no longer reports job %s", ErrQueueItemFailed, job.Engine.Name, job.EngineJobID)
	}

	switch status.Status {
	case usenetengine.StatusFailed:
		errMsg := strings.TrimSpace(status.Error)
		if errMsg == "" {
			errMsg = strings.TrimSpace(status.RawStatus)
		}
		if errMsg == "" {
			errMsg = "external usenet engine reported failure"
		}
		s.deleteExternalJob(queueID)
		return nil, true, fmt.Errorf("%w: %s", ErrQueueItemFailed, errMsg)
	case usenetengine.StatusCompleted:
		if !statusFileNameMatchesSubmission {
			log.Printf("[playback] external usenet status filename mismatch queueID=%d engineJobID=%q submitted=%q sourceNZB=%q statusFileName=%q; ignoring status filename",
				queueID, job.EngineJobID, job.SubmittedTitle, sourceNZBPath, statusFileName)
		}
		streamURL := ""
		if statusFileNameMatchesSubmission && externalOutputPathMatchesSubmitted(job.Engine.Type, status.OutputPath, job.SubmittedTitle, sourceNZBPath) {
			var urlErr error
			streamURL, urlErr = s.resolveExternalWebDAVStream(ctx, job.Engine, status.OutputPath, job.Hints)
			if urlErr != nil {
				return nil, true, urlErr
			}
		}
		if streamURL == "" {
			log.Printf("[playback] external usenet completed output not bound to submitted release queueID=%d engineJobID=%q submitted=%q sourceNZB=%q statusFileName=%q output=%q; probing exact WebDAV fallback",
				queueID, job.EngineJobID, job.SubmittedTitle, sourceNZBPath, statusFileName, status.OutputPath)
			if fallbackURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(ctx, job.Engine, job.SubmittedTitle, sourceNZBPath, job.Hints); fallbackErr != nil {
				return nil, true, fallbackErr
			} else if ok {
				log.Printf("[playback] external usenet completed via fallback queueID=%d engineJobID=%q sourceNZB=%q streamURL=%q; deleting in-memory job without writing resolved NZB cache", queueID, job.EngineJobID, sourceNZBPath, safeURLForLog(fallbackURL))
				resolution := &models.PlaybackResolution{
					QueueID:       queueID,
					WebDAVPath:    fallbackURL,
					HealthStatus:  "healthy",
					FileSize:      fileSize,
					SourceNZBPath: sourceNZBPath,
				}
				s.rememberExternalResolution(job, resolution)
				s.deleteExternalJob(queueID)
				return resolution, true, nil
			}
			return &models.PlaybackResolution{
				QueueID:       queueID,
				HealthStatus:  "processing",
				FileSize:      fileSize,
				SourceNZBPath: sourceNZBPath,
			}, true, nil
		}
		log.Printf("[playback] external usenet completed queueID=%d engineJobID=%q sourceNZB=%q streamURL=%q; deleting in-memory job without writing resolved NZB cache", queueID, job.EngineJobID, sourceNZBPath, safeURLForLog(streamURL))
		resolution := &models.PlaybackResolution{
			QueueID:       queueID,
			WebDAVPath:    streamURL,
			HealthStatus:  "healthy",
			FileSize:      fileSize,
			SourceNZBPath: sourceNZBPath,
		}
		s.rememberExternalResolution(job, resolution)
		s.deleteExternalJob(queueID)
		return resolution, true, nil
	default:
		// A still-running job may not have written the target episode yet, so
		// a pack without it is not terminal here.
		if streamURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(ctx, job.Engine, job.SubmittedTitle, sourceNZBPath, job.Hints); fallbackErr != nil && !errors.Is(fallbackErr, ErrEpisodeNotInRelease) {
			return nil, true, fallbackErr
		} else if ok && fallbackErr == nil {
			log.Printf("[playback] external usenet fallback found before terminal status queueID=%d engineJobID=%q sourceNZB=%q streamURL=%q; deleting in-memory job without writing resolved NZB cache", queueID, job.EngineJobID, sourceNZBPath, safeURLForLog(streamURL))
			resolution := &models.PlaybackResolution{
				QueueID:       queueID,
				WebDAVPath:    streamURL,
				HealthStatus:  "healthy",
				FileSize:      fileSize,
				SourceNZBPath: sourceNZBPath,
			}
			s.rememberExternalResolution(job, resolution)
			s.deleteExternalJob(queueID)
			return resolution, true, nil
		}
		return &models.PlaybackResolution{
			QueueID:       queueID,
			HealthStatus:  health,
			FileSize:      fileSize,
			SourceNZBPath: sourceNZBPath,
		}, true, nil
	}
}

func externalReleaseNameMatchesSubmitted(value, submittedTitle, sourceNZBPath string) bool {
	candidate := externalReleaseName(value)
	if candidate == "" {
		return false
	}
	for _, releaseName := range externalFallbackReleaseNames(submittedTitle, sourceNZBPath) {
		if strings.EqualFold(candidate, releaseName) {
			return true
		}
	}
	return false
}

func externalStatusFileNameMatchesSubmission(engineType, value, submittedTitle, sourceNZBPath string) bool {
	if externalReleaseNameMatchesSubmitted(value, submittedTitle, sourceNZBPath) {
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(engineType), "altmount") {
		return false
	}
	base := path.Base(strings.TrimSpace(value))
	stripped := altMountJobPrefixPattern.ReplaceAllString(base, "")
	return stripped != base && externalReleaseNameMatchesSubmitted(stripped, submittedTitle, sourceNZBPath)
}
