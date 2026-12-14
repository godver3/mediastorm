package metadata

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"

	"novastream/models"
)

// BatchMovieReleases fetches release data for multiple movies efficiently.
// It checks the cache first for all queries and fetches uncached items concurrently.
func (s *Service) BatchMovieReleases(ctx context.Context, queries []models.BatchMovieReleasesQuery) []models.BatchMovieReleasesItem {
	if len(queries) == 0 {
		return []models.BatchMovieReleasesItem{}
	}

	results := make([]models.BatchMovieReleasesItem, len(queries))

	// Track which indices need fetching
	type fetchTask struct {
		index  int
		tmdbID int64
	}
	var tasksToFetch []fetchTask

	// First pass: check cache for all queries
	for i, query := range queries {
		results[i].Query = query

		tmdbID := query.TMDBID
		if tmdbID <= 0 {
			// Try to extract TMDB ID from titleId if it's in format "tmdb:movie:123"
			if strings.HasPrefix(query.TitleID, "tmdb:movie:") {
				if id, err := strconv.ParseInt(strings.TrimPrefix(query.TitleID, "tmdb:movie:"), 10, 64); err == nil {
					tmdbID = id
				}
			}
		}

		// If still no TMDB ID but we have IMDB ID, look up TMDB ID (using cached lookup)
		if tmdbID <= 0 && query.IMDBID != "" {
			if id := s.getTMDBIDForIMDB(ctx, query.IMDBID); id > 0 {
				tmdbID = id
				log.Printf("[metadata] resolved IMDB %s to TMDB %d (cached lookup)", query.IMDBID, tmdbID)
			}
		}

		if tmdbID <= 0 {
			results[i].Status = models.MovieReleaseStatusUnknown
			results[i].Error = "tmdb id required for release data (could not resolve from imdb)"
			continue
		}

		if item, hit := s.cachedMovieReleaseItem(tmdbID); hit {
			item.Query = query
			results[i] = item
			continue
		}

		// Need to fetch
		tasksToFetch = append(tasksToFetch, fetchTask{index: i, tmdbID: tmdbID})
	}

	if len(tasksToFetch) == 0 {
		metadataTracef("[metadata] batch movie releases complete (all cached) total=%d", len(queries))
		return results
	}

	// Fetch uncached items concurrently
	var wg sync.WaitGroup
	var mu sync.Mutex

	// Limit concurrency to avoid overwhelming TMDB
	sem := make(chan struct{}, 5)

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(t fetchTask) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			tempTitle := &models.Title{MediaType: "movie", TMDBID: t.tmdbID}
			if s.enrichMovieReleases(ctx, tempTitle, t.tmdbID) {
				mu.Lock()
				results[t.index].Status = tempTitle.Status
				results[t.index].Theatrical = tempTitle.Theatrical
				results[t.index].HomeRelease = tempTitle.HomeRelease
				mu.Unlock()
			} else {
				mu.Lock()
				results[t.index].Status = tempTitle.Status
				results[t.index].Error = "failed to fetch release data"
				mu.Unlock()
			}
		}(task)
	}

	wg.Wait()
	metadataTracef("[metadata] batch movie releases complete total=%d fetched=%d", len(queries), len(tasksToFetch))
	return results
}

