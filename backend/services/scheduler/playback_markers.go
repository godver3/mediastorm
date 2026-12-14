package scheduler

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/trakt"
)

func (s *Service) findHiddenPlaybackMarker(profileID string, update models.PlaybackProgressUpdate) *models.PlaybackProgress {
	if s.historyService == nil {
		return nil
	}

	switch update.MediaType {
	case "movie":
		for _, itemID := range alternateItemIDs(update.MediaType, update.ItemID, update.ExternalIDs) {
			marker, err := s.historyService.GetPlaybackProgress(profileID, "movie", itemID)
			if err != nil || marker == nil {
				continue
			}
			if marker.HiddenFromContinueWatching &&
				marker.MediaType == "movie" &&
				marker.ItemID == marker.SeriesID &&
				marker.SeasonNumber == 0 &&
				marker.EpisodeNumber == 0 {
				return marker
			}
		}
	case "episode":
		seriesIDs := alternateSeriesIDs(update.SeriesID, update.ExternalIDs)
		for _, seriesID := range seriesIDs {
			marker, err := s.historyService.GetPlaybackProgress(profileID, "episode", seriesID)
			if err != nil || marker == nil {
				continue
			}
			if marker.HiddenFromContinueWatching &&
				marker.MediaType == "episode" &&
				marker.SeasonNumber == 0 &&
				marker.EpisodeNumber == 0 {
				return marker
			}
		}
	}

	return nil
}

func alternateSeriesIDs(primarySeriesID string, externalIDs map[string]string) []string {
	if primarySeriesID == "" {
		return nil
	}

	ids := []string{primarySeriesID}
	seen := map[string]bool{strings.ToLower(primarySeriesID): true}
	add := func(id string) {
		lower := strings.ToLower(id)
		if id != "" && !seen[lower] {
			seen[lower] = true
			ids = append(ids, id)
		}
	}

	if v, ok := externalIDs["tvdb"]; ok && v != "" {
		add(fmt.Sprintf("tvdb:series:%s", v))
	}
	if v, ok := externalIDs["tmdb"]; ok && v != "" {
		add(fmt.Sprintf("tmdb:tv:%s", v))
	}
	if v, ok := externalIDs["imdb"]; ok && v != "" {
		add(fmt.Sprintf("imdb:%s", v))
	}

	return ids
}

func (s *Service) latestWatchStateForItem(profileID, mediaType string, itemIDs []string) (*models.WatchHistoryItem, error) {
	var latest *models.WatchHistoryItem
	for _, itemID := range itemIDs {
		item, err := s.historyService.GetWatchHistoryItem(profileID, mediaType, itemID)
		if err != nil {
			return nil, err
		}
		if item == nil {
			continue
		}
		if latest == nil || isNewerWatchState(item, latest) {
			copy := *item
			latest = &copy
		}
	}
	return latest, nil
}

func isNewerWatchState(candidate, current *models.WatchHistoryItem) bool {
	if current == nil {
		return true
	}
	if candidate == nil {
		return false
	}
	if candidate.UpdatedAt.After(current.UpdatedAt) {
		return true
	}
	if current.UpdatedAt.After(candidate.UpdatedAt) {
		return false
	}
	if candidate.Watched != current.Watched {
		return !candidate.Watched
	}
	return candidate.ID < current.ID
}

func playbackPercentCountsAsProgress(percent float64) bool {
	return percent > 1 && percent < traktPlaybackWatchedThreshold
}

func playbackPercentCountsAsWatched(percent float64) bool {
	return percent >= traktPlaybackWatchedThreshold
}

