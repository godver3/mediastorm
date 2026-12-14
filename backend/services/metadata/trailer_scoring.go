package metadata

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"

	"novastream/models"
)

func scoreTrailerCandidate(t *models.Trailer) int {
	if t == nil {
		return 0
	}
	score := 0
	switch strings.ToLower(strings.TrimSpace(t.Type)) {
	case "trailer":
		score += 100
	case "teaser":
		score += 60
	case "clip":
		score += 40
	default:
		score += 10
	}
	if t.Official {
		score += 25
	}
	lang := strings.ToLower(strings.TrimSpace(t.Language))
	if strings.HasPrefix(lang, "en") {
		score += 15
	}
	if t.Resolution >= 1080 {
		score += 10
	} else if t.Resolution >= 720 {
		score += 6
	}
	if strings.EqualFold(t.Site, "youtube") {
		score += 5
	}
	if strings.EqualFold(t.Source, "tmdb") {
		score += 3
	}

	// Name-based scoring adjustments
	nameLower := strings.ToLower(t.Name)

	// Bonus for "Official Trailer" in name - these are the main trailers
	if strings.Contains(nameLower, "official trailer") {
		score += 20
	}

	// Bonus for "Final Trailer" in name - often the best/most complete trailer
	if strings.Contains(nameLower, "final trailer") {
		score += 18
	}

	// Bonus for "Series Trailer" in name
	if strings.Contains(nameLower, "series trailer") {
		score += 15
	}

	// Penalize promotional/non-trailer content
	promoKeywords := []string{"best reviewed", "pre-order", "recap", "behind the scenes", "making of", "featurette"}
	for _, keyword := range promoKeywords {
		if strings.Contains(nameLower, keyword) {
			score -= 50
			break
		}
	}

	return score
}

func normalizeMediaTypeForTrailers(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies", "film", "films":
		return "movie"
	default:
		return "tv"
	}
}

func parseTMDBIDFromTitleID(titleID string) int64 {
	trimmed := strings.TrimSpace(titleID)
	if trimmed == "" {
		return 0
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "tmdb:") {
		parts := strings.Split(trimmed, ":")
		last := strings.TrimSpace(parts[len(parts)-1])
		if id, err := strconv.ParseInt(last, 10, 64); err == nil {
			return id
		}
	}
	if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return id
	}
	return 0
}

func deriveTrailerMetadata(urlStr string) (site string, key string, embedURL string, thumb string) {
	parsed, err := url.Parse(urlStr)
	if err != nil || parsed == nil {
		return "", "", "", ""
	}
	host := strings.ToLower(parsed.Host)
	switch {
	case strings.Contains(host, "youtube.com") || strings.Contains(host, "youtu.be"):
		site = "YouTube"
		key = extractYouTubeID(parsed)
		if key != "" {
			embedURL = fmt.Sprintf("https://www.youtube.com/embed/%s", key)
			thumb = fmt.Sprintf("https://img.youtube.com/vi/%s/hqdefault.jpg", key)
		}
	case strings.Contains(host, "vimeo.com"):
		site = "Vimeo"
		key = strings.Trim(strings.TrimPrefix(parsed.Path, "/"), "/")
		if key != "" {
			embedURL = fmt.Sprintf("https://player.vimeo.com/video/%s", key)
		}
	default:
		site = parsed.Host
	}
	return site, key, embedURL, thumb
}

func extractYouTubeID(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Host)
	switch {
	case strings.Contains(host, "youtu.be"):
		return strings.Trim(strings.TrimSpace(u.Path), "/")
	case strings.Contains(host, "youtube.com"):
		if strings.HasPrefix(u.Path, "/watch") {
			return strings.TrimSpace(u.Query().Get("v"))
		}
		path := strings.Trim(u.Path, "/")
		parts := strings.Split(path, "/")
		if len(parts) >= 2 && strings.EqualFold(parts[0], "embed") {
			return parts[1]
		}
		if len(parts) >= 2 && strings.EqualFold(parts[0], "v") {
			return parts[1]
		}
	}
	return ""
}

func extractYearCandidate(value string) int {
	value = strings.TrimSpace(value)
	if len(value) >= 4 {
		for i := 0; i+4 <= len(value); i++ {
			segment := value[i : i+4]
			if y, err := strconv.Atoi(segment); err == nil {
				return y
			}
		}
	}
	if y, err := strconv.Atoi(value); err == nil {
		return y
	}
	return 0
}

