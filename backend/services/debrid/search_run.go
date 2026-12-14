package debrid

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/utils/filter"
)

// getEffectiveFilterSettings returns the filtering settings to use for a search.
// Settings cascade: Global -> Profile -> Client (client settings win)
func (s *SearchService) getEffectiveFilterSettings(userID, clientID string, globalSettings config.Settings, preferenceFiltersOff ...bool) (models.FilterSettings, bool) {
	bypassForAIO := globalSettings.Display.BypassFilteringForAIOStreamsOnly
	// Start with global settings (as pointers)
	filterSettings := models.FilterSettings{
		MaxSizeMovieGB:                         models.FloatPtr(globalSettings.Filtering.MaxSizeMovieGB),
		MaxSizeEpisodeGB:                       models.FloatPtr(globalSettings.Filtering.MaxSizeEpisodeGB),
		MaxResolution:                          models.StringPtr(globalSettings.Filtering.MaxResolution),
		HDRDVPolicy:                            models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy),
		RequiredTerms:                          globalSettings.Filtering.RequiredTerms,
		FilterOutTerms:                         globalSettings.Filtering.FilterOutTerms,
		PreferredTerms:                         globalSettings.Filtering.PreferredTerms,
		NonPreferredTerms:                      globalSettings.Filtering.NonPreferredTerms,
		PreferredScraper:                       models.StringPtr(globalSettings.Filtering.PreferredScraper),
		ServicePriority:                        models.StringPtr(string(globalSettings.Filtering.ServicePriority)),
		AdaptivePlaybackEnabled:                models.BoolPtr(globalSettings.Filtering.AdaptivePlaybackEnabled),
		AdaptiveTargetBufferFactor:             models.FloatPtr(globalSettings.Filtering.AdaptiveTargetBufferFactor),
		RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(globalSettings.Filtering.RealDebridRestrictedTermsFilterEnabled),
	}
	splitByService := globalSettings.Filtering.SplitByService
	var profileDebridFilter *models.FilterSettings
	var clientDebridFilter *models.ClientFilterSettings
	var adaptivePlayback *models.AdaptivePlaybackSettings

	// Layer 2: Profile settings override global (field-by-field, only if set)
	if userID != "" && s.userSettings != nil {
		userSettings, err := s.userSettings.Get(userID)
		if err != nil {
			log.Printf("[debrid] failed to get user settings for %s: %v", userID, err)
		} else if userSettings != nil {
			log.Printf("[debrid] using per-user filtering settings for user %s", userID)
			profileFiltering := userSettings.Filtering
			ApplyUserFilterOverrides(&filterSettings, profileFiltering)
			if profileFiltering.MaxSizeMovieGB != nil {
				filterSettings.MaxSizeMovieGB = profileFiltering.MaxSizeMovieGB
			}
			if profileFiltering.MaxSizeEpisodeGB != nil {
				filterSettings.MaxSizeEpisodeGB = profileFiltering.MaxSizeEpisodeGB
			}
			if profileFiltering.MaxResolution != nil {
				filterSettings.MaxResolution = profileFiltering.MaxResolution
			}
			if profileFiltering.HDRDVPolicy != "" {
				filterSettings.HDRDVPolicy = profileFiltering.HDRDVPolicy
			}
			if profileFiltering.RequiredTerms != nil {
				filterSettings.RequiredTerms = profileFiltering.RequiredTerms
			}
			if profileFiltering.FilterOutTerms != nil {
				filterSettings.FilterOutTerms = profileFiltering.FilterOutTerms
			}
			if profileFiltering.PreferredTerms != nil {
				filterSettings.PreferredTerms = profileFiltering.PreferredTerms
			}
			if profileFiltering.NonPreferredTerms != nil {
				filterSettings.NonPreferredTerms = profileFiltering.NonPreferredTerms
			}
			if userSettings.Display.BypassFilteringForAIOStreamsOnly != nil {
				bypassForAIO = *userSettings.Display.BypassFilteringForAIOStreamsOnly
			}
			if profileFiltering.SplitByService != nil {
				splitByService = *profileFiltering.SplitByService
			}
			profileDebridFilter = profileFiltering.Debrid
		}
	}

	// Layer 3: Client settings override profile (field-by-field, only if set)
	if clientID != "" && userID != "" && s.clientSettings != nil {
		clientSettings, err := s.clientSettings.Get(clientID, userID)
		if err != nil {
			log.Printf("[debrid] failed to get client settings for %s/%s: %v", clientID, userID, err)
		} else if clientSettings != nil && !clientSettings.IsEmpty() {
			log.Printf("[debrid] applying per-client filtering overrides for client %s", clientID)
			if clientSettings.MaxSizeMovieGB != nil {
				filterSettings.MaxSizeMovieGB = clientSettings.MaxSizeMovieGB
			}
			if clientSettings.MaxSizeEpisodeGB != nil {
				filterSettings.MaxSizeEpisodeGB = clientSettings.MaxSizeEpisodeGB
			}
			if clientSettings.MaxResolution != nil {
				filterSettings.MaxResolution = models.StringPtr(*clientSettings.MaxResolution)
			}
			if clientSettings.HDRDVPolicy != nil {
				filterSettings.HDRDVPolicy = *clientSettings.HDRDVPolicy
			}
			if clientSettings.RequiredTerms != nil {
				filterSettings.RequiredTerms = *clientSettings.RequiredTerms
			}
			if clientSettings.FilterOutTerms != nil {
				filterSettings.FilterOutTerms = *clientSettings.FilterOutTerms
			}
			if clientSettings.PreferredTerms != nil {
				filterSettings.PreferredTerms = *clientSettings.PreferredTerms
			}
			if clientSettings.NonPreferredTerms != nil {
				filterSettings.NonPreferredTerms = *clientSettings.NonPreferredTerms
			}
			if clientSettings.RealDebridRestrictedTermsFilterEnabled != nil {
				filterSettings.RealDebridRestrictedTermsFilterEnabled = clientSettings.RealDebridRestrictedTermsFilterEnabled
			}
			if clientSettings.BypassFilteringForAIOStreamsOnly != nil {
				bypassForAIO = *clientSettings.BypassFilteringForAIOStreamsOnly
			}
			if clientSettings.SplitByService != nil {
				splitByService = *clientSettings.SplitByService
			}
			clientDebridFilter = clientSettings.Debrid
			adaptivePlayback = clientSettings.AdaptivePlayback
		}
	}

	if splitByService {
		if globalSettings.Filtering.Debrid != nil {
			ApplyUserFilterOverrides(&filterSettings, models.FilterSettings{
				MaxSizeMovieGB:         models.FloatPtr(globalSettings.Filtering.Debrid.MaxSizeMovieGB),
				MaxSizeEpisodeGB:       models.FloatPtr(globalSettings.Filtering.Debrid.MaxSizeEpisodeGB),
				MaxResolution:          models.StringPtr(globalSettings.Filtering.Debrid.MaxResolution),
				HDRDVPolicy:            models.HDRDVPolicy(globalSettings.Filtering.Debrid.HDRDVPolicy),
				RequiredTerms:          globalSettings.Filtering.Debrid.RequiredTerms,
				FilterOutTerms:         globalSettings.Filtering.Debrid.FilterOutTerms,
				PreferredTerms:         globalSettings.Filtering.Debrid.PreferredTerms,
				NonPreferredTerms:      globalSettings.Filtering.Debrid.NonPreferredTerms,
				DownloadPreferredTerms: globalSettings.Filtering.Debrid.DownloadPreferredTerms,
				UnknownTrackPolicy:     string(globalSettings.Filtering.Debrid.UnknownTrackPolicy),
			})
		}
		if profileDebridFilter != nil {
			ApplyUserFilterOverrides(&filterSettings, *profileDebridFilter)
		}
		ApplyClientFilterOverrides(&filterSettings, clientDebridFilter)
	}

	if len(preferenceFiltersOff) > 0 && preferenceFiltersOff[0] {
		filterSettings = filterSettings.WithoutPreferences()
	}

	// Adaptive playback overlays transient size/HDR caps derived from this
	// device's reported throughput + display capability.
	models.ComputeAdaptiveCaps(
		models.BoolVal(filterSettings.AdaptivePlaybackEnabled, globalSettings.Filtering.AdaptivePlaybackEnabled),
		models.FloatVal(filterSettings.AdaptiveTargetBufferFactor, globalSettings.Filtering.AdaptiveTargetBufferFactor),
		models.AdaptiveSettingsForRequest(adaptivePlayback, nil),
		time.Now(),
	).ApplyTo(&filterSettings)

	return filterSettings, bypassForAIO
}

