package metadata

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

// GetCachedOverview returns a title overview from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetCachedOverview(mediaType string, tmdbID int64, tvdbID int64) string {
	mergeOverview := func(existing string, overview string) string {
		if strings.TrimSpace(existing) != "" {
			return existing
		}
		trimmed := strings.TrimSpace(overview)
		if strings.EqualFold(trimmed, "No description available") {
			return ""
		}
		return trimmed
	}

	overview := ""
	if mediaType == "movie" {
		if tmdbID > 0 {
			for _, version := range []string{"v4", "v3", "v2"} {
				cacheID := cacheKey("tmdb", "movie", "details", version, s.client.language, strconv.FormatInt(tmdbID, 10))
				var cached models.Title
				if ok, _ := s.cache.get(cacheID, &cached); ok {
					overview = mergeOverview(overview, cached.Overview)
				}
			}
		}

		movieTVDBID := tvdbID
		if movieTVDBID <= 0 && tmdbID > 0 {
			resolveKey := cacheKey("tvdb", "resolve", "movie", "tmdb", fmt.Sprintf("%d", tmdbID))
			var resolved int64
			if ok, _ := s.cache.get(resolveKey, &resolved); ok && resolved > 0 {
				movieTVDBID = resolved
			}
		}
		if movieTVDBID > 0 {
			cacheID := cacheKey("tvdb", "movie", "details", "v6", s.client.language, strconv.FormatInt(movieTVDBID, 10))
			var cached models.Title
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				overview = mergeOverview(overview, cached.Overview)
			}
		}
	} else {
		if tmdbID > 0 {
			cacheID := cacheKey("tmdb", "series", "details-fallback", "v4", s.client.language, strconv.FormatInt(tmdbID, 10))
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				overview = mergeOverview(overview, cached.Title.Overview)
			}
		}
		if tvdbID > 0 {
			cacheID := seriesDetailsCacheKey(s.client.language, tvdbID, "")
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				overview = mergeOverview(overview, cached.Title.Overview)
			}
		}
	}
	return overview
}

func mergeArtworkURLStrings(existing []string, images []models.Image) []string {
	const maxURLs = 5
	if len(images) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(images))
	for _, url := range existing {
		if key := comparableArtworkURL(url); key != "" {
			seen[key] = struct{}{}
		}
	}
	out := existing
	for _, image := range images {
		if len(out) >= maxURLs {
			break
		}
		key := comparableArtworkURL(image.URL)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, image.URL)
	}
	return out
}

// ClearCache removes all persisted metadata caches, including ID and ratings caches.
func (s *Service) ClearCache() error {
	if err := s.cache.clear(); err != nil {
		return err
	}
	if s.idCache != nil {
		if err := s.idCache.clear(); err != nil {
			return err
		}
	}
	if s.ratingsCache != nil {
		if err := s.ratingsCache.clear(); err != nil {
			return err
		}
	}
	return nil
}

// emptyIMDBIDCacheTTL bounds how long a "no IMDb ID" mapping is trusted.
const emptyIMDBIDCacheTTL = 6 * time.Hour

// getIMDBIDForTMDB returns the IMDB ID for a TMDB ID, using cache when available.
// ID mappings are cached with a longer TTL since they rarely change.
func (s *Service) getIMDBIDForTMDB(ctx context.Context, mediaType string, tmdbID int64) string {
	if tmdbID <= 0 {
		return ""
	}

	// Callers pass both "series" and "tv"; share one cache entry.
	if mediaType == "series" {
		mediaType = "tv"
	}

	// Check ID cache first
	cacheID := cacheKey("id", "tmdb-to-imdb", mediaType, fmt.Sprintf("%d", tmdbID))
	if s.idCache != nil {
		var cached string
		if ok, _ := s.idCache.get(cacheID, &cached); ok {
			if cached != "" {
				return cached
			}
			// Cached miss: only trust it for a short while, TMDB may gain the mapping.
			var negCached string
			if ok, _ := s.idCache.getWithMaxAge(cacheID, &negCached, emptyIMDBIDCacheTTL); ok {
				return ""
			}
		}
	}

	// Fetch from TMDB API
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return ""
	}
	imdbID, err := s.imdbIDFromTMDBDetails(ctx, mediaType, tmdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch IMDB ID for TMDB %s/%d: %v", mediaType, tmdbID, err)
		return ""
	}

	// Cache the result (even empty string to avoid repeated lookups; misses expire after emptyIMDBIDCacheTTL)
	if s.idCache != nil {
		if err := s.idCache.set(cacheID, imdbID); err != nil {
			log.Printf("[metadata] failed to cache IMDB ID mapping: %v", err)
		}
	}

	return imdbID
}

// imdbIDFromTMDBDetails reads the IMDb ID from the cached, deduped details
// request (movies carry imdb_id; series append external_ids). List enrichment
// fetches the same details right after, so the mapping costs no extra call.
// The standalone external_ids endpoint remains the fallback.
func (s *Service) imdbIDFromTMDBDetails(ctx context.Context, mediaType string, tmdbID int64) (string, error) {
	var details *models.Title
	var err error
	switch mediaType {
	case "movie":
		details, err = s.tmdb.movieDetails(ctx, tmdbID)
	case "tv", "series":
		details, err = s.tmdb.seriesDetails(ctx, tmdbID)
	default:
		return s.tmdb.fetchExternalID(ctx, mediaType, tmdbID)
	}
	if err == nil && details != nil {
		return strings.TrimSpace(details.IMDBID), nil
	}
	if ctx.Err() != nil || isTMDBNotFound(err) {
		return "", err
	}
	return s.tmdb.fetchExternalID(ctx, mediaType, tmdbID)
}

