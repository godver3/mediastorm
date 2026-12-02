package user_settings

import (
	"strings"

	"novastream/models"
)

// UpdateRecordings sets only the profile's default recording padding. A full settings PUT
// keeps the stored padding (see Update): clients send back the whole document they last
// read, so a stale copy from another screen or device would otherwise undo a padding change.
func (s *Service) UpdateRecordings(userID string, recordings models.RecordingSettings) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ErrUserIDRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.settings[userID]
	updated := previous
	updated.Recordings = recordings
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
