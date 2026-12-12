package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"novastream/models"
)

// ageStream makes a tracked stream look idle for d: no bytes, no heartbeat.
func ageStream(t *testing.T, tracker *StreamTracker, id string, d time.Duration) {
	t.Helper()
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	s, ok := tracker.streams[id]
	if !ok {
		t.Fatalf("stream %s not tracked", id)
	}
	past := time.Now().Add(-d)
	s.StartTime = past
	s.LastActivity = past
	if s.activityCounter != nil {
		atomic.StoreInt64(s.activityCounter, past.UnixNano())
	}
	atomic.StoreInt64(&s.heartbeatNanos, 0)
}

func startMovieStream(tracker *StreamTracker, profile, item, path string) string {
	req := httptest.NewRequest(http.MethodGet, "/video/stream?profileId="+profile+"&mediaType=movie&itemId="+item, nil)
	req.RemoteAddr = "203.0.113.7:5000"
	id, _, _ := tracker.StartStreamWithAccount(req, path, 1000, 0, 0, "acct-"+profile)
	return id
}

func TestIdleAbandonedStreamReleasesSlot(t *testing.T) {
	tracker := newTestTracker()
	stale := startMovieStream(tracker, "p1", "tmdb:movie:1", "/a.mkv")
	startMovieStream(tracker, "p2", "tmdb:movie:2", "/b.mkv")

	if got := tracker.CountPlaybackSlots(); got != 2 {
		t.Fatalf("slots = %d, want 2", got)
	}
	ageStream(t, tracker, stale, streamSlotIdleTimeout+time.Minute)
	if got := tracker.CountPlaybackSlots(); got != 1 {
		t.Fatalf("slots after idle = %d, want 1", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/video/stream?profileId=p3&mediaType=movie&itemId=tmdb:movie:3", nil)
	if _, exceeds := tracker.WouldExceedGlobalLimit(req, "/c.mkv", 2); exceeds {
		t.Fatal("new playback refused although the only other slot holder is abandoned")
	}
}

func TestHeartbeatKeepsPausedStreamSlot(t *testing.T) {
	tracker := newTestTracker()
	id := startMovieStream(tracker, "p1", "tmdb:movie:1", "/a.mkv")
	ageStream(t, tracker, id, streamSlotIdleTimeout+time.Minute)

	tracker.ObservePlaybackActivity("p1", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "tmdb:movie:1",
		IsPaused:  true,
	}, 10)

	if got := tracker.CountPlaybackSlots(); got != 1 {
		t.Fatalf("paused playback with fresh heartbeat: slots = %d, want 1", got)
	}
}

func TestReapIdleStreamsCancelsAbandonedTransports(t *testing.T) {
	tracker := newTestTracker()
	stale := startMovieStream(tracker, "p1", "tmdb:movie:1", "/a.mkv")
	fresh := startMovieStream(tracker, "p2", "tmdb:movie:2", "/b.mkv")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.SetStreamCancel(stale, cancel)
	ageStream(t, tracker, stale, streamReapIdleTimeout+time.Minute)

	if n := tracker.ReapIdleStreams(time.Now()); n != 1 {
		t.Fatalf("reaped %d, want 1", n)
	}
	if ctx.Err() == nil {
		t.Fatal("reaped stream's transport was not cancelled")
	}
	if _, ok := tracker.GetStream(stale); ok {
		t.Fatal("reaped stream still tracked")
	}
	if _, ok := tracker.GetStream(fresh); !ok {
		t.Fatal("active stream was reaped")
	}
}
