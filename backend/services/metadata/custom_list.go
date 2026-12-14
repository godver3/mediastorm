package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

func (s *Service) resolveTMDBMovieByTitleYear(ctx context.Context, title string, year int) int64 {
	if ctx.Err() != nil {
		return 0
	}
	if s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return 0
	}
	cacheID := cacheKey(
		"tmdb", "resolve", "movie", "title-year", "v1",
		s.tmdb.language,
		strings.ToLower(strings.TrimSpace(title)),
		strconv.Itoa(year),
	)
	if s.idCache != nil {
		var cached cachedTMDBMovieTitleYearResolution
		if ok, _ := s.idCache.get(cacheID, &cached); ok && cached.TMDBID > 0 {
			return cached.TMDBID
		}
	}
	failureCacheID := cacheKey(cacheID, "not-found-v2")
	if s.cache != nil {
		var cached cachedTMDBMovieTitleYearResolution
		if ok, _ := s.cache.getWithMaxAge(failureCacheID, &cached, tmdbMovieTitleYearFailureTTL); ok && cached.Failed {
			return 0
		}
	}
	results, err := s.tmdb.searchTitles(ctx, title, "movie", 5, false)
	if err != nil {
		log.Printf("[metadata] tmdb movie title/year fallback search error title=%q year=%d err=%v", title, year, err)
		// Transport failures/cancellation are not evidence of an absent title.
		var status *tmdbHTTPError
		if errors.As(err, &status) && status.StatusCode == http.StatusNotFound && s.cache != nil {
			_ = s.cache.set(failureCacheID, cachedTMDBMovieTitleYearResolution{Failed: true})
		}
		return 0
	}
	selected, ok := selectTMDBMovieSearchResult(title, year, results)
	if !ok {
		log.Printf("[metadata] tmdb movie title/year fallback found no exact match title=%q year=%d results=%d", title, year, len(results))
		if s.cache != nil {
			_ = s.cache.set(failureCacheID, cachedTMDBMovieTitleYearResolution{Failed: true})
		}
		return 0
	}
	if s.idCache != nil {
		_ = s.idCache.set(cacheID, cachedTMDBMovieTitleYearResolution{TMDBID: selected.Title.TMDBID})
	}
	return selected.Title.TMDBID
}

func selectTMDBMovieSearchResult(title string, year int, results []models.SearchResult) (models.SearchResult, bool) {
	for _, result := range results {
		if !strings.EqualFold(strings.TrimSpace(result.Title.MediaType), "movie") {
			continue
		}
		if result.Title.TMDBID <= 0 {
			continue
		}
		if !normalizedListTitleYearEqual(title, result.Title.Name, year) && !normalizedListTitleYearEqual(title, result.Title.OriginalName, year) {
			continue
		}
		if year > 0 && result.Title.Year > 0 && result.Title.Year != year {
			continue
		}
		return result, true
	}
	return models.SearchResult{}, false
}

func customListTVDBSearchResultMatches(item mdblistItem, result tvdbSearchResult) bool {
	if imdbID := strings.ToLower(strings.TrimSpace(item.IMDBID)); imdbID != "" && len(result.RemoteIDs) > 0 {
		for _, remote := range result.RemoteIDs {
			if strings.EqualFold(strings.TrimSpace(remote.ID), imdbID) {
				return true
			}
		}
		return false
	}
	if !tvdbSearchResultTitleMatches(item.Title, result) {
		return false
	}
	if item.ReleaseYear <= 0 {
		return true
	}
	resultYear, ok := parseTVDBSearchYear(result.Year)
	if !ok {
		return true
	}
	return resultYear == item.ReleaseYear
}

func tvdbSearchResultTitleMatches(title string, result tvdbSearchResult) bool {
	if normalizedListTitleEqual(title, result.Name) {
		return true
	}
	for _, translation := range result.Translations {
		if normalizedListTitleEqual(title, translation) {
			return true
		}
	}
	return false
}

func normalizedListTitleEqual(left, right string) bool {
	leftNorm := normalizeListTitleForMatch(left)
	rightNorm := normalizeListTitleForMatch(right)
	if leftNorm == "" || rightNorm == "" {
		return false
	}
	return leftNorm == rightNorm || stripLeadingListTitleArticle(leftNorm) == stripLeadingListTitleArticle(rightNorm)
}

