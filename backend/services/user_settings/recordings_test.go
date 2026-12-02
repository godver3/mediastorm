package user_settings

import (
	"testing"

	"novastream/models"
)

func TestRecordingPaddingSurvivesStaleFullSettingsPut(t *testing.T) {
	dir := t.TempDir()
	s, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	stale := models.UserSettings{Playback: models.PlaybackSettings{PreferredAudioLanguage: "eng"},
		Recordings: models.RecordingSettings{PaddingBeforeSeconds: models.IntPtr(180), PaddingAfterSeconds: models.IntPtr(600)}}
	if err := s.Update("p", stale); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRecordings("p", models.RecordingSettings{PaddingBeforeSeconds: models.IntPtr(300), PaddingAfterSeconds: models.IntPtr(120)}); err != nil {
		t.Fatal(err)
	}
	// Another screen saves the whole document it read before the padding changed.
	stale.Playback.PreferredAudioLanguage = "ger"
	if err := s.Update("p", stale); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reopened.Get("p")
	if got == nil || models.IntVal(got.Recordings.PaddingBeforeSeconds, -1) != 300 || models.IntVal(got.Recordings.PaddingAfterSeconds, -1) != 120 {
		t.Fatalf("padding = %+v, want 300/120", got)
	}
	if got.Playback.PreferredAudioLanguage != "ger" {
		t.Fatalf("full PUT lost its own change: %q", got.Playback.PreferredAudioLanguage)
	}
}
