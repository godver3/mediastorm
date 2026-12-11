package scheduler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"novastream/config"
	"novastream/services/scrob"
)

// fakeScrob serves the list endpoints the watchlist sync uses.
type fakeScrob struct {
	mu      sync.Mutex
	lists   map[int]string // id → name
	items   map[int][]scrob.ListItem
	nextID  int
	added   []string
	removed []int
	logins  int
}

func newFakeScrob(t *testing.T) (*fakeScrob, *httptest.Server) {
	t.Helper()
	f := &fakeScrob{lists: map[int]string{}, items: map[int][]scrob.ListItem{}, nextID: 100}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/api/proxy")
		write := r.Method != http.MethodGet
		if write && path != "/auth/login" && r.Header.Get("Authorization") != "Bearer jwt" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var listID, itemID int
		switch {
		case path == "/auth/login":
			f.logins++
			json.NewEncoder(w).Encode(map[string]string{"access_token": "jwt", "token_type": "bearer"})
		case path == "/lists" && r.Method == http.MethodGet:
			out := []scrob.ListSummary{}
			for id, name := range f.lists {
				out = append(out, scrob.ListSummary{ID: id, Name: name})
			}
			json.NewEncoder(w).Encode(map[string]any{"lists": out})
		case path == "/lists" && r.Method == http.MethodPost:
			var body struct{ Name string }
			json.NewDecoder(r.Body).Decode(&body)
			f.nextID++
			f.lists[f.nextID] = body.Name
			json.NewEncoder(w).Encode(scrob.ListSummary{ID: f.nextID, Name: body.Name})
		case sscan(path, "/lists/%d/items/%d", &listID, &itemID) && r.Method == http.MethodDelete:
			f.removed = append(f.removed, itemID)
			kept := f.items[listID][:0]
			for _, it := range f.items[listID] {
				if it.ID != itemID {
					kept = append(kept, it)
				}
			}
			f.items[listID] = kept
			w.Write([]byte(`{}`))
		case sscan(path, "/lists/%d/items", &listID) && r.Method == http.MethodPost:
			var body struct {
				TMDBID    int    `json:"tmdb_id"`
				MediaType string `json:"media_type"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			f.added = append(f.added, fmt.Sprintf("%s:%d", body.MediaType, body.TMDBID))
			f.nextID++
			it := scrob.ListItem{ID: f.nextID}
			it.Media.TMDBID, it.Media.Type = body.TMDBID, body.MediaType
			f.items[listID] = append(f.items[listID], it)
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{}`))
		case sscan(path, "/lists/%d", &listID) && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(map[string]any{"id": listID, "name": f.lists[listID], "items": f.items[listID]})
		default:
			t.Errorf("unexpected Scrob request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func sscan(path, format string, args ...any) bool {
	n, err := fmt.Sscanf(path, format, args...)
	return err == nil && n == len(args) && fmt.Sprintf(format, derefInts(args)...) == path
}

func derefInts(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = *(a.(*int))
	}
	return out
}

func (f *fakeScrob) addItem(listID, itemID, tmdbID int, mediaType, title string) {
	it := scrob.ListItem{ID: itemID}
	it.Media.TMDBID, it.Media.Type, it.Media.Title = tmdbID, mediaType, title
	f.items[listID] = append(f.items[listID], it)
}

func runScrobWatchlist(t *testing.T, svc *Service, baseURL, direction, deleteBehavior string) SyncResult {
	t.Helper()
	var tracker *watchlistRemovalTracker
	if direction == "bidirectional" {
		var err error
		if tracker, err = svc.newWatchlistRemovalTracker("task", "scrob", "acc", "profile-1"); err != nil {
			t.Fatal(err)
		}
	}
	since := time.Now().Add(-time.Minute)
	account := &config.ScrobAccount{BaseURL: baseURL, APIKey: "key", Username: "u", Password: "p"}
	res, err := svc.syncScrobWatchlist(scrob.NewClient(), account, "", "profile-1", direction, "scrob:acc:task", deleteBehavior, &since, false, tracker)
	if err != nil {
		t.Fatalf("syncScrobWatchlist: %v", err)
	}
	return res
}

func TestScrobWatchlist_ImportFromWatchlistList(t *testing.T) {
	svc, watchlistSvc := newPlexBidirectionalTestService(t)
	f, srv := newFakeScrob(t)
	f.lists[1] = "Other"
	f.lists[2] = "watchlist"
	f.addItem(1, 10, 1, "movie", "Wrong List")
	f.addItem(2, 11, 329865, "movie", "Arrival")
	f.addItem(2, 12, 1399, "series", "Game of Thrones")
	f.addItem(2, 13, 5, "episode", "An Episode")

	runScrobWatchlist(t, svc, srv.URL, "source_to_target", "additive")

	items, _ := watchlistSvc.List("profile-1")
	names := localNames(t, items)
	if !names["Arrival"] || !names["Game of Thrones"] || names["Wrong List"] || names["An Episode"] || len(items) != 2 {
		t.Fatalf("local = %v", names)
	}
	if f.logins != 0 {
		t.Fatal("an import should not log in")
	}
}

func TestScrobWatchlist_ExportCreatesWatchlist(t *testing.T) {
	svc, watchlistSvc := newPlexBidirectionalTestService(t)
	seedDune(t, watchlistSvc, "")
	f, srv := newFakeScrob(t)

	runScrobWatchlist(t, svc, srv.URL, "target_to_source", "additive")

	if len(f.lists) != 1 || f.lists[101] != "Watchlist" {
		t.Fatalf("lists = %v, want a created Watchlist", f.lists)
	}
	if len(f.added) != 1 || f.added[0] != "movie:438631" {
		t.Fatalf("added = %v", f.added)
	}
}

func TestScrobWatchlist_BidirectionalRemovals(t *testing.T) {
	svc, watchlistSvc := newPlexBidirectionalTestService(t)
	svc.SetHistorySyncSnapshotStore(newMemoryHistorySnapshotStore())
	seedDune(t, watchlistSvc, "")
	f, srv := newFakeScrob(t)
	f.lists[2] = "Watchlist"
	f.addItem(2, 11, 329865, "movie", "Arrival")

	runScrobWatchlist(t, svc, srv.URL, "bidirectional", "delete")
	if len(f.added) != 1 || f.added[0] != "movie:438631" {
		t.Fatalf("added = %v, want Dune exported", f.added)
	}
	items, _ := watchlistSvc.List("profile-1")
	if names := localNames(t, items); !names["Arrival"] || !names["Dune"] {
		t.Fatalf("local = %v", names)
	}

	// Arrival removed on Scrob, Dune removed locally.
	f.mu.Lock()
	f.items[2] = f.items[2][1:]
	f.mu.Unlock()
	if _, err := watchlistSvc.Remove("profile-1", "movie", "tmdb:movie:438631"); err != nil {
		t.Fatal(err)
	}
	runScrobWatchlist(t, svc, srv.URL, "bidirectional", "delete")

	items, _ = watchlistSvc.List("profile-1")
	if names := localNames(t, items); names["Arrival"] || names["Dune"] {
		t.Fatalf("local = %v, want both gone", names)
	}
	if len(f.removed) != 1 || len(f.items[2]) != 0 {
		t.Fatalf("removed = %v, remaining = %v", f.removed, f.items[2])
	}
}
