package plexbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

const (
	filmsView = "a0000000000000000000000000000001"
	showsView = "a0000000000000000000000000000002"
	alpha     = "f0000000000000000000000000000011"
	beta      = "f0000000000000000000000000000012"
	gamma     = "f0000000000000000000000000000013"
	delta     = "f0000000000000000000000000000014"
	started   = "s0000000000000000000000000000021"
	fresh     = "s0000000000000000000000000000022"
	seen1     = "e0000000000000000000000000000031"
	next2     = "e0000000000000000000000000000032"
	later3    = "e0000000000000000000000000000033"
	fresh1    = "e0000000000000000000000000000034"
	begunShow = "s0000000000000000000000000000023"
	begunPart = "e0000000000000000000000000000035"
)

// libraryWithRows serves a film and a show library. Films: Alpha (8, new,
// new), Beta (9, watched), Gamma (5, half-watched), Delta (7.5, old). Shows:
// Started (one of three episodes watched two months ago, next is Two), Fresh
// (untouched) and Begun (its one episode half watched). As the core's local
// shows, shows know only how many episodes are left; when one was played the
// episodes tell.
func libraryWithRows(t *testing.T, startedAny bool) *testServer {
	s := newTestServer(t)
	now := time.Now()
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	rating := func(f float64) *float64 { return &f }
	n := func(i int) *int { return &i }
	films := []dto.BaseItemDto{
		{ID: alpha, Name: "Alpha", Type: dto.KindMovie, CommunityRating: rating(8), Genres: []string{"Horror"}, PremiereDate: at(30 * 24 * time.Hour), DateCreated: at(time.Hour)},
		{ID: beta, Name: "Beta", Type: dto.KindMovie, CommunityRating: rating(9), Genres: []string{"Horror"}, DateCreated: at(2 * time.Hour),
			UserData: &dto.UserItemData{Played: true, PlayCount: 1, LastPlayedDate: at(time.Hour)}},
		{ID: gamma, Name: "Gamma", Type: dto.KindMovie, CommunityRating: rating(5), Genres: []string{"Comedy"}, DateCreated: at(3 * time.Hour),
			UserData: &dto.UserItemData{PlaybackPositionTicks: 600_000_000, LastPlayedDate: at(time.Minute)}},
		{ID: delta, Name: "Delta", Type: dto.KindMovie, CommunityRating: rating(7.5), Genres: []string{"Drama"}, PremiereDate: at(3 * 365 * 24 * time.Hour), DateCreated: at(4 * time.Hour)},
	}
	left := 3
	var last *time.Time
	if startedAny {
		left, last = 2, at(60*24*time.Hour)
	}
	shows := []dto.BaseItemDto{
		{ID: started, Name: "Started", Type: dto.KindSeries, CommunityRating: rating(8), RecursiveItemCount: n(3), DateCreated: at(time.Hour),
			UserData: &dto.UserItemData{UnplayedItemCount: &left}},
		{ID: fresh, Name: "Fresh", Type: dto.KindSeries, CommunityRating: rating(9), RecursiveItemCount: n(1), DateCreated: at(2 * time.Hour),
			UserData: &dto.UserItemData{UnplayedItemCount: n(1)}},
		{ID: begunShow, Name: "Begun", Type: dto.KindSeries, CommunityRating: rating(6), RecursiveItemCount: n(1), DateCreated: at(5 * time.Hour),
			UserData: &dto.UserItemData{UnplayedItemCount: n(1)}},
	}
	ep := func(id, name, show string, num int, aired time.Duration) dto.BaseItemDto {
		return dto.BaseItemDto{ID: id, Name: name, Type: dto.KindEpisode, SeriesID: show, ParentIndexNumber: n(1), IndexNumber: n(num), PremiereDate: at(aired)}
	}
	eps := []dto.BaseItemDto{ep(seen1, "One", started, 1, 72*time.Hour), ep(next2, "Two", started, 2, 48*time.Hour), ep(later3, "Three", started, 3, 24*time.Hour), ep(fresh1, "Pilot", fresh, 1, 96*time.Hour), ep(begunPart, "Part", begunShow, 1, 120*time.Hour)}
	resume := []dto.BaseItemDto{films[2]}
	if startedAny {
		eps[0].UserData = &dto.UserItemData{Played: true, PlayCount: 1, LastPlayedDate: last}
		eps[4].UserData = &dto.UserItemData{PlaybackPositionTicks: 300_000_000, LastPlayedDate: at(10 * time.Minute)}
		resume = append(resume, eps[4])
	}
	s.core.answer("GET /userviews", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{
		{ID: filmsView, Name: "Filme", CollectionType: dto.CollectionMovies}, {ID: showsView, Name: "Serien", CollectionType: dto.CollectionTVShows}}})
	s.core.handle("GET /items", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var out []dto.BaseItemDto
		switch {
		case q.Get("ParentId") == filmsView:
			out = films
		case q.Get("ParentId") == showsView && q.Get("IncludeItemTypes") == dto.KindEpisode:
			out = eps
		case q.Get("ParentId") == showsView:
			out = shows
		case q.Get("Ids") != "":
			for _, it := range slices.Concat(films, shows, eps) {
				if slices.Contains(strings.Split(q.Get("Ids"), ","), it.ID) {
					out = append(out, it)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(dto.QueryResult[dto.BaseItemDto]{Items: out, TotalRecordCount: len(out)})
	})
	for _, it := range slices.Concat(films, shows, eps) {
		s.core.answer("GET /items/"+it.ID, it)
	}
	s.core.answer("GET /useritems/resume", dto.QueryResult[dto.BaseItemDto]{Items: resume})
	var nextUp []dto.BaseItemDto
	if startedAny {
		nextUp = eps[1:2]
	}
	s.core.answer("GET /shows/nextup", dto.QueryResult[dto.BaseItemDto]{Items: nextUp})
	s.core.answer("GET /shows/"+started+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: eps[:3]})
	s.core.answer("GET /shows/"+fresh+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: eps[3:4]})
	s.core.answer("GET /shows/"+begunShow+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: eps[4:]})
	return s
}

