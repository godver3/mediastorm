package history

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

func continueWatchingSortTime(state models.SeriesWatchState) time.Time {
	if state.SortAt.After(state.UpdatedAt) {
		return state.SortAt
	}
	return state.UpdatedAt
}

func continueWatchingReleaseTime(nextEpisode *models.EpisodeReference) (time.Time, bool) {
	if nextEpisode == nil {
		return time.Time{}, false
	}

	var releaseTime time.Time
	switch {
	case strings.TrimSpace(nextEpisode.AirDateTimeUTC) != "":
		parsed, err := time.Parse(time.RFC3339, nextEpisode.AirDateTimeUTC)
		if err != nil {
			return time.Time{}, false
		}
		releaseTime = parsed.UTC()
	case strings.TrimSpace(nextEpisode.AirDate) != "":
		parsed, err := time.Parse("2006-01-02", nextEpisode.AirDate)
		if err != nil {
			return time.Time{}, false
		}
		releaseTime = parsed.UTC()
	default:
		return time.Time{}, false
	}

	now := time.Now().UTC()
	if releaseTime.After(now) {
		return time.Time{}, false
	}
	return releaseTime, true
}

func continueWatchingComingSoonTime(nextEpisode *models.EpisodeReference) (time.Time, bool) {
	if nextEpisode == nil {
		return time.Time{}, false
	}

	var releaseTime time.Time
	switch {
	case strings.TrimSpace(nextEpisode.AirDateTimeUTC) != "":
		parsed, err := time.Parse(time.RFC3339, nextEpisode.AirDateTimeUTC)
		if err != nil {
			return time.Time{}, false
		}
		releaseTime = parsed.UTC()
	case strings.TrimSpace(nextEpisode.AirDate) != "":
		parsed, err := time.Parse("2006-01-02", nextEpisode.AirDate)
		if err != nil {
			return time.Time{}, false
		}
		releaseTime = parsed.UTC()
	default:
		return time.Time{}, false
	}

	now := time.Now().UTC()
	if !releaseTime.After(now) {
		return time.Time{}, false
	}
	if releaseTime.Sub(now) > continueWatchingComingSoonWindow {
		return time.Time{}, false
	}
	return releaseTime, true
}

func watchedEpisodesAfterManualUnwatch(watchedEpisodes, history []models.WatchHistoryItem, numbering *episodeNumberingIndex) []models.WatchHistoryItem {
	if len(watchedEpisodes) == 0 || len(history) == 0 {
		return watchedEpisodes
	}

	latestUnwatched := make(map[string]time.Time)
	for _, item := range history {
		if item.Watched {
			continue
		}
		if hasContradictorySeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs) {
			continue
		}
		season, episode := numbering.canonical(item.SeasonNumber, item.EpisodeNumber)
		key := episodeKey(season, episode)
		activityAt := watchHistoryActivityTime(item)
		if activityAt.After(latestUnwatched[key]) {
			latestUnwatched[key] = activityAt
		}
	}
	if len(latestUnwatched) == 0 {
		return watchedEpisodes
	}

	filtered := make([]models.WatchHistoryItem, 0, len(watchedEpisodes))
	for _, item := range watchedEpisodes {
		season, episode := numbering.canonical(item.SeasonNumber, item.EpisodeNumber)
		key := episodeKey(season, episode)
		if unwatchedAt, ok := latestUnwatched[key]; ok && !watchHistoryActivityTime(item).After(unwatchedAt) {
			continue
		}
		item.SeasonNumber = season
		item.EpisodeNumber = episode
		filtered = append(filtered, item)
	}
	return filtered
}

func watchHistoryActivityTime(item models.WatchHistoryItem) time.Time {
	if item.UpdatedAt.After(item.WatchedAt) {
		return item.UpdatedAt
	}
	return item.WatchedAt
}

