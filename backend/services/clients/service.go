package clients

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

var (
	ErrStorageDirRequired = errors.New("storage directory not provided")
	ErrClientIDRequired   = errors.New("client id is required")
	ErrClientNotFound     = errors.New("client not found")
	ErrUserNotFound       = errors.New("user not found")
	ErrProfileNotLinked   = errors.New("device is not associated with that person")
)

// Service manages persistence of client devices and person×device associations.
type Service struct {
	mu      sync.RWMutex
	path    string
	store   *datastore.DataStore
	clients map[string]models.Client
	// profiles: clientID -> userID -> association timestamps
	profiles map[string]map[string]models.ClientProfileAssociation
}

type clientsFileV2 struct {
	Clients  map[string]models.Client                              `json:"clients"`
	Profiles map[string]map[string]models.ClientProfileAssociation `json:"profiles"`
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

// NewServiceWithStore creates a clients service backed by PostgreSQL.
func NewServiceWithStore(store *datastore.DataStore) (*Service, error) {
	svc := &Service{
		store:    store,
		clients:  make(map[string]models.Client),
		profiles: make(map[string]map[string]models.ClientProfileAssociation),
	}
	if err := svc.load(); err != nil {
		return nil, err
	}
	return svc, nil
}

// NewService creates a clients service storing data inside the provided directory.
func NewService(storageDir string) (*Service, error) {
	if strings.TrimSpace(storageDir) == "" {
		return nil, ErrStorageDirRequired
	}

	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create clients dir: %w", err)
	}

	svc := &Service{
		path:     filepath.Join(storageDir, "clients.json"),
		clients:  make(map[string]models.Client),
		profiles: make(map[string]map[string]models.ClientProfileAssociation),
	}

	if err := svc.load(); err != nil {
		return nil, err
	}

	return svc, nil
}

