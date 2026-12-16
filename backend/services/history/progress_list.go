package history

import (
	"sort"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// markAsWatchedFromProgress marks an item as watched based on progress threshold.
func (s *Service) markAsWatchedFromProgress(userID string, update models.PlaybackProgressUpdate, watchedSeconds float64) error {
	watched := true
	historyUpdate := models.WatchHistoryUpdate{
		MediaType:      update.MediaType,
		ItemID:         update.ItemID,
		Watched:        &watched,
		WatchedSeconds: watchedSeconds,
		Source:         models.WatchSourcePlayed,
		ExternalIDs:    update.ExternalIDs,
		SeasonNumber:   update.SeasonNumber,
		EpisodeNumber:  update.EpisodeNumber,
		SeriesID:       update.SeriesID,
		SeriesName:     update.SeriesName,
	}

	if update.MediaType == "episode" {
		historyUpdate.Name = update.EpisodeName
	} else {
		historyUpdate.Name = update.MovieName
		historyUpdate.Year = update.Year
	}

	_, err := s.UpdateWatchHistory(userID, historyUpdate)
	return err
}

// GetPlaybackProgress retrieves the playback progress for a specific media item.
func (s *Service) GetPlaybackProgress(userID, mediaType, itemID string) (*models.PlaybackProgress, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	identity := mediaidentity.Resolve(mediaidentity.Input{MediaType: mediaType, ID: itemID})
	if perUser, ok := s.playbackProgress[userID]; ok {
		for _, key := range identity.CandidateKeys {
			if progress, ok := perUser[key]; ok {
				return &progress, nil
			}
		}
		for _, progress := range perUser {
			if playbackProgressMatchesIdentity(progress, identity) {
				return &progress, nil
			}
		}
		if progress, ok := perUser[identity.Key]; ok {
			return &progress, nil
		}
	}

	return nil, nil
}

// ListPlaybackProgress returns all playback progress items for a user.
func (s *Service) ListPlaybackProgress(userID string) ([]models.PlaybackProgress, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	// Read under the shared lock so concurrent shelf requests don't serialize
	// (or block progress writes). Expired live heartbeats are skipped here and
	// only pruned below, under the write lock, when some actually exist.
	s.mu.RLock()
	now := time.Now()
	merged := make(map[string]models.PlaybackProgress)
	if perUser, ok := s.playbackProgress[userID]; ok {
		for _, progress := range perUser {
			merged[progress.ID] = progress
		}
	}
	hasExpiredActive := false
	if perUser, ok := s.activePlaybackProgress[userID]; ok {
		for _, progress := range perUser {
			if now.Sub(progress.UpdatedAt) > activeProgressTTL {
				hasExpiredActive = true
				continue
			}
			existing, ok := merged[progress.ID]
			if !ok {
				continue
			}
			if preferPlaybackProgress(progress, existing) {
				merged[progress.ID] = progress
			}
		}
		if len(perUser) == 0 {
			hasExpiredActive = true
		}
	}

	items := make([]models.PlaybackProgress, 0, len(merged))
	for _, progress := range merged {
		// Deep copy to avoid concurrent map access during JSON encoding
		copy := progress
		if progress.ExternalIDs != nil {
			copy.ExternalIDs = make(map[string]string, len(progress.ExternalIDs))
			for k, v := range progress.ExternalIDs {
				copy.ExternalIDs[k] = v
			}
		}
		items = append(items, copy)
	}
	s.mu.RUnlock()

	if hasExpiredActive {
		s.pruneExpiredActiveProgress(userID)
	}

	// Sort by most recently updated
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ID < items[j].ID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})

	return items, nil
}

