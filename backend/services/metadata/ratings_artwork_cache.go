package metadata

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

// warmRatingsForCachedItems fetches MDBList ratings for all items in the metadata cache
// (trending lists, custom lists, etc.) that don't already have ratings on disk.
func (s *Service) warmRatingsForCachedItems(ctx context.Context) {
	if s.mdblist == nil || !s.mdblist.IsEnabled() {
		return
	}

	type ratingJob struct {
		imdbID    string
		mediaType string // "movie" or "show"
	}
	seen := make(map[string]bool)
	var jobs []ratingJob

	addItems := func(items []models.TrendingItem) {
		for _, item := range items {
			id := item.Title.IMDBID
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			mt := "movie"
			if item.Title.MediaType == "series" {
				mt = "show"
			}
			// Only add if not already in disk cache
			if s.mdblistFullRatingsCached(id, mt) == nil {
				jobs = append(jobs, ratingJob{imdbID: id, mediaType: mt})
			}
		}
	}

	// Scan ALL cached list files in the metadata cache directory.
	// Any file that deserialises as []TrendingItem with IMDB IDs is included.
	// This covers trending, custom MDBList lists, streaming service lists,
	// genre discovery, AI recommendations — anything the user has ever browsed.
	entries, err := os.ReadDir(s.cache.dir)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			// Strip the .json extension to get the cache key
			key := strings.TrimSuffix(entry.Name(), ".json")
			var items []models.TrendingItem
			if ok, _ := s.cache.get(key, &items); ok && len(items) > 0 {
				addItems(items)
			}
		}
	}

	// Items from external providers (watchlist, continue watching, user custom lists)
	if s.ratingItemsFn != nil {
		for _, item := range s.ratingItemsFn() {
			id := item.ImdbID
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			mt := "movie"
			if item.MediaType == "series" {
				mt = "show"
			}
			if s.mdblistFullRatingsCached(id, mt) == nil {
				jobs = append(jobs, ratingJob{imdbID: id, mediaType: mt})
			}
		}
	}

	if len(jobs) == 0 {
		log.Printf("[metadata] cache manager: all %d cached items already have ratings on disk", len(seen))
		return
	}

	log.Printf("[metadata] cache manager: warming ratings for %d/%d items (rest already on disk)", len(jobs), len(jobs)+len(seen)-len(jobs))

	// Single sequential worker to respect MDBList rate limits (~2 req/sec).
	// On 429 errors, apply exponential backoff and abort after consecutive failures.
	fetched := 0
	consecutive429 := 0
	const max429Retries = 5
	backoff429 := 30 * time.Second
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		// GetMDBListAllRatings checks disk cache first, then API, then persists to disk
		if _, err := s.GetMDBListAllRatings(ctx, j.imdbID, j.mediaType); err != nil {
			if strings.Contains(err.Error(), "status 429") {
				consecutive429++
				if consecutive429 >= max429Retries {
					log.Printf("[metadata] cache manager: aborting ratings warm after %d consecutive 429s", consecutive429)
					break
				}
				log.Printf("[metadata] cache manager: 429 for %s, backing off %v (%d/%d)", j.imdbID, backoff429, consecutive429, max429Retries)
				select {
				case <-time.After(backoff429):
				case <-ctx.Done():
				}
				backoff429 *= 2
			} else {
				log.Printf("[metadata] cache manager: rating warm error for %s: %v", j.imdbID, err)
			}
		} else {
			fetched++
			consecutive429 = 0
			backoff429 = 30 * time.Second
		}
	}
	log.Printf("[metadata] cache manager: ratings warm complete — fetched %d, total cached %d", fetched, len(seen))
}

// UpdateAPIKeys updates the API keys for TVDB, TMDB, and AI recommendation clients
// This allows hot reloading when settings change
func (s *Service) UpdateAPIKeys(tvdbAPIKey, tmdbAPIKey, language string, aiConfigs ...AIConfig) {
	s.client = newTVDBClient(tvdbAPIKey, language, &http.Client{}, s.ttlHours)
	s.tmdb = newTMDBClient(tmdbAPIKey, language, &http.Client{}, s.cache)
	if len(aiConfigs) > 0 {
		s.ai = newAIClient(aiConfigs[0], &http.Client{}, s.cache)
	}

	// Clear all cached metadata so fresh data is fetched with new API keys
	if err := s.cache.clear(); err != nil {
		log.Printf("[metadata] warning: failed to clear cache: %v", err)
	} else {
		log.Printf("[metadata] cleared metadata cache due to API key change")
	}
	// Also clear ID mapping cache
	if s.idCache != nil {
		if err := s.idCache.clear(); err != nil {
			log.Printf("[metadata] warning: failed to clear ID cache: %v", err)
		}
	}
}

