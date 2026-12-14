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

	"novastream/internal/datastore"
	"novastream/models"
)

func (s *Service) loadPlaybackProgress() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpAllWatchStateRevisionsLocked()

	if s.useDB() {
		loadStarted := time.Now()
		ctx := context.Background()
		queryStarted := time.Now()
		allItems, err := s.store.PlaybackProgress().ListAll(ctx)
		if err != nil {
			return fmt.Errorf("load playback progress from db: %w", err)
		}
		queryDuration := time.Since(queryStarted)
		processingStarted := time.Now()
		s.playbackProgress = make(map[string]map[string]models.PlaybackProgress, len(allItems))
		persisted := make(map[historyPersistenceKey][sha256.Size]byte)
		rowCount := 0
		for userID, items := range allItems {
			rowCount += len(items)
			perUser := make(map[string]models.PlaybackProgress, len(items))
			for _, item := range items {
				fingerprint, err := playbackProgressPersistenceFingerprint(item)
				if err != nil {
					return fmt.Errorf("snapshot loaded playback progress item %s: %w", item.ID, err)
				}
				persisted[historyPersistenceKey{userID: userID, itemID: item.ID}] = fingerprint
				item = normalizePlaybackProgressItem(item)
				key := item.ID
				perUser[key] = item
			}
			s.playbackProgress[userID] = perUser
		}
		s.persistedPlaybackProgress = persisted
		staleMarkersRemoved := 0
		for _, perUser := range s.playbackProgress {
			staleMarkersRemoved += clearSupersededSeriesHiddenMarkersFromStoredProgress(perUser)
		}
		if staleMarkersRemoved > 0 {
			if err := s.syncProgressToDBContext(ctx); err != nil {
				return fmt.Errorf("remove stale playback-progress hide markers: %w", err)
			}
			log.Printf("[history] removed %d stale hidden marker(s) during startup load", staleMarkersRemoved)
		}
		log.Printf("[history] Startup load completed table=playback_progress rows=%d users=%d query=%s processing=%s total=%s",
			rowCount, len(allItems), queryDuration, time.Since(processingStarted), time.Since(loadStarted))
		return nil
	}

	file, err := os.Open(s.playbackProgressPath)
	if errors.Is(err, os.ErrNotExist) {
		s.playbackProgress = make(map[string]map[string]models.PlaybackProgress)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open playback progress: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("read playback progress: %w", err)
	}
	if len(data) == 0 {
		s.playbackProgress = make(map[string]map[string]models.PlaybackProgress)
		return nil
	}

	// Load as map[userID][]PlaybackProgress
	var loaded map[string][]models.PlaybackProgress
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("decode playback progress: %w", err)
	}

	s.playbackProgress = make(map[string]map[string]models.PlaybackProgress)
	needsSave := false
	for userID, items := range loaded {
		userID = strings.TrimSpace(userID)
		if userID == "" {
			continue
		}
		perUser := make(map[string]models.PlaybackProgress, len(items))
		for _, item := range items {
			// Normalize itemID and ID to lowercase for consistent key matching
			normalizedItemID := strings.ToLower(item.ItemID)
			normalizedID := strings.ToLower(item.ID)
			if item.ItemID != normalizedItemID || item.ID != normalizedID {
				needsSave = true
				item.ItemID = normalizedItemID
				item.ID = normalizedID
			}

			normalized := normalizePlaybackProgressItem(item)
			if normalized.ID != item.ID || normalized.ItemID != item.ItemID || normalized.SeriesID != item.SeriesID {
				needsSave = true
			}
			item = normalized
			key := item.ID
			// If duplicate exists, keep the most recent one
			if existing, exists := perUser[key]; exists {
				if item.UpdatedAt.After(existing.UpdatedAt) {
					perUser[key] = item
				}
				needsSave = true
			} else {
				perUser[key] = item
			}
		}
		s.playbackProgress[userID] = perUser
	}
	for _, perUser := range s.playbackProgress {
		if clearSupersededSeriesHiddenMarkersFromStoredProgress(perUser) > 0 {
			needsSave = true
		}
	}

	// Save if we normalized any keys or merged duplicates
	if needsSave {
		if err := s.savePlaybackProgressLocked(); err != nil {
			log.Printf("[history] warning: failed to save normalized playback progress: %v", err)
		} else {
			log.Printf("[history] normalized playback progress keys to lowercase")
		}
	}

	return nil
}

func (s *Service) savePlaybackProgressLocked() error {
	return s.savePlaybackProgressLockedContext(context.Background())
}

