package jellyfinbridge

import (
	"net/http"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

func TestAncestors(t *testing.T) {
	h, tok := browseHarness(t)
	series := h.srv.ids.put(refSeries, "tmdb:tv:1399", refContext{Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}})
	episodes := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil))
	chain := decode[[]dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+episodes.Items[0].ID+"/Ancestors", tok, nil))
	var types []string
	for _, item := range chain {
		types = append(types, item.Type+":"+item.Name)
	}
	if len(chain) != 4 || chain[0].Type != dto.KindSeason || chain[1].ID != series || chain[2].ID != viewNamed(t, h, tok, "My Shows") || chain[3].Type != "UserRootFolder" {
		t.Fatalf("episode ancestors = %v", types)
	}
	movie := movieID(t, h, tok)
	chain = decode[[]dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+movie+"/Ancestors", tok, nil))
	if len(chain) != 2 || chain[0].Name != "My Movies" || chain[1].Type != "UserRootFolder" {
		t.Fatalf("movie ancestors = %+v", chain)
	}
	view := viewNamed(t, h, tok, "My Movies")
	if chain = decode[[]dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+view+"/Ancestors", tok, nil)); len(chain) != 1 {
		t.Fatalf("view ancestors = %+v", chain)
	}
	if rec := h.do(http.MethodGet, "/Items/0123456789abcdef0123456789abcdef/Ancestors", tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown item: %d", rec.Code)
	}
}

func TestItemCounts(t *testing.T) {
	h, tok := browseHarness(t)
	rec := h.do(http.MethodGet, "/Items/Counts", tok, nil)
	raw := decode[map[string]any](t, rec)
	for _, field := range []string{"MovieCount", "SeriesCount", "EpisodeCount", "ArtistCount", "ProgramCount", "TrailerCount", "SongCount", "AlbumCount", "MusicVideoCount", "BoxSetCount", "BookCount", "ItemCount"} {
		if _, ok := raw[field].(float64); !ok {
			t.Fatalf("%s missing: %v", field, raw)
		}
	}
	if raw["MovieCount"].(float64) != 1 || raw["SeriesCount"].(float64) != 1 || raw["ItemCount"].(float64) != 2 {
		t.Fatalf("counts = %v", raw)
	}
	fav := decode[map[string]any](t, h.do(http.MethodGet, "/Items/Counts?IsFavorite=true", tok, nil))
	if fav["MovieCount"].(float64) != 1 || fav["SeriesCount"].(float64) != 0 {
		t.Fatalf("favourite counts = %v", fav)
	}
}

func TestMovieRecommendations(t *testing.T) {
	h, tok := browseHarness(t)
	// Watched Inception last, started The Matrix before; Heat is a favourite.
	h.history.watched = []models.WatchHistoryItem{{MediaType: "movie", ItemID: "tmdb:movie:27205", Name: "Inception", Watched: true, WatchedAt: time.Now().Add(time.Hour), ExternalIDs: map[string]string{"tmdb": "27205"}}}
	wl := h.srv.deps.Watchlist.(*fakeWatchlist)
	wl.items = append(wl.items, models.WatchlistItem{ID: "tmdb:movie:949", MediaType: "movie", Name: "Heat", ExternalIDs: map[string]string{"tmdb": "949"}})
	type rec struct {
		Items              []dto.BaseItemDto
		RecommendationType string
		BaselineItemName   string
		CategoryID         string `json:"CategoryId"`
	}
	got := decode[[]rec](t, h.do(http.MethodGet, "/Movies/Recommendations?categoryLimit=5&ItemLimit=1", tok, nil))
	if len(got) != 3 {
		t.Fatalf("recommendations = %+v", got)
	}
	if got[0].RecommendationType != "SimilarToRecentlyPlayed" || got[0].BaselineItemName != "Inception" || len(got[0].Items) != 1 || got[0].CategoryID != deriveID(refMovie, "tmdb:movie:27205") {
		t.Fatalf("recently played = %+v", got[0])
	}
	if got[1].RecommendationType != "SimilarToRecentlyPlayed" || got[1].BaselineItemName != "The Matrix" {
		t.Fatalf("second = %+v", got[1])
	}
	if got[2].RecommendationType != "SimilarToLikedItem" || got[2].BaselineItemName != "Heat" {
		t.Fatalf("liked = %+v", got[2])
	}
	if got := decode[[]rec](t, h.do(http.MethodGet, "/Movies/Recommendations?categoryLimit=1", tok, nil)); len(got) != 1 || len(got[0].Items) != 2 {
		t.Fatalf("category limit = %+v", got)
	}
}

