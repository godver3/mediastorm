package metadata

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"novastream/models"
)

// TVDB titles carry the metadata language in Language; the original language
// comes from TMDB, and the lookup is cached, misses included.
func TestOriginalLanguage(t *testing.T) {
	cache := newFileCache(t.TempDir(), 24)
	// A TMDB entry cached before OriginalLanguage existed: Language only.
	if err := cache.set(cacheKey("tmdb", "movie", "details", "v2", "de", "675"), models.Title{ID: "tmdb:movie:675", TMDBID: 675, Language: "en"}); err != nil {
		t.Fatal(err)
	}
	if err := cache.set(cacheKey("tmdb", "tv", "details", "v1", "de", "1399"), models.Title{ID: "tmdb:tv:1399", TMDBID: 1399, Language: "en", OriginalLanguage: "en"}); err != nil {
		t.Fatal(err)
	}
	transport := &countingTransport{}
	s := &Service{cache: cache, tmdb: newTMDBClient("test-key", "de", &http.Client{Transport: transport}, cache)}

	movie := &models.Title{ID: "tvdb:movie:128", MediaType: "movie", TMDBID: 675, Language: "deu"}
	if got := s.OriginalLanguage(t.Context(), movie); got != "en" {
		t.Fatalf("movie = %q, want en", got)
	}
	series := &models.Title{ID: "tvdb:series:121361", MediaType: "series", TMDBID: 1399, Language: "deu"}
	if got := s.OriginalLanguage(t.Context(), series); got != "en" {
		t.Fatalf("series = %q, want en", got)
	}
	// Known already, or a TMDB title: no lookup.
	if got := s.OriginalLanguage(t.Context(), &models.Title{TMDBID: 675, OriginalLanguage: "ja"}); got != "ja" {
		t.Fatalf("known = %q", got)
	}
	if got := s.OriginalLanguage(t.Context(), &models.Title{ID: "tmdb:movie:1", Language: "fr"}); got != "fr" {
		t.Fatalf("TMDB title = %q", got)
	}
	if transport.requests.Load() != 0 {
		t.Fatalf("%d TMDB requests for cached details", transport.requests.Load())
	}

	// A failed request (here: offline) is not cached: it is asked again.
	failing := &models.Title{ID: "tvdb:movie:9", MediaType: "movie", TMDBID: 404404, Language: "deu"}
	if got := s.OriginalLanguage(t.Context(), failing); got != "" {
		t.Fatalf("failing = %q, want unknown", got)
	}
	before := transport.requests.Load()
	s.OriginalLanguage(t.Context(), failing)
	if transport.requests.Load() == before {
		t.Fatal("a failed lookup was cached")
	}

	// A title TMDB says does not exist is asked once, then the miss is cached.
	notFound := &notFoundTransport{}
	s404 := &Service{cache: newFileCache(t.TempDir(), 24), tmdb: newTMDBClient("test-key", "de", &http.Client{Transport: notFound}, nil)}
	missing := &models.Title{ID: "tvdb:movie:9", MediaType: "movie", TMDBID: 404404, Language: "deu"}
	for i := 0; i < 3; i++ {
		if got := s404.OriginalLanguage(t.Context(), missing); got != "" {
			t.Fatalf("missing = %q, want unknown", got)
		}
	}
	if n := notFound.requests.Load(); n != 1 {
		t.Fatalf("TMDB requests for a missing title = %d, want 1", n)
	}

	// No TMDB ID and no TVDB client: unknown, not the metadata language.
	if got := s.OriginalLanguage(t.Context(), &models.Title{ID: "tvdb:movie:1", Language: "deu"}); got != "" {
		t.Fatalf("no IDs = %q", got)
	}
	if got := s.OriginalLanguage(t.Context(), nil); got != "" {
		t.Fatalf("nil = %q", got)
	}
}

type countingTransport struct{ requests atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.requests.Add(1)
	return nil, errors.New("offline")
}

type notFoundTransport struct{ requests atomic.Int32 }

func (c *notFoundTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.requests.Add(1)
	return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: http.NoBody, Header: http.Header{}, Request: r}, nil
}