// pruneExpiredActiveProgress drops live heartbeats older than activeProgressTTL
// for userID. Expiry is re-checked under the write lock because a heartbeat may
// have refreshed an entry since the caller observed it as expired. Pruning
// does not change ListPlaybackProgress output (expired entries are already
// ignored on read), so it does not bump the watch state revision.
func (s *Service) pruneExpiredActiveProgress(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	perUser, ok := s.activePlaybackProgress[userID]
	if !ok {
		return
	}
	now := time.Now()
	for key, progress := range perUser {
		if now.Sub(progress.UpdatedAt) > activeProgressTTL {
			delete(perUser, key)
		}
	}
	if len(perUser) == 0 {
		delete(s.activePlaybackProgress, userID)
	}
}

func preferPlaybackProgress(candidate, existing models.PlaybackProgress) bool {
	if candidate.UpdatedAt.After(existing.UpdatedAt) {
		return true
	}
	if existing.UpdatedAt.After(candidate.UpdatedAt) {
		return false
	}
	return candidate.PercentWatched > existing.PercentWatched
}

func hasMeaningfulProgressValues(position, percentWatched float64) bool {
	return position > 0.5 || percentWatched > 0.1
}

const maxWatchedProgressDeltaSeconds = 5 * 60

func initialWatchedSeconds(progress models.PlaybackProgress) float64 {
	if progress.IsPaused || progress.Position <= 0 {
		return 0
	}
	if progress.Position > maxWatchedProgressDeltaSeconds {
		return 0
	}
	if progress.Duration > 0 && progress.Position > progress.Duration {
		return progress.Duration
	}
	return progress.Position
}

func accumulatedWatchedSeconds(existing, next models.PlaybackProgress) float64 {
	total := existing.WatchedSeconds
	if next.IsPaused {
		return clampWatchedSeconds(total, next.Duration)
	}
	if !next.UpdatedAt.IsZero() && !existing.UpdatedAt.IsZero() && next.UpdatedAt.Before(existing.UpdatedAt) {
		return clampWatchedSeconds(total, next.Duration)
	}
	delta := next.Position - existing.Position
	if delta <= 0 || delta > maxWatchedProgressDeltaSeconds {
		return clampWatchedSeconds(total, next.Duration)
	}
	return clampWatchedSeconds(total+delta, next.Duration)
}

// maxLiveHeartbeatGapSeconds bounds the wall-clock time one live heartbeat can
// add: clients report every 10 s while playing, so a longer gap means playback
// stopped in between (a new tune-in, a sleep) rather than continuous viewing.
const maxLiveHeartbeatGapSeconds = 60

// accumulatedLiveWatchedSeconds adds the wall-clock time since the channel's
// last heartbeat. Live position and duration describe a sliding playlist
// window, not time watched, so they cannot measure it (nor cap it).
func accumulatedLiveWatchedSeconds(existing, next models.PlaybackProgress) float64 {
	total := existing.WatchedSeconds
	if total < 0 {
		total = 0
	}
	if next.IsPaused || existing.IsPaused || next.UpdatedAt.IsZero() || existing.UpdatedAt.IsZero() {
		return total
	}
	gap := next.UpdatedAt.Sub(existing.UpdatedAt).Seconds()
	if gap <= 0 || gap > maxLiveHeartbeatGapSeconds {
		return total
	}
	return total + gap
}

func clampWatchedSeconds(seconds, duration float64) float64 {
	if seconds < 0 {
		return 0
	}
	if duration > 0 && seconds > duration {
		return duration
	}
	return seconds
}

func findMatchingMeaningfulPlaybackProgress(perUser map[string]models.PlaybackProgress, incomingKey string, update models.PlaybackProgressUpdate) (models.PlaybackProgress, bool) {
	var best models.PlaybackProgress
	found := false
	for key, progress := range perUser {
		if !hasMeaningfulProgressValues(progress.Position, progress.PercentWatched) {
			continue
		}
		if !playbackProgressMatchesUpdate(key, progress, incomingKey, update) {
			continue
		}
		if !found || preferPlaybackProgress(progress, best) {
			best = progress
			found = true
		}
	}
	return best, found
}

