package watchlist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"novastream/internal/datastore"
	"novastream/internal/mediaidentity"
	"novastream/models"
)

func (s *Service) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.useDB() {
		allItems, err := s.store.Watchlist().ListAll(context.Background())
		if err != nil {
			return fmt.Errorf("load watchlist from db: %w", err)
		}
		allTombstones, err := s.store.Watchlist().ListTombstonesAll(context.Background())
		if err != nil {
			return fmt.Errorf("load watchlist tombstones from db: %w", err)
		}
		s.items = make(map[string]map[string]models.WatchlistItem, len(allItems))
		for userID, items := range allItems {
			perUser := make(map[string]models.WatchlistItem, len(items))
			for _, item := range items {
				perUser[item.Key()] = item
			}
			s.items[userID] = perUser
		}
		s.tombstones = make(map[string]map[string]models.WatchlistTombstone, len(allTombstones))
		for userID, tombstones := range allTombstones {
			perUser := make(map[string]models.WatchlistTombstone, len(tombstones))
			for _, tombstone := range tombstones {
				normalised := normaliseTombstone(tombstone)
				perUser[normalised.Key()] = normalised
			}
			s.tombstones[userID] = perUser
		}
		return nil
	}

	s.tombstones = make(map[string]map[string]models.WatchlistTombstone)
	if err := s.loadTombstonesLocked(); err != nil {
		return err
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.items = make(map[string]map[string]models.WatchlistItem)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open watchlist: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("read watchlist: %w", err)
	}
	if len(data) == 0 {
		s.items = make(map[string]map[string]models.WatchlistItem)
		return nil
	}

	var multi map[string][]models.WatchlistItem
	if err := json.Unmarshal(data, &multi); err == nil {
		s.items = make(map[string]map[string]models.WatchlistItem, len(multi))
		for userID, items := range multi {
			userID = strings.TrimSpace(userID)
			if userID == "" {
				continue
			}
			perUser := make(map[string]models.WatchlistItem, len(items))
			for _, item := range items {
				normalised := normaliseItem(item)
				perUser[normalised.Key()] = normalised
			}
			s.items[userID] = perUser
		}
		return nil
	}

	var legacy []models.WatchlistItem
	if err := json.Unmarshal(data, &legacy); err != nil {
		return fmt.Errorf("decode watchlist: %w", err)
	}

	perUser := make(map[string]models.WatchlistItem, len(legacy))
	for _, item := range legacy {
		normalised := normaliseItem(item)
		perUser[normalised.Key()] = normalised
	}

	s.items = map[string]map[string]models.WatchlistItem{
		models.DefaultUserID: perUser,
	}

	return nil
}

func (s *Service) loadTombstonesLocked() error {
	if strings.TrimSpace(s.tombstonesPath) == "" {
		return nil
	}

	file, err := os.Open(s.tombstonesPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open watchlist tombstones: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("read watchlist tombstones: %w", err)
	}
	if len(data) == 0 {
		return nil
	}

	var multi map[string][]models.WatchlistTombstone
	if err := json.Unmarshal(data, &multi); err != nil {
		return fmt.Errorf("decode watchlist tombstones: %w", err)
	}
	for userID, tombstones := range multi {
		userID = strings.TrimSpace(userID)
		if userID == "" {
			continue
		}
		perUser := make(map[string]models.WatchlistTombstone, len(tombstones))
		for _, tombstone := range tombstones {
			normalised := normaliseTombstone(tombstone)
			perUser[normalised.Key()] = normalised
		}
		s.tombstones[userID] = perUser
	}
	return nil
}

func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	byUser := make(map[string][]models.WatchlistItem, len(s.items))
	for userID, collection := range s.items {
		items := make([]models.WatchlistItem, 0, len(collection))
		for _, item := range collection {
			items = append(items, item)
		}

		sort.Slice(items, func(i, j int) bool {
			if items[i].AddedAt.Equal(items[j].AddedAt) {
				return items[i].Key() < items[j].Key()
			}
			return items[i].AddedAt.Before(items[j].AddedAt)
		})

		byUser[userID] = items
	}

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create watchlist temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(byUser); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode watchlist: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync watchlist: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close watchlist temp file: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace watchlist file: %w", err)
	}

	return s.saveTombstonesLocked()
}

