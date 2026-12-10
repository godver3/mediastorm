package user_settings

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	"novastream/models"
)

// Favourite channels change one at a time without touching other settings,
// also while other settings are saved at the same moment, and persist.
func TestSetFavoriteChannel(t *testing.T) {
	dir := t.TempDir()
	s, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	stored := models.UserSettings{Playback: models.PlaybackSettings{PreferredAudioLanguage: "eng"}}
	stored.LiveTV.HiddenChannels = []string{"hidden"}
	stored.LiveTV.FavoriteChannels = []string{"a"}
	if err := s.Update("p", stored); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := s.SetFavoriteChannel("p", fmt.Sprintf("ch-%d", i), true); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := s.UpdateRecordings("p", models.RecordingSettings{PaddingBeforeSeconds: models.IntPtr(i)}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := s.SetFavoriteChannel("p", "a", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFavoriteChannel("p", "ch-3", true); err != nil { // already one: unchanged
		t.Fatal(err)
	}
	reopened, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reopened.Get("p")
	if got == nil || len(got.LiveTV.FavoriteChannels) != 20 || got.Recordings.PaddingBeforeSeconds == nil {
		t.Fatalf("settings = %+v", got)
	}
	for i := 0; i < 20; i++ {
		if !slices.Contains(got.LiveTV.FavoriteChannels, fmt.Sprintf("ch-%d", i)) {
			t.Fatalf("ch-%d lost: %v", i, got.LiveTV.FavoriteChannels)
		}
	}
	if !reflect.DeepEqual(got.LiveTV.HiddenChannels, []string{"hidden"}) || got.Playback.PreferredAudioLanguage != "eng" {
		t.Fatalf("other settings changed: %+v", got)
	}
	// A profile without settings gets its first favourite.
	if err := s.SetFavoriteChannel("q", "c", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get("q"); got == nil || !reflect.DeepEqual(got.LiveTV.FavoriteChannels, []string{"c"}) {
		t.Fatalf("new profile = %+v", got)
	}
}
