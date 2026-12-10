package user_settings

import (
	"testing"

	"novastream/models"
)

func TestUpdatePlaybackLanguagesKeepsOtherSettings(t *testing.T) {
	dir := t.TempDir()
	s, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update("adult", models.UserSettings{Playback: models.PlaybackSettings{PreferredAudioLanguage: "eng", PreferredPlayer: "native", SeekForwardSeconds: 15}}); err != nil {
		t.Fatal(err)
	}
	german, forced := " DEU ", "forced-only"
	if err := s.UpdatePlaybackLanguages("adult", PlaybackLanguages{Audio: &german, SubtitleMode: &forced}); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get("adult")
	if err != nil || got == nil {
		t.Fatalf("Get = %v, %v", got, err)
	}
	if got.Playback.PreferredAudioLanguage != "deu" || got.Playback.PreferredSubtitleMode != "forced-only" || got.Playback.PreferredSubtitleLanguage != "" {
		t.Fatalf("languages = %+v", got.Playback)
	}
	if got.Playback.PreferredPlayer != "native" || got.Playback.SeekForwardSeconds != 15 {
		t.Fatalf("other settings lost: %+v", got.Playback)
	}

	// A profile without settings of its own gets just the languages.
	spanish := "spa"
	if err := s.UpdatePlaybackLanguages("child", PlaybackLanguages{Subtitle: &spanish}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get("child"); got == nil || got.Playback.PreferredSubtitleLanguage != "spa" || got.Playback.PreferredAudioLanguage != "" {
		t.Fatalf("child = %+v", got)
	}
	if err := s.UpdatePlaybackLanguages("", PlaybackLanguages{Audio: &spanish}); err != ErrUserIDRequired {
		t.Fatalf("empty user: %v", err)
	}
}
