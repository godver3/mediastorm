package user_settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"

	"novastream/config"
	"novastream/internal/datastore"
	"novastream/models"
)

func (s *Service) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.useDB() {
		if cleared, err := s.store.UserSettings().ClearCleanPostersOverrides(context.Background()); err != nil {
			log.Printf("[user-settings] warning: failed to clear clean posters overrides: %v", err)
		} else if cleared > 0 {
			log.Printf("[user-settings] cleared clean posters overrides for %d users", cleared)
		}

		settings, err := s.store.UserSettings().List(context.Background())
		if err != nil {
			return fmt.Errorf("load user settings from db: %w", err)
		}
		s.settings = settings
		if s.settings == nil {
			s.settings = make(map[string]models.UserSettings)
		}

		// Apply migrations to DB-loaded settings
		needsSave := false
		for userID, us := range s.settings {
			changed := false
			if !us.Display.NavigationTabVisibilityIncludesSports {
				if tabs, tabsChanged := models.AddMissingSportsNavigationTab(us.Display.NavigationTabVisibility); tabsChanged {
					us.Display.NavigationTabVisibility = tabs
				}
				us.Display.NavigationTabVisibilityIncludesSports = true
				changed = true
			}
			if reconcileProfileHomeShelves(&us) {
				changed = true
			}
			for i := range us.HomeShelves.Shelves {
				id := us.HomeShelves.Shelves[i].ID
				if (id == "trending-movies" || id == "trending-tv") && us.HomeShelves.Shelves[i].HideUnreleased {
					us.HomeShelves.Shelves[i].HideUnreleased = false
					changed = true
				}
			}
			if changed {
				s.settings[userID] = us
				needsSave = true
			}
		}

		for userID, us := range s.settings {
			log.Printf("[user-settings] load: user=%q subMode=%q audioLang=%q subLang=%q",
				userID, us.Playback.PreferredSubtitleMode, us.Playback.PreferredAudioLanguage, us.Playback.PreferredSubtitleLanguage)
		}

		if needsSave {
			log.Printf("[user-settings] persisting migrated user settings to db")
			if err := s.syncToDB(); err != nil {
				log.Printf("[user-settings] warning: failed to persist migration: %v", err)
			}
		}
		return nil
	}

	// Read the whole file and release it before a migration rewrites it:
	// Windows cannot rename over a file that is still open.
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.settings = make(map[string]models.UserSettings)
		return nil
	}
	if err != nil {
		return fmt.Errorf("read user settings: %w", err)
	}
	if len(data) == 0 {
		s.settings = make(map[string]models.UserSettings)
		return nil
	}

	// First decode into raw map to apply migrations before struct unmarshalling
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawMap); err != nil {
		return fmt.Errorf("decode user settings (raw): %w", err)
	}
	needsSave := false
	for userID, rawUser := range rawMap {
		var userRaw map[string]interface{}
		if err := json.Unmarshal(rawUser, &userRaw); err != nil {
			continue
		}
		// Check if migration is needed (old field exists in filtering)
		if filteringRaw, ok := userRaw["filtering"].(map[string]interface{}); ok {
			if _, has := filteringRaw["bypassFilteringForAioStreamsOnly"]; has {
				config.MigrateRawUserSettings(userRaw)
				migrated, _ := json.Marshal(userRaw)
				rawMap[userID] = migrated
				needsSave = true
			} else if _, has := filteringRaw["maxResultsPerResolution"]; has {
				config.MigrateRawUserSettings(userRaw)
				migrated, _ := json.Marshal(userRaw)
				rawMap[userID] = migrated
				needsSave = true
			}
		}
		if displayRaw, ok := userRaw["display"].(map[string]interface{}); ok {
			if _, has := displayRaw["cleanPosters"]; has {
				delete(displayRaw, "cleanPosters")
				migrated, _ := json.Marshal(userRaw)
				rawMap[userID] = migrated
				needsSave = true
			}
		}
	}
	// Re-encode and decode into typed map
	migratedData, err := json.Marshal(rawMap)
	if err != nil {
		return fmt.Errorf("re-encode user settings: %w", err)
	}

	var settings map[string]models.UserSettings
	if err := json.Unmarshal(migratedData, &settings); err != nil {
		return fmt.Errorf("decode user settings: %w", err)
	}

	// Migrate: force hideUnreleased=false on trending shelves (curated lists handle this now)
	for userID, us := range settings {
		changed := false
		if !us.Display.NavigationTabVisibilityIncludesSystemTabs {
			if tabs, tabsChanged := models.AddMissingSystemNavigationTabs(us.Display.NavigationTabVisibility); tabsChanged {
				us.Display.NavigationTabVisibility = tabs
			}
			us.Display.NavigationTabVisibilityIncludesSystemTabs = true
			changed = true
			needsSave = true
		}
		if !us.Display.NavigationTabVisibilityIncludesWatchlist {
			if tabs, tabsChanged := models.AddMissingWatchlistNavigationTab(us.Display.NavigationTabVisibility); tabsChanged {
				us.Display.NavigationTabVisibility = tabs
			}
			us.Display.NavigationTabVisibilityIncludesWatchlist = true
			changed = true
			needsSave = true
		}
		if !us.Display.NavigationTabVisibilityIncludesSports {
			if tabs, tabsChanged := models.AddMissingSportsNavigationTab(us.Display.NavigationTabVisibility); tabsChanged {
				us.Display.NavigationTabVisibility = tabs
			}
			us.Display.NavigationTabVisibilityIncludesSports = true
			changed = true
			needsSave = true
		}
		if reconcileProfileHomeShelves(&us) {
			changed = true
			needsSave = true
		}
		for i := range us.HomeShelves.Shelves {
			id := us.HomeShelves.Shelves[i].ID
			if (id == "trending-movies" || id == "trending-tv") && us.HomeShelves.Shelves[i].HideUnreleased {
				us.HomeShelves.Shelves[i].HideUnreleased = false
				changed = true
			}
		}
		if changed {
			settings[userID] = us
		}
	}

	s.settings = settings
	for userID, us := range s.settings {
		log.Printf("[user-settings] load: user=%q subMode=%q audioLang=%q subLang=%q",
			userID, us.Playback.PreferredSubtitleMode, us.Playback.PreferredAudioLanguage, us.Playback.PreferredSubtitleLanguage)
	}

	// Persist migrated data so migration only runs once
	if needsSave {
		log.Printf("[user-settings] persisting migrated user settings")
		if err := s.saveLocked(); err != nil {
			log.Printf("[user-settings] warning: failed to persist migration: %v", err)
		}
	}

	return nil
}

