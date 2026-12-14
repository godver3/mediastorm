package customlists

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
		ctx := context.Background()
		userIDs, err := s.store.CustomLists().ListUserIDs(ctx)
		if err != nil {
			return fmt.Errorf("load custom list user ids from db: %w", err)
		}
		s.data = make(map[string]*userCollection, len(userIDs))
		for _, userID := range userIDs {
			lists, err := s.store.CustomLists().ListByUser(ctx, userID)
			if err != nil {
				return fmt.Errorf("load custom lists for user %s from db: %w", userID, err)
			}
			collection := &userCollection{
				lists: make(map[string]models.CustomList, len(lists)),
				items: make(map[string]map[string]models.WatchlistItem),
			}
			for _, list := range lists {
				list.ItemCount = 0
				collection.lists[list.ID] = list
				items, err := s.store.CustomLists().GetItems(ctx, list.ID)
				if err != nil {
					return fmt.Errorf("load items for list %s from db: %w", list.ID, err)
				}
				byKey := make(map[string]models.WatchlistItem, len(items))
				for _, item := range items {
					item = normaliseItem(item)
					if existing, ok := byKey[item.Key()]; ok {
						item = mergeListItems(existing, item)
					}
					byKey[item.Key()] = item
				}
				collection.items[list.ID] = byKey
			}
			s.data[userID] = collection
		}
		return nil
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.data = make(map[string]*userCollection)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open custom lists: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("read custom lists: %w", err)
	}
	if len(data) == 0 {
		s.data = make(map[string]*userCollection)
		return nil
	}

	var persisted map[string]persistedUser
	if err := json.Unmarshal(data, &persisted); err != nil {
		return fmt.Errorf("decode custom lists: %w", err)
	}

	s.data = make(map[string]*userCollection, len(persisted))
	for userID, user := range persisted {
		userID = strings.TrimSpace(userID)
		if userID == "" {
			continue
		}
		collection := &userCollection{
			lists: make(map[string]models.CustomList, len(user.Lists)),
			items: make(map[string]map[string]models.WatchlistItem, len(user.Items)),
		}
		for _, list := range user.Lists {
			if strings.TrimSpace(list.ID) == "" {
				continue
			}
			if list.CreatedAt.IsZero() {
				list.CreatedAt = time.Now().UTC()
			}
			if list.UpdatedAt.IsZero() {
				list.UpdatedAt = list.CreatedAt
			}
			list.ItemCount = 0
			collection.lists[list.ID] = list
			if _, ok := collection.items[list.ID]; !ok {
				collection.items[list.ID] = make(map[string]models.WatchlistItem)
			}
		}
		for listID, items := range user.Items {
			listID = strings.TrimSpace(listID)
			if listID == "" {
				continue
			}
			byList := make(map[string]models.WatchlistItem, len(items))
			for _, item := range items {
				item = normaliseItem(item)
				if existing, ok := byList[item.Key()]; ok {
					item = mergeListItems(existing, item)
				}
				byList[item.Key()] = item
			}
			collection.items[listID] = byList
		}
		s.data[userID] = collection
	}

	return nil
}

func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	byUser := make(map[string]persistedUser, len(s.data))
	for userID, collection := range s.data {
		lists := make([]models.CustomList, 0, len(collection.lists))
		for _, list := range collection.lists {
			list.ItemCount = 0
			lists = append(lists, list)
		}
		sort.Slice(lists, func(i, j int) bool {
			if lists[i].CreatedAt.Equal(lists[j].CreatedAt) {
				return lists[i].ID < lists[j].ID
			}
			return lists[i].CreatedAt.Before(lists[j].CreatedAt)
		})

		items := make(map[string][]models.WatchlistItem, len(collection.items))
		for listID, byKey := range collection.items {
			listItems := make([]models.WatchlistItem, 0, len(byKey))
			for _, item := range byKey {
				listItems = append(listItems, item)
			}
			sort.Slice(listItems, func(i, j int) bool {
				if listItems[i].AddedAt.Equal(listItems[j].AddedAt) {
					return listItems[i].Key() < listItems[j].Key()
				}
				return listItems[i].AddedAt.Before(listItems[j].AddedAt)
			})
			items[listID] = listItems
		}

		byUser[userID] = persistedUser{
			Lists: lists,
			Items: items,
		}
	}

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create custom lists temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(byUser); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode custom lists: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync custom lists: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close custom lists temp file: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace custom lists file: %w", err)
	}
	return nil
}

