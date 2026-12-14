package indexer

import (
	"context"
	"fmt"
	"log"

	"novastream/config"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"
)

// SearchWithScoring runs Search and wraps results as ScoredNZBResult with filter status.
// When opts.IncludeFiltered is true, filtered results are appended after passed results.
func (s *Service) SearchWithScoring(ctx context.Context, opts SearchOptions) ([]models.ScoredNZBResult, error) {
	opts = withNZBIdentity(opts)
	opts = s.withSeriesNameCheck(ctx, opts)
	if s.demo != nil {
		return s.demoScored(opts), nil
	}
	if !opts.IncludeFiltered {
		// Standard path: just wrap passed results
		results, err := s.Search(ctx, opts)
		if err != nil {
			return nil, err
		}
		scored := make([]models.ScoredNZBResult, len(results))
		for i, r := range results {
			scored[i] = models.ScoredNZBResult{
				NZBResult:    r,
				FilterStatus: "passed",
			}
		}
		return scored, nil
	}

	// IncludeFiltered path: collect raw results, filter with details, then wrap
	rawOpts := opts
	rawOpts.SkipFilter = true
	rawOpts.IncludeFiltered = false
	// MaxResults is a final presentation/resolution cap. Passing it into raw
	// source fetches can truncate one source before cross-source ranking runs,
	// which makes Details/admin/prequeue disagree on the top candidates.
	rawOpts.MaxResults = 0
	rawResults, err := s.searchRawResults(ctx, rawOpts)
	if err != nil {
		return nil, err
	}
	// The IncludeFiltered path is also used by the default, combined prequeue
	// search. Preserve the same date identity as Search and the split search so
	// playback can select a date-named file inside a daily-show torrent.
	annotateDailySearchResults(rawResults, opts)

	// Build filter options from effective settings
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	settings = config.FilterSettingsForProfile(settings, opts.UserID)
	s.discoverCrossMapping(ctx, settings, opts)

	filterBundle, animeSettings, filterOverrides := s.getEffectiveFilterBundle(opts.UserID, opts.ClientID, opts.AdaptiveThroughput, settings)
	servicePriority := config.StreamingServicePriority(models.StringVal(filterBundle.Default.ServicePriority, string(settings.Filtering.ServicePriority)))
	opts = s.withQualityPreset(ctx, opts, settings)
	if opts.activePreset != nil {
		filterBundle = filterBundle.withoutPreferences()
	}
	filterSettings := filterBundle.Default
	if opts.AdaptiveSummary != nil {
		*opts.AdaptiveSummary = buildAdaptiveSearchSummary(filterSettings, settings, opts)
	}

	rankingBundle := s.getEffectiveRankingBundle(opts.UserID, opts.ClientID, settings)
	metadataLanguage := s.getEffectiveMetadataLanguage(opts.UserID, settings)
	_, filterTitles, _ := s.resolveSearchTitles(ctx, opts, metadataLanguage, s.presetTitleLanguages(ctx, opts, settings), settings.Streaming.MaxAlternateTitleSearches)
	if opts.activePreset == nil && shouldBypassAIOStreamsRanking(settings, filterOverrides, shouldUseUsenet(settings.Streaming.ServiceMode)) {
		if opts.AdaptiveSummary != nil {
			opts.AdaptiveSummary.Bypassed = true
			opts.AdaptiveSummary.MaxSizeGB = nil
		}
		log.Printf("[indexer] Bypassing mediastorm filtering/ranking - AIOStreams is the only enabled scraper and bypass setting is enabled")
		scored := bypassScoredResults(rawResults, rankingBundle.NewestReleaseFirst, opts.IncludeScoreBreakdown, s.explicitAudioLanguageFor(opts))
		return capScoredResults(scored, opts.MaxResults), nil
	}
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
		}
	}
	filterOptsByService := map[models.ContentServiceType]filter.Options{
		models.ServiceTypeDebrid:  s.buildFilterOptions(rawOpts, filterBundle.Debrid, filterTitles),
		models.ServiceTypeUsenet:  s.buildFilterOptions(rawOpts, filterBundle.Usenet, filterTitles),
		models.ServiceTypeUnknown: s.buildFilterOptions(rawOpts, filterBundle.Default, filterTitles),
	}
	detailed := make([]filter.FilteredResult, 0, len(rawResults))
	for _, raw := range rawResults {
		filterOpts, ok := filterOptsByService[raw.ServiceType]
		if !ok {
			filterOpts = filterOptsByService[models.ServiceTypeUnknown]
		}
		resultDetails := filter.ResultsWithDetails([]models.NZBResult{raw}, filterOpts)
		if len(resultDetails) > 0 {
			if opts.AdaptiveSummary != nil && opts.AdaptiveSummary.MaxSizeGB != nil && resultDetails[0].SizeExceeded {
				opts.AdaptiveSummary.FilteredCount++
			}

			detailed = append(detailed, resultDetails[0])
		}
	}
	passedResults := make([]models.NZBResult, 0, len(detailed))
	for _, result := range detailed {
		if result.Passed {
			passedResults = append(passedResults, result.Result)
		}
	}
	expectedYear := rawOpts.Year
	if expectedYear == 0 {
		expectedYear = debrid.ParseQueryWithYear(rawOpts.Query, rawOpts.Year).Year
	}
	applyEpisodeYearPriorityFor(passedResults, expectedYear, rawOpts.EpisodeAirYear, rawOpts.nameShared())
	passedIndex := 0
	for i := range detailed {
		if detailed[i].Passed {
			detailed[i].Result = passedResults[passedIndex]
			passedIndex++
		}
	}
	if opts.activePreset != nil {
		passed, filtered, simple := s.scoreWithPresetChain(opts.activePreset, detailed, opts, servicePriority)
		if simple {
			// The simple ranking needs its own filters: run again without
			// the preset (the raw results come from the cache).
			return s.SearchWithScoring(ctx, withoutPreset(opts))
		}
		passed = rankPresetPassed(passed, s.explicitAudioLanguageFor(opts), models.IntVal(filterOverrides.MaxResultsPerResolution, 0))
		return capScoredResults(append(passed, filtered...), opts.MaxResults), nil
	}
	scoringCtx := s.buildScoringContextWithCriteria(opts, settings, filterSettings, animeSettings, rankingBundle.Default)

	// Separate passed and filtered
	var passed, filtered []models.ScoredNZBResult
	for _, fr := range detailed {
		resultCtx := s.buildScoringContextForResult(opts, settings, filterBundle, rankingBundle, animeSettings, fr.Result)
		score, breakdown := ScoreResult(fr.Result, resultCtx)
		sr := models.ScoredNZBResult{
			NZBResult:  fr.Result,
			TotalScore: score,
		}
		if opts.IncludeScoreBreakdown {
			sr.ScoreBreakdown = breakdown
		}
		if fr.Passed {
			sr.FilterStatus = "passed"
			passed = append(passed, sr)
		} else {
			sr.FilterStatus = "filtered"
			sr.FilterReason = fr.RejectReason
			filtered = append(filtered, sr)
		}
	}

	// Sort passed results by the same priority order used by standard ranking.
	if len(passed) > 0 {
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

		// Apply per-resolution limit to passed results (same as Search path)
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
			log.Printf("[indexer] Per-resolution limit=%d applied to passed results: %d -> %d", maxPerRes, len(passed), len(limited))
			passed = limited
		}
	}
	if rankingBundle.NewestReleaseFirst {
		sortScoredResultsNewestReleaseFirst(filtered, s.explicitAudioLanguageFor(opts))
	}

	// Combine: passed first, then filtered. Cap after ranking so MaxResults is a
	// presentation limit, not a per-source fetch limit.
	result := append(passed, filtered...)
	return capScoredResults(result, opts.MaxResults), nil
}

