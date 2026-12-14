package watchlist

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/internal/datastore"
	"novastream/internal/mediaidentity"
	"novastream/models"
)

var (
	ErrStorageDirRequired = errors.New("storage directory not provided")
	ErrUserIDRequired     = errors.New("user id is required")
	ErrIDRequired         = errors.New("id is required")
	ErrMediaTypeRequired  = errors.New("media type is required")
	ErrIdentifierRequired = errors.New("id and media type are required")
	ErrTombstoned         = errors.New("watchlist item was explicitly removed")
)

// Service manages persistence and retrieval of user watchlist items.
type Service struct {
	mu             sync.RWMutex
	path           string
	tombstonesPath string
	store          *datastore.DataStore
	items          map[string]map[string]models.WatchlistItem
	tombstones     map[string]map[string]models.WatchlistTombstone
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

// NewServiceWithStore creates a watchlist service backed by PostgreSQL.
func NewServiceWithStore(store *datastore.DataStore) (*Service, error) {
	svc := &Service{
		store:      store,
		items:      make(map[string]map[string]models.WatchlistItem),
		tombstones: make(map[string]map[string]models.WatchlistTombstone),
	}
	if err := svc.load(); err != nil {
		return nil, err
	}
	return svc, nil
}

// NewService creates a watchlist service storing data inside the provided directory.
func NewService(storageDir string) (*Service, error) {
	if strings.TrimSpace(storageDir) == "" {
		return nil, ErrStorageDirRequired
	}

	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create watchlist dir: %w", err)
	}

	svc := &Service{
		path:           filepath.Join(storageDir, "watchlist.json"),
		tombstonesPath: filepath.Join(storageDir, "watchlist_tombstones.json"),
		items:          make(map[string]map[string]models.WatchlistItem),
		tombstones:     make(map[string]map[string]models.WatchlistTombstone),
	}

	if err := svc.load(); err != nil {
		return nil, err
	}

	return svc, nil
}

// List returns all watchlist items sorted by most recent additions first.
func (s *Service) List(userID string) ([]models.WatchlistItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	items := make([]models.WatchlistItem, 0)
	if perUser, ok := s.items[userID]; ok {
		items = make([]models.WatchlistItem, 0, len(perUser))
		for _, item := range perUser {
			items = append(items, item)
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].AddedAt.Equal(items[j].AddedAt) {
			return items[i].Key() < items[j].Key()
		}
		return items[i].AddedAt.After(items[j].AddedAt)
	})

	return items, nil
}

// Contains reports whether the profile's watchlist holds the title, matching
// the same equivalent identities (canonical ID, TMDB/TVDB/IMDB forms) that
// AddOrUpdate merges on, so clients never compare ID strings themselves.
func (s *Service) Contains(userID, mediaType, id string, externalIDs map[string]string) bool {
	userID = strings.TrimSpace(userID)
	mediaType = mediaidentity.NormalizeMediaType(mediaType)
	externalIDs = normaliseExternalIDs(externalIDs)
	if userID == "" || mediaType == "" || (strings.TrimSpace(id) == "" && len(externalIDs) == 0) {
		return false
	}
	canonicalID := canonicalWatchlistID(mediaType, id, externalIDs)

	s.mu.RLock()
	defer s.mu.RUnlock()

	perUser := s.items[userID]
	if len(perUser) == 0 {
		return false
	}
	for _, key := range watchlistCandidateKeys(mediaType, canonicalID, externalIDs) {
		if _, ok := perUser[key]; ok {
			return true
		}
	}
	for _, existing := range perUser {
		// The second check is Remove's: a bare ID matches any stored variant.
		if watchlistItemsEquivalent(mediaType, canonicalID, externalIDs, existing) ||
			watchlistItemMatchesIdentifier(existing, mediaType, id) {
			return true
		}
	}
	return false
}

// RemovedSince reports whether the user explicitly removed the title from
// their watchlist after the given time. Bidirectional syncs use it to push
// local removals to the remote list instead of treating them as unseen items.
func (s *Service) RemovedSince(userID, mediaType, id string, externalIDs map[string]string, since time.Time) bool {
	userID = strings.TrimSpace(userID)
	mediaType = mediaidentity.NormalizeMediaType(mediaType)
	externalIDs = normaliseExternalIDs(externalIDs)
	if userID == "" || mediaType == "" || (strings.TrimSpace(id) == "" && len(externalIDs) == 0) {
		return false
	}
	canonicalID := canonicalWatchlistID(mediaType, id, externalIDs)

	s.mu.RLock()
	defer s.mu.RUnlock()

	tombstone, found := s.findTombstoneLocked(userID, mediaType, canonicalID, externalIDs)
	return found && tombstone.RemovedAt.After(since)
}

// Clear removes every profile's watchlist and sync tombstones, returning the
// number of visible watchlist entries removed.
func (s *Service) Clear() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := 0
	for _, perUser := range s.items {
		count += len(perUser)
	}
	previousItems := s.items
	previousTombstones := s.tombstones
	s.items = make(map[string]map[string]models.WatchlistItem)
	s.tombstones = make(map[string]map[string]models.WatchlistTombstone)
	if err := s.saveLocked(); err != nil {
		s.items = previousItems
		s.tombstones = previousTombstones
		return 0, err
	}
	return count, nil
}