// SeriesInfo fetches lightweight series metadata (poster, backdrop, external IDs) without episodes.
// This is useful for continue watching where we only need series-level metadata.
func (s *Service) SeriesInfo(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error) {
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	req = normalizeSeriesDetailsQueryIDs(req)
	if !s.client.isConfigured() {
		if cachedTVDBID := s.cachedTVDBSeriesID(req); cachedTVDBID > 0 {
			req.TVDBID = cachedTVDBID
		} else {
			return s.tmdbSeriesInfoFallback(ctx, req)
		}
	}
	log.Printf("[metadata] series info request (lightweight) titleId=%q name=%q year=%d tvdbId=%d",
		strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, req.TVDBID)

	tvdbID, err := s.resolveSeriesTVDBID(ctx, req)
	if err != nil {
		log.Printf("[metadata] series info resolve error titleId=%q name=%q year=%d err=%v",
			strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, err)
		return s.tmdbSeriesInfoFallback(ctx, req)
	}
	if tvdbID <= 0 {
		log.Printf("[metadata] series info resolve missing tvdbId titleId=%q name=%q year=%d",
			strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year)
		return nil, fmt.Errorf("unable to resolve tvdb id for series")
	}

	// Check cache first
	cacheID := cacheKey("tvdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tvdbID, 10))
	var cached models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		normalizeSeriesTitleReleaseStatus(&cached, nil)
		log.Printf("[metadata] series info cache hit tvdbId=%d lang=%s hasPoster=%v hasBackdrop=%v",
			tvdbID, s.client.language, cached.Poster != nil, cached.Backdrop != nil)
		return &cached, nil
	}
	if !s.client.isConfigured() {
		return s.tmdbSeriesInfoFallback(ctx, req)
	}

	log.Printf("[metadata] series info fetch tvdbId=%d", tvdbID)

	// Fetch basic series info (without episodes/seasons)
	base, err := s.getTVDBSeriesDetails(tvdbID)
	if err != nil {
		log.Printf("[metadata] series info tvdb fetch error tvdbId=%d err=%v", tvdbID, err)

		// If 404 (stub entry), try fallback to a parent series
		if strings.Contains(err.Error(), "404 Not Found") {
			if altID := s.tryFallbackSeriesTVDBID(ctx, req, tvdbID); altID > 0 {
				tvdbID = altID
				cacheID = cacheKey("tvdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tvdbID, 10))
				base, err = s.getTVDBSeriesDetails(tvdbID)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("failed to fetch series info: %w", err)
		}
	}

	// Fetch extended data with artworks only (no episodes)
	extended, err := s.cachedSeriesExtended(tvdbID, []string{"artworks"})
	if err != nil {
		log.Printf("[metadata] series info extended fetch error tvdbId=%d err=%v", tvdbID, err)
		return nil, fmt.Errorf("failed to fetch extended series info: %w", err)
	}

	// Fetch translations for series name and overview
	translatedName := extended.Name
	translatedOverview := extended.Overview

	if translation, err := s.cachedSeriesTranslations(tvdbID, s.client.language); err == nil && translation != nil {
		if strings.TrimSpace(translation.Name) != "" {
			translatedName = translation.Name
			log.Printf("[metadata] using translated series name tvdbId=%d lang=%s name=%q", tvdbID, s.client.language, translation.Name)
		}
		if strings.TrimSpace(translation.Overview) != "" {
			translatedOverview = translation.Overview
		}
	} else if err != nil {
		log.Printf("[metadata] failed to fetch series translations tvdbId=%d lang=%s err=%v", tvdbID, s.client.language, err)
	}

	finalName := strings.TrimSpace(firstNonEmpty(translatedName, base.Name, req.Name))
	finalOverview := strings.TrimSpace(firstNonEmpty(translatedOverview, base.Overview))

	seriesTitle := models.Title{
		ID:        fmt.Sprintf("tvdb:series:%d", tvdbID),
		Name:      finalName,
		Overview:  finalOverview,
		Year:      int(base.Year),
		Language:  s.client.language,
		MediaType: "series",
		TVDBID:    tvdbID,
	}
	applyTVDBSeriesIdentity(&seriesTitle, extended)

	// Extract IMDB ID and TMDB ID from remote IDs
	for _, remote := range extended.RemoteIDs {
		id := strings.TrimSpace(remote.ID)
		if id == "" {
			continue
		}
		lower := strings.ToLower(remote.SourceName)
		switch {
		case strings.Contains(lower, "imdb"):
			seriesTitle.IMDBID = id
		case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
			if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
				seriesTitle.TMDBID = tmdbID
			}
		}
	}

	if seriesTitle.Year == 0 && int(extended.Year) > 0 {
		seriesTitle.Year = int(extended.Year)
	}

	if extended.Network != "" {
		seriesTitle.Network = extended.Network
	}
	applyAirTimeFromTVDB(&seriesTitle, extended.AirsTime, extended.OriginalNetwork.Name, extended.OriginalNetwork.Country)

	// Preserve provider lifecycle separately from release availability.
	if extended.Status.Name != "" {
		seriesTitle.LifecycleStatus = extended.Status.Name
	}
	seriesTitle.Status = seriesReleaseStatusFromTVDBExtended(extended, seriesTitle)
	applyTVDBSeriesReleaseDate(&seriesTitle, extended)

	// Apply artworks (poster and backdrop)
	if img := newTVDBImage(extended.Poster, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	} else if img := newTVDBImage(extended.Image, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	}
	if backdrop := newTVDBImage(extended.Fanart, "backdrop", 0, 0); backdrop != nil {
		seriesTitle.Backdrop = backdrop
	}

	// Apply additional artworks from the artworks array
	applyTVDBArtworks(&seriesTitle, extended.Artworks)

	// Note: Ratings are NOT fetched here to keep this lightweight.
	// Use SeriesDetails for full metadata including ratings.

	log.Printf("[metadata] series info complete tvdbId=%d name=%q hasPoster=%v hasBackdrop=%v",
		tvdbID, finalName, seriesTitle.Poster != nil, seriesTitle.Backdrop != nil)

	// Cache the result
	_ = s.cache.set(cacheID, seriesTitle)

	return &seriesTitle, nil
}

// MovieInfo fetches lightweight movie metadata (poster, backdrop, external IDs) without ratings.
// This is useful for continue watching where we only need basic movie info.
func (s *Service) MovieInfo(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error) {
	// Use MovieDetails but skip ratings by calling the internal implementation
	return s.movieDetailsInternal(ctx, req, false)
}

// MovieDetails fetches metadata for a movie including poster, backdrop, and ratings.
func (s *Service) MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error) {
	return s.movieDetailsInternal(ctx, req, true)
}

