package history

import (
	"testing"

	"novastream/models"
)

// Recording retention needs the item ID the client sent: normalisation
// rewrites "recording:<id>/<file>" (and stream URLs) into a catalogue ID.
func TestRecordingPlaybackObserverGetsRawItemID(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	type call struct {
		userID, itemID    string
		position, percent float64
	}
	var calls []call
	svc.SetRecordingPlaybackObserver(func(userID, itemID string, position, percent float64) {
		calls = append(calls, call{userID, itemID, position, percent})
	})
	raw := "recording:0a1b2c3d-0000-4000-8000-000000000001/Show - 2026-12-01 2015 [0a1b2c3d].ts"
	if _, err := svc.UpdatePlaybackProgress("default", models.PlaybackProgressUpdate{
		MediaType: "movie", ItemID: raw, MovieName: "Show", Position: 2700, Duration: 3000,
	}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].userID != "default" || calls[0].itemID != raw || calls[0].position != 2700 || calls[0].percent != 90 {
		t.Fatalf("observer calls = %+v", calls)
	}
	// Without a duration the reported percentage counts.
	if _, err := svc.UpdatePlaybackProgress("default", models.PlaybackProgressUpdate{
		MediaType: "movie", ItemID: raw, MovieName: "Show", PercentWatched: 40,
	}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[1].percent != 40 {
		t.Fatalf("observer calls = %+v", calls)
	}
}
