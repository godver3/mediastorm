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

// BatchSeriesDetails fetches metadata for multiple series efficiently.
// It checks the cache first for all queries and fetches uncached items concurrently.
func (s *Service) BatchSeriesDetails(ctx context.Context, queries []models.SeriesDetailsQuery) []models.BatchSeriesDetailsItem {
	if len(queries) == 0 {
		return []models.BatchSeriesDetailsItem{}
	}

	results := make([]models.BatchSeriesDetailsItem, len(queries))

	// Track which indices need fetching
	type fetchTask struct {
		index int
		query models.SeriesDetailsQuery
	}
	var tasksToFetch []fetchTask

	// First pass: check cache for all queries
	for i, query := range queries {
		results[i].Query = query

		// Try to get from cache using the same logic as SeriesDetails
		tvdbID, err := s.resolveSeriesTVDBID(ctx, query)
		if err != nil || tvdbID <= 0 {
			// The individual details path owns provider fallback. A missing TVDB
			// mapping must not make a valid TMDB-only batch item terminal here.
			tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
			continue
		}

		cacheID := seriesDetailsCacheKey(s.client.language, tvdbID, query.SeasonType)
		var cached models.SeriesDetails
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached.Seasons) > 0 {
			models.NormalizeReleaseAbsoluteEpisodeNumbers(&cached)
			if hasSeasonEpisodeReleaseException(&cached.Title) && cached.Title.IsDaily {
				cached.Title.IsDaily = false
				_ = s.cache.set(cacheID, cached)
			}
			log.Printf("[metadata] batch series cache hit index=%d tvdbId=%d name=%q", i, tvdbID, query.Name)
			models.StampEpisodeNumbering(&cached, fmt.Sprintf("tvdb:series:%d", tvdbID))
			results[i].Details = &cached
		} else {
			// Need to fetch this one
			tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
		}
	}

	// If nothing to fetch, return early
	if len(tasksToFetch) == 0 {
		log.Printf("[metadata] batch series all cached count=%d", len(queries))
		return results
	}

	log.Printf("[metadata] batch series fetching cached=%d uncached=%d total=%d",
		len(queries)-len(tasksToFetch), len(tasksToFetch), len(queries))

	// Second pass: fetch uncached items concurrently with controlled parallelism
	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(idx int, q models.SeriesDetailsQuery) {
			defer wg.Done()

			// Acquire semaphore
			sem <- struct{}{}
			defer func() { <-sem }()

			// Fetch the details
			details, err := s.SeriesDetails(ctx, q)
			if err != nil {
				results[idx].Error = err.Error()
				log.Printf("[metadata] batch series fetch error index=%d name=%q err=%v", idx, q.Name, err)
			} else {
				results[idx].Details = details
				log.Printf("[metadata] batch series fetch success index=%d name=%q", idx, q.Name)
			}
		}(task.index, task.query)
	}

	wg.Wait()
	log.Printf("[metadata] batch series complete total=%d", len(queries))
	return results
}

// extractTitleFields copies only the requested fields (plus IDs) from a full Title.
func extractTitleFields(full *models.Title, fields []string) models.Title {
	out := models.Title{
		ID:        full.ID,
		Name:      full.Name,
		MediaType: full.MediaType,
		TVDBID:    full.TVDBID,
		IMDBID:    full.IMDBID,
		TMDBID:    full.TMDBID,
	}
	for _, f := range fields {
		switch strings.ToLower(f) {
		case "overview":
			out.Overview = full.Overview
		case "year":
			out.Year = full.Year
		case "genres":
			out.Genres = full.Genres
		case "status":
			out.Status = full.Status
			out.ReleaseDate = full.ReleaseDate
		case "lifecyclestatus", "lifecycle_status":
			out.LifecycleStatus = full.LifecycleStatus
		case "network":
			out.Network = full.Network
			out.AirsTime = full.AirsTime
			out.AirsTimezone = full.AirsTimezone
		case "certification":
			out.Certification = full.Certification
		case "language":
			out.Language = full.Language
		case "popularity":
			out.Popularity = full.Popularity
		case "poster":
			out.Poster = full.Poster
		case "textposter", "text_poster", "textposterurl":
			out.TextPoster = full.TextPoster
		case "backdrop":
			out.Backdrop = full.Backdrop
		case "textbackdrop", "text_backdrop", "textbackdropurl":
			out.TextBackdrop = full.TextBackdrop
		case "backdrops":
			out.Backdrops = full.Backdrops
		case "logo":
			out.Logo = full.Logo
		case "images":
			out.Poster = full.Poster
			out.TextPoster = full.TextPoster
			out.Backdrop = full.Backdrop
			out.TextBackdrop = full.TextBackdrop
			out.Backdrops = full.Backdrops
			out.Logo = full.Logo
		case "ratings":
			out.Ratings = full.Ratings
		}
	}
	return out
}

