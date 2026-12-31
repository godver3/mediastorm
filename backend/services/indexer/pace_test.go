package indexer

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/indexerpace"
	"novastream/internal/providerbreaker"
	"novastream/models"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestSearchKeepsNZBgeeksBlockTime: a refused search pauses NZBgeek for the
// time it states, and the next search is not sent.
func TestSearchKeepsNZBgeeksBlockTime(t *testing.T) {
	indexerpace.Reset()
	t.Cleanup(indexerpace.Reset)
	svc := stealthQueryService(t)
	svc.providerBreaker = providerbreaker.New()
	var requests atomic.Int32
	svc.httpc = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1800"}}, Body: http.NoBody}, nil
	})}
	idx := config.IndexerConfig{Name: "Geek", URL: "https://api.nzbgeek.info", APIKey: "k", Type: "newznab", Enabled: true}
	for _, query := range []string{"A", "B"} {
		if _, err := svc.searchTorznab(t.Context(), idx, SearchOptions{Query: query, MediaType: "movie"}); err == nil {
			t.Fatalf("search %s: no error", query)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
	allowed, until, _ := svc.providerBreaker.Allow("Geek")
	if left := time.Until(until); allowed || left < 29*time.Minute || left > 30*time.Minute {
		t.Errorf("allowed=%v, paused for %s", allowed, left)
	}
}

// TestUnsentSearchMakesResultsIncomplete: what the other searches found is
// used but only kept briefly, and finding nothing is not "nothing exists".
func TestUnsentSearchMakesResultsIncomplete(t *testing.T) {
	busy := fmt.Errorf("search not sent: %w", indexerpace.ErrBusy)
	other := errors.New("timeout")
	if !errors.Is(keepBusyError(keepBusyError(nil, busy), other), indexerpace.ErrBusy) || keepBusyError(other, busy) != busy || keepBusyError(nil, other) != other {
		t.Error("the error to remember is wrong")
	}
	found := func() []models.NZBResult { return []models.NZBResult{{Title: "X"}} }
	for _, err := range []error{nil, other} {
		if results, got := partialIfBusy(found(), err); got != nil || len(results) != 1 || searchResultsIncomplete(results) {
			t.Errorf("after %v: %v, %v", err, results, got)
		}
		if _, got := partialIfBusy(nil, err); got != nil {
			t.Errorf("no results after %v: %v", err, got)
		}
	}
	if results, err := partialIfBusy(found(), busy); err != nil || len(results) != 1 || !searchResultsIncomplete(results) {
		t.Errorf("after an unsent search: %v, %v", results, err)
	}
	if _, err := partialIfBusy(nil, busy); !errors.Is(err, indexerpace.ErrBusy) {
		t.Errorf("no results after an unsent search: %v", err)
	}
}
