package plexbridge

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
)

// filesCore is a core whose show library holds files.
type filesCore struct{ *testCore }

func (filesCore) ItemHome(_, id string) (jellyfinbridge.ItemHome, bool) {
	return jellyfinbridge.ItemHome{Files: id == showsView}, true
}

func TestRatingsAreNumbers(t *testing.T) {
	s := libraryWithRows(t, true)
	path := filepath.Join(t.TempDir(), "choices.json")
	s.store.path = path
	for _, v := range []string{"NaN", "Inf", "-Inf", "11", "-2", "x"} {
		if w := s.get("PUT", "/:/rate?identifier="+libraryID+"&key="+text(s.ids.num(alpha))+"&rating="+v); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", v, w.Code)
		}
	}
	s.tree("GET", "/library/sections")
	if w := s.get("PUT", "/:/rate?identifier="+libraryID+"&key="+text(s.ids.num(alpha))+"&rating=8"); w.Code != http.StatusOK || newStore(path).rating("p1", alpha) != 8 {
		t.Errorf("a rating is not kept: %d", w.Code)
	}
}

func TestSortTitles(t *testing.T) {
	for want, it := range map[string]dto.BaseItemDto{
		"die hard": {Name: "Die Hard", SortName: "die hard", Type: dto.KindMovie},
		"matrix":   {Name: "The Matrix", Type: dto.KindMovie},
		"wire":     {Name: "Pilot", SortName: "00010001", SeriesName: "The Wire", Type: dto.KindEpisode},
	} {
		if got := sortTitle(it); got != want {
			t.Errorf("%s: %q", it.Name, got)
		}
	}
	s := newTestServer(t)
	one := 1
	n := s.metadata(dto.BaseItemDto{ID: seen1, Name: "Pilot", SortName: "00010001", Type: dto.KindEpisode, ParentIndexNumber: &one, IndexNumber: &one}, view{})
	if n.get("titleSort") != nil {
		t.Errorf("an episode is filed under %v", n.get("titleSort"))
	}
}

func TestFiltersOfferedAreThoseThatWork(t *testing.T) {
	s := libraryWithRows(t, true)
	films, shows := s.sectionNum(filmsView), s.sectionNum(showsView)
	types := func() string {
		var out []string
		for _, ty := range s.tree("GET", "/library/sections/"+shows+"/all?includeMeta=1").child("Meta").list("Type") {
			out = append(out, ty.str("type"))
		}
		return strings.Join(out, " ")
	}
	if got := types(); got != "show folder" {
		t.Errorf("a catalogue's shows: %s", got)
	}
	s.deps.Core = filesCore{s.core}
	if got := types(); got != "show episode folder" {
		t.Errorf("a library of files: %s", got)
	}
	for _, f := range s.tree("GET", "/library/sections/"+films+"/filters").list("Directory") {
		switch f.str("filter") {
		case "actor", "director", "country":
			t.Errorf("%s is offered; lists do not tell it", f.str("filter"))
		}
	}
	// The values come in pages.
	all := s.tree("GET", "/library/sections/"+films+"/genre").list("Directory")
	page := s.tree("GET", "/library/sections/"+films+"/genre?X-Plex-Container-Start=1&X-Plex-Container-Size=1")
	if got := page.list("Directory"); len(all) != 3 || len(got) != 1 || got[0].str("title") != all[1].str("title") || page.str("totalSize") != "3" || page.str("offset") != "1" {
		t.Errorf("%d genres, page %v", len(all), page.attrs)
	}
	for query, want := range map[string]string{
		// Gamma and Beta have no release date: neither before nor after one.
		"type=1&originallyAvailableAt<<=2020-01-01": "",
		"type=1&originallyAvailableAt<<=-1y":        "Delta",
		"type=1&originallyAvailableAt>>=-1y":        "Alpha",
		"type=1&lastViewedAt<<=-1d":                 "",
		// Not known of any title, but asked for by the numbers of the detail page.
		"type=1&director=12345":    "",
		"type=1&movie.actor=12345": "",
	} {
		query = strings.NewReplacer("<", "%3C", ">", "%3E").Replace(query)
		if got := titles(s.tree("GET", "/library/sections/"+films+"/all?"+query)); got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
	if got := titles(s.tree("GET", "/library/sections/"+shows+"/all?type=2&inProgress=1")); got != "Begun" {
		t.Errorf("shows in progress: %q", got)
	}
	if got := titles(s.tree("GET", "/library/sections/"+shows+"/all?type=2&sort=viewOffset:desc")); !strings.HasPrefix(got, "Begun,") {
		t.Errorf("shows by progress: %q", got)
	}
}

func TestOutagesAreNotEmptyLibraries(t *testing.T) {
	s := libraryWithRows(t, true)
	away := func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "away", http.StatusServiceUnavailable) }
	num := text(s.ids.num(alpha))
	if w := s.get("GET", "/library/metadata/1234,"+num); w.Code != http.StatusOK {
		t.Errorf("one of two is missing: %d", w.Code)
	}
	s.core.handle("GET /items/"+alpha, away)
	if w := s.get("GET", "/library/metadata/"+num); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a title during an outage: %d", w.Code)
	}
	s.core.handle("GET /userviews", away)
	for _, path := range []string{"/library/sections", "/library/sections/" + s.sectionNum(filmsView) + "/all"} {
		if w := s.get("GET", path); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s during an outage: %d", path, w.Code)
		}
	}
}

