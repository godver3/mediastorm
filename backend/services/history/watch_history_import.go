package history

import (
	"log"
	"strings"
	"time"

	"novastream/models"
)

// ImportWatchHistory writes items to watch history without scrobbling back to Trakt.
// This is used by the scheduled Trakt history sync to avoid creating duplicates.
// "Most recent wins" — won't overwrite a local item that has a newer WatchedAt.
// Returns the count of items that were actually newly recorded.
func (s *Service) ImportWatchHistory(userID string, updates []models.WatchHistoryUpdate) (int, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpWatchStateRevisionLocked(userID)

	perUser := s.ensureWatchHistoryUserLocked(userID)
	now := time.Now().UTC()
	progressCleared := false
	imported := 0
	identityEnriched := false
	identityEnrichedItems := 0
	skippedUnaddressable, skippedLocalNewer, skippedManualUnwatch, skippedInProgress := 0, 0, 0, 0

	// Build cross-provider dedup index: "s01e01:imdb:tt123" → existing watch key
	// This lets us find existing entries for the same episode imported under a different ID format.
	type episodeIndex struct {
		watchKey string
		stateAt  time.Time
		watched  bool
	}
	crossProviderIndex := make(map[string]episodeIndex)
	episodeScopedIDIndex := make(map[string]episodeIndex)
	putEpisodeIndex := func(index map[string]episodeIndex, indexKey, watchKey string, item models.WatchHistoryItem) {
		next := episodeIndex{
			watchKey: watchKey,
			stateAt:  watchHistoryImportStateTime(item),
			watched:  item.Watched,
		}
		current, ok := index[indexKey]
		if !ok ||
			next.stateAt.After(current.stateAt) ||
			(next.stateAt.Equal(current.stateAt) && current.watched && !next.watched) ||
			(next.stateAt.Equal(current.stateAt) && current.watched == next.watched && next.watchKey < current.watchKey) {
			index[indexKey] = next
		}
	}
	removeEpisodeIndexes := func(item models.WatchHistoryItem) {
		if item.MediaType != "episode" || item.SeasonNumber == 0 || item.EpisodeNumber == 0 {
			return
		}
		epKey := episodeKey(item.SeasonNumber, item.EpisodeNumber)
		for oldIDType, oldIDValue := range canonicalSeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs) {
			if oldIDValue == "" {
				continue
			}
			delete(crossProviderIndex, epKey+":"+oldIDType+":"+oldIDValue)
		}
		for _, oldIndexKey := range episodeScopedIndexKeys(item.ExternalIDs) {
			delete(episodeScopedIDIndex, oldIndexKey)
		}
	}
	putItemEpisodeIndexes := func(key string, item models.WatchHistoryItem) {
		if item.MediaType != "episode" || item.SeasonNumber == 0 || item.EpisodeNumber == 0 {
			return
		}
		epKey := episodeKey(item.SeasonNumber, item.EpisodeNumber)
		for idType, idValue := range canonicalSeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs) {
			if idValue == "" {
				continue
			}
			putEpisodeIndex(crossProviderIndex, epKey+":"+idType+":"+idValue, key, item)
		}
		for _, indexKey := range episodeScopedIndexKeys(item.ExternalIDs) {
			putEpisodeIndex(episodeScopedIDIndex, indexKey, key, item)
		}
	}
	for key, item := range perUser {
		putItemEpisodeIndexes(key, item)
	}

	for _, update := range updates {
		update = normalizeWatchHistoryUpdate(update)
		if !isAddressableEpisodeUpdate(update.MediaType, update.ItemID, update.EpisodeNumber, update.ExternalIDs) {
			skippedUnaddressable++
			log.Printf("[history] import: SKIP (unaddressable episode) %q itemID=%q seriesID=%q", update.Name, update.ItemID, update.SeriesID)
			continue
		}
		identity := watchHistoryUpdateIdentity(update)
		normalizedItemID := identity.ID
		key := identity.Key
		matchedKey, existing, exists := bestWatchHistoryImportMatchLocked(perUser, identity)

		// crossProviderRekeyed is set when dedup finds the item under a different key and
		// deletes the old entry. In that case the SKIP path must re-save under the new key
		// to prevent the item from disappearing and triggering a re-scrobble loop.
		crossProviderRekeyed := false
		dedupedEquivalent := exists && matchedKey != key
		if exists && matchedKey != key {
			if preferProgressID(existing.ItemID, normalizedItemID) {
				key = matchedKey
				normalizedItemID = existing.ItemID
				log.Printf("[history] import: DEDUP identity %s %q (attaching to canonical key %s)",
					update.MediaType, update.Name, key)
			} else {
				crossProviderRekeyed = true
				delete(perUser, matchedKey)
				removeEpisodeIndexes(existing)
				log.Printf("[history] import: DEDUP identity %s %q (old key %s -> new key %s)",
					update.MediaType, update.Name, matchedKey, key)
			}
		}
		persistDedupedSkip := func() {
			if !exists {
				return
			}
			if crossProviderRekeyed {
				existing.ID = key
				existing.ItemID = normalizedItemID
				existing.MediaType = strings.ToLower(update.MediaType)
				if update.Name != "" {
					existing.Name = update.Name
				}
				if update.Year > 0 {
					existing.Year = update.Year
				}
				if update.SeasonNumber > 0 {
					existing.SeasonNumber = update.SeasonNumber
				}
				if update.EpisodeNumber > 0 {
					existing.EpisodeNumber = update.EpisodeNumber
				}
				if update.SeriesID != "" {
					existing.SeriesID = update.SeriesID
				}
				if update.SeriesName != "" {
					existing.SeriesName = update.SeriesName
				}
			}
			// An older watch event can still supply aliases needed by another
			// catalog's watched badges. Preserve local state and existing IDs.
			aliasesAdded := false
			for k, v := range update.ExternalIDs {
				if v != "" && existing.ExternalIDs[k] == "" {
					if existing.ExternalIDs == nil {
						existing.ExternalIDs = make(map[string]string)
					}
					existing.ExternalIDs[k] = v
					identityEnriched = true
					aliasesAdded = true
				}
			}
			if !crossProviderRekeyed && !dedupedEquivalent && !aliasesAdded {
				return
			}
			if aliasesAdded {
				identityEnrichedItems++
			}
			perUser[key] = existing
			syncEquivalentEpisodeWatchHistoryLocked(perUser, key, existing)
			putItemEpisodeIndexes(key, existing)
			if crossProviderRekeyed {
				imported++
			}
		}

		// Cross-provider dedup: if no direct match, look for an existing entry
		// with matching external IDs and same season/episode numbers.
		if !exists && update.SeasonNumber > 0 && update.EpisodeNumber > 0 && len(update.ExternalIDs) > 0 {
			epKey := episodeKey(update.SeasonNumber, update.EpisodeNumber)
			for idType, idValue := range canonicalSeriesExternalIDs(update.SeriesID, update.ItemID, update.ExternalIDs) {
				if idValue == "" {
					continue
				}
				indexKey := epKey + ":" + idType + ":" + idValue
				if idx, found := crossProviderIndex[indexKey]; found && idx.watchKey != key {
					// Found a match under a different key — merge into existing entry.
					existingItem, ok := perUser[idx.watchKey]
					if !ok {
						continue
					}
					existing = existingItem
					exists = true
					dedupedEquivalent = true
					if preferProgressID(existing.ItemID, normalizedItemID) {
						// Existing entry's key is the canonical (TMDB-preferred)
						// survivor; attach to it instead of re-keying to the
						// incoming scheme. Its index entries stay valid.
						key = idx.watchKey
						normalizedItemID = existing.ItemID
						crossProviderRekeyed = false
						log.Printf("[history] import: DEDUP cross-provider %s %q (attaching to canonical key %s)",
							update.MediaType, update.Name, key)
					} else {
						// Incoming key is canonical; drop the old row and re-key
						// onto the incoming key below.
						crossProviderRekeyed = true
						delete(perUser, idx.watchKey)
						removeEpisodeIndexes(existing)
						log.Printf("[history] import: DEDUP cross-provider %s %q (old key %s -> new key %s)",
							update.MediaType, update.Name, idx.watchKey, key)
					}
					break
				}
			}
		}

		// Absolute-numbered anime imports can refer to the same episode using
		// SxxE<absolute> while local history uses the aired-order SxxEyy. If an
		// episode-scoped provider ID matches an existing local item, preserve the
		// local canonical season/episode/key instead of re-keying to the absolute
		// Trakt number.
		if !exists && update.MediaType == "episode" && len(update.ExternalIDs) > 0 {
			for _, indexKey := range episodeScopedIndexKeys(update.ExternalIDs) {
				if idx, found := episodeScopedIDIndex[indexKey]; found && idx.watchKey != key {
					existingItem, ok := perUser[idx.watchKey]
					if !ok {
						continue
					}
					existing = existingItem
					exists = true
					dedupedEquivalent = true
					crossProviderRekeyed = false
					normalizedItemID = existing.ItemID
					key = idx.watchKey
					update.SeasonNumber = existing.SeasonNumber
					update.EpisodeNumber = existing.EpisodeNumber
					if update.SeriesID == "" {
						update.SeriesID = existing.SeriesID
					}
					log.Printf("[history] import: DEDUP episode-scoped ID %s %q (preserving canonical key %s)",
						update.MediaType, update.Name, key)
					break
				}
			}
		}

		// For movies: cross-provider dedup by external ID matching
		if !exists && update.MediaType == "movie" && len(update.ExternalIDs) > 0 {
			for existingKey, existingItem := range perUser {
				if existingItem.MediaType != "movie" || existingKey == key {
					continue
				}
				if hasMatchingExternalID(update.ExternalIDs, existingItem.ExternalIDs) {
					existing = existingItem
					exists = true
					dedupedEquivalent = true
					if preferProgressID(existingItem.ItemID, normalizedItemID) {
						// Existing key is the canonical (TMDB-preferred) survivor.
						key = existingKey
						normalizedItemID = existingItem.ItemID
						crossProviderRekeyed = false
						log.Printf("[history] import: DEDUP cross-provider movie %q (attaching to canonical key %s)",
							update.Name, key)
					} else {
						crossProviderRekeyed = true
						delete(perUser, existingKey)
						log.Printf("[history] import: DEDUP cross-provider movie %q (old key %s -> new key %s)",
							update.Name, existingKey, key)
					}
					break
				}
			}
		}

		if exists && update.WatchedAtUnknown {
			if existing.Watched {
				skippedLocalNewer++
			} else {
				skippedManualUnwatch++
			}
			log.Printf("[history] import: SKIP (no play date, local state kept) %s %q itemID=%q watched=%t",
				update.MediaType, update.Name, normalizedItemID, existing.Watched)
			persistDedupedSkip()
			continue
		}

		// "Most recent wins" for watched items.
		// Also preserve a manual local unwatch when the imported event is not newer
		// than the last known watched timestamp on the local item.
		if exists && existing.Watched {
			incomingStateTime := update.WatchedAt
			if incomingStateTime.IsZero() {
				incomingStateTime = now
			}
			if !existing.UpdatedAt.IsZero() && (existing.UpdatedAt.After(incomingStateTime) || existing.UpdatedAt.Equal(incomingStateTime)) {
				skippedLocalNewer++
				// Already recorded, but still clean up any stale playback progress
				// that may exist under a different ID format.
				if update.MediaType == "episode" && update.SeriesID != "" && update.SeasonNumber > 0 && update.EpisodeNumber > 0 {
					if s.clearEarlierEpisodesProgressLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber) {
						progressCleared = true
					}
				}
				log.Printf("[history] import: SKIP (local newer) %s %q itemID=%q watchedAt=%s importedWatchedAt=%s",
					update.MediaType, update.Name, normalizedItemID, existing.UpdatedAt.Format(time.RFC3339), incomingStateTime.Format(time.RFC3339))
				// If cross-provider dedup deleted the old key, re-save under the new canonical
				// key so the item isn't lost, which would cause a re-scrobble loop.
				persistDedupedSkip()
				continue
			}
			log.Printf("[history] import: UPDATE (external newer) %s %q itemID=%q localWatchedAt=%s -> importedWatchedAt=%s seriesID=%s",
				update.MediaType, update.Name, normalizedItemID, existing.UpdatedAt.Format(time.RFC3339), incomingStateTime.Format(time.RFC3339), update.SeriesID)
		} else if exists && !existing.Watched {
			incomingStateTime := update.WatchedAt
			if incomingStateTime.IsZero() {
				incomingStateTime = now
			}
			if !existing.UpdatedAt.IsZero() && (existing.UpdatedAt.After(incomingStateTime) || existing.UpdatedAt.Equal(incomingStateTime)) {
				skippedManualUnwatch++
				log.Printf("[history] import: SKIP (manual unwatch newer/equal) %s %q localWatchedAt=%s importedWatchedAt=%s seriesID=%s",
					update.MediaType, update.Name, existing.UpdatedAt.Format(time.RFC3339), incomingStateTime.Format(time.RFC3339), update.SeriesID)
				// If cross-provider dedup deleted the old key, re-save under the new canonical key.
				persistDedupedSkip()
				continue
			}
			log.Printf("[history] import: RESTORE (external newer than manual unwatch baseline) %s %q localWatchedAt=%s -> importedWatchedAt=%s seriesID=%s",
				update.MediaType, update.Name, existing.UpdatedAt.Format(time.RFC3339), incomingStateTime.Format(time.RFC3339), update.SeriesID)
		} else if !exists {
			log.Printf("[history] import: NEW %s %q itemID=%q watchedAt=%s seriesID=%s",
				update.MediaType, update.Name, normalizedItemID, update.WatchedAt.Format(time.RFC3339), update.SeriesID)
		}

		if update.Watched != nil && *update.Watched && s.hasConflictingInProgressPlaybackLocked(userID, update) {
			skippedInProgress++
			log.Printf("[history] import: SKIP (preserve local in-progress) %s %q watchedAt=%s seriesID=%s",
				update.MediaType, update.Name, update.WatchedAt.Format(time.RFC3339), update.SeriesID)
			persistDedupedSkip()
			continue
		}

		item := existing
		if !exists {
			item = models.WatchHistoryItem{
				ID:        key,
				MediaType: strings.ToLower(update.MediaType),
				ItemID:    normalizedItemID,
				Watched:   false,
			}
		}
		item.ID = key
		item.MediaType = strings.ToLower(update.MediaType)
		item.ItemID = normalizedItemID

		// Update fields
		if update.Name != "" {
			item.Name = update.Name
		}
		if update.Year > 0 {
			item.Year = update.Year
		}
		if update.Watched != nil {
			stateUpdatedAt := now
			if !update.WatchedAt.IsZero() {
				stateUpdatedAt = update.WatchedAt.UTC()
			}
			wasWatched := item.Watched
			item.Watched = *update.Watched
			if *update.Watched {
				if !update.WatchedAt.IsZero() {
					item.WatchedAt = update.WatchedAt.UTC()
				} else {
					item.WatchedAt = now
				}
				source := update.Source
				if source == "" {
					source = models.WatchSourceImported
				}
				item.Source = models.MergeWatchSource(wasWatched, item.Source, source)
			}
			item.UpdatedAt = stateUpdatedAt
			if s.clearPlaybackProgressEntryLocked(userID, update.MediaType, update.ItemID) {
				progressCleared = true
			}
			if update.MediaType == "movie" {
				if s.clearMovieProgressByExternalIDMatchLocked(userID, update.ExternalIDs) {
					progressCleared = true
				}
			}
		}
		if update.ExternalIDs != nil {
			// Merge external IDs so cross-provider dedup preserves IDs from both sources
			if item.ExternalIDs == nil {
				item.ExternalIDs = make(map[string]string)
			}
			for k, v := range update.ExternalIDs {
				if v != "" {
					item.ExternalIDs[k] = v
				}
			}
		}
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

		// Update cross-provider index so subsequent items in this batch can find this entry
		putItemEpisodeIndexes(key, item)

		if update.Watched != nil && *update.Watched && update.MediaType == "episode" && update.SeriesID != "" && update.SeasonNumber > 0 && update.EpisodeNumber > 0 {
			if s.clearEarlierEpisodesProgressLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber) {
				progressCleared = true
			}
			// Also clear progress by external ID matching (handles cross-ID-format mismatches)
			if s.clearProgressByExternalIDMatchLocked(userID, update.SeriesID, update.SeasonNumber, update.EpisodeNumber, update.ExternalIDs) {
				progressCleared = true
			}
		}

		imported++
	}

	if imported > 0 || identityEnriched {
		if err := s.saveWatchHistoryLocked(); err != nil {
			return 0, err
		}
	}

	if progressCleared {
		if err := s.savePlaybackProgressLocked(); err != nil {
			return 0, err
		}
	}

	// Invalidate continue watching cache for this user
	s.invalidateContinueWatchingLocked(userID)

	// NOTE: No scrobbling — this method is specifically for importing from external sources
	log.Printf("[history] import summary profile=%q received=%d recordedChanges=%d identityEnriched=%d skippedLocalNewer=%d skippedManualUnwatch=%d skippedInProgress=%d skippedUnaddressable=%d",
		userID, len(updates), imported, identityEnrichedItems, skippedLocalNewer, skippedManualUnwatch, skippedInProgress, skippedUnaddressable)

	return imported, nil
}