// ResolveIMDBID attempts to find an IMDB ID for a title through TVDB, then TMDB.
// This is useful as a fallback when Cinemeta doesn't have a match.
// Returns empty string if no IMDB ID can be found.
func (s *Service) ResolveIMDBID(ctx context.Context, title string, mediaType string, year int) string {
	if s == nil || s.client == nil {
		return ""
	}

	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}

	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType != "movie" {
		mediaType = "series"
	}

	metadataTracef("[metadata] ResolveIMDBID called: title=%q, mediaType=%q, year=%d", title, mediaType, year)

	var results []tvdbSearchResult
	var err error

	if s.client.isConfigured() {
		// Search based on media type
		if mediaType == "movie" {
			results, err = s.searchTVDBMovie(title, year, "")
		} else {
			results, err = s.searchTVDBSeries(title, year, "")
		}

		if err != nil {
			log.Printf("[metadata] ResolveIMDBID TVDB search failed: %v", err)
			results = nil
		}

		// TVDB applies the year filter strictly, but announced and regional movie
		// release years often move by one. Retry without the remote year filter and
		// validate the returned year locally before accepting an IMDb ID.
		if len(results) == 0 && year > 0 {
			if mediaType == "movie" {
				results, err = s.searchTVDBMovie(title, 0, "")
			} else {
				results, err = s.searchTVDBSeries(title, 0, "")
			}
			if err != nil {
				log.Printf("[metadata] ResolveIMDBID TVDB search without year failed: %v", err)
				results = nil
			}
		}
	}

	if result, ok := selectIMDBResolutionTVDBSearchResult(title, year, results); ok {
		for _, remote := range result.RemoteIDs {
			id := strings.TrimSpace(remote.ID)
			if id == "" {
				continue
			}
			sourceName := strings.ToLower(strings.TrimSpace(remote.SourceName))
			if strings.Contains(sourceName, "imdb") {
				metadataTracef("[metadata] ResolveIMDBID found IMDB ID=%s for %q via validated TVDB result %q", id, title, result.Name)
				return id
			}
		}
	} else if len(results) > 0 {
		log.Printf("[metadata] ResolveIMDBID rejected %d nonmatching TVDB result(s) for title=%q year=%d", len(results), title, year)
	}

	searchResults, searchErr := s.Search(ctx, title, mediaType)
	if searchErr != nil {
		log.Printf("[metadata] ResolveIMDBID TMDB fallback search failed: %v", searchErr)
		return ""
	}
	for _, result := range searchResults {
		candidate := result.Title
		if !normalizedListTitleEqual(title, candidate.Name) && !normalizedListTitleEqual(title, candidate.OriginalName) {
			matchedAlias := false
			for _, alias := range candidate.AlternateTitles {
				if normalizedListTitleEqual(title, alias) {
					matchedAlias = true
					break
				}
			}
			if !matchedAlias {
				continue
			}
		}
		if year > 0 && candidate.Year > 0 && !releaseYearsClose(year, candidate.Year) {
			continue
		}
		if imdbID := strings.TrimSpace(candidate.IMDBID); imdbID != "" {
			return imdbID
		}
		if candidate.TMDBID > 0 {
			if imdbID := s.getIMDBIDForTMDB(ctx, mediaType, candidate.TMDBID); imdbID != "" {
				metadataTracef("[metadata] ResolveIMDBID found IMDB ID=%s for %q via TMDB ID %d", imdbID, title, candidate.TMDBID)
				return imdbID
			}
		}
	}

	metadataTracef("[metadata] ResolveIMDBID found no IMDb ID for %q", title)
	return ""
}

// HistoryChecker provides watch history lookups for pre-filtering custom lists.
type HistoryChecker interface {
	GetWatchHistoryItem(userID, mediaType, itemID string) (*models.WatchHistoryItem, error)
}

// CustomListOptions configures filtering and pagination for GetCustomList.
type CustomListOptions struct {
	DeferArtwork         bool // use cached artwork for the initial response
	DeferEnrichment      bool // return stable list rows before metadata is hydrated
	Limit                int
	Offset               int
	HideUnreleased       bool
	HideUnreleasedMovies bool
	HideUnreleasedShows  bool
	HideWatched          bool
	Lite                 bool // true skips expensive nonessential enrichment for fast shelf loads
	ArtworkLimit         int  // optional cap for blocking artwork enrichment
	UserID               string
	HistorySvc           HistoryChecker // nil if hideWatched is false
	Label                string         // optional display name for progress tracking (e.g. shelf name)
	SuppressProgress     bool           // true for background/internal refreshes that should not surface in UI progress
	// PreQuery, when set, filters and orders the list before pagination so only
	// the requested page is enriched. It receives one row per list item (source
	// rows built from MDBList's title, year, media type and IDs, or the cached
	// enriched rows on a cache hit) and returns the indexes of the rows to keep,
	// in display order. Totals reflect the rows it keeps.
	PreQuery func(rows []models.TrendingItem) []int
}

