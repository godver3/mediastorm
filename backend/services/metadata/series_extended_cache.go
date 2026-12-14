package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"novastream/models"
)

func (s *Service) cachedSeriesExtendedVariant(tvdbID int64, variant string) (tvdbSeriesExtendedData, error) {
	cacheID := seriesExtendedCacheID(tvdbID, variant)
	var cached tvdbSeriesExtendedData
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached tvdbSeriesExtendedData
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached, nil
		}
		result, err := s.client.seriesExtended(tvdbID, []string{variant})
		if err != nil {
			return tvdbSeriesExtendedData{}, err
		}
		_ = s.cache.set(cacheID, result)
		return result, nil
	})
	if err != nil {
		return tvdbSeriesExtendedData{}, err
	}
	result, _ := value.(tvdbSeriesExtendedData)
	return result, nil
}

// creditsNeedRefresh reports whether credits embedded in a cached title
// should be re-attached: missing, or cut at the legacy cast cap. A title with
// exactly that many cast members re-reads the (cached) credits on each hit.
func creditsNeedRefresh(credits *models.Credits) bool {
	// Crew is nil in credits cached before directors, writers and producers
	// were kept.
	return credits == nil || len(credits.Cast) == legacyTMDBCastLimit || credits.Crew == nil
}

// creditsImprove reports whether fresh credits should replace the cached ones:
// they carry cast and differ in size or add the crew, so an unchanged list
// skips the write.
func creditsImprove(cached, fresh *models.Credits) bool {
	if fresh == nil || len(fresh.Cast) == 0 {
		return false
	}
	return cached == nil || len(cached.Cast) != len(fresh.Cast) || (cached.Crew == nil && fresh.Crew != nil)
}

// cachedFetchCredits fetches TMDB cast and crew credits with file caching (v3:
// with crew).
func (s *Service) cachedFetchCredits(ctx context.Context, mediaType string, tmdbID int64) (*models.Credits, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	key := cacheKey("tmdb", "credits", "v3", s.tmdb.language, mediaType, fmt.Sprintf("%d", tmdbID))
	var cached models.Credits
	if ok, _ := s.cache.get(key, &cached); ok {
		return &cached, nil
	}
	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached models.Credits
		if ok, _ := s.cache.get(key, &cached); ok {
			return &cached, nil
		}
		result, err := s.tmdb.fetchCredits(ctx, mediaType, tmdbID)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(key, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*models.Credits)
	return result, nil
}

// cachedFetchImages fetches TMDB logo and artwork images with file caching.
// The cached result includes the IsDark flag computed at fetch time.
func (s *Service) cachedFetchImages(ctx context.Context, mediaType string, tmdbID int64) (*tmdbImagesResult, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	key := cacheKey("tmdb", "images", "v10", s.client.language, mediaType, fmt.Sprintf("%d", tmdbID))
	var cached tmdbImagesResult
	if ok, _ := s.cache.get(key, &cached); ok && (cached.Logo != nil || cached.LogoSelectionVersion >= 1) {
		return &cached, nil
	}
	if shelfArtworkDeferred(ctx) {
		return nil, nil
	}
	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached tmdbImagesResult
		if ok, _ := s.cache.get(key, &cached); ok && (cached.Logo != nil || cached.LogoSelectionVersion >= 1) {
			return &cached, nil
		}
		result, err := s.tmdb.fetchImages(ctx, mediaType, tmdbID)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(key, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tmdbImagesResult)
	return result, nil
}

// shelfImagesCacheKey stores the shelf (no image analysis) variant of
// cachedFetchImages. Readers prefer the analyzed entry whenever it exists.
func shelfImagesCacheKey(language, mediaType string, tmdbID int64) string {
	return cacheKey("tmdb", "images-shelf", "v1", language, mediaType, fmt.Sprintf("%d", tmdbID))
}

