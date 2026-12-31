package indexer

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"strings"

	"novastream/config"
	"novastream/internal/indexerpace"
	"novastream/internal/mediaresolve"
	"novastream/internal/stealthproxy"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"
)

// searchUsenetWithFilter performs usenet search with explicit filter settings (for per-user filtering)
func (s *Service) searchUsenetWithFilter(ctx context.Context, settings config.Settings, opts SearchOptions, baseParsed debrid.ParsedQuery, alternateTitles, filterTitles []string, searchQueries []string, filterSettings models.FilterSettings) ([]models.NZBResult, error) {
	if opts.IsDaily && strings.TrimSpace(opts.TargetAirDate) != "" {
		return s.searchDailyUsenet(ctx, settings, opts, baseParsed, alternateTitles, filterTitles, filterSettings, false)
	}

	// Filter out empty queries
	var validQueries []string
	for _, query := range searchQueries {
		trimmed := strings.TrimSpace(query)
		if trimmed != "" {
			validQueries = append(validQueries, trimmed)
		}
	}

	if len(validQueries) == 0 {
		return []models.NZBResult{}, nil
	}

	// If only one query, run it directly (no parallelization overhead)
	if len(validQueries) == 1 {
		return s.searchUsenetSingleWithFilter(ctx, settings, opts, baseParsed, filterTitles, validQueries[0], filterSettings)
	}

	// Parallelize searches across all alternate queries
	log.Printf("[indexer/usenet] searching %d queries in parallel", len(validQueries))

	type searchResult struct {
		query    string
		results  []models.NZBResult
		err      error
		priority int // lower = higher priority (primary query = 0)
	}

	resultsChan := make(chan searchResult, len(validQueries))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A stealth indexer with movie id-search on queries the primary movie request
	// as t=movie&imdbid; the alternate queries stay free-text and act as the
	// fallback for indexers without movie-search support (this parallel path only
	// runs with >1 query, so a free-text fallback is always present).
	movieIDPrimary := strings.EqualFold(strings.TrimSpace(opts.MediaType), "movie") && newznabIMDBID(opts.IMDBID) != ""

	// Launch all searches in parallel
	for idx, query := range validQueries {
		go func(priority int, q string) {
			queryOpts := mappedQueryOptions(opts, q)
			if priority == 0 && movieIDPrimary {
				queryOpts.usenetPreferMovieID = true
			}

			if priority > 0 {
				log.Printf("[indexer/usenet] parallel search with alternate query: %q", q)
			}

			allResults, err := s.fetchUsenetResults(ctx, settings, queryOpts)
			if err != nil {
				resultsChan <- searchResult{query: q, err: err, priority: priority}
				return
			}

			if len(allResults) == 0 {
				resultsChan <- searchResult{query: q, results: nil, priority: priority}
				return
			}

			parsedForQuery := debrid.ParseQueryWithYear(q, opts.Year)
			filtered := s.applyUsenetFilteringWithSettings(allResults, opts, baseParsed, parsedForQuery, filterTitles, filterSettings)
			resultsChan <- searchResult{query: q, results: filtered, priority: priority}
		}(idx, query)
	}

	// Merge results across all queries (deduplicated). The per-query filter
	// above already enforces title/year relevance, so the union is safe. We must
	// NOT keep only the primary (priority-0) query's results: a sparse primary
	// query — e.g. a bare title that returns only the latest uploads — would hide
	// the far richer set an alternate query (like "<title> <year>") found, which
	// is exactly how a Dutch WEB rip ended up beating a 4K HDR DV remux that the
	// "<title> <year>" query had returned.
	seen := make(map[string]struct{})
	var merged []models.NZBResult
	var lastErr error
	successes := 0
	resultsReceived := 0

	for resultsReceived < len(validQueries) {
		select {
		case <-ctx.Done():
			// Context cancelled (timeout / caller abort): return what we have.
			if len(merged) > 0 {
				return merged, nil
			}
			return nil, ctx.Err()
		case res := <-resultsChan:
			resultsReceived++

			if res.err != nil {
				lastErr = keepBusyError(lastErr, res.err)
				continue
			}
			successes++

			if len(res.results) == 0 {
				continue
			}

			added := 0
			for _, r := range res.results {
				key := usenetResultDedupKey(r)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				merged = append(merged, r)
				added++
			}
			log.Printf("[indexer/usenet] merged %d/%d results from query %q (priority %d), total unique=%d",
				added, len(res.results), res.query, res.priority, len(merged))
		}
	}

	if lastErr != nil && successes == 0 {
		return nil, lastErr
	}
	if len(merged) == 0 {
		merged = []models.NZBResult{}
	}
	return partialIfBusy(merged, lastErr)
}