func (s *Service) saveTombstonesLocked() error {
	if strings.TrimSpace(s.tombstonesPath) == "" {
		return nil
	}

	byUser := make(map[string][]models.WatchlistTombstone, len(s.tombstones))
	for userID, collection := range s.tombstones {
		tombstones := make([]models.WatchlistTombstone, 0, len(collection))
		for _, tombstone := range collection {
			tombstones = append(tombstones, tombstone)
		}

		sort.Slice(tombstones, func(i, j int) bool {
			if tombstones[i].RemovedAt.Equal(tombstones[j].RemovedAt) {
				return tombstones[i].Key() < tombstones[j].Key()
			}
			return tombstones[i].RemovedAt.Before(tombstones[j].RemovedAt)
		})

		byUser[userID] = tombstones
	}

	tmp := s.tombstonesPath + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create watchlist tombstones temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(byUser); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode watchlist tombstones: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync watchlist tombstones: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close watchlist tombstones temp file: %w", err)
	}

	if err := os.Rename(tmp, s.tombstonesPath); err != nil {
		return fmt.Errorf("replace watchlist tombstones file: %w", err)
	}

	return nil
}

// syncToDB writes the full in-memory watchlist state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		// Get existing DB state to detect deletes
		existingAll, err := tx.Watchlist().ListAll(ctx)
		if err != nil {
			return err
		}

		// Build set of existing DB keys per user
		dbKeys := make(map[string]map[string]bool, len(existingAll))
		for userID, items := range existingAll {
			keys := make(map[string]bool, len(items))
			for _, item := range items {
				keys[item.Key()] = true
			}
			dbKeys[userID] = keys
		}

		// Upsert all in-memory items
		for userID, perUser := range s.items {
			items := make([]models.WatchlistItem, 0, len(perUser))
			for _, item := range perUser {
				items = append(items, item)
			}
			if err := tx.Watchlist().BulkUpsert(ctx, userID, items); err != nil {
				return err
			}

			// Remove keys that exist in DB but not in memory for this user
			if existing, ok := dbKeys[userID]; ok {
				for key := range existing {
					if _, inMem := perUser[key]; !inMem {
						if err := tx.Watchlist().Delete(ctx, userID, key); err != nil {
							return err
						}
					}
				}
			}
			delete(dbKeys, userID)
		}

		// Delete entire users that exist in DB but not in memory
		for userID := range dbKeys {
			if err := tx.Watchlist().DeleteByUser(ctx, userID); err != nil {
				return err
			}
		}

		existingTombstones, err := tx.Watchlist().ListTombstonesAll(ctx)
		if err != nil {
			return err
		}
		dbTombstoneKeys := make(map[string]map[string]bool, len(existingTombstones))
		for userID, tombstones := range existingTombstones {
			keys := make(map[string]bool, len(tombstones))
			for _, tombstone := range tombstones {
				keys[tombstone.Key()] = true
			}
			dbTombstoneKeys[userID] = keys
		}
		for userID, perUser := range s.tombstones {
			tombstones := make([]models.WatchlistTombstone, 0, len(perUser))
			for _, tombstone := range perUser {
				tombstones = append(tombstones, tombstone)
			}
			if err := tx.Watchlist().BulkUpsertTombstones(ctx, userID, tombstones); err != nil {
				return err
			}
			if existing, ok := dbTombstoneKeys[userID]; ok {
				for key := range existing {
					if _, inMem := perUser[key]; !inMem {
						if err := tx.Watchlist().DeleteTombstone(ctx, userID, key); err != nil {
							return err
						}
					}
				}
			}
			delete(dbTombstoneKeys, userID)
		}
		for userID := range dbTombstoneKeys {
			if err := tx.Watchlist().DeleteTombstonesByUser(ctx, userID); err != nil {
				return err
			}
		}

		return nil
	})
}