// Specials left over do not go on with a show that is finished.
func TestFinishedShowsAreNotOnDeck(t *testing.T) {
	s := libraryWithRows(t, true)
	zero, one := 0, 1
	at := time.Now().Add(-time.Hour)
	s.core.answer("GET /shows/"+started+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{
		{ID: seen1, Name: "One", Type: dto.KindEpisode, SeriesID: started, ParentIndexNumber: &one, IndexNumber: &one, UserData: &dto.UserItemData{Played: true, PlayCount: 1, LastPlayedDate: &at}},
		{ID: next2, Name: "Special", Type: dto.KindEpisode, SeriesID: started, ParentIndexNumber: &zero, IndexNumber: &one},
	}})
	s.core.answer("GET /shows/nextup", dto.QueryResult[dto.BaseItemDto]{})
	s.deps.Core = homeCore{s.core}
	if got := titles(s.tree("GET", "/hubs/home/onDeck")); got != "" {
		t.Errorf("on deck: %q", got)
	}
}

// Specials come after all episodes, but do not end a show.
func TestASpecialDoesNotHideTheNextEpisode(t *testing.T) {
	zero, one, two := 0, 1, 2
	ep := func(name string, season, number *int, ago time.Duration) dto.BaseItemDto {
		it := dto.BaseItemDto{Name: name, ParentIndexNumber: season, IndexNumber: number}
		if at := time.Now().Add(-ago); ago > 0 {
			it.UserData = &dto.UserItemData{Played: true, PlayCount: 1, LastPlayedDate: &at}
		}
		return it
	}
	first, second := ep("E1", &one, &one, 2*time.Hour), ep("E2", &one, &two, 0)
	seen, open := ep("S1", &zero, &one, time.Hour), ep("S2", &zero, &two, 0)
	begun := open
	begun.UserData = &dto.UserItemData{PlaybackPositionTicks: 5, LastPlayedDate: seen.UserData.LastPlayedDate}
	for want, eps := range map[string][]dto.BaseItemDto{
		"E2": {first, second, seen, open}, "E2 ": {first, second, seen}, "S2": {first, seen, open}, "S2 ": {first, second, seen, begun}, "": {first, seen},
	} {
		if got, _ := onDeck(eps); got.Name != strings.TrimSpace(want) {
			t.Errorf("%q, want %q", got.Name, want)
		}
	}
}

// homeCore is a core whose shows are files of the show library.
type homeCore struct{ *testCore }

func (homeCore) ItemHome(_, id string) (jellyfinbridge.ItemHome, bool) {
	if id == showsView || id == filmsView {
		return jellyfinbridge.ItemHome{Files: true}, true
	}
	return jellyfinbridge.ItemHome{View: showsView}, true
}

func TestPlaylistsAreFetchedAtOnce(t *testing.T) {
	s := libraryWithRows(t, true)
	l := s.store.createList(userList{Profile: "p1", Title: "Mix"}, []string{beta, alpha, beta, "f00000000000000000000000000000ff"})
	before := s.core.asked("GET /items")
	a := s.tree("GET", "/playlists/"+text(s.listKey(l))+"/items")
	if titles(a) != "Beta,Alpha,Beta" || a.str("leafCount") != "4" {
		t.Errorf("%q of %s", titles(a), a.str("leafCount"))
	}
	if n := s.core.asked("GET /items") - before; n != 1 {
		t.Errorf("asked %d times", n)
	}
	// A list without a change of its own does not write.
	if _, ok := s.store.list("p2", l.ID, func(l *userList) { l.Title = "Mine" }); ok {
		t.Error("another profile changed the list")
	}
}

func TestQueueWindows(t *testing.T) {
	s := libraryWithRows(t, true)
	uri := "server%3A%2F%2F" + strings.Repeat("a", 40) + "%2Fcom.plexapp.plugins.library%2Flibrary%2Fmetadata%2F" + text(s.ids.num(alpha)) + "%2C" + text(s.ids.num(beta)) + "%2C" + text(s.ids.num(delta))
	q := s.tree("POST", "/playQueues?type=video&uri="+uri+"&key=%2Flibrary%2Fmetadata%2F"+text(s.ids.num(delta)))
	for _, window := range []string{"-4", "0", "1", "50", "9223372036854775807"} {
		if w := s.get("GET", "/playQueues/"+q.str("playQueueID")+"?window="+window); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Delta") {
			t.Errorf("window %s: %d", window, w.Code)
		}
	}
}

func TestPicturesHaveABound(t *testing.T) {
	for _, c := range []struct{ w, h, boxW, boxH, wantW, wantH int }{
		{400, 200, 200, 200, 400, 200}, {2000, 20, 4000, 4000, maxPicture, 41}, {200, 100, 1000, 1000, 2000, 1000},
	} {
		if w, h := fit(c.w, c.h, c.boxW, c.boxH, true, true); w != c.wantW || h != c.wantH {
			t.Errorf("%d x %d over %d x %d: %d x %d", c.w, c.h, c.boxW, c.boxH, w, h)
		}
	}
}

func TestNumbersOfTheGuideAreBounded(t *testing.T) {
	ids := newIDTable("")
	defer ids.close()
	film, first := ids.num("film"), ids.brief("p0")
	ids.mu.Lock()
	for n := int64(1); len(ids.short) < maxShort; n++ {
		ids.short[-n] = true
	}
	ids.mu.Unlock()
	last := ids.brief("new")
	if len(ids.short) != 1 || len(ids.byNum) != 2 {
		t.Fatalf("%d short, %d in all", len(ids.short), len(ids.byNum))
	}
	if k, _ := ids.key(film); k != "film" {
		t.Error("a lasting number is gone")
	}
	if k, _ := ids.key(last); k != "new" {
		t.Error("the new number is gone")
	}
	if ids.brief("p0") != first {
		t.Error("a forgotten number changed")
	}
}