// traktPlaybackItemToUpdate converts a Trakt PlaybackItem to a PlaybackProgressUpdate.
func (s *Service) traktPlaybackItemToUpdate(item trakt.PlaybackItem) *models.PlaybackProgressUpdate {
	update := &models.PlaybackProgressUpdate{
		Timestamp: item.PausedAt,
		IsPaused:  true,
	}

	if item.Type == "movie" && item.Movie != nil {
		ids := trakt.IDsToMap(item.Movie.IDs)
		// Use prefixed IDs to match the player's format (e.g. "tmdb:movie:603")
		var itemID string
		if tmdbID, ok := ids["tmdb"]; ok && tmdbID != "" {
			itemID = fmt.Sprintf("tmdb:movie:%s", tmdbID)
		} else if tvdbID, ok := ids["tvdb"]; ok && tvdbID != "" {
			itemID = fmt.Sprintf("tvdb:movie:%s", tvdbID)
		} else if imdbID, ok := ids["imdb"]; ok && imdbID != "" {
			itemID = imdbID
		}
		if itemID == "" {
			return nil
		}

		update.MediaType = "movie"
		update.ItemID = itemID
		update.MovieName = item.Movie.Title
		update.Year = item.Movie.Year
		update.ExternalIDs = ids
	} else if item.Type == "episode" && item.Episode != nil && item.Show != nil {
		showIDs := trakt.IDsToMap(item.Show.IDs)
		episodeIDs := trakt.IDsToMap(item.Episode.IDs)
		addEpisodeExternalIDs(showIDs, episodeIDs, item.Episode.NumberAbs)
		var seriesID, itemID string
		if tmdbID, ok := showIDs["tmdb"]; ok && tmdbID != "" {
			seriesID = fmt.Sprintf("tmdb:tv:%s", tmdbID)
			itemID = fmt.Sprintf("tmdb:tv:%s:s%02de%02d", tmdbID, item.Episode.Season, item.Episode.Number)
		} else if tvdbID, ok := showIDs["tvdb"]; ok && tvdbID != "" {
			seriesID = fmt.Sprintf("tvdb:series:%s", tvdbID)
			itemID = fmt.Sprintf("tvdb:series:%s:s%02de%02d", tvdbID, item.Episode.Season, item.Episode.Number)
		} else if imdbID, ok := showIDs["imdb"]; ok && imdbID != "" {
			seriesID = fmt.Sprintf("imdb:%s", imdbID)
			itemID = fmt.Sprintf("imdb:%s:s%02de%02d", imdbID, item.Episode.Season, item.Episode.Number)
		}
		if itemID == "" {
			return nil
		}

		update.MediaType = "episode"
		update.ItemID = itemID
		update.EpisodeName = item.Episode.Title
		update.ExternalIDs = showIDs
		update.SeriesID = seriesID
		update.SeriesName = item.Show.Title
		update.SeasonNumber = item.Episode.Season
		update.EpisodeNumber = item.Episode.Number
	} else {
		return nil
	}

	return update
}

func (s *Service) traktPlaybackItemToHistoryUpdate(item trakt.PlaybackItem) *models.WatchHistoryUpdate {
	progressUpdate := s.traktPlaybackItemToUpdate(item)
	if progressUpdate == nil {
		return nil
	}

	watched := true
	update := &models.WatchHistoryUpdate{
		MediaType:     progressUpdate.MediaType,
		ItemID:        progressUpdate.ItemID,
		Watched:       &watched,
		WatchedAt:     item.PausedAt,
		ExternalIDs:   progressUpdate.ExternalIDs,
		SeasonNumber:  progressUpdate.SeasonNumber,
		EpisodeNumber: progressUpdate.EpisodeNumber,
		SeriesID:      progressUpdate.SeriesID,
		SeriesName:    progressUpdate.SeriesName,
		Year:          progressUpdate.Year,
	}

	if progressUpdate.MediaType == "episode" {
		update.Name = progressUpdate.EpisodeName
	} else {
		update.Name = progressUpdate.MovieName
	}

	return update
}

// alternateItemIDs returns all possible ID variants for a movie or episode,
// so we can find existing local progress regardless of which provider ID was used.
func alternateItemIDs(mediaType, primaryID string, externalIDs map[string]string) []string {
	ids := []string{primaryID}
	if externalIDs == nil {
		return ids
	}
	seen := map[string]bool{strings.ToLower(primaryID): true}

	add := func(id string) {
		lower := strings.ToLower(id)
		if !seen[lower] {
			seen[lower] = true
			ids = append(ids, id)
		}
	}

	if mediaType == "movie" {
		if v, ok := externalIDs["tvdb"]; ok && v != "" {
			add(fmt.Sprintf("tvdb:movie:%s", v))
		}
		if v, ok := externalIDs["tmdb"]; ok && v != "" {
			add(fmt.Sprintf("tmdb:movie:%s", v))
		}
		if v, ok := externalIDs["imdb"]; ok && v != "" {
			add(v)
		}
	}
	if mediaType == "episode" {
		lowerPrimary := strings.ToLower(primaryID)
		idx := strings.LastIndex(lowerPrimary, ":s")
		if idx != -1 {
			suffix := primaryID[idx:]
			if v, ok := externalIDs["tvdb"]; ok && v != "" {
				add(fmt.Sprintf("tvdb:series:%s%s", v, suffix))
			}
			if v, ok := externalIDs["tmdb"]; ok && v != "" {
				add(fmt.Sprintf("tmdb:tv:%s%s", v, suffix))
			}
			if v, ok := externalIDs["imdb"]; ok && v != "" {
				add(fmt.Sprintf("imdb:%s%s", v, suffix))
			}
		}
	}

	return ids
}

