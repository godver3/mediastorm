package history

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

func (s *Service) loadWatchHistory() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpAllWatchStateRevisionsLocked()

	if s.useDB() {
		loadStarted := time.Now()
		ctx := context.Background()
		queryStarted := time.Now()
		allItems, err := s.store.WatchHistory().ListAll(ctx)
		if err != nil {
			return fmt.Errorf("load watch history from db: %w", err)
		}
		queryDuration := time.Since(queryStarted)
		processingStarted := time.Now()
		s.watchHistory = make(map[string]map[string]models.WatchHistoryItem, len(allItems))
		persisted := make(map[historyPersistenceKey][sha256.Size]byte)
		rowCount := 0
		var reconcileDuration time.Duration
		for userID, items := range allItems {
			rowCount += len(items)
			perUser := make(map[string]models.WatchHistoryItem, len(items))
			for _, item := range items {
				fingerprint, err := watchHistoryPersistenceFingerprint(item)
				if err != nil {
					return fmt.Errorf("snapshot loaded watch history item %s: %w", item.ID, err)
				}
				persisted[historyPersistenceKey{userID: userID, itemID: item.ID}] = fingerprint
				item = normalizeWatchHistoryItem(item)
				key := item.ID
				perUser[key] = item
			}
			reconcileStarted := time.Now()
			reconcileEquivalentEpisodeWatchHistoryLocked(perUser)
			reconcileDuration += time.Since(reconcileStarted)
			s.watchHistory[userID] = perUser
		}
		s.persistedWatchHistory = persisted
		log.Printf("[history] Startup load completed table=watch_history rows=%d users=%d query=%s processing=%s reconcile=%s total=%s",
			rowCount, len(allItems), queryDuration, time.Since(processingStarted), reconcileDuration, time.Since(loadStarted))
		return nil
	}

	file, err := os.Open(s.watchHistPath)
	if errors.Is(err, os.ErrNotExist) {
		s.watchHistory = make(map[string]map[string]models.WatchHistoryItem)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open watch history: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("read watch history: %w", err)
	}
	if len(data) == 0 {
		s.watchHistory = make(map[string]map[string]models.WatchHistoryItem)
		return nil
	}

	// Load as map[userID][]WatchHistoryItem
	var loaded map[string][]models.WatchHistoryItem
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("decode watch history: %w", err)
	}

	s.watchHistory = make(map[string]map[string]models.WatchHistoryItem)
	needsSave := false
	for userID, items := range loaded {
		userID = strings.TrimSpace(userID)
		if userID == "" {
			continue
		}
		perUser := make(map[string]models.WatchHistoryItem, len(items))
		for _, item := range items {
			// Normalize itemID and ID to lowercase for consistent key matching
			normalizedItemID := strings.ToLower(item.ItemID)
			normalizedID := strings.ToLower(item.ID)
			if item.ItemID != normalizedItemID || item.ID != normalizedID {
				needsSave = true
				item.ItemID = normalizedItemID
				item.ID = normalizedID
			}
			if item.UpdatedAt.IsZero() {
				if !item.WatchedAt.IsZero() {
					item.UpdatedAt = item.WatchedAt.UTC()
				} else {
					item.UpdatedAt = time.Now().UTC()
				}
				needsSave = true
			}

			// Migrate old-format episode entries: if itemID is just the series ID but
			// has season/episode numbers, convert to new format (seriesId:s01e02)
			if item.MediaType == "episode" && item.SeasonNumber > 0 && item.EpisodeNumber > 0 {
				// Check if itemID lacks episode suffix (old format)
				hasEpisodeSuffix := strings.Contains(item.ItemID, ":s") || strings.Contains(item.ItemID, ":S")
				if !hasEpisodeSuffix {
					// Convert to new format
					newItemID := fmt.Sprintf("%s:s%02de%02d", item.ItemID, item.SeasonNumber, item.EpisodeNumber)
					newID := fmt.Sprintf("episode:%s", newItemID)
					log.Printf("[history] migrating old episode format: %s -> %s", item.ID, newID)
					item.ItemID = newItemID
					item.ID = newID
					needsSave = true
				}
			}

			normalized := normalizeWatchHistoryItem(item)
			if normalized.ID != item.ID || normalized.ItemID != item.ItemID || normalized.SeriesID != item.SeriesID {
				needsSave = true
			}
			item = normalized
			key := item.ID
			// If duplicate exists, keep the one that is watched (or most recently watched)
			if existing, exists := perUser[key]; exists {
				// Prefer watched over unwatched
				if item.Watched && !existing.Watched {
					perUser[key] = item
				} else if existing.Watched && !item.Watched {
					// Keep existing (it's watched)
				} else if item.UpdatedAt.After(existing.UpdatedAt) {
					// Both same status, keep more recent
					perUser[key] = item
				}
				needsSave = true // Mark that we merged duplicates
			} else {
				perUser[key] = item
			}
		}
		if reconcileEquivalentEpisodeWatchHistoryLocked(perUser) {
			needsSave = true
		}
		s.watchHistory[userID] = perUser
	}

	// Save if we normalized any keys or merged duplicates
	if needsSave {
		if err := s.saveWatchHistoryLocked(); err != nil {
			log.Printf("[history] warning: failed to save normalized watch history: %v", err)
		} else {
			log.Printf("[history] normalized watch history keys to lowercase")
		}
	}

	return nil
}

