package datastore

import (
	"context"
	"fmt"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

func takePlaybackProgressIdentityItem(perUser map[string]models.PlaybackProgress, index *migrationIdentityIndex, item models.PlaybackProgress) (models.PlaybackProgress, bool) {
	target := playbackProgressIdentityForMigration(item)
	for _, key := range target.CandidateKeys {
		if existing, ok := perUser[key]; ok {
			delete(perUser, key)
			index.remove(key, playbackProgressIdentityForMigration(existing))
			return existing, true
		}
	}
	for _, token := range migrationIdentityIndexTokens(target) {
		key, ok := index.keyByToken[token]
		if !ok {
			continue
		}
		existing, ok := perUser[key]
		if !ok {
			delete(index.keyByToken, token)
			continue
		}
		if !playbackProgressIdentityMatchesForMigration(existing, target) {
			continue
		}
		delete(perUser, key)
		index.remove(key, playbackProgressIdentityForMigration(existing))
		return existing, true
	}
	return models.PlaybackProgress{}, false
}

func playbackProgressIdentityForMigration(progress models.PlaybackProgress) mediaidentity.Identity {
	externalIDs := mediaidentity.IdentityExternalIDs(progress.MediaType, progress.ItemID, progress.SeriesID, progress.ExternalIDs)
	return mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     progress.MediaType,
		ID:            progress.ItemID,
		SeriesID:      progress.SeriesID,
		SeasonNumber:  progress.SeasonNumber,
		EpisodeNumber: progress.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
}

func playbackProgressIdentityMatchesForMigration(progress models.PlaybackProgress, target mediaidentity.Identity) bool {
	current := playbackProgressIdentityForMigration(progress)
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

func mergePlaybackProgressIdentityItems(base, incoming models.PlaybackProgress) models.PlaybackProgress {
	base = normalizePlaybackProgressIdentityItem(base)
	incoming = normalizePlaybackProgressIdentityItem(incoming)
	result := base
	if playbackProgressPrefersForMigration(incoming, base) {
		result = incoming
	}
	result.ExternalIDs = mediaidentity.MergeExternalIDs(base.ExternalIDs, incoming.ExternalIDs)
	return normalizePlaybackProgressIdentityItem(result)
}

func playbackProgressPrefersForMigration(candidate, existing models.PlaybackProgress) bool {
	if candidate.UpdatedAt.After(existing.UpdatedAt) {
		return true
	}
	if existing.UpdatedAt.After(candidate.UpdatedAt) {
		return false
	}
	return candidate.PercentWatched > existing.PercentWatched
}

func watchedHistoryItemsByUserForMigration(all map[string]map[string]models.WatchHistoryItem) map[string][]models.WatchHistoryItem {
	out := make(map[string][]models.WatchHistoryItem, len(all))
	for userID, perUser := range all {
		for _, item := range perUser {
			if !item.Watched {
				continue
			}
			out[userID] = append(out[userID], item)
		}
	}
	return out
}

func isPlaybackProgressClearedByWatchedForMigration(progress models.PlaybackProgress, watchedItems []models.WatchHistoryItem) bool {
	if progress.HiddenFromContinueWatching {
		return false
	}
	progressIdentity := playbackProgressIdentityForMigration(progress)
	for _, watched := range watchedItems {
		if watched.MediaType != progress.MediaType {
			continue
		}
		watchedIdentity := watchHistoryIdentityForMigration(watched)
		if mediaidentity.Equivalent(progressIdentity, watchedIdentity) {
			return true
		}
		if progress.MediaType == "episode" &&
			progress.SeasonNumber > 0 &&
			progress.EpisodeNumber > 0 &&
			watched.SeasonNumber > 0 &&
			watched.EpisodeNumber > 0 &&
			watchHistoryProgressSameSeriesForMigration(watched, progress) &&
			compareEpisodeOrderForMigration(progress.SeasonNumber, progress.EpisodeNumber, watched.SeasonNumber, watched.EpisodeNumber) <= 0 {
			return true
		}
	}
	return false
}

func watchHistoryProgressSameSeriesForMigration(watched models.WatchHistoryItem, progress models.PlaybackProgress) bool {
	if watched.SeriesID != "" && progress.SeriesID != "" && strings.EqualFold(watched.SeriesID, progress.SeriesID) {
		return true
	}
	watchedSeries := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   "series",
		ID:          watched.SeriesID,
		ExternalIDs: mediaidentity.IdentityExternalIDs("episode", watched.ItemID, watched.SeriesID, watched.ExternalIDs),
	})
	progressSeries := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   "series",
		ID:          progress.SeriesID,
		ExternalIDs: mediaidentity.IdentityExternalIDs("episode", progress.ItemID, progress.SeriesID, progress.ExternalIDs),
	})
	return mediaidentity.Equivalent(watchedSeries, progressSeries)
}

