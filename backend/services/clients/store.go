package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

// UnassignProfile removes a person×device association. If no associations remain,
// the device row is deleted.
func (s *Service) UnassignProfile(id, userID string) (deletedDevice bool, err error) {
	id = strings.TrimSpace(id)
	userID = strings.TrimSpace(userID)
	if id == "" {
		return false, ErrClientIDRequired
	}
	if userID == "" {
		return false, errors.New("user id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	client, ok := s.clients[id]
	if !ok {
		return false, ErrClientNotFound
	}

	assocs := s.profiles[id]
	if assocs == nil {
		if client.UserID != userID {
			return false, ErrProfileNotLinked
		}
		delete(s.clients, id)
		return true, s.saveLocked()
	}
	if _, ok := assocs[userID]; !ok {
		return false, ErrProfileNotLinked
	}
	delete(assocs, userID)
	if len(assocs) == 0 {
		delete(s.profiles, id)
		delete(s.clients, id)
		return true, s.saveLocked()
	}
	s.profiles[id] = assocs
	// Keep last-active pointer valid
	if client.UserID == userID {
		var latestUID string
		var latest time.Time
		for uid, a := range assocs {
			if latestUID == "" || a.LastSeenAt.After(latest) {
				latestUID = uid
				latest = a.LastSeenAt
			}
		}
		client.UserID = latestUID
		s.clients[id] = client
	}
	return false, s.saveLocked()
}

// ReassignUser moves a device association from fromUserID to newUserID.
// When fromUserID is empty, uses the device's last-active UserID.
// Settings migration is handled by the caller (handlers).
func (s *Service) ReassignUser(id, fromUserID, newUserID string) (models.Client, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.Client{}, ErrClientIDRequired
	}

	newUserID = strings.TrimSpace(newUserID)
	if newUserID == "" {
		return models.Client{}, errors.New("new user ID is required")
	}
	fromUserID = strings.TrimSpace(fromUserID)

	if s.useDB() {
		u, err := s.store.Users().Get(context.Background(), newUserID)
		if err != nil {
			return models.Client{}, fmt.Errorf("check user: %w", err)
		}
		if u == nil {
			return models.Client{}, ErrUserNotFound
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	client, ok := s.clients[id]
	if !ok {
		return models.Client{}, ErrClientNotFound
	}

	if fromUserID == "" {
		fromUserID = client.UserID
	}
	if fromUserID == "" {
		return models.Client{}, errors.New("source user ID is required")
	}
	if fromUserID == newUserID {
		return s.instanceLocked(id, newUserID), nil
	}

	now := time.Now().UTC()
	// Ensure source association exists (or fall back to exclusive ownership)
	if assocs := s.profiles[id]; assocs != nil {
		if _, ok := assocs[fromUserID]; !ok && client.UserID != fromUserID {
			return models.Client{}, ErrProfileNotLinked
		}
	} else if client.UserID != fromUserID {
		return models.Client{}, ErrProfileNotLinked
	}

	// Capture first-seen from source when present
	first := now
	if assocs := s.profiles[id]; assocs != nil {
		if src, ok := assocs[fromUserID]; ok {
			first = src.FirstSeenAt
			delete(assocs, fromUserID)
		}
	}
	if s.profiles[id] == nil {
		s.profiles[id] = make(map[string]models.ClientProfileAssociation)
	}
	if dest, ok := s.profiles[id][newUserID]; ok {
		// Keep earlier first-seen
		if dest.FirstSeenAt.Before(first) {
			first = dest.FirstSeenAt
		}
	}
	s.profiles[id][newUserID] = models.ClientProfileAssociation{
		ClientID:    id,
		UserID:      newUserID,
		FirstSeenAt: first,
		LastSeenAt:  now,
	}

	client.UserID = newUserID
	client.LastSeenAt = now
	s.clients[id] = client

	if err := s.saveLocked(); err != nil {
		return models.Client{}, err
	}

	return s.instanceLocked(id, newUserID), nil
}

func (s *Service) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.useDB() {
		clients, err := s.store.Clients().List(context.Background())
		if err != nil {
			return fmt.Errorf("load clients from db: %w", err)
		}
		s.clients = make(map[string]models.Client, len(clients))
		for _, c := range clients {
			// List may expand; store unique device rows with last-active user
			if existing, ok := s.clients[c.ID]; ok {
				if c.LastSeenAt.After(existing.LastSeenAt) {
					// Prefer fresher last-active pointer from exclusive column when loading
					// from expanded list is ambiguous; re-load raw below if needed.
					_ = existing
				}
			}
			// DB List() returns raw devices (not expanded) — ListProfiles separate.
			s.clients[c.ID] = c
		}
		// Raw device list from DB does not expand; reload without join if we used expanded.
		// pg List still returns one row per device from clients table.
		assocs, err := s.store.Clients().ListProfiles(context.Background())
		if err != nil {
			return fmt.Errorf("load client profiles from db: %w", err)
		}
		s.profiles = make(map[string]map[string]models.ClientProfileAssociation)
		for _, a := range assocs {
			if s.profiles[a.ClientID] == nil {
				s.profiles[a.ClientID] = make(map[string]models.ClientProfileAssociation)
			}
			s.profiles[a.ClientID][a.UserID] = a
		}
		// Ensure every device has at least its last-active association
		for id, c := range s.clients {
			if c.UserID == "" {
				continue
			}
			if s.profiles[id] == nil {
				s.profiles[id] = make(map[string]models.ClientProfileAssociation)
			}
			if _, ok := s.profiles[id][c.UserID]; !ok {
				s.profiles[id][c.UserID] = models.ClientProfileAssociation{
					ClientID:    id,
					UserID:      c.UserID,
					FirstSeenAt: c.FirstSeenAt,
					LastSeenAt:  c.LastSeenAt,
				}
			}
		}
		return nil
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.clients = make(map[string]models.Client)
		s.profiles = make(map[string]map[string]models.ClientProfileAssociation)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open clients file: %w", err)
	}
	defer file.Close()

	var raw json.RawMessage
	if err := json.NewDecoder(file).Decode(&raw); err != nil {
		return fmt.Errorf("decode clients: %w", err)
	}

	// v2 format: { clients, profiles }
	var v2 clientsFileV2
	if err := json.Unmarshal(raw, &v2); err == nil && v2.Clients != nil {
		s.clients = v2.Clients
		if v2.Profiles != nil {
			s.profiles = v2.Profiles
		} else {
			s.profiles = make(map[string]map[string]models.ClientProfileAssociation)
		}
	} else {
		// Legacy: flat map of clients
		var legacy map[string]models.Client
		if err := json.Unmarshal(raw, &legacy); err != nil {
			return fmt.Errorf("decode clients: %w", err)
		}
		s.clients = legacy
		s.profiles = make(map[string]map[string]models.ClientProfileAssociation)
	}

	// Seed associations from exclusive user_id when missing
	for id, c := range s.clients {
		if c.UserID == "" {
			continue
		}
		if s.profiles[id] == nil {
			s.profiles[id] = make(map[string]models.ClientProfileAssociation)
		}
		if _, ok := s.profiles[id][c.UserID]; !ok {
			s.profiles[id][c.UserID] = models.ClientProfileAssociation{
				ClientID:    id,
				UserID:      c.UserID,
				FirstSeenAt: c.FirstSeenAt,
				LastSeenAt:  c.LastSeenAt,
			}
		}
	}
	return nil
}

func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	payload := clientsFileV2{
		Clients:  s.clients,
		Profiles: s.profiles,
	}

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create clients temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode clients: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync clients: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close clients temp file: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace clients file: %w", err)
	}

	return nil
}

