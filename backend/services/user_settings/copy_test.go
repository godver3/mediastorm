package user_settings

import (
	"errors"
	"testing"

	"novastream/models"
)

func TestCopyAndUndo(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := models.UserSettings{}
	source.Playback.PreferredAudioLanguage = "fra"
	source.LiveTV.FavoriteChannels = []string{"one"}
	if err := svc.Update("source", source); err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateSkipping("source", SkipPreferences{Intro: models.BoolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateSportsPreferences("source", 0, models.EmptySportsPreferences()); err != nil {
		t.Fatal(err)
	}
	all := func(from, _ models.UserSettings) models.UserSettings { return from }

	token, err := svc.Copy("source", "target", all)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get("target")
	if got == nil || got.Playback.PreferredAudioLanguage != "fra" || !models.BoolVal(got.Playback.IntroAutoSkip, false) {
		t.Fatalf("copied settings = %+v", got)
	}
	got.LiveTV.FavoriteChannels[0] = "changed"
	if original, _ := svc.Get("source"); original.LiveTV.FavoriteChannels[0] != "one" {
		t.Fatal("copy shares data with the source")
	}
	got.LiveTV.FavoriteChannels[0] = "one"

	if err := svc.UndoCopy("target", "wrong"); !errors.Is(err, ErrCopyUndoUnavailable) {
		t.Fatalf("wrong token: %v", err)
	}
	if err := svc.UndoCopy("target", token); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.Get("target"); got != nil && got.Playback.PreferredAudioLanguage != "" {
		t.Fatalf("undo left %+v", got)
	}
	if err := svc.UndoCopy("target", token); !errors.Is(err, ErrCopyUndoUnavailable) {
		t.Fatalf("second undo: %v", err)
	}

	token, err = svc.Copy("source", "target", all)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetFavoriteChannel("target", "two", true); err != nil {
		t.Fatal(err)
	}
	if err := svc.UndoCopy("target", token); !errors.Is(err, ErrCopyUndoUnavailable) {
		t.Fatalf("undo after a change: %v", err)
	}
}

func TestCopyMovesSportsRevisionForward(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for revision := uint64(0); revision < 3; revision++ {
		if _, err := svc.UpdateSportsPreferences("target", revision, models.EmptySportsPreferences()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.UpdateSportsPreferences("source", 0, models.EmptySportsPreferences()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Copy("source", "target", func(from, _ models.UserSettings) models.UserSettings { return from }); err != nil {
		t.Fatal(err)
	}
	snapshot, err := svc.GetSportsPreferences("target")
	if err != nil || snapshot.Revision != 4 {
		t.Fatalf("revision = %d, err %v; want 4", snapshot.Revision, err)
	}
}