// usenetResultDedupKey returns a stable identity for an NZB result so the same
// release returned by multiple alternate queries or indexers is counted once.
// Indexer GUIDs and NZB URLs are often source-specific, so release title is the
// primary identity when present.
func usenetResultDedupKey(r models.NZBResult) string {
	if title := normalizedUsenetReleaseTitle(r.Title); title != "" {
		return "title:" + title
	}
	if g := strings.TrimSpace(r.GUID); g != "" {
		return "guid:" + g
	}
	if d := strings.TrimSpace(r.DownloadURL); d != "" {
		return "url:" + d
	}
	if l := strings.TrimSpace(r.Link); l != "" {
		return "link:" + l
	}
	if r.SizeBytes > 0 {
		return fmt.Sprintf("size:%d", r.SizeBytes)
	}
	return ""
}

func normalizedUsenetReleaseTitle(title string) string {
	title = mediaresolve.NormalizeReleasePart(title)
	title = normalizeToASCII(title)
	title = strings.ToLower(title)
	title = releaseDedupTokenSep.ReplaceAllString(title, " ")
	return strings.Join(strings.Fields(title), " ")
}

// searchUsenetSingleWithFilter performs a single usenet search with explicit filter settings
func (s *Service) searchUsenetSingleWithFilter(ctx context.Context, settings config.Settings, opts SearchOptions, baseParsed debrid.ParsedQuery, alternateTitles []string, query string, filterSettings models.FilterSettings) ([]models.NZBResult, error) {
	queryOpts := mappedQueryOptions(opts, query)

	allResults, err := s.fetchUsenetResults(ctx, settings, queryOpts)
	if err != nil {
		return nil, err
	}

	if len(allResults) == 0 {
		return []models.NZBResult{}, nil
	}

	parsedForQuery := debrid.ParseQueryWithYear(query, opts.Year)
	filtered := s.applyUsenetFilteringWithSettings(allResults, opts, baseParsed, parsedForQuery, alternateTitles, filterSettings)
	return filtered, nil
}