// syncToDB writes the full in-memory custom lists state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		for userID, collection := range s.data {
			// Get existing DB lists for this user to detect deletes
			existing, err := tx.CustomLists().ListByUser(ctx, userID)
			if err != nil {
				return err
			}
			dbListIDs := make(map[string]bool, len(existing))
			for _, l := range existing {
				dbListIDs[l.ID] = true
			}

			// Upsert all in-memory lists and their items
			for listID, list := range collection.lists {
				cl := list
				if dbListIDs[listID] {
					if err := tx.CustomLists().UpdateList(ctx, &cl); err != nil {
						return err
					}
				} else {
					if err := tx.CustomLists().CreateList(ctx, userID, &cl); err != nil {
						return err
					}
				}
				delete(dbListIDs, listID)

				// Get existing items for this list to detect deletes
				existingItems, err := tx.CustomLists().GetItems(ctx, listID)
				if err != nil {
					return err
				}
				dbItemKeys := make(map[string]bool, len(existingItems))
				for _, item := range existingItems {
					dbItemKeys[item.Key()] = true
				}

				// Upsert all in-memory items
				for key, item := range collection.items[listID] {
					it := item
					if err := tx.CustomLists().UpsertItem(ctx, listID, &it); err != nil {
						return err
					}
					delete(dbItemKeys, key)
				}

				// Delete items removed from memory
				for key := range dbItemKeys {
					if err := tx.CustomLists().DeleteItem(ctx, listID, key); err != nil {
						return err
					}
				}
			}

			// Delete lists removed from memory (CASCADE will handle items)
			for listID := range dbListIDs {
				if err := tx.CustomLists().DeleteList(ctx, listID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Service) ensureUserLocked(userID string) *userCollection {
	user, ok := s.data[userID]
	if !ok {
		user = &userCollection{
			lists: make(map[string]models.CustomList),
			items: make(map[string]map[string]models.WatchlistItem),
		}
		s.data[userID] = user
	}
	return user
}

func normaliseItem(item models.WatchlistItem) models.WatchlistItem {
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   item.MediaType,
		ID:          item.ID,
		ExternalIDs: item.ExternalIDs,
	})
	item.MediaType = identity.MediaType
	item.ID = identity.ID
	item.ExternalIDs = identity.ExternalIDs
	if item.AddedAt.IsZero() {
		item.AddedAt = time.Now().UTC()
	}
	return item
}

// mergeListItems combines two normalized rows that resolved to the same
// identity, keeping the earliest AddedAt and filling gaps from the newer row.
func mergeListItems(base, incoming models.WatchlistItem) models.WatchlistItem {
	if base.Name == "" {
		base.Name = incoming.Name
	}
	if base.Overview == "" {
		base.Overview = incoming.Overview
	}
	if base.Year == 0 {
		base.Year = incoming.Year
	}
	if base.PosterURL == "" {
		base.PosterURL = incoming.PosterURL
	}
	if base.TextPosterURL == "" {
		base.TextPosterURL = incoming.TextPosterURL
	}
	if base.BackdropURL == "" {
		base.BackdropURL = incoming.BackdropURL
	}
	if base.RuntimeMinutes == 0 {
		base.RuntimeMinutes = incoming.RuntimeMinutes
	}
	if strings.TrimSpace(base.Status) == "" {
		base.Status = incoming.Status
	}
	if strings.TrimSpace(base.LifecycleStatus) == "" {
		base.LifecycleStatus = incoming.LifecycleStatus
	}
	if len(base.Genres) == 0 && len(incoming.Genres) > 0 {
		base.Genres = append([]string{}, incoming.Genres...)
	}
	if !incoming.AddedAt.IsZero() && (base.AddedAt.IsZero() || incoming.AddedAt.Before(base.AddedAt)) {
		base.AddedAt = incoming.AddedAt
	}
	base.ExternalIDs = mediaidentity.MergeExternalIDs(base.ExternalIDs, incoming.ExternalIDs)
	return normaliseItem(base)
}

// takeListItem finds and removes an existing row equivalent to the supplied
// identity, matching legacy provider-alias keys.
func takeListItem(byList map[string]models.WatchlistItem, identity mediaidentity.Identity) (models.WatchlistItem, bool) {
	for _, key := range identity.CandidateKeys {
		if item, ok := byList[key]; ok {
			delete(byList, key)
			return item, true
		}
	}
	for key, item := range byList {
		current := mediaidentity.Resolve(mediaidentity.Input{
			MediaType:   item.MediaType,
			ID:          item.ID,
			ExternalIDs: item.ExternalIDs,
		})
		if !mediaidentity.Equivalent(current, identity) {
			continue
		}
		delete(byList, key)
		return item, true
	}
	return models.WatchlistItem{}, false
}

func generateListID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("list-%d", time.Now().UTC().UnixNano())
	}
	return "list-" + hex.EncodeToString(b[:])
}
