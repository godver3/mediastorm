package nzbfetch

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"novastream/internal/indexerpace"
	"novastream/internal/providerbreaker"
)

// TestNZBgeekBlockLastsAsLongAsItSays: a refused grab pauses the indexer for
// the stated time, and nothing more is sent or charged to the title until then.
func TestNZBgeekBlockLastsAsLongAsItSays(t *testing.T) {
	indexerpace.Reset()
	t.Cleanup(indexerpace.Reset)
	var requests, charged atomic.Int32
	f := New(budgetFunc(func(context.Context, string, string, time.Time) (time.Time, error) {
		charged.Add(1)
		return time.Time{}, nil
	}))
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		resp := response(http.StatusTooManyRequests, "error code: 1015")
		resp.Header.Set("Retry-After", "1800")
		return resp, nil
	})}
	b := providerbreaker.New()
	if _, _, err := f.Fetch(t.Context(), client, b, "https://api.nzbgeek.info/1", candidate("tmdb:movie:78"), ""); err == nil {
		t.Fatal("expected HTTP error")
	}
	allowed, until, _ := b.Allow("fixture")
	if left := time.Until(until); allowed || left < 29*time.Minute || left > 30*time.Minute {
		t.Fatalf("allowed=%v, paused for %s", allowed, left)
	}
	// The address is blocked, whatever name the indexer has.
	if _, _, err := f.Fetch(t.Context(), client, providerbreaker.New(), "https://api.nzbgeek.info/2", candidate("tmdb:movie:79"), ""); err == nil {
		t.Fatal("sent during the block")
	}
	if requests.Load() != 1 || charged.Load() != 1 {
		t.Fatalf("%d requests, %d charged, want 1 each", requests.Load(), charged.Load())
	}
}
