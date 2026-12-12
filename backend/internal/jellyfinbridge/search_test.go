package jellyfinbridge

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

func (browseMetadata) Search(ctx context.Context, query, mediaType string) ([]models.SearchResult, error) {
	if mediaType == "person" {
		return []models.SearchResult{{Title: models.Title{
			ID: "tmdb:person:6384", Name: "Keanu Reeves", MediaType: "person", TMDBID: 6384,
			Poster: &models.Image{URL: "https://image.tmdb.org/t/p/w500/keanu.jpg"},
		}}}, nil
	}
	return fakeMetadata{}.Search(ctx, query, mediaType)
}

func (browseMetadata) MovieDetails(ctx context.Context, q models.MovieDetailsQuery) (*models.Title, error) {
	title, _ := fakeMetadata{}.MovieDetails(ctx, q)
	// An uncredited extra without a TMDB ID is left out.
	title.Credits = &models.Credits{Cast: []models.CastMember{{ID: 6384, Name: "Keanu Reeves", Character: "Neo"}, {Name: "Extra", Character: "Agent"}},
		Crew: []models.CrewMember{{ID: 9339, Name: "Lana Wachowski", Job: "Director"}, {ID: 9339, Name: "Lana Wachowski", Job: "Screenplay"}, {ID: 5, Name: "Key Grip", Job: "Key Grip"}}}
	return title, nil
}

// jellyfin-web searches people through /Persons, Android TV through /Items
// with IncludeItemTypes=Person; both find them on TMDB.
func TestPersonSearch(t *testing.T) {
	h, tok := browseHarness(t)
	for _, path := range []string{"/Persons?SearchTerm=keanu", "/Items?SearchTerm=keanu&IncludeItemTypes=Person&Recursive=true"} {
		got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, path, tok, nil))
		if got.TotalRecordCount != 1 || got.Items[0].Type != "Person" || got.Items[0].Name != "Keanu Reeves" || got.Items[0].ImageTags[dto.ImagePrimary] == "" {
			t.Fatalf("%s = %+v", path, got.Items)
		}
		if person := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+got.Items[0].ID, tok, nil)); person.Overview != "Actor." {
			t.Fatalf("person detail = %+v", person)
		}
	}
	// Movie searches stay movie searches.
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?SearchTerm=keanu&IncludeItemTypes=Movie", tok, nil)); got.TotalRecordCount != 1 || got.Items[0].Type != dto.KindMovie {
		t.Fatalf("movie search = %+v", got.Items)
	}
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Persons?SearchTerm=keanu&PersonTypes=Director", tok, nil)); got.TotalRecordCount != 0 {
		t.Fatalf("directors = %+v", got.Items)
	}
	// The cast of an item.
	movie := movieID(t, h, tok)
	cast := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Persons?AppearsInItemId="+movie, tok, nil))
	if got := itemNames(cast.Items); len(got) != 2 || got[0] != "Keanu Reeves" || got[1] != "Lana Wachowski" {
		t.Fatalf("cast and crew = %v", got)
	}
	if got := itemNames(decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Persons?AppearsInItemId="+movie+"&PersonTypes=Director", tok, nil)).Items); len(got) != 1 || got[0] != "Lana Wachowski" {
		t.Fatalf("directors = %v", got)
	}
	if got := itemNames(decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Persons?AppearsInItemId="+movie+"&ExcludePersonTypes=Director,Writer", tok, nil)).Items); len(got) != 1 || got[0] != "Keanu Reeves" {
		t.Fatalf("without crew = %v", got)
	}
}

// An item's People list the directors, writers and producers after the cast.
func TestPeopleIncludeCrew(t *testing.T) {
	h, tok := browseHarness(t)
	movie := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+movieID(t, h, tok), tok, nil))
	var got []string
	for _, person := range movie.People {
		got = append(got, person.Type+":"+person.Name+":"+person.Role)
	}
	if strings.Join(got, ",") != "Actor:Keanu Reeves:Neo,Director:Lana Wachowski:,Writer:Lana Wachowski:Screenplay" {
		t.Fatalf("people = %v", got)
	}
	if movie.People[1].ID != movie.People[2].ID {
		t.Fatal("one person, two GUIDs")
	}
}

// Episodes are found among the profile's shows, from the episodes listed
// before; other series' episodes are not.
func TestEpisodeSearch(t *testing.T) {
	h, tok := browseHarness(t)
	series := h.srv.ids.put(refSeries, "tmdb:tv:1399", refContext{Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}})
	h.do(http.MethodGet, "/Shows/"+series+"/Episodes", tok, nil)
	other := seriesRef{Info: titleInfo{MediaType: "series", ID: "tmdb:tv:999", Name: "Elsewhere", ExternalIDs: map[string]string{"tmdb": "999"}}, Src: "tmdb:tv:999"}
	other.GUID = h.srv.ids.put(refSeries, other.Src, other.Info.context())
	h.srv.episodeItem(nil, other, episodeInfo{Season: 1, Episode: 1, Name: "Pilot Elsewhere"})

	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?SearchTerm=pilot&IncludeItemTypes=Movie,Series,Episode&Recursive=true", tok, nil))
	var episodes []string
	for _, item := range got.Items {
		if item.Type == dto.KindEpisode {
			episodes = append(episodes, item.Name)
		}
	}
	if len(episodes) != 1 || episodes[0] != "Pilot" {
		t.Fatalf("episodes found = %v (all: %v)", episodes, itemNames(got.Items))
	}
}