// normalizedListTitleYearEqual accepts provider display titles that append the
// already-known release year, such as "Dark Matter (2024)". Some sync sources
// use that form to disambiguate remakes while TMDB returns the canonical title
// without the suffix.
func normalizedListTitleYearEqual(left, right string, year int) bool {
	if normalizedListTitleEqual(left, right) {
		return true
	}
	if year <= 0 {
		return false
	}
	return normalizedListTitleEqual(stripTrailingListTitleYear(left, year), stripTrailingListTitleYear(right, year))
}

func stripTrailingListTitleYear(title string, year int) string {
	title = strings.TrimSpace(title)
	for _, suffix := range []string{
		fmt.Sprintf(" (%d)", year),
		fmt.Sprintf(" [%d]", year),
	} {
		if strings.HasSuffix(title, suffix) {
			return strings.TrimSpace(strings.TrimSuffix(title, suffix))
		}
	}
	return title
}

func normalizeListTitleForMatch(title string) string {
	title = strings.ToLower(strings.TrimSpace(title))
	var b strings.Builder
	lastWasSpace := true
	for _, r := range title {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastWasSpace = false
		case !lastWasSpace:
			b.WriteByte(' ')
			lastWasSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func stripLeadingListTitleArticle(title string) string {
	for _, article := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(title, article) {
			return strings.TrimSpace(strings.TrimPrefix(title, article))
		}
	}
	return title
}

func parseTVDBSearchYear(year string) (int, bool) {
	year = strings.TrimSpace(year)
	if len(year) >= 4 {
		year = year[:4]
	}
	if year == "" {
		return 0, false
	}
	parsed, err := strconv.Atoi(year)
	if err != nil || parsed <= 0 {
		return 0, false
	}
	return parsed, true
}

// GetCustomList fetches items from a custom MDBList URL and returns them as TrendingItems.
// Pre-filters watched/unreleased items before enrichment so only displayed items incur full
// TVDB lookups. Returns (items, filteredTotal, unfilteredTotal, error).
func (s *Service) GetCustomList(ctx context.Context, listURL string, opts CustomListOptions) ([]models.TrendingItem, int, int, error) {
	if opts.DeferArtwork {
		ctx = withDeferredShelfArtwork(ctx)
	}
	listURL = resolveStreamingListURL(listURL)
	hideMovies := opts.HideUnreleased || opts.HideUnreleasedMovies
	hideShows := opts.HideUnreleased || opts.HideUnreleasedShows
	filterReleases := hideMovies || hideShows
	liteMovieEnrichment := opts.Lite || opts.Limit <= 0
	cacheMode := "full"
	if opts.Lite {
		cacheMode = "fast"
	} else if liteMovieEnrichment {
		cacheMode = "lite"
	}

	// Check full-list cache first (only populated when no filtering was applied)
	cacheID := cacheKey("mdblist", "custom", "v8", cacheMode, listURL, s.client.language)
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		log.Printf("[metadata] custom list cache hit for %s (%d items)", listURL, len(cached))
		unfilteredTotal := len(cached)
		result := cached
		if filterReleases || opts.HideWatched {
			result = s.filterCachedCustomList(ctx, cached, opts)
		}
		if opts.PreQuery != nil {
			result = applyCustomListPreQuery(result, result, opts.PreQuery)
		}
		total := len(result)
		// Apply offset + limit only after request-specific filtering.
		if opts.Offset > 0 {
			if opts.Offset >= len(result) {
				return []models.TrendingItem{}, total, unfilteredTotal, nil
			}
			result = result[opts.Offset:]
		}
		if opts.Limit > 0 && opts.Limit < len(result) {
			result = result[:opts.Limit]
		}
		artworkLimit := customListArtworkLimit(opts)
		genresUpdated := false
		if opts.Lite {
			genresUpdated = s.enrichLiteMissingGenres(ctx, result)
		}
		artworkCacheUpdated := s.enrichShelfArtworkForLoad(ctx, result, artworkLimit, opts.DeferArtwork)
		if opts.Lite && (genresUpdated || artworkCacheUpdated || (opts.Offset == 0 && artworkLimit > customListLiteArtworkLimit)) {
			_ = s.cache.set(cacheID, cached)
		}
		s.finalizeTrendingReleaseStatuses(result)
		return result, total, unfilteredTotal, nil
	}

	var progressID string
	if !opts.SuppressProgress {
		// Register progress task for custom list enrichment
		progressID = "custom-list:" + listURL
		// Use caller-provided label (shelf name) if available, otherwise derive from URL
		progressLabel := opts.Label
		if progressLabel == "" {
			progressLabel = "Custom List"
			if parsed, err := url.Parse(listURL); err == nil {
				parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
				// MDBList URLs end with /json — use the segment before it
				for i := len(parts) - 1; i >= 0; i-- {
					if !strings.EqualFold(parts[i], "json") && parts[i] != "" {
						progressLabel = parts[i]
						break
					}
				}
			}
		}
		cleanup := s.startProgressTask(progressID, progressLabel, "fetching", 0)
		defer cleanup()
	}

	// Fetch raw items from MDBList API
	rawItems, err := s.cachedCustomListSource(ctx, listURL)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("failed to fetch custom MDBList: %w", err)
	}

	unfilteredTotal := len(rawItems)
	log.Printf("[metadata] fetched %d items from custom MDBList: %s", unfilteredTotal, listURL)

	remaining := rawItems

	// Pre-filter watched items (instant, uses IDs already present)
	if opts.HideWatched && opts.UserID != "" && opts.HistorySvc != nil {
		remaining = filterWatchedMDBListItems(remaining, opts.UserID, opts.HistorySvc)
	}

	// Pre-filter unreleased items (lightweight concurrent check)
	if filterReleases {
		remaining = s.preFilterUnreleasedTypes(ctx, remaining, hideMovies, hideShows)
	}

	// Sort/filter on source fields before pagination so only the page is enriched.
	if opts.PreQuery != nil {
		rows := make([]models.TrendingItem, len(remaining))
		for i, item := range remaining {
			rows[i] = buildLiteCustomListItem(item)
		}
		remaining = applyCustomListPreQuery(remaining, rows, opts.PreQuery)
	}

	filteredTotal := len(remaining)

	// Apply offset + limit to get only the items that need full enrichment
	itemsToEnrich := remaining
	if opts.Offset > 0 {
		if opts.Offset >= len(itemsToEnrich) {
			return []models.TrendingItem{}, filteredTotal, unfilteredTotal, nil
		}
		itemsToEnrich = itemsToEnrich[opts.Offset:]
	}
	if opts.Limit > 0 && opts.Limit < len(itemsToEnrich) {
		itemsToEnrich = itemsToEnrich[:opts.Limit]
	}

	log.Printf("[metadata] enriching %d items (filtered=%d, unfiltered=%d, offset=%d, limit=%d)",
		len(itemsToEnrich), filteredTotal, unfilteredTotal, opts.Offset, opts.Limit)
	if opts.Lite {
		log.Printf("[metadata] using fast custom list enrichment for %s", listURL)
	} else if liteMovieEnrichment {
		log.Printf("[metadata] using lite movie enrichment for uncapped custom list: %s", listURL)
	}

	// User-facing requests get more enrichment slots; background refreshes stay
	// quieter so they do not crowd out interactive navigation.
	if progressID != "" {
		s.updateProgressPhase(progressID, "enriching", len(itemsToEnrich))
	}
	maxConcurrentEnrich := foregroundCustomListEnrichConcurrency
	if opts.SuppressProgress {
		maxConcurrentEnrich = backgroundCustomListEnrichConcurrency
	}
	sem := make(chan struct{}, maxConcurrentEnrich)
	var wg sync.WaitGroup
	results := make([]models.TrendingItem, len(itemsToEnrich))

	for i, item := range itemsToEnrich {
		wg.Add(1)
		go func(idx int, it mdblistItem) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if opts.DeferEnrichment {
				results[idx] = buildLiteCustomListItem(it)
			} else if opts.Lite {
				results[idx] = s.enrichLiteCustomListItem(ctx, it)
			} else {
				results[idx] = s.enrichCustomListItem(ctx, it, liteMovieEnrichment)
			}
			if progressID != "" {
				s.incrementProgress(progressID)
			}
		}(i, item)
	}
	wg.Wait()
	// A cancelled request leaves unenriched slots; never cache or return them.
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	s.enrichShelfArtworkForLoad(ctx, results, customListArtworkLimit(opts), opts.DeferArtwork)

	// Only cache full-list results when no filtering was applied
	if !opts.DeferEnrichment && !opts.HideWatched && !filterReleases && opts.PreQuery == nil && opts.Offset == 0 &&
		(opts.Limit == 0 || opts.Limit >= unfilteredTotal) && len(results) > 0 {
		_ = s.cache.set(cacheID, results)
		log.Printf("[metadata] cached %d enriched items for custom list: %s", len(results), listURL)
	}

	s.finalizeTrendingReleaseStatuses(results)
	return results, filteredTotal, unfilteredTotal, nil
}

