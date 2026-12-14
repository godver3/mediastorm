package scheduler

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/simkl"
)

// extractSimklIDs builds Simkl show/movie IDs from local history identity fields.
func extractSimklIDs(mediaType, itemID, seriesID string, extIDs map[string]string) simkl.IDs {
	ids := simkl.IDs{}
	if mediaType == "episode" {
		extIDs = mediaidentity.EnrichShowExternalIDs(seriesID, itemID, extIDs)
	} else {
		extIDs = mediaidentity.NormalizeExternalIDs(extIDs)
		// Promote provider from catalog item IDs like tmdb:movie:123.
		if provider, numeric := mediaidentity.SeriesProviderAndID(itemID); provider != "" && numeric != "" {
			if extIDs == nil {
				extIDs = map[string]string{}
			}
			if strings.TrimSpace(extIDs[provider]) == "" {
				extIDs[provider] = numeric
			}
		}
	}
	if extIDs == nil {
		return ids
	}
	if v := strings.TrimSpace(extIDs["imdb"]); v != "" {
		ids.IMDB = v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(extIDs["tmdb"])); err == nil && v > 0 {
		ids.TMDB = v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(extIDs["tvdb"])); err == nil && v > 0 {
		ids.TVDB = v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(extIDs["simkl"])); err == nil && v > 0 {
		ids.Simkl = v
	}
	return ids
}

func latestTimeInSimklActivity(activity simkl.ActivityResponse) time.Time {
	var latest time.Time
	var walk func(interface{})
	walk = func(v interface{}) {
		switch value := v.(type) {
		case map[string]interface{}:
			for _, child := range value {
				walk(child)
			}
		case []interface{}:
			for _, child := range value {
				walk(child)
			}
		case string:
			if ts, err := time.Parse(time.RFC3339, value); err == nil && ts.After(latest) {
				latest = ts
			}
		}
	}
	walk(map[string]interface{}(activity))
	return latest
}

func simklAllItemsToWatchHistory(resp *simkl.AllItemsResponse, watched *bool) []models.WatchHistoryUpdate {
	return (&Service{}).simklAllItemsToWatchHistory(resp, watched)
}

func (s *Service) simklAllItemsToWatchHistory(resp *simkl.AllItemsResponse, watched *bool) []models.WatchHistoryUpdate {
	if resp == nil {
		return nil
	}
	var updates []models.WatchHistoryUpdate
	for _, raw := range resp.Movies {
		if update := simklMovieToUpdate(raw, watched); update != nil {
			updates = append(updates, *update)
		}
	}
	for _, raw := range resp.Shows {
		updates = append(updates, s.simklShowToUpdates(raw, watched)...)
	}
	for _, raw := range resp.Anime {
		if strings.EqualFold(stringFromAny(decodeJSONObject(raw)["anime_type"]), "movie") {
			if update := simklMovieToUpdate(raw, watched); update != nil {
				updates = append(updates, *update)
			}
			continue
		}
		updates = append(updates, s.simklShowToUpdates(raw, watched)...)
	}
	return updates
}

func simklMovieToUpdate(raw json.RawMessage, watched *bool) *models.WatchHistoryUpdate {
	obj := decodeJSONObject(raw)
	if len(obj) == 0 || !simklItemIsWatched(obj) {
		return nil
	}
	movie := nestedObject(obj, "movie")
	if movie == nil {
		movie = nestedObject(obj, "show") // Simkl puts anime movies in the anime bucket.
	}
	if movie == nil {
		movie = obj
	}
	ids := simklIDsFromObject(movie)
	if len(ids) == 0 {
		ids = simklIDsFromObject(obj)
	}
	itemID := simklMovieItemID(ids)
	if itemID == "" {
		return nil
	}
	return &models.WatchHistoryUpdate{
		MediaType:   "movie",
		ItemID:      itemID,
		Name:        stringFromAny(movie["title"]),
		Year:        intFromAny(movie["year"]),
		Watched:     watched,
		WatchedAt:   simklFirstTime(obj, "watched_at", "last_watched_at", "completed_at", "last_watched"),
		ExternalIDs: ids,
	}
}

func simklShowToUpdates(raw json.RawMessage, watched *bool) []models.WatchHistoryUpdate {
	return (&Service{}).simklShowToUpdates(raw, watched)
}