func TestCollectionAndPlaylistSearch(t *testing.T) {
	h, lists := listHarness(t)
	tok := h.login("Living Room", "alice-pass")
	if _, err := lists.CreateList(h.alice.ID, "Movie night"); err != nil {
		t.Fatal(err)
	}
	if _, err := lists.CreateList(h.alice.ID, "Kids"); err != nil {
		t.Fatal(err)
	}
	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?SearchTerm=night&IncludeItemTypes=BoxSet,Playlist&Recursive=true", tok, nil))
	if got.TotalRecordCount != 2 || got.Items[0].Name != "Movie night" || got.Items[1].Name != "Movie night" || got.Items[0].Type == got.Items[1].Type {
		t.Fatalf("lists found = %+v", got.Items)
	}
}

type searchEPG struct{}

func (searchEPG) GetScheduleMultiple(ids []string, start, end time.Time) map[string][]models.EPGProgram {
	now := time.Now().Truncate(time.Minute)
	out := map[string][]models.EPGProgram{}
	for _, id := range ids {
		out[id] = []models.EPGProgram{
			{ChannelID: id, Title: "Old News", Start: now.Add(-2 * time.Hour), Stop: now.Add(-time.Hour), Categories: []string{"News"}},
			{ChannelID: id, Title: "Evening News", Start: now.Add(-10 * time.Minute), Stop: now.Add(20 * time.Minute), Categories: []string{"News"}},
			{ChannelID: id, Title: "The Night Movie", Start: now.Add(3 * time.Hour), Stop: now.Add(5 * time.Hour), Categories: []string{"Movie"}},
		}
	}
	return out
}

// jellyfin-web's search has a Programs row and, within Live TV, rows by
// programme kind; all of them search the guide.
func TestProgramSearch(t *testing.T) {
	h, tok := browseHarness(t)
	h.srv.deps.EPG = searchEPG{}
	h.srv.deps.Handlers.LiveChannels = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"channels": []map[string]string{
			{"id": "ch-1", "name": "Channel One", "url": "http://tv.example/1.ts", "tvgId": "one"},
		}})
	}
	liveChannelCache.mu.Lock()
	liveChannelCache.entries = map[string]channelCacheEntry{}
	liveChannelCache.mu.Unlock()

	search := func(query string) []dto.BaseItemDto {
		t.Helper()
		return decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?Recursive=true&"+query, tok, nil)).Items
	}
	news := search("SearchTerm=news&IncludeItemTypes=LiveTvProgram")
	if len(news) != 1 || news[0].Name != "Evening News" || news[0].Type != dto.KindProgram {
		t.Fatalf("programs = %v", itemNames(news))
	}
	if got := search("SearchTerm=n&IncludeItemTypes=LiveTvProgram&IsMovie=true"); len(got) != 1 || got[0].Name != "The Night Movie" {
		t.Fatalf("movies = %v", itemNames(got))
	}
	if got := search("SearchTerm=n&IncludeItemTypes=LiveTvProgram&IsNews=true"); len(got) != 1 || got[0].Name != "Evening News" {
		t.Fatalf("news = %v", itemNames(got))
	}
	// Searching within the Live TV library finds programmes and channels.
	live := viewNamed(t, h, tok, "Live TV")
	if got := search("ParentId=" + live + "&SearchTerm=" + url.QueryEscape("one") + "&IncludeItemTypes=TvChannel,LiveTvProgram"); len(got) != 1 || got[0].Name != "Channel One" {
		t.Fatalf("live tv search = %v", itemNames(got))
	}
	if got := search("ParentId=" + live + "&SearchTerm=movie&IncludeItemTypes=TvChannel,LiveTvProgram"); len(got) != 1 || got[0].Name != "The Night Movie" {
		t.Fatalf("live tv programme search = %v", itemNames(got))
	}
	// Programmes are found by type only.
	if got := search("SearchTerm=news&IncludeItemTypes=Movie,Series"); len(got) != 2 {
		t.Fatalf("title search = %v", itemNames(got))
	}
}

// Many hits are cut after ordering, so the same search gives the same page.
func TestEpisodeSearchIsStable(t *testing.T) {
	h, tok := browseHarness(t)
	series := seriesRef{Info: titleInfo{MediaType: "series", ID: "tmdb:tv:1399", Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}}, Src: "tmdb:tv:1399"}
	series.GUID = h.srv.ids.put(refSeries, series.Src, series.Info.context())
	for ep := 1; ep <= maxEpisodeHits+20; ep++ {
		h.srv.episodeItem(nil, series, episodeInfo{Season: 2, Episode: ep, Name: fmt.Sprintf("Chapter %d", ep)})
	}
	search := func() []dto.BaseItemDto {
		return decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?SearchTerm=chapter&IncludeItemTypes=Episode&Recursive=true", tok, nil)).Items
	}
	first, second := search(), search()
	if len(first) != maxEpisodeHits {
		t.Fatalf("hits = %d", len(first))
	}
	for i := range first {
		if first[i].ID != second[i].ID || *first[i].IndexNumber != i+1 {
			t.Fatalf("hit %d: %s (E%d) vs %s", i, first[i].Name, *first[i].IndexNumber, second[i].Name)
		}
	}
}
