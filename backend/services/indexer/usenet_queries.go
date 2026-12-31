package indexer

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"
)

// fetchUsenetResultsAllQueries fetches raw usenet results from all queries without filtering.
func (s *Service) fetchUsenetResultsAllQueries(ctx context.Context, settings config.Settings, opts SearchOptions, queries []string) ([]models.NZBResult, error) {
	// Filter out empty queries
	var validQueries []string
	for _, q := range queries {
		if trimmed := strings.TrimSpace(q); trimmed != "" {
			validQueries = append(validQueries, trimmed)
		}
	}
	if len(validQueries) == 0 {
		return nil, nil
	}

	// Single query — no parallelization overhead
	if len(validQueries) == 1 {
		queryOpts := mappedQueryOptions(opts, validQueries[0])
		return s.fetchUsenetResults(ctx, settings, queryOpts)
	}

	// Parallelize searches across all alternate queries
	log.Printf("[indexer/usenet] fetching %d queries in parallel (raw)", len(validQueries))

	type searchResult struct {
		results []models.NZBResult
		err     error
	}

	resultsChan := make(chan searchResult, len(validQueries))
	for _, query := range validQueries {
		go func(q string) {
			queryOpts := mappedQueryOptions(opts, q)
			results, err := s.fetchUsenetResults(ctx, settings, queryOpts)
			resultsChan <- searchResult{results: results, err: err}
		}(query)
	}

	var allResults []models.NZBResult
	var lastErr error
	successes := 0
	for range validQueries {
		res := <-resultsChan
		if res.err != nil {
			lastErr = keepBusyError(lastErr, res.err)
			continue
		}
		successes++
		allResults = append(allResults, res.results...)
	}
	if len(allResults) == 0 && lastErr != nil && successes == 0 {
		return nil, lastErr
	}

	// Deduplicate results that appear across multiple alternate-title queries
	seen := make(map[string]struct{}, len(allResults))
	deduped := make([]models.NZBResult, 0, len(allResults))
	for _, r := range allResults {
		key := usenetResultDedupKey(r)
		if key == "" {
			deduped = append(deduped, r)
			continue
		}
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			deduped = append(deduped, r)
		}
	}
	// The flagged copy of a result may be the one dropped above.
	if searchResultsIncomplete(allResults) {
		markSearchIncomplete(deduped)
	}
	return partialIfBusy(deduped, lastErr)
}

// buildFilterOptions constructs filter.Options from SearchOptions and FilterSettings.
func (s *Service) buildFilterOptions(opts SearchOptions, filterSettings models.FilterSettings, resolvedTitles ...[]string) filter.Options {
	parsedQuery := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	expectedTitle := strings.TrimSpace(parsedQuery.Title)
	if expectedTitle == "" {
		expectedTitle = strings.TrimSpace(opts.Query)
	}

	expectedYear := opts.Year
	if expectedYear == 0 {
		expectedYear = parsedQuery.Year
	}

	isMovie := strings.ToLower(opts.MediaType) == "movie"

	var alternateTitles []string
	if len(resolvedTitles) > 0 {
		alternateTitles = combineFilterTitles(resolvedTitles...)
	} else {
		alternateTitles = s.resolveAlternateTitles(context.Background(), opts, "", 0)
	}

	return filter.Options{
		Numbering:             opts.Numbering,
		TitleID:               opts.TitleID,
		ExpectedTitle:         expectedTitle,
		ExpectedYear:          expectedYear,
		ExpectedCountry:       opts.CountryCode,
		EpisodeAirYear:        opts.EpisodeAirYear,
		SeasonPremiereYear:    opts.SeasonPremiereYear,
		IsMovie:               isMovie,
		MaxSizeMovieGB:        models.FloatVal(filterSettings.MaxSizeMovieGB, 0),
		MaxSizeEpisodeGB:      models.FloatVal(filterSettings.MaxSizeEpisodeGB, 0),
		MaxResolution:         models.StringVal(filterSettings.MaxResolution, ""),
		HDRDVPolicy:           filter.HDRDVPolicy(filterSettings.HDRDVPolicy),
		AlternateTitles:       alternateTitles,
		RequiredTerms:         filterSettings.RequiredTerms,
		FilterOutTerms:        filterSettings.FilterOutTerms,
		EpisodeResolver:       opts.EpisodeResolver,
		IsDaily:               opts.IsDaily,
		TargetAirDate:         opts.TargetAirDate,
		TargetSeason:          parsedQuery.Season,
		TargetEpisode:         parsedQuery.Episode,
		TargetAbsoluteEpisode: opts.AbsoluteEpisodeNumber,
		IsAnime:               opts.IsAnime,
		SeasonPacksOnly:       opts.SeasonPacksOnly,
	}
}

// SplitSearchResult holds results from either debrid or usenet search
type SplitSearchResult struct {
	Results []models.NZBResult
	Source  string // "debrid" or "usenet"
	Err     error
}

