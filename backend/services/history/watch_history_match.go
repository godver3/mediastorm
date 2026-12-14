package history

import (
	"context"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

func preferWatchHistoryImportMatch(candidate, current models.WatchHistoryItem) bool {
	candidateTime := watchHistoryImportStateTime(candidate)
	currentTime := watchHistoryImportStateTime(current)
	if !candidateTime.Equal(currentTime) {
		return candidateTime.After(currentTime)
	}
	if candidate.Watched != current.Watched {
		return !candidate.Watched
	}
	return candidate.ID < current.ID
}

func watchHistoryImportStateTime(item models.WatchHistoryItem) time.Time {
	if !item.UpdatedAt.IsZero() {
		return item.UpdatedAt
	}
	return item.WatchedAt
}

func playbackProgressUpdateIdentity(update models.PlaybackProgressUpdate) mediaidentity.Identity {
	externalIDs := storageIdentityExternalIDs(update.MediaType, update.ItemID, update.SeriesID, update.ExternalIDs)
	return mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     update.MediaType,
		ID:            update.ItemID,
		SeriesID:      update.SeriesID,
		SeasonNumber:  update.SeasonNumber,
		EpisodeNumber: update.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
}

// enrichPlaybackProgressFromHistoryLocked restores provider mappings that a
// player heartbeat does not carry. Details and sync imports often establish a
// richer canonical identity before playback begins; retaining those mappings
// keeps real-time scrobblers addressable for older and provider-specific
// clients without making the live path perform a remote metadata lookup.
func (s *Service) enrichPlaybackProgressFromHistoryLocked(userID string, update models.PlaybackProgressUpdate) models.PlaybackProgressUpdate {
	perUser := s.watchHistory[userID]
	if len(perUser) == 0 {
		return update
	}

	identity := playbackProgressUpdateIdentity(update)
	_, item, found := bestWatchHistoryImportMatchLocked(perUser, identity)
	if !found {
		return update
	}

	update.ExternalIDs = unionExternalIDs(item.ExternalIDs, update.ExternalIDs)
	return normalizePlaybackProgressUpdate(update)
}

// canonicalWatchHistorySurvivor decides which storage key a matched watch-history
// row keeps when an update arrives under a different identity key. The stored
// row wins when its provider form is preferred (mirrors ImportWatchHistory's
// dedup) or when the match came through an episode-scoped alias with different
// numbering (absolute vs aired order), in which case the stored canonical
// season/episode are copied back onto the update so the row stays coherent.
func canonicalWatchHistorySurvivor(item models.WatchHistoryItem, exists bool, identity mediaidentity.Identity, update *models.WatchHistoryUpdate) (key, itemID string) {
	key = identity.Key
	itemID = identity.ID
	if !exists {
		return key, itemID
	}
	existingKey := makeWatchKey(item.MediaType, item.ItemID)
	if existingKey == "" || existingKey == key {
		return key, itemID
	}

	keepExisting := false
	if identity.MediaType == "episode" && item.SeasonNumber > 0 && item.EpisodeNumber > 0 &&
		(item.SeasonNumber != identity.SeasonNumber || item.EpisodeNumber != identity.EpisodeNumber) {
		keepExisting = true
	} else if preferProgressID(item.ItemID, identity.ID) {
		keepExisting = true
	}
	if !keepExisting {
		return key, itemID
	}

	key = existingKey
	itemID = item.ItemID
	if update != nil && identity.MediaType == "episode" {
		if item.SeasonNumber > 0 || item.EpisodeNumber > 0 {
			update.SeasonNumber = item.SeasonNumber
			update.EpisodeNumber = item.EpisodeNumber
		}
		if item.SeriesID != "" {
			update.SeriesID = item.SeriesID
		}
	}
	return key, itemID
}

// mergeWatchHistoryExternalIDs folds the update's external IDs into the stored
// row without dropping previously-known mappings. Incoming values win per key;
// keys absent from the update are preserved so a narrower update (e.g. a
// tmdb-only client) cannot strip the imdb/tvdb bridges that later alias-form
// lookups depend on.
func mergeWatchHistoryExternalIDs(item *models.WatchHistoryItem, incoming map[string]string) {
	if len(incoming) == 0 {
		return
	}
	if item.ExternalIDs == nil {
		item.ExternalIDs = make(map[string]string, len(incoming))
	}
	for k, v := range incoming {
		if v != "" {
			item.ExternalIDs[k] = v
		}
	}
}

// isAddressableEpisodeUpdate reports whether an episode write can be tied to a
// concrete episode. Season 0 (specials) is valid as long as an episode number,
// an sNNeNN item-id suffix, or an episode-scoped external ID is present.
func isAddressableEpisodeUpdate(mediaType, itemID string, episodeNumber int, externalIDs map[string]string) bool {
	if mediaidentity.NormalizeMediaType(mediaType) != "episode" {
		return true
	}
	if episodeNumber > 0 {
		return true
	}
	if _, _, _, ok := mediaidentity.ParseEpisodeID(itemID); ok {
		return true
	}
	return hasEpisodeScopedExternalIDs(mediaidentity.NormalizeExternalIDs(externalIDs))
}

func takeWatchHistoryItemLocked(perUser map[string]models.WatchHistoryItem, identity mediaidentity.Identity) (models.WatchHistoryItem, bool) {
	for _, key := range identity.CandidateKeys {
		item, ok := perUser[key]
		if !ok {
			continue
		}
		if key != identity.Key {
			delete(perUser, key)
		}
		return item, true
	}
	for key, item := range perUser {
		if !watchHistoryItemMatchesIdentity(item, identity) {
			continue
		}
		if key != identity.Key {
			delete(perUser, key)
		}
		return item, true
	}
	return models.WatchHistoryItem{}, false
}

func playbackProgressMatchesIdentity(progress models.PlaybackProgress, target mediaidentity.Identity) bool {
	if !mayMatchMediaIdentity(progress.MediaType, progress.SeasonNumber, progress.EpisodeNumber, progress.ExternalIDs, target) {
		return false
	}
	externalIDs := storageIdentityExternalIDs(progress.MediaType, progress.ItemID, progress.SeriesID, progress.ExternalIDs)
	current := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     progress.MediaType,
		ID:            progress.ItemID,
		SeriesID:      progress.SeriesID,
		SeasonNumber:  progress.SeasonNumber,
		EpisodeNumber: progress.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
	if current.Key == target.Key {
		return true
	}
	for _, key := range current.CandidateKeys {
		if key == target.Key {
			return true
		}
	}
	return mediaidentity.Equivalent(current, target)
}

// progressSeriesMatchesIdentity reports whether a playback-progress row belongs
// to the series described by target. It resolves the row's series identity from
// its SeriesID (or the series portion of an episode item ID, or the item ID
// itself for series-level markers) plus its external IDs.
func progressSeriesMatchesIdentity(progress models.PlaybackProgress, target mediaidentity.Identity) bool {
	seriesID := strings.TrimSpace(progress.SeriesID)
	if seriesID == "" {
		seriesID = mediaidentity.InferSeriesIDFromEpisodeItemID(progress.ItemID)
	}
	if seriesID == "" && progress.MediaType == "episode" && progress.SeasonNumber == 0 && progress.EpisodeNumber == 0 {
		seriesID = strings.TrimSpace(progress.ItemID)
	}
	if seriesID == "" {
		return false
	}
	current := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   "series",
		ID:          seriesID,
		ExternalIDs: canonicalSeriesExternalIDs(seriesID, progress.ItemID, progress.ExternalIDs),
	})
	return identitiesReferToSameTitle(current, target)
}

// Playback Progress Methods

// UpdatePlaybackProgress updates the playback progress for a media item using
// a background context for compatibility with non-HTTP callers.
func (s *Service) UpdatePlaybackProgress(userID string, update models.PlaybackProgressUpdate) (models.PlaybackProgress, error) {
	return s.UpdatePlaybackProgressContext(context.Background(), userID, update)
}

// acquirePlaybackProgressGate keeps heartbeat writers out of the shared history
// mutex queue until they are the next writer. Unlike sync.RWMutex.Lock, the gate
// wait is interruptible, so disconnected clients disappear immediately instead
// of accumulating behind a slow persistence operation. Once admitted, at most
// one heartbeat can be waiting on the history mutex, preserving RWMutex writer
// fairness without a polling TryLock loop.
func (s *Service) acquirePlaybackProgressGate(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.playbackProgressOnce.Do(func() {
		s.playbackProgressGate = make(chan struct{}, 1)
	})
	select {
	case s.playbackProgressGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) releasePlaybackProgressGate() {
	<-s.playbackProgressGate
}