// httptestRequest is a request of the test profile as the bridge passes it on.
func httptestRequest(s *testServer, path string) *http.Request {
	s.t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("X-Plex-Token", "plex-"+s.profile)
	r.Header.Set("X-Plex-Client-Identifier", "device-"+s.profile)
	c, ok := s.authenticate(r)
	if !ok {
		s.t.Fatal("the test profile is not signed in")
	}
	return r.WithContext(context.WithValue(r.Context(), callerKey{}, c))
}

func (s *testServer) sectionNum(guid string) string { return text(s.ids.num(guid)) }

// titles names a hub's or list's entries in their order.
func titles(a *answer) string {
	var out []string
	for _, m := range a.list("Metadata") {
		out = append(out, m.str("title"))
	}
	return strings.Join(out, ",")
}

func hubIDs(hubs []*answer) string {
	var out []string
	for _, h := range hubs {
		out = append(out, h.str("hubIdentifier"))
	}
	return strings.Join(out, " ")
}

// sameAsItsList: a row lists what the list behind it lists.
func sameAsItsList(t *testing.T, s *testServer, h *answer) {
	t.Helper()
	list := s.tree("GET", h.str("key"))
	got, want := strings.Split(titles(h), ","), strings.Split(titles(list), ",")
	if h.str("random") == "true" {
		slices.Sort(got)
		slices.Sort(want)
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s has %v, its list %s has %v", h.str("hubIdentifier"), got, h.str("key"), want)
	}
}

func TestFilmLibraryRowsAsTheRealServer(t *testing.T) {
	s := libraryWithRows(t, true)
	num := s.sectionNum(filmsView)
	hubs := s.tree("GET", "/hubs/sections/"+num+"?includeEmpty=1").list("Hub")
	ids := hubIDs(hubs)
	wantIDs := []string{"movie.inprogress." + num, "movie.recentlyreleased." + num, "movie.recentlyadded." + num, "movie.genre." + num + ".", "movie.topunwatched." + num, "movie.recentlyviewed." + num}
	if len(hubs) != len(wantIDs) {
		t.Fatalf("rows %s", ids)
	}
	for i, h := range hubs {
		if !strings.HasPrefix(h.str("hubIdentifier"), wantIDs[i]) {
			t.Errorf("row %d is %s, want %s", i, h.str("hubIdentifier"), wantIDs[i])
		}
		if strings.HasPrefix(h.str("key"), "/library/sections/") {
			sameAsItsList(t, s, h)
		}
	}
	want := map[string][3]string{ // title, titles, key
		"movie.inprogress":       {"Continue Watching", "Gamma", "/hubs/sections/" + num + "/continueWatching/items"},
		"movie.recentlyreleased": {"Recently Released Movies", "Alpha", "/library/sections/" + num + "/all?sort=originallyAvailableAt:desc&originallyAvailableAt>=-1y"},
		"movie.recentlyadded":    {"Recently Added in Filme", "Alpha,Beta,Gamma,Delta", "/library/sections/" + num + "/all?sort=addedAt:desc"},
		"movie.topunwatched":     {"Top Unwatched Movies", "", "/library/sections/" + num + "/all?unwatched=1&audienceRating>=7.0&sort=audienceRating:desc"},
		"movie.recentlyviewed":   {"Recently Watched Movies", "Beta", "/library/sections/" + num + "/all?sort=lastViewedAt:desc&unwatched=0&viewOffset=0"},
	}
	for _, h := range hubs {
		w, ok := want[h.str("context")[len("hub."):]]
		if !ok {
			continue
		}
		if h.str("title") != w[0] || w[1] != "" && titles(h) != w[1] || h.str("key") != w[2] {
			t.Errorf("%s: %q %q %q", h.str("hubIdentifier"), h.str("title"), titles(h), h.str("key"))
		}
	}
	if top := hubs[4]; top.str("random") != "true" || len(top.list("Metadata")) != 2 {
		t.Errorf("top unwatched: %v", top.attrs)
	}
	if added := hubs[2]; added.str("promoted") != "true" || added.str("type") != "movie" {
		t.Errorf("recently added: %v", added.attrs)
	}
	// The genre is one of the highly rated unwatched films'.
	if g := hubs[3]; g.str("title") != "Top Movies in Drama" && g.str("title") != "Top Movies in Horror" || g.str("title") == "Top Movies in Horror" && titles(g) != "Alpha" {
		t.Errorf("genre row: %q %q", g.str("title"), titles(g))
	}
	// All of that from one look at the library.
	before := s.core.asked("GET /items")
	s.tree("GET", "/hubs/sections/"+num)
	if n := s.core.asked("GET /items") - before; n > 2 { // films, and shows for Continue Watching
		t.Errorf("the libraries were listed %d times", n)
	}
}

