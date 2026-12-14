package users

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"novastream/models"
)

// SetIconFile saves uploaded file data as the user's profile icon.
// The contentType must be "image/png" or "image/jpeg".
func (s *Service) SetIconFile(id string, data []byte, contentType string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	if len(data) == 0 {
		return models.User{}, ErrInvalidIconURL
	}

	// Enforce 5MB limit
	if len(data) > 5*1024*1024 {
		return models.User{}, fmt.Errorf("icon file too large (max 5MB)")
	}

	// Determine file extension from content type
	var ext string
	switch {
	case strings.Contains(contentType, "image/png"):
		ext = ".png"
	case strings.Contains(contentType, "image/jpeg"), strings.Contains(contentType, "image/jpg"):
		ext = ".jpg"
	default:
		return models.User{}, ErrInvalidImageFormat
	}

	// Check user exists
	s.mu.RLock()
	_, ok := s.users[id]
	s.mu.RUnlock()
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	// Create profile-icons directory if needed
	iconsDir := filepath.Join(s.storageDir, "profile-icons")
	if err := os.MkdirAll(iconsDir, 0o755); err != nil {
		return models.User{}, fmt.Errorf("create icons dir: %w", err)
	}

	// Generate filename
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
	if err := os.WriteFile(localPath, data, 0o644); err != nil {
		return models.User{}, fmt.Errorf("save icon: %w", err)
	}

	// Update user with local filename
	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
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

// ClearIconURL removes the user's profile icon.
func (s *Service) ClearIconURL(id string) (models.User, error) {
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

	// Delete the icon file if it exists and filename is valid
	if user.IconURL != "" && isValidIconFilename(user.IconURL) {
		iconsDir := filepath.Join(s.storageDir, "profile-icons")
		iconPath := filepath.Join(iconsDir, user.IconURL)
		os.Remove(iconPath) // Ignore error - file might not exist
	}

	user.IconURL = ""
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// GetIconPath returns the full path to a user's icon file.
func (s *Service) GetIconPath(id string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	user, ok := s.users[id]
	if !ok {
		return "", ErrUserNotFound
	}

	if user.IconURL == "" {
		return "", nil
	}

	// Validate icon filename to prevent path traversal
	if !isValidIconFilename(user.IconURL) {
		return "", ErrInvalidIconURL
	}

	return filepath.Join(s.storageDir, "profile-icons", user.IconURL), nil
}

// SetPin sets or updates the user's PIN.
func (s *Service) SetPin(id, pin string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	pin = strings.TrimSpace(pin)
	if pin == "" {
		return models.User{}, ErrPinRequired
	}
	if len(pin) < 4 {
		return models.User{}, ErrPinTooShort
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	// Hash the PIN with bcrypt
	hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.DefaultCost)
	if err != nil {
		return models.User{}, fmt.Errorf("hash PIN: %w", err)
	}

	user.PinHash = string(hash)
	user.PinLength = len(pin)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// ClearPin removes the user's PIN.
func (s *Service) ClearPin(id string) (models.User, error) {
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

	user.PinHash = ""
	user.PinLength = 0
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// VerifyPin checks if the provided PIN matches the user's stored PIN hash.
// Returns nil if PIN is correct, ErrPinInvalid if incorrect, or ErrUserNotFound if user doesn't exist.
func (s *Service) VerifyPin(id, pin string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrUserNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return ErrUserNotFound
	}

	// If no PIN is set, any PIN (or empty) is valid
	if user.PinHash == "" {
		return nil
	}

	// Verify the PIN against the hash
	if err := bcrypt.CompareHashAndPassword([]byte(user.PinHash), []byte(pin)); err != nil {
		return ErrPinInvalid
	}

	if user.PinLength != len(pin) {
		user.PinLength = len(pin)
		user.UpdatedAt = time.Now().UTC()
		s.users[id] = user
		if err := s.saveLocked(); err != nil {
			return err
		}
	}

	return nil
}

// PinFingerprint returns a short, non-reversible fingerprint of the profile's
// current PIN hash, or "" when no PIN is set. Profile unlock grants embed it so
// any PIN change or removal invalidates outstanding unlocks.
func (s *Service) PinFingerprint(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	s.mu.RLock()
	user, ok := s.users[id]
	s.mu.RUnlock()
	if !ok || user.PinHash == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(user.PinHash))
	return hex.EncodeToString(sum[:8])
}

// HasPin returns true if the user has a PIN set.
func (s *Service) HasPin(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	user, ok := s.users[id]
	if !ok {
		return false
	}

	return user.PinHash != ""
}

// SetKidsProfile sets whether this is a kids profile.
// When enabling kids profile mode, applies default settings if none are set.
func (s *Service) SetKidsProfile(id string, isKids bool) (models.User, error) {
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

	user.IsKidsProfile = isKids

	// Apply default kids settings when enabling kids profile
	if isKids && user.KidsMode == "" {
		user.KidsMode = "rating"
		user.KidsMaxRating = "G"
	}

	// Clear kids settings when disabling kids profile
	if !isKids {
		user.KidsMode = ""
		user.KidsMaxRating = ""
		user.KidsAllowedLists = nil
	}

	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetAllowShareLinks grants or revokes a profile's permission to mint shareable
// playback links. Controlled by the master account; defaults to false.
func (s *Service) SetAllowShareLinks(id string, allow bool) (models.User, error) {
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

	user.AllowShareLinks = allow
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetActivityPrivacy updates a profile's privacy choice for server-wide
// activity shelves.
func (s *Service) SetActivityPrivacy(id, privacy string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	trimmed := strings.ToLower(strings.TrimSpace(privacy))
	normalized := models.NormalizeActivityPrivacy(trimmed)
	if normalized != trimmed {
		return models.User{}, ErrActivityPrivacy
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	user.ActivityPrivacy = normalized
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetKidsMode sets the kids mode for a profile ("rating", "content_list", "both", or "").
func (s *Service) SetKidsMode(id, mode string) (models.User, error) {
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

	user.KidsMode = strings.TrimSpace(mode)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetKidsMaxRating sets the maximum content rating for a kids profile.
// Deprecated: Use SetKidsMaxMovieRating and SetKidsMaxTVRating instead.
func (s *Service) SetKidsMaxRating(id, rating string) (models.User, error) {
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

	user.KidsMaxRating = strings.TrimSpace(rating)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}
