package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"
)

func (s *Service) Search(ctx context.Context, opts SearchOptions) ([]models.NZBResult, error) {
	opts = withNZBIdentity(opts)
	opts = s.withSeriesNameCheck(ctx, opts)
	if s.demo != nil {
		return s.demo.Results(opts.IMDBID, opts.Query, opts.MediaType), nil
	}
	searchStart := time.Now()
	callNum := s.searchCount.Add(1)
	log.Printf("[search-stats] Search #%d started (query=%q, mediaType=%q, user=%q, client=%q)",
		callNum, opts.Query, opts.MediaType, opts.UserID, opts.ClientID)
	log.Printf("[indexer] TIMING: Search started for query=%q mediaType=%q", opts.Query, opts.MediaType)

	if s.cfg == nil {
		return nil, errors.New("config manager not configured")
	}

	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	settings = config.FilterSettingsForProfile(settings, opts.UserID)
	s.discoverCrossMapping(ctx, settings, opts)

	// Get effective filtering settings (cascade: global -> profile -> client)
	filterBundle, animeSettings, filterOverrides := s.getEffectiveFilterBundle(opts.UserID, opts.ClientID, opts.AdaptiveThroughput, settings)
	servicePriority := config.StreamingServicePriority(models.StringVal(filterBundle.Default.ServicePriority, string(settings.Filtering.ServicePriority)))
	opts = s.withQualityPreset(ctx, opts, settings)
	if opts.activePreset != nil {
		// The preset decides what is wanted; only identity checks and the
		// adaptive device caps still filter.
		filterBundle = filterBundle.withoutPreferences()
	}
	filterSettings := filterBundle.Default

	// Inject anime language filter-out terms early (before search/filter calls)
	if opts.activePreset == nil && opts.IsAnime && models.BoolVal(animeSettings.AnimeLanguageEnabled, false) {
		langCode := ""
		if animeSettings.AnimePreferredLanguage != nil {
			langCode = *animeSettings.AnimePreferredLanguage
		}
		if langCode == "" {
			langCode = "eng"
		}
		_, _, animeFilterOut := filter.GetAnimeLanguageTerms(langCode)
		if len(animeFilterOut) > 0 {
			filterSettings.FilterOutTerms = append(filterSettings.FilterOutTerms, animeFilterOut...)
			filterBundle.Default.FilterOutTerms = append(filterBundle.Default.FilterOutTerms, animeFilterOut...)
			filterBundle.Debrid.FilterOutTerms = append(filterBundle.Debrid.FilterOutTerms, animeFilterOut...)
			filterBundle.Usenet.FilterOutTerms = append(filterBundle.Usenet.FilterOutTerms, animeFilterOut...)
			log.Printf("[indexer] Anime language filter-out: injected %d terms for lang=%s", len(animeFilterOut), langCode)
		}
	}

	includeUsenet := shouldUseUsenet(settings.Streaming.ServiceMode)
	includeDebrid := shouldUseDebrid(settings.Streaming.ServiceMode)

	metadataLanguage := s.getEffectiveMetadataLanguage(opts.UserID, settings)
	alternateTitles, filterTitles, requiredTitles := s.resolveSearchTitles(ctx, opts, metadataLanguage, s.presetTitleLanguages(ctx, opts, settings), settings.Streaming.MaxAlternateTitleSearches)
	opts.requiredSearchTitles = requiredTitles
	if len(alternateTitles) > 0 {
		log.Printf("[indexer] resolved %d alternate title(s) for %q: %v", len(alternateTitles), opts.Query, alternateTitles)
	}

	parsedQuery := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	searchQueries := buildSearchQueries(opts, parsedQuery, alternateTitles)
	rankingBundle := s.getEffectiveRankingBundle(opts.UserID, opts.ClientID, settings)
	rankingCriteria := rankingBundle.Default
	cacheTitles := combineFilterTitles(filterTitles)
	cacheKey := s.searchCacheKey("ranked", opts, settings, cacheTitles, filterSettings, filterBundle, animeSettings, filterOverrides, rankingCriteria, rankingBundle) + presetCacheKey(opts.activePreset)
	if cached, ok := s.getCachedSearchResults(cacheKey, searchStart); ok {
		log.Printf("[indexer] search cache hit for query=%q mediaType=%q user=%q client=%q results=%d", opts.Query, opts.MediaType, opts.UserID, opts.ClientID, len(cached))
		log.Printf("[search-stats] Search #%d cache hit: %d results in %v (totals: search=%d, splitSearch=%d, usenetAPICalls=%d)",
			callNum, len(cached), time.Since(searchStart),
			s.searchCount.Load(), s.searchSplitCount.Load(), s.usenetAPICallCount.Load())
		return cached, nil
	}
	sourceOpts := opts
	if rankingBundle.NewestReleaseFirst || opts.SeasonPacksOnly || opts.activePreset != nil {
		// Source-level caps can discard newer releases before the final
		// cross-source ordering override has a chance to see them, and in
		// season-pack mode single episodes would crowd packs out of the cap.
		sourceOpts.MaxResults = 0
	}

	// Run usenet and debrid searches in parallel for faster results
	type searchResult struct {
		results []models.NZBResult
		err     error
		source  string
	}

	var wg sync.WaitGroup
	resultsChan := make(chan searchResult, 2)

	// Launch usenet search
	if includeUsenet {
		wg.Add(1)
		go func() {
			defer wg.Done()
			usenetStart := time.Now()
			usenetResults, err := s.searchUsenetWithFilter(ctx, settings, sourceOpts, parsedQuery, alternateTitles, filterTitles, searchQueries, filterBundle.Usenet)
			log.Printf("[indexer] TIMING: usenet search complete (took: %v, results: %d)", time.Since(usenetStart), len(usenetResults))
			if err != nil {
				resultsChan <- searchResult{err: err, source: "usenet"}
				return
			}
			for i := range usenetResults {
				if usenetResults[i].ServiceType == models.ServiceTypeUnknown {
					usenetResults[i].ServiceType = models.ServiceTypeUsenet
				}
			}
			resultsChan <- searchResult{results: usenetResults, source: "usenet"}
		}()
	}

	// Launch debrid search
	if includeDebrid {
		wg.Add(1)
		go func() {
			defer wg.Done()
			debridStart := time.Now()
			if s.debrid == nil {
				resultsChan <- searchResult{err: fmt.Errorf("debrid search service not configured"), source: "debrid"}
				return
			}
			hasResolver := opts.EpisodeResolver != nil
			log.Printf("[indexer] TIMING: debrid search starting (query=%q, hasEpisodeResolver=%v)", opts.Query, hasResolver)
			debOpts := debrid.SearchOptions{
				Numbering:             opts.Numbering,
				TitleID:               opts.TitleID,
				Query:                 opts.Query,
				Categories:            append([]string{}, opts.Categories...),
				MaxResults:            crossMappingSourceLimit(opts, sourceOpts.MaxResults),
				IMDBID:                opts.IMDBID,
				MediaType:             opts.MediaType,
				Year:                  opts.Year,
				AlternateTitles:       append([]string{}, filterTitles...),
				UserID:                opts.UserID,
				ClientID:              opts.ClientID,
				TotalSeriesEpisodes:   opts.TotalSeriesEpisodes,
				EpisodeResolver:       opts.EpisodeResolver,
				AbsoluteEpisodeNumber: opts.AbsoluteEpisodeNumber,
				IsAnime:               opts.IsAnime,
				IsDaily:               opts.IsDaily,
				TargetAirDate:         opts.TargetAirDate,
				EpisodeAirYear:        opts.EpisodeAirYear,
				SeasonPremiereYear:    opts.SeasonPremiereYear,
				EpisodeReleased:       opts.EpisodeReleased,
				SkipFilter:            opts.SkipFilter,
				SeasonPacksOnly:       opts.SeasonPacksOnly,
				PreferenceFiltersOff:  opts.activePreset != nil,
			}
			debridResults, err := s.searchDebridTitles(ctx, debOpts, opts, alternateTitles)
			log.Printf("[indexer] TIMING: debrid search complete (took: %v, results: %d)", time.Since(debridStart), len(debridResults))
			if err != nil {
				resultsChan <- searchResult{err: err, source: "debrid"}
				return
			}
			for i := range debridResults {
				if debridResults[i].ServiceType == models.ServiceTypeUnknown {
					debridResults[i].ServiceType = models.ServiceTypeDebrid
				}
			}
			resultsChan <- searchResult{results: debridResults, source: "debrid"}
		}()
	}

	// Wait for all searches to complete, then close channel
	go func() {
		wg.Wait()
		close(resultsChan)
	}()

	// Collect results from both searches
	var aggregated []models.NZBResult
	var lastErr error

	for sr := range resultsChan {
		if sr.err != nil {
			log.Printf("[indexer] %s search failed: %v", sr.source, sr.err)
			lastErr = sr.err
			continue
		}
		if len(sr.results) > 0 {
			aggregated = append(aggregated, sr.results...)
		}
	}

	if len(aggregated) == 0 && lastErr != nil {
		return nil, lastErr
	}

	expectedYear := opts.Year
	if expectedYear == 0 {
		expectedYear = parsedQuery.Year
	}
	applyEpisodeYearPriorityFor(aggregated, expectedYear, opts.EpisodeAirYear, opts.nameShared())

	// Check if ranking should be bypassed for AIOStreams-only mode
	// Only bypass when: setting is enabled, AIOStreams is the only scraper, and no usenet results are mixed in
	bypassRanking := shouldBypassAIOStreamsRanking(settings, filterOverrides, includeUsenet)

	var scoringCtx *ScoringContext
	if opts.activePreset != nil {
		var simple bool
		aggregated, simple = s.rankWithPresetChain(ctx, opts.activePreset, aggregated, opts, servicePriority)
		if simple {
			// The simple ranking needs its own filters, so search again
			// without the preset; cached under this search's key as well.
			results, err := s.Search(ctx, withoutPreset(opts))
			if err == nil {
				s.setCachedSearchResults(cacheKey, results, time.Now())
			}
			return results, err
		}
	} else if rankingBundle.NewestReleaseFirst {
		log.Printf("[indexer] Sorting %d results by newest release first; explicit audio preference remains first", len(aggregated))
		sortResultsNewestReleaseFirst(aggregated, s.explicitAudioLanguageFor(opts))
	} else if bypassRanking {
		log.Printf("[indexer] Bypassing mediastorm ranking - AIOStreams is the only enabled scraper and bypass setting is enabled")
	} else {
		ctx := s.buildScoringContextWithCriteria(opts, settings, filterSettings, animeSettings, rankingBundle.Default)
		scoringCtx = &ctx
		log.Printf("[indexer] Ranking %d results per service, then merging with %d overall criteria, ServicePriority=%q, downloadRanking=%v", len(aggregated), len(scoringCtx.RankingCriteria), scoringCtx.ServicePriority, opts.UseDownloadRanking)
		sortResultsByRankingBundle(aggregated, *scoringCtx, rankingBundle)
	}

	prioritizeExplicitAudio(aggregated, s.explicitAudioLanguageFor(opts))

	// Debug: log all results after sorting
	for idx := 0; idx < len(aggregated); idx++ {
		res := extractResolutionFromResult(aggregated[idx])
		if scoringCtx != nil {
			ctx := s.buildScoringContextForResult(opts, settings, filterBundle, rankingBundle, animeSettings, aggregated[idx])
			score, _ := ScoreResult(aggregated[idx], ctx)
			log.Printf("[indexer] Result #%d: Score=%d ServiceType=%q Resolution=%d Size=%d Title=%q", idx, score, aggregated[idx].ServiceType, res, aggregated[idx].SizeBytes, aggregated[idx].Title)
		} else {
			log.Printf("[indexer] Result #%d: Score=n/a ServiceType=%q Resolution=%d Size=%d Title=%q", idx, aggregated[idx].ServiceType, res, aggregated[idx].SizeBytes, aggregated[idx].Title)
		}
	}

	// Apply per-resolution limit before global MaxResults truncation
	maxPerRes := models.IntVal(filterOverrides.MaxResultsPerResolution, 0)
	if maxPerRes > 0 {
		resolutionCounts := map[int]int{}
		var limited []models.NZBResult
		for _, r := range aggregated {
			res := extractResolutionFromResult(r)
			if resolutionCounts[res] < maxPerRes {
				limited = append(limited, r)
				resolutionCounts[res]++
			}
		}
		log.Printf("[indexer] Per-resolution limit=%d applied: %d -> %d results", maxPerRes, len(aggregated), len(limited))
		aggregated = limited
	}

	aggregated = capPerService(aggregated, opts.MaxResults, func(r models.NZBResult) models.ContentServiceType { return r.ServiceType })

	// Add daily show attributes to all results for file matching.
	if annotateDailySearchResults(aggregated, opts) {
		log.Printf("[indexer] Added daily show attributes to %d results: isDaily=%v, airDate=%q", len(aggregated), opts.IsDaily, opts.TargetAirDate)
	}

	log.Printf("[indexer] TIMING: Search complete, returning %d results (TOTAL: %v)", len(aggregated), time.Since(searchStart))
	log.Printf("[search-stats] Search #%d complete: %d results in %v (totals: search=%d, splitSearch=%d, usenetAPICalls=%d)",
		callNum, len(aggregated), time.Since(searchStart),
		s.searchCount.Load(), s.searchSplitCount.Load(), s.usenetAPICallCount.Load())
	s.setCachedSearchResults(cacheKey, aggregated, time.Now())
	return aggregated, nil
}
