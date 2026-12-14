package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"
)

// SearchWithScoringSplit runs the usenet and debrid searches concurrently and
// emits each source's filtered+ranked passed candidates as soon as THAT source
// completes, instead of waiting for both (Search/searchRawResults wait for all
// sources via wg.Wait). A usenet-prioritized install can start resolving its
// usenet candidates while debrid scrapers are still in flight.
//
// Each returned channel receives exactly one ScoredSplitSearchResult and is then
// closed; callers must drain both (a disabled source reports Disabled=true so
// both channels always settle). Within-source ranking/merge semantics and the
// search-cache write behavior match the non-split paths: per-source filters,
// per-source scoring/ranking, and a single aggregate "raw" cache write once
// both sources settle (only when neither failed and no source was incomplete).
func (s *Service) SearchWithScoringSplit(ctx context.Context, opts SearchOptions) (usenetCh, debridCh <-chan ScoredSplitSearchResult) {
	opts = withNZBIdentity(opts)
	opts = s.withSeriesNameCheck(ctx, opts)
	callNum := s.searchSplitCount.Add(1)
	searchStart := time.Now()
	log.Printf("[search-stats] SearchSplit #%d started (query=%q, mediaType=%q, user=%q, client=%q)",
		callNum, opts.Query, opts.MediaType, opts.UserID, opts.ClientID)
	log.Printf("[indexer] TIMING: SearchSplit started for query=%q mediaType=%q", opts.Query, opts.MediaType)

	usenetOut := make(chan ScoredSplitSearchResult, 1)
	debridOut := make(chan ScoredSplitSearchResult, 1)
	if s.demo != nil {
		scored := s.demoScored(opts)
		usenetOut <- ScoredSplitSearchResult{Source: "usenet", Scored: scored, RawCount: len(scored)}
		debridOut <- ScoredSplitSearchResult{Source: "debrid", Disabled: true}
		close(usenetOut)
		close(debridOut)
		return usenetOut, debridOut
	}
	if s.cfg == nil {
		cfgErr := errors.New("config manager not configured")
		usenetOut <- ScoredSplitSearchResult{Source: "usenet", Err: cfgErr}
		debridOut <- ScoredSplitSearchResult{Source: "debrid", Err: cfgErr}
		close(usenetOut)
		close(debridOut)
		return usenetOut, debridOut
	}

	settings, err := s.cfg.Load()
	if err != nil {
		usenetOut <- ScoredSplitSearchResult{Source: "usenet", Err: fmt.Errorf("load settings: %w", err)}
		debridOut <- ScoredSplitSearchResult{Source: "debrid", Err: fmt.Errorf("load settings: %w", err)}
		close(usenetOut)
		close(debridOut)
		return usenetOut, debridOut
	}
	settings = config.FilterSettingsForProfile(settings, opts.UserID)
	s.discoverCrossMapping(ctx, settings, opts)

	includeUsenet := shouldUseUsenet(settings.Streaming.ServiceMode)
	includeDebrid := shouldUseDebrid(settings.Streaming.ServiceMode)

	filterBundle, animeSettings, filterOverrides := s.getEffectiveFilterBundle(opts.UserID, opts.ClientID, opts.AdaptiveThroughput, settings)
	filterSettings := filterBundle.Default
	opts = s.withQualityPreset(ctx, opts, settings)

	// Mirror SearchWithScoring: skip filter/rank for the debrid source when
	// AIOStreams is the only enabled scraper and the bypass setting is on.
	bypassAIOStreamsRanking := opts.activePreset == nil && shouldBypassAIOStreamsRanking(settings, filterOverrides, includeUsenet)

	// Inject anime language filter-out terms early (before search/filter calls),
	// mirroring Search/SearchWithScoring.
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
			filterBundle.Default.FilterOutTerms = append(filterBundle.Default.FilterOutTerms, animeFilterOut...)
			filterBundle.Debrid.FilterOutTerms = append(filterBundle.Debrid.FilterOutTerms, animeFilterOut...)
			filterBundle.Usenet.FilterOutTerms = append(filterBundle.Usenet.FilterOutTerms, animeFilterOut...)
			log.Printf("[indexer] Anime language filter-out: injected %d terms for lang=%s", len(animeFilterOut), langCode)
		}
	}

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

	// Check the shared raw cache once so a warm search never re-fetches or waits
	// on a slow scraper (same key searchRawResults would use). The key includes
	// the complete title identities so both pipelines compute the identical key.
	cacheTitles := combineFilterTitles(filterTitles)
	cacheKey := s.splitRawCacheKey(opts, settings, cacheTitles, filterSettings, filterBundle, animeSettings, filterOverrides, rankingCriteria, rankingBundle)
	if opts.activePreset != nil {
		opts.presetFallbackFilters = &presetFallbackFilters{bundle: withAnimeFilterOut(filterBundle, opts, animeSettings), titles: filterTitles}
		// After the raw cache key (raw results do not depend on the preset).
		filterBundle = filterBundle.withoutPreferences()
		filterSettings = filterBundle.Default
	}
	if cached, ok := s.getCachedSearchResults(cacheKey, searchStart); ok {
		log.Printf("[indexer] raw search cache hit for query=%q mediaType=%q user=%q client=%q results=%d", opts.Query, opts.MediaType, opts.UserID, opts.ClientID, len(cached))
		// A cache hit carries only the merged aggregate, so partition it by the
		// ServiceType the fetchers stamped and emit each partition as its own
		// source batch (both are immediately available).
		bySource := partitionResultsBySource(cached)
		for _, out := range bySource {
			// A cache hit stores raw results only, so each partitioned source must
			// be filtered/scored/ranked exactly like a freshly-fetched source
			// before it is emitted — otherwise the caller sees zero passed
			// candidates on a warm cache. In AIOStreams bypass mode the debrid
			// partition skips filter/rank, matching splitSearchDebrid.
			if bypassAIOStreamsRanking && out.source == "debrid" {
				out.scored = bypassScoredResults(out.raw, rankingBundle.NewestReleaseFirst, opts.IncludeScoreBreakdown, s.explicitAudioLanguageFor(opts))
				out.filtered = 0
			} else {
				filterOpts := s.buildFilterOptions(opts, filterBundle.Usenet, filterTitles)
				if out.source == "debrid" {
					filterOpts = s.buildFilterOptions(opts, filterBundle.Debrid, filterTitles)
				}
				out.scored, out.filtered = s.scoreSourceCandidates(opts, settings, out.raw, filterOpts, filterBundle, animeSettings, filterOverrides, rankingBundle)
			}
			s.emitSplitSourceBatch(usenetOut, debridOut, settings, opts, out)
		}
		close(usenetOut)
		close(debridOut)
		return usenetOut, debridOut
	}

	sourceOpts := opts
	sourceOpts.MaxResults = 0 // ranking is final-order; source caps would truncate before it

	resultsCh := make(chan searchSplitOutcome, 2)

	// Launch usenet source
	if includeUsenet {
		go func() {
			out := s.splitSearchUsenet(ctx, settings, sourceOpts, parsedQuery, alternateTitles, filterTitles, searchQueries, filterBundle, animeSettings, filterOverrides, rankingBundle)
			resultsCh <- out
		}()
	} else {
		resultsCh <- searchSplitOutcome{source: "usenet", disabled: true}
	}

	// Launch debrid source
	if includeDebrid {
		go func() {
			out := s.splitSearchDebrid(ctx, settings, sourceOpts, parsedQuery, alternateTitles, filterTitles, filterBundle, animeSettings, filterOverrides, rankingBundle, bypassAIOStreamsRanking)
			resultsCh <- out
		}()
	} else {
		resultsCh <- searchSplitOutcome{source: "debrid", disabled: true}
	}

	// Drain the two source outcomes AS EACH completes, emitting that source's
	// scored candidates to the caller immediately — the whole point of the split
	// is that the first-ready source (typically usenet) is published while the
	// other source is still in flight, so the caller can start resolving it. This
	// runs in the background so SearchWithScoringSplit returns the channels
	// right away instead of blocking on the slowest source. The raw aggregate is
	// accumulated for the shared "raw" search cache, written once BOTH sources
	// settle.
	go func() {
		errCount := 0
		incompleteSearch := false
		var aggregated []models.NZBResult
		pending := 2
		for pending > 0 {
			select {
			case <-ctx.Done():
				// The caller stopped consuming (e.g. a winner was adopted before
				// the slow source finished). Close both channels so the documented
				// contract ("each channel is closed exactly once") holds — receivers
				// tolerate the close and the sole consumer aborts on this context.
				// Let the in-flight source goroutines finish or abort on this
				// context; the cache is deliberately not written.
				close(usenetOut)
				close(debridOut)
				return
			case out := <-resultsCh:
				pending--
				if out.err != nil {
					log.Printf("[indexer] %s search failed: %v", out.source, out.err)
					errCount++
					// Emit the failure so the caller can count this source as an
					// enabled source that failed (vs. a disabled/absent source).
					s.emitSplitSourceBatch(usenetOut, debridOut, settings, opts, out)
					continue
				}
				if out.disabled {
					// Not part of the active service mode: emit Disabled=true so
					// the caller can treat every channel as carrying one value.
					s.emitSplitSourceBatch(usenetOut, debridOut, settings, opts, out)
					continue
				}
				if len(out.raw) > 0 {
					if out.incomplete {
						incompleteSearch = true
					}
					aggregated = append(aggregated, out.raw...)
				}
				s.emitSplitSourceBatch(usenetOut, debridOut, settings, opts, out)
			}
		}

		// Preserve searchRawResults' cache write semantics: write the aggregate
		// only when every source succeeded and none reported an incomplete search.
		s.cacheSearchOutcome(cacheKey, opts.Query, aggregated, errCount == 0 && !incompleteSearch)
		close(usenetOut)
		close(debridOut)

		log.Printf("[search-stats] SearchSplit #%d complete: %d results in %v (totals: search=%d, splitSearch=%d, usenetAPICalls=%d)",
			callNum, len(aggregated), time.Since(searchStart),
			s.searchCount.Load(), s.searchSplitCount.Load(), s.usenetAPICallCount.Load())
	}()

	return usenetOut, debridOut
}

