package user_settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"novastream/models"
)

// ErrCopyUndoUnavailable means a settings copy can no longer be undone: it was
// already undone, replaced by a later copy, or the settings changed since.
var ErrCopyUndoUnavailable = errors.New("these settings changed since the copy, so it can no longer be undone")

// copyUndo is what one person's settings were before the last copy into them.
type copyUndo struct {
	token   string
	before  models.UserSettings
	existed bool
	after   []byte
}

// Copy replaces targetID's settings with merge(source, target), both of them
// independent copies, and returns a token for UndoCopy. Unlike Update it can
// change the values that have their own endpoints (auto-skip, recording
// padding, sports preferences). Undo state is kept in memory only.
func (s *Service) Copy(sourceID, targetID string, merge func(source, target models.UserSettings) models.UserSettings) (string, error) {
	sourceID, targetID = strings.TrimSpace(sourceID), strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return "", ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	source, err := cloneSettings(s.settings[sourceID])
	if err != nil {
		return "", err
	}
	target, err := cloneSettings(s.settings[targetID])
	if err != nil {
		return "", err
	}
	before, err := cloneSettings(s.settings[targetID])
	if err != nil {
		return "", err
	}
	_, existed := s.settings[targetID]

	next := merge(source, target)
	next.SportsPreferences = nextSportsPreferences(before.SportsPreferences, next.SportsPreferences)
	if err := s.replaceLocked(targetID, next); err != nil {
		return "", err
	}
	after, err := json.Marshal(s.settings[targetID])
	if err != nil {
		return "", fmt.Errorf("encode copied settings: %w", err)
	}
	if s.copyUndos == nil {
		s.copyUndos = make(map[string]copyUndo)
	}
	token := uuid.NewString()
	s.copyUndos[targetID] = copyUndo{token: token, before: before, existed: existed, after: after}
	return token, nil
}

// UndoCopy puts back the settings the last Copy into targetID replaced, unless
// they have been changed since.
func (s *Service) UndoCopy(targetID, token string) error {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	undo, ok := s.copyUndos[targetID]
	if !ok || token == "" || undo.token != token {
		return ErrCopyUndoUnavailable
	}
	current, err := json.Marshal(s.settings[targetID])
	if err != nil {
		return fmt.Errorf("encode current settings: %w", err)
	}
	if !bytes.Equal(current, undo.after) {
		return ErrCopyUndoUnavailable
	}
	restored := undo.before
	// The revision still moves forward, so a client holding the copied sports
	// preferences can't save over the restored ones.
	restored.SportsPreferences = nextSportsPreferences(s.settings[targetID].SportsPreferences, restored.SportsPreferences)
	if err := s.replaceLocked(targetID, restored); err != nil {
		return err
	}
	delete(s.copyUndos, targetID)
	return nil
}

// replaceLocked stores settings, or removes the entry when they hold no
// overrides, and puts the previous entry back if saving fails.
func (s *Service) replaceLocked(userID string, settings models.UserSettings) error {
	previous, existed := s.settings[userID]
	if isSettingsEmpty(settings) {
		delete(s.settings, userID)
	} else {
		s.settings[userID] = settings
	}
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

// nextSportsPreferences returns wanted's preferences at the revision after
// current's. The current snapshot is kept when nothing changes or when either
// one can't be read.
func nextSportsPreferences(current, wanted json.RawMessage) json.RawMessage {
	if bytes.Equal(current, wanted) {
		return current
	}
	have, err := sportsSnapshot(current)
	if err != nil || have.Revision >= models.MaxSportsPreferenceRevision {
		return current
	}
	want, err := sportsSnapshot(wanted)
	if err != nil {
		return current
	}
	encoded, err := json.Marshal(models.SportsPreferenceSnapshot{Revision: have.Revision + 1, Preferences: want.Preferences})
	if err != nil {
		return current
	}
	return encoded
}

// cloneSettings deep-copies settings, so two people never share a slice, map
// or pointer.
func cloneSettings(settings models.UserSettings) (models.UserSettings, error) {
	var clone models.UserSettings
	encoded, err := json.Marshal(settings)
	if err != nil {
		return clone, fmt.Errorf("encode settings: %w", err)
	}
	if err := json.Unmarshal(encoded, &clone); err != nil {
		return clone, fmt.Errorf("decode settings: %w", err)
	}
	return clone, nil
}