func (s *Service) saveWatchHistoryLocked() error {
	if s.useDB() {
		return s.syncWatchedToDB()
	}

	// Convert to array format for storage
	toSave := make(map[string][]models.WatchHistoryItem)
	for userID, perUser := range s.watchHistory {
		items := make([]models.WatchHistoryItem, 0, len(perUser))
		for _, item := range perUser {
			items = append(items, item)
		}
		// Sort by most recently watched
		sort.Slice(items, func(i, j int) bool {
			if items[i].WatchedAt.Equal(items[j].WatchedAt) {
				return items[i].ID < items[j].ID
			}
			return items[i].WatchedAt.After(items[j].WatchedAt)
		})
		toSave[userID] = items
	}

	data, err := json.MarshalIndent(toSave, "", "  ")
	if err != nil {
		return fmt.Errorf("encode watch history: %w", err)
	}

	if err := writeFileAtomic(s.watchHistPath, data, 0o644); err != nil {
		return fmt.Errorf("write watch history: %w", err)
	}

	return nil
}

func makeWatchKey(mediaType, itemID string) string {
	return mediaidentity.Key(mediaType, itemID)
}

func storageIdentityExternalIDs(mediaType, itemID, seriesID string, externalIDs map[string]string) map[string]string {
	return mediaidentity.IdentityExternalIDs(mediaType, itemID, seriesID, externalIDs)
}

func normalizeStorageExternalIDs(mediaType, itemID, seriesID string, externalIDs map[string]string) map[string]string {
	return mediaidentity.StorageExternalIDs(mediaType, itemID, seriesID, externalIDs)
}

func normalizeWatchHistoryUpdate(update models.WatchHistoryUpdate) models.WatchHistoryUpdate {
	update.SeriesName = normalizeSeriesName(update.SeriesName)
	normalizedExternalIDs := normalizeStorageExternalIDs(update.MediaType, update.ItemID, update.SeriesID, update.ExternalIDs)
	externalIDs := storageIdentityExternalIDs(update.MediaType, update.ItemID, update.SeriesID, normalizedExternalIDs)
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     update.MediaType,
		ID:            update.ItemID,
		SeriesID:      update.SeriesID,
		SeasonNumber:  update.SeasonNumber,
		EpisodeNumber: update.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
	update.MediaType = identity.MediaType
	update.ItemID = identity.ID
	update.ExternalIDs = normalizedExternalIDs
	if identity.MediaType == "episode" {
		update.SeriesID = identity.SeriesID
		update.SeasonNumber = identity.SeasonNumber
		update.EpisodeNumber = identity.EpisodeNumber
	}
	return update
}