func capScoredResults(results []models.ScoredNZBResult, max int) []models.ScoredNZBResult {
	capped := capPerService(results, max, func(r models.ScoredNZBResult) models.ContentServiceType { return r.ServiceType })
	if len(capped) < len(results) {
		log.Printf("[indexer] MaxResults=%d per service applied after ranking: %d -> %d", max, len(results), len(capped))
	}
	return capped
}

// capPerService keeps at most max results of each service type, in order.
// Hybrid ranking can put every result of the preferred service first, so one
// overall cap would drop the other service from the list entirely.
func capPerService[T any](results []T, max int, service func(T) models.ContentServiceType) []T {
	if max <= 0 || len(results) <= max {
		return results
	}
	counts := make(map[models.ContentServiceType]int)
	capped := make([]T, 0, len(results))
	for _, r := range results {
		st := service(r)
		if counts[st] < max {
			counts[st]++
			capped = append(capped, r)
		}
	}
	return capped
}

// ScoredSplitSearchResult is one split search source's completed output. Each
// channel is closed exactly once, once its source settles; an enabled source
// sends exactly one value (Scored on success, Err on failure) before the close,
// and a source outside the active service mode sends one value with
// Disabled=true (so callers never wait on a source that will never run).
//
// Scored carries the source's passed-only, ranked candidates — the same shape
// SearchWithScoring would produce for the combined set, restricted to this
// source — so a caller can start resolving them while other sources are still
// in flight. RawCount/FilteredCount are diagnostics (raw fetched/rejected).
type ScoredSplitSearchResult struct {
	Source        string
	Scored        []models.ScoredNZBResult
	RawCount      int
	FilteredCount int
	Err           error
	Disabled      bool
}

// searchSplitOutcome is the internal per-source completion record used by
// SearchWithScoringSplit both to emit scored results to the caller and to
// reconstruct the aggregated raw set for the shared "raw" search cache.
type searchSplitOutcome struct {
	source     string
	scored     []models.ScoredNZBResult
	raw        []models.NZBResult
	incomplete bool
	filtered   int
	err        error
	disabled   bool
}