func TestPickedRowsChangeEveryHour(t *testing.T) {
	s := libraryWithRows(t, true)
	sec := section{num: s.ids.num(filmsView), guid: filmsView, title: "Filme", kind: "movie"}
	r := httptestRequest(s, "/hubs/sections/"+s.sectionNum(filmsView))
	seen := map[string]bool{}
	start := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for h := range 4 {
		for _, hub := range s.pickedHubs(r, sec, start.Add(time.Duration(h)*time.Hour)) {
			seen[hub.title] = true
		}
		again := s.pickedHubs(r, sec, start.Add(time.Duration(h)*time.Hour+30*time.Minute))
		first := s.pickedHubs(r, sec, start.Add(time.Duration(h)*time.Hour))
		if len(again) != 1 || again[0].id != first[0].id {
			t.Errorf("hour %d: the rows changed within the hour", h)
		}
	}
	for _, title := range []string{"Top Movies in Drama", "Top Movies in Horror"} {
		if !seen[title] {
			t.Errorf("never picked: %s (%v)", title, seen)
		}
	}
}

func TestShowLibraryRowsAsTheRealServer(t *testing.T) {
	s := libraryWithRows(t, true)
	num := s.sectionNum(showsView)
	hubs := s.tree("GET", "/hubs/sections/"+num+"?includeEmpty=1").list("Hub")
	want := []struct{ id, title, kind, titles, key string }{
		{"tv.inprogress", "Continue Watching", "episode", "Part,Two", "/hubs/sections/" + num + "/continueWatching/items"},
		{"tv.recentlyaired", "Recently Released Episodes", "episode", "Three,Two,One,Pilot,Part", "/library/sections/" + num + "/all?type=4&sort=originallyAvailableAt:desc"},
		{"tv.recentlyadded", "Recently Added in Serien", "mixed", "Started,Fresh,Begun", "/hubs/home/recentlyAdded?type=2&sectionID=" + num},
		{"tv.startwatching", "Start Watching", "show", "Fresh", "/library/sections/" + num + "/all?type=2&viewedOrInProgressLeafCount=0"},
		{"tv.rediscover", "Rediscover", "show", "Started", "/library/sections/" + num + "/all?type=2&lastViewedAt<=-6w&lastViewedAt>=-5y&unwatchedLeaves=1&viewCount>=1"},
		{"tv.toprated", "Top Rated TV", "show", "", "/library/sections/" + num + "/all?type=2&unwatchedLeaves=1&audienceRating>=7.0&sort=audienceRating:desc"},
		{"tv.recentlyviewed", "Recently Watched Episodes", "episode", "One", "/library/sections/" + num + "/all?sort=lastViewedAt:desc&unwatched=0&viewOffset=0&type=4"},
	}
	if len(hubs) != len(want) {
		t.Fatalf("rows %s", hubIDs(hubs))
	}
	for i, w := range want {
		h := hubs[i]
		if h.str("hubIdentifier") != w.id+"."+num || h.str("context") != "hub."+w.id || h.str("title") != w.title || h.str("type") != w.kind || h.str("key") != w.key ||
			w.titles != "" && titles(h) != w.titles {
			t.Errorf("row %d: %s %q %s %q %s", i, h.str("hubIdentifier"), h.str("title"), h.str("type"), titles(h), h.str("key"))
		}
		sameAsItsList(t, s, h)
	}
	if top := hubs[5]; top.str("random") != "true" || len(top.list("Metadata")) != 2 {
		t.Errorf("top rated: %v", top.attrs)
	}

	// Before any show is started there is no "Start Watching".
	s = libraryWithRows(t, false)
	if ids := hubIDs(s.tree("GET", "/hubs/sections/"+num+"?includeEmpty=1").list("Hub")); strings.Contains(ids, "startwatching") {
		t.Errorf("nothing started: %s", ids)
	}
}

