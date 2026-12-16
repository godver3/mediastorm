package history

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// ListWatchHistoryPaginated returns paginated watched items for a user.
// Supports optional filtering by media type ("movie", "episode", or "" for all).
// ListWatchHistoryPaginated pages a user's watch history. With realOnly it
// leaves out items that were only marked watched (see IsRealWatch).
func (s *Service) ListWatchHistoryPaginated(userID string, page, pageSize int, mediaTypeFilter string, realOnly bool) (*WatchHistoryPage, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	// Default/validate pagination params
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 500 {
		pageSize = 500
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	// Collect and filter items
	items := make([]models.WatchHistoryItem, 0)
	if perUser, ok := s.watchHistory[userID]; ok {
		for _, item := range perUser {
			// Apply media type filter if specified
			if mediaTypeFilter != "" && item.MediaType != mediaTypeFilter {
				continue
			}
			items = append(items, item)
		}
	}

	// Collapse the same watch recorded under multiple identifier forms (absolute
	// vs seasonal episode numbering, tmdb- vs tvdb-form IDs) so it appears once.
	items = DedupeWatchHistory(items)
	if realOnly {
		items = FilterRealWatches(items)
	}

	// Sort by most recently watched
	sort.Slice(items, func(i, j int) bool {
		if items[i].WatchedAt.Equal(items[j].WatchedAt) {
			return items[i].ID < items[j].ID
		}
		return items[i].WatchedAt.After(items[j].WatchedAt)
	})

	total := len(items)
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages < 1 {
		totalPages = 1
	}

	// Calculate slice bounds
	start := (page - 1) * pageSize
	end := start + pageSize

	if start >= total {
		// Page is beyond available data
		return &WatchHistoryPage{
			Items:      []models.WatchHistoryItem{},
			Total:      total,
			Page:       page,
			PageSize:   pageSize,
			TotalPages: totalPages,
		}, nil
	}

	if end > total {
		end = total
	}

	return &WatchHistoryPage{
		Items:      items[start:end],
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	}, nil
}

// watchHistoryDedupKey identifies a watch independent of the identifier form it
// was recorded under. The same episode can be stored under both absolute and
// seasonal episode numbering (e.g. S23E1167 and S23E12) and under tmdb- vs
// tvdb-form IDs; keying on the human identity (series + season + episode name,
// or title + year) lets those collapse to a single entry.
func watchHistoryDedupKey(item models.WatchHistoryItem) string {
	if strings.EqualFold(strings.TrimSpace(item.MediaType), "episode") {
		series := strings.ToLower(strings.TrimSpace(item.SeriesName))
		episode := strings.ToLower(strings.TrimSpace(item.Name))
		if series != "" && episode != "" {
			return "ep|" + series + "|s" + strconv.Itoa(item.SeasonNumber) + "|" + episode
		}
		// No episode name to bridge numbering forms on — fall back to the stored
		// numbering, which still keeps genuinely distinct episodes apart.
		if series != "" {
			return "ep|" + series + "|s" + strconv.Itoa(item.SeasonNumber) + "|e" + strconv.Itoa(item.EpisodeNumber)
		}
	}
	title := strings.ToLower(strings.TrimSpace(item.Name))
	if title == "" {
		title = strings.ToLower(strings.TrimSpace(item.SeriesName))
	}
	return strings.ToLower(strings.TrimSpace(item.MediaType)) + "|" + title + "|y" + strconv.Itoa(item.Year)
}

// watchHistoryPreferred reports whether candidate should replace current as the
// representative of a dedup group. The seasonal episode form (the smaller
// episode number) is preferred over the absolute one — so S23E12 is kept and the
// duplicate S23E1167 hidden; ties fall back to the most-recently watched entry.
func watchHistoryPreferred(candidate, current models.WatchHistoryItem) bool {
	if strings.EqualFold(candidate.MediaType, "episode") && strings.EqualFold(current.MediaType, "episode") &&
		candidate.EpisodeNumber != current.EpisodeNumber {
		return candidate.EpisodeNumber < current.EpisodeNumber
	}
	return candidate.WatchedAt.After(current.WatchedAt)
}

// FilterRealWatches keeps the items that reflect a real viewing, dropping
// ones only marked watched by hand. Run it after DedupeWatchHistory, which
// carries a played source across duplicate rows.
func FilterRealWatches(items []models.WatchHistoryItem) []models.WatchHistoryItem {
	out := items[:0:0]
	for _, item := range items {
		if item.IsRealWatch() {
			out = append(out, item)
		}
	}
	return out
}

// playbackWatchedSecondsLocked returns the playback time accumulated in the
// progress entries for update's item, which marking it watched is about to
// clear. Watch history keeps that time so a mark made after real viewing
// (stopping at the credits, say) still counts as watched.
func (s *Service) playbackWatchedSecondsLocked(userID string, update models.WatchHistoryUpdate) float64 {
	perUser := s.playbackProgress[userID]
	if len(perUser) == 0 {
		return 0
	}
	identity := watchHistoryUpdateIdentity(update)
	seconds := 0.0
	for _, entry := range perUser {
		if entry.WatchedSeconds > seconds && playbackProgressMatchesIdentity(entry, identity) {
			seconds = entry.WatchedSeconds
		}
	}
	return seconds
}

// rewatchedByPlayback reports whether update marks an already-watched item
// watched again because playback crossed the threshold, carrying that
// playback's own time.
func rewatchedByPlayback(wasAlreadyWatched bool, update models.WatchHistoryUpdate) bool {
	return wasAlreadyWatched && update.Watched != nil && *update.Watched &&
		update.Source == models.WatchSourcePlayed && update.WatchedSeconds > 0
}

func keepPlayedSeconds(item *models.WatchHistoryItem, seconds float64) {
	if seconds > item.WatchedSeconds {
		item.WatchedSeconds = seconds
	}
}

// watchSourceOrMarked defaults an update's source: callers that do not say
// otherwise are clients marking an item by hand.
func watchSourceOrMarked(source string) string {
	if source == "" {
		return models.WatchSourceMarked
	}
	return source
}

// DedupeWatchHistory collapses entries that represent the same watch recorded
// under multiple identifier forms (absolute vs seasonal episode numbering,
// tmdb- vs tvdb-form IDs) into one, keeping the seasonal episode form as the
// representative. Callers pass a single user's items; first-seen order is
// preserved. See watchHistoryDedupKey / watchHistoryPreferred.
func DedupeWatchHistory(items []models.WatchHistoryItem) []models.WatchHistoryItem {
	if len(items) <= 1 {
		return items
	}
	out := make([]models.WatchHistoryItem, 0, len(items))
	index := make(map[string]int, len(items))
	for _, item := range items {
		key := watchHistoryDedupKey(item)
		if i, ok := index[key]; ok {
			// One viewing recorded under several ID forms: if any form was
			// really played, so was the survivor.
			source := ""
			if out[i].Watched {
				source = out[i].Source
			}
			if item.Watched {
				source = models.MergeWatchSource(true, source, item.Source)
			}
			if watchHistoryPreferred(item, out[i]) {
				out[i] = item
			}
			if out[i].Watched {
				out[i].Source = source
			}
			continue
		}
		index[key] = len(out)
		out = append(out, item)
	}
	return out
}

// GetWatchHistoryItem returns a specific watch history item.
func (s *Service) GetWatchHistoryItem(userID, mediaType, itemID string) (*models.WatchHistoryItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	identity := mediaidentity.Resolve(mediaidentity.Input{MediaType: mediaType, ID: itemID})
	if perUser, ok := s.watchHistory[userID]; ok {
		for _, key := range identity.CandidateKeys {
			if item, ok := perUser[key]; ok {
				return &item, nil
			}
		}
		for _, item := range perUser {
			if watchHistoryItemMatchesIdentity(item, identity) {
				return &item, nil
			}
		}
		if item, ok := perUser[identity.Key]; ok {
			return &item, nil
		}
	}

	return nil, nil
}

// IsMovieWatched reports whether a movie is marked watched, matching rows stored
// under any equivalent ID form (TMDB, IMDB, Trakt/Simkl imports) via its external IDs.
func (s *Service) IsMovieWatched(userID, itemID string, externalIDs map[string]string) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	perUser, ok := s.watchHistory[userID]
	if !ok {
		return false
	}
	identity := watchHistoryUpdateIdentity(models.WatchHistoryUpdate{MediaType: "movie", ItemID: itemID, ExternalIDs: externalIDs})
	for _, key := range identity.CandidateKeys {
		if item, ok := perUser[key]; ok {
			return item.Watched
		}
	}
	for _, item := range perUser {
		if watchHistoryItemMatchesIdentity(item, identity) {
			return item.Watched
		}
	}
	return false
}

