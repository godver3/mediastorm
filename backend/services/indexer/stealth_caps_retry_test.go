package indexer

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"novastream/config"
)

// failCaps runs one handshake for key that reads no caps answer.
func failCaps(t *testing.T, svc *Service, key string, autoCategories bool) {
	t.Helper()
	done := svc.startStealthCaps(key, autoCategories)
	if done == nil {
		t.Fatal("want a handshake to start")
	}
	svc.finishStealthCaps(key, done, nil, nil, false)
}

// capsDueAfter reports whether a handshake for key starts once the last one
// lies ago in the past.
func capsDueAfter(svc *Service, key string, ago time.Duration, autoCategories bool) bool {
	svc.stealthCapsMu.Lock()
	svc.stealthCaps[key].at = time.Now().Add(-ago)
	svc.stealthCapsMu.Unlock()
	done := svc.startStealthCaps(key, autoCategories)
	if done == nil {
		return false
	}
	svc.finishStealthCaps(key, done, nil, nil, false)
	return true
}

func TestStealthCapsRetryBacksOff(t *testing.T) {
	svc := stealthQueryService(t)
	key := "k"
	failCaps(t, svc, key, true)
	for _, want := range []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour} {
		if capsDueAfter(svc, key, want-time.Minute, true) {
			t.Fatalf("retry before %s", want)
		}
		if !capsDueAfter(svc, key, want+time.Minute, true) {
			t.Fatalf("no retry after %s", want)
		}
	}
	// A read answer ends the back-off.
	svc.stealthCapsMu.Lock()
	svc.stealthCaps[key].at = time.Time{}
	svc.stealthCapsMu.Unlock()
	done := svc.startStealthCaps(key, true)
	svc.finishStealthCaps(key, done, nil, []string{"5000"}, true)
	if got := svc.stealthCaps[key].failures; got != 0 {
		t.Fatalf("failures = %d after a read answer, want 0", got)
	}
}

// With only the caps toggle on nothing needs the categories, so a failed
// handshake waits the full interval like a read one: no extra caps requests
// for an indexer that refuses them.
func TestStealthCapsOnlyFailureKeepsFullInterval(t *testing.T) {
	svc := stealthQueryService(t)
	key := "caps-only"
	failCaps(t, svc, key, false)
	if capsDueAfter(svc, key, 5*time.Hour, false) {
		t.Fatal("want no retry before stealthCapsInterval for a caps-only indexer")
	}
	if !capsDueAfter(svc, key, stealthCapsInterval+time.Minute, false) {
		t.Fatal("want a handshake after stealthCapsInterval")
	}

	// The search path passes it on: a caps-only indexer that answers caps with
	// 403 is asked once.
	srvSvc := stealthQueryService(t)
	srv := newCapsSearchServer(t, srvSvc, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}, 0)
	idx := srv.idx
	idx.StealthAutoCategories = false
	idx.StealthCapsHandshake = true
	if _, err := srvSvc.searchTorznab(t.Context(), idx, SearchOptions{Query: "A", MediaType: "series"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return srvSvc.stealthCapsCategories(stealthCapsKey(idx), "5000").failures == 1 })
	srvSvc.stealthCapsMu.Lock()
	srvSvc.stealthCaps[stealthCapsKey(idx)].at = time.Now().Add(-stealthCapsRetryInterval - time.Minute)
	srvSvc.stealthCapsMu.Unlock()
	if _, err := srvSvc.searchTorznab(t.Context(), idx, SearchOptions{Query: "B", MediaType: "series"}); err != nil {
		t.Fatal(err)
	}
	if n := srv.capsHits.Load(); n != 1 {
		t.Fatalf("caps requests = %d, want 1 within the interval", n)
	}
}

// An indexer whose caps keep failing costs a search no wait after the first
// failure, also while a retry is in flight.
func TestStealthAutoCategoriesNoWaitAfterFailure(t *testing.T) {
	old := stealthCapsWait
	stealthCapsWait = 2 * time.Second
	t.Cleanup(func() { stealthCapsWait = old })

	svc := stealthQueryService(t)
	idx := config.IndexerConfig{Name: "T", URL: "https://i.example", StealthProxy: true, StealthAutoCategories: true}
	key := stealthCapsKey(idx)
	failCaps(t, svc, key, true)
	svc.stealthCapsMu.Lock()
	svc.stealthCaps[key].at = time.Now().Add(-stealthCapsRetryInterval - time.Minute)
	svc.stealthCapsMu.Unlock()
	if svc.startStealthCaps(key, true) == nil { // retry in flight, never finished here
		t.Fatal("want a retry")
	}
	start := time.Now()
	got, pending := svc.stealthAutoCategories(t.Context(), idx, "series")
	if got != "5000" || pending {
		t.Fatalf("cat = %q pending = %v, want 5000 and not pending", got, pending)
	}
	if waited := time.Since(start); waited > 500*time.Millisecond {
		t.Fatalf("waited %s for a retry, want no wait after a failure", waited)
	}
}

