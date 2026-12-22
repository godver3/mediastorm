package notifications

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"novastream/models"
)

func newPostTestService(t *testing.T, url string, events ...string) *Service {
	t.Helper()
	repo := newMemoryRepo()
	repo.channels["channel"] = models.NotificationChannel{
		ID: "channel", ProfileID: "profile", Type: models.NotificationChannelDiscord,
		URL: url + "/api/webhooks/1/token", Enabled: true, Events: events,
		TitleTemplate: defaultTitleTemplate, BodyTemplate: defaultBodyTemplate,
	}
	service := New(repo)
	t.Cleanup(service.Close)
	return service
}

// Discord can create the message and still reply too late. Reposting then
// leaves an orphaned duplicate that can never be edited or deleted.
func TestPostIsNotRepeatedWhenReplyTimesOut(t *testing.T) {
	for _, event := range []string{models.NotificationEventWatchProgress, models.NotificationEventWatchStarted} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				posts.Add(1)
				<-r.Context().Done()
			}))
			defer server.Close()
			service := newPostTestService(t, server.URL, event)
			service.postTimeout = 50 * time.Millisecond

			service.HandlePlaybackUpdate("profile", models.PlaybackProgressUpdate{
				MediaType: "movie", ItemID: "tmdb:1", MovieName: "Movie", Duration: 100,
			}, 1)
			// Retries used to follow after 250 ms and 500 ms.
			time.Sleep(1200 * time.Millisecond)
			if got := posts.Load(); got != 1 {
				t.Fatalf("POST count = %d, want 1", got)
			}
		})
	}
}

func TestPostIsRetriedWhenDestinationRejectsIt(t *testing.T) {
	var posts atomic.Int32
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"id":"message"}`))
		close(done)
	}))
	defer server.Close()
	service := newPostTestService(t, server.URL, models.NotificationEventWatchProgress)

	service.HandlePlaybackUpdate("profile", models.PlaybackProgressUpdate{
		MediaType: "movie", ItemID: "tmdb:1", MovieName: "Movie", Duration: 100,
	}, 1)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("rejected POST was not retried")
	}
}

func TestPostWebhookClassifiesFailures(t *testing.T) {
	status := http.StatusGatewayTimeout
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	service := newPostTestService(t, server.URL)
	post := func() error {
		_, err := service.postWebhook(t.Context(), server.URL+"/secret-token", []byte(`{}`))
		return err
	}
	if err := post(); !errors.Is(err, errPostMayHaveLanded) {
		t.Fatalf("504 must not be retried: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := post(); err == nil || errors.Is(err, errPostMayHaveLanded) {
		t.Fatalf("503 should be retryable: %v", err)
	}
	server.Close()
	err := post()
	if err == nil || errors.Is(err, errPostMayHaveLanded) {
		t.Fatalf("refused connection should be retryable: %v", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("error exposes the webhook URL: %v", err)
	}
}