// Register registers or updates a client device and records a person×device sighting.
// Existing associations with other profiles are retained.
func (s *Service) Register(id, userID, deviceType, os, appVersion, deviceName, nickname string) (models.Client, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.Client{}, ErrClientIDRequired
	}

	if s.useDB() && userID != "" {
		u, err := s.store.Users().Get(context.Background(), userID)
		if err != nil {
			return models.Client{}, fmt.Errorf("check user: %w", err)
		}
		if u == nil {
			return models.Client{}, ErrUserNotFound
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	nickname = strings.TrimSpace(nickname)
	if len([]rune(nickname)) > 64 {
		return models.Client{}, errors.New("nickname must be 64 characters or fewer")
	}

	if existing, ok := s.clients[id]; ok {
		if userID != "" {
			existing.UserID = userID
		}
		existing.DeviceName = deviceName
		existing.DeviceType = deviceType
		existing.OS = os
		existing.AppVersion = appVersion
		if nickname != "" {
			existing.Nickname = nickname
		}
		existing.LastSeenAt = now
		s.clients[id] = existing

		if userID != "" {
			s.touchProfileLocked(id, userID, now, false)
		}

		if err := s.saveLocked(); err != nil {
			return models.Client{}, err
		}
		return s.instanceLocked(id, userID), nil
	}

	if userID == "" {
		return models.Client{}, errors.New("userId is required for new client registration")
	}

	client := models.Client{
		ID:            id,
		UserID:        userID,
		Name:          generateClientName(deviceType, os),
		Nickname:      nickname,
		DeviceName:    deviceName,
		DeviceType:    deviceType,
		OS:            os,
		AppVersion:    appVersion,
		FirstSeenAt:   now,
		LastSeenAt:    now,
		FilterEnabled: false,
	}

	s.clients[id] = client
	s.touchProfileLocked(id, userID, now, true)

	if err := s.saveLocked(); err != nil {
		return models.Client{}, err
	}

	return s.instanceLocked(id, userID), nil
}

func (s *Service) touchProfileLocked(clientID, userID string, now time.Time, isNewDevice bool) {
	if s.profiles[clientID] == nil {
		s.profiles[clientID] = make(map[string]models.ClientProfileAssociation)
	}
	if existing, ok := s.profiles[clientID][userID]; ok {
		existing.LastSeenAt = now
		s.profiles[clientID][userID] = existing
		return
	}
	first := now
	if isNewDevice {
		if c, ok := s.clients[clientID]; ok && !c.FirstSeenAt.IsZero() {
			first = c.FirstSeenAt
		}
	}
	s.profiles[clientID][userID] = models.ClientProfileAssociation{
		ClientID:    clientID,
		UserID:      userID,
		FirstSeenAt: first,
		LastSeenAt:  now,
	}
}

// instanceLocked returns a client row scoped to userID when known.
func (s *Service) instanceLocked(clientID, userID string) models.Client {
	c := s.clients[clientID]
	if userID == "" {
		return c
	}
	c.UserID = userID
	if assoc, ok := s.profiles[clientID][userID]; ok {
		c.FirstSeenAt = assoc.FirstSeenAt
		c.LastSeenAt = assoc.LastSeenAt
	}
	return c
}

// SetNickname updates the user-assigned name for a client. An empty nickname
// clears the custom label and lets administrative UIs fall back to Name.
func (s *Service) SetNickname(id, nickname string) (models.Client, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.Client{}, ErrClientIDRequired
	}
	nickname = strings.TrimSpace(nickname)
	if len([]rune(nickname)) > 64 {
		return models.Client{}, errors.New("nickname must be 64 characters or fewer")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	client, ok := s.clients[id]
	if !ok {
		return models.Client{}, ErrClientNotFound
	}
	client.Nickname = nickname
	s.clients[id] = client
	if err := s.saveLocked(); err != nil {
		return models.Client{}, err
	}
	return client, nil
}

// generateClientName creates a display name like "iPhone - iOS" or "Apple TV - tvOS"
func generateClientName(deviceType, os string) string {
	if deviceType == "" && os == "" {
		return "Unknown Device"
	}
	if deviceType == "" {
		return os
	}
	if os == "" {
		return deviceType
	}
	return fmt.Sprintf("%s - %s", deviceType, os)
}

// Get returns a client by ID (device row; UserID is last-active profile).
func (s *Service) Get(id string) (*models.Client, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrClientIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if client, ok := s.clients[id]; ok {
		copy := client
		return &copy, nil
	}

	return nil, nil
}

// HasProfile reports whether the device has been associated with the given profile.
func (s *Service) HasProfile(clientID, userID string) bool {
	clientID = strings.TrimSpace(clientID)
	userID = strings.TrimSpace(userID)
	if clientID == "" || userID == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	assocs, ok := s.profiles[clientID]
	if !ok {
		// Fallback: exclusive last-active user
		if c, ok := s.clients[clientID]; ok {
			return c.UserID == userID
		}
		return false
	}
	_, ok = assocs[userID]
	return ok
}

// ProfileIDs returns all profiles associated with a device.
func (s *Service) ProfileIDs(clientID string) []string {
	clientID = strings.TrimSpace(clientID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	assocs := s.profiles[clientID]
	if len(assocs) == 0 {
		if c, ok := s.clients[clientID]; ok && c.UserID != "" {
			return []string{c.UserID}
		}
		return nil
	}
	ids := make([]string, 0, len(assocs))
	for uid := range assocs {
		ids = append(ids, uid)
	}
	sort.Strings(ids)
	return ids
}

// List returns person×device instances (one row per association), most recent first.
// Devices with no associations fall back to a single row using clients.user_id.
func (s *Service) List() []models.Client {
	s.mu.RLock()
	defer s.mu.RUnlock()

	clients := make([]models.Client, 0)
	for id, c := range s.clients {
		assocs := s.profiles[id]
		if len(assocs) == 0 {
			clients = append(clients, c)
			continue
		}
		for userID := range assocs {
			clients = append(clients, s.instanceLocked(id, userID))
		}
	}

	sort.Slice(clients, func(i, j int) bool {
		return clients[i].LastSeenAt.After(clients[j].LastSeenAt)
	})

	return clients
}

// ListByUser returns all device instances associated with a profile.
func (s *Service) ListByUser(userID string) []models.Client {
	userID = strings.TrimSpace(userID)
	s.mu.RLock()
	defer s.mu.RUnlock()

	clients := make([]models.Client, 0)
	for id, assocs := range s.profiles {
		if _, ok := assocs[userID]; !ok {
			continue
		}
		if _, ok := s.clients[id]; !ok {
			continue
		}
		clients = append(clients, s.instanceLocked(id, userID))
	}
	// Fallback for devices with no profile rows yet
	if len(clients) == 0 {
		for _, c := range s.clients {
			if c.UserID == userID {
				if _, has := s.profiles[c.ID]; has {
					continue
				}
				clients = append(clients, c)
			}
		}
	}

	sort.Slice(clients, func(i, j int) bool {
		return clients[i].LastSeenAt.After(clients[j].LastSeenAt)
	})

	return clients
}

// Rename updates a client's display name.
func (s *Service) Rename(id, name string) (models.Client, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.Client{}, ErrClientIDRequired
	}

	name = strings.TrimSpace(name)
	if name == "" {
		return models.Client{}, errors.New("name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	client, ok := s.clients[id]
	if !ok {
		return models.Client{}, ErrClientNotFound
	}

	client.Name = name
	s.clients[id] = client

	if err := s.saveLocked(); err != nil {
		return models.Client{}, err
	}

	return client, nil
}

// SetFilterEnabled enables or disables custom filtering for a client.
func (s *Service) SetFilterEnabled(id string, enabled bool) (models.Client, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.Client{}, ErrClientIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	client, ok := s.clients[id]
	if !ok {
		return models.Client{}, ErrClientNotFound
	}

	client.FilterEnabled = enabled
	s.clients[id] = client

	if err := s.saveLocked(); err != nil {
		return models.Client{}, err
	}

	return client, nil
}

// UpdateLastSeen updates the last seen timestamp for a client and optional profile.
func (s *Service) UpdateLastSeen(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrClientIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	client, ok := s.clients[id]
	if !ok {
		return nil
	}

	now := time.Now().UTC()
	client.LastSeenAt = now
	s.clients[id] = client
	if client.UserID != "" {
		s.touchProfileLocked(id, client.UserID, now, false)
	}

	return s.saveLocked()
}

// Delete removes a client device and all associations.
func (s *Service) Delete(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrClientIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.clients[id]; !ok {
		return ErrClientNotFound
	}

	delete(s.clients, id)
	delete(s.profiles, id)

	return s.saveLocked()
}
