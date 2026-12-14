package customlists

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
	ErrListNameRequired   = errors.New("list name is required")
	ErrListIDRequired     = errors.New("list id is required")
	ErrIDRequired         = errors.New("id is required")
	ErrMediaTypeRequired  = errors.New("media type is required")
	ErrIdentifierRequired = errors.New("id and media type are required")
)

type persistedUser struct {
	Lists []models.CustomList               `json:"lists"`
	Items map[string][]models.WatchlistItem `json:"items,omitempty"` // listID -> items
}

type userCollection struct {
	lists map[string]models.CustomList
	items map[string]map[string]models.WatchlistItem // listID -> (mediaType:id -> item)
}

// Service manages persistence and retrieval of user custom lists.
type Service struct {
	mu    sync.RWMutex
	path  string
	store *datastore.DataStore
	data  map[string]*userCollection
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

// NewServiceWithStore creates a custom lists service backed by PostgreSQL.
func NewServiceWithStore(store *datastore.DataStore) (*Service, error) {
	svc := &Service{
		store: store,
		data:  make(map[string]*userCollection),
	}
	if err := svc.load(); err != nil {
		return nil, err
	}
	return svc, nil
}

func NewService(storageDir string) (*Service, error) {
	if strings.TrimSpace(storageDir) == "" {
		return nil, ErrStorageDirRequired
	}

	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create custom lists dir: %w", err)
	}

	svc := &Service{
		path: filepath.Join(storageDir, "custom_lists.json"),
		data: make(map[string]*userCollection),
	}
	if err := svc.load(); err != nil {
		return nil, err
	}
	return svc, nil
}

func (s *Service) ListLists(userID string) ([]models.CustomList, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	user := s.data[userID]
	if user == nil {
		return []models.CustomList{}, nil
	}

	lists := make([]models.CustomList, 0, len(user.lists))
	for _, list := range user.lists {
		list.ItemCount = len(user.items[list.ID])
		lists = append(lists, list)
	}

	sort.Slice(lists, func(i, j int) bool {
		if lists[i].UpdatedAt.Equal(lists[j].UpdatedAt) {
			return lists[i].ID < lists[j].ID
		}
		return lists[i].UpdatedAt.After(lists[j].UpdatedAt)
	})

	return lists, nil
}

func (s *Service) CreateList(userID, name string) (models.CustomList, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.CustomList{}, ErrUserIDRequired
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return models.CustomList{}, ErrListNameRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user := s.ensureUserLocked(userID)
	now := time.Now().UTC()
	list := models.CustomList{
		ID:        generateListID(),
		Name:      name,
		CreatedAt: now,
		UpdatedAt: now,
	}

	user.lists[list.ID] = list
	user.items[list.ID] = make(map[string]models.WatchlistItem)

	if err := s.saveLocked(); err != nil {
		return models.CustomList{}, err
	}

	return list, nil
}

func (s *Service) RenameList(userID, listID, name string) (models.CustomList, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.CustomList{}, ErrUserIDRequired
	}
	listID = strings.TrimSpace(listID)
	if listID == "" {
		return models.CustomList{}, ErrListIDRequired
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return models.CustomList{}, ErrListNameRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user := s.ensureUserLocked(userID)
	list, ok := user.lists[listID]
	if !ok {
		return models.CustomList{}, os.ErrNotExist
	}

	list.Name = name
	list.UpdatedAt = time.Now().UTC()
	user.lists[listID] = list

	if err := s.saveLocked(); err != nil {
		return models.CustomList{}, err
	}

	list.ItemCount = len(user.items[listID])
	return list, nil
}

func (s *Service) DeleteList(userID, listID string) (bool, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false, ErrUserIDRequired
	}
	listID = strings.TrimSpace(listID)
	if listID == "" {
		return false, ErrListIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user := s.ensureUserLocked(userID)
	if _, ok := user.lists[listID]; !ok {
		return false, nil
	}

	delete(user.lists, listID)
	delete(user.items, listID)

	if err := s.saveLocked(); err != nil {
		return false, err
	}

	return true, nil
}