// UpdateMDBListSettings updates the MDBList client configuration
func (s *Service) UpdateMDBListSettings(cfg MDBListConfig) {
	if s.mdblist != nil {
		s.mdblist.UpdateSettings(cfg.APIKey, cfg.EnabledRatings, cfg.Enabled)
		log.Printf("[metadata] updated MDBList settings (enabled=%v, ratings=%v)", cfg.Enabled, cfg.EnabledRatings)
	}
}

// MDBListIsEnabled returns whether MDBList is enabled and has an API key configured.
func (s *Service) MDBListIsEnabled() bool {
	if s.mdblist == nil {
		return false
	}
	return s.mdblist.IsEnabled()
}

// ratingsDiskCacheKey returns a stable cache key for ratings stored on disk.
func ratingsDiskCacheKey(imdbID, mediaType string) string {
	return cacheKey("ratings", "all", mediaType, imdbID)
}

// GetMDBListAllRatings returns all ratings for a title without filtering by enabled display settings.
// Results are persisted to disk cache so they survive restarts.
func (s *Service) GetMDBListAllRatings(ctx context.Context, imdbID, mediaType string) ([]models.Rating, error) {
	if s.mdblist == nil || s.ratingsCache == nil {
		return nil, nil
	}
	// Check disk cache first
	key := ratingsDiskCacheKey(imdbID, mediaType)
	var cached []models.Rating
	if ok, _ := s.ratingsCache.get(key, &cached); ok {
		return cached, nil
	}
	// Also check negative cache (404s cached with shorter TTL)
	negKey := ratingsDiskCacheKey(imdbID, mediaType) + "_notfound"
	var negCached struct{}
	if ok, _ := s.ratingsCache.getWithMaxAge(negKey, &negCached, 24*time.Hour); ok {
		return nil, nil // Known missing — skip API call
	}
	// Fetch from API
	ratings, err := s.mdblist.GetAllRatings(ctx, imdbID, mediaType)
	if err != nil {
		// Cache 404s so we don't re-fetch every warm-up cycle
		if strings.Contains(err.Error(), "status: 404") {
			_ = s.ratingsCache.set(negKey, struct{}{})
		}
		return nil, err
	}
	// Persist to disk (even empty results to avoid repeated lookups)
	if ratings == nil {
		ratings = []models.Rating{}
	}
	_ = s.ratingsCache.set(key, ratings)
	return ratings, nil
}

// GetMDBListAllRatingsCached returns disk-cached ratings only (no API call). Returns nil on cache miss.
// List rows fall back to ratings seeded from an MDBList list response.
func (s *Service) GetMDBListAllRatingsCached(imdbID, mediaType string) []models.Rating {
	if cached := s.mdblistFullRatingsCached(imdbID, mediaType); cached != nil {
		return cached
	}
	if s.ratingsCache == nil {
		return nil
	}
	var seeded []models.Rating
	if ok, _ := s.ratingsCache.get(ratingsListSeedKey(imdbID, mediaType), &seeded); ok && len(seeded) > 0 {
		return seeded
	}
	return nil
}

// mdblistFullRatingsCached returns ratings cached from the per-title endpoint
// only. Details pages and the background warmer need every source, which the
// list-seeded subset (IMDb/TMDB) does not provide.
func (s *Service) mdblistFullRatingsCached(imdbID, mediaType string) []models.Rating {
	if s.ratingsCache == nil {
		return nil
	}
	key := ratingsDiskCacheKey(imdbID, mediaType)
	var cached []models.Rating
	if ok, _ := s.ratingsCache.get(key, &cached); ok {
		return cached
	}
	return nil
}

// getMDBListDisplayRatings returns ratings filtered to the configured display
// sources. It prefers the persistent all-ratings cache and only calls MDBList
// when the disk cache has no entry for the title.
func (s *Service) getMDBListDisplayRatings(ctx context.Context, imdbID, mediaType string, timeout time.Duration) ([]models.Rating, error) {
	if s.mdblist == nil || !s.mdblist.IsEnabled() || strings.TrimSpace(imdbID) == "" {
		return nil, nil
	}

	if cachedAll := s.mdblistFullRatingsCached(imdbID, mediaType); cachedAll != nil {
		return s.mdblist.FilterEnabledRatings(cachedAll), nil
	}

	ratingCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		ratingCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	allRatings, err := s.GetMDBListAllRatings(ratingCtx, imdbID, mediaType)
	if err != nil {
		return nil, err
	}
	return s.mdblist.FilterEnabledRatings(allRatings), nil
}

// GetTextPosterURL returns the text poster URL for a title from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetTextPosterURL(mediaType string, tmdbID int64, tvdbID int64) string {
	textPosterURL, _, _ := s.GetCachedArtworkURLs(mediaType, tmdbID, tvdbID)
	return textPosterURL
}