// OriginalLanguage returns the language a title was originally made in
// (ISO 639; "" when unknown). TVDB titles carry the metadata language in
// Language, not this. It comes from TMDB's original_language by the title's
// TMDB ID, else from TVDB's own record, and is cached either way, misses
// included, so callers that need it (release ranking, anime detection) can
// ask for every search.
func (s *Service) OriginalLanguage(ctx context.Context, title *models.Title) string {
	if title == nil {
		return ""
	}
	if lang := strings.TrimSpace(title.OriginalLanguage); lang != "" {
		return lang
	}
	if strings.HasPrefix(title.ID, "tmdb:") {
		// TMDB titles keep the original language in Language.
		return strings.TrimSpace(title.Language)
	}
	if title.TMDBID <= 0 && title.TVDBID <= 0 {
		return ""
	}
	kind := "movie"
	if title.MediaType == "series" {
		kind = "tv"
	}
	cacheID := cacheKey("original-language", "v1", kind, strconv.FormatInt(title.TMDBID, 10), strconv.FormatInt(title.TVDBID, 10))
	var cached struct{ Language string }
	if s.cache != nil {
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached.Language
		}
	}
	lang, definite := s.lookupOriginalLanguage(ctx, title, kind)
	// A miss is cached only when every source answered that it has none; a
	// failed request (timeout, rate limit, 5xx) or TVDB data cached before
	// originalLanguage was decoded is asked again next time.
	if s.cache != nil && ctx.Err() == nil && (lang != "" || definite) {
		cached.Language = lang
		_ = s.cache.set(cacheID, cached)
	}
	return lang
}

// lookupOriginalLanguage reports the language and whether an empty result is
// a definite miss rather than a failed or inconclusive lookup.
func (s *Service) lookupOriginalLanguage(ctx context.Context, title *models.Title, kind string) (string, bool) {
	definite := true
	if title.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		var tmdbTitle *models.Title
		var err error
		if kind == "tv" {
			tmdbTitle, err = s.tmdb.seriesDetails(ctx, title.TMDBID)
		} else {
			tmdbTitle, err = s.tmdb.movieDetails(ctx, title.TMDBID)
		}
		switch {
		case err == nil && tmdbTitle != nil:
			// Cache entries from before OriginalLanguage existed have it in
			// Language only.
			if lang := strings.TrimSpace(firstNonEmpty(tmdbTitle.OriginalLanguage, tmdbTitle.Language)); lang != "" {
				return lang, true
			}
		case err != nil && !isTMDBNotFound(err):
			definite = false
		}
	}
	if title.TVDBID > 0 && s.client != nil && s.client.isConfigured() {
		var lang string
		var err error
		if kind == "tv" {
			var ext tvdbSeriesExtendedData
			if ext, err = s.cachedSeriesExtended(title.TVDBID, nil); err == nil {
				lang = ext.OriginalLanguage
			}
		} else {
			var ext tvdbMovieExtendedData
			if ext, err = s.cachedMovieExtended(title.TVDBID, nil); err == nil {
				lang = ext.OriginalLanguage
			}
		}
		if lang = strings.TrimSpace(lang); lang != "" {
			return lang, true
		}
		// TVDB extended data cached before originalLanguage was decoded reads
		// as empty, so an empty TVDB answer is never a definite miss.
		definite = false
	}
	return "", definite
}

// CollectionDetails fetches details for a movie collection from TMDB.
func (s *Service) CollectionDetails(ctx context.Context, collectionID int64) (*models.CollectionDetails, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	details, err := s.tmdb.fetchCollectionDetails(ctx, collectionID)
	if err != nil || details == nil {
		return details, err
	}
	// Collection parts only carry a primary release date; add cached windows
	// (warming misses in the background) so availability is window-accurate.
	titles := make([]*models.Title, 0, len(details.Movies))
	for i := range details.Movies {
		titles = append(titles, &details.Movies[i])
	}
	s.hydrateCachedMovieReleaseWindows(titles)
	return details, nil
}