// emitSplitSourceBatch routes one completed source's scored batch to the
// appropriate caller-facing channel (usenet vs debrid).
func (s *Service) emitSplitSourceBatch(usenetOut, debridOut chan ScoredSplitSearchResult, settings config.Settings, opts SearchOptions, out searchSplitOutcome) {
	// The non-split search path adds these after ranking. Do the same at the
	// split emission boundary so prequeue resolution receives the daily-show
	// identity needed to validate date-named files inside cached torrents.
	if opts.IsDaily || opts.TargetAirDate != "" {
		for i := range out.scored {
			if out.scored[i].Attributes == nil {
				out.scored[i].Attributes = make(map[string]string)
			}
			if opts.IsDaily {
				out.scored[i].Attributes["isDaily"] = "true"
			}
			if opts.TargetAirDate != "" {
				out.scored[i].Attributes["targetAirDate"] = opts.TargetAirDate
			}
		}
	}
	sr := ScoredSplitSearchResult{
		Source:        out.source,
		Scored:        out.scored,
		RawCount:      len(out.raw),
		FilteredCount: out.filtered,
		Err:           out.err,
		Disabled:      out.disabled,
	}
	if out.source == "debrid" {
		debridOut <- sr
	} else {
		usenetOut <- sr
	}
}

// partitionResultsBySource splits a cached raw aggregate into per-source batches
// by the ServiceType the fetchers stamped onto each result.
func partitionResultsBySource(raw []models.NZBResult) []searchSplitOutcome {
	var usenet, debrid []models.NZBResult
	for _, r := range raw {
		switch r.ServiceType {
		case models.ServiceTypeDebrid:
			debrid = append(debrid, r)
		default:
			usenet = append(usenet, r)
		}
	}
	var out []searchSplitOutcome
	if len(usenet) > 0 {
		out = append(out, searchSplitOutcome{source: "usenet", raw: usenet})
	}
	if len(debrid) > 0 {
		out = append(out, searchSplitOutcome{source: "debrid", raw: debrid})
	}
	return out
}

