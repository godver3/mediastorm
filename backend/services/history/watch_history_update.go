package history

import (
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// UpdateWatchHistory updates or creates a watch history item.
func (s *Service) UpdateWatchHistory(userID string, update models.WatchHistoryUpdate) (models.WatchHistoryItem, error) {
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
	if !exists {
		item = models.WatchHistoryItem{
			ID:        key,
			MediaType: strings.ToLower(update.MediaType),
			ItemID:    normalizedItemID,
			Watched:   false,
		}
	}
	// Keep the row coherent with the key it is stored under: a stale ID/ItemID
	// from a previous key scheme makes the row unfindable via its own reported
	// ID (GET 404s, DELETE silently no-ops) and desyncs the DB row from memory.
	item.ID = key
	item.ItemID = normalizedItemID
	item.MediaType = strings.ToLower(update.MediaType)

	progressCleared := false
	wasAlreadyWatched := item.Watched

	// Update fields
	if update.Name != "" {
		item.Name = update.Name
	}
	if update.Year > 0 {
		item.Year = update.Year
	}
	if rewatchedByPlayback(wasAlreadyWatched, update) {
		// A rewatch played to the end: its playback time is new viewing, on top
		// of what earlier watches recorded, not a replacement for it.
		item.WatchedSeconds += update.WatchedSeconds
	} else if update.WatchedSeconds > item.WatchedSeconds {
		item.WatchedSeconds = update.WatchedSeconds
	}
	if update.Watched != nil {
		stateUpdatedAt := now
		if !update.WatchedAt.IsZero() {
			stateUpdatedAt = update.WatchedAt.UTC()
		}
		item.Watched = *update.Watched
		if *update.Watched {
			// Only set WatchedAt on the unwatched→watched transition, or when
			// an explicit timestamp is provided (e.g. Trakt import).
			// Repeated progress updates for an already-watched item must NOT
			// bump the timestamp forward, as that desynchronises the local
			// WatchedAt from the Trakt scrobble time and causes the periodic
			// Trakt sync to re-export the item as a duplicate.
			if !update.WatchedAt.IsZero() {
				item.WatchedAt = update.WatchedAt.UTC()
			} else if !wasAlreadyWatched {
				item.WatchedAt = now
			}
			item.Source = models.MergeWatchSource(wasAlreadyWatched, item.Source, watchSourceOrMarked(update.Source))
		}
		item.UpdatedAt = stateUpdatedAt
		if *update.Watched {
			keepPlayedSeconds(&item, s.playbackWatchedSecondsLocked(userID, update))
		}
		// Clear playback progress when watched status changes (both marking as watched and unwatched)
		progressCleared = s.clearPlaybackProgressEntryLocked(userID, update.MediaType, update.ItemID)
		// For episodes/movies, also clear any matching progress stored under a different ID format.
		if update.MediaType == "episode" && update.SeasonNumber > 0 && update.EpisodeNumber > 0 {
			if s.clearProgressByExternalIDMatchLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber, update.ExternalIDs) {
				progressCleared = true
			}
		} else if update.MediaType == "movie" {
			if s.clearMovieProgressByExternalIDMatchLocked(userID, update.ExternalIDs) {
				progressCleared = true
			}
		}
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
	syncEquivalentEpisodeWatchHistoryLocked(perUser, key, item)

	// If marking an episode as watched, also clear progress for earlier episodes
	if update.Watched != nil && *update.Watched && update.MediaType == "episode" && update.SeriesID != "" && update.SeasonNumber > 0 && update.EpisodeNumber > 0 {
		if s.clearEarlierEpisodesProgressLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber) {
			progressCleared = true
		}
		// Also clear progress by external ID matching (handles cross-ID-format mismatches,
		// e.g. Trakt using tvdb:series:X while player uses tmdb:tv:Y for the same show)
		if s.clearProgressByExternalIDMatchLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber, update.ExternalIDs) {
			progressCleared = true
		}
	}

	if err := s.saveWatchHistoryLocked(); err != nil {
		return models.WatchHistoryItem{}, err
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

	// Only scrobble if the watched state actually changed from unwatched to watched.
	// This prevents duplicate Trakt history entries when an already-watched item
	// is updated again (e.g. metadata refresh, redundant API calls).
	if update.Watched != nil && *update.Watched && !wasAlreadyWatched {
		s.doScrobble(scrobbler, userID, item)
		s.emitWatchEvent(userID, watchEventFromItem(WatchEventWatched, item))
	} else if update.Watched != nil && !*update.Watched && wasAlreadyWatched {
		s.doUnscrobble(scrobbler, userID, item)
	}

	return item, nil
}