func TestSearchHints(t *testing.T) {
	h, tok := browseHarness(t)
	type hint struct {
		ItemID, ID, Name, Type, MediaType, PrimaryImageTag string
		MatchedTerm                                        string
	}
	type result struct {
		SearchHints      []hint
		TotalRecordCount int
	}
	got := decode[result](t, h.do(http.MethodGet, "/Search/Hints?searchTerm=matrix", tok, nil))
	types := map[string]bool{}
	for _, h := range got.SearchHints {
		types[h.Type] = true
		if h.ItemID == "" || h.ItemID != h.ID || h.MatchedTerm != "matrix" {
			t.Fatalf("hint = %+v", h)
		}
	}
	if got.TotalRecordCount != len(got.SearchHints) || !types[dto.KindMovie] || !types[dto.KindSeries] || !types["Person"] {
		t.Fatalf("hints = %+v", got)
	}
	movies := decode[result](t, h.do(http.MethodGet, "/Search/Hints?searchTerm=matrix&includeItemTypes=Movie&limit=1", tok, nil))
	if len(movies.SearchHints) != 1 || movies.SearchHints[0].Type != dto.KindMovie || movies.SearchHints[0].MediaType != "Video" {
		t.Fatalf("movie hints = %+v", movies)
	}
}

func TestItemsByNameAndYears(t *testing.T) {
	h, tok := browseHarness(t)
	trending := viewNamed(t, h, tok, "Trending Movies")
	h.do(http.MethodGet, "/Items?ParentId="+trending, tok, nil) // registers genres
	genre := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Genres/Science%20Fiction", tok, nil))
	if genre.Type != "Genre" || genre.Name != "Science Fiction" || genre.ID != h.srv.genreID("Science Fiction") {
		t.Fatalf("genre = %+v", genre)
	}
	if rec := h.do(http.MethodGet, "/Genres/Polka", tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown genre: %d", rec.Code)
	}
	h.do(http.MethodGet, "/Items?ParentId="+viewNamed(t, h, tok, "Trending Shows"), tok, nil)
	if studio := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Studios/HBO", tok, nil)); studio.Type != "Studio" || studio.Name != "HBO" {
		t.Fatalf("studio = %+v", studio)
	}
	person := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Persons/Keanu%20Reeves", tok, nil))
	if person.Type != "Person" || person.Overview != "Actor." {
		t.Fatalf("person = %+v", person)
	}
	if rec := h.do(http.MethodGet, "/Persons/Keanu", tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("inexact person: %d", rec.Code)
	}

	years := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Years?ParentId="+trending+"&SortOrder=Descending", tok, nil))
	if years.TotalRecordCount != 2 || years.Items[0].Name != "2010" || years.Items[1].Name != "1999" || years.Items[0].Type != "Year" {
		t.Fatalf("years = %+v", years.Items)
	}
	year := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Years/1999", tok, nil))
	if year.ID != years.Items[1].ID || *year.ProductionYear != 1999 {
		t.Fatalf("year = %+v", year)
	}
	if byID := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+year.ID, tok, nil)); byID.Name != "1999" {
		t.Fatalf("year by id = %+v", byID)
	}
	if rec := h.do(http.MethodGet, "/Years/abc", tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("bad year: %d", rec.Code)
	}
}

func TestPlaylistMoveIsAccepted(t *testing.T) {
	h, lists := listHarness(t)
	tok := h.login("Living Room", "alice-pass")
	list, err := lists.CreateList(h.alice.ID, "Mix")
	if err != nil {
		t.Fatal(err)
	}
	id := h.srv.listItemID(&principal{Profile: h.alice}, list)
	if rec := h.do(http.MethodPost, "/Playlists/"+id+"/Items/abc/Move/0", tok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("move: %d", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/Playlists/0123456789abcdef0123456789abcdef/Items/abc/Move/0", tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign list move: %d", rec.Code)
	}
}