func normalizeWatchHistoryItem(item models.WatchHistoryItem) models.WatchHistoryItem {
	item.SeriesName = normalizeSeriesName(item.SeriesName)
	normalizedExternalIDs := normalizeStorageExternalIDs(item.MediaType, item.ItemID, item.SeriesID, item.ExternalIDs)
	externalIDs := storageIdentityExternalIDs(item.MediaType, item.ItemID, item.SeriesID, normalizedExternalIDs)
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     item.MediaType,
		ID:            item.ItemID,
		SeriesID:      item.SeriesID,
		SeasonNumber:  item.SeasonNumber,
		EpisodeNumber: item.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
	item.ID = identity.Key
	item.MediaType = identity.MediaType
	item.ItemID = identity.ID
	item.ExternalIDs = normalizedExternalIDs
	if identity.MediaType == "episode" {
		item.SeriesID = identity.SeriesID
		item.SeasonNumber = identity.SeasonNumber
		item.EpisodeNumber = identity.EpisodeNumber
	}
	return item
}

func normalizePlaybackProgressUpdate(update models.PlaybackProgressUpdate) models.PlaybackProgressUpdate {
	update.SeriesName = normalizeSeriesName(update.SeriesName)
	if isLiveProgressUpdate(update) {
		update.MediaType = "live"
		update.ItemID = mediaidentity.SanitizeID(update.ItemID)
		update.ExternalIDs = mediaidentity.NormalizeExternalIDs(update.ExternalIDs)
		return update
	}
	normalizedExternalIDs := normalizeStorageExternalIDs(update.MediaType, update.ItemID, update.SeriesID, update.ExternalIDs)
	externalIDs := storageIdentityExternalIDs(update.MediaType, update.ItemID, update.SeriesID, normalizedExternalIDs)
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     update.MediaType,
		ID:            update.ItemID,
		SeriesID:      update.SeriesID,
		SeasonNumber:  update.SeasonNumber,
		EpisodeNumber: update.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
	update.MediaType = identity.MediaType
	update.ItemID = identity.ID
	update.ExternalIDs = normalizedExternalIDs
	if identity.MediaType == "episode" {
		update.SeriesID = identity.SeriesID
		update.SeasonNumber = identity.SeasonNumber
		update.EpisodeNumber = identity.EpisodeNumber
	}
	return update
}

func normalizePlaybackProgressItem(progress models.PlaybackProgress) models.PlaybackProgress {
	progress.SeriesName = normalizeSeriesName(progress.SeriesName)
	if strings.EqualFold(strings.TrimSpace(progress.MediaType), "live") {
		progress.MediaType = "live"
		progress.ItemID = mediaidentity.SanitizeID(progress.ItemID)
		progress.ID = makeWatchKey(progress.MediaType, progress.ItemID)
		progress.ExternalIDs = mediaidentity.NormalizeExternalIDs(progress.ExternalIDs)
		return progress
	}
	normalizedExternalIDs := normalizeStorageExternalIDs(progress.MediaType, progress.ItemID, progress.SeriesID, progress.ExternalIDs)
	externalIDs := storageIdentityExternalIDs(progress.MediaType, progress.ItemID, progress.SeriesID, normalizedExternalIDs)
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     progress.MediaType,
		ID:            progress.ItemID,
		SeriesID:      progress.SeriesID,
		SeasonNumber:  progress.SeasonNumber,
		EpisodeNumber: progress.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
	progress.ID = identity.Key
	progress.MediaType = identity.MediaType
	progress.ItemID = identity.ID
	progress.ExternalIDs = normalizedExternalIDs
	if identity.MediaType == "episode" {
		progress.SeriesID = identity.SeriesID
		progress.SeasonNumber = identity.SeasonNumber
		progress.EpisodeNumber = identity.EpisodeNumber
	}
	return progress
}

