package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/internal/importer"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/badstreams"
	"novastream/services/debrid"
	"novastream/services/indexer"
	"novastream/services/playback"
)

// resolveCandidates resolves the candidate source and returns the winning
// resolution together with the candidate and probe data the rest of the worker
// needs. In the default mode candidates are attempted sequentially in ranked
// order. With opts.concurrent enabled, the bounded source-aware scheduler races
// candidates and honors the configured settle policy. Deprioritized
// unknown-track results are a fallback only when nothing validates, and
// IsArticleUnavailable failures still mark bad streams. A streaming source is
// only paired with concurrent mode, allowing the first-ready search source to
// begin resolving while later sources are still feeding.
func (h *PrequeueHandler) resolveCandidates(ctx context.Context, prequeueID string, src prequeueCandidateSource, opts prequeueResolutionOptions) (prequeueResolutionChoice, error) {
	resolveStart := time.Now()

	process := func(raceCtx context.Context, i int, result models.NZBResult) (accepted *candidateResolution, deprioritized *candidateResolution, err error) {
		// Record the per-candidate attempt outcome + duration for the latency
		// tracker on every terminal path: probe
		// rejections and article-unavailable failures are the measurable signal.
		attemptStart := time.Now()
		defer func() {
			if h.latencyTracker == nil {
				return
			}
			switch {
			case accepted != nil:
				h.latencyTracker.NotePrequeueCandidate(prequeueID, prequeueCandidateAttempt(i, result, PrequeueCandidateAdopted, attemptStart))
			case deprioritized != nil:
				h.latencyTracker.NotePrequeueCandidate(prequeueID, prequeueCandidateAttempt(i, result, PrequeueCandidateDeprioritized, attemptStart))
			case err != nil && errors.Is(err, playback.ErrUsenetProbeRejected):
				h.latencyTracker.NotePrequeueCandidate(prequeueID, prequeueCandidateAttempt(i, result, PrequeueCandidateProbeRejected, attemptStart))
			case err != nil && importer.IsArticleUnavailable(err):
				h.latencyTracker.NotePrequeueCandidate(prequeueID, prequeueCandidateAttempt(i, result, PrequeueCandidateArticlesUnavailable, attemptStart))
			case err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
				h.latencyTracker.NotePrequeueCandidate(prequeueID, prequeueCandidateAttempt(i, result, PrequeueCandidateSuperseded, attemptStart))
			case err != nil:
				h.latencyTracker.NotePrequeueCandidate(prequeueID, prequeueCandidateAttempt(i, result, PrequeueCandidateFailed, attemptStart))
			}
		}()

		if parsedEp, mismatch := prequeueCandidateAbsoluteEpisodeMismatch(result, opts.targetEpisode); mismatch {
			log.Printf("[prequeue] Skipping result [%d] - episode %d doesn't match target (S%02dE%02d/abs:%d): %s",
				i, parsedEp, opts.targetEpisode.SeasonNumber, opts.targetEpisode.EpisodeNumber, opts.targetEpisode.AbsoluteEpisodeNumber, result.Title)
			return nil, nil, nil
		}

		h.updatePrequeueStageDetail(prequeueID, "resolving_candidate", result.Title)
		// Annotate a private clone of the attribute map: racing workers may outlive
		// the winner (aborting on the cancelled context), and the shared map must
		// never be written while other goroutines serialize the entry.
		annotated := result
		if annotated.Attributes != nil {
			cloned := make(map[string]string, len(annotated.Attributes)+1)
			for key, value := range annotated.Attributes {
				cloned[key] = value
			}
			annotated.Attributes = cloned
		}
		annotateResultProfile(&annotated, opts.userID)
		result = annotated

		resolution, resolveErr := h.playbackSvc.Resolve(raceCtx, result)
		if resolveErr == nil && resolution != nil && resolution.QueueID > 0 && strings.TrimSpace(resolution.WebDAVPath) == "" {
			queueID := resolution.QueueID
			if raceCtx.Err() == nil {
				h.updatePrequeueStageDetail(prequeueID, "waiting_provider", result.Title)
				resolution, resolveErr = h.waitForPlaybackQueue(raceCtx, prequeueID, queueID, result.Title)
			}
			if resolveErr != nil || resolution == nil || strings.TrimSpace(resolution.WebDAVPath) == "" {
				// Superseded, timed out or failed: release the engine job so a
				// loser stops downloading on the external usenet engine.
				h.abandonQueuedJob(queueID)
			}
		}
		if err := raceCtx.Err(); err != nil {
			return nil, nil, err
		}
		if resolveErr != nil || resolution == nil || resolution.WebDAVPath == "" {
			// A loser that was still mid-flight when a winner was adopted sees the
			// race context cancelled; label that as superseded rather than a
			// failed release so logs don't read like valid releases were skipped.
			if raceCtx.Err() != nil && (errors.Is(resolveErr, context.Canceled) || errors.Is(resolveErr, context.DeadlineExceeded)) {
				log.Printf("[prequeue] Result [%d] (%s) %s superseded by winner, aborting resolve: %v", i, result.ServiceType, result.Title, resolveErr)
				return nil, nil, resolveErr
			}
			if importer.IsArticleUnavailable(resolveErr) && h.badStreamsSvc != nil {
				provider := result.Attributes["provider"]
				if provider == "" {
					provider = result.Attributes["debridProvider"]
				}
				if _, markErr := h.badStreamsSvc.Mark(badstreams.MarkRequest{
					ReleaseName: result.Title,
					ServiceType: string(result.ServiceType),
					Provider:    provider,
					Reason:      "prequeue:usenet-articles-unavailable",
				}); markErr != nil {
					log.Printf("[prequeue] Failed to mark unavailable Usenet result bad for %s: %v", result.Title, markErr)
				} else {
					log.Printf("[prequeue] Marked unavailable Usenet result bad: %s", result.Title)
				}
			}
			if debrid.IsBlockedContentError(resolveErr) {
				log.Printf("[prequeue] Provider blocked selected file for result [%d] (%s) %s; trying next result: %v", i, result.ServiceType, result.Title, resolveErr)
			} else {
				log.Printf("[prequeue] Failed to resolve result [%d] (%s) %s: %v", i, result.ServiceType, result.Title, resolveErr)
			}
			return nil, nil, resolveErr
		}

		log.Printf("[prequeue] Resolved result [%d] (%s): %s -> %s", i, result.ServiceType, result.Title, requestsecurity.URLForLog(resolution.WebDAVPath))
		rememberStreamRelease(resolution.WebDAVPath, result)
		if isM2TSStreamPath(resolution.WebDAVPath) {
			m2tsErr := fmt.Errorf("prequeue excludes .m2ts streams: %s", resolution.WebDAVPath)
			log.Printf("[prequeue] Skipping result [%d] (%s) %s: %v", i, result.ServiceType, result.Title, m2tsErr)
			return nil, nil, m2tsErr
		}

		var probeResult *VideoFullResult
		var metadataResult *VideoMetadataResult
		h.updatePrequeueStageDetail(prequeueID, "validating_candidate", result.Title)

		// Every resolved prequeue candidate must expose a playable video track.
		// This probe is also reused below for HDR and track selection, so moving it
		// into candidate selection does not add work for the winning candidate.
		// Playback resolution may already carry a probe (pre-resolved scraper
		// results); reuse it instead of probing the same remote URL again.
		probeResult = resolution.Probe
		if probeResult != nil {
			log.Printf("[prequeue] Reusing probe returned by playback resolution for %s", result.Title)
		}

		// needsVideoTranscode: the client would get this candidate's video
		// transcoded (Avoid Video Transcoding puts it back).
		var needsVideoTranscode error
		if probeResult == nil && h.fullProber == nil && opts.copyVideo.active() && opts.copyVideo.strict {
			// Nothing can tell what the video is: with video transcoding
			// disabled, accepting it would cache an unchecked stream under the
			// restricted scope.
			log.Printf("[prequeue] Skipping %s for this client: no probe to check its video (video transcoding is disabled), trying next result", result.Title)
			return nil, nil, fmt.Errorf("no video probe to check copy playback")
		}
		if probeResult != nil || h.fullProber != nil {
			var probeErr error
			if probeResult == nil {
				probeResult, probeErr = probeResolvedCandidate(raceCtx, h.fullProber, resolution)
				if err := raceCtx.Err(); err != nil {
					return nil, nil, err
				}
				if probeErr != nil {
					if raceCtx.Err() != nil && (errors.Is(probeErr, context.Canceled) || errors.Is(probeErr, context.DeadlineExceeded)) {
						log.Printf("[prequeue] Result [%d] (%s) %s superseded by winner, aborting probe: %v", i, result.ServiceType, result.Title, probeErr)
						return nil, nil, probeErr
					}
					log.Printf("[prequeue] Probe check failed for %s: %v, trying next result", result.Title, probeErr)
					return nil, nil, probeErr
				}
			}
			if probeErr = validatePrequeueVideoProbe(probeResult); probeErr != nil {
				log.Printf("[prequeue] Unplayable probe result for %s: %v, trying next result", result.Title, probeErr)
				h.markBadPrequeueResult(result, resolution, "prequeue:metadata-probe-unplayable")
				return nil, nil, probeErr
			}
			if opts.copyVideo.active() {
				if copyErr := videoPlayableAsCopy(probeResult, opts.copyVideo); copyErr != nil {
					if opts.copyVideo.strict {
						log.Printf("[prequeue] Skipping %s for this client: %v (video transcoding is disabled), trying next result", result.Title, copyErr)
						return nil, nil, copyErr
					}
					// Avoid Video Transcoding: put back once every other check
					// has passed (below).
					needsVideoTranscode = copyErr
				}
			}
			if probeErr = validatePrequeueDuration(opts.mediaType, opts.targetEpisode, opts.runtimeMinutes, probeResult.Duration); probeErr != nil {
				log.Printf("[prequeue] Duration mismatch for %s: %v, trying next result", result.Title, probeErr)
				h.markBadPrequeueResult(result, resolution, "prequeue:duration-mismatch")
				return nil, nil, probeErr
			}
			if opts.needsDVCheck && probeResult != nil {
				if err := ValidateDVProfile(probeResult.DolbyVisionProfile, "hdr", probeResult.HasDolbyVision); err != nil {
					log.Printf("[prequeue] DV profile incompatible for %s: %v, trying next result", result.Title, err)
					return nil, nil, err
				}
				if probeResult.HasDolbyVision {
					log.Printf("[prequeue] DV profile %s compatible with 'hdr' policy", probeResult.DolbyVisionProfile)
				}
			}
		}

		if opts.needsUnknownTrackCheck && probeResult == nil && h.metadataProber != nil {
			metadata, probeErr := h.metadataProber.ProbeVideoMetadata(raceCtx, resolution.WebDAVPath)
			if err := raceCtx.Err(); err != nil {
				return nil, nil, err
			}
			if probeErr != nil {
				if raceCtx.Err() != nil && (errors.Is(probeErr, context.Canceled) || errors.Is(probeErr, context.DeadlineExceeded)) {
					log.Printf("[prequeue] Result [%d] (%s) %s superseded by winner, aborting metadata probe: %v", i, result.ServiceType, result.Title, probeErr)
					return nil, nil, probeErr
				}
				log.Printf("[prequeue] Track metadata probe failed for %s: %v, trying next result", result.Title, probeErr)
				return nil, nil, probeErr
			}
			metadataResult = metadata
		}
		if err := raceCtx.Err(); err != nil {
			return nil, nil, err
		}

		if opts.needsUnknownTrackCheck {
			var audioStreams []AudioStreamInfo
			var subtitleStreams []SubtitleStreamInfo
			if probeResult != nil {
				audioStreams = probeResult.AudioStreams
				subtitleStreams = probeResult.SubtitleStreams
			} else if metadataResult != nil {
				audioStreams = metadataResult.AudioStreams
				subtitleStreams = metadataResult.SubtitleStreams
			} else {
				log.Printf("[prequeue] Unknown track policy %q enabled but no track prober is available; keeping result %q", opts.unknownTrackPolicy, result.Title)
			}

			if probeResult != nil || metadataResult != nil {
				if rejected, reason := unknownTrackPolicyRejects(opts.unknownTrackPolicy, audioStreams, subtitleStreams); rejected {
					log.Printf("[prequeue] Result [%d] deprioritized by unknown track policy %q: %s; trying next result: %s", i, opts.unknownTrackPolicy, reason, result.Title)
					return nil, &candidateResolution{result: result, index: i, resolution: resolution, probeResult: probeResult, metadataResult: metadataResult, migrationSnapshot: src.Snapshot()}, nil
				}
			}
		}

		if needsVideoTranscode != nil {
			// The best candidate the client plays as it is wins; this one
			// plays, transcoded, if none does.
			log.Printf("[prequeue] Result [%d] put back for this client: %v; trying next result: %s", i, needsVideoTranscode, result.Title)
			return nil, &candidateResolution{result: result, index: i, resolution: resolution, probeResult: probeResult, metadataResult: metadataResult, migrationSnapshot: src.Snapshot(), putBack: true}, nil
		}
		return &candidateResolution{result: result, index: i, resolution: resolution, probeResult: probeResult, metadataResult: metadataResult, migrationSnapshot: src.Snapshot()}, nil, nil
	}

	resolutionWidth := prequeueResolutionWidth(opts.concurrent)
	settleWindow := time.Duration(0)
	endEarly := true
	resolutionMode := "sequential"
	if opts.concurrent {
		settleWindow, endEarly = h.resolutionRacePolicy()
		resolutionMode = "concurrent"
	}
	log.Printf("[prequeue] TIMING: starting %s candidate resolution (width=%d, elapsed: %v)", resolutionMode, resolutionWidth, time.Since(resolveStart))
	// Publish the in-flight window as 1-based candidate numbers. During the race
	// only this publisher owns numeric progress; worker updates carry stage and
	// release detail only, so the UI can render "trying streams X–Y of Z". The
	// total is the source's fed count, which grows while a feeder is still
	// publishing debrid results behind an in-flight usenet race.
	reportProgress := func(inFlightMin, inFlightMax int) {
		total := src.Total()
		if inFlightMin < 0 || total == 0 {
			h.updatePrequeueRaceProgress(prequeueID, 0, 0, total)
			return
		}
		h.updatePrequeueRaceProgress(prequeueID, inFlightMin+1, inFlightMax+1, total)
	}
	var raceOpts []raceOption
	if opts.copyVideo.active() && !opts.copyVideo.strict {
		// Like the Jellyfin bridge's Auto: a few candidates, not every one,
		// are tried for one the client plays without video transcoding.
		raceOpts = append(raceOpts, withPutBackBudget(prequeueMaxPutBacks, prequeuePutBackWait))
	}
	winner, usedFallback, raceErr := racePrequeueResolutions(ctx, src, resolutionWidth, process, reportProgress, settleWindow, endEarly, raceOpts...)
	if winner == nil {
		return prequeueResolutionChoice{}, raceErr
	}
	if usedFallback {
		// The fallback candidate was recorded as deprioritized when it completed;
		// it is now the winner — flip the attempt outcome so samples read truthfully.
		if h.latencyTracker != nil {
			h.latencyTracker.MarkPrequeueCandidateAdopted(prequeueID, winner.index+1)
		}
		log.Printf("[prequeue] All fully known candidates failed or were unavailable; using the first deprioritized result: %s", winner.result.Title)
	} else {
		log.Printf("[prequeue] TIMING: resolved (took: %v, total elapsed: %v)", time.Since(resolveStart), time.Since(opts.workerStart))
	}
	return prequeueResolutionChoice{
		resolution:          winner.resolution,
		selectedResult:      &winner.result,
		selectedResultIndex: winner.index,
		probeResult:         winner.probeResult,
		metadataResult:      winner.metadataResult,
		migrationCandidates: winner.migrationSnapshot,
	}, nil
}