// cachedShelfImages serves shelf artwork. An analyzed entry written by a
// details page or the hero wins; otherwise the shelf variant is fetched, which
// needs the images request only (no backdrop or logo downloads).
func (s *Service) cachedShelfImages(ctx context.Context, mediaType string, tmdbID int64) (*tmdbImagesResult, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	if cached, ok := s.cachedTMDBImagesOnly(mediaType, tmdbID); ok {
		return cached, nil
	}
	if shelfArtworkDeferred(ctx) {
		return nil, nil
	}
	key := shelfImagesCacheKey(s.client.language, mediaType, tmdbID)
	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached tmdbImagesResult
		if ok, _ := s.cache.get(key, &cached); ok {
			return &cached, nil
		}
		result, err := s.tmdb.fetchShelfImages(ctx, mediaType, tmdbID)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(key, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tmdbImagesResult)
	return result, nil
}

func (s *Service) cachedTMDBImagesOnly(mediaType string, tmdbID int64) (*tmdbImagesResult, bool) {
	if s == nil || s.cache == nil || tmdbID <= 0 {
		return nil, false
	}
	language := ""
	if s.client != nil {
		language = s.client.language
	}
	key := cacheKey("tmdb", "images", "v10", language, mediaType, fmt.Sprintf("%d", tmdbID))
	var cached tmdbImagesResult
	if ok, _ := s.cache.get(key, &cached); ok {
		return &cached, true
	}
	if ok, _ := s.cache.get(shelfImagesCacheKey(language, mediaType, tmdbID), &cached); ok {
		return &cached, true
	}
	return nil, false
}

func applyTMDBImagesToTitle(title *models.Title, images *tmdbImagesResult) bool {
	if title == nil || images == nil {
		return false
	}

	updated := false
	if images.Logo != nil {
		title.Logo = images.Logo
		updated = true
	}
	if images.TextPoster != nil {
		title.TextPoster = images.TextPoster
		updated = true
	}
	if images.TextlessPoster != nil {
		if title.TextPoster == nil {
			title.TextPoster = title.Poster
		}
		title.Poster = images.TextlessPoster
		updated = true
	}
	mergedPosters := mergeRankedPosters(title.Posters, images.Posters, title.Poster)
	if len(mergedPosters) > 0 {
		title.Posters = mergedPosters
		updated = true
	}
	if images.TextBackdrop != nil {
		title.TextBackdrop = images.TextBackdrop
		updated = true
	}
	if images.TextlessBackdrop != nil {
		if title.TextBackdrop == nil {
			title.TextBackdrop = title.Backdrop
		}
		title.Backdrop = images.TextlessBackdrop
		updated = true
	}
	merged := mergeRankedBackdrops(title.Backdrops, images.Backdrops, title.Backdrop, title.TextBackdrop)
	if len(merged) > 0 {
		title.Backdrops = merged
		updated = true
	}
	return updated
}

func logoNeedsIntrinsicDimensions(logo *models.Image) bool {
	return logo == nil || logo.Width <= 0 || logo.Height <= 0
}

func (s *Service) applyCachedTMDBImages(ctx context.Context, title *models.Title, mediaType string, tmdbID int64) bool {
	if title == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	images, err := s.cachedFetchImages(ctx, mediaType, tmdbID)
	if err != nil || images == nil {
		if err != nil {
			log.Printf("[metadata] failed to fetch images for %s tmdbId=%d: %v", mediaType, tmdbID, err)
		}
		return false
	}

	return applyTMDBImagesToTitle(title, images)
}

func (s *Service) enrichShelfArtworkFromCache(items []models.TrendingItem) bool {
	if len(items) == 0 {
		return false
	}
	updated := false
	for i := range items {
		title := &items[i].Title
		tmdbID := title.TMDBID
		if tmdbID <= 0 {
			continue
		}
		mediaType := shelfArtworkMediaType(title.MediaType)
		images, ok := s.cachedTMDBImagesOnly(mediaType, tmdbID)
		if !ok {
			continue
		}
		if applyTMDBImagesToTitle(title, images) {
			updated = true
		}
	}
	return updated
}

// enrichShelfArtwork applies shelf-variant TMDB artwork (vote-ranked, no
// image analysis) to the first limit items.
func (s *Service) enrichShelfArtwork(ctx context.Context, items []models.TrendingItem, limit int) {
	s.enrichShelfArtworkWithAnalysis(ctx, items, limit, false)
}

