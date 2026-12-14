package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"
)

// scoreSourceCandidates runs the same filter→score→rank pipeline SearchWithScoring
// applies to the combined source set, restricted to one source's raw results, and
// returns the passed-only scored list (ranked within the source) plus the count of
// raw results rejected by the filter. Scoring shares the DEFAULT filter settings
// for the context and per-service criteria for each result, exactly like the
// non-split path, so one source's candidates keep the same relative order they
// would have inside the merged list.
func (s *Service) scoreSourceCandidates(opts SearchOptions, settings config.Settings, raw []models.NZBResult, filterOpts filter.Options, filterBundle effectiveFilterBundle, animeSettings models.AnimeFilteringSettings, filterOverrides effectiveOverrides, rankingBundle effectiveRankingBundle) ([]models.ScoredNZBResult, int) {
	expectedYear := opts.Year
	if expectedYear == 0 {
		expectedYear = debrid.ParseQueryWithYear(opts.Query, opts.Year).Year
	}

	detailed := make([]filter.FilteredResult, 0, len(raw))
	for _, r := range raw {
		details := filter.ResultsWithDetails([]models.NZBResult{r}, filterOpts)
		if len(details) > 0 {
			detailed = append(detailed, details[0])
		}
	}
	passedResults := make([]models.NZBResult, 0, len(detailed))
	for _, result := range detailed {
		if result.Passed {
			passedResults = append(passedResults, result.Result)
		}
	}
	applyEpisodeYearPriorityFor(passedResults, expectedYear, opts.EpisodeAirYear, opts.nameShared())
	passedIndex := 0
	for i := range detailed {
		if detailed[i].Passed {
			detailed[i].Result = passedResults[passedIndex]
			passedIndex++
		}
	}

	if opts.activePreset != nil {
		priority := config.StreamingServicePriority(models.StringVal(filterBundle.Default.ServicePriority, string(settings.Filtering.ServicePriority)))
		passed, filtered, simple := s.scoreWithPresetChain(opts.activePreset, detailed, opts, priority)
		// Per source, as this mode ranks each source on its own.
		if !simple {
			passed = rankPresetPassed(passed, s.explicitAudioLanguageFor(opts), models.IntVal(filterOverrides.MaxResultsPerResolution, 0))
			return passed, len(filtered)
		}
		if fb := opts.presetFallbackFilters; fb != nil {
			// The simple ranking filters with the search's own preferences
			// (sizes, terms, the anime language filter), which the preset
			// mode left out.
			simpleOpts := withoutPreset(opts)
			simpleOpts.presetFallbackFilters = nil
			sourceFilters := fb.bundle.Usenet
			if len(raw) > 0 && raw[0].ServiceType == models.ServiceTypeDebrid {
				sourceFilters = fb.bundle.Debrid
			}
			return s.scoreSourceCandidates(simpleOpts, settings, raw, s.buildFilterOptions(simpleOpts, sourceFilters, fb.titles), fb.bundle, animeSettings, filterOverrides, rankingBundle)
		}
	}

	filteredCount := 0
	passed := make([]models.ScoredNZBResult, 0, len(detailed))
	for _, fr := range detailed {
		if !fr.Passed {
			filteredCount++
			continue
		}
		resultCtx := s.buildScoringContextForResult(opts, settings, filterBundle, rankingBundle, animeSettings, fr.Result)
		score, breakdown := ScoreResult(fr.Result, resultCtx)
		scored := models.ScoredNZBResult{NZBResult: fr.Result, TotalScore: score, FilterStatus: "passed"}
		if opts.IncludeScoreBreakdown {
			scored.ScoreBreakdown = breakdown
		}
		passed = append(passed, scored)
	}
	if len(passed) > 0 {
		scoringCtx := s.buildScoringContextWithCriteria(opts, settings, filterBundle.Default, animeSettings, rankingBundle.Default)
		if rankingBundle.NewestReleaseFirst {
			sortScoredResultsNewestReleaseFirst(passed, s.explicitAudioLanguageFor(opts))
			if opts.IncludeScoreBreakdown {
				for i := range passed {
					passed[i].ScoreBreakdown = newestReleaseBreakdown(passed[i].NZBResult, scoringCtx.ExplicitAudioLanguage)
				}
			}
		} else {
			sortScoredResultsByRankingBundle(passed, scoringCtx, rankingBundle)
		}
		maxPerRes := models.IntVal(filterOverrides.MaxResultsPerResolution, 0)
		if maxPerRes > 0 {
			resolutionCounts := map[int]int{}
			var limited []models.ScoredNZBResult
			for _, r := range passed {
				res := extractResolutionFromResult(r.NZBResult)
				if resolutionCounts[res] < maxPerRes {
					limited = append(limited, r)
					resolutionCounts[res]++
				}
			}
			log.Printf("[indexer] Per-resolution limit=%d applied to %s passed results: %d -> %d", maxPerRes, "split", len(passed), len(limited))
			passed = limited
		}
	}
	return passed, filteredCount
}