func TestHomeRowsAsTheRealServer(t *testing.T) {
	s := libraryWithRows(t, true)
	films, shows := s.sectionNum(filmsView), s.sectionNum(showsView)
	older := s.store.createList(userList{Profile: "p1", Title: "Older"}, []string{alpha})
	s.store.createList(userList{Profile: "p1", Title: "Newer"}, []string{beta})
	s.store.change(func(d *storeData) {
		for _, l := range d.Lists {
			if l.ID == older.ID {
				l.Updated -= 100
			}
		}
	})

	hubs := s.tree("GET", "/hubs?includeEmpty=1").list("Hub")
	if ids := hubIDs(hubs); ids != "home.continue home.ondeck home.movies.recent home.television.recent home.music.recent home.photos.recent home.videos.recent home.playlists" {
		t.Fatalf("/hubs: %s", ids)
	}
	for i, w := range []string{"Gamma,Part", "Two", "Alpha,Beta,Gamma,Delta", "Started,Fresh,Begun", "", "", "", "Newer,Older"} {
		if titles(hubs[i]) != w {
			t.Errorf("%s: %q, want %q", hubs[i].str("hubIdentifier"), titles(hubs[i]), w)
		}
		if hubs[i].str("promoted") != "true" {
			t.Errorf("%s is not promoted", hubs[i].str("hubIdentifier"))
		}
		if got := s.tree("GET", hubs[i].str("key")); titles(got) != w {
			t.Errorf("the list of %s (%s): %q, want %q", hubs[i].str("hubIdentifier"), hubs[i].str("key"), titles(got), w)
		}
	}
	if hubs[0].str("style") != "hero" || hubs[3].str("type") != "mixed" || hubs[7].str("type") != "playlist" {
		t.Errorf("hub kinds: %v / %v / %v", hubs[0].attrs, hubs[3].attrs, hubs[7].attrs)
	}

	promoted := s.tree("GET", "/hubs/promoted").list("Hub")
	if ids := hubIDs(promoted); ids != "home.continue home.ondeck movie.recentlyadded."+films+" tv.recentlyadded."+shows+" home.playlists" {
		t.Errorf("/hubs/promoted: %s", ids)
	}
	if ids := hubIDs(s.tree("GET", "/hubs/promoted?contentDirectoryID="+shows).list("Hub")); ids != "home.continue home.ondeck tv.recentlyadded."+shows+" home.playlists" {
		t.Errorf("/hubs/promoted of the shows: %s", ids)
	}

	// The phone app's row of everything that goes on.
	cw := s.tree("GET", "/hubs/continueWatching").list("Hub")
	if len(cw) != 1 || cw[0].str("hubIdentifier") != "continueWatching" || cw[0].str("key") != "/hubs/continueWatching/items" || titles(cw[0]) != "Gamma,Part,Two" {
		t.Errorf("/hubs/continueWatching: %v", cw)
	}
	if got := titles(s.tree("GET", "/hubs/continueWatching/items")); got != titles(cw[0]) {
		t.Errorf("/hubs/continueWatching/items: %q", got)
	}
}

func TestRecentlyAddedOfAType(t *testing.T) {
	s := libraryWithRows(t, true)
	for query, want := range map[string]string{
		"":                  "Alpha,Started,Beta,Fresh,Gamma,Delta,Begun",
		"type=1":            "Alpha,Beta,Gamma,Delta",
		"type=2":            "Started,Fresh,Begun",
		"type=1&personal=1": "",
		"type=8":            "",
		"type=2&sectionID=" + s.sectionNum(showsView): "Started,Fresh,Begun",
	} {
		if got := titles(s.tree("GET", "/hubs/home/recentlyAdded?"+query)); got != want {
			t.Errorf("%q: %q, want %q", query, got, want)
		}
	}
}