func normalizeSeriesName(name string) string {
	trimmed := strings.TrimSpace(name)
	cleaned := strings.TrimSpace(seriesDisplayLabelRE.ReplaceAllString(trimmed, ""))
	if cleaned != "" {
		return cleaned
	}
	return trimmed
}

// mayMatchMediaIdentity is a cheap pre-filter so full identity resolution is
// skipped for rows that cannot match the target. Episodes with known but
// different season/episode numbers can only be equivalent through
// episode-scoped external IDs (absolute-numbering aliases); everything else is
// rejected without allocating.
func mayMatchMediaIdentity(mediaType string, seasonNumber, episodeNumber int, externalIDs map[string]string, target mediaidentity.Identity) bool {
	if mediaidentity.NormalizeMediaType(mediaType) != target.MediaType {
		return false
	}
	if target.MediaType != "episode" {
		return true
	}
	if episodeNumber <= 0 || target.EpisodeNumber <= 0 {
		return true
	}
	if seasonNumber == target.SeasonNumber && episodeNumber == target.EpisodeNumber {
		return true
	}
	return hasEpisodeScopedExternalIDs(externalIDs) && hasEpisodeScopedExternalIDs(target.ExternalIDs)
}

func hasEpisodeScopedExternalIDs(externalIDs map[string]string) bool {
	for key, value := range externalIDs {
		if value == "" {
			continue
		}
		if len(key) >= len("episode") && strings.EqualFold(key[:len("episode")], "episode") {
			return true
		}
	}
	return false
}

func watchHistoryItemMatchesIdentity(item models.WatchHistoryItem, target mediaidentity.Identity) bool {
	if !mayMatchMediaIdentity(item.MediaType, item.SeasonNumber, item.EpisodeNumber, item.ExternalIDs, target) {
		return false
	}
	externalIDs := storageIdentityExternalIDs(item.MediaType, item.ItemID, item.SeriesID, item.ExternalIDs)
	current := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     item.MediaType,
		ID:            item.ItemID,
		SeriesID:      item.SeriesID,
		SeasonNumber:  item.SeasonNumber,
		EpisodeNumber: item.EpisodeNumber,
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

func watchHistoryUpdateIdentity(update models.WatchHistoryUpdate) mediaidentity.Identity {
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

func bestWatchHistoryImportMatchLocked(perUser map[string]models.WatchHistoryItem, identity mediaidentity.Identity) (string, models.WatchHistoryItem, bool) {
	var bestKey string
	var best models.WatchHistoryItem
	found := false

	consider := func(key string, item models.WatchHistoryItem, force bool) {
		if mediaidentity.NormalizeMediaType(item.MediaType) != identity.MediaType {
			return
		}
		if identity.MediaType == "episode" && !sameEpisodeWatchHistoryImportSlot(item, identity) {
			return
		}
		if !force && !watchHistoryItemMatchesIdentity(item, identity) {
			return
		}
		if !found || preferWatchHistoryImportMatch(item, best) {
			bestKey = key
			best = item
			found = true
		}
	}

	if item, ok := perUser[identity.Key]; ok {
		consider(identity.Key, item, true)
	}
	for _, key := range identity.CandidateKeys {
		if key == identity.Key {
			continue
		}
		if item, ok := perUser[key]; ok {
			consider(key, item, true)
		}
	}
	for key, item := range perUser {
		consider(key, item, false)
	}
	if !found {
		return "", models.WatchHistoryItem{}, false
	}
	return bestKey, best, true
}

func sameEpisodeWatchHistoryImportSlot(item models.WatchHistoryItem, identity mediaidentity.Identity) bool {
	if identity.MediaType != "episode" {
		return true
	}
	if item.SeasonNumber <= 0 || item.EpisodeNumber <= 0 || identity.SeasonNumber <= 0 || identity.EpisodeNumber <= 0 {
		return true
	}
	return item.SeasonNumber == identity.SeasonNumber && item.EpisodeNumber == identity.EpisodeNumber
}