func (s *Service) fetchUsenetResults(ctx context.Context, settings config.Settings, opts SearchOptions) ([]models.NZBResult, error) {
	// Collect enabled indexers
	var enabled []config.IndexerConfig
	for _, idx := range settings.Indexers {
		if !idx.Enabled {
			continue
		}
		t := strings.ToLower(strings.TrimSpace(idx.Type))
		if t == "" || t == "newznab" || t == "torznab" {
			enabled = append(enabled, idx)
		}
	}

	if len(enabled) == 0 {
		return nil, nil
	}

	// Single indexer — no parallelization overhead
	if len(enabled) == 1 {
		return s.searchTorznab(ctx, enabled[0], opts)
	}

	type indexerResult struct {
		results []models.NZBResult
		err     error
	}

	resultsChan := make(chan indexerResult, len(enabled))
	for _, idx := range enabled {
		go func(ix config.IndexerConfig) {
			results, err := s.searchTorznab(ctx, ix, opts)
			resultsChan <- indexerResult{results: results, err: err}
		}(idx)
	}

	var allResults []models.NZBResult
	var lastErr error
	successes := 0
	for range enabled {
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
	return partialIfBusy(allResults, lastErr)
}

// keepBusyError returns the error to remember after next: a search that was not
// sent (indexerpace.ErrBusy) is not forgotten because a later one failed too.
func keepBusyError(last, next error) error {
	if errors.Is(last, indexerpace.ErrBusy) {
		return last
	}
	return next
}

// partialIfBusy finishes a merge whose remembered error is lastErr. When a search
// was not sent, the results are flagged so the caches above keep them only
// briefly, and having none is an error instead of "nothing exists".
func partialIfBusy(results []models.NZBResult, lastErr error) ([]models.NZBResult, error) {
	if !errors.Is(lastErr, indexerpace.ErrBusy) {
		return results, nil
	}
	if len(results) == 0 {
		return nil, lastErr
	}
	markSearchIncomplete(results)
	return results, nil
}

// applyUsenetFilteringWithSettings applies filtering using explicit filter settings (for per-user filtering)
func (s *Service) applyUsenetFilteringWithSettings(results []models.NZBResult, opts SearchOptions, baseParsed, queryParsed debrid.ParsedQuery, alternateTitles []string, filterSettings models.FilterSettings) []models.NZBResult {
	expectedTitle := strings.TrimSpace(baseParsed.Title)
	if expectedTitle == "" {
		expectedTitle = strings.TrimSpace(queryParsed.Title)
	}
	if eventQuery := debrid.SportsEventSearchQuery(expectedTitle); eventQuery != "" {
		expectedTitle = eventQuery
		alternateTitles = append([]string{eventQuery}, alternateTitles...)
		filterSettings.FilterOutTerms = append(append([]string{}, filterSettings.FilterOutTerms...), sportsEventSideContentFilterTerms...)
	}

	expectedYear := opts.Year
	if expectedYear == 0 {
		if baseParsed.Year > 0 {
			expectedYear = baseParsed.Year
		} else {
			expectedYear = queryParsed.Year
		}
	}

	isMovie := queryParsed.MediaType == debrid.MediaTypeMovie
	if baseParsed.MediaType != debrid.MediaTypeUnknown {
		isMovie = baseParsed.MediaType == debrid.MediaTypeMovie
	}
	if strings.TrimSpace(opts.MediaType) != "" {
		isMovie = strings.ToLower(opts.MediaType) == "movie"
	}

	if expectedTitle == "" && filter.ShouldFilter(opts.Query) {
		expectedTitle = strings.TrimSpace(queryParsed.Title)
	}
	if expectedTitle == "" {
		return results
	}

	filterOpts := filter.Options{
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
		TargetSeason:          baseParsed.Season,
		TargetEpisode:         baseParsed.Episode,
		TargetAbsoluteEpisode: opts.AbsoluteEpisodeNumber,
		IsAnime:               opts.IsAnime,
		IsDaily:               opts.IsDaily,
		TargetAirDate:         opts.TargetAirDate,
		SeasonPacksOnly:       opts.SeasonPacksOnly,
	}

	log.Printf("[indexer/usenet] Applying filter with title=%q, year=%d, isMovie=%t, isDaily=%t, airDate=%q",
		filterOpts.ExpectedTitle, filterOpts.ExpectedYear, filterOpts.IsMovie, filterOpts.IsDaily, filterOpts.TargetAirDate)

	return filter.Results(results, filterOpts)
}

func shouldUseUsenet(mode config.StreamingServiceMode) bool {
	switch strings.ToLower(string(mode)) {
	case "", string(config.StreamingServiceModeUsenet), string(config.StreamingServiceModeHybrid):
		return true
	default:
		return false
	}
}

func shouldUseDebrid(mode config.StreamingServiceMode) bool {
	switch strings.ToLower(string(mode)) {
	case string(config.StreamingServiceModeDebrid), string(config.StreamingServiceModeHybrid):
		return true
	default:
		return false
	}
}

type rssFeed struct {
	XMLName xml.Name `xml:"rss"`
	Channel *struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type rssItem struct {
	Title       string    `xml:"title"`
	Link        string    `xml:"link"`
	GUID        string    `xml:"guid"`
	Comments    string    `xml:"comments"`
	PubDate     string    `xml:"pubDate"`
	Categories  []string  `xml:"category"`
	Description string    `xml:"description"`
	Enclosure   enclosure `xml:"enclosure"`
	// encoding/xml matches the local element name, so "attr" collects both
	// <torznab:attr> and <newznab:attr>. A "prefix:attr" tag never matches.
	Attrs []torznabAttr `xml:"attr"`
}

type enclosure struct {
	URL    string `xml:"url,attr"`
	Length string `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type torznabAttr struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

// feedAttrNames are the newznab/torznab attributes kept under their own
// name. Every other attribute gets an "indexer" prefix ("category" becomes
// "indexerCategory"), because mediastorm uses keys such as "category",
// "resolution" or "audio" for its own values: newznab's numeric category
// must not become the download client category.
var feedAttrNames = map[string]bool{
	"size": true, "magneturl": true, "infohash": true, "seeders": true,
	"peers": true, "leechers": true, "language": true, "grabs": true,
	"files": true, "downloadvolumefactor": true, "uploadvolumefactor": true,
}

func feedAttributes(item rssItem) map[string]string {
	attrs := make(map[string]string, len(item.Attrs))
	for _, a := range item.Attrs {
		name := strings.ToLower(strings.TrimSpace(a.Name))
		switch {
		case name == "":
			continue
		case name == "infohash":
			// Debrid consumers read this internal key with a capital H.
			name = "infoHash"
		case feedAttrNames[name]:
		case name == "group":
			// The newsgroup, not the release group.
			name = "newsgroup"
		default:
			name = "indexer" + strings.ToUpper(name[:1]) + name[1:]
		}
		attrs[name] = a.Value
	}
	return attrs
}

// fetchTorznab makes one Newznab/Torznab API search; callers go through
// searchTorznab, which shares identical calls.
// stealthProxyEndpoint resolves the stealth-proxy endpoint for an indexer that
// has opted in. It never returns "" for an opted-in indexer: when settings
// cannot be read it falls back to the managed default endpoint, so routing stays
// fail-closed — the request goes through the proxy (or fails), but an opted-in
// indexer is never contacted directly with mediastorm's own fingerprint. The
// opt-in decision itself is taken from the IndexerConfig the caller already
// holds, not re-derived from a name lookup that could miss or resolve to the
// wrong entry.
func (s *Service) stealthProxyEndpoint() string {
	if s.cfg != nil {
		if settings, err := s.cfg.Load(); err == nil {
			return settings.EffectiveStealthProxyURL()
		}
	}
	return stealthproxy.DefaultEndpoint()
}