func titleFieldsNeedFullSeriesArt(fields []string) bool {
	for _, f := range fields {
		switch strings.ToLower(strings.TrimSpace(f)) {
		case "images", "logo", "textposter", "text_poster", "textposterurl", "textbackdrop", "text_backdrop", "textbackdropurl", "backdrops":
			return true
		}
	}
	return false
}

// BatchSeriesTitleFields returns only requested fields for each series query.
// It checks the full SeriesDetails cache first and extracts fields; on cache miss
// it falls back to SeriesInfo (lightweight, no episodes).
func (s *Service) BatchSeriesTitleFields(ctx context.Context, queries []models.SeriesDetailsQuery, fields []string) []models.BatchSeriesDetailsItem {
	if len(queries) == 0 {
		return []models.BatchSeriesDetailsItem{}
	}

	results := make([]models.BatchSeriesDetailsItem, len(queries))
	needsFullArt := titleFieldsNeedFullSeriesArt(fields)

	type fetchTask struct {
		index int
		query models.SeriesDetailsQuery
	}
	var tasksToFetch []fetchTask

	// First pass: check full SeriesDetails cache and extract fields
	for i, query := range queries {
		results[i].Query = query

		tvdbID, err := s.resolveSeriesTVDBID(ctx, query)
		if err != nil || tvdbID <= 0 {
			tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
			continue
		}

		// Check the full SeriesDetails cache
		cacheID := seriesDetailsCacheKey(s.client.language, tvdbID, query.SeasonType)
		var cached models.SeriesDetails
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			if needsFullArt {
				tmdbID := cached.Title.TMDBID
				if tmdbID <= 0 {
					tmdbID = query.TMDBID
				}
				s.applyCachedTMDBImages(ctx, &cached.Title, "series", tmdbID)
			}
			extracted := extractTitleFields(&cached.Title, fields)
			results[i].Details = &models.SeriesDetails{Title: extracted}
			continue
		}

		if !needsFullArt {
			// Also check the lightweight SeriesInfo cache. It does not include TMDB
			// text/logo art, so skip it when those fields are requested.
			infoCacheID := cacheKey("tvdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tvdbID, 10))
			var cachedTitle models.Title
			if ok, _ := s.cache.get(infoCacheID, &cachedTitle); ok {
				extracted := extractTitleFields(&cachedTitle, fields)
				results[i].Details = &models.SeriesDetails{Title: extracted}
				continue
			}
		}

		tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
	}

	if len(tasksToFetch) == 0 {
		metadataTracef("[metadata] batch series fields all cached count=%d fields=%v", len(queries), fields)
		return results
	}

	log.Printf("[metadata] batch series fields fetching cached=%d uncached=%d fields=%v",
		len(queries)-len(tasksToFetch), len(tasksToFetch), fields)

	// Second pass: fetch uncached items. SeriesDetailsLite is used when TMDB
	// image fields are requested so the response can include text posters/logos
	// without returning full season/episode payloads.
	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(idx int, q models.SeriesDetailsQuery) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			var title *models.Title
			if needsFullArt {
				details, err := s.SeriesDetailsLite(ctx, q)
				if err != nil {
					results[idx].Error = err.Error()
					return
				}
				title = &details.Title
			} else {
				var err error
				title, err = s.SeriesInfo(ctx, q)
				if err != nil {
					results[idx].Error = err.Error()
					return
				}
			}
			extracted := extractTitleFields(title, fields)
			results[idx].Details = &models.SeriesDetails{Title: extracted}
		}(task.index, task.query)
	}

	wg.Wait()
	log.Printf("[metadata] batch series fields complete total=%d", len(queries))
	return results
}

