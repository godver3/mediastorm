package metadata

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/models"
)

func (s *Service) enrichLiteMissingGenres(ctx context.Context, items []models.TrendingItem) bool {
	var changed atomic.Bool
	var wg sync.WaitGroup
	sem := make(chan struct{}, backgroundCustomListEnrichConcurrency)

	for i := range items {
		if len(items[i].Title.Genres) > 0 || items[i].Title.TMDBID <= 0 {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if s.applyTMDBGenreFallback(ctx, &items[idx].Title) {
				changed.Store(true)
			}
		}(i)
	}
	wg.Wait()
	return changed.Load()
}

func (s *Service) enrichLiteMDBListItems(ctx context.Context, items []mdblistItem, progressID string) []models.TrendingItem {
	results := make([]models.TrendingItem, len(items))
	if len(items) == 0 {
		return results
	}
	if progressID != "" {
		s.updateProgressPhase(progressID, "fast-enriching", len(items))
	}

	sem := make(chan struct{}, foregroundCustomListEnrichConcurrency)
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Add(1)
		go func(idx int, it mdblistItem) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = s.enrichLiteCustomListItem(ctx, it)
			if progressID != "" {
				s.incrementProgress(progressID)
			}
		}(i, item)
	}
	wg.Wait()
	return results
}

func customListArtworkLimit(opts CustomListOptions) int {
	if opts.ArtworkLimit > 0 {
		return opts.ArtworkLimit
	}
	if opts.Lite {
		return customListLiteArtworkLimit
	}
	return customListShelfArtworkLimit
}

// buildMDBListItemIDForHistory constructs the watch history item ID from raw MDBList data.
// Mirrors the logic of buildItemIDForHistory in the handlers package.
func buildMDBListItemIDForHistory(item mdblistItem, mediaType string) string {
	if mediaType == "series" && item.TVDBID != nil && *item.TVDBID > 0 {
		return fmt.Sprintf("tvdb:%d", *item.TVDBID)
	}
	if mediaType == "movie" && item.TMDBID != nil && *item.TMDBID > 0 {
		return fmt.Sprintf("tmdb:movie:%d", *item.TMDBID)
	}
	if mediaType == "series" && item.TMDBID != nil && *item.TMDBID > 0 {
		return fmt.Sprintf("tmdb:tv:%d", *item.TMDBID)
	}
	if mediaType == "movie" && item.TVDBID != nil && *item.TVDBID > 0 {
		return fmt.Sprintf("tvdb:movie:%d", *item.TVDBID)
	}
	return ""
}

// filterWatchedMDBListItems removes watched items from raw MDBList data using IDs
// already present (no HTTP calls needed).
func filterWatchedMDBListItems(items []mdblistItem, userID string, historySvc HistoryChecker) []mdblistItem {
	if userID == "" || historySvc == nil {
		return items
	}
	result := make([]mdblistItem, 0, len(items))
	filteredCount := 0
	for _, item := range items {
		mediaType := mdblistItemMediaType(item)
		itemID := buildMDBListItemIDForHistory(item, mediaType)
		if itemID == "" {
			result = append(result, item)
			continue
		}
		watchItem, _ := historySvc.GetWatchHistoryItem(userID, mediaType, itemID)
		if watchItem == nil || !watchItem.Watched {
			result = append(result, item)
		} else {
			filteredCount++
			if filteredCount <= 3 {
				log.Printf("[hideWatched] pre-filtered %s: %s (itemID=%s)", mediaType, item.Title, itemID)
			}
		}
	}
	if filteredCount > 0 {
		log.Printf("[hideWatched] pre-filter result: %d/%d items kept (filtered %d)", len(result), len(items), filteredCount)
	}
	return result
}

// applyTVDBSeriesReleaseDate records the series premiere date from a TVDB
// extended payload: the earliest regular-season episode air date when episodes
// were requested, else the series firstAired date.
func applyTVDBSeriesReleaseDate(title *models.Title, ext tvdbSeriesExtendedData) {
	if title == nil {
		return
	}
	premiere := ""
	for _, episode := range ext.Episodes {
		if episode.SeasonNumber <= 0 {
			continue
		}
		if aired := models.NormalizeReleaseDate(episode.Aired); aired != "" && (premiere == "" || aired < premiere) {
			premiere = aired
		}
	}
	if premiere == "" {
		premiere = models.NormalizeReleaseDate(ext.FirstAired)
	}
	if premiere != "" {
		title.ReleaseDate = premiere
	}
}

func seriesReleaseStatusFromTVDBEpisodes(episodes []tvdbEpisode) string {
	now := time.Now()
	for _, episode := range episodes {
		modelEpisode := models.SeriesEpisode{
			AiredDate: strings.TrimSpace(episode.Aired),
		}
		if models.SeriesEpisodeHasAired(modelEpisode, now) {
			return models.SeriesReleaseStatusReleased
		}
	}
	return models.SeriesReleaseStatusUnreleased
}

// seriesReleaseStatusFromTVDBExtended determines whether a series has begun
// airing without assuming the extended response contains episodes. TVDB only
// includes episode rows when the request asks for episode metadata, while the
// lightweight list paths intentionally request artwork alone.
func seriesReleaseStatusFromTVDBExtended(ext tvdbSeriesExtendedData, fallback models.Title) string {
	if len(ext.Episodes) > 0 {
		return seriesReleaseStatusFromTVDBEpisodes(ext.Episodes)
	}
	if firstAired := strings.TrimSpace(ext.FirstAired); firstAired != "" {
		return models.SeriesReleaseStatusFromDate(firstAired)
	}
	if strings.EqualFold(strings.TrimSpace(fallback.Status), models.SeriesReleaseStatusReleased) {
		return models.SeriesReleaseStatusReleased
	}
	return models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(fallback))
}

func applyTVDBMovieExtendedMetadata(title *models.Title, ext tvdbMovieExtendedData) {
	applyTVDBArtworks(title, ext.Artworks)
	title.CountryCode = strings.TrimSpace(ext.OriginalCountry)
	if len(title.Genres) == 0 {
		if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
			title.Genres = genres
		}
	}
}