// Search executes scraper-backed torrent discovery across enabled debrid providers.
func (s *SearchService) Search(ctx context.Context, opts SearchOptions) ([]models.NZBResult, error) {
	if s == nil || s.cfg == nil {
		return nil, errors.New("debrid search service not configured")
	}

	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	settings = config.FilterSettingsForProfile(settings, opts.UserID)

	// Get effective filtering settings (cascade: global -> profile -> client)
	filterSettings, bypassForAIO := s.getEffectiveFilterSettings(opts.UserID, opts.ClientID, settings, opts.PreferenceFiltersOff)

	if !hasActiveDebridProviders(settings.Streaming.DebridProviders) && !hasActiveDirectStreamScrapers(settings.TorrentScrapers) {
		return []models.NZBResult{}, nil
	}

	parsed := ParseQueryWithYear(opts.Query, opts.Year)

	// Use explicit metadata if provided, otherwise use parsed values
	if opts.MediaType != "" {
		parsed.MediaType = MediaType(strings.ToLower(opts.MediaType))
	}
	if opts.Year > 0 {
		parsed.Year = opts.Year
	}

	target := parsed
	if filterQuery := strings.TrimSpace(opts.FilterQuery); filterQuery != "" && filterQuery != strings.TrimSpace(opts.Query) {
		target = ParseQueryWithYear(filterQuery, opts.Year)
		target.MediaType = parsed.MediaType
		target.Year = parsed.Year
	}

	log.Printf("[debrid] Search called with Query=%q, IMDBID=%q, MediaType=%q, Year=%d, UserID=%q", opts.Query, opts.IMDBID, opts.MediaType, opts.Year, opts.UserID)

	if parsed.MediaType == MediaTypeSeries {
		mediaidentity.EnsureEpisodeMappings(ctx, opts.TitleID, parsed.Season, parsed.Episode, opts.IsAnime, opts.Numbering)
	}
	if parsed.MediaType == MediaTypeSeries && !opts.IsAnime {
		mediaidentity.DiscoverSeason(ctx, settings.Metadata.TMDBAPIKey, opts.TitleID, opts.IMDBID, parsed.Season)
	}

	// If no IMDB ID provided, try to resolve it via metadata service (TVDB fallback)
	imdbID := opts.IMDBID
	if imdbID == "" && s.imdbResolver != nil && parsed.Title != "" {
		resolvedID := s.imdbResolver.ResolveIMDBID(ctx, parsed.Title, string(parsed.MediaType), parsed.Year)
		if resolvedID != "" {
			log.Printf("[debrid] Resolved IMDB ID via fallback: %s for %q", resolvedID, parsed.Title)
			imdbID = resolvedID
		}
	}

	req := SearchRequest{
		Numbering:       opts.Numbering,
		TitleID:         opts.TitleID,
		Query:           opts.Query,
		Categories:      append([]string(nil), opts.Categories...),
		MaxResults:      opts.MaxResults,
		Parsed:          parsed,
		IMDBID:          imdbID,
		IsDaily:         opts.IsDaily,
		TargetAirDate:   opts.TargetAirDate,
		EpisodeReleased: opts.EpisodeReleased,
	}
	log.Printf("[debrid] Using metadata: Title=%q, Season=%d, Episode=%d, Year=%d, MediaType=%s, IMDBID=%s",
		parsed.Title, parsed.Season, parsed.Episode, parsed.Year, parsed.MediaType, imdbID)

	// scraperResult holds results from a single scraper
	type scraperResult struct {
		name    string
		results []ScrapeResult
		err     error
		elapsed time.Duration
	}

	// Run all scrapers in parallel
	scrapers := s.scrapers
	if !s.customScrapers {
		scrapers = buildScrapersFromSettings(settings)
	}
	var wg sync.WaitGroup
	resultsChan := make(chan scraperResult, len(scrapers))
	scraperCount := 0

	for _, scraper := range scrapers {
		if scraper == nil {
			continue
		}
		imdbBased := false
		identityScraper := scraper
		if configured, ok := scraper.(*nameFilteringScraper); ok {
			identityScraper = configured.Scraper
		}
		switch identityScraper.(type) {
		case *AIOStreamsScraper, *TorrentioScraper, *DirectStremioScraper:
			imdbBased = true
		}
		if imdbBased && opts.SkipIMDBScrapers {
			continue
		}
		for _, providerReq := range mappedSearchRequests(req, imdbBased) {
			scraperCount++
			wg.Add(1)
			go func(sc Scraper, providerReq SearchRequest) {
				defer wg.Done()
				start := time.Now()
				results, err := sc.Search(ctx, providerReq)
				resultsChan <- scraperResult{
					name:    sc.Name(),
					results: results,
					err:     err,
					elapsed: time.Since(start),
				}
			}(scraper, providerReq)
		}
	}

	// Wait for all scrapers to complete, then close channel
	go func() {
		wg.Wait()
		close(resultsChan)
	}()

	// Collect results from scrapers
	// For non-anime: use early return after fast scrapers finish (500ms timeout or 20+ results)
	// For anime: wait for all scrapers (need Nyaa results)
	var (
		aggregate []models.NZBResult
		errs      []error
		seenGuids = make(map[string]struct{})
	)

	// Helper to process scraper results
	processScraperResult := func(sr scraperResult) {
		if sr.err != nil {
			log.Printf("[debrid] %s search failed: %v", sr.name, sr.err)
			errs = append(errs, fmt.Errorf("%s scraper: %w", sr.name, sr.err))
			return
		}
		log.Printf("[debrid] %s search produced %d results for %q in %s", sr.name, len(sr.results), parsed.Title, sr.elapsed.Round(10*time.Millisecond))
		for _, res := range sr.results {
			nzb := normalizeScrapeResult(res)
			decorateResultWithParsedMetadata(&nzb, target)
			// Add absolute episode number if provided (for anime)
			if opts.AbsoluteEpisodeNumber > 0 {
				if nzb.Attributes == nil {
					nzb.Attributes = map[string]string{}
				}
				nzb.Attributes["absoluteEpisodeNumber"] = fmt.Sprintf("%d", opts.AbsoluteEpisodeNumber)
			}
			if nzb.GUID == "" {
				nzb.GUID = fmt.Sprintf("%s:%s:%d", sr.name, strings.ToLower(res.InfoHash), res.FileIndex)
			}
			if nzb.Indexer == "" {
				nzb.Indexer = sr.name
			}
			if _, dup := seenGuids[nzb.GUID]; dup {
				continue
			}
			seenGuids[nzb.GUID] = struct{}{}
			aggregate = append(aggregate, nzb)
		}
	}

	// Always wait for all scrapers to complete before returning results.
	// This ensures consistent ranking regardless of scraper response times.
	log.Printf("[debrid] TIMING: waiting for all %d scrapers", scraperCount)
	for sr := range resultsChan {
		processScraperResult(sr)
	}

	if len(aggregate) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if len(errs) > 0 {
		for i := range aggregate {
			if aggregate[i].Attributes == nil {
				aggregate[i].Attributes = make(map[string]string)
			}
			aggregate[i].Attributes["searchIncomplete"] = "true"
		}
	}

	// Check if filtering should be bypassed for AIOStreams-only mode. A
	// quality preset (PreferenceFiltersOff) ranks itself and keeps the
	// identity filters, as the scored search does.
	bypassFiltering := bypassForAIO && !opts.PreferenceFiltersOff &&
		(!shouldUseUsenet(settings.Streaming.ServiceMode) || !HasEnabledUsenetIndexer(settings.Indexers)) &&
		IsOnlyAIOStreamsEnabled(settings.TorrentScrapers)
	if bypassFiltering {
		log.Printf("[debrid] Bypassing mediastorm filtering - AIOStreams is the only enabled scraper and bypass setting is enabled")
	}

	// Apply parsed-based filtering if appropriate (using per-user filter settings)
	if !bypassFiltering && !opts.SkipFilter && ShouldFilter(target) {
		hasResolver := opts.EpisodeResolver != nil
		expectedTitle := target.Title
		alternateTitles := opts.AlternateTitles
		if eventQuery := SportsEventSearchQuery(expectedTitle); eventQuery != "" {
			expectedTitle = eventQuery
			alternateTitles = append([]string{eventQuery}, alternateTitles...)
			filterSettings.FilterOutTerms = append(append([]string{}, filterSettings.FilterOutTerms...), sportsEventSideContentFilterTerms...)
		}
		log.Printf("[debrid] Applying filter with title=%q, year=%d, mediaType=%s, hasEpisodeResolver=%v, targetS%02dE%02d, absoluteEp=%d",
			expectedTitle, target.Year, target.MediaType, hasResolver, target.Season, target.Episode, opts.AbsoluteEpisodeNumber)
		filterOpts := FilterOptions{
			Numbering:             opts.Numbering,
			TitleID:               opts.TitleID,
			ExpectedTitle:         expectedTitle,
			ExpectedYear:          target.Year,
			EpisodeAirYear:        opts.EpisodeAirYear,
			SeasonPremiereYear:    opts.SeasonPremiereYear,
			MediaType:             target.MediaType,
			MaxSizeMovieGB:        models.FloatVal(filterSettings.MaxSizeMovieGB, 0),
			MaxSizeEpisodeGB:      models.FloatVal(filterSettings.MaxSizeEpisodeGB, 0),
			MaxResolution:         models.StringVal(filterSettings.MaxResolution, ""),
			HDRDVPolicy:           filter.HDRDVPolicy(filterSettings.HDRDVPolicy),
			AlternateTitles:       alternateTitles,
			RequiredTerms:         filterSettings.RequiredTerms,
			FilterOutTerms:        filterSettings.FilterOutTerms,
			TotalSeriesEpisodes:   opts.TotalSeriesEpisodes,
			EpisodeResolver:       opts.EpisodeResolver,
			TargetSeason:          target.Season,
			TargetEpisode:         target.Episode,
			TargetAbsoluteEpisode: opts.AbsoluteEpisodeNumber,
			IsAnime:               opts.IsAnime,
			IsDaily:               opts.IsDaily,
			TargetAirDate:         opts.TargetAirDate,
			SeasonPacksOnly:       opts.SeasonPacksOnly,
		}
		aggregate = FilterResults(aggregate, filterOpts)
	}
	annotateRealDebridRestrictedTermsFilter(
		aggregate,
		models.BoolVal(filterSettings.RealDebridRestrictedTermsFilterEnabled, settings.Filtering.RealDebridRestrictedTermsFilterEnabled),
	)

	// Apply MaxResults limit after filtering
	if opts.MaxResults > 0 && len(aggregate) > opts.MaxResults {
		aggregate = aggregate[:opts.MaxResults]
	}

	return aggregate, nil
}

func hasActiveDebridProviders(providers []config.DebridProviderSettings) bool {
	for _, provider := range providers {
		if !provider.Enabled {
			continue
		}
		if strings.TrimSpace(provider.APIKey) == "" {
			continue
		}
		return true
	}
	return false
}

func hasActiveDirectStreamScrapers(scrapers []config.TorrentScraperConfig) bool {
	for _, scraper := range scrapers {
		if !scraper.Enabled {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(scraper.Type)) {
		case "aiostreams", directStremioType, "comet", "mediafusion", "internetarchive":
			return true
		}
	}
	return false
}

func shouldUseUsenet(mode config.StreamingServiceMode) bool {
	switch strings.TrimSpace(string(mode)) {
	case "", string(config.StreamingServiceModeUsenet), string(config.StreamingServiceModeHybrid):
		return true
	default:
		return false
	}
}

func HasEnabledUsenetIndexer(indexers []config.IndexerConfig) bool {
	for _, indexer := range indexers {
		if !indexer.Enabled {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(indexer.Type)) {
		case "", "newznab", "torznab":
			return true
		}
	}
	return false
}
