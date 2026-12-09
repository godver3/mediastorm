package indexer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"novastream/config"
)

func stealthQueryService(t *testing.T) *Service {
	t.Helper()
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(config.DefaultSettings()); err != nil {
		t.Fatal(err)
	}
	return NewService(mgr, nil, nil)
}

// captureIndexer returns an indexer whose server records the query of the last
// request it receives. The same server is also wired as the stealth proxy, so
// the request lands there whether it is sent direct (non-stealth) or
// proxy-rewritten (stealth) — Rewrite preserves path and query, so the captured
// query is the exact request bytes we want to assert either way.
func captureIndexer(t *testing.T, svc *Service, captured *url.Values) config.IndexerConfig {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*captured = r.URL.Query()
		fmt.Fprint(w, `<rss><channel><item><title>X</title><guid>g</guid><link>http://e/1.nzb</link></item></channel></rss>`)
	}))
	t.Cleanup(server.Close)
	settings, err := svc.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	settings.UsenetStealth.ProxyURL = server.URL
	if err := svc.cfg.Save(settings); err != nil {
		t.Fatal(err)
	}
	return config.IndexerConfig{Name: "Test", URL: server.URL, Type: "newznab", Enabled: true}
}

func TestStealthMovieIDSearchQuery(t *testing.T) {
	svc := stealthQueryService(t)
	var q url.Values
	idx := captureIndexer(t, svc, &q)
	idx.StealthProxy = true
	idx.StealthMovieIDSearch = true
	idx.StealthAutoCategories = true

	opts := SearchOptions{Query: "The Matrix", IMDBID: "tt0133093", MediaType: "movie", usenetPreferMovieID: true}
	if _, err := svc.searchTorznab(t.Context(), idx, opts); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("t"); got != "movie" {
		t.Fatalf("t = %q, want movie", got)
	}
	if got := q.Get("imdbid"); got != "0133093" {
		t.Fatalf("imdbid = %q, want 0133093 (no tt)", got)
	}
	if got := q.Get("q"); got != "" {
		t.Fatalf("q = %q, want empty for t=movie", got)
	}
	if got := q.Get("cat"); got != "2000" {
		t.Fatalf("cat = %q, want 2000", got)
	}
}

func TestStealthMovieIDSearchFallsBackWithoutIMDB(t *testing.T) {
	svc := stealthQueryService(t)
	var q url.Values
	idx := captureIndexer(t, svc, &q)
	idx.StealthProxy = true
	idx.StealthMovieIDSearch = true

	opts := SearchOptions{Query: "The Matrix 1999", MediaType: "movie", usenetPreferMovieID: true}
	if _, err := svc.searchTorznab(t.Context(), idx, opts); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("t"); got != "search" {
		t.Fatalf("t = %q, want search without an imdbid", got)
	}
	if q.Get("q") == "" {
		t.Fatal("want a free-text q when no imdbid is available")
	}
}

func TestStealthMovieIDSearchIgnoredWithoutStealth(t *testing.T) {
	svc := stealthQueryService(t)
	var q url.Values
	idx := captureIndexer(t, svc, &q)
	idx.StealthProxy = false // not stealth-routed
	idx.StealthMovieIDSearch = true
	idx.StealthAutoCategories = true

	opts := SearchOptions{Query: "The Matrix", IMDBID: "tt0133093", MediaType: "movie", usenetPreferMovieID: true}
	if _, err := svc.searchTorznab(t.Context(), idx, opts); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("t"); got != "search" {
		t.Fatalf("t = %q, want search for a non-stealth indexer", got)
	}
	if got := q.Get("cat"); got != "" {
		t.Fatalf("cat = %q, want none for a non-stealth indexer", got)
	}
}

func TestStealthAutoCategoriesSeries(t *testing.T) {
	svc := stealthQueryService(t)
	var q url.Values
	idx := captureIndexer(t, svc, &q)
	idx.StealthProxy = true
	idx.StealthAutoCategories = true

	if _, err := svc.searchTorznab(t.Context(), idx, SearchOptions{Query: "Some Show", MediaType: "series"}); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("cat"); got != "5000" {
		t.Fatalf("cat = %q, want 5000", got)
	}
}

func TestStealthAutoCategoriesKeepsConfigured(t *testing.T) {
	svc := stealthQueryService(t)
	var q url.Values
	idx := captureIndexer(t, svc, &q)
	idx.StealthProxy = true
	idx.StealthAutoCategories = true
	idx.Categories = "2040"

	opts := SearchOptions{Query: "Some Movie", MediaType: "movie", usenetPreferMovieID: true}
	if _, err := svc.searchTorznab(t.Context(), idx, opts); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("cat"); got != "2040" {
		t.Fatalf("cat = %q, want configured 2040", got)
	}
}

func TestNewznabIMDBID(t *testing.T) {
	cases := map[string]string{
		"tt0133093":   "0133093",
		"TT0133093":   "0133093",
		"0133093":     "0133093",
		" tt0133093 ": "0133093",
		"":            "",
		"tt":          "",
		"abc":         "",
		"tt12ab34":    "",
	}
	for in, want := range cases {
		if got := newznabIMDBID(in); got != want {
			t.Errorf("newznabIMDBID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDefaultNewznabCategory(t *testing.T) {
	if got := defaultNewznabCategory("movie"); got != "2000" {
		t.Errorf("movie = %q, want 2000", got)
	}
	if got := defaultNewznabCategory("series"); got != "5000" {
		t.Errorf("series = %q, want 5000", got)
	}
	if got := defaultNewznabCategory("other"); got != "" {
		t.Errorf("other = %q, want empty", got)
	}
}