// CuratedItem represents a single item in a curated list provided by the caller.
type CuratedItem struct {
	Title     string `json:"title"`
	Year      int    `json:"year"`
	IMDBID    string `json:"imdbId"`
	TMDBID    int64  `json:"tmdbId,omitempty"`
	TVDBID    int64  `json:"tvdbId,omitempty"`
	MediaType string `json:"mediaType"`
	// Base metadata supplied by a catalog; optional fields never determine identity.
	PosterURL   string   `json:"posterUrl,omitempty"`
	BackdropURL string   `json:"backdropUrl,omitempty"`
	Overview    string   `json:"overview,omitempty"`
	Genres      []string `json:"genres,omitempty"`
	// RuntimeMinutes is optional catalog metadata (e.g. the MDBList list API).
	RuntimeMinutes int `json:"runtimeMinutes,omitempty"`
	// CatalogMetadata marks catalogs (Stremio add-ons) whose own artwork,
	// name, description and genres are kept over provider enrichment.
	CatalogMetadata bool `json:"catalogMetadata,omitempty"`
	// IMDBRating is a catalog-supplied IMDb rating (0-10).
	IMDBRating float64 `json:"imdbRating,omitempty"`
}

const tmdbMovieTitleYearFailureTTL = 10 * time.Minute