// resolutionRacePolicy returns the configured grace window and end-early flag.
// Zero means no grace; a positive value bounds how long a better-ranked
// candidate may keep racing after the first validation. These defaults only
// affect callers that explicitly select concurrent resolution.
func (h *PrequeueHandler) resolutionRacePolicy() (settle time.Duration, endEarly bool) {
	if h == nil || h.configManager == nil {
		return time.Duration(prequeueResolutionSettleWindowDefault) * time.Millisecond, prequeueResolutionEndRaceEarlyDefault
	}
	s, err := h.configManager.Load()
	if err != nil {
		log.Printf("[prequeue] failed to load settings for resolution race policy: %v", err)
		return time.Duration(prequeueResolutionSettleWindowDefault) * time.Millisecond, prequeueResolutionEndRaceEarlyDefault
	}
	return time.Duration(s.Streaming.ResolutionSettleWindowMs) * time.Millisecond, s.Streaming.ResolutionEndRaceEarly
}

// markBadPrequeueResult records a bad-stream entry for a candidate that passed
// resolution but failed probe validation.
func (h *PrequeueHandler) markBadPrequeueResult(result models.NZBResult, resolution *models.PlaybackResolution, reason string) {
	if h.badStreamsSvc == nil {
		return
	}
	provider := result.Attributes["provider"]
	if provider == "" {
		provider = result.Attributes["debridProvider"]
	}
	sourcePath := ""
	if resolution != nil {
		sourcePath = resolution.WebDAVPath
	}
	if _, markErr := h.badStreamsSvc.Mark(badstreams.MarkRequest{
		ReleaseName: result.Title,
		ServiceType: string(result.ServiceType),
		Provider:    provider,
		SourcePath:  sourcePath,
		Reason:      reason,
	}); markErr != nil {
		log.Printf("[prequeue] Failed to mark probe result bad for %s: %v", result.Title, markErr)
	}
}