// GetCachedArtworkURLs returns artwork URLs for a title from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetCachedArtworkURLs(mediaType string, tmdbID int64, tvdbID int64) (string, string, []string) {
	art := s.cachedArtwork(mediaType, tmdbID, tvdbID)
	return art.textPosterURL, art.textBackdropURL, art.backdropURLs
}

// GetCachedLogoURL returns the title logo URL from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetCachedLogoURL(mediaType string, tmdbID int64, tvdbID int64) string {
	return s.cachedArtwork(mediaType, tmdbID, tvdbID).logoURL
}

type cachedArtworkURLs struct {
	textPosterURL   string
	textBackdropURL string
	backdropURLs    []string
	logoURL         string
}

func (s *Service) cachedArtwork(mediaType string, tmdbID int64, tvdbID int64) cachedArtworkURLs {
	var textPosterURL string
	var textBackdropURL string
	var backdropURLs []string
	var logoURL string

	mergeTitle := func(title models.Title) {
		if logoURL == "" && title.Logo != nil {
			logoURL = title.Logo.URL
		}
		if textPosterURL == "" && title.TextPoster != nil {
			textPosterURL = title.TextPoster.URL
		}
		if textBackdropURL == "" && title.TextBackdrop != nil {
			textBackdropURL = title.TextBackdrop.URL
		}
		backdropURLs = mergeArtworkURLStrings(backdropURLs, title.Backdrops)
	}
	mergeImages := func(images tmdbImagesResult) {
		if logoURL == "" && images.Logo != nil {
			logoURL = images.Logo.URL
		}
		if textPosterURL == "" && images.TextPoster != nil {
			textPosterURL = images.TextPoster.URL
		}
		if textBackdropURL == "" && images.TextBackdrop != nil {
			textBackdropURL = images.TextBackdrop.URL
		}
		backdropURLs = mergeArtworkURLStrings(backdropURLs, images.Backdrops)
	}

	if mediaType == "movie" {
		// Try TMDB-only cache first (used when no TVDB ID was available)
		if tmdbID > 0 {
			for _, version := range []string{"v4", "v3"} {
				cacheID := cacheKey("tmdb", "movie", "details", version, s.client.language, strconv.FormatInt(tmdbID, 10))
				var cached models.Title
				if ok, _ := s.cache.get(cacheID, &cached); ok {
					mergeTitle(cached)
				}
			}
			imagesKey := cacheKey("tmdb", "images", "v10", s.client.language, "movie", fmt.Sprintf("%d", tmdbID))
			var images tmdbImagesResult
			if ok, _ := s.cache.get(imagesKey, &images); ok {
				mergeImages(images)
			}
		}
		// Try TVDB movie cache (most movies go through this path)
		movieTVDBID := tvdbID
		if movieTVDBID <= 0 && tmdbID > 0 {
			// Resolve TMDB→TVDB from ID cache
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
				mergeTitle(cached)
			}
		}
	} else {
		seriesTVDBID := tvdbID
		if seriesTVDBID <= 0 && tmdbID > 0 {
			resolveKey := seriesTVDBResolutionCacheKey(tmdbID)
			var resolved int64
			if ok, _ := s.cache.get(resolveKey, &resolved); ok && resolved > 0 {
				seriesTVDBID = resolved
			}
		}
		if seriesTVDBID > 0 {
			cacheID := seriesDetailsCacheKey(s.client.language, seriesTVDBID, "")
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				mergeTitle(cached.Title)
			}
		}
		if tmdbID > 0 {
			// Series without a TVDB match are served from the TMDB fallback.
			cacheID := cacheKey("tmdb", "series", "details-fallback", "v4", s.client.language, strconv.FormatInt(tmdbID, 10))
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				mergeTitle(cached.Title)
			}
		}
		if tmdbID > 0 {
			imagesKey := cacheKey("tmdb", "images", "v10", s.client.language, "series", fmt.Sprintf("%d", tmdbID))
			var images tmdbImagesResult
			if ok, _ := s.cache.get(imagesKey, &images); ok {
				mergeImages(images)
			}
		}
	}
	// Titles seen only on shelves have just the shelf images variant cached.
	if tmdbID > 0 {
		var images tmdbImagesResult
		if ok, _ := s.cache.get(shelfImagesCacheKey(s.client.language, shelfArtworkMediaType(mediaType), tmdbID), &images); ok {
			mergeImages(images)
		}
	}
	return cachedArtworkURLs{
		textPosterURL:   textPosterURL,
		textBackdropURL: textBackdropURL,
		backdropURLs:    backdropURLs,
		logoURL:         logoURL,
	}
}
