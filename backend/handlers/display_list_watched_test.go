package handlers

import (
	"net/http/httptest"
	"testing"

	"novastream/models"
)

type watchedLookupHistory struct {
	fakeMetadataHistoryService
	watched map[string]bool
}

func (w *watchedLookupHistory) GetWatchHistoryItem(_, _, itemID string) (*models.WatchHistoryItem, error) {
	if w.watched[itemID] {
		return &models.WatchHistoryItem{ItemID: itemID, Watched: true}, nil
	}
	return nil, nil
}

func TestFilterWatchedPayloadDropsWatchedTitles(t *testing.T) {
	history := &watchedLookupHistory{watched: map[string]bool{"tmdb:movie:1": true}}
	payload := map[string]interface{}{
		"items": []interface{}{
			map[string]interface{}{"title": map[string]interface{}{"name": "Seen", "mediaType": "movie", "tmdbId": float64(1)}},
			map[string]interface{}{"title": map[string]interface{}{"name": "Unseen", "mediaType": "movie", "tmdbId": float64(2)}},
		},
		"total": float64(40),
	}
	got := filterWatchedPayload("u1", history, payload)
	items := got["items"].([]interface{})
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}
	if got["sourceTotal"] != float64(40) || got["total"] != 1 {
		t.Fatalf("totals: sourceTotal=%v total=%v", got["sourceTotal"], got["total"])
	}
}

func TestDisplayListHidesWatchedExceptWatchlist(t *testing.T) {
	r := httptest.NewRequest("GET", "/x?hideWatched=true", nil)
	for source, want := range map[string]bool{"watchlist": false, "continue-watching": false, "recently-watched": false, "custom-list": true, "top-ten": true, "genre": true} {
		if got := displayListHidesWatched(r, source); got != want {
			t.Errorf("%s: got %v want %v", source, got, want)
		}
	}
	if displayListHidesWatched(httptest.NewRequest("GET", "/x", nil), "genre") {
		t.Error("filter applied without the flag")
	}
}

func TestFilterWatchedWatchlistItems(t *testing.T) {
	got := filterWatchedWatchlistItems([]models.WatchlistItem{{ID: "a", WatchState: "complete"}, {ID: "b", WatchState: "partial"}, {ID: "c"}})
	if len(got) != 2 {
		t.Fatalf("expected 2, got %d", len(got))
	}
}