// enrichShelfArtworkWithAnalysis uses the analyzed artwork (visually diverse
// backdrops, logo brightness) when analyze is set, as the hero chart does.
func (s *Service) enrichShelfArtworkWithAnalysis(ctx context.Context, items []models.TrendingItem, limit int, analyze bool) {
	if shelfArtworkDeferred(ctx) {
		s.enrichShelfArtworkFromCache(items)
		return
	}
	if len(items) == 0 || limit == 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}
	if limit < 0 || limit > len(items) {
		limit = len(items)
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	for i := 0; i < limit; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			title := &items[idx].Title
			tmdbID := title.TMDBID
			mediaType := shelfArtworkMediaType(title.MediaType)
			if tmdbID <= 0 && title.IMDBID != "" {
				if mediaType == "movie" {
					tmdbID = s.getTMDBIDForIMDB(ctx, title.IMDBID)
				} else {
					tmdbID = s.getTMDBIDForIMDBTV(ctx, title.IMDBID)
				}
				if tmdbID > 0 {
					title.TMDBID = tmdbID
				}
			}
			if tmdbID <= 0 {
				return
			}
			if analyze {
				s.applyCachedTMDBImages(ctx, title, mediaType, tmdbID)
				return
			}
			images, err := s.cachedShelfImages(ctx, mediaType, tmdbID)
			if err != nil {
				log.Printf("[metadata] failed to fetch shelf images for %s tmdbId=%d: %v", mediaType, tmdbID, err)
				return
			}
			applyTMDBImagesToTitle(title, images)
		}(i)
	}
	wg.Wait()
}

// ApplyLocalizedArtwork actively fetches localized TMDB artwork for the title
// (in this service's configured metadata language) and overwrites its poster /
// backdrop fields. It mirrors the per-item logic of enrichShelfArtwork so that
// callers holding a single Title (e.g. local library groups) can re-localize
// artwork at request time. Returns true when any field was updated.
func (s *Service) ApplyLocalizedArtwork(ctx context.Context, title *models.Title) bool {
	if title == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	mediaType := shelfArtworkMediaType(title.MediaType)
	tmdbID := title.TMDBID
	if tmdbID <= 0 && title.IMDBID != "" {
		if mediaType == "movie" {
			tmdbID = s.getTMDBIDForIMDB(ctx, title.IMDBID)
		} else {
			tmdbID = s.getTMDBIDForIMDBTV(ctx, title.IMDBID)
		}
		if tmdbID > 0 {
			title.TMDBID = tmdbID
		}
	}
	if tmdbID <= 0 {
		return false
	}
	return s.applyCachedTMDBImages(ctx, title, mediaType, tmdbID)
}

// ShelfLogo returns the title's logo from the cached images, fetching the shelf
// images variant (one TMDB request, no image downloads) when none is cached.
func (s *Service) ShelfLogo(ctx context.Context, mediaType string, tmdbID int64) *models.Image {
	if tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil
	}
	images, err := s.cachedShelfImages(ctx, shelfArtworkMediaType(mediaType), tmdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch shelf logo for %s tmdbId=%d: %v", mediaType, tmdbID, err)
		return nil
	}
	if images == nil {
		return nil
	}
	return images.Logo
}

func shelfArtworkMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies", "film", "films":
		return "movie"
	default:
		return "series"
	}
}

func mergeRankedBackdrops(existing, ranked []models.Image, primary, textBackdrop *models.Image) []models.Image {
	const maxBackdrops = 5
	if len(ranked) == 0 && len(existing) == 0 {
		return nil
	}

	seen := make(map[string]struct{})
	addSeen := func(img *models.Image) {
		if img == nil {
			return
		}
		if key := comparableArtworkURL(img.URL); key != "" {
			seen[key] = struct{}{}
		}
	}
	addSeen(primary)
	addSeen(textBackdrop)

	merged := make([]models.Image, 0, maxBackdrops)
	add := func(img models.Image) {
		if len(merged) >= maxBackdrops {
			return
		}
		key := comparableArtworkURL(img.URL)
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		merged = append(merged, img)
	}

	for _, img := range ranked {
		add(img)
	}
	for _, img := range existing {
		add(img)
	}
	return merged
}