func (s *Service) ensureUserLocked(userID string) map[string]models.WatchlistItem {
	perUser, ok := s.items[userID]
	if !ok {
		perUser = make(map[string]models.WatchlistItem)
		s.items[userID] = perUser
	}
	return perUser
}

func (s *Service) ensureTombstonesLocked(userID string) map[string]models.WatchlistTombstone {
	perUser, ok := s.tombstones[userID]
	if !ok {
		perUser = make(map[string]models.WatchlistTombstone)
		s.tombstones[userID] = perUser
	}
	return perUser
}

func (s *Service) upsertTombstoneLocked(userID string, item models.WatchlistItem) {
	tombstone := normaliseTombstone(models.WatchlistTombstone{
		ID:          item.ID,
		MediaType:   item.MediaType,
		Name:        item.Name,
		Year:        item.Year,
		ExternalIDs: item.ExternalIDs,
		RemovedAt:   time.Now().UTC(),
	})
	perUser := s.ensureTombstonesLocked(userID)
	if existing, found := takeMergedTombstone(perUser, tombstone.MediaType, tombstone.ID, tombstone.ExternalIDs); found {
		tombstone = mergeTombstones(existing, tombstone)
	}
	perUser[tombstone.Key()] = tombstone
}

func (s *Service) isTombstonedLocked(userID, mediaType, canonicalID string, externalIDs map[string]string) bool {
	_, found := s.findTombstoneLocked(userID, mediaType, canonicalID, externalIDs)
	return found
}

func (s *Service) findTombstoneLocked(userID, mediaType, canonicalID string, externalIDs map[string]string) (models.WatchlistTombstone, bool) {
	perUser, ok := s.tombstones[userID]
	if !ok {
		return models.WatchlistTombstone{}, false
	}
	for _, key := range watchlistCandidateKeys(mediaType, canonicalID, externalIDs) {
		if tombstone, exists := perUser[key]; exists {
			return tombstone, true
		}
	}
	for _, tombstone := range perUser {
		if tombstoneMatchesIdentifier(tombstone, mediaType, canonicalID, externalIDs) {
			return tombstone, true
		}
	}
	return models.WatchlistTombstone{}, false
}

func (s *Service) clearTombstonesLocked(userID, mediaType, canonicalID string, externalIDs map[string]string) {
	perUser, ok := s.tombstones[userID]
	if !ok {
		return
	}
	for _, key := range watchlistCandidateKeys(mediaType, canonicalID, externalIDs) {
		delete(perUser, key)
	}
	for key, tombstone := range perUser {
		if tombstoneMatchesIdentifier(tombstone, mediaType, canonicalID, externalIDs) {
			delete(perUser, key)
		}
	}
	if len(perUser) == 0 {
		delete(s.tombstones, userID)
	}
}

func normaliseItem(item models.WatchlistItem) models.WatchlistItem {
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   item.MediaType,
		ID:          item.ID,
		ExternalIDs: item.ExternalIDs,
	})
	item.MediaType = identity.MediaType
	item.ExternalIDs = identity.ExternalIDs
	item.ID = identity.ID
	if item.AddedAt.IsZero() {
		item.AddedAt = time.Now().UTC()
	}
	return item
}

func normaliseTombstone(tombstone models.WatchlistTombstone) models.WatchlistTombstone {
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   tombstone.MediaType,
		ID:          tombstone.ID,
		ExternalIDs: tombstone.ExternalIDs,
	})
	tombstone.MediaType = identity.MediaType
	tombstone.ExternalIDs = identity.ExternalIDs
	tombstone.ID = identity.ID
	if tombstone.RemovedAt.IsZero() {
		tombstone.RemovedAt = time.Now().UTC()
	}
	return tombstone
}