// applyCustomListPreQuery reorders items by the indexes PreQuery returned.
// Out-of-range and repeated indexes are ignored.
func applyCustomListPreQuery[T any](items []T, rows []models.TrendingItem, preQuery func([]models.TrendingItem) []int) []T {
	order := preQuery(rows)
	result := make([]T, 0, len(order))
	seen := make([]bool, len(items))
	for _, idx := range order {
		if idx < 0 || idx >= len(items) || seen[idx] {
			continue
		}
		seen[idx] = true
		result = append(result, items[idx])
	}
	return result
}

// SourceTitlesAreDisplayNames reports whether list source titles (MDBList's
// English titles) can stand in for the enriched display names when sorting or
// filtering by name. Enrichment replaces names with TVDB translations for
// other metadata languages, so name-based queries need the enriched list there.
func (s *Service) SourceTitlesAreDisplayNames() bool {
	if s == nil || s.client == nil {
		return true
	}
	language := strings.TrimSpace(s.client.language)
	return language == "" || strings.EqualFold(normalizeTVDBLanguage(language), "eng")
}

const (
	foregroundCustomListEnrichConcurrency = 16
	backgroundCustomListEnrichConcurrency = 4
	customListShelfArtworkLimit           = 40
	customListLiteArtworkLimit            = 20
)

// GetCustomListForCalendar fetches a custom MDBList with the lighter-weight options calendar needs.
func (s *Service) GetCustomListForCalendar(ctx context.Context, listURL string, limit int, label string) ([]models.TrendingItem, error) {
	items, _, _, err := s.GetCustomList(ctx, listURL, CustomListOptions{
		Limit: limit,
		Label: label,
	})
	return items, err
}

func (s *Service) singleflightCachedFetch(ctx context.Context, key string, fetch func() (any, error)) (any, error) {
	call := &cachedFetchInflightResult{done: make(chan struct{})}
	actual, loaded := s.cachedFetchInFlight.LoadOrStore(key, call)
	if loaded {
		inflight := actual.(*cachedFetchInflightResult)
		select {
		case <-inflight.done:
			return inflight.value, inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() {
		s.cachedFetchInFlight.Delete(key)
		close(call.done)
	}()

	value, err := fetch()
	call.value = value
	call.err = err
	return value, err
}

// TVDB v4 accepts meta=translations on movie and series extended records and
// meta=episodes on series; artworks, seasons and trailers are always included.
// Callers' meta lists therefore collapse to one record per entity (requested
// with translations, so language lookups need no separate call) plus a series
// variant with episodes.
const (
	tvdbExtendedMetaTranslations = "translations"
	tvdbExtendedMetaEpisodes     = "episodes"
)

// cachedMovieExtended fetches TVDB movie extended data with file caching. The
// meta argument is accepted for call-site clarity; every movie variant is the
// same record.
func (s *Service) cachedMovieExtended(tvdbID int64, meta []string) (tvdbMovieExtendedData, error) {
	cacheID := movieExtendedCacheID(tvdbID)
	var cached tvdbMovieExtendedData
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached tvdbMovieExtendedData
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached, nil
		}
		result, err := s.client.movieExtended(tvdbID, []string{tvdbExtendedMetaTranslations})
		if err != nil {
			return tvdbMovieExtendedData{}, err
		}
		_ = s.cache.set(cacheID, result)
		return result, nil
	})
	if err != nil {
		return tvdbMovieExtendedData{}, err
	}
	result, _ := value.(tvdbMovieExtendedData)
	return result, nil
}

// cachedSeriesExtended fetches TVDB series extended data with file caching.
// Requests naming episodes share the episodes variant; all others share the
// translations variant, falling back to a cached episodes variant (a superset
// apart from translations) before fetching.
func (s *Service) cachedSeriesExtended(tvdbID int64, meta []string) (tvdbSeriesExtendedData, error) {
	for _, m := range meta {
		if strings.EqualFold(strings.TrimSpace(m), tvdbExtendedMetaEpisodes) {
			return s.cachedSeriesExtendedVariant(tvdbID, tvdbExtendedMetaEpisodes)
		}
	}
	var cached tvdbSeriesExtendedData
	if ok, _ := s.cache.get(seriesExtendedCacheID(tvdbID, tvdbExtendedMetaTranslations), &cached); ok {
		return cached, nil
	}
	if ok, _ := s.cache.get(seriesExtendedCacheID(tvdbID, tvdbExtendedMetaEpisodes), &cached); ok {
		return cached, nil
	}
	return s.cachedSeriesExtendedVariant(tvdbID, tvdbExtendedMetaTranslations)
}

func movieExtendedCacheID(tvdbID int64) string {
	return cacheKey("tvdb", "movie", "extended", "v2", fmt.Sprintf("%d", tvdbID), tvdbExtendedMetaTranslations)
}

func seriesExtendedCacheID(tvdbID int64, variant string) string {
	return cacheKey("tvdb", "series", "extended", "v2", fmt.Sprintf("%d", tvdbID), variant)
}
