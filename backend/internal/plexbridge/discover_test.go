package plexbridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
)

// catalogueFake is Plex's metadata service with one show (its first season
// and episode) and one film, answering the server's token only.
type catalogueFake struct {
	mu    sync.Mutex
	asked map[string]int
	srv   *httptest.Server
}

func newCatalogueFake(t *testing.T) *catalogueFake {
	f := &catalogueFake{asked: map[string]int{}}
	answers := map[string]string{
		"a0": `{"guid":"plex://show/a0","type":"show","title":"Attack on Titan","year":2013,"Guid":[{"id":"imdb://tt2560140"},{"id":"tmdb://1429"},{"id":"tvdb://267440"}]}`,
		"a1": `{"guid":"plex://season/a1","type":"season","title":"Season 1","index":1,"parentGuid":"plex://show/a0","Guid":[{"id":"tmdb://3788"}]}`,
		"a2": `{"guid":"plex://episode/a2","type":"episode","title":"To You, in 2000 Years","index":1,"parentIndex":1,"parentGuid":"plex://season/a1","grandparentGuid":"plex://show/a0","Guid":[{"id":"tmdb://65480"}]}`,
		"b0": `{"guid":"plex://movie/b0","type":"movie","title":"The Matrix","year":1999,"Guid":[{"id":"imdb://tt0133093"}]}`,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/library/metadata/")
		f.mu.Lock()
		f.asked[key]++
		f.mu.Unlock()
		if r.Header.Get("X-Plex-Token") != "server-token" {
			http.Error(w, `{"Error":{"statusCode":401}}`, http.StatusUnauthorized)
			return
		}
		body, ok := answers[key]
		if !ok {
			http.Error(w, `{"Error":{"statusCode":404}}`, http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"MediaContainer":{"size":1,"Metadata":[%s]}}`, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *catalogueFake) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked[key]
}

func newCatalogueServer(t *testing.T, f *catalogueFake, linked bool) *testServer {
	core := &testCore{routes: map[string]http.HandlerFunc{}}
	s := New(Deps{CacheDir: t.TempDir(), Core: core, Sessions: testSessions{}, Users: testUsers{}, PlexTV: f.srv.URL}, config.PlexBridgeSettings{}, strings.Repeat("a", 40))
	t.Cleanup(func() { s.link.stop(); s.ids.close() })
	if linked {
		s.link.mu.Lock()
		s.link.st.ServerToken = "server-token"
		s.link.mu.Unlock()
	}
	core.answer("GET /userviews", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{
		{ID: "films", Name: "Movies", CollectionType: dto.CollectionMovies},
		{ID: "shows", Name: "TV Shows", CollectionType: dto.CollectionTVShows},
	}})
	year := func(n int) *int { return &n }
	core.handle("GET /items", func(w http.ResponseWriter, r *http.Request) {
		var items []dto.BaseItemDto
		switch r.URL.Query().Get("IncludeItemTypes") {
		case dto.KindSeries:
			items = []dto.BaseItemDto{
				{ID: "junior", Name: "Attack on Titan: Junior High", Type: dto.KindSeries, ProviderIDs: map[string]string{"Tmdb": "64196"}},
				{ID: "aot", Name: "Attack on Titan", Type: dto.KindSeries, ProviderIDs: map[string]string{"Tvdb": "267440"}},
			}
		case dto.KindMovie: // no ids: found by name and year
			items = []dto.BaseItemDto{
				{ID: "matrix99", Name: "The Matrix", Type: dto.KindMovie, ProductionYear: year(1999)},
				{ID: "matrix21", Name: "The Matrix Resurrections", Type: dto.KindMovie, ProductionYear: year(2021)},
			}
		}
		_ = json.NewEncoder(w).Encode(dto.QueryResult[dto.BaseItemDto]{Items: items})
	})
	one, two := 1, 2
	core.answer("GET /shows/aot/seasons", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{
		{ID: "aot-s1", Name: "Season 1", Type: dto.KindSeason, IndexNumber: &one, SeriesID: "aot"},
	}})
	core.answer("GET /shows/aot/episodes", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{
		{ID: "aot-e1", Name: "To You", Type: dto.KindEpisode, ParentIndexNumber: &one, IndexNumber: &one, SeriesID: "aot", SeasonID: "aot-s1"},
		{ID: "aot-e2", Name: "That Day", Type: dto.KindEpisode, ParentIndexNumber: &one, IndexNumber: &two, SeriesID: "aot", SeasonID: "aot-s1"},
	}})
	return &testServer{Server: s, t: t, core: core, profile: "p1"}
}

func TestTitlesOfPlexsCatalogue(t *testing.T) {
	f := newCatalogueFake(t)
	s := newCatalogueServer(t, f, true)
	cases := []struct{ path, want, section string }{
		{"/library/all?type=4&guid=plex://episode/a2", "aot-e1", "shows"},
		{"/library/all?type=3&show.guid=plex://show/a0&season.index=1", "aot-s1", "shows"},
		{"/library/all?type=3&guid=plex://season/a1", "aot-s1", "shows"},
		{"/library/all?type=2&guid=plex://show/a0", "aot", "shows"},
		{"/library/all?type=1&guid=plex://movie/b0", "matrix99", "films"},
	}
	for _, c := range cases {
		got := s.tree(http.MethodGet, c.path).list("Metadata")
		if len(got) != 1 {
			t.Errorf("%s: %d items, want 1", c.path, len(got))
			continue
		}
		if key := got[0].str("ratingKey"); key != text(s.ids.num(c.want)) {
			t.Errorf("%s: ratingKey %s, want %s's", c.path, key, c.want)
		}
		// Plex Web takes only items of a library.
		if sec := got[0].str("librarySectionID"); sec != text(s.ids.num(c.section)) {
			t.Errorf("%s: librarySectionID %q, want %s's", c.path, sec, c.section)
		}
	}
	// One question per guid, however often apps ask.
	if n := f.count("a0"); n != 1 {
		t.Errorf("the show was looked up %d times", n)
	}
	for _, path := range []string{
		"/library/all?type=4&guid=plex://episode/ffff",                // not in the catalogue
		"/library/all?type=3&show.guid=plex://show/a0&season.index=7", // no such season
		"/library/all?type=4&guid=plex://episode/../../users",         // no guid
		"/library/all?type=1&guid=imdb://tt0133093",                   // not Plex's
		"/library/all", // nothing asked
	} {
		if got := s.tree(http.MethodGet, path).list("Metadata"); len(got) != 0 {
			t.Errorf("%s: %d items, want none", path, len(got))
		}
	}
}

func TestCatalogueNeedsTheLink(t *testing.T) {
	f := newCatalogueFake(t)
	s := newCatalogueServer(t, f, false)
	if got := s.tree(http.MethodGet, "/library/all?type=2&guid=plex://show/a0").list("Metadata"); len(got) != 0 {
		t.Errorf("unlinked: %d items", len(got))
	}
	if n := f.count("a0"); n != 0 {
		t.Errorf("unlinked server asked plex.tv %d times", n)
	}
}