func (s *Service) savePlaybackProgressLockedContext(ctx context.Context) error {
	if s.useDB() {
		return s.syncProgressToDBContext(ctx)
	}

	// Convert to array format for storage
	toSave := make(map[string][]models.PlaybackProgress)
	for userID, perUser := range s.playbackProgress {
		items := make([]models.PlaybackProgress, 0, len(perUser))
		for _, item := range perUser {
			items = append(items, item)
		}
		// Sort by most recently updated
		sort.Slice(items, func(i, j int) bool {
			if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
				return items[i].ID < items[j].ID
			}
			return items[i].UpdatedAt.After(items[j].UpdatedAt)
		})
		toSave[userID] = items
	}

	data, err := json.MarshalIndent(toSave, "", "  ")
	if err != nil {
		return fmt.Errorf("encode playback progress: %w", err)
	}

	if err := writeFileAtomic(s.playbackProgressPath, data, 0o644); err != nil {
		return fmt.Errorf("write playback progress: %w", err)
	}

	return nil
}

func watchHistoryPersistenceFingerprint(item models.WatchHistoryItem) ([sha256.Size]byte, error) {
	data, err := json.Marshal(item)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(data), nil
}

func playbackProgressPersistenceFingerprint(item models.PlaybackProgress) ([sha256.Size]byte, error) {
	// Runtime playback-control fields are deliberately excluded because the
	// PostgreSQL repository does not persist them.
	item.IsBuffering = false
	item.AllowedToContinue = nil
	item.MigrationRequested = false
	item.MigrationReason = ""
	item.MigrationPreparationRequested = false
	item.MigrationPreparationReason = ""

	data, err := json.Marshal(item)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(data), nil
}

func watchHistoryPersistenceFingerprints(items map[string]map[string]models.WatchHistoryItem) (map[historyPersistenceKey][sha256.Size]byte, error) {
	out := make(map[historyPersistenceKey][sha256.Size]byte)
	for userID, perUser := range items {
		for itemID, item := range perUser {
			fingerprint, err := watchHistoryPersistenceFingerprint(item)
			if err != nil {
				return nil, err
			}
			out[historyPersistenceKey{userID: userID, itemID: itemID}] = fingerprint
		}
	}
	return out, nil
}

func playbackProgressPersistenceFingerprints(items map[string]map[string]models.PlaybackProgress) (map[historyPersistenceKey][sha256.Size]byte, error) {
	out := make(map[historyPersistenceKey][sha256.Size]byte)
	for userID, perUser := range items {
		for itemID, item := range perUser {
			fingerprint, err := playbackProgressPersistenceFingerprint(item)
			if err != nil {
				return nil, err
			}
			out[historyPersistenceKey{userID: userID, itemID: itemID}] = fingerprint
		}
	}
	return out, nil
}

func planWatchHistoryPersistence(
	current map[string]map[string]models.WatchHistoryItem,
	persisted map[historyPersistenceKey][sha256.Size]byte,
) ([]watchHistoryPersistenceUpsert, []historyPersistenceKey, error) {
	seen := make(map[historyPersistenceKey]struct{})
	var upserts []watchHistoryPersistenceUpsert
	for userID, perUser := range current {
		for itemID, item := range perUser {
			key := historyPersistenceKey{userID: userID, itemID: itemID}
			seen[key] = struct{}{}
			fingerprint, err := watchHistoryPersistenceFingerprint(item)
			if err != nil {
				return nil, nil, err
			}
			if previous, ok := persisted[key]; ok && previous == fingerprint {
				continue
			}
			upserts = append(upserts, watchHistoryPersistenceUpsert{
				key: key, item: item, fingerprint: fingerprint,
			})
		}
	}

	var deletes []historyPersistenceKey
	for key := range persisted {
		if _, ok := seen[key]; !ok {
			deletes = append(deletes, key)
		}
	}
	return upserts, deletes, nil
}

func planPlaybackProgressPersistence(
	current map[string]map[string]models.PlaybackProgress,
	persisted map[historyPersistenceKey][sha256.Size]byte,
) ([]playbackProgressPersistenceUpsert, []historyPersistenceKey, error) {
	seen := make(map[historyPersistenceKey]struct{})
	var upserts []playbackProgressPersistenceUpsert
	for userID, perUser := range current {
		for itemID, item := range perUser {
			key := historyPersistenceKey{userID: userID, itemID: itemID}
			seen[key] = struct{}{}
			fingerprint, err := playbackProgressPersistenceFingerprint(item)
			if err != nil {
				return nil, nil, err
			}
			if previous, ok := persisted[key]; ok && previous == fingerprint {
				continue
			}
			upserts = append(upserts, playbackProgressPersistenceUpsert{
				key: key, item: item, fingerprint: fingerprint,
			})
		}
	}

	var deletes []historyPersistenceKey
	for key := range persisted {
		if _, ok := seen[key]; !ok {
			deletes = append(deletes, key)
		}
	}
	return upserts, deletes, nil
}