// externalIDsToSyncIDs converts map[string]string external IDs to trakt.SyncIDs.
func externalIDsToSyncIDs(extIDs map[string]string) trakt.SyncIDs {
	ids := trakt.SyncIDs{}
	if v, ok := extIDs["tmdb"]; ok {
		ids.TMDB, _ = strconv.Atoi(v)
	}
	if v, ok := extIDs["imdb"]; ok {
		ids.IMDB = v
	}
	if v, ok := extIDs["tvdb"]; ok {
		ids.TVDB, _ = strconv.Atoi(v)
	}
	return ids
}

func episodeIDsToSyncIDs(extIDs map[string]string) trakt.SyncIDs {
	ids := trakt.SyncIDs{}
	if v, ok := extIDs["episodeTmdb"]; ok {
		ids.TMDB, _ = strconv.Atoi(v)
	}
	if v, ok := extIDs["episodeImdb"]; ok {
		ids.IMDB = v
	}
	if v, ok := extIDs["episodeTvdb"]; ok {
		ids.TVDB, _ = strconv.Atoi(v)
	}
	if v, ok := extIDs["episodeTrakt"]; ok {
		ids.Trakt, _ = strconv.Atoi(v)
	}
	return ids
}

func addEpisodeExternalIDs(showIDs map[string]string, episodeIDs map[string]string, absoluteEpisode int) {
	if showIDs == nil {
		return
	}
	if v := episodeIDs["tmdb"]; v != "" {
		showIDs["episodeTmdb"] = v
	}
	if v := episodeIDs["imdb"]; v != "" {
		showIDs["episodeImdb"] = v
	}
	if v := episodeIDs["tvdb"]; v != "" {
		showIDs["episodeTvdb"] = v
	}
	if v := episodeIDs["trakt"]; v != "" {
		showIDs["episodeTrakt"] = v
	}
	if absoluteEpisode > 0 {
		showIDs["absoluteEpisode"] = strconv.Itoa(absoluteEpisode)
	}
}

func (s *Service) canonicalizeTraktEpisode(showIDs map[string]string, episodeIDs map[string]string, episode trakt.Episode) (int, int, int, string) {
	return s.canonicalizeProviderEpisode("trakt", showIDs, episodeIDs, episode.Season, episode.Number, episode.NumberAbs, episode.Title)
}

func (s *Service) canonicalizeProviderEpisode(provider string, showIDs map[string]string, episodeIDs map[string]string, seasonNumber, episodeNumber, absoluteEpisode int, episodeTitle string) (int, int, int, string) {
	return s.canonicalizeProviderEpisodeCached(context.Background(), nil, provider, showIDs, episodeIDs, seasonNumber, episodeNumber, absoluteEpisode, episodeTitle)
}

