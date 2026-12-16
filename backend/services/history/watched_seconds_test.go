package history

import (
	"testing"
	"time"

	"novastream/models"
)

func TestLiveWatchedSecondsFollowWallClock(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	const user = "user-live-seconds"
	start := time.Now().UTC().Add(-time.Hour)
	send := func(at time.Duration, position float64, paused bool) models.PlaybackProgress {
		t.Helper()
		// A live window: the position wanders inside a 30 s playlist.
		p, err := svc.UpdatePlaybackProgress(user, models.PlaybackProgressUpdate{
			MediaType: "live", ItemID: "ch7", MovieName: "Channel 7", Position: position, Duration: 30,
			IsPaused: paused, Timestamp: start.Add(at),
		})
		if err != nil {
			t.Fatalf("progress: %v", err)
		}
		return p
	}
	send(0, 20, false)
	for i := 1; i <= 12; i++ { // two minutes of 10 s heartbeats
		send(time.Duration(i)*10*time.Second, 20+float64(i%3), false)
	}
	if p := send(130*time.Second, 21, true); p.WatchedSeconds != 120 {
		t.Fatalf("after 2 min of viewing = %v s, want 120 (no duration cap)", p.WatchedSeconds)
	}
	// Paused heartbeat, then a resume 5 min later: the gap is not viewing.
	if p := send(430*time.Second, 21, false); p.WatchedSeconds != 120 {
		t.Fatalf("after pause = %v s, want 120", p.WatchedSeconds)
	}
	// Tuned in again after a long break: the break does not count.
	send(2000*time.Second, 5, false)
	if p := send(2010*time.Second, 6, false); p.WatchedSeconds != 130 {
		t.Fatalf("after retune = %v s, want 130", p.WatchedSeconds)
	}
}

func TestRewatchAddsPlaybackSeconds(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	const user = "user-rewatch-seconds"
	watched := true
	update := models.WatchHistoryUpdate{
		MediaType: "movie", ItemID: "tmdb:movie:7", Name: "Film 7", Watched: &watched,
		Source: models.WatchSourcePlayed, WatchedSeconds: 5000, ExternalIDs: map[string]string{"tmdb": "7"},
	}
	if _, err := svc.UpdateWatchHistory(user, update); err != nil {
		t.Fatalf("first watch: %v", err)
	}
	update.WatchedSeconds = 4000
	item, err := svc.UpdateWatchHistory(user, update)
	if err != nil {
		t.Fatalf("rewatch: %v", err)
	}
	if item.WatchedSeconds != 9000 {
		t.Fatalf("after rewatch = %v s, want 9000", item.WatchedSeconds)
	}
	// Marking by hand adds no time.
	update.Source, update.WatchedSeconds = models.WatchSourceMarked, 0
	if item, _ = svc.UpdateWatchHistory(user, update); item.WatchedSeconds != 9000 {
		t.Fatalf("after mark = %v s, want 9000", item.WatchedSeconds)
	}
}
