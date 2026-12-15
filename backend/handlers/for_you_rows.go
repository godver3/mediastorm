package handlers

import (
	"context"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

// Discovery rows ("Because You Watched X", "Hidden Gems: …", "More from
// <director>", "More with <actor>") are per-profile Home shelves the server
// adds to the profile's settings when HomeShelves.DiscoveryRows is on. They
// travel as ordinary `type: tmdb` shelves with tmdbSourceType "for-you", so
// every client renders them through display-list without an update. They are
// never stored: PutSettings strips them.
const (
	ForYouShelfIDPrefix = "for-you-"
	forYouSourceType    = "for-you"
	forYouBecauseRows   = 3
	// Taste rows (hidden gems, director, actor, popular on streaming) rotate
	// daily: this many of the available ones show each day.
	forYouTasteRows         = 4
	forYouBecauseWindowDays = 45
	forYouShelvesCacheTTL   = 30 * time.Minute
	forYouSettingsBudget    = 1500 * time.Millisecond
	forYouBackgroundBudget  = 30 * time.Second
)

// IsForYouShelfID reports whether a shelf is a generated discovery row.
func IsForYouShelfID(id string) bool {
	return strings.HasPrefix(id, ForYouShelfIDPrefix)
}

// StripForYouShelves removes generated discovery rows before settings are saved.
func StripForYouShelves(shelves []models.ShelfConfig) []models.ShelfConfig {
	kept := shelves[:0:0]
	for _, shelf := range shelves {
		if !IsForYouShelfID(shelf.ID) {
			kept = append(kept, shelf)
		}
	}
	return kept
}

func (h *MetadataHandler) discoveryRowsEnabled() bool {
	if h.CfgManager == nil {
		return false
	}
	cfg, err := h.CfgManager.Load()
	return err == nil && cfg.HomeShelves.DiscoveryRows
}

// AugmentHomeShelves adds the profile's discovery rows after "My
// Recommended". It waits up to forYouSettingsBudget; a slower first build
// finishes in the background so the next settings fetch has the rows.
func (h *MetadataHandler) AugmentHomeShelves(ctx context.Context, userID string, shelves []models.ShelfConfig) []models.ShelfConfig {
	shelves = StripForYouShelves(shelves)
	if userID == "" || h.HistoryService == nil || !h.discoveryRowsEnabled() {
		return shelves
	}
	// Kids profiles keep their rating- or list-gated shelves: TMDB's
	// recommendation and credit lists carry no certifications to gate on.
	if _, ok := h.kidsProfile(userID); ok {
		return shelves
	}
	done := make(chan []models.ShelfConfig, 1)
	go func() {
		buildCtx, cancel := context.WithTimeout(context.Background(), forYouBackgroundBudget)
		defer cancel()
		done <- h.forYouShelves(buildCtx, userID)
	}()
	select {
	case rows := <-done:
		return insertForYouShelves(shelves, rows)
	case <-time.After(forYouSettingsBudget):
		log.Printf("[metadata] discovery rows still building user=%s; served without them", userID)
		return shelves
	case <-ctx.Done():
		return shelves
	}
}

func insertForYouShelves(shelves, rows []models.ShelfConfig) []models.ShelfConfig {
	if len(rows) == 0 {
		return shelves
	}
	anchor := -1
	for _, shelf := range shelves {
		if shelf.ID == "my-recommended" {
			anchor = shelf.Order
		}
	}
	if anchor < 0 {
		for _, shelf := range shelves {
			anchor = max(anchor, shelf.Order)
		}
	}
	out := make([]models.ShelfConfig, 0, len(shelves)+len(rows))
	for _, shelf := range shelves {
		if shelf.Order > anchor {
			shelf.Order += len(rows)
		}
		out = append(out, shelf)
	}
	for i, row := range rows {
		row.Order = anchor + 1 + i
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Order < out[j].Order })
	return out
}

func (h *MetadataHandler) forYouShelves(ctx context.Context, userID string) []models.ShelfConfig {
	history, err := h.HistoryService.ListWatchHistory(userID)
	if err != nil {
		return nil
	}
	progress, err := h.HistoryService.ListPlaybackProgress(userID)
	if err != nil {
		return nil
	}
	watchlist := h.listWatchlist(userID)
	now := time.Now().UTC()
	fingerprint := personalizedRecommendationsCacheKey(userID, 0, 0, history, progress) + ":" + watchlistFingerprint(watchlist) + ":" + now.Format("2006-01-02")

	h.tasteMu.Lock()
	if entry, ok := h.forYouShelvesCache[fingerprint]; ok && now.Before(entry.expiresAt) {
		h.tasteMu.Unlock()
		return entry.shelves
	}
	h.tasteMu.Unlock()

	taste := h.tasteProfileFor(ctx, userID, fingerprint, history, progress, watchlist)
	rows := buildForYouShelves(userID, taste, now, len(h.streamingListURLs()) > 0)
	if ctx.Err() != nil {
		return rows
	}
	h.tasteMu.Lock()
	if h.forYouShelvesCache == nil {
		h.forYouShelvesCache = make(map[string]forYouShelvesCacheEntry)
	}
	for key, entry := range h.forYouShelvesCache {
		if now.After(entry.expiresAt) {
			delete(h.forYouShelvesCache, key)
		}
	}
	h.forYouShelvesCache[fingerprint] = forYouShelvesCacheEntry{shelves: rows, expiresAt: now.Add(forYouShelvesCacheTTL)}
	h.tasteMu.Unlock()
	return rows
}