// A search that stopped waiting for the first caps is not reused: once the
// caps are in, the same search asks the indexer again with its categories.
func TestStealthAutoCategoriesPendingSearchNotReused(t *testing.T) {
	old := stealthCapsWait
	stealthCapsWait = 100 * time.Millisecond
	t.Cleanup(func() { stealthCapsWait = old })

	svc := stealthQueryService(t)
	release := make(chan struct{})
	srv := newCapsSearchServer(t, svc, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			fmt.Fprint(w, capsXML)
		case <-r.Context().Done():
		}
	}, 0)
	opts := SearchOptions{Query: "Some Show S01E03", MediaType: "series"}
	results, err := svc.searchTorznab(t.Context(), srv.idx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !searchResultsIncomplete(results) {
		t.Fatal("want the results of a search without the first caps marked incomplete")
	}
	close(release)
	waitFor(t, func() bool { return svc.stealthCapsCategories(stealthCapsKey(srv.idx), "5000").known })

	results, err = svc.searchTorznab(t.Context(), srv.idx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if searchResultsIncomplete(results) {
		t.Fatal("want complete results once caps are known")
	}
	srv.mu.Lock()
	cats := append([]string(nil), srv.cats...)
	srv.mu.Unlock()
	if len(cats) != 2 || cats[0] != "5000" || cats[1] != "5000,5100,5200,100010" {
		t.Fatalf("searches = %v, want 5000 then the caps categories", cats)
	}
}

// Categories the caller asks for win without waiting for caps.
func TestStealthAutoCategoriesCallerCategoriesDoNotWait(t *testing.T) {
	old := stealthCapsWait
	stealthCapsWait = 2 * time.Second
	t.Cleanup(func() { stealthCapsWait = old })

	svc := stealthQueryService(t)
	release := make(chan struct{})
	srv := newCapsSearchServer(t, svc, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}, 0)
	t.Cleanup(func() { close(release) })
	start := time.Now()
	if _, err := svc.searchTorznab(t.Context(), srv.idx, SearchOptions{Query: "A", MediaType: "series", Categories: []string{"5030"}}); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("waited %s, want no wait with the caller's categories", waited)
	}
	if got := srv.last.Get("cat"); got != "5030" {
		t.Fatalf("cat = %q, want the caller's 5030", got)
	}
}

func TestCapsCategoryFamilyNames(t *testing.T) {
	for name, want := range map[string]string{
		"TV Shows (German)": "tv",
		"Serien":            "tv",
		"Séries":            "tv",
		"Series HD":         "tv",
		"Television":        "tv",
		"Filme":             "movie",
		"Películas":         "movie",
		"Kino":              "movie",
		"Movies XXX":        "",
		"TV/XXX":            "",
		"Adult Movies":      "",
		"Music":             "",
		"Dokus":             "",
	} {
		if got := capsCategoryFamily(100100, name); got != want {
			t.Errorf("%q = %q, want %q", name, got, want)
		}
	}
	if got := capsCategoryFamily(5100, "TV - DE"); got != "tv" {
		t.Errorf("5100 = %q, want tv by its range", got)
	}
}

func TestStealthCapsForgetsUnusedIndexers(t *testing.T) {
	svc := stealthQueryService(t)
	failCaps(t, svc, "old", true)
	svc.stealthCapsMu.Lock()
	svc.stealthCaps["old"].at = time.Now().Add(-stealthCapsForget - time.Hour)
	svc.stealthCapsMu.Unlock()
	failCaps(t, svc, "new", true)
	svc.stealthCapsMu.Lock()
	_, kept := svc.stealthCaps["old"]
	svc.stealthCapsMu.Unlock()
	if kept {
		t.Fatal("want the state of an indexer unused for stealthCapsForget dropped")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
