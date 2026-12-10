package history

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/models"
)

// UpdatePlaybackProgressContext updates playback progress and propagates caller
// cancellation through lock acquisition and PostgreSQL persistence. It
// automatically marks items as watched when they reach 90% completion.
func (s *Service) UpdatePlaybackProgressContext(ctx context.Context, userID string, update models.PlaybackProgressUpdate) (models.PlaybackProgress, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	startedAt := time.Now()
	lockWaitStartedAt := startedAt
	lockWait := time.Duration(0)
	persistDuration := time.Duration(0)
	defer func() {
		total := time.Since(startedAt)
		if total >= slowPlaybackProgressThreshold {
			log.Printf("[history] slow playback progress update user=%s mediaType=%s itemID=%s total=%s lockWait=%s persist=%s",
				userID, update.MediaType, update.ItemID, total.Round(time.Millisecond), lockWait.Round(time.Millisecond), persistDuration.Round(time.Millisecond))
		}
	}()

	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.PlaybackProgress{}, ErrUserIDRequired
	}

	if update.Duration <= 0 && update.PercentWatched <= 0 {
		return models.PlaybackProgress{}, fmt.Errorf("duration must be positive")
	}

	if update.Position < 0 {
		return models.PlaybackProgress{}, fmt.Errorf("position cannot be negative")
	}

	// Before normalisation, which rewrites a recording's item ID.
	s.notifyRecordingPlayback(userID, update)
	update = normalizePlaybackProgressUpdate(update)
	if !isAddressableEpisodeUpdate(update.MediaType, update.ItemID, update.EpisodeNumber, update.ExternalIDs) {
		return models.PlaybackProgress{}, ErrEpisodeNotAddressable
	}
	isLiveProgress := isLiveProgressUpdate(update)
	// Untagged library media (no IMDB/TMDB/TVDB) is progress-only: keep resume
	// positions but do not feed continue watching, watched history, or scrobble.
	isUntaggedProgress := !isLiveProgress && isUntaggedMediaProgressUpdate(update)
	excludeFromHistoryShelves := isLiveProgress || isUntaggedProgress
	scrobbleStartDelay := time.Duration(0)
	if !excludeFromHistoryShelves {
		scrobbleStartDelay = s.resolveRealtimeScrobbleStartDelay(userID, update)
	}

	if err := s.acquirePlaybackProgressGate(ctx); err != nil {
		lockWait = time.Since(lockWaitStartedAt)
		return models.PlaybackProgress{}, err
	}
	defer s.releasePlaybackProgressGate()
	s.mu.Lock()
	lockWait = time.Since(lockWaitStartedAt)
	defer s.mu.Unlock()
	// Bump on entry so every exit path (including early returns and persistence
	// failures after in-memory changes) invalidates derived watch state.
	s.bumpWatchStateRevisionLocked(userID)
	if err := ctx.Err(); err != nil {
		return models.PlaybackProgress{}, err
	}
	update = s.enrichPlaybackProgressFromHistoryLocked(userID, update)

	perUser := s.ensurePlaybackProgressUserLocked(userID)
	staleWatchedEpisodeUpdate := s.isWatchedEpisodeProgressUpdateLocked(userID, update)
	// Normalize itemID to lowercase for consistent key matching
	normalizedItemID := update.ItemID
	key := makeWatchKey(update.MediaType, normalizedItemID)
	_, hadExistingProgress := findMatchingPlaybackProgress(perUser, key, update)
	watchStateChanged := !hadExistingProgress

	// Calculate percent watched
	var percentWatched float64
	if update.Duration > 0 {
		percentWatched = (update.Position / update.Duration) * 100
		if percentWatched > 100 {
			percentWatched = 100
		}
	} else {
		// No real duration (e.g. Trakt import) — use the provided percentage directly.
		// Position and duration stay at 0; the frontend uses percentWatched for resume.
		percentWatched = update.PercentWatched
	}

	if !hasMeaningfulProgressValues(update.Position, percentWatched) {
		if existing, ok := findMatchingMeaningfulPlaybackProgress(perUser, key, update); ok {
			log.Printf("[history] ignored zero playback progress overwrite user=%s mediaType=%s itemID=%s existingItemID=%s existingPosition=%.3f existingPercent=%.3f",
				userID, update.MediaType, update.ItemID, existing.ItemID, existing.Position, existing.PercentWatched)
			return existing, nil
		}
	}

	// Create or update progress
	// Note: HiddenFromContinueWatching defaults to false, which clears any previous hidden state
	updatedAt := time.Now().UTC()
	if !update.Timestamp.IsZero() {
		// Preserve the original timestamp (e.g. from Trakt sync) to avoid
		// artificially bumping items in the continue-watching sort order.
		updatedAt = update.Timestamp.UTC()
	}
	progress := models.PlaybackProgress{
		ID:             key,
		MediaType:      strings.ToLower(update.MediaType),
		ItemID:         normalizedItemID,
		Position:       update.Position,
		Duration:       update.Duration,
		PercentWatched: percentWatched,
		UpdatedAt:      updatedAt,
		IsPaused:       update.IsPaused,
		IsBuffering:    update.IsBuffering,
		ExternalIDs:    update.ExternalIDs,
		SeasonNumber:   update.SeasonNumber,
		EpisodeNumber:  update.EpisodeNumber,
		SeriesID:       update.SeriesID,
		SeriesName:     update.SeriesName,
		EpisodeName:    update.EpisodeName,
		MovieName:      update.MovieName,
		Year:           update.Year,
	}

	// Collapse same-item progress stored under alternate ID schemes (split
	// series/movie IDs) onto a single deterministic key, preferring TMDB. This
	// keeps each episode/movie in a single "in progress" state regardless of
	// whether the player or a sync service wrote last. Storage only — episode
	// numbering and metadata are resolved at read time from external IDs and are
	// unaffected by which key survives.
	canonicalKey := key
	if progress.MediaType == "episode" && progress.SeasonNumber > 0 && progress.EpisodeNumber > 0 {
		var canonicalItemID, canonicalSeriesID string
		canonicalKey, canonicalItemID, canonicalSeriesID, progress.ExternalIDs =
			s.consolidateEpisodeProgressLocked(userID, perUser, key, normalizedItemID, progress.SeriesID, progress.SeasonNumber, progress.EpisodeNumber, progress.ExternalIDs)
		progress.ItemID = canonicalItemID
		if canonicalSeriesID != "" {
			progress.SeriesID = canonicalSeriesID
		}
	} else if progress.MediaType == "movie" {
		var canonicalItemID string
		canonicalKey, canonicalItemID, progress.ExternalIDs =
			s.consolidateMovieProgressLocked(userID, perUser, key, normalizedItemID, progress.ExternalIDs)
		progress.ItemID = canonicalItemID
	}
	progress.ID = canonicalKey
	if existing, ok := perUser[canonicalKey]; ok && isLiveProgress {
		progress.WatchedSeconds = accumulatedLiveWatchedSeconds(existing, progress)
	} else if isLiveProgress {
		progress.WatchedSeconds = 0
	} else if ok {
		progress.WatchedSeconds = accumulatedWatchedSeconds(existing, progress)
	} else {
		progress.WatchedSeconds = initialWatchedSeconds(progress)
	}

	// If consolidation chose an existing canonical key, drop any stale row under
	// the incoming key so a duplicate isn't left behind.
	if canonicalKey != key {
		if entry, exists := perUser[key]; exists {
			s.removePlaybackProgressEntryLocked(userID, perUser, key, entry)
			s.clearActivePlaybackProgressKeyLocked(userID, key)
		} else {
			s.clearActivePlaybackProgressKeyLocked(userID, key)
		}
	}
	perUser[canonicalKey] = progress
	if !staleWatchedEpisodeUpdate {
		if removed := clearSupersededSeriesHiddenMarkers(perUser, progress); removed > 0 {
			watchStateChanged = true
			log.Printf("[history] removed %d stale hidden marker(s) after newer playback user=%s itemID=%s", removed, userID, progress.ItemID)
		}
	}

	// Mirror the heartbeat into the active-progress map so the active-stream
	// dashboard can keep tracking position even after the row above is cleared by
	// the 90% auto-watched marking below. This is in-memory live state only.
	s.recordActiveProgressLocked(userID, progress)

	// Clear hidden flag for related series entries when new progress is logged.
	// Live TV and untagged library media do not participate in continue-watching state.
	if !excludeFromHistoryShelves && update.SeriesID != "" {
		// Extract provider/ID from the update's series ID for external ID matching
		// (e.g. "tvdb:series:73562" → provider="tvdb", numericID="73562")
		var unhideProvider, unhideNumericID string
		sParts := strings.Split(update.SeriesID, ":")
		if len(sParts) >= 2 {
			unhideProvider = strings.ToLower(sParts[0])
			unhideNumericID = sParts[len(sParts)-1]
		}

		for existingKey, existingProg := range perUser {
			if !existingProg.HiddenFromContinueWatching {
				continue
			}
			match := existingProg.ItemID == update.SeriesID || existingProg.SeriesID == update.SeriesID
			// Also match by external ID (handles canonical ID mismatches)
			if !match && unhideProvider != "" && unhideNumericID != "" {
				if extVal, ok := existingProg.ExternalIDs[unhideProvider]; ok && extVal == unhideNumericID {
					match = true
				}
			}
			// Also check reverse: does the update's external IDs match the marker's series ID?
			if !match && len(update.ExternalIDs) > 0 {
				markerParts := strings.Split(existingProg.SeriesID, ":")
				if len(markerParts) >= 2 {
					markerProvider := strings.ToLower(markerParts[0])
					markerNumericID := markerParts[len(markerParts)-1]
					if extVal, ok := update.ExternalIDs[markerProvider]; ok && extVal == markerNumericID {
						match = true
					}
				}
			}
			// Also check if any shared external ID key has the same value
			// (e.g. both have imdb: tt0115108 even though series IDs differ)
			if !match && len(update.ExternalIDs) > 0 && len(existingProg.ExternalIDs) > 0 {
				for k, v := range update.ExternalIDs {
					if ev, ok := existingProg.ExternalIDs[k]; ok && ev == v {
						match = true
						break
					}
				}
			}
			if match {
				if staleWatchedEpisodeUpdate &&
					existingProg.SeasonNumber == 0 &&
					existingProg.EpisodeNumber == 0 &&
					existingProg.ItemID == existingProg.SeriesID {
					continue
				}
				if isSeriesLevelPlaybackMarker(existingProg) {
					delete(perUser, existingKey)
					watchStateChanged = true
					continue
				}
				existingProg.HiddenFromContinueWatching = false
				perUser[existingKey] = existingProg
				watchStateChanged = true
			}
		}
	}

	persistStartedAt := time.Now()
	if err := s.savePlaybackProgressLockedContext(ctx); err != nil {
		persistDuration = time.Since(persistStartedAt)
		return models.PlaybackProgress{}, err
	}
	persistDuration = time.Since(persistStartedAt)

	if !excludeFromHistoryShelves {
		// Continue Watching includes the current position, so refresh it on every
		// heartbeat. Notify calendar and other broad watch-state consumers only
		// when membership/visibility can change, not for position-only updates.
		// A threshold-crossing update is followed by UpdateWatchHistory below,
		// which performs the broad notification after it clears progress. Keep
		// this stage cache-only so that transition emits one notification.
		if watchStateChanged && percentWatched < 90 {
			s.invalidateContinueWatchingLocked(userID)
		} else {
			s.invalidateContinueWatchingCacheLocked(userID)
		}
	}

	// Grab real-time scrobbler reference while holding the lock
	rtScrobbler := s.traktRTScrobbler
	realtimePlaybackObserver := s.realtimePlaybackObserver
	allowRealtimeScrobble := !excludeFromHistoryShelves && !isLiveTVRecordingProgressUpdate(update)
	// Disable realtime scrobbling for episodes under a non-official ordering
	// (season/episode numbers don't match the canonical order used for sync).
	if allowRealtimeScrobble && update.MediaType == "episode" {
		if s.seriesOrderingIsAlternate(userID, seriesTVDBIDFromUpdate(update)) {
			allowRealtimeScrobble = false
		}
	}
	realtimeScrobbleStarted := false
	if rtScrobbler != nil && allowRealtimeScrobble {
		realtimeScrobbleStarted = s.shouldEmitRealtimeScrobbleLocked(userID, update, scrobbleStartDelay, time.Now())
	} else if update.PlaybackEnded {
		s.clearScrobbleStartDelaySessionLocked(userID, update)
	}

	if !excludeFromHistoryShelves && !hadExistingProgress && percentWatched < 90 {
		s.emitWatchEvent(userID, watchEventFromProgress(WatchEventStarted, update))
	}

	// Auto-mark as watched if >= 90% complete
	if !excludeFromHistoryShelves && percentWatched >= 90 {
		// Local watched-history sync below writes the Trakt watched event. Clear
		// any active realtime session so we don't also create a scrobble event.
		if rtScrobbler != nil && allowRealtimeScrobble && realtimeScrobbleStarted {
			if update.PlaybackEnded {
				rtScrobbler.StopSession(userID, update, percentWatched)
			} else {
				rtScrobbler.ClearSession(userID, update)
			}
		}
		if realtimePlaybackObserver != nil && allowRealtimeScrobble {
			if update.PlaybackEnded {
				go realtimePlaybackObserver.StopSession(userID, update, percentWatched)
			} else {
				go realtimePlaybackObserver.ClearSession(userID, update)
			}
		}
		s.clearScrobbleStartDelaySessionLocked(userID, update)

		s.mu.Unlock() // Unlock before calling other methods
		err := s.markAsWatchedFromProgress(userID, update, progress.WatchedSeconds)
		s.mu.Lock() // Re-lock after
		if err != nil {
			// Log but don't fail the progress update
			fmt.Printf("Warning: failed to auto-mark as watched: %v\n", err)
		}
	} else if allowRealtimeScrobble {
		if update.PlaybackEnded {
			if rtScrobbler != nil && realtimeScrobbleStarted {
				go rtScrobbler.StopSession(userID, update, percentWatched)
			}
			if realtimePlaybackObserver != nil {
				go realtimePlaybackObserver.StopSession(userID, update, percentWatched)
			}
		} else {
			// Mirror source-server playback immediately; external scrobble events
			// wait until the configured active-playback delay has elapsed.
			if rtScrobbler != nil && realtimeScrobbleStarted {
				go rtScrobbler.HandleProgressUpdate(userID, update, percentWatched)
			}
			if realtimePlaybackObserver != nil {
				go realtimePlaybackObserver.HandleProgressUpdate(userID, update, percentWatched)
			}
		}
	}

	return progress, nil
}