// splitSearchUsenet fetches and scores the usenet source for the split search.
func (s *Service) splitSearchUsenet(ctx context.Context, settings config.Settings, opts SearchOptions, parsedQuery debrid.ParsedQuery, alternateTitles, filterTitles, searchQueries []string, filterBundle effectiveFilterBundle, animeSettings models.AnimeFilteringSettings, filterOverrides effectiveOverrides, rankingBundle effectiveRankingBundle) searchSplitOutcome {
	usenetStart := time.Now()
	log.Printf("[indexer] TIMING: split usenet search starting (query=%q)", opts.Query)
	out := searchSplitOutcome{source: "usenet"}

	var raw []models.NZBResult
	var err error
	if opts.IsDaily && strings.TrimSpace(opts.TargetAirDate) != "" {
		raw, err = s.searchDailyUsenet(ctx, settings, opts, parsedQuery, alternateTitles, filterTitles, filterBundle.Usenet, true)
	} else {
		raw, err = s.fetchUsenetResultsAllQueries(ctx, settings, opts, searchQueries)
	}
	if err != nil {
		out.err = err
		return out
	}
	incomplete := false
	for i := range raw {
		if raw[i].ServiceType == models.ServiceTypeUnknown {
			raw[i].ServiceType = models.ServiceTypeUsenet
		}
		if raw[i].Attributes != nil && strings.EqualFold(strings.TrimSpace(raw[i].Attributes["searchIncomplete"]), "true") {
			incomplete = true
		}
	}
	out.raw = raw
	out.incomplete = incomplete
	out.scored, out.filtered = s.scoreSourceCandidates(opts, settings, raw, s.buildFilterOptions(opts, filterBundle.Usenet, filterTitles), filterBundle, animeSettings, filterOverrides, rankingBundle)
	log.Printf("[indexer] TIMING: split usenet search complete (took: %v, raw=%d, passed=%d)", time.Since(usenetStart), len(raw), len(out.scored))
	return out
}