// ToggleWatched toggles the watched status for an item (movie, series, or episode).
func (s *Service) ToggleWatched(userID string, update models.WatchHistoryUpdate) (models.WatchHistoryItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.WatchHistoryItem{}, ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpWatchStateRevisionLocked(userID)

	update = normalizeWatchHistoryUpdate(update)
	if !isAddressableEpisodeUpdate(update.MediaType, update.ItemID, update.EpisodeNumber, update.ExternalIDs) {
		return models.WatchHistoryItem{}, ErrEpisodeNotAddressable
	}
	perUser := s.ensureWatchHistoryUserLocked(userID)

	// Normalize itemID to lowercase for consistent key matching
	identity := watchHistoryUpdateIdentity(update)
	item, exists := takeWatchHistoryItemLocked(perUser, identity)
	key, normalizedItemID := canonicalWatchHistorySurvivor(item, exists, identity, &update)

	now := time.Now().UTC()
	wasAlreadyWatched := exists && item.Watched
	if !exists {
		// Create new item marked as watched
		item = models.WatchHistoryItem{
			ID:        key,
			MediaType: strings.ToLower(update.MediaType),
			ItemID:    normalizedItemID,
			Watched:   true,
			WatchedAt: now,
			UpdatedAt: now,
			Source:    models.WatchSourceMarked,
		}
	} else {
		// Toggle existing item
		item.Watched = !item.Watched
		if item.Watched {
			item.WatchedAt = now
			item.Source = models.WatchSourceMarked
			keepPlayedSeconds(&item, s.playbackWatchedSecondsLocked(userID, update))
		}
		item.UpdatedAt = now
	}
	// Keep the row coherent with the key it is stored under (see UpdateWatchHistory).
	item.ID = key
	item.ItemID = normalizedItemID
	item.MediaType = strings.ToLower(update.MediaType)

	// Update metadata if provided
	if update.Name != "" {
		item.Name = update.Name
	}
	if update.Year > 0 {
		item.Year = update.Year
	}
	mergeWatchHistoryExternalIDs(&item, update.ExternalIDs)

	// Episode-specific fields
	if update.SeasonNumber > 0 {
		item.SeasonNumber = update.SeasonNumber
	}
	if update.EpisodeNumber > 0 {
		item.EpisodeNumber = update.EpisodeNumber
	}
	if update.SeriesID != "" {
		item.SeriesID = update.SeriesID
	}
	if update.SeriesName != "" {
		item.SeriesName = update.SeriesName
	}

	perUser[key] = item

	if err := s.saveWatchHistoryLocked(); err != nil {
		return models.WatchHistoryItem{}, err
	}

	// Clear playback progress when toggling watched status (both marking as watched and unwatched)
	progressCleared := s.clearPlaybackProgressEntryLocked(userID, item.MediaType, item.ItemID)
	if item.MediaType == "movie" {
		if s.clearMovieProgressByExternalIDMatchLocked(userID, item.ExternalIDs) {
			progressCleared = true
		}
	}

	// If marking an episode as watched, also clear progress for earlier episodes
	if item.Watched && item.MediaType == "episode" && item.SeriesID != "" && item.SeasonNumber > 0 && item.EpisodeNumber > 0 {
		if s.clearEarlierEpisodesProgressLocked(userID, item.SeriesID, item.SeasonNumber, item.EpisodeNumber) {
			progressCleared = true
		}
		// Also clear progress by external ID matching (handles cross-ID-format mismatches)
		if s.clearProgressByExternalIDMatchLocked(userID, item.SeriesID, item.SeasonNumber, item.EpisodeNumber, item.ExternalIDs) {
			progressCleared = true
		}
	}

	if progressCleared {
		if err := s.savePlaybackProgressLocked(); err != nil {
			return models.WatchHistoryItem{}, err
		}
	}

	// Invalidate continue watching cache for this user
	s.invalidateContinueWatchingLocked(userID)

	// Get scrobbler reference while holding lock (safe since we have write lock)
	scrobbler := s.traktScrobbler

	// Scrobble to Trakt if now marked as watched
	// Note: doScrobble is safe to call while holding lock since it spawns goroutines
	if item.Watched {
		s.doScrobble(scrobbler, userID, item)
		s.emitWatchEvent(userID, watchEventFromItem(WatchEventWatched, item))
	} else if wasAlreadyWatched {
		s.doUnscrobble(scrobbler, userID, item)
	}

	return item, nil
}