func (s *Service) isWatchedProgressUpdateLocked(userID string, update models.PlaybackProgressUpdate) bool {
	perUserHistory, ok := s.watchHistory[userID]
	if !ok || len(perUserHistory) == 0 {
		return false
	}

	update = normalizePlaybackProgressUpdate(update)
	target := playbackProgressUpdateIdentity(update)

	// Fast path: stored keys are canonical after load normalization, so the
	// vast majority of watched rows are found by direct candidate-key lookup
	// without scanning.
	for _, key := range target.CandidateKeys {
		if item, ok := perUserHistory[key]; ok && item.Watched {
			return true
		}
	}

	for _, item := range perUserHistory {
		if !item.Watched || item.MediaType != target.MediaType {
			continue
		}
		if watchHistoryItemMatchesIdentity(item, target) {
			return true
		}
	}

	return false
}

func (s *Service) isWatchedEpisodeProgressUpdateLocked(userID string, update models.PlaybackProgressUpdate) bool {
	if strings.ToLower(strings.TrimSpace(update.MediaType)) != "episode" {
		return false
	}
	if update.SeasonNumber <= 0 || update.EpisodeNumber <= 0 {
		return false
	}

	if s.isWatchedProgressUpdateLocked(userID, update) {
		return true
	}

	perUserHistory, ok := s.watchHistory[userID]
	if !ok || len(perUserHistory) == 0 {
		return false
	}

	updateSeriesID := strings.TrimSpace(update.SeriesID)
	var updateProvider, updateNumericID string
	if updateSeriesID != "" {
		parts := strings.Split(updateSeriesID, ":")
		if len(parts) >= 2 {
			updateProvider = strings.ToLower(parts[0])
			updateNumericID = parts[len(parts)-1]
		}
	}

	for _, item := range perUserHistory {
		if item.MediaType != "episode" || !item.Watched {
			continue
		}
		if item.SeasonNumber != update.SeasonNumber || item.EpisodeNumber != update.EpisodeNumber {
			continue
		}
		if updateSeriesID != "" && item.SeriesID == updateSeriesID {
			return true
		}
		if updateProvider != "" && updateNumericID != "" {
			if extVal, ok := item.ExternalIDs[updateProvider]; ok && extVal == updateNumericID {
				return true
			}
		}
		if len(update.ExternalIDs) > 0 && len(item.ExternalIDs) > 0 {
			for k, v := range update.ExternalIDs {
				if v == "" || k == "titleId" {
					continue
				}
				if iv, ok := item.ExternalIDs[k]; ok && iv == v {
					return true
				}
			}
		}
	}

	return false
}

// IsWatchedProgressUpdate reports whether the supplied playback update refers
// to a movie or episode already marked watched in local history.
func (s *Service) IsWatchedProgressUpdate(userID string, update models.PlaybackProgressUpdate) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.isWatchedProgressUpdateLocked(userID, update)
}