func findMatchingPlaybackProgress(perUser map[string]models.PlaybackProgress, incomingKey string, update models.PlaybackProgressUpdate) (models.PlaybackProgress, bool) {
	var best models.PlaybackProgress
	found := false
	for key, progress := range perUser {
		if !playbackProgressMatchesUpdate(key, progress, incomingKey, update) {
			continue
		}
		if !found || preferPlaybackProgress(progress, best) {
			best = progress
			found = true
		}
	}
	return best, found
}

func playbackProgressMatchesUpdate(existingKey string, progress models.PlaybackProgress, incomingKey string, update models.PlaybackProgressUpdate) bool {
	if strings.ToLower(progress.MediaType) != strings.ToLower(update.MediaType) {
		return false
	}
	if strings.ToLower(existingKey) == strings.ToLower(incomingKey) {
		return true
	}
	if strings.EqualFold(progress.ItemID, update.ItemID) {
		return true
	}

	switch strings.ToLower(update.MediaType) {
	case "movie":
		return hasMatchingExternalID(progress.ExternalIDs, update.ExternalIDs)
	case "episode":
		if progress.SeasonNumber != update.SeasonNumber || progress.EpisodeNumber != update.EpisodeNumber {
			return false
		}
		if progress.SeriesID != "" && update.SeriesID != "" && strings.EqualFold(progress.SeriesID, update.SeriesID) {
			return true
		}
		return hasMatchingExternalID(progress.ExternalIDs, update.ExternalIDs)
	default:
		return false
	}
}

// DeletePlaybackProgress removes playback progress for a specific media item.
func (s *Service) DeletePlaybackProgress(userID, mediaType, itemID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpWatchStateRevisionLocked(userID)

	identity := mediaidentity.Resolve(mediaidentity.Input{MediaType: mediaType, ID: itemID})
	removed := false
	if perUser, ok := s.playbackProgress[userID]; ok {
		// An explicit delete that targets a pure hidden marker (no playback
		// position, just hidden state) removes it outright; re-creating the
		// marker here would make junk markers impossible to ever clean up.
		removeEntry := func(key string, entry models.PlaybackProgress) {
			if entry.HiddenFromContinueWatching && entry.Position == 0 {
				delete(perUser, key)
				return
			}
			s.removePlaybackProgressEntryLocked(userID, perUser, key, entry)
		}
		for _, key := range identity.CandidateKeys {
			if entry, exists := perUser[key]; exists {
				removeEntry(key, entry)
				removed = true
			}
		}
		for key, entry := range perUser {
			if !playbackProgressMatchesIdentity(entry, identity) {
				continue
			}
			removeEntry(key, entry)
			removed = true
		}
		s.clearActivePlaybackProgressIdentityLocked(userID, identity)
		// Invalidate continue watching cache for this user since progress changed
		if removed {
			s.invalidateContinueWatchingLocked(userID)
			return s.savePlaybackProgressLocked()
		}
		return nil
	}
	s.clearActivePlaybackProgressIdentityLocked(userID, identity)

	return nil
}

// ClearPlaybackProgress removes saved resume positions for every profile and
// returns the number of entries removed.
func (s *Service) ClearPlaybackProgress() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpAllWatchStateRevisionsLocked()

	count := 0
	for _, perUser := range s.playbackProgress {
		count += len(perUser)
	}
	previous := s.playbackProgress
	s.playbackProgress = make(map[string]map[string]models.PlaybackProgress)
	if err := s.savePlaybackProgressLocked(); err != nil {
		s.playbackProgress = previous
		return 0, err
	}
	s.activePlaybackProgress = make(map[string]map[string]models.PlaybackProgress)
	s.continueWatchingCache = make(map[string]*cachedContinueWatching)
	return count, nil
}

func (s *Service) ensurePlaybackProgressUserLocked(userID string) map[string]models.PlaybackProgress {
	perUser, ok := s.playbackProgress[userID]
	if !ok {
		perUser = make(map[string]models.PlaybackProgress)
		s.playbackProgress[userID] = perUser
	}
	return perUser
}