// splitSearchDebrid fetches and scores the debrid source for the split search.
func (s *Service) splitSearchDebrid(ctx context.Context, settings config.Settings, opts SearchOptions, parsedQuery debrid.ParsedQuery, alternateTitles, filterTitles []string, filterBundle effectiveFilterBundle, animeSettings models.AnimeFilteringSettings, filterOverrides effectiveOverrides, rankingBundle effectiveRankingBundle, bypassAIOStreamsRanking bool) searchSplitOutcome {
	debridStart := time.Now()
	log.Printf("[indexer] TIMING: split debrid search starting (query=%q)", opts.Query)
	out := searchSplitOutcome{source: "debrid"}
	if s.debrid == nil {
		out.err = fmt.Errorf("debrid search service not configured")
		return out
	}
	debOpts := debrid.SearchOptions{
		Numbering:             opts.Numbering,
		TitleID:               opts.TitleID,
		Query:                 opts.Query,
		Categories:            append([]string{}, opts.Categories...),
		MaxResults:            0, // ranking is final-order; a source cap would truncate before filter/rank (non-split path uses 0)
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
		SkipFilter:            true,
	}
	raw, err := s.searchDebridTitles(ctx, debOpts, opts, alternateTitles)
	if err != nil {
		out.err = err
		return out
	}
	incomplete := false
	for i := range raw {
		if raw[i].ServiceType == models.ServiceTypeUnknown {
			raw[i].ServiceType = models.ServiceTypeDebrid
		}
		if raw[i].Attributes != nil && strings.EqualFold(strings.TrimSpace(raw[i].Attributes["searchIncomplete"]), "true") {
			incomplete = true
		}
	}
	out.raw = raw
	out.incomplete = incomplete
	if bypassAIOStreamsRanking {
		// Mirror SearchWithScoring's short-circuit: AIOStreams is the only
		// enabled scraper and the bypass setting is on, so skip filter/rank and
		// pass every raw candidate through flagged as ranking-bypassed.
		log.Printf("[indexer] Bypassing mediastorm filtering/ranking - AIOStreams is the only enabled scraper and bypass setting is enabled")
		out.scored = bypassScoredResults(raw, rankingBundle.NewestReleaseFirst, opts.IncludeScoreBreakdown, s.explicitAudioLanguageFor(opts))
		out.filtered = 0
	} else {
		out.scored, out.filtered = s.scoreSourceCandidates(opts, settings, raw, s.buildFilterOptions(opts, filterBundle.Debrid, filterTitles), filterBundle, animeSettings, filterOverrides, rankingBundle)
	}
	log.Printf("[indexer] TIMING: split debrid search complete (took: %v, raw=%d, passed=%d)", time.Since(debridStart), len(raw), len(out.scored))
	return out
}
