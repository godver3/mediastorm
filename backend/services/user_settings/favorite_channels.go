package user_settings

import (
	"slices"
	"strings"
)

// SetFavoriteChannel adds a Live TV channel to the profile's favourites or
// removes it, leaving the rest of its settings as stored. The change happens
// under the settings lock, so it cannot undo a concurrent settings save
// (read, change and write back would).
func (s *Service) SetFavoriteChannel(userID, channelID string, favorite bool) error {
	userID, channelID = strings.TrimSpace(userID), strings.TrimSpace(channelID)
	if userID == "" {
		return ErrUserIDRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.settings[userID]
	current := previous.LiveTV.FavoriteChannels
	if slices.Contains(current, channelID) == favorite {
		return nil
	}
	updated := previous
	if favorite {
		updated.LiveTV.FavoriteChannels = append(slices.Clone(current), channelID)
	} else {
		updated.LiveTV.FavoriteChannels = slices.DeleteFunc(slices.Clone(current), func(id string) bool { return id == channelID })
	}
	s.settings[userID] = updated
	if err := s.saveLocked(); err != nil {
		if existed {
			s.settings[userID] = previous
		} else {
			delete(s.settings, userID)
		}
		return err
	}
	return nil
}