// bypassScoredResults wraps raw candidates as ranking-bypassed passed results,
// mirroring SearchWithScoring's AIOStreams short-circuit: no filtering and no
// mediastorm ranking (NewestReleaseFirst sorting still applies).
func bypassScoredResults(raw []models.NZBResult, newestFirst, includeScoreBreakdown bool, preferred ...string) []models.ScoredNZBResult {
	scored := make([]models.ScoredNZBResult, len(raw))
	for i, r := range raw {
		scored[i] = models.ScoredNZBResult{
			NZBResult:    markRankingBypassed(r),
			FilterStatus: "passed",
		}
	}
	if newestFirst {
		sortScoredResultsNewestReleaseFirst(scored)
		if includeScoreBreakdown {
			for i := range scored {
				points := 0
				if !scored[i].PublishDate.IsZero() {
					points = int(scored[i].PublishDate.Unix())
				}
				scored[i].ScoreBreakdown = []models.ScoreBreakdownItem{{
					Criterion: "Newest Release",
					Points:    points,
					RankValue: int64(points),
					Reason:    "source-reported release time",
				}}
			}
		}
	}
	if len(preferred) > 0 {
		prioritizeExplicitAudioScored(scored, preferred[0])
		if includeScoreBreakdown {
			for i := range scored {
				scored[i].ScoreBreakdown = append(explicitAudioBreakdown(scored[i].NZBResult, preferred[0]), scored[i].ScoreBreakdown...)
			}
		}
	}
	return scored
}

// SearchTest runs search with full scoring breakdown and filter details for the admin search tester.
func (s *Service) SearchTest(ctx context.Context, opts SearchOptions) ([]models.ScoredNZBResult, error) {
	opts = withNZBIdentity(opts)
	if s.demo != nil {
		return s.demoScored(opts), nil
	}
	searchStart := time.Now()
	log.Printf("[indexer] SearchTest started for query=%q mediaType=%q", opts.Query, opts.MediaType)

	searchOpts := opts
	searchOpts.IncludeFiltered = true
	searchOpts.IncludeScoreBreakdown = true
	// Admin tester needs the full scored set, including filtered rejects.
	searchOpts.MaxResults = 0
	result, err := s.SearchWithScoring(ctx, searchOpts)
	if err != nil {
		return nil, err
	}

	passedCount := 0
	filteredCount := 0
	for _, scored := range result {
		if scored.FilterStatus == "filtered" {
			filteredCount++
		} else {
			passedCount++
		}
	}
	log.Printf("[indexer] SearchTest complete: %d total (%d passed, %d filtered) in %v",
		len(result), passedCount, filteredCount, time.Since(searchStart))
	return result, nil
}

