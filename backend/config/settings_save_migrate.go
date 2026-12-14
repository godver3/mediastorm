package config

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func migrateLiveSourcesRaw(raw map[string]interface{}) {
	liveRaw, ok := raw["live"].(map[string]interface{})
	if !ok {
		return
	}

	sources, hasSources := liveRaw["sources"].([]interface{})
	if !hasSources || len(sources) == 0 {
		if legacySources, ok := liveRaw["playlistSources"].([]interface{}); ok && len(legacySources) > 0 {
			sources = legacySources
		} else if liveHasLegacySourceConfig(liveRaw) {
			sources = []interface{}{map[string]interface{}{}}
		}
		if len(sources) > 0 {
			liveRaw["sources"] = sources
		}
	}
	if len(sources) == 0 {
		return
	}

	first, ok := sources[0].(map[string]interface{})
	if !ok {
		return
	}
	if _, ok := first["name"]; !ok {
		first["name"] = "Default"
	}
	if _, ok := first["enabled"]; !ok {
		first["enabled"] = true
	}

	copyIfMissing := func(key string) {
		if _, exists := first[key]; exists {
			return
		}
		if value, exists := liveRaw[key]; exists {
			first[key] = value
		}
	}

	for _, key := range []string{
		"mode",
		"playlistUrl",
		"manifestUrl",
		"proxyUrl",
		"xtreamHost",
		"xtreamUsername",
		"xtreamPassword",
		"maxStreams",
		"playlistCacheTtlHours",
		"probeSizeMb",
		"analyzeDurationSec",
		"lowLatency",
		"streamFormat",
		"filtering",
		"epg",
	} {
		copyIfMissing(key)
	}
}

func migrateNavigationTabVisibilitySystemTabs(raw map[string]interface{}) {
	uiMap, ok := raw["ui"].(map[string]interface{})
	if !ok {
		uiMap = map[string]interface{}{"loadingAnimationEnabled": true}
		raw["ui"] = uiMap
	}
	if migrated, _ := uiMap["navigationTabVisibilityIncludesSystemTabs"].(bool); migrated {
		return
	}

	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if tabs, ok := displayMap["navigationTabVisibility"].([]interface{}); ok && len(tabs) > 0 {
			existing := make(map[string]struct{}, len(tabs))
			for _, tab := range tabs {
				if key, ok := tab.(string); ok {
					existing[key] = struct{}{}
				}
			}
			for _, key := range []string{"settings", "admin"} {
				if _, ok := existing[key]; !ok {
					tabs = append(tabs, key)
				}
			}
			displayMap["navigationTabVisibility"] = tabs
		}
	}

	uiMap["navigationTabVisibilityIncludesSystemTabs"] = true
}

func migrateNavigationTabVisibilityWatchlist(raw map[string]interface{}) {
	uiMap, ok := raw["ui"].(map[string]interface{})
	if !ok {
		uiMap = map[string]interface{}{"loadingAnimationEnabled": true}
		raw["ui"] = uiMap
	}
	if migrated, _ := uiMap["navigationTabVisibilityIncludesWatchlist"].(bool); migrated {
		return
	}

	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if tabs, ok := displayMap["navigationTabVisibility"].([]interface{}); ok && len(tabs) > 0 {
			hasWatchlist := false
			for _, tab := range tabs {
				if key, ok := tab.(string); ok && key == "watchlist" {
					hasWatchlist = true
					break
				}
			}
			if !hasWatchlist {
				tabs = append(tabs, "watchlist")
				displayMap["navigationTabVisibility"] = tabs
			}
		}
	}

	uiMap["navigationTabVisibilityIncludesWatchlist"] = true
}

func migrateNavigationTabVisibilitySports(raw map[string]interface{}) {
	uiMap, ok := raw["ui"].(map[string]interface{})
	if !ok {
		uiMap = map[string]interface{}{"loadingAnimationEnabled": true}
		raw["ui"] = uiMap
	}
	if migrated, _ := uiMap["navigationTabVisibilityIncludesSports"].(bool); migrated {
		return
	}

	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if tabs, ok := displayMap["navigationTabVisibility"].([]interface{}); ok && len(tabs) > 0 {
			hasSports := false
			for _, tab := range tabs {
				if key, ok := tab.(string); ok && key == "sports" {
					hasSports = true
					break
				}
			}
			if !hasSports {
				tabs = append(tabs, "sports")
				displayMap["navigationTabVisibility"] = tabs
			}
		}
	}

	uiMap["navigationTabVisibilityIncludesSports"] = true
}

func liveHasLegacySourceConfig(liveRaw map[string]interface{}) bool {
	for _, key := range []string{
		"playlistUrl",
		"proxyUrl",
		"xtreamHost",
		"xtreamUsername",
		"xtreamPassword",
		"maxStreams",
		"playlistCacheTtlHours",
		"probeSizeMb",
		"analyzeDurationSec",
		"lowLatency",
		"streamFormat",
		"filtering",
		"epg",
	} {
		if value, exists := liveRaw[key]; exists && !isZeroRawValue(value) {
			return true
		}
	}
	return false
}

func isZeroRawValue(value interface{}) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case float64:
		return v == 0
	case bool:
		return !v
	case []interface{}:
		return len(v) == 0
	case map[string]interface{}:
		return len(v) == 0
	default:
		return false
	}
}

// Save writes the provided settings to disk atomically.
func (m *Manager) Save(s Settings) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	return m.saveLocked(s)
}

// Update loads the current settings, applies fn and saves the result while
// holding the save lock, so concurrent read-modify-write callers cannot lose
// each other's changes. If fn returns an error nothing is written; ErrNoChange
// skips the write and Update returns nil.
//
// fn must not call back into the Manager (Load, Save or Update): the save lock
// is held and Save/Update would deadlock.
func (m *Manager) Update(fn func(*Settings) error) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	// Load would create a missing settings file through Save, which takes
	// saveMu again; write the defaults here while the lock is already held.
	if m.path != "" {
		if _, err := os.Stat(m.path); errors.Is(err, fs.ErrNotExist) {
			if err := m.saveLocked(DefaultSettings()); err != nil {
				return err
			}
		}
	}
	s, err := m.Load()
	if err != nil {
		return err
	}
	if err := fn(&s); err != nil {
		if errors.Is(err, ErrNoChange) {
			return nil
		}
		return err
	}
	return m.saveLocked(s)
}

func (m *Manager) saveLocked(s Settings) error {
	if m.path == "" {
		return errors.New("config path not set")
	}
	s.Metadata.NormalizeAISettings()
	s.Metadata.NormalizeLanguages()
	s.Playback.NormalizeAllowedTrackLanguages()
	s.Playback.NormalizePreroll()
	s.Sports.Normalize()
	s.ClientUI.Normalize()
	if s.Security.ProfileUnlockTTLHours < 0 {
		s.Security.ProfileUnlockTTLHours = 0
	}
	if err := s.Server.NormalizeAllowedPrivateMediaOrigins(); err != nil {
		return err
	}
	if err := s.Server.NormalizeExternalBackendURL(); err != nil {
		return err
	}
	s.UsenetEngines = normalizeEnabledUsenetEngines(s.UsenetEngines)
	if s.Playback.Thumbnails.Workers < 1 {
		s.Playback.Thumbnails.Workers = 1
	}
	if err := m.EnsureDir(); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(m.path), filepath.Base(m.path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// CreateTemp creates the file 0600; keep the existing file's mode.
	mode := os.FileMode(0o644)
	if info, err := os.Stat(m.path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, m.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	m.cache.invalidate()
	return nil
}
