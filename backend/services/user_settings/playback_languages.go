package user_settings

import "strings"

// PlaybackLanguages patches a profile's preferred audio and subtitle
// languages and subtitle mode. Nil means unchanged; an empty string clears
// the profile's own value, so the server default applies again.
type PlaybackLanguages struct {
	Audio        *string
	Subtitle     *string
	SubtitleMode *string
}

// UpdatePlaybackLanguages stores the supplied language settings and keeps
// every other setting of the profile, like UpdateSkipping.
func (s *Service) UpdatePlaybackLanguages(userID string, patch PlaybackLanguages) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ErrUserIDRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.settings[userID]
	updated := previous
	if patch.Audio != nil {
		updated.Playback.PreferredAudioLanguage = sanitizeLanguageCode(*patch.Audio)
	}
	if patch.Subtitle != nil {
		updated.Playback.PreferredSubtitleLanguage = sanitizeLanguageCode(*patch.Subtitle)
	}
	if patch.SubtitleMode != nil {
		updated.Playback.PreferredSubtitleMode = strings.TrimSpace(strings.Trim(*patch.SubtitleMode, "'\""))
	}
	if existed && updated.Playback.PreferredAudioLanguage == previous.Playback.PreferredAudioLanguage &&
		updated.Playback.PreferredSubtitleLanguage == previous.Playback.PreferredSubtitleLanguage &&
		updated.Playback.PreferredSubtitleMode == previous.Playback.PreferredSubtitleMode {
		return nil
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
