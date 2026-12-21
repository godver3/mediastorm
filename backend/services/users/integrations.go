package users

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"novastream/models"
)

// SetKidsMaxMovieRating sets the maximum movie rating for a kids profile.
func (s *Service) SetKidsMaxMovieRating(id, rating string) (models.User, error) {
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

	user.KidsMaxMovieRating = strings.TrimSpace(rating)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetKidsMaxTVRating sets the maximum TV rating for a kids profile.
func (s *Service) SetKidsMaxTVRating(id, rating string) (models.User, error) {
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

	user.KidsMaxTVRating = strings.TrimSpace(rating)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetKidsAllowedLists replaces the allowed lists for a kids profile.
func (s *Service) SetKidsAllowedLists(id string, lists []string) (models.User, error) {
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

	// Clean up the list URLs
	cleaned := make([]string, 0, len(lists))
	for _, list := range lists {
		if trimmed := strings.TrimSpace(list); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}

	user.KidsAllowedLists = cleaned
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// AddKidsAllowedList adds a list URL to the allowed lists for a kids profile.
func (s *Service) AddKidsAllowedList(id, listURL string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	listURL = strings.TrimSpace(listURL)
	if listURL == "" {
		return models.User{}, errors.New("list URL is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	// Check if already in the list
	for _, existing := range user.KidsAllowedLists {
		if existing == listURL {
			return user, nil // Already exists
		}
	}

	user.KidsAllowedLists = append(user.KidsAllowedLists, listURL)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// RemoveKidsAllowedList removes a list URL from the allowed lists for a kids profile.
func (s *Service) RemoveKidsAllowedList(id, listURL string) (models.User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.User{}, ErrUserNotFound
	}

	listURL = strings.TrimSpace(listURL)
	if listURL == "" {
		return models.User{}, errors.New("list URL is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return models.User{}, ErrUserNotFound
	}

	// Find and remove the list
	newLists := make([]string, 0, len(user.KidsAllowedLists))
	for _, existing := range user.KidsAllowedLists {
		if existing != listURL {
			newLists = append(newLists, existing)
		}
	}

	user.KidsAllowedLists = newLists
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// SetMdblistAccountID associates an MDBList account with the user.
func (s *Service) SetMdblistAccountID(id, mdblistAccountID string) (models.User, error) {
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

	user.MdblistAccountID = strings.TrimSpace(mdblistAccountID)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// ClearMdblistAccountID removes the MDBList account association from the user.
func (s *Service) ClearMdblistAccountID(id string) (models.User, error) {
	return s.SetMdblistAccountID(id, "")
}

// GetUsersByMdblistAccountID returns all users that have the specified MDBList account linked.
func (s *Service) GetUsersByMdblistAccountID(mdblistAccountID string) []models.User {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var users []models.User
	for _, user := range s.users {
		if user.MdblistAccountID == mdblistAccountID {
			users = append(users, user)
		}
	}
	return users
}

// SetTraktAccountID associates a Trakt account with the user.
func (s *Service) SetTraktAccountID(id, traktAccountID string) (models.User, error) {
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

	user.TraktAccountID = strings.TrimSpace(traktAccountID)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// ClearTraktAccountID removes the Trakt account association from the user.
func (s *Service) ClearTraktAccountID(id string) (models.User, error) {
	return s.SetTraktAccountID(id, "")
}

// GetUsersByTraktAccountID returns all users that have the specified Trakt account linked.
func (s *Service) GetUsersByTraktAccountID(traktAccountID string) []models.User {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var users []models.User
	for _, user := range s.users {
		if user.TraktAccountID == traktAccountID {
			users = append(users, user)
		}
	}
	return users
}

// SetSimklAccountID associates a Simkl account with the user.
func (s *Service) SetSimklAccountID(id, simklAccountID string) (models.User, error) {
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

	user.SimklAccountID = strings.TrimSpace(simklAccountID)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}
	return user, nil
}

// ClearSimklAccountID removes the Simkl account association from the user.
func (s *Service) ClearSimklAccountID(id string) (models.User, error) {
	return s.SetSimklAccountID(id, "")
}

// GetUsersBySimklAccountID returns all users that have the specified Simkl account linked.
func (s *Service) GetUsersBySimklAccountID(simklAccountID string) []models.User {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var users []models.User
	for _, user := range s.users {
		if user.SimklAccountID == simklAccountID {
			users = append(users, user)
		}
	}
	return users
}

// SetScrobAccountID associates a self-hosted Scrob account with the user.
func (s *Service) SetScrobAccountID(id, scrobAccountID string) (models.User, error) {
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
	user.ScrobAccountID = strings.TrimSpace(scrobAccountID)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user
	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}
	return user, nil
}

// ClearScrobAccountID removes the Scrob account association from the user.
func (s *Service) ClearScrobAccountID(id string) (models.User, error) {
	return s.SetScrobAccountID(id, "")
}

// GetUsersByScrobAccountID returns all users linked to a Scrob account.
func (s *Service) GetUsersByScrobAccountID(scrobAccountID string) []models.User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []models.User
	for _, user := range s.users {
		if user.ScrobAccountID == scrobAccountID {
			result = append(result, user)
		}
	}
	return result
}

// SetPlexAccountID associates a Plex account with the user.
func (s *Service) SetPlexAccountID(id, plexAccountID string) (models.User, error) {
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

	user.PlexAccountID = strings.TrimSpace(plexAccountID)
	user.UpdatedAt = time.Now().UTC()
	s.users[id] = user

	if err := s.saveLocked(); err != nil {
		return models.User{}, err
	}

	return user, nil
}

// ClearPlexAccountID removes the Plex account association from the user.
func (s *Service) ClearPlexAccountID(id string) (models.User, error) {
	return s.SetPlexAccountID(id, "")
}

// Delete removes a user by ID. The last remaining user cannot be deleted.
func (s *Service) Delete(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrUserNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[id]; !ok {
		return ErrUserNotFound
	}

	if len(s.users) <= 1 {
		return fmt.Errorf("cannot delete the last user")
	}

	delete(s.users, id)

	return s.saveLocked()
}

func (s *Service) ensureDefaultUser() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Only create Primary Profile if there are no users at all
	if len(s.users) > 0 {
		return nil
	}

	// Use the master account ID for the default profile on fresh installs.
	// DefaultAccountID ("default") is for legacy/migrated profiles and may not
	// have a corresponding row in the accounts table yet.
	_, err := s.createLocked(models.MasterAccountID, models.DefaultUserName)
	return err
}

func (s *Service) createLocked(accountID, name string) (models.User, error) {
	return s.createUserLocked(models.User{
		AccountID:       accountID,
		Name:            name,
		ActivityPrivacy: models.ActivityPrivacySharedAnonymous,
	})
}

// createUserLocked gives user a new ID and creation time and saves it.
func (s *Service) createUserLocked(user models.User) (models.User, error) {
	user.ID = uuid.NewString()

	if _, exists := s.users[user.ID]; exists {
		return models.User{}, fmt.Errorf("generated duplicate user id")
	}

	user.CreatedAt = time.Now().UTC()
	user.UpdatedAt = user.CreatedAt
	s.users[user.ID] = user

	if err := s.saveLocked(); err != nil {
		delete(s.users, user.ID)
		return models.User{}, err
	}

	return user, nil
}