// IsWatched checks if an item is marked as watched.
func (s *Service) IsWatched(userID, mediaType, itemID string) (bool, error) {
	item, err := s.GetWatchHistoryItem(userID, mediaType, itemID)
	if err != nil {
		return false, err
	}
	if item == nil {
		return false, nil
	}
	return item.Watched, nil
}

// DeleteWatchHistoryItem removes a watch-history row, matching equivalent
// provider aliases for the supplied identifier.
func (s *Service) DeleteWatchHistoryItem(userID, mediaType, itemID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpWatchStateRevisionLocked(userID)

	perUser, ok := s.watchHistory[userID]
	if !ok {
		return nil
	}

	identity := mediaidentity.Resolve(mediaidentity.Input{MediaType: mediaType, ID: itemID})
	removed := false
	for _, key := range identity.CandidateKeys {
		if _, exists := perUser[key]; exists {
			delete(perUser, key)
			removed = true
		}
	}
	for key, item := range perUser {
		if !watchHistoryItemMatchesIdentity(item, identity) {
			continue
		}
		delete(perUser, key)
		removed = true
	}
	if !removed {
		return nil
	}

	if err := s.saveWatchHistoryLocked(); err != nil {
		return err
	}
	s.invalidateContinueWatchingLocked(userID)
	return nil
}

// ClearWatchHistory removes watch history for every profile and returns the
// number of entries removed. The in-memory state is restored if persistence
// fails so callers never observe a partially applied clear.
func (s *Service) ClearWatchHistory() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpAllWatchStateRevisionsLocked()

	count := 0
	for _, perUser := range s.watchHistory {
		count += len(perUser)
	}
	previous := s.watchHistory
	s.watchHistory = make(map[string]map[string]models.WatchHistoryItem)
	if err := s.saveWatchHistoryLocked(); err != nil {
		s.watchHistory = previous
		return 0, err
	}
	s.continueWatchingCache = make(map[string]*cachedContinueWatching)
	return count, nil
}

// BulkUpdateWatchHistory marks multiple episodes as watched/unwatched in a single operation.
func (s *Service) BulkUpdateWatchHistory(userID string, updates []models.WatchHistoryUpdate) ([]models.WatchHistoryItem, error) {
	return s.BulkUpdateScopedWatchHistory(userID, updates, "")
}

