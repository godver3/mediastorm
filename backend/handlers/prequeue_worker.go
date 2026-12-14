package handlers

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/indexer"
	"novastream/services/playback"
	"novastream/utils/filter"
)

// runPrequeueWorker runs the prequeue background task. Interactive prequeues
// honor Resolve First Ready Source; scheduled pre-warm workers always wait for
// the complete globally ranked candidate set before resolving.
func (h *PrequeueHandler) runPrequeueWorker(prequeueID, titleID, titleName, imdbID, mediaType string, year int, userID, clientID, qualityPreset string, throughput *models.AdaptiveThroughputContext, targetEpisode *models.EpisodeReference, startOffset float64, skipHLS bool, workerMode prequeueWorkerMode) {
	// Create cancellable context
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	// Store cancel func for potential cancellation
	h.store.SetCancelFunc(prequeueID, cancel)

	workerStart := time.Now()
	log.Printf("[prequeue] TIMING: worker started for %s (title=%q)", prequeueID, titleName)

	// Update status to searching
	if !h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.Status = playback.PrequeueStatusSearching
		e.ProgressStage = "metadata"
		e.ProgressDetail = ""
		e.ProgressCurrent = 0
		e.ProgressTotal = 0
	}) {
		log.Printf("[prequeue] Worker stopped before search because entry %s was replaced", prequeueID)
		return
	}

	// Create episode resolver for TV shows to enable accurate pack size filtering
	// Also lookup absolute episode number, daily show info, and anime detection if not provided
	var episodeResolver *filter.SeriesEpisodeResolver
	var isDaily bool
	var isAnime bool
	var targetAirDate string
	var episodeAirYear int
	var episodeTitle string
	var seasonPremiereYear int
	var episodeReleased bool
	var countryCode string
	var originalLanguage string
	var tvdbID int64
	var seriesRuntime int
	var alternateTitles []string
	if mediaType == "series" && h.metadataSvc != nil {
		seriesMeta := h.createEpisodeResolverAndLookupAbsoluteEp(ctx, titleID, titleName, year, imdbID, targetEpisode)
		episodeResolver = seriesMeta.EpisodeResolver
		targetEpisode = seriesMeta.TargetEpisode
		isDaily = seriesMeta.IsDaily
		isAnime = seriesMeta.IsAnime
		targetAirDate = seriesMeta.TargetAirDate
		episodeAirYear = seriesMeta.EpisodeAirYear
		episodeTitle = seriesMeta.EpisodeTitle
		seasonPremiereYear = seriesMeta.SeasonPremiereYear
		episodeReleased = seriesMeta.EpisodeReleased
		countryCode = seriesMeta.CountryCode
		originalLanguage = seriesMeta.OriginalLanguage
		tvdbID = seriesMeta.TVDBID
		seriesRuntime = seriesMeta.RuntimeMinutes
		if imdbID == "" && seriesMeta.IMDBID != "" {
			imdbID = seriesMeta.IMDBID
			log.Printf("[prequeue] Populated IMDb ID %s from series metadata", imdbID)
		}
		if year == 0 && seriesMeta.Year > 0 {
			year = seriesMeta.Year
			log.Printf("[prequeue] Populated year %d from series metadata", year)
		}
		h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
			e.TargetEpisode = targetEpisode
			e.Year = year
		})
		if episodeResolver != nil {
			log.Printf("[prequeue] Episode resolver created: %d total episodes, %d seasons", episodeResolver.TotalEpisodes, len(episodeResolver.SeasonEpisodeCounts))
		}
		if targetEpisode != nil && targetEpisode.AbsoluteEpisodeNumber > 0 {
			log.Printf("[prequeue] Target episode S%02dE%02d has absolute episode number: %d",
				targetEpisode.SeasonNumber, targetEpisode.EpisodeNumber, targetEpisode.AbsoluteEpisodeNumber)
		}
	}

	// Build the search query after metadata normalization. This keeps anime absolute-number
	// requests like S23E1162 from being treated as literal season/episode query text.
	query := h.buildSearchQuery(titleName, mediaType, targetEpisode)
	if query == "" {
		h.failPrequeue(prequeueID, "failed to build search query")
		return
	}

	log.Printf("[prequeue] TIMING: search starting with query: %q (elapsed: %v)", query, time.Since(workerStart))
	h.updatePrequeueProgress(prequeueID, "searching", query, 0, 0)

	// Runtime feeds quality preset size limits and preferred sizes.
	runtimeMinutes := 0
	if targetEpisode != nil && targetEpisode.RuntimeMinutes > 0 {
		runtimeMinutes = targetEpisode.RuntimeMinutes
	} else if seriesRuntime > 0 {
		// No runtime for the episode: a typical one of its season, as a
		// search does, so size limits agree between the two.
		runtimeMinutes = seriesRuntime
	}

	movieRuntimeMinutes := 0
	// For movies, check if the movie is anime by looking at genres
	if mediaType == "movie" && h.movieMetadataSvc != nil {
		movieQuery := models.MovieDetailsQuery{
			TitleID: titleID,
			Name:    titleName,
			Year:    year,
			IMDBID:  imdbID,
		}
		if movieTitle, err := h.movieMetadataSvc.MovieInfo(ctx, movieQuery); err == nil && movieTitle != nil {
			countryCode = strings.TrimSpace(movieTitle.CountryCode)
			movieTitle = withOriginalLanguage(ctx, h.movieMetadataSvc, movieTitle)
			originalLanguage = movieTitle.OriginalLanguage
			if movieTitle.RuntimeMinutes > 0 {
				runtimeMinutes = movieTitle.RuntimeMinutes
				movieRuntimeMinutes = movieTitle.RuntimeMinutes
			}
			alternateTitles = hydratedMovieSearchTitles(movieTitle)
			if logAnimeDecision("", movieTitle) {
				isAnime = true
				log.Printf("[prequeue] Movie %q is anime (genres=%v originalName=%q language=%q) - applying anime language preferences",
					titleName, movieTitle.Genres, movieTitle.OriginalName, movieTitle.OriginalLanguage)
			}
		}
	}

	// Use the same search path as the regular search UI: wait for all sources
	// (debrid + usenet), combine, rank, and return a single ordered list.
	searchOpts := indexer.SearchOptions{
		TitleID:            titleID,
		Query:              query,
		MaxResults:         50,
		MediaType:          mediaType,
		IMDBID:             imdbID,
		TVDBID:             tvdbID,
		AlternateTitles:    alternateTitles,
		Year:               year,
		CountryCode:        countryCode,
		OriginalLanguage:   originalLanguage,
		UserID:             userID,
		ClientID:           clientID,
		AdaptiveThroughput: throughput,
		EpisodeResolver:    episodeResolver,
		IsDaily:            isDaily,
		IsAnime:            isAnime,
		TargetAirDate:      targetAirDate,
		EpisodeAirYear:     episodeAirYear,
		EpisodeTitle:       episodeTitle,
		SeasonPremiereYear: seasonPremiereYear,
		EpisodeReleased:    episodeReleased,
		RuntimeMinutes:     runtimeMinutes,
		QualityPreset:      qualityPreset,
		// Concurrent resolution derives its bulk-attempt buckets from the
		// effective Result Order. The indexer remains the source of truth for
		// those lexicographic criterion values.
		IncludeScoreBreakdown: true,
	}
	if targetEpisode != nil {
		searchOpts.Numbering = targetEpisode.Numbering
	}
	// Pass absolute episode number for anime matching (if available)
	if targetEpisode != nil && targetEpisode.AbsoluteEpisodeNumber > 0 {
		searchOpts.AbsoluteEpisodeNumber = targetEpisode.AbsoluteEpisodeNumber
	}

	// Load filter settings for DV profile compatibility checking and track
	// selection. Priority: client settings > user settings > global settings >
	// default. Computed before the resolution phase starts, since resolution now
	// begins while the split search is still feeding.
	var hdrDVPolicy models.HDRDVPolicy
	unknownTrackPolicy := "none"
	var allowedTrackLanguages []string
	var playbackDefaults models.UserSettings
	resolveFirstReadySource := false
	explicitAudioLanguage := ""

	// Layer 1: Start with global settings
	if h.configManager != nil {
		globalSettings, err := h.configManager.Load()
		if err == nil {
			resolveFirstReadySource = resolveFirstReadySourceForWorker(globalSettings.Streaming.ResolveFirstReadySource, workerMode)
			if globalSettings.Streaming.ResolveFirstReadySource && workerMode == prequeueWorkerScheduledPrewarm {
				log.Printf("[prequeue] Scheduled pre-warm forcing complete ranked search (Resolve First Ready Source ignored)")
			}
			hdrDVPolicy = models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy)
			unknownTrackPolicy = string(globalSettings.Filtering.UnknownTrackPolicy)
			allowedTrackLanguages = normalizeAllowedTrackLanguages(globalSettings.Playback.AllowedTrackLanguages)
			playbackDefaults.Playback.AllowedTrackLanguages = models.StringSlicePtr(allowedTrackLanguages)
		}
	}

	// Layer 2: User settings override global
	if h.userSettingsSvc != nil {
		userSettings, err := h.userSettingsSvc.Get(userID)
		if err == nil && userSettings != nil {
			explicitAudioLanguage = strings.TrimSpace(userSettings.Playback.PreferredAudioLanguage)
		}
		if err == nil && userSettings != nil && userSettings.Filtering.HDRDVPolicy != "" {
			hdrDVPolicy = userSettings.Filtering.HDRDVPolicy
		}
		if err == nil && userSettings != nil && userSettings.Filtering.UnknownTrackPolicy != "" {
			unknownTrackPolicy = userSettings.Filtering.UnknownTrackPolicy
		}
		if effectiveSettings, effectiveErr := h.userSettingsSvc.GetWithDefaults(userID, playbackDefaults); effectiveErr == nil {
			allowedTrackLanguages = normalizeAllowedTrackLanguages(copyOptionalStringSlice(effectiveSettings.Playback.AllowedTrackLanguages))
		}
	}

	// Layer 3: Client/device settings override user
	if clientID != "" && userID != "" && h.clientSettingsSvc != nil {
		clientSettings, err := h.clientSettingsSvc.Get(clientID, userID)
		if err == nil && clientSettings != nil && clientSettings.PreferredAudioLanguage != nil {
			explicitAudioLanguage = strings.TrimSpace(*clientSettings.PreferredAudioLanguage)
		}
		if err == nil && clientSettings != nil && clientSettings.HDRDVPolicy != nil {
			hdrDVPolicy = *clientSettings.HDRDVPolicy
			log.Printf("[prequeue] Using client-specific HDR/DV policy: %s", hdrDVPolicy)
		}
		if err == nil && clientSettings != nil && clientSettings.UnknownTrackPolicy != nil {
			unknownTrackPolicy = *clientSettings.UnknownTrackPolicy
			log.Printf("[prequeue] Using client-specific unknown track policy: %s", unknownTrackPolicy)
		}
		if err == nil && clientSettings != nil && clientSettings.AllowedTrackLanguages != nil {
			allowedTrackLanguages = normalizeAllowedTrackLanguages(*clientSettings.AllowedTrackLanguages)
			log.Printf("[prequeue] Using client-specific allowed track languages: %v", allowedTrackLanguages)
		}
	}

	previousRelease := h.previousReleaseFor(titleID, userID, clientID, mediaType)
	if previousRelease.valid() {
		log.Printf("[prequeue] Prefer same release: continuing %s source=%d resolution=%d from %q",
			previousRelease.describe(), previousRelease.Source, previousRelease.Resolution, previousRelease.Title)
		if resolveFirstReadySource {
			log.Printf("[prequeue] Prefer same release needs the complete ranked list; ignoring first-ready-source mode")
			resolveFirstReadySource = false
		}
	}

	if explicitAudioLanguage != "" && resolveFirstReadySource {
		log.Printf("[prequeue] Explicit audio preference %q requires complete ranked search and sequential resolution; ignoring first-ready-source mode", explicitAudioLanguage)
		resolveFirstReadySource = false
	}

	// Default to allowing all content
	if hdrDVPolicy == "" {
		hdrDVPolicy = models.HDRDVPolicyIncludeHDRDV
	}
	unknownTrackPolicy = normalizeUnknownTrackPolicy(unknownTrackPolicy)
	needsDVCheck := hdrDVPolicy == models.HDRDVPolicyIncludeHDR
	needsUnknownTrackCheck := unknownTrackPolicyNeedsProbe(unknownTrackPolicy)
	log.Printf("[prequeue] HDR/DV policy: %s, needsDVCheck: %v, unknownTrackPolicy: %s, needsUnknownTrackCheck: %v, allowedTrackLanguages: %v", hdrDVPolicy, needsDVCheck, unknownTrackPolicy, needsUnknownTrackCheck, allowedTrackLanguages)

	if h.indexerSvc == nil {
		h.failPrequeue(prequeueID, "search service not configured")
		return
	}

	var (
		candidates   prequeueCandidateSource
		feedState    *prequeueFeedState
		finishSearch = func() {}
	)
	if resolveFirstReadySource {
		// Opt-in latency mode: publish each source's locally ranked candidates as
		// soon as that source completes. Completion order intentionally wins over
		// combined cross-source ranking in this mode.
		feedCtx, cancelFeed := context.WithCancel(ctx)
		feedState = newPrequeueFeedState()
		usenetCh, debridCh := h.indexerSvc.SearchWithScoringSplit(feedCtx, searchOpts)
		streamCandidates := newStreamCandidateSource()
		candidates = streamCandidates
		go h.prequeueSearchFeeder(feedCtx, streamCandidates, usenetCh, debridCh, feedState, prequeueFeederConfig{
			prequeueID:    prequeueID,
			maxCandidates: searchOpts.MaxResults,
			targetEpisode: targetEpisode,
			workerStart:   workerStart,
		})
		finishSearch = func() {
			cancelFeed()
			streamCandidates.Stop()
			select {
			case <-feedState.done:
			case <-ctx.Done():
			}
		}
	} else {
		// Default/original behavior: wait for every enabled source, combine and
		// rank globally, then preserve that complete ordered list for migration.
		allResults, badStreamCount, totalResults, searchErr := h.searchCombinedPrequeueCandidates(ctx, searchOpts, targetEpisode, previousRelease)
		if searchErr != nil {
			h.failPrequeue(prequeueID, searchErr.Error())
			return
		}
		if len(allResults) == 0 {
			errMsg := "no results found"
			if badStreamCount > 0 {
				errMsg = "all results are filtered or marked bad"
			}
			h.failPrequeue(prequeueID, errMsg)
			return
		}
		if h.playbackSvc != nil {
			allResults = h.playbackSvc.PrepareTorrentCandidates(ctx, allResults)
		}
		candidates = newSliceCandidateSource(allResults)
		h.updatePrequeueProgress(prequeueID, "ranking", "", len(allResults), totalResults)
		log.Printf("[prequeue] TIMING: combined scored search complete, %d passed candidate(s) selected from %d total result(s), badStreams=%d (elapsed: %v)",
			len(allResults), totalResults, badStreamCount, time.Since(workerStart))
	}

	// Update status to resolving. Numeric progress from here on is owned by the
	// race (in-flight candidate window); the feeder only advances the stage.
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.Status = playback.PrequeueStatusResolving
		e.ProgressStage = "preparing_candidates"
		e.ProgressDetail = ""
		e.ProgressCurrent = 0
		e.ProgressTotal = candidates.Total()
	})

	// Resolution phase. First-ready mode races the streaming candidates with a
	// bounded worker pool. The default combined-search mode walks the globally
	// ranked list sequentially and stops at the first fully validated candidate.
	// Deprioritized unknown-track results are kept as a fallback and used only
	// when nothing validates.
	resolveStart := time.Now()
	log.Printf("[prequeue] TIMING: starting resolution phase (first-ready-source=%t, candidates=%d, width=%d, elapsed: %v)",
		resolveFirstReadySource, candidates.Total(), prequeueResolutionWidth(resolveFirstReadySource), time.Since(workerStart))

	copyVideo := h.copyVideoPolicyFor(prequeueID)
	choice, resolveErr := h.resolveCandidates(ctx, prequeueID, candidates, prequeueResolutionOptions{
		mediaType:              mediaType,
		targetEpisode:          targetEpisode,
		runtimeMinutes:         movieRuntimeMinutes,
		userID:                 userID,
		hdrDVPolicy:            hdrDVPolicy,
		unknownTrackPolicy:     unknownTrackPolicy,
		needsDVCheck:           needsDVCheck,
		needsUnknownTrackCheck: needsUnknownTrackCheck,
		concurrent:             resolveFirstReadySource,
		copyVideo:              copyVideo,
		workerStart:            workerStart,
	})

	// In first-ready mode this aborts any remaining split search and joins its
	// feeder. In combined mode every source already completed, so it is a no-op.
	finishSearch()

	if choice.resolution == nil {
		// Only report "cancelled" when the prequeue itself was cancelled. A
		// candidate's provider call timing out also wraps DeadlineExceeded,
		// and its message is what explains the failure to the client.
		if ctx.Err() != nil && (errors.Is(resolveErr, context.Canceled) || errors.Is(resolveErr, context.DeadlineExceeded)) {
			h.failPrequeue(prequeueID, "cancelled")
		} else if errors.Is(resolveErr, errNoSearchCandidates) {
			errMsg := "no results found"
			if feedState != nil {
				badStreams, _ := feedState.snapshot()
				if feedState.allSourcesFailed() {
					errMsg = "all search sources failed"
				} else if badStreams > 0 {
					errMsg = "all results are filtered or marked bad"
				}
			}
			h.failPrequeue(prequeueID, errMsg)
		} else {
			errMsg := "all results failed to resolve"
			if resolveErr != nil {
				errMsg = resolveErr.Error()
			}
			h.failPrequeue(prequeueID, errMsg)
		}
		return
	}

	h.completePrequeue(ctx, prequeueID, titleID, userID, clientID, startOffset, skipHLS, workerStart, resolveStart, choice)
}
