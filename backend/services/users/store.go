package users

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

func (s *Service) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.useDB() {
		users, err := s.store.Users().List(context.Background())
		if err != nil {
			return fmt.Errorf("load users from db: %w", err)
		}
		s.users = make(map[string]models.User, len(users))
		for _, u := range users {
			s.users[u.ID] = u
		}
		return nil
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open users file: %w", err)
	}
	dec := json.NewDecoder(file)
	var stored []models.User
	err = dec.Decode(&stored)
	// Close before a migration below rewrites the file: Windows cannot
	// rename over a file that is still open.
	file.Close()
	if err != nil {
		return fmt.Errorf("decode users: %w", err)
	}

	s.users = make(map[string]models.User, len(stored))
	needsSave := false
	for _, user := range stored {
		if strings.TrimSpace(user.ID) == "" {
			continue
		}
		if user.CreatedAt.IsZero() {
			user.CreatedAt = time.Now().UTC()
		}
		if user.UpdatedAt.IsZero() {
			user.UpdatedAt = user.CreatedAt
		}
		// Migration: assign default account ID to profiles without one
		if user.AccountID == "" {
			user.AccountID = models.DefaultAccountID
			needsSave = true
		}
		privacy := models.NormalizeActivityPrivacy(user.ActivityPrivacy)
		if user.ActivityPrivacy != privacy {
			user.ActivityPrivacy = privacy
			needsSave = true
		}
		// Migration: assign default kids mode settings for existing kids profiles
		if user.IsKidsProfile && user.KidsMode == "" {
			user.KidsMode = "rating"
			user.KidsMaxRating = "G"
			needsSave = true
		}
		// Migration: convert removed "both" mode to "rating"
		if user.KidsMode == "both" {
			user.KidsMode = "rating"
			needsSave = true
		}
		s.users[user.ID] = user
	}

	// Save migrated data
	if needsSave {
		return s.saveLocked()
	}

	return nil
}

func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	// diskUser bypasses User.MarshalJSON so that PinHash is persisted to disk.
	// MarshalJSON strips PinHash for API security, but we need it on disk.
	type diskUser models.User

	users := make([]diskUser, 0, len(s.users))
	for _, user := range s.users {
		users = append(users, diskUser(user))
	}

	sort.Slice(users, func(i, j int) bool {
		if users[i].CreatedAt.Equal(users[j].CreatedAt) {
			return users[i].Name < users[j].Name
		}
		return users[i].CreatedAt.Before(users[j].CreatedAt)
	})

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create users temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(users); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode users: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync users: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close users temp file: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace users file: %w", err)
	}

	return nil
}

// syncToDB writes the full in-memory users state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		// Get existing DB state to detect deletes
		existing, err := tx.Users().List(ctx)
		if err != nil {
			return err
		}
		dbIDs := make(map[string]bool, len(existing))
		for _, u := range existing {
			dbIDs[u.ID] = true
		}
		// Upsert all in-memory users
		for _, u := range s.users {
			user := u
			if dbIDs[u.ID] {
				if err := tx.Users().Update(ctx, &user); err != nil {
					return err
				}
			} else {
				if err := tx.Users().Create(ctx, &user); err != nil {
					return err
				}
			}
			delete(dbIDs, u.ID)
		}
		// Delete users removed from memory
		for id := range dbIDs {
			if err := tx.Users().Delete(ctx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// validColor reports whether color is safe to embed in a CSS value: empty,
// a hex color, or a plain color name.
func validColor(color string) bool {
	return color == "" || hexColorRe.MatchString(color) || nameColorRe.MatchString(color)
}