// syncWatchedToDB writes only changed and deleted watch-history rows.
func (s *Service) syncWatchedToDB() error {
	ctx := context.Background()
	upserts, deletes, err := planWatchHistoryPersistence(s.watchHistory, s.persistedWatchHistory)
	if err != nil {
		return fmt.Errorf("plan watch history persistence: %w", err)
	}
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}

	if err := s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		for i := range upserts {
			change := &upserts[i]
			if err := tx.WatchHistory().Upsert(ctx, change.key.userID, &change.item); err != nil {
				return err
			}
		}
		for _, key := range deletes {
			if err := tx.WatchHistory().Delete(ctx, key.userID, key.itemID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if s.persistedWatchHistory == nil {
		s.persistedWatchHistory = make(map[historyPersistenceKey][sha256.Size]byte)
	}
	for _, change := range upserts {
		s.persistedWatchHistory[change.key] = change.fingerprint
	}
	for _, key := range deletes {
		delete(s.persistedWatchHistory, key)
	}
	return nil
}

func (s *Service) syncProgressToDBContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	upserts, deletes, err := planPlaybackProgressPersistence(s.playbackProgress, s.persistedPlaybackProgress)
	if err != nil {
		return fmt.Errorf("plan playback progress persistence: %w", err)
	}
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}

	if err := s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		for i := range upserts {
			change := &upserts[i]
			if err := tx.PlaybackProgress().Upsert(ctx, change.key.userID, &change.item); err != nil {
				return err
			}
		}
		for _, key := range deletes {
			if err := tx.PlaybackProgress().Delete(ctx, key.userID, key.itemID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if s.persistedPlaybackProgress == nil {
		s.persistedPlaybackProgress = make(map[historyPersistenceKey][sha256.Size]byte)
	}
	for _, change := range upserts {
		s.persistedPlaybackProgress[change.key] = change.fingerprint
	}
	for _, key := range deletes {
		delete(s.persistedPlaybackProgress, key)
	}
	return nil
}

// activeProgressTTL bounds how long a heartbeat lingers in activePlaybackProgress
// after the last update. It must exceed the dashboard's own heartbeat-ended
// threshold so the dashboard, not this map, decides when a stream has stopped.
const activeProgressTTL = 2 * time.Minute

// recordActiveProgressLocked stores the latest heartbeat for an item in the
// active-progress map. Callers must hold s.mu.
func (s *Service) recordActiveProgressLocked(userID string, progress models.PlaybackProgress) {
	if s.activePlaybackProgress == nil {
		s.activePlaybackProgress = make(map[string]map[string]models.PlaybackProgress)
	}
	perUser, ok := s.activePlaybackProgress[userID]
	if !ok {
		perUser = make(map[string]models.PlaybackProgress)
		s.activePlaybackProgress[userID] = perUser
	}
	perUser[progress.ID] = progress
}

// ListAllPlaybackProgress returns playback progress for the active-stream
// dashboard. Live heartbeats (activePlaybackProgress) are overlaid on the stored
// progress so position keeps advancing past the 90% auto-watched threshold,
// which clears the underlying row. This method is the dashboard feed only;
// continue-watching uses GetContinueWatching.
func (s *Service) ListAllPlaybackProgress() map[string][]models.PlaybackProgress {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	merged := make(map[string]map[string]models.PlaybackProgress)
	for userID, perUser := range s.playbackProgress {
		for _, progress := range perUser {
			// Only include items that haven't been hidden from continue watching
			if progress.HiddenFromContinueWatching {
				continue
			}
			if merged[userID] == nil {
				merged[userID] = make(map[string]models.PlaybackProgress)
			}
			merged[userID][progress.ID] = progress
		}
	}

	// Overlay fresher live heartbeats, pruning stale entries as we go.
	for userID, perUser := range s.activePlaybackProgress {
		for key, progress := range perUser {
			if now.Sub(progress.UpdatedAt) > activeProgressTTL {
				delete(perUser, key)
				continue
			}
			if merged[userID] == nil {
				merged[userID] = make(map[string]models.PlaybackProgress)
			}
			merged[userID][progress.ID] = progress
		}
		if len(perUser) == 0 {
			delete(s.activePlaybackProgress, userID)
		}
	}

	result := make(map[string][]models.PlaybackProgress, len(merged))
	for userID, perUser := range merged {
		items := make([]models.PlaybackProgress, 0, len(perUser))
		for _, progress := range perUser {
			items = append(items, progress)
		}
		if len(items) > 0 {
			result[userID] = items
		}
	}
	return result
}