func (h *PrequeueHandler) updatePrequeueProgress(prequeueID, stage, detail string, current, total int) {
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.ProgressStage = stage
		e.ProgressDetail = detail
		e.ProgressCurrent = current
		e.ProgressTotal = total
	})
}

// updatePrequeueStageDetail publishes only the per-candidate stage and detail
// (the release being worked on) without numeric progress, which the racing
// resolution phase owns.
func (h *PrequeueHandler) updatePrequeueStageDetail(prequeueID, stage, detail string) {
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.ProgressStage = stage
		e.ProgressDetail = detail
	})
}

// updatePrequeueRaceProgress publishes the in-flight candidate window (1-based
// min/max) during the bounded-resolution race. Current/Max stay monotonically
// truthful: with 4 workers this reads e.g. min=1 max=4 while candidates 1–4 are
// being tried concurrently.
func (h *PrequeueHandler) updatePrequeueRaceProgress(prequeueID string, minCurrent, maxCurrent, total int) {
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.ProgressCurrentMin = minCurrent
		e.ProgressCurrentMax = maxCurrent
		e.ProgressCurrent = maxCurrent
		e.ProgressTotal = total
	})
}

func logPrequeueCandidateList(scoredResults []models.ScoredNZBResult, source string) {
	limit := len(scoredResults)
	log.Printf("[prequeue] candidate decision list (%s): showing all %d result(s); score is explanatory, order follows ranking priorities", source, limit)
	for i := 0; i < limit; i++ {
		result := scoredResults[i]
		badStream := strings.Contains(strings.ToLower(result.FilterReason), "marked bad stream")
		log.Printf("[prequeue] candidate #%d title=%q provider=%q service=%q status=%q sourceCacheStatus=%q badStream=%v score=%d languages=%q ranking=%+v reason=%q",
			i+1,
			result.Title,
			result.Indexer,
			result.ServiceType,
			result.FilterStatus,
			result.Attributes["sourceCacheStatus"],
			badStream,
			result.TotalScore,
			result.Attributes["languages"],
			result.ScoreBreakdown,
			result.FilterReason,
		)
	}
}

