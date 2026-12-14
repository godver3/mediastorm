package scheduler

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/scrob"
)

func scrobHistoryItemChangedAt(item models.WatchHistoryItem) time.Time {
	if !item.UpdatedAt.IsZero() {
		return item.UpdatedAt
	}
	return item.WatchedAt
}

func enrichScrobExportEpisode(ctx context.Context, metadataSvc schedulerMetadataService, cache map[string]*models.SeriesDetails, item models.WatchHistoryItem) models.WatchHistoryItem {
	if item.MediaType != "episode" || metadataSvc == nil {
		return item
	}
	ext := mediaidentity.EnrichShowExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs)
	query, cacheKey := scrobSeriesDetailsQuery(ext)
	if cacheKey == "" {
		return item
	}
	details, cached := cache[cacheKey]
	if !cached {
		var err error
		details, err = metadataSvc.SeriesDetailsLite(ctx, query)
		if err != nil {
			log.Printf("[scheduler] Scrob export: unable to enrich %s S%02dE%02d: %v", cacheKey, item.SeasonNumber, item.EpisodeNumber, err)
		}
		cache[cacheKey] = details
	}
	if details == nil {
		return item
	}
	match := matchScrobExportEpisode(details, item)
	if match == nil {
		return item
	}

	item.ExternalIDs = cloneStringMap(ext)
	if item.ExternalIDs == nil {
		item.ExternalIDs = make(map[string]string)
	}
	if details.Title.TMDBID > 0 {
		item.ExternalIDs["tmdb"] = strconv.FormatInt(details.Title.TMDBID, 10)
	}
	if details.Title.TVDBID > 0 {
		item.ExternalIDs["tvdb"] = strconv.FormatInt(details.Title.TVDBID, 10)
	}
	if details.Title.IMDBID != "" {
		item.ExternalIDs["imdb"] = details.Title.IMDBID
	}
	if match.TMDBID > 0 {
		item.ExternalIDs["episodeTmdb"] = strconv.FormatInt(match.TMDBID, 10)
	}
	if match.TVDBID > 0 {
		item.ExternalIDs["episodeTvdb"] = strconv.FormatInt(match.TVDBID, 10)
	}
	if match.AbsoluteEpisodeNumber > 0 {
		item.ExternalIDs["absoluteEpisode"] = strconv.Itoa(match.AbsoluteEpisodeNumber)
	}
	item.SeasonNumber = match.SeasonNumber
	item.EpisodeNumber = match.EpisodeNumber
	if match.TMDBSeasonNumber >= 0 && match.TMDBEpisodeNumber > 0 {
		item.SeasonNumber = match.TMDBSeasonNumber
		item.EpisodeNumber = match.TMDBEpisodeNumber
	}
	if strings.TrimSpace(item.Name) == "" && strings.TrimSpace(match.Name) != "" {
		item.Name = match.Name
	}
	return item
}

func scrobSeriesDetailsQuery(ext map[string]string) (models.SeriesDetailsQuery, string) {
	var query models.SeriesDetailsQuery
	if id := scrobPositiveID(ext["tmdb"]); id > 0 {
		query.TMDBID = int64(id)
	}
	if id := scrobPositiveID(ext["tvdb"]); id > 0 {
		query.TVDBID = int64(id)
	}
	query.IMDBID = strings.TrimSpace(ext["imdb"])
	switch {
	case query.TVDBID > 0:
		query.TitleID = fmt.Sprintf("tvdb:series:%d", query.TVDBID)
		return query, query.TitleID
	case query.TMDBID > 0:
		query.TitleID = fmt.Sprintf("tmdb:tv:%d", query.TMDBID)
		return query, query.TitleID
	case query.IMDBID != "":
		query.TitleID = "imdb:" + query.IMDBID
		return query, query.TitleID
	default:
		return query, ""
	}
}

func matchScrobExportEpisode(details *models.SeriesDetails, item models.WatchHistoryItem) *models.SeriesEpisode {
	if details == nil {
		return nil
	}
	episodeTMDBID := scrobPositiveID(item.ExternalIDs["episodeTmdb"])
	episodeTVDBID := scrobPositiveID(item.ExternalIDs["episodeTvdb"])
	absoluteEpisode := scrobPositiveID(item.ExternalIDs["absoluteEpisode"])
	var exact, explicitAbsolute, inferredAbsolute *models.SeriesEpisode
	for _, season := range details.Seasons {
		for i := range season.Episodes {
			episode := &season.Episodes[i]
			if episodeTMDBID > 0 && episode.TMDBID == int64(episodeTMDBID) {
				return episode
			}
			if episodeTVDBID > 0 && episode.TVDBID == int64(episodeTVDBID) {
				return episode
			}
			if exact == nil && episode.SeasonNumber == item.SeasonNumber && episode.EpisodeNumber == item.EpisodeNumber {
				exact = episode
			}
			if explicitAbsolute == nil && absoluteEpisode > 0 && episode.AbsoluteEpisodeNumber == absoluteEpisode {
				explicitAbsolute = episode
			}
			if inferredAbsolute == nil && episode.AbsoluteEpisodeNumber > 0 && episode.AbsoluteEpisodeNumber == item.EpisodeNumber {
				inferredAbsolute = episode
			}
		}
	}
	if exact != nil {
		return exact
	}
	if explicitAbsolute != nil {
		return explicitAbsolute
	}
	return inferredAbsolute
}

func scrobRemoteKey(media scrob.Media) string {
	switch media.Type {
	case "movie":
		if media.TMDBID > 0 {
			return fmt.Sprintf("movie:%d", media.TMDBID)
		}
	case "episode":
		if media.ShowTMDBID > 0 && media.EpisodeNumber > 0 {
			return fmt.Sprintf("episode:%d:%d:%d", media.ShowTMDBID, media.SeasonNumber, media.EpisodeNumber)
		}
	}
	return ""
}

func localItemToScrob(item models.WatchHistoryItem) (scrob.WatchEvent, string, bool) {
	event := scrob.WatchEvent{MediaType: item.MediaType, Completed: true}
	if !item.WatchedAt.IsZero() {
		watchedAt := item.WatchedAt.UTC()
		event.WatchedAt = &watchedAt
	}
	switch item.MediaType {
	case "movie":
		id := scrobPositiveID(item.ExternalIDs["tmdb"])
		if id == 0 {
			id = scrobIDFromItem(item.ItemID, "tmdb:")
		}
		if id == 0 {
			return event, "", false
		}
		event.TMDBID = id
		return event, fmt.Sprintf("movie:%d", id), true
	case "episode":
		ext := mediaidentity.EnrichShowExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs)
		showID := scrobPositiveID(ext["tmdb"])
		if showID == 0 || item.SeasonNumber < 0 || item.EpisodeNumber <= 0 {
			return event, "", false
		}
		event.TMDBID = scrobPositiveID(ext["episodeTmdb"])
		event.SeriesTMDBID = showID
		event.SeriesTVDBID = scrobPositiveID(ext["tvdb"])
		event.SeasonNumber, event.EpisodeNumber = item.SeasonNumber, item.EpisodeNumber
		return event, fmt.Sprintf("episode:%d:%d:%d", showID, item.SeasonNumber, item.EpisodeNumber), true
	}
	return event, "", false
}

func scrobPositiveID(raw string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(raw))
	if n > 0 {
		return n
	}
	return 0
}

func scrobIDFromItem(itemID, prefix string) int {
	if strings.HasPrefix(strings.ToLower(itemID), prefix) {
		return scrobPositiveID(itemID[len(prefix):])
	}
	return 0
}
