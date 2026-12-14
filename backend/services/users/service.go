package users

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

var (
	ErrStorageDirRequired = errors.New("storage directory not provided")
	ErrNameRequired       = errors.New("name is required")
	ErrUserNotFound       = errors.New("user not found")
	ErrInvalidColor       = errors.New("invalid color: use #rgb, #rrggbb, #rrggbbaa or a plain color name")
	ErrActivityPrivacy    = errors.New("activity privacy must be not_shared, shared_anonymous, or shared")
	ErrPinRequired        = errors.New("PIN is required")
	ErrPinInvalid         = errors.New("invalid PIN")
	ErrPinTooShort        = errors.New("PIN must be at least 4 characters")
	ErrInvalidIconURL     = errors.New("invalid icon URL")
	ErrIconDownloadFailed = errors.New("failed to download icon")
	ErrInvalidImageFormat = errors.New("invalid image format, must be PNG or JPG")
)

// isValidIconFilename validates that an icon filename is safe (no path traversal).
// Only allows alphanumeric, hyphens, underscores, and dots. No path separators.
func isValidIconFilename(filename string) bool {
	if filename == "" {
		return false
	}
	// Reject path separators and parent directory references
	if strings.Contains(filename, "/") || strings.Contains(filename, "\\") || strings.Contains(filename, "..") {
		return false
	}
	// Ensure filename matches expected pattern (UUID + extension)
	for _, r := range filename {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// Service manages persistence of NovaStream user profiles.
type Service struct {
	mu         sync.RWMutex
	path       string
	storageDir string
	store      *datastore.DataStore
	users      map[string]models.User
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

// NewServiceWithStore creates a users service backed by PostgreSQL.
// storageDir is used for profile icon files on disk.
func NewServiceWithStore(store *datastore.DataStore, storageDir string) (*Service, error) {
	svc := &Service{
		store:      store,
		storageDir: storageDir,
		users:      make(map[string]models.User),
	}
	if err := svc.load(); err != nil {
		return nil, err
	}
	if err := svc.ensureDefaultUser(); err != nil {
		return nil, err
	}
	return svc, nil
}

// NewService creates a users service storing data inside the provided directory.
func NewService(storageDir string) (*Service, error) {
	if strings.TrimSpace(storageDir) == "" {
		return nil, ErrStorageDirRequired
	}

	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create users dir: %w", err)
	}

	svc := &Service{
		path:       filepath.Join(storageDir, "users.json"),
		storageDir: storageDir,
		users:      make(map[string]models.User),
	}

	if err := svc.load(); err != nil {
		return nil, err
	}

	if err := svc.ensureDefaultUser(); err != nil {
		return nil, err
	}

	return svc, nil
}

// List returns all users sorted by creation time, then name.
// Deprecated: Use ListForAccount or ListAll instead for account-scoped access.
func (s *Service) List() []models.User {
	return s.ListAll()
}

// ListAll returns all users sorted by creation time, then name.
// This should only be used by master accounts.
func (s *Service) ListAll() []models.User {
	s.mu.RLock()
	defer s.mu.RUnlock()

	users := make([]models.User, 0, len(s.users))
	for _, u := range s.users {
		users = append(users, u)
	}

	sort.Slice(users, func(i, j int) bool {
		if users[i].CreatedAt.Equal(users[j].CreatedAt) {
			return users[i].Name < users[j].Name
		}
		return users[i].CreatedAt.Before(users[j].CreatedAt)
	})

	return users
}

// ListForAccount returns users belonging to a specific account, sorted by creation time, then name.
func (s *Service) ListForAccount(accountID string) []models.User {
	s.mu.RLock()
	defer s.mu.RUnlock()

	users := make([]models.User, 0)
	for _, u := range s.users {
		if u.AccountID == accountID {
			users = append(users, u)
		}
	}

	sort.Slice(users, func(i, j int) bool {
		if users[i].CreatedAt.Equal(users[j].CreatedAt) {
			return users[i].Name < users[j].Name
		}
		return users[i].CreatedAt.Before(users[j].CreatedAt)
	})

	return users
}

// BelongsToAccount checks if a profile belongs to the specified account.
func (s *Service) BelongsToAccount(profileID, accountID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	user, ok := s.users[profileID]
	if !ok {
		return false
	}
	return user.AccountID == accountID
}

// Exists reports whether a user with the provided ID is registered.
func (s *Service) Exists(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	_, ok := s.users[id]
	return ok
}

// Get returns the user with the given ID if present.
func (s *Service) Get(id string) (models.User, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	user, ok := s.users[id]
	return user, ok
}

// Create registers a new user with the provided name.
// Deprecated: Use CreateForAccount instead for account-scoped access.
func (s *Service) Create(name string) (models.User, error) {
	return s.CreateForAccount(models.DefaultAccountID, name)
}

// CreateForAccount registers a new user with the provided name under the specified account.
func (s *Service) CreateForAccount(accountID, name string) (models.User, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return models.User{}, ErrNameRequired
	}

	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		accountID = models.DefaultAccountID
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.createLocked(accountID, trimmed)
}

// Reassign moves a profile to a different account. This is a master-only operation.
func (s *Service) Reassign(profileID, newAccountID string) (models.User, error) {
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return models.User{}, ErrUserNotFound
	}

	newAccountID = strings.TrimSpace(newAccountID)
	if newAccountID == "" {
		return models.User{}, errors.New("account ID is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[profileID]
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	previous := user
	user.AccountID = newAccountID
	user.UpdatedAt = time.Now().UTC()
	s.users[profileID] = user

	if err := s.saveLocked(); err != nil {
		s.users[profileID] = previous
		return models.User{}, err
	}

	return user, nil
}

// Rename updates the user's name.
func (s *Service) Rename(id, name string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return models.User{}, ErrNameRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	user.Name = trimmed
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetColor updates the user's color.
func (s *Service) SetColor(id, color string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	color = strings.TrimSpace(color)
	if !validColor(color) {
		return models.User{}, ErrInvalidColor
	}

	user.Color = color
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetIconURL downloads an image from the provided URL and sets it as the user's profile icon.
// The image is stored locally and the IconURL field is set to the local filename.
func (s *Service) SetIconURL(id, iconURL string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	iconURL = strings.TrimSpace(iconURL)
	if iconURL == "" {
		return models.User{}, ErrInvalidIconURL
	}

	// Validate URL format
	if !strings.HasPrefix(iconURL, "http://") && !strings.HasPrefix(iconURL, "https://") {
		return models.User{}, ErrInvalidIconURL
	}

	// Check user exists before downloading
	s.mu.RLock()
	user, ok := s.users[id]
	s.mu.RUnlock()
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	// Download the image
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequest("GET", iconURL, nil)
	if err != nil {
		return models.User{}, fmt.Errorf("%w: %v", ErrIconDownloadFailed, err)
	}
	req.Header.Set("User-Agent", "mediastorm/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return models.User{}, fmt.Errorf("%w: %v", ErrIconDownloadFailed, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return models.User{}, fmt.Errorf("%w: status %d", ErrIconDownloadFailed, resp.StatusCode)
	}

	// Determine file extension from Content-Type
	contentType := resp.Header.Get("Content-Type")
	var ext string
	switch {
	case strings.Contains(contentType, "image/png"):
		ext = ".png"
	case strings.Contains(contentType, "image/jpeg"), strings.Contains(contentType, "image/jpg"):
		ext = ".jpg"
	default:
		// Try to detect from URL
		lowerURL := strings.ToLower(iconURL)
		if strings.HasSuffix(lowerURL, ".png") {
			ext = ".png"
		} else if strings.HasSuffix(lowerURL, ".jpg") || strings.HasSuffix(lowerURL, ".jpeg") {
			ext = ".jpg"
		} else {
			return models.User{}, ErrInvalidImageFormat
		}
	}

	// Create profile-icons directory if needed
	iconsDir := filepath.Join(s.storageDir, "profile-icons")
	if err := os.MkdirAll(iconsDir, 0o755); err != nil {
		return models.User{}, fmt.Errorf("create icons dir: %w", err)
	}

	// Generate unique filename
	filename := fmt.Sprintf("%s%s", id, ext)
	localPath := filepath.Join(iconsDir, filename)

	// Delete old icon if exists with different extension
	oldPng := filepath.Join(iconsDir, id+".png")
	oldJpg := filepath.Join(iconsDir, id+".jpg")
	if ext == ".png" {
		os.Remove(oldJpg)
	} else {
		os.Remove(oldPng)
	}

	// Save the file
	file, err := os.Create(localPath)
	if err != nil {
		return models.User{}, fmt.Errorf("create icon file: %w", err)
	}
	defer file.Close()

	// Limit file size to 5MB
	limitedReader := io.LimitReader(resp.Body, 5*1024*1024)
	if _, err := io.Copy(file, limitedReader); err != nil {
		os.Remove(localPath)
		return models.User{}, fmt.Errorf("save icon: %w", err)
	}

	// Update user with local filename (not full path, for portability)
	s.mu.Lock()
	defer s.mu.Unlock()

	// Re-fetch user in case it was modified
	user, ok = s.users[id]
	if !ok {
		os.Remove(localPath)
		return models.User{}, ErrUserNotFound
	}

	user.IconURL = filename
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		os.Remove(localPath)
		return models.User{}, err
	}

	return user, nil
}

var (
	hexColorRe  = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	nameColorRe = regexp.MustCompile(`^[a-zA-Z]{1,32}$`)
)