// searchCombinedPrequeueCandidates preserves the original prequeue search
// semantics: all enabled sources complete, their results are ranked together,
// and the final cap is applied only after filtering and global ranking. The
// returned slice is also the complete ordered migration candidate list.
func combinedPrequeueSearchOptions(opts indexer.SearchOptions) indexer.SearchOptions {
	return indexer.SearchOptions{
		TitleID:               opts.TitleID,
		Query:                 opts.Query,
		Categories:            opts.Categories,
		IMDBID:                opts.IMDBID,
		TVDBID:                opts.TVDBID,
		AlternateTitles:       append([]string(nil), opts.AlternateTitles...),
		MediaType:             opts.MediaType,
		Year:                  opts.Year,
		CountryCode:           opts.CountryCode,
		OriginalLanguage:      opts.OriginalLanguage,
		UserID:                opts.UserID,
		ClientID:              opts.ClientID,
		AdaptiveThroughput:    opts.AdaptiveThroughput,
		EpisodeResolver:       opts.EpisodeResolver,
		TotalSeriesEpisodes:   opts.TotalSeriesEpisodes,
		AbsoluteEpisodeNumber: opts.AbsoluteEpisodeNumber,
		IsAnime:               opts.IsAnime,
		IsDaily:               opts.IsDaily,
		TargetAirDate:         opts.TargetAirDate,
		EpisodeAirYear:        opts.EpisodeAirYear,
		EpisodeTitle:          opts.EpisodeTitle,
		SeasonPremiereYear:    opts.SeasonPremiereYear,
		EpisodeReleased:       opts.EpisodeReleased,
		RuntimeMinutes:        opts.RuntimeMinutes,
		QualityPreset:         opts.QualityPreset,
		IncludeFiltered:       true,
		IncludeScoreBreakdown: true,
	}
}