// getMovieMetadataWithCache retrieves movie metadata with caching.
func (s *Service) getMovieMetadataWithCache(ctx context.Context, movieID, movieName string, year int, externalIDs map[string]string) (*models.Title, error) {
	s.mu.RLock()
	cached, exists := s.movieMetadataCache[movieID]
	metadataSvc := s.metadataService
	s.mu.RUnlock()

	// Check cache validity
	if exists && time.Now().Before(cached.expiresAt) {
		return cached.details, nil
	}

	if metadataSvc == nil {
		return nil, fmt.Errorf("metadata service not available")
	}

	// Build query from external IDs or parse from movieID
	query := models.MovieDetailsQuery{
		TitleID: movieID,
		Name:    movieName,
		Year:    year,
	}

	// Parse IDs from movieID first (more reliable than external IDs from history)
	// Format: "tmdb:movie:617126" or "tvdb:movie:123456"
	parts := strings.Split(movieID, ":")
	if len(parts) >= 2 {
		switch parts[0] {
		case "tvdb":
			// For TVDB movie IDs like "tvdb:movie:123456", extract the TVDB ID
			if len(parts) >= 3 {
				if id, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
					query.TVDBID = id
				}
			} else if len(parts) >= 2 {
				if id, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
					query.TVDBID = id
				}
			}
		case "tmdb":
			// For TMDB movie IDs like "tmdb:movie:617126", extract the TMDB ID
			if len(parts) >= 3 {
				if id, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
					query.TMDBID = id
				}
			}
		}
	}

	// Fallback to external IDs from playback progress to improve accuracy.
	// Always read TMDB/TVDB/IMDB values if they are available, but do not overwrite
	// IDs that were already parsed from the primary movie ID.
	if externalIDs != nil {
		if query.TMDBID == 0 {
			if tmdbID, ok := externalIDs["tmdb"]; ok {
				if id, err := strconv.ParseInt(tmdbID, 10, 64); err == nil {
					query.TMDBID = id
				}
			}
		}
		if query.TVDBID == 0 {
			if tvdbID, ok := externalIDs["tvdb"]; ok {
				if id, err := strconv.ParseInt(tvdbID, 10, 64); err == nil {
					query.TVDBID = id
				}
			}
		}
		if query.IMDBID == "" {
			if imdbID, ok := externalIDs["imdb"]; ok {
				query.IMDBID = imdbID
			}
		}
	}

	// Fetch from metadata service (use MovieInfo for lightweight fetch without ratings)
	details, err := metadataSvc.MovieInfo(ctx, query)
	if err != nil {
		return nil, err
	}

	// Cache the result
	s.mu.Lock()
	s.movieMetadataCache[movieID] = &cachedMovieMetadata{
		details:   details,
		cachedAt:  time.Now(),
		expiresAt: time.Now().Add(s.metadataCacheTTL),
	}
	s.mu.Unlock()

	return details, nil
}

// getSeriesMetadataWithCache retrieves series metadata with caching.
func (s *Service) getSeriesMetadataWithCache(ctx context.Context, seriesID, seriesName string, externalIDs map[string]string) (*models.SeriesDetails, error) {
	s.mu.RLock()
	cached, exists := s.metadataCache[seriesID]
	metadataSvc := s.metadataService
	s.mu.RUnlock()

	// Check cache validity (negative entries replay the recorded failure so a
	// broken series does not hit the provider twice on every build).
	if exists && time.Now().Before(cached.expiresAt) {
		if cached.err != nil {
			return nil, cached.err
		}
		return cached.details, nil
	}

	if metadataSvc == nil {
		return nil, fmt.Errorf("metadata service not available")
	}

	// Build query from external IDs or parse from seriesID
	query := models.SeriesDetailsQuery{
		TitleID: seriesID,
		Name:    seriesName,
	}

	// Parse IDs from seriesID first (more reliable than external IDs from history)
	// Format: "tmdb:tv:2190" or "tvdb:123456"
	parts := strings.Split(seriesID, ":")
	if len(parts) >= 2 {
		switch parts[0] {
		case "tvdb":
			if id, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
				query.TVDBID = id
			}
		case "tmdb":
			// For TMDB IDs like "tmdb:tv:2190", extract the TMDB ID
			if len(parts) >= 3 {
				if id, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
					query.TMDBID = id
				}
			}
		}
	}

	// If still no ID, fallback to external IDs from watch history
	// Prefer TMDB over TVDB as TMDB is more reliable for finding correct language version
	if query.TVDBID == 0 && query.TMDBID == 0 && externalIDs != nil {
		// Try TMDB ID first
		if tmdbID, ok := externalIDs["tmdb"]; ok {
			if id, err := strconv.ParseInt(tmdbID, 10, 64); err == nil {
				query.TMDBID = id
			}
		}
		// Only use TVDB ID from history if no TMDB ID available
		// Note: TVDB IDs from history might be incorrect (e.g., foreign language dubs)
		if query.TMDBID == 0 {
			if tvdbID, ok := externalIDs["tvdb"]; ok {
				if id, err := strconv.ParseInt(tvdbID, 10, 64); err == nil {
					query.TVDBID = id
				}
			}
		}
	}

	// Prefer the lite path for speed, but fall back to full details when the
	// provider cannot represent a TMDB-only series in TVDB. Continue Watching
	// still needs the full result to populate artwork and episode metadata.
	details, err := metadataSvc.SeriesDetailsLite(ctx, query)
	if err != nil {
		liteErr := err
		log.Printf("[history] series metadata lite lookup failed for %q, falling back to full details: %v", seriesID, liteErr)
		details, err = metadataSvc.SeriesDetails(ctx, query)
		if err != nil {
			lookupErr := fmt.Errorf("series metadata lite lookup failed: %v; full lookup failed: %w", liteErr, err)
			// Don't remember failures caused by the caller's own cancellation or
			// deadline; those say nothing about the series.
			if ctx.Err() == nil {
				now := time.Now()
				s.mu.Lock()
				s.metadataCache[seriesID] = &cachedSeriesMetadata{
					err:       lookupErr,
					cachedAt:  now,
					expiresAt: now.Add(seriesMetadataNegativeCacheTTL),
				}
				s.mu.Unlock()
			}
			return nil, lookupErr
		}
	}

	// Cache the result
	s.mu.Lock()
	s.metadataCache[seriesID] = &cachedSeriesMetadata{
		details:   details,
		cachedAt:  time.Now(),
		expiresAt: time.Now().Add(s.metadataCacheTTL),
	}
	s.mu.Unlock()

	return details, nil
}