// BatchMovieTitleFields returns only requested fields for each movie query. It
// prefers cached title data so home-screen hero enrichment does not have to pay
// the full details-page cost for every focused card.
func (s *Service) BatchMovieTitleFields(ctx context.Context, queries []models.MovieDetailsQuery, fields []string) []models.BatchMovieTitleFieldsItem {
	if len(queries) == 0 {
		return []models.BatchMovieTitleFieldsItem{}
	}

	results := make([]models.BatchMovieTitleFieldsItem, len(queries))

	type fetchTask struct {
		index int
		query models.MovieDetailsQuery
	}
	var tasksToFetch []fetchTask

	for i, query := range queries {
		results[i].Query = query
		if title, ok := s.cachedMovieTitleFields(ctx, query, fields); ok {
			results[i].Title = title
			continue
		}
		tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
	}

	if len(tasksToFetch) == 0 {
		metadataTracef("[metadata] batch movie fields all cached count=%d fields=%v", len(queries), fields)
		return results
	}

	log.Printf("[metadata] batch movie fields fetching cached=%d uncached=%d fields=%v",
		len(queries)-len(tasksToFetch), len(tasksToFetch), fields)

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(idx int, q models.MovieDetailsQuery) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx].Error = ctx.Err().Error()
				return
			}

			title, err := s.MovieInfo(ctx, q)
			if err != nil {
				results[idx].Error = err.Error()
				return
			}
			if title == nil {
				results[idx].Error = "movie title not found"
				return
			}
			s.attachCachedMovieRatings(title, fields, q)
			extracted := extractTitleFields(title, fields)
			results[idx].Title = &extracted
		}(task.index, task.query)
	}

	wg.Wait()
	log.Printf("[metadata] batch movie fields complete total=%d", len(queries))
	return results
}

func (s *Service) cachedMovieTitleFields(ctx context.Context, query models.MovieDetailsQuery, fields []string) (*models.Title, bool) {
	if s.cache == nil {
		return nil, false
	}

	language := ""
	if s.client != nil {
		language = s.client.language
	}

	tvdbID := query.TVDBID
	if tvdbID <= 0 {
		tvdbID = parseTVDBIDFromTitleID(query.TitleID)
	}
	if tvdbID <= 0 && query.TMDBID > 0 {
		resolveKey := cacheKey("tvdb", "resolve", "movie", "tmdb", fmt.Sprintf("%d", query.TMDBID))
		var resolved int64
		if ok, _ := s.cache.get(resolveKey, &resolved); ok && resolved > 0 {
			tvdbID = resolved
		}
	}

	if tvdbID > 0 {
		cacheID := cacheKey("tvdb", "movie", "details", "v6", language, strconv.FormatInt(tvdbID, 10))
		var cached models.Title
		if ok, _ := s.cache.get(cacheID, &cached); ok && cached.ID != "" {
			if titleFieldsNeedFullSeriesArt(fields) {
				tmdbID := cached.TMDBID
				if tmdbID <= 0 {
					tmdbID = query.TMDBID
				}
				s.applyCachedTMDBImages(ctx, &cached, "movie", tmdbID)
			}
			s.attachCachedMovieRatings(&cached, fields, query)
			extracted := extractTitleFields(&cached, fields)
			return &extracted, true
		}
	}

	if query.TMDBID > 0 {
		cacheID := cacheKey("tmdb", "movie", "details", "v4", language, strconv.FormatInt(query.TMDBID, 10))
		var cached models.Title
		if ok, _ := s.cache.get(cacheID, &cached); ok && cached.ID != "" {
			if titleFieldsNeedFullSeriesArt(fields) {
				tmdbID := cached.TMDBID
				if tmdbID <= 0 {
					tmdbID = query.TMDBID
				}
				s.applyCachedTMDBImages(ctx, &cached, "movie", tmdbID)
			}
			s.attachCachedMovieRatings(&cached, fields, query)
			extracted := extractTitleFields(&cached, fields)
			return &extracted, true
		}
	}

	return nil, false
}

func (s *Service) attachCachedMovieRatings(title *models.Title, fields []string, query models.MovieDetailsQuery) {
	if title == nil || !titleFieldsInclude(fields, "ratings") || len(title.Ratings) > 0 {
		return
	}

	imdbID := strings.TrimSpace(title.IMDBID)
	if imdbID == "" {
		imdbID = strings.TrimSpace(query.IMDBID)
	}
	if imdbID == "" {
		return
	}

	ratings := s.mdblistFullRatingsCached(imdbID, "movie")
	if len(ratings) == 0 {
		return
	}
	if s.mdblist != nil && s.mdblist.IsEnabled() {
		ratings = s.mdblist.FilterEnabledRatings(ratings)
	}
	title.Ratings = ratings
}

func titleFieldsInclude(fields []string, target string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	for _, field := range fields {
		if strings.ToLower(strings.TrimSpace(field)) == target {
			return true
		}
	}
	return false
}