func (s *Service) pruneInvalidClientsLocked(validUserIDs map[string]struct{}) []models.Client {
	var removed []models.Client
	for id, c := range s.clients {
		// Drop associations to missing users
		if assocs := s.profiles[id]; assocs != nil {
			for uid := range assocs {
				if _, ok := validUserIDs[uid]; !ok {
					delete(assocs, uid)
				}
			}
			if len(assocs) == 0 {
				delete(s.profiles, id)
			} else {
				s.profiles[id] = assocs
			}
		}
		// Drop device if last-active user invalid and no associations remain
		if _, ok := validUserIDs[c.UserID]; ok {
			continue
		}
		if assocs := s.profiles[id]; len(assocs) > 0 {
			// Point last-active at any remaining association
			for uid, a := range assocs {
				c.UserID = uid
				c.LastSeenAt = a.LastSeenAt
				s.clients[id] = c
				break
			}
			continue
		}
		delete(s.clients, id)
		delete(s.profiles, id)
		removed = append(removed, c)
	}
	return removed
}

// syncToDB writes the full in-memory clients state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		users, err := tx.Users().List(ctx)
		if err != nil {
			return fmt.Errorf("list users: %w", err)
		}
		validUserIDs := make(map[string]struct{}, len(users))
		for _, u := range users {
			validUserIDs[u.ID] = struct{}{}
		}
		for _, c := range s.pruneInvalidClientsLocked(validUserIDs) {
			log.Printf("[clients] pruning orphaned client %q for missing user %q", c.ID, c.UserID)
		}

		existing, err := tx.Clients().List(ctx)
		if err != nil {
			return err
		}
		dbIDs := make(map[string]bool, len(existing))
		for _, c := range existing {
			dbIDs[c.ID] = true
		}
		for _, c := range s.clients {
			client := c
			if dbIDs[c.ID] {
				if err := tx.Clients().Update(ctx, &client); err != nil {
					return err
				}
			} else {
				if err := tx.Clients().Create(ctx, &client); err != nil {
					return err
				}
			}
			delete(dbIDs, c.ID)
		}
		for id := range dbIDs {
			if err := tx.Clients().Delete(ctx, id); err != nil {
				return err
			}
		}

		// Sync associations: replace all for simplicity
		existingAssocs, err := tx.Clients().ListProfiles(ctx)
		if err != nil {
			return err
		}
		type pair struct{ c, u string }
		want := make(map[pair]models.ClientProfileAssociation)
		for clientID, assocs := range s.profiles {
			for userID, a := range assocs {
				a.ClientID = clientID
				a.UserID = userID
				want[pair{clientID, userID}] = a
			}
		}
		have := make(map[pair]bool, len(existingAssocs))
		for _, a := range existingAssocs {
			p := pair{a.ClientID, a.UserID}
			have[p] = true
			if _, ok := want[p]; !ok {
				if err := tx.Clients().DeleteProfile(ctx, a.ClientID, a.UserID); err != nil {
					return err
				}
			}
		}
		for p, a := range want {
			if err := tx.Clients().UpsertProfile(ctx, a); err != nil {
				return err
			}
			_ = p
		}
		return nil
	})
}