// searchRawResults collects unfiltered results from all search sources.
func (s *Service) searchRawResults(ctx context.Context, opts SearchOptions) ([]models.NZBResult, error) {
	searchStart := time.Now()
	if s.cfg == nil {
		return nil, errors.New("config manager not configured")
	}

	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	settings = config.FilterSettingsForProfile(settings, opts.UserID)
	s.discoverCrossMapping(ctx, settings, opts)

	includeUsenet := shouldUseUsenet(settings.Streaming.ServiceMode)
	includeDebrid := shouldUseDebrid(settings.Streaming.ServiceMode)

	// Warn if no indexers/scrapers are enabled for the active service mode
	if includeUsenet {
		enabledIndexers := 0
		for _, idx := range settings.Indexers {
			if idx.Enabled {
				enabledIndexers++
			}
		}
		if enabledIndexers == 0 {
			log.Printf("[indexer] WARNING: service mode %q includes usenet but no indexers are enabled", settings.Streaming.ServiceMode)
		}
	}
	if includeDebrid {
		enabledScrapers := 0
		for _, sc := range settings.TorrentScrapers {
			if sc.Enabled {
				enabledScrapers++
			}
		}
		if enabledScrapers == 0 {
			log.Printf("[indexer] WARNING: service mode %q includes debrid but no torrent scrapers are enabled", settings.Streaming.ServiceMode)
		}
	}

	metadataLanguage := s.getEffectiveMetadataLanguage(opts.UserID, settings)
	alternateTitles, filterTitles, requiredTitles := s.resolveSearchTitles(ctx, opts, metadataLanguage, s.presetTitleLanguages(ctx, opts, settings), settings.Streaming.MaxAlternateTitleSearches)
	opts.requiredSearchTitles = requiredTitles
	parsedQuery := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	searchQueries := buildSearchQueries(opts, parsedQuery, alternateTitles)
	filterBundle, animeSettings, filterOverrides := s.getEffectiveFilterBundle(opts.UserID, opts.ClientID, opts.AdaptiveThroughput, settings)
	filterSettings := filterBundle.Default
	rankingBundle := s.getEffectiveRankingBundle(opts.UserID, opts.ClientID, settings)
	rankingCriteria := rankingBundle.Default
	cacheTitles := combineFilterTitles(filterTitles)
	cacheKey := s.searchCacheKey("raw", opts, settings, cacheTitles, filterSettings, filterBundle, animeSettings, filterOverrides, rankingCriteria, rankingBundle)
	if cached, ok := s.getCachedSearchResults(cacheKey, searchStart); ok {
		log.Printf("[indexer] raw search cache hit for query=%q mediaType=%q user=%q client=%q results=%d", opts.Query, opts.MediaType, opts.UserID, opts.ClientID, len(cached))
		return cached, nil
	}

	type searchResult struct {
		results []models.NZBResult
		err     error
		source  string
	}

	var wg sync.WaitGroup
	resultsChan := make(chan searchResult, 2)

	if includeUsenet {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if opts.SkipFilter {
				// Fetch raw results without filtering
				var usenetResults []models.NZBResult
				var err error
				if opts.IsDaily && strings.TrimSpace(opts.TargetAirDate) != "" {
					usenetResults, err = s.searchDailyUsenet(ctx, settings, opts, parsedQuery, alternateTitles, filterTitles, filterBundle.Usenet, true)
				} else {
					usenetResults, err = s.fetchUsenetResultsAllQueries(ctx, settings, opts, searchQueries)
				}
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
			} else {
				usenetResults, err := s.searchUsenetWithFilter(ctx, settings, opts, parsedQuery, alternateTitles, filterTitles, searchQueries, filterBundle.Usenet)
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
			}
		}()
	}

	if includeDebrid {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.debrid == nil {
				resultsChan <- searchResult{err: fmt.Errorf("debrid search service not configured"), source: "debrid"}
				return
			}
			debOpts := debrid.SearchOptions{
				Numbering:             opts.Numbering,
				TitleID:               opts.TitleID,
				Query:                 opts.Query,
				Categories:            append([]string{}, opts.Categories...),
				MaxResults:            crossMappingSourceLimit(opts, opts.MaxResults),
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
			}
			debridResults, err := s.searchDebridTitles(ctx, debOpts, opts, alternateTitles)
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

	go func() {
		wg.Wait()
		close(resultsChan)
	}()

	var aggregated []models.NZBResult
	var errCount, srcCount int
	incompleteSearch := false

	for sr := range resultsChan {
		srcCount++
		if sr.err != nil {
			log.Printf("[indexer] %s search failed: %v", sr.source, sr.err)
			errCount++
			continue
		}
		if len(sr.results) > 0 {
			if searchResultsIncomplete(sr.results) {
				incompleteSearch = true
			}
			aggregated = append(aggregated, sr.results...)
		}
	}

	// Only return an error when EVERY source failed — a partial scraper failure
	// (e.g. Comet timeout, Nyaa 429) with 0 results should just return empty,
	// not a 504, so the caller can handle "no results" gracefully.
	if srcCount > 0 && errCount == srcCount {
		log.Printf("[indexer] searchRawResults: all %d sources failed, returning error", srcCount)
		return nil, fmt.Errorf("all search sources failed")
	}

	s.cacheSearchOutcome(cacheKey, opts.Query, aggregated, errCount == 0 && !incompleteSearch)
	return aggregated, nil
}

func searchResultsIncomplete(results []models.NZBResult) bool {
	for _, result := range results {
		if strings.EqualFold(strings.TrimSpace(result.Attributes["searchIncomplete"]), "true") {
			return true
		}
	}
	return false
}