// SearchSplit runs debrid and usenet searches in parallel and returns results via separate channels.
// This allows the caller to process debrid results immediately while usenet search continues.
// The caller is responsible for draining both channels to avoid goroutine leaks.
func (s *Service) SearchSplit(ctx context.Context, opts SearchOptions) (debridChan <-chan SplitSearchResult, usenetChan <-chan SplitSearchResult) {
	opts = withNZBIdentity(opts)
	callNum := s.searchSplitCount.Add(1)
	log.Printf("[search-stats] SearchSplit #%d started (query=%q, mediaType=%q, user=%q, client=%q)",
		callNum, opts.Query, opts.MediaType, opts.UserID, opts.ClientID)

	debridOut := make(chan SplitSearchResult, 1)
	usenetOut := make(chan SplitSearchResult, 1)

	settings, err := s.cfg.Load()
	if err != nil {
		debridOut <- SplitSearchResult{Err: fmt.Errorf("load settings: %w", err), Source: "debrid"}
		usenetOut <- SplitSearchResult{Err: fmt.Errorf("load settings: %w", err), Source: "usenet"}
		close(debridOut)
		close(usenetOut)
		return debridOut, usenetOut
	}
	settings = config.FilterSettingsForProfile(settings, opts.UserID)
	s.discoverCrossMapping(ctx, settings, opts)

	filterBundle, animeSettings2, filterOverrides := s.getEffectiveFilterBundle(opts.UserID, opts.ClientID, opts.AdaptiveThroughput, settings)
	filterSettings := filterBundle.Default

	// Inject anime language filter-out terms early (before search/filter calls)
	if opts.IsAnime && models.BoolVal(animeSettings2.AnimeLanguageEnabled, false) {
		langCode := ""
		if animeSettings2.AnimePreferredLanguage != nil {
			langCode = *animeSettings2.AnimePreferredLanguage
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

	metadataLanguage := s.getEffectiveMetadataLanguage(opts.UserID, settings)
	alternateTitles, filterTitles, requiredTitles := s.resolveSearchTitles(ctx, opts, metadataLanguage, s.presetTitleLanguages(ctx, opts, settings), settings.Streaming.MaxAlternateTitleSearches)
	opts.requiredSearchTitles = requiredTitles
	parsedQuery := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	searchQueries := buildSearchQueries(opts, parsedQuery, alternateTitles)

	includeUsenet := shouldUseUsenet(settings.Streaming.ServiceMode)
	includeDebrid := shouldUseDebrid(settings.Streaming.ServiceMode)
	bypassAIOStreamsRanking := shouldBypassAIOStreamsRanking(settings, filterOverrides, includeUsenet)

	rankingBundle := s.getEffectiveRankingBundle(opts.UserID, opts.ClientID, settings)
	scoringCtx := s.buildScoringContextWithCriteria(opts, settings, filterSettings, animeSettings2, rankingBundle.Default)

	// Helper to inject daily show attributes into results (same as Search path)
	injectDailyAttrs := func(results []models.NZBResult) {
		if !opts.IsDaily && opts.TargetAirDate == "" {
			return
		}
		for i := range results {
			if results[i].Attributes == nil {
				results[i].Attributes = make(map[string]string)
			}
			if opts.IsDaily {
				results[i].Attributes["isDaily"] = "true"
			}
			if opts.TargetAirDate != "" {
				results[i].Attributes["targetAirDate"] = opts.TargetAirDate
			}
		}
	}

	// Helper to apply ranking sort to results
	applyRanking := func(results []models.NZBResult) {
		if len(results) == 0 {
			return
		}
		if bypassAIOStreamsRanking {
			log.Printf("[indexer] Bypassing mediastorm ranking - AIOStreams is the only enabled scraper and bypass setting is enabled")
			return
		}
		sortResultsByRankingBundle(results, scoringCtx, rankingBundle)
	}

	// Launch debrid search
	go func() {
		defer close(debridOut)
		if !includeDebrid || s.debrid == nil {
			return
		}

		debridStart := time.Now()
		log.Printf("[indexer] TIMING: split debrid search starting (query=%q)", opts.Query)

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
		}

		debridResults, err := s.searchDebridTitles(ctx, debOpts, opts, alternateTitles)
		if err != nil {
			log.Printf("[indexer] TIMING: split debrid search failed after %v: %v", time.Since(debridStart), err)
			debridOut <- SplitSearchResult{Err: err, Source: "debrid"}
			return
		}

		for i := range debridResults {
			if debridResults[i].ServiceType == models.ServiceTypeUnknown {
				debridResults[i].ServiceType = models.ServiceTypeDebrid
			}
		}

		// Inject daily show attributes for file matching
		injectDailyAttrs(debridResults)

		// Apply ranking sort so prequeue gets results in the same order as manual search
		applyRanking(debridResults)

		log.Printf("[indexer] TIMING: split debrid search complete (took: %v, results: %d)", time.Since(debridStart), len(debridResults))
		debridOut <- SplitSearchResult{Results: debridResults, Source: "debrid"}
	}()

	// Launch usenet search
	go func() {
		defer close(usenetOut)
		if !includeUsenet {
			return
		}

		usenetStart := time.Now()
		log.Printf("[indexer] TIMING: split usenet search starting (query=%q)", opts.Query)

		usenetResults, err := s.searchUsenetWithFilter(ctx, settings, opts, parsedQuery, alternateTitles, filterTitles, searchQueries, filterBundle.Usenet)
		if err != nil {
			log.Printf("[indexer] TIMING: split usenet search failed after %v: %v", time.Since(usenetStart), err)
			usenetOut <- SplitSearchResult{Err: err, Source: "usenet"}
			return
		}

		for i := range usenetResults {
			if usenetResults[i].ServiceType == models.ServiceTypeUnknown {
				usenetResults[i].ServiceType = models.ServiceTypeUsenet
			}
		}

		// Inject daily show attributes for file matching
		injectDailyAttrs(usenetResults)

		// Apply ranking sort so prequeue gets results in the same order as manual search
		applyRanking(usenetResults)

		log.Printf("[indexer] TIMING: split usenet search complete (took: %v, results: %d)", time.Since(usenetStart), len(usenetResults))
		usenetOut <- SplitSearchResult{Results: usenetResults, Source: "usenet"}
	}()

	return debridOut, usenetOut
}