// AddOrUpdate inserts a new item or updates metadata for an existing one.
func (s *Service) AddOrUpdate(userID string, input models.WatchlistUpsert) (models.WatchlistItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.WatchlistItem{}, ErrUserIDRequired
	}

	if strings.TrimSpace(input.ID) == "" {
		return models.WatchlistItem{}, ErrIDRequired
	}
	if strings.TrimSpace(input.MediaType) == "" {
		return models.WatchlistItem{}, ErrMediaTypeRequired
	}

	mediaType := mediaidentity.NormalizeMediaType(input.MediaType)
	input.MediaType = mediaType
	input.ExternalIDs = normaliseExternalIDs(input.ExternalIDs)
	input.ID = canonicalWatchlistID(mediaType, input.ID, input.ExternalIDs)
	s.mu.Lock()
	defer s.mu.Unlock()

	perUser := s.ensureUserLocked(userID)
	item, exists := s.takeMergedItemLocked(perUser, mediaType, input.ID, input.ExternalIDs)

	if !exists {
		if strings.TrimSpace(input.SyncSource) != "" && s.isTombstonedLocked(userID, mediaType, input.ID, input.ExternalIDs) {
			return models.WatchlistItem{}, ErrTombstoned
		}
		item = models.WatchlistItem{
			ID:        input.ID,
			MediaType: mediaType,
			AddedAt:   time.Now().UTC(),
		}
	}
	if strings.TrimSpace(input.SyncSource) == "" {
		s.clearTombstonesLocked(userID, mediaType, input.ID, input.ExternalIDs)
	}

	item.MediaType = mediaType

	if strings.TrimSpace(input.Name) != "" {
		item.Name = input.Name
	}
	if input.Overview != "" {
		item.Overview = input.Overview
	}
	if input.Year != 0 {
		item.Year = input.Year
	}
	if strings.TrimSpace(input.PosterURL) != "" {
		item.PosterURL = input.PosterURL
	}
	if strings.TrimSpace(input.TextPosterURL) != "" {
		item.TextPosterURL = input.TextPosterURL
	}
	if strings.TrimSpace(input.BackdropURL) != "" {
		item.BackdropURL = input.BackdropURL
	}
	if input.ExternalIDs != nil {
		if len(input.ExternalIDs) == 0 {
			item.ExternalIDs = nil
		} else {
			copyIDs := make(map[string]string, len(input.ExternalIDs))
			for k, v := range input.ExternalIDs {
				copyIDs[k] = v
			}
			item.ExternalIDs = mergeStringMaps(item.ExternalIDs, copyIDs)
		}
	}
	if len(input.Genres) > 0 {
		item.Genres = append([]string{}, input.Genres...)
	}
	if input.RuntimeMinutes != 0 {
		item.RuntimeMinutes = input.RuntimeMinutes
	}
	if strings.TrimSpace(input.Status) != "" {
		item.Status = input.Status
	}
	if strings.TrimSpace(input.LifecycleStatus) != "" {
		item.LifecycleStatus = input.LifecycleStatus
	}

	// Update sync tracking fields if provided
	if strings.TrimSpace(input.SyncSource) != "" {
		item.SyncSource = input.SyncSource
	}
	if input.SyncedAt != nil {
		item.SyncedAt = input.SyncedAt
	}
	item.ID = canonicalWatchlistID(mediaType, input.ID, item.ExternalIDs)
	key := item.Key()

	perUser[key] = item

	if err := s.saveLocked(); err != nil {
		return models.WatchlistItem{}, err
	}

	return item, nil
}

// UpdateState is deprecated - watch status is now tracked separately via the history service.
// This method is kept for backwards compatibility but does nothing.
func (s *Service) UpdateState(userID, mediaType, id string, watched *bool, progress interface{}) (models.WatchlistItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.WatchlistItem{}, ErrUserIDRequired
	}

	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || strings.TrimSpace(id) == "" {
		return models.WatchlistItem{}, ErrIdentifierRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	perUser := s.ensureUserLocked(userID)

	var item models.WatchlistItem
	exists := false
	for _, key := range watchlistCandidateKeys(mediaType, id, nil) {
		if existing, ok := perUser[key]; ok {
			item = existing
			exists = true
			break
		}
	}
	if !exists {
		for _, existing := range perUser {
			if !watchlistItemMatchesIdentifier(existing, mediaType, id) {
				continue
			}
			item = existing
			exists = true
			break
		}
	}
	if !exists {
		return models.WatchlistItem{}, os.ErrNotExist
	}

	// Watch status is now tracked separately - this method does nothing but return the item
	return item, nil
}

// Remove deletes an item from the watchlist.
func (s *Service) Remove(userID, mediaType, id string) (bool, error) {
	return s.remove(userID, mediaType, id, true)
}

// RemoveSynced deletes an item as part of sync reconciliation without creating
// a user-removal tombstone.
func (s *Service) RemoveSynced(userID, mediaType, id string) (bool, error) {
	return s.remove(userID, mediaType, id, false)
}

func (s *Service) remove(userID, mediaType, id string, tombstone bool) (bool, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false, ErrUserIDRequired
	}

	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || strings.TrimSpace(id) == "" {
		return false, ErrIdentifierRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	perUser := s.ensureUserLocked(userID)

	removed := false
	var removedItem models.WatchlistItem
	for _, key := range watchlistCandidateKeys(mediaType, id, nil) {
		if existing, exists := perUser[key]; exists {
			removedItem = mergeWatchlistItems(removedItem, existing)
			delete(perUser, key)
			removed = true
		}
	}
	for key, existing := range perUser {
		if !watchlistItemMatchesIdentifier(existing, mediaType, id) {
			continue
		}
		removedItem = mergeWatchlistItems(removedItem, existing)
		delete(perUser, key)
		removed = true
	}
	if !removed {
		return false, nil
	}
	if tombstone {
		s.upsertTombstoneLocked(userID, removedItem)
	}

	if err := s.saveLocked(); err != nil {
		return false, err
	}

	return true, nil
}
