package main

import (
	"strings"

	"novastream/config"
	"novastream/internal/jellyfinbridge"
	"novastream/services/user_settings"
)

// bridgePlaybackLanguages gives the Jellyfin bridge a profile's effective
// playback languages: the profile's own settings over the server's.
func bridgePlaybackLanguages(cfg *config.Manager, userSettings *user_settings.Service) func(string) (jellyfinbridge.PlaybackLanguages, error) {
	if userSettings == nil {
		return nil
	}
	return func(profileID string) (jellyfinbridge.PlaybackLanguages, error) {
		current, err := cfg.Load()
		if err != nil {
			return jellyfinbridge.PlaybackLanguages{}, err
		}
		langs := jellyfinbridge.PlaybackLanguages{
			Audio:        current.Playback.PreferredAudioLanguage,
			Subtitle:     current.Playback.PreferredSubtitleLanguage,
			SubtitleMode: current.Playback.PreferredSubtitleMode,
		}
		own, err := userSettings.Get(profileID)
		if err != nil {
			return jellyfinbridge.PlaybackLanguages{}, err
		}
		if own != nil {
			overrideLanguage(&langs.Audio, own.Playback.PreferredAudioLanguage)
			overrideLanguage(&langs.Subtitle, own.Playback.PreferredSubtitleLanguage)
			overrideLanguage(&langs.SubtitleMode, own.Playback.PreferredSubtitleMode)
		}
		return langs, nil
	}
}

// overrideLanguage replaces *dst with a profile's own setting, if it has one.
func overrideLanguage(dst *string, own string) {
	if v := strings.TrimSpace(strings.Trim(own, "'\"")); v != "" {
		*dst = v
	}
}

// bridgeSetPlaybackLanguages stores languages chosen in a Jellyfin client as
// the profile's own playback settings.
func bridgeSetPlaybackLanguages(userSettings *user_settings.Service) func(string, *string, *string, *string) error {
	if userSettings == nil {
		return nil
	}
	return func(profileID string, audio, subtitle, subtitleMode *string) error {
		return userSettings.UpdatePlaybackLanguages(profileID, user_settings.PlaybackLanguages{Audio: audio, Subtitle: subtitle, SubtitleMode: subtitleMode})
	}
}