func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create user settings temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s.settings); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode user settings: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync user settings: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close user settings temp file: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace user settings file: %w", err)
	}

	return nil
}

// syncToDB writes the full in-memory user settings state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		// Get existing DB state to detect deletes
		existing, err := tx.UserSettings().List(ctx)
		if err != nil {
			return err
		}
		dbIDs := make(map[string]bool, len(existing))
		for id := range existing {
			dbIDs[id] = true
		}
		// A deleted profile's row cascades away in the DB but stays in memory; upserting it
		// would fail the users foreign key and with it every later save, so it is dropped.
		users, err := tx.Users().List(ctx)
		if err != nil {
			return err
		}
		userIDs := make(map[string]bool, len(users))
		for _, user := range users {
			userIDs[user.ID] = true
		}
		for _, userID := range dropOrphanedSettings(s.settings, userIDs) {
			log.Printf("[user-settings] dropping settings for deleted profile %q", userID)
		}
		// Upsert all in-memory settings
		for userID, us := range s.settings {
			settings := us
			if err := tx.UserSettings().Upsert(ctx, userID, &settings); err != nil {
				return err
			}
			delete(dbIDs, userID)
		}
		// Delete settings removed from memory
		for id := range dbIDs {
			if err := tx.UserSettings().Delete(ctx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// dropOrphanedSettings removes settings whose profile no longer exists and
// returns the removed profile IDs, sorted.
func dropOrphanedSettings(settings map[string]models.UserSettings, userIDs map[string]bool) []string {
	var dropped []string
	for userID := range settings {
		if !userIDs[userID] {
			delete(settings, userID)
			dropped = append(dropped, userID)
		}
	}
	sort.Strings(dropped)
	return dropped
}