// buildForYouShelves picks the rows. Choices rotate daily (stable within a
// day) so Home changes without reshuffling on every launch.
func buildForYouShelves(userID string, taste *tasteProfile, now time.Time, streaming bool) []models.ShelfConfig {
	if taste == nil {
		return nil
	}
	day := now.Format("2006-01-02")
	pick := func(salt string, n int) int {
		if n <= 1 {
			return 0
		}
		return int(stableUnitFloat(userID+"|"+day+"|"+salt) * float64(n))
	}

	var because []models.ShelfConfig
	cutoff := now.AddDate(0, 0, -forYouBecauseWindowDays)
	var recent []tasteEntry
	for _, entry := range taste.Entries {
		if entry.Weight > 0 && (entry.Source == "watched" || entry.Source == "progress") &&
			entry.Activity.After(cutoff) && strings.TrimSpace(entry.Title) != "" {
			recent = append(recent, entry)
		}
	}
	sort.SliceStable(recent, func(i, j int) bool {
		score := func(e tasteEntry) float64 {
			return personalizedRecencyScore(e.Activity, cutoff, now)*0.6 + stableUnitFloat(userID+"|"+day+"|"+e.Key)*0.4
		}
		return score(recent[i]) > score(recent[j])
	})
	for _, entry := range recent[:min(len(recent), forYouBecauseRows)] {
		because = append(because, forYouShelf(
			"byw-"+strconv.Itoa(len(because)+1),
			"Because You Watched "+entry.Title,
			"byw:"+entry.MediaType+":"+strconv.FormatInt(entry.TMDBID, 10),
			tmdbMediaTypeFor(entry.MediaType),
		))
	}

	var extra []models.ShelfConfig
	for _, mediaType := range []string{"movie", "series"} {
		genres := taste.topGenres(mediaType, 3)
		if len(genres) == 0 {
			continue
		}
		key := genres[pick("gems-"+mediaType, len(genres))]
		genreID := strings.TrimPrefix(key, mediaType+":")
		noun := "Movies"
		if mediaType == "series" {
			noun = "Shows"
		}
		extra = append(extra, forYouShelf(
			"gems-"+mediaType,
			"Hidden Gems: "+taste.GenreNames[key]+" "+noun,
			"gems:"+mediaType+":"+genreID,
			tmdbMediaTypeFor(mediaType),
		))
	}
	if directors := taste.topPeople(true, 3); len(directors) > 0 {
		person := directors[pick("director", len(directors))]
		extra = append(extra, forYouShelf("director", "More from "+person.Name, "director:"+strconv.FormatInt(person.ID, 10), "all"))
	}
	if actors := taste.topPeople(false, 3); len(actors) > 0 {
		person := actors[pick("actor", len(actors))]
		extra = append(extra, forYouShelf("actor", "More with "+person.Name, "cast:"+strconv.FormatInt(person.ID, 10), "all"))
	}

	if streaming {
		extra = append(extra, forYouShelf("streaming", "Popular on Streaming", forYouStreamingSourceID, "all"))
	}
	sort.SliceStable(extra, func(i, j int) bool {
		return stableUnitFloat(userID+"|"+day+"|"+extra[i].ID) > stableUnitFloat(userID+"|"+day+"|"+extra[j].ID)
	})
	extra = extra[:min(len(extra), forYouTasteRows)]

	// Interleave so Home alternates "because" rows with taste rows.
	rows := make([]models.ShelfConfig, 0, len(because)+len(extra))
	for i := 0; i < max(len(because), len(extra)); i++ {
		if i < len(because) {
			rows = append(rows, because[i])
		}
		if i < len(extra) {
			rows = append(rows, extra[i])
		}
	}
	return rows
}

func forYouShelf(suffix, name, sourceID, mediaType string) models.ShelfConfig {
	return models.ShelfConfig{
		ID:             ForYouShelfIDPrefix + suffix,
		Name:           name,
		Enabled:        true,
		Type:           "tmdb",
		TMDBSourceType: forYouSourceType,
		TMDBSourceID:   sourceID,
		TMDBMediaType:  mediaType,
	}
}

func tmdbMediaTypeFor(mediaType string) string {
	if mediaType == "movie" {
		return "movie"
	}
	return "tv"
}