type cachedTMDBMovieTitleYearResolution struct {
	TMDBID int64 `json:"tmdbId,omitempty"`
	Failed bool  `json:"failed,omitempty"`
}

// curatedItemMediaType normalizes a curated item's media type to "movie" or "series".
func curatedItemMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "show", "series", "tv", "anime":
		return "series"
	default:
		return "movie"
	}
}

func (s *Service) curatedListCacheID(items []CuratedItem) string {
	identities := make([]string, len(items))
	for i, item := range items {
		mediaType := curatedItemMediaType(item.MediaType)
		switch {
		case strings.TrimSpace(item.IMDBID) != "":
			identities[i] = "imdb:" + strings.TrimSpace(item.IMDBID)
		case item.TMDBID > 0:
			identities[i] = fmt.Sprintf("tmdb:%s:%d", mediaType, item.TMDBID)
		case item.TVDBID > 0:
			identities[i] = fmt.Sprintf("tvdb:%s:%d", mediaType, item.TVDBID)
		default:
			identities[i] = fmt.Sprintf("title:%s:%d", strings.ToLower(strings.TrimSpace(item.Title)), item.Year)
		}
	}
	return cacheKey("curated", "v10", strings.Join(identities, ","), s.client.language)
}

func (s *Service) cachedCuratedList(ctx context.Context, cacheID, label string) ([]models.TrendingItem, bool) {
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); !ok || len(cached) == 0 {
		return nil, false
	}
	log.Printf("[metadata] curated list cache hit for %q (%d items)", label, len(cached))
	s.enrichShelfArtwork(ctx, cached, customListShelfArtworkLimit)
	s.finalizeTrendingReleaseStatuses(cached)
	return cached, true
}

// GetCuratedList enriches a caller-provided list of curated items (identified by
// IMDB ID) and returns them as TrendingItems, using the same concurrent enrichment
// pipeline as custom MDBList lists.
func (s *Service) GetCuratedList(ctx context.Context, items []CuratedItem, label string) ([]models.TrendingItem, error) {
	return s.GetCuratedListWithOptions(ctx, items, label, ShelfLoadOptions{})
}