func (s *Service) simklShowToUpdates(raw json.RawMessage, watched *bool) []models.WatchHistoryUpdate {
	obj := decodeJSONObject(raw)
	if len(obj) == 0 {
		return nil
	}
	parentWatched := simklItemIsWatched(obj)
	show := nestedObject(obj, "show")
	if show == nil {
		show = nestedObject(obj, "anime")
	}
	if show == nil {
		show = obj
	}
	ids := simklIDsFromObject(show)
	if len(ids) == 0 {
		ids = simklIDsFromObject(obj)
	}
	seriesID := simklSeriesItemID(ids)
	if seriesID == "" {
		return nil
	}

	showTitle := stringFromAny(show["title"])
	showYear := intFromAny(show["year"])
	var updates []models.WatchHistoryUpdate
	for _, seasonObj := range objectArray(obj["seasons"]) {
		seasonNumber := intFromAny(seasonObj["number"])
		for _, episodeObj := range objectArray(seasonObj["episodes"]) {
			episodeNumber := intFromAny(episodeObj["number"])
			if episodeNumber == 0 {
				episodeNumber = intFromAny(episodeObj["episode"])
			}
			if seasonNumber < 0 || episodeNumber <= 0 {
				continue
			}
			watchedAt := simklFirstTime(episodeObj, "watched_at", "last_watched_at", "completed_at", "last_watched")
			if watchedAt.IsZero() {
				if !parentWatched {
					continue
				}
				watchedAt = simklFirstTime(obj, "watched_at", "last_watched_at", "completed_at", "last_watched")
			}
			localSeriesID, localTitle, localYear := seriesID, showTitle, showYear
			localIDs, sourceSeason := ids, seasonNumber
			if mappedID, mappedIDs, mappedSeason, ok := simkl.CatalogEpisodeIdentity(ids, seasonNumber, episodeNumber); ok {
				localSeriesID, localIDs, sourceSeason = mappedID, mappedIDs, mappedSeason
				localTitle, localYear = "Monster: The Lizzie Borden Story", 2026
			}
			episodeIDs := cloneStringMap(localIDs)
			absoluteEpisode := 0
			if episodeNumber >= 1000 {
				absoluteEpisode = episodeNumber
			}
			localSeason, localEpisode, localAbsolute, episodeTitle := s.canonicalizeProviderEpisode("simkl", localIDs, nil, sourceSeason, episodeNumber, absoluteEpisode, stringFromAny(episodeObj["title"]))
			if localAbsolute > 0 {
				episodeIDs["absoluteEpisode"] = strconv.Itoa(localAbsolute)
			}
			updates = append(updates, models.WatchHistoryUpdate{
				MediaType:     "episode",
				ItemID:        fmt.Sprintf("%s:s%02de%02d", localSeriesID, localSeason, localEpisode),
				Name:          episodeTitle,
				Year:          localYear,
				Watched:       watched,
				WatchedAt:     watchedAt,
				ExternalIDs:   episodeIDs,
				SeriesID:      localSeriesID,
				SeriesName:    localTitle,
				SeasonNumber:  localSeason,
				EpisodeNumber: localEpisode,
			})
		}
	}
	return updates
}

func simklItemIsWatched(obj map[string]interface{}) bool {
	status := strings.ToLower(strings.TrimSpace(stringFromAny(obj["status"])))
	return status == "" || status == "completed"
}

func simklMovieItemID(ids map[string]string) string {
	if id := ids["tvdb"]; id != "" {
		return "tvdb:movie:" + id
	}
	if id := ids["tmdb"]; id != "" {
		return "tmdb:movie:" + id
	}
	return ids["imdb"]
}

func simklSeriesItemID(ids map[string]string) string {
	if id := ids["tvdb"]; id != "" {
		return "tvdb:series:" + id
	}
	if id := ids["tmdb"]; id != "" {
		return "tmdb:tv:" + id
	}
	if id := ids["imdb"]; id != "" {
		return "imdb:" + id
	}
	return ""
}

func simklIDsFromObject(obj map[string]interface{}) map[string]string {
	idsObj := nestedObject(obj, "ids")
	ids := make(map[string]string)
	for _, key := range []string{"simkl", "imdb", "tmdb", "tvdb"} {
		if value := stringFromAny(idsObj[key]); value != "" {
			ids[key] = value
		}
	}
	return ids
}

func simklFirstTime(obj map[string]interface{}, keys ...string) time.Time {
	for _, key := range keys {
		if ts, ok := parseFlexibleTime(obj[key]); ok {
			return ts
		}
	}
	return time.Time{}
}

func decodeJSONObject(raw json.RawMessage) map[string]interface{} {
	var obj map[string]interface{}
	_ = json.Unmarshal(raw, &obj)
	return obj
}

func nestedObject(obj map[string]interface{}, key string) map[string]interface{} {
	if obj == nil {
		return nil
	}
	child, _ := obj[key].(map[string]interface{})
	return child
}

func objectArray(value interface{}) []map[string]interface{} {
	array, ok := value.([]interface{})
	if !ok {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(array))
	for _, item := range array {
		if obj, ok := item.(map[string]interface{}); ok {
			out = append(out, obj)
		}
	}
	return out
}

func parseFlexibleTime(value interface{}) (time.Time, bool) {
	v, ok := value.(string)
	if !ok || strings.TrimSpace(v) == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if ts, err := time.Parse(layout, v); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

func stringFromAny(value interface{}) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if math.Trunc(v) == v {
			return strconv.Itoa(int(v))
		}
		return fmt.Sprintf("%v", v)
	case int:
		return strconv.Itoa(v)
	case json.Number:
		return v.String()
	default:
		return ""
	}
}

func intFromAny(value interface{}) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		i, _ := strconv.Atoi(v)
		return i
	case json.Number:
		i, _ := strconv.Atoi(v.String())
		return i
	default:
		return 0
	}
}