// backfillSeriesIMDBID fills the series IMDb ID from the strongest available
// source: an explicit request ID first, then TMDB external IDs. TVDB commonly
// has the TMDB mapping while omitting IMDb from its remote IDs.
func (s *Service) backfillSeriesIMDBID(ctx context.Context, title *models.Title, req models.SeriesDetailsQuery) bool {
	if title == nil {
		return false
	}
	changed := false
	if title.TMDBID == 0 && req.TMDBID > 0 {
		title.TMDBID = req.TMDBID
		changed = true
	}
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		if title.IMDBID != imdbID {
			title.IMDBID = imdbID
			changed = true
		}
		return changed
	}
	if strings.TrimSpace(title.IMDBID) == "" && title.TMDBID > 0 {
		if imdbID := s.getIMDBIDForTMDB(ctx, "tv", title.TMDBID); imdbID != "" {
			title.IMDBID = imdbID
			changed = true
		}
	}
	return changed
}

// getTMDBIDForIMDB returns the TMDB ID for an IMDB ID, using cache when available.
// ID mappings are cached with a longer TTL since they rarely change.
func (s *Service) getTMDBIDForIMDB(ctx context.Context, imdbID string) int64 {
	if imdbID == "" {
		return 0
	}

	// Normalize IMDB ID
	if !strings.HasPrefix(imdbID, "tt") {
		imdbID = "tt" + imdbID
	}

	// Check ID cache first
	cacheID := cacheKey("id", "imdb-to-tmdb", "movie", imdbID)
	var cached int64
	if ok, _ := s.idCache.get(cacheID, &cached); ok {
		return cached
	}

	// Fetch from TMDB API
	tmdbID, err := s.tmdb.findMovieByIMDBID(ctx, imdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch TMDB ID for IMDB %s: %v", imdbID, err)
		return 0
	}

	// Cache the result
	if err := s.idCache.set(cacheID, tmdbID); err != nil {
		log.Printf("[metadata] failed to cache TMDB ID mapping: %v", err)
	}

	return tmdbID
}

// getTMDBIDForIMDBTV returns the TMDB TV show ID for an IMDB ID, using cache when available.
func (s *Service) getTMDBIDForIMDBTV(ctx context.Context, imdbID string) int64 {
	if imdbID == "" {
		return 0
	}
	if !strings.HasPrefix(imdbID, "tt") {
		imdbID = "tt" + imdbID
	}

	cacheID := cacheKey("id", "imdb-to-tmdb", "tv", imdbID)
	var cached int64
	if ok, _ := s.idCache.get(cacheID, &cached); ok {
		return cached
	}

	tmdbID, err := s.tmdb.findTVByIMDBID(ctx, imdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch TMDB TV ID for IMDB %s: %v", imdbID, err)
		return 0
	}

	if err := s.idCache.set(cacheID, tmdbID); err != nil {
		log.Printf("[metadata] failed to cache TMDB TV ID mapping: %v", err)
	}

	return tmdbID
}

func cacheKey(parts ...string) string {
	h := sha1.Sum([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(h[:])
}

// seriesDetailsCacheKey builds the cache key for series details, scoped by the
// active episode ordering. An empty seasonType maps to "default" (the
// auto-detected official/primary ordering).
func seriesDetailsCacheKey(lang string, tvdbID int64, seasonType string) string {
	st := strings.ToLower(strings.TrimSpace(seasonType))
	if st == "" {
		st = "default"
	}
	return cacheKey("tvdb", "series", "details", "v18", lang, strconv.FormatInt(tvdbID, 10), st)
}

func seriesDetailsLiteCacheKey(lang string, tvdbID int64, seasonType string) string {
	st := strings.ToLower(strings.TrimSpace(seasonType))
	if st == "" {
		st = "default"
	}
	return cacheKey("tvdb", "series", "details", "v17-lite", lang, strconv.FormatInt(tvdbID, 10), st)
}

func applyTVDBSeriesIdentity(title *models.Title, extended tvdbSeriesExtendedData) {
	if title == nil {
		return
	}

	originalName := strings.TrimSpace(extended.Name)
	if originalName != "" && !strings.EqualFold(originalName, strings.TrimSpace(title.Name)) {
		title.OriginalName = originalName
	}
	title.Genres = mergeMetadataGenres(title.Genres, tvdbGenreNames(extended.Genres))
	title.CountryCode = strings.TrimSpace(firstNonEmpty(extended.OriginalCountry, extended.OriginalNetwork.Country))
}

func mergeMetadataGenres(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var merged []string
	for _, genres := range groups {
		for _, genre := range genres {
			trimmed := strings.TrimSpace(genre)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, trimmed)
		}
	}
	return merged
}

// ShelfLoadOptions configures fast shelf rendering for list-style endpoints.
type ShelfLoadOptions struct {
	DeferArtwork  bool // use cached artwork; caller can request enrichment after rendering
	Lite          bool
	ArtworkLimit  int
	SortBy        string
	SortDirection string
}

func shelfLoadArtworkLimit(opts ShelfLoadOptions) int {
	if opts.ArtworkLimit > 0 {
		return opts.ArtworkLimit
	}
	if opts.Lite {
		return customListLiteArtworkLimit
	}
	return customListShelfArtworkLimit
}

// Trending returns a list of trending titles for the given media type (series|movie).
// Uses MDBList curated lists for both movies and TV shows.
func (s *Service) Trending(ctx context.Context, mediaType string) ([]models.TrendingItem, error) {
	return s.TrendingWithOptions(ctx, mediaType, ShelfLoadOptions{})
}
