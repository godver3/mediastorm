package users

import (
	"strings"

	"novastream/models"
)

// CreateCopy creates a person in accountID from an existing one: colour,
// activity privacy and kids restrictions, in one save so a copy never exists
// without its restrictions. The PIN, share-link permission, linked accounts
// and icon file are not copied.
func (s *Service) CreateCopy(sourceID, accountID, name string) (models.User, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return models.User{}, ErrNameRequired
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		accountID = models.DefaultAccountID
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	source, ok := s.users[strings.TrimSpace(sourceID)]
	if !ok {
		return models.User{}, ErrUserNotFound
	}
	return s.createUserLocked(models.User{
		AccountID:          accountID,
		Name:               name,
		Color:              source.Color,
		ActivityPrivacy:    models.NormalizeActivityPrivacy(source.ActivityPrivacy),
		IsKidsProfile:      source.IsKidsProfile,
		KidsMode:           source.KidsMode,
		KidsMaxRating:      source.KidsMaxRating,
		KidsMaxMovieRating: source.KidsMaxMovieRating,
		KidsMaxTVRating:    source.KidsMaxTVRating,
		KidsAllowedLists:   append([]string(nil), source.KidsAllowedLists...),
	})
}
