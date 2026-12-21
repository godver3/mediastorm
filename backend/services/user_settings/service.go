package user_settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"novastream/internal/datastore"
	"novastream/models"
)

var (
	ErrStorageDirRequired = errors.New("storage directory not provided")
	ErrUserIDRequired     = errors.New("user id is required")
)

// Service manages persistence and retrieval of per-user settings.
type Service struct {
	mu       sync.RWMutex
	path     string
	store    *datastore.DataStore
	settings map[string]models.UserSettings
	// copyUndos holds the last undoable copy into each person's settings.
	copyUndos map[string]copyUndo
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

// NewServiceWithStore creates a user settings service backed by PostgreSQL.
func NewServiceWithStore(store *datastore.DataStore) (*Service, error) {
	svc := &Service{
		store:    store,
		settings: make(map[string]models.UserSettings),
	}
	if err := svc.load(); err != nil {
		return nil, err
	}
	return svc, nil
}

// NewService creates a user settings service storing data inside the provided directory.
func NewService(storageDir string) (*Service, error) {
	if strings.TrimSpace(storageDir) == "" {
		return nil, ErrStorageDirRequired
	}

	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create user settings dir: %w", err)
	}

	svc := &Service{
		path:     filepath.Join(storageDir, "user_settings.json"),
		settings: make(map[string]models.UserSettings),
	}

	if err := svc.load(); err != nil {
		return nil, err
	}

	return svc, nil
}

// sanitizeLanguageCode strips stray quotes and whitespace from language codes.
// Some frontends may wrap values in single quotes (e.g., "'eng'" instead of "eng").
func sanitizeLanguageCode(code string) string {
	code = strings.TrimSpace(code)
	code = strings.Trim(code, "'\"")
	code = strings.TrimSpace(code)
	return strings.ToLower(code)
}

func sanitizeLanguageCodes(codes []string) []string {
	if len(codes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(codes))
	result := make([]string, 0, len(codes))
	for _, raw := range codes {
		code := sanitizeLanguageCode(raw)
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		result = append(result, code)
	}
	return result
}

func sanitizeOptionalLanguageCodes(codes *[]string) *[]string {
	if codes == nil {
		return nil
	}
	sanitized := sanitizeLanguageCodes(*codes)
	if sanitized == nil {
		sanitized = []string{}
	}
	return &sanitized
}

func defaultPreferredAudioLanguage(code string) string {
	code = sanitizeLanguageCode(code)
	if code == "" {
		return "eng"
	}
	return code
}

// normalizeSubtitleMode maps legacy subtitle mode values to canonical ones.
func normalizeSubtitleMode(mode string) string {
	switch mode {
	case "auto":
		return "forced-only"
	case "always":
		return "on"
	case "":
		return "off"
	default:
		return mode
	}
}

// Get returns the user's settings, or nil if not set.
func (s *Service) Get(userID string) (*models.UserSettings, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if settings, ok := s.settings[userID]; ok {
		copy := settings
		copy.SportsPreferences = append(json.RawMessage(nil), settings.SportsPreferences...)
		return &copy, nil
	}

	return nil, nil
}

// ApplyKidsProfileDefaults enables profile-scoped defaults for kids profiles
// without replacing an explicit user choice. In particular, a stored false
// SimpleMode value means M.O.M. Mode was deliberately disabled and is kept.
func (s *Service) ApplyKidsProfileDefaults(userIDs ...string) (int, error) {
	cleaned := make([]string, 0, len(userIDs))
	seen := make(map[string]struct{}, len(userIDs))
	for _, userID := range userIDs {
		userID = strings.TrimSpace(userID)
		if userID == "" {
			return 0, ErrUserIDRequired
		}
		if _, ok := seen[userID]; ok {
			continue
		}
		seen[userID] = struct{}{}
		cleaned = append(cleaned, userID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	changed := 0
	for _, userID := range cleaned {
		settings := s.settings[userID]
		if settings.Display.SimpleMode != nil {
			continue
		}
		settings.Display.SimpleMode = models.BoolPtr(true)
		s.settings[userID] = settings
		changed++
	}
	if changed == 0 {
		return 0, nil
	}
	if err := s.saveLocked(); err != nil {
		return 0, err
	}
	return changed, nil
}

// HasOverrides returns true if the user has custom settings stored.
func (s *Service) HasOverrides(userID string) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	_, exists := s.settings[userID]
	return exists
}

// GetUsersWithOverrides returns a map of userID -> hasOverrides for all users
// that have custom settings stored.
func (s *Service) GetUsersWithOverrides() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make(map[string]bool)
	for userID := range s.settings {
		result[userID] = true
	}
	return result
}