func compareEpisodeOrderForMigration(seasonA, episodeA, seasonB, episodeB int) int {
	if seasonA != seasonB {
		return seasonA - seasonB
	}
	return episodeA - episodeB
}

func rewriteWatchlistIdentityItems(ctx context.Context, tx *Tx, existingAll map[string][]models.WatchlistItem, reconciled map[string]map[string]models.WatchlistItem) error {
	dbKeys := make(map[string]map[string]bool, len(existingAll))
	for userID, items := range existingAll {
		keys := make(map[string]bool, len(items))
		for _, item := range items {
			keys[item.Key()] = true
		}
		dbKeys[userID] = keys
	}
	for userID, perUser := range reconciled {
		items := make([]models.WatchlistItem, 0, len(perUser))
		for _, item := range perUser {
			items = append(items, item)
		}
		if err := tx.Watchlist().BulkUpsert(ctx, userID, items); err != nil {
			return fmt.Errorf("upsert watchlist %s: %w", userID, err)
		}
		for key := range dbKeys[userID] {
			if _, keep := perUser[key]; !keep {
				if err := tx.Watchlist().Delete(ctx, userID, key); err != nil {
					return fmt.Errorf("delete watchlist %s %s: %w", userID, key, err)
				}
			}
		}
		delete(dbKeys, userID)
	}
	for userID := range dbKeys {
		if err := tx.Watchlist().DeleteByUser(ctx, userID); err != nil {
			return fmt.Errorf("delete watchlist user %s: %w", userID, err)
		}
	}
	return nil
}

func rewriteWatchHistoryIdentityItems(ctx context.Context, tx *Tx, existingAll map[string][]models.WatchHistoryItem, reconciled map[string]map[string]models.WatchHistoryItem) error {
	dbKeys := make(map[string]map[string]bool, len(existingAll))
	for userID, items := range existingAll {
		keys := make(map[string]bool, len(items))
		for _, item := range items {
			keys[item.ID] = true
		}
		dbKeys[userID] = keys
	}
	for userID, perUser := range reconciled {
		items := make([]models.WatchHistoryItem, 0, len(perUser))
		for _, item := range perUser {
			items = append(items, item)
		}
		if err := tx.WatchHistory().BulkUpsert(ctx, userID, items); err != nil {
			return fmt.Errorf("upsert watch history %s: %w", userID, err)
		}
		for key := range dbKeys[userID] {
			if _, keep := perUser[key]; !keep {
				if err := tx.WatchHistory().Delete(ctx, userID, key); err != nil {
					return fmt.Errorf("delete watch history %s %s: %w", userID, key, err)
				}
			}
		}
		delete(dbKeys, userID)
	}
	for userID := range dbKeys {
		if err := tx.WatchHistory().DeleteByUser(ctx, userID); err != nil {
			return fmt.Errorf("delete watch history user %s: %w", userID, err)
		}
	}
	return nil
}

func rewritePlaybackProgressIdentityItems(ctx context.Context, tx *Tx, existingAll map[string][]models.PlaybackProgress, reconciled map[string]map[string]models.PlaybackProgress) error {
	dbKeys := make(map[string]map[string]bool, len(existingAll))
	for userID, items := range existingAll {
		keys := make(map[string]bool, len(items))
		for _, item := range items {
			keys[item.ID] = true
		}
		dbKeys[userID] = keys
	}
	for userID, perUser := range reconciled {
		items := make([]models.PlaybackProgress, 0, len(perUser))
		for _, item := range perUser {
			items = append(items, item)
		}
		if err := tx.PlaybackProgress().BulkUpsert(ctx, userID, items); err != nil {
			return fmt.Errorf("upsert playback progress %s: %w", userID, err)
		}
		for key := range dbKeys[userID] {
			if _, keep := perUser[key]; !keep {
				if err := tx.PlaybackProgress().Delete(ctx, userID, key); err != nil {
					return fmt.Errorf("delete playback progress %s %s: %w", userID, key, err)
				}
			}
		}
		delete(dbKeys, userID)
	}
	for userID := range dbKeys {
		if err := tx.PlaybackProgress().DeleteByUser(ctx, userID); err != nil {
			return fmt.Errorf("delete playback progress user %s: %w", userID, err)
		}
	}
	return nil
}