// The cache belongs to one import, including failed lookups, so a large history
// never repeats metadata requests for every episode of the same show.
func (s *Service) canonicalizeProviderEpisodeCached(parent context.Context, cache map[string]*models.SeriesDetails, provider string, showIDs map[string]string, episodeIDs map[string]string, seasonNumber, episodeNumber, absoluteEpisode int, episodeTitle string) (int, int, int, string) {
	originalSeason := seasonNumber
	originalEpisode := episodeNumber

	s.mu.RLock()
	metadataSvc := s.metadataService
	s.mu.RUnlock()
	if metadataSvc == nil {
		return seasonNumber, episodeNumber, absoluteEpisode, episodeTitle
	}

	var query models.SeriesDetailsQuery
	if tvdbID, ok := positiveIntFromMap(showIDs, "tvdb"); ok {
		query.TVDBID = int64(tvdbID)
	}
	if tmdbID, ok := positiveIntFromMap(showIDs, "tmdb"); ok {
		query.TMDBID = int64(tmdbID)
	}
	query.IMDBID = strings.TrimSpace(showIDs["imdb"])
	if tvdbID, ok := positiveIntFromMap(showIDs, "tvdb"); ok {
		query.TitleID = fmt.Sprintf("tvdb:series:%d", tvdbID)
	} else if tmdbID, ok := positiveIntFromMap(showIDs, "tmdb"); ok {
		query.TitleID = fmt.Sprintf("tmdb:tv:%d", tmdbID)
	} else if query.IMDBID != "" {
		query.TitleID = fmt.Sprintf("imdb:%s", query.IMDBID)
	}
	if query.TVDBID == 0 && query.TMDBID == 0 && query.IMDBID == "" && query.TitleID == "" {
		return seasonNumber, episodeNumber, absoluteEpisode, episodeTitle
	}

	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	cacheKey := fmt.Sprintf("%d:%d:%s", query.TVDBID, query.TMDBID, query.IMDBID)
	details, cached := cache[cacheKey]
	var err error
	if !cached {
		details, err = metadataSvc.SeriesDetailsLite(ctx, query)
		if cache != nil {
			cache[cacheKey] = details
		}
	}
	if err != nil || details == nil {
		if err != nil {
			log.Printf("[scheduler] %s import: unable to resolve canonical episode for %s S%02dE%02d: %v",
				provider, query.TitleID, originalSeason, originalEpisode, err)
		}
		return seasonNumber, episodeNumber, absoluteEpisode, episodeTitle
	}

	episodeTVDBID, hasEpisodeTVDBID := positiveIntFromMap(episodeIDs, "tvdb")
	episodeTMDBID, hasEpisodeTMDBID := positiveIntFromMap(episodeIDs, "tmdb")
	// Episode-ID matches are ranked: the provider's own slot first, then TVDB,
	// then TMDB. Merged metadata can carry the same TMDB episode ID on two
	// episodes (e.g. a TVDB-only special sharing a regular episode's air date),
	// so the first ID hit in season order must not win outright.
	var exactMatch, absoluteMatch, tvdbMatch, tmdbMatch *models.SeriesEpisode
	for _, season := range details.Seasons {
		for _, localEpisode := range season.Episodes {
			matchesTVDB := hasEpisodeTVDBID && localEpisode.TVDBID == int64(episodeTVDBID)
			matchesTMDB := hasEpisodeTMDBID && (localEpisode.TMDBID == int64(episodeTMDBID) || strings.TrimSpace(localEpisode.ID) == fmt.Sprintf("tmdb:episode:%d", episodeTMDBID))
			// A TMDB hit on an episode whose TVDB ID contradicts the provider's is a collision.
			if matchesTMDB && hasEpisodeTVDBID && localEpisode.TVDBID > 0 && !matchesTVDB {
				matchesTMDB = false
			}
			isSlot := localEpisode.SeasonNumber == originalSeason && localEpisode.EpisodeNumber == originalEpisode
			episodeCopy := localEpisode
			if exactMatch == nil && isSlot {
				exactMatch = &episodeCopy
			}
			if isSlot && (matchesTVDB || matchesTMDB) {
				return s.applyCanonicalEpisode(provider, query.TitleID, originalSeason, originalEpisode, episodeIDs, localEpisode, absoluteEpisode, episodeTitle)
			}
			if matchesTVDB && tvdbMatch == nil {
				tvdbMatch = &episodeCopy
			} else if matchesTMDB && tmdbMatch == nil {
				tmdbMatch = &episodeCopy
			} else if !matchesTVDB && !matchesTMDB && absoluteEpisode > 0 && localEpisode.AbsoluteEpisodeNumber == absoluteEpisode {
				absoluteMatch = &episodeCopy
			}
		}
	}
	if tvdbMatch != nil {
		return s.applyCanonicalEpisode(provider, query.TitleID, originalSeason, originalEpisode, episodeIDs, *tvdbMatch, absoluteEpisode, episodeTitle)
	}
	if tmdbMatch != nil {
		return s.applyCanonicalEpisode(provider, query.TitleID, originalSeason, originalEpisode, episodeIDs, *tmdbMatch, absoluteEpisode, episodeTitle)
	}
	if absoluteMatch != nil {
		addResolvedEpisodeExternalIDs(episodeIDs, *absoluteMatch)
		if absoluteMatch.AbsoluteEpisodeNumber > 0 {
			absoluteEpisode = absoluteMatch.AbsoluteEpisodeNumber
		}
		if strings.TrimSpace(absoluteMatch.Name) != "" {
			episodeTitle = absoluteMatch.Name
		}
		if absoluteMatch.SeasonNumber != originalSeason || absoluteMatch.EpisodeNumber != originalEpisode {
			log.Printf("[scheduler] %s import: canonicalized episode %s S%02dE%02d abs=%d -> S%02dE%02d",
				provider, query.TitleID, originalSeason, originalEpisode, absoluteEpisode, absoluteMatch.SeasonNumber, absoluteMatch.EpisodeNumber)
		}
		return absoluteMatch.SeasonNumber, absoluteMatch.EpisodeNumber, absoluteEpisode, episodeTitle
	}
	if exactMatch != nil {
		addResolvedEpisodeExternalIDs(episodeIDs, *exactMatch)
		if exactMatch.AbsoluteEpisodeNumber > 0 {
			absoluteEpisode = exactMatch.AbsoluteEpisodeNumber
		}
		if strings.TrimSpace(exactMatch.Name) != "" {
			episodeTitle = exactMatch.Name
		}
		return exactMatch.SeasonNumber, exactMatch.EpisodeNumber, absoluteEpisode, episodeTitle
	}

	return seasonNumber, episodeNumber, absoluteEpisode, episodeTitle
}