// getSeriesInfoWithCache retrieves lightweight series info (poster, backdrop, IDs) with caching.
func (s *Service) getSeriesInfoWithCache(ctx context.Context, seriesID, seriesName string, externalIDs map[string]string) (*models.Title, error) {
	s.mu.RLock()
	cached, exists := s.seriesInfoCache[seriesID]
	metadataSvc := s.metadataService
	s.mu.RUnlock()

	// Check cache validity
	if exists && time.Now().Before(cached.expiresAt) {
		return cached.info, nil
	}

	if metadataSvc == nil {
		return nil, fmt.Errorf("metadata service not available")
	}

	// Build query from external IDs or parse from seriesID
	query := models.SeriesDetailsQuery{
		TitleID: seriesID,
		Name:    seriesName,
	}

	// Parse IDs from seriesID first (more reliable than external IDs from history)
	// Format: "tmdb:tv:2190" or "tvdb:123456"
	parts := strings.Split(seriesID, ":")
	if len(parts) >= 2 {
		switch parts[0] {
		case "tvdb":
			if id, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
				query.TVDBID = id
			}
		case "tmdb":
			// For TMDB IDs like "tmdb:tv:2190", extract the TMDB ID
			if len(parts) >= 3 {
				if id, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
					query.TMDBID = id
				}
			}
		}
	}

	// If still no ID, fallback to external IDs from watch history
	if query.TVDBID == 0 && query.TMDBID == 0 && externalIDs != nil {
		// Try TMDB ID first
		if tmdbID, ok := externalIDs["tmdb"]; ok {
			if id, err := strconv.ParseInt(tmdbID, 10, 64); err == nil {
				query.TMDBID = id
			}
		}
		// Only use TVDB ID from history if no TMDB ID available
		if query.TMDBID == 0 {
			if tvdbID, ok := externalIDs["tvdb"]; ok {
				if id, err := strconv.ParseInt(tvdbID, 10, 64); err == nil {
					query.TVDBID = id
				}
			}
		}
	}

	// Fetch lightweight info from metadata service (no episodes)
	info, err := metadataSvc.SeriesInfo(ctx, query)
	if err != nil {
		return nil, err
	}

	// Cache the result
	s.mu.Lock()
	s.seriesInfoCache[seriesID] = &cachedSeriesInfo{
		info:      info,
		cachedAt:  time.Now(),
		expiresAt: time.Now().Add(s.metadataCacheTTL),
	}
	s.mu.Unlock()

	return info, nil
}