func (s *Service) ListItems(userID, listID string) ([]models.WatchlistItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}
	listID = strings.TrimSpace(listID)
	if listID == "" {
		return nil, ErrListIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	user := s.data[userID]
	if user == nil {
		return nil, os.ErrNotExist
	}
	if _, ok := user.lists[listID]; !ok {
		return nil, os.ErrNotExist
	}

	byList := user.items[listID]
	items := make([]models.WatchlistItem, 0, len(byList))
	for _, item := range byList {
		items = append(items, item)
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].AddedAt.Equal(items[j].AddedAt) {
			return items[i].Key() < items[j].Key()
		}
		return items[i].AddedAt.After(items[j].AddedAt)
	})

	return items, nil
}

func (s *Service) AddItem(userID, listID string, input models.WatchlistUpsert) (models.WatchlistItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.WatchlistItem{}, ErrUserIDRequired
	}
	listID = strings.TrimSpace(listID)
	if listID == "" {
		return models.WatchlistItem{}, ErrListIDRequired
	}
	if strings.TrimSpace(input.ID) == "" {
		return models.WatchlistItem{}, ErrIDRequired
	}
	if strings.TrimSpace(input.MediaType) == "" {
		return models.WatchlistItem{}, ErrMediaTypeRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user := s.ensureUserLocked(userID)
	list, ok := user.lists[listID]
	if !ok {
		return models.WatchlistItem{}, os.ErrNotExist
	}

	byList, ok := user.items[listID]
	if !ok {
		byList = make(map[string]models.WatchlistItem)
		user.items[listID] = byList
	}

	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   input.MediaType,
		ID:          input.ID,
		ExternalIDs: input.ExternalIDs,
	})
	item, exists := takeListItem(byList, identity)
	if !exists {
		item = models.WatchlistItem{
			ID:        identity.ID,
			MediaType: identity.MediaType,
			AddedAt:   time.Now().UTC(),
		}
	}

	item.ID = identity.ID
	item.MediaType = identity.MediaType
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
		item.ExternalIDs = mediaidentity.MergeExternalIDs(input.ExternalIDs, item.ExternalIDs)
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

	item = normaliseItem(item)
	byList[item.Key()] = item
	list.UpdatedAt = time.Now().UTC()
	user.lists[listID] = list

	if err := s.saveLocked(); err != nil {
		return models.WatchlistItem{}, err
	}

	return item, nil
}

func (s *Service) RemoveItem(userID, listID, mediaType, id string) (bool, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false, ErrUserIDRequired
	}
	listID = strings.TrimSpace(listID)
	if listID == "" {
		return false, ErrListIDRequired
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || strings.TrimSpace(id) == "" {
		return false, ErrIdentifierRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user := s.ensureUserLocked(userID)
	list, ok := user.lists[listID]
	if !ok {
		return false, os.ErrNotExist
	}

	byList := user.items[listID]
	if byList == nil {
		return false, nil
	}

	identity := mediaidentity.Resolve(mediaidentity.Input{MediaType: mediaType, ID: id})
	removed := false
	for _, key := range identity.CandidateKeys {
		if _, exists := byList[key]; exists {
			delete(byList, key)
			removed = true
		}
	}
	if !removed {
		targetKey := identity.Key
		for key, item := range byList {
			current := mediaidentity.Resolve(mediaidentity.Input{
				MediaType:   item.MediaType,
				ID:          item.ID,
				ExternalIDs: item.ExternalIDs,
			})
			for _, candidate := range current.CandidateKeys {
				if candidate == targetKey {
					delete(byList, key)
					removed = true
					break
				}
			}
		}
	}
	if !removed {
		return false, nil
	}

	list.UpdatedAt = time.Now().UTC()
	user.lists[listID] = list

	if err := s.saveLocked(); err != nil {
		return false, err
	}

	return true, nil
}