// BulkUpdateScopedWatchHistory carries explicit whole-show/season intent for
// providers whose bulk APIs cannot accept an arbitrary episode selection.
func (s *Service) BulkUpdateScopedWatchHistory(userID string, updates []models.WatchHistoryUpdate, scope string) ([]models.WatchHistoryItem, error) {
	if err := validateBulkScope(updates, scope); err != nil {
		return nil, err
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpWatchStateRevisionLocked(userID)

	perUser := s.ensureWatchHistoryUserLocked(userID)
	results := make([]models.WatchHistoryItem, 0, len(updates))
	wasAlreadyWatched := make([]bool, 0, len(updates))
	now := time.Now().UTC()
	progressCleared := false

	for _, update := range updates {
		update = normalizeWatchHistoryUpdate(update)
		if !isAddressableEpisodeUpdate(update.MediaType, update.ItemID, update.EpisodeNumber, update.ExternalIDs) {
			return nil, ErrEpisodeNotAddressable
		}
		// Normalize itemID to lowercase for consistent key matching
		identity := watchHistoryUpdateIdentity(update)
		item, exists := takeWatchHistoryItemLocked(perUser, identity)
		key, normalizedItemID := canonicalWatchHistorySurvivor(item, exists, identity, &update)

		if !exists {
			item = models.WatchHistoryItem{
				ID:        key,
				MediaType: strings.ToLower(update.MediaType),
				ItemID:    normalizedItemID,
				Watched:   false,
			}
		}
		// Keep the row coherent with the key it is stored under (see UpdateWatchHistory).
		item.ID = key
		item.ItemID = normalizedItemID
		item.MediaType = strings.ToLower(update.MediaType)

		wasAlreadyWatched = append(wasAlreadyWatched, item.Watched)

		// Update fields
		if update.Name != "" {
			item.Name = update.Name
		}
		if update.Year > 0 {
			item.Year = update.Year
		}
		if update.WatchedSeconds > item.WatchedSeconds {
			item.WatchedSeconds = update.WatchedSeconds
		}
		if update.Watched != nil {
			stateUpdatedAt := now
			if !update.WatchedAt.IsZero() {
				stateUpdatedAt = update.WatchedAt.UTC()
			}
			wasWatched := item.Watched
			item.Watched = *update.Watched
			if *update.Watched {
				// Use provided timestamp if set, otherwise use now
				if !update.WatchedAt.IsZero() {
					item.WatchedAt = update.WatchedAt.UTC()
				} else {
					item.WatchedAt = now
				}
				item.Source = models.MergeWatchSource(wasWatched, item.Source, watchSourceOrMarked(update.Source))
			}
			item.UpdatedAt = stateUpdatedAt
			if *update.Watched {
				keepPlayedSeconds(&item, s.playbackWatchedSecondsLocked(userID, update))
			}
			// Clear playback progress when watched status changes (both marking as watched and unwatched)
			if s.clearPlaybackProgressEntryLocked(userID, update.MediaType, update.ItemID) {
				progressCleared = true
			}
			// For episodes/movies, also clear any matching progress stored under a different ID format.
			if update.MediaType == "episode" && update.SeasonNumber > 0 && update.EpisodeNumber > 0 {
				if s.clearProgressByExternalIDMatchLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber, update.ExternalIDs) {
					progressCleared = true
				}
			} else if update.MediaType == "movie" {
				if s.clearMovieProgressByExternalIDMatchLocked(userID, update.ExternalIDs) {
					progressCleared = true
				}
			}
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
		syncEquivalentEpisodeWatchHistoryLocked(perUser, key, item)

		// If marking an episode as watched, also clear progress for earlier episodes
		if update.Watched != nil && *update.Watched && update.MediaType == "episode" && update.SeriesID != "" && update.SeasonNumber > 0 && update.EpisodeNumber > 0 {
			if s.clearEarlierEpisodesProgressLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber) {
				progressCleared = true
			}
			// Also clear progress by external ID matching (handles cross-ID-format mismatches)
			if s.clearProgressByExternalIDMatchLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber, update.ExternalIDs) {
				progressCleared = true
			}
		}

		results = append(results, item)
	}

	if err := s.saveWatchHistoryLocked(); err != nil {
		return nil, err
	}

	if progressCleared {
		if err := s.savePlaybackProgressLocked(); err != nil {
			return nil, err
		}
	}

	// Invalidate continue watching cache for this user
	s.invalidateContinueWatchingLocked(userID)

	// Get scrobbler reference while holding lock (safe since we have write lock)
	scrobbler := s.traktScrobbler

	// Only scrobble items whose watched state actually changed from unwatched to watched.
	// This prevents duplicate Trakt history entries on redundant bulk updates.
	changed := make([]models.WatchHistoryItem, 0, len(results))
	initial := make(map[string]bool)
	final := make(map[string]models.WatchHistoryItem)
	var order []string
	for i, update := range updates {
		if update.Watched == nil {
			continue
		}
		item := results[i]
		if _, seen := initial[item.ID]; !seen {
			initial[item.ID] = wasAlreadyWatched[i]
			order = append(order, item.ID)
		}
		final[item.ID] = item
	}
	for _, id := range order {
		if item := final[id]; item.Watched != initial[id] {
			changed = append(changed, item)
		}
	}
	s.doBulkScrobble(scrobbler, userID, changed, scope)
	for _, item := range changed {
		if item.Watched {
			s.emitWatchEvent(userID, watchEventFromItem(WatchEventWatched, item))
		}
	}

	return results, nil
}
