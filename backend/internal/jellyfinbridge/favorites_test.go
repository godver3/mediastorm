package jellyfinbridge

import (
	"net/http"
	"path/filepath"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// Episodes, seasons, people, studios and genres keep their heart: the
// bridge stores those favourites, and lists them where jellyfin-web's
// Favourites tab asks.
func TestBridgeFavorites(t *testing.T) {
	h, tok := browseHarness(t)
	series := h.srv.ids.put(refSeries, "tmdb:tv:1399", refContext{Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}})
	episodes := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil))
	episode := episodes.Items[1].ID
	season := episodes.Items[1].SeasonID
	person := h.srv.ids.put(refPerson, "tmdb:person:6384", refContext{Name: "Keanu Reeves"})
	studio := h.srv.studioItems("HBO")[0].ID
	genre := h.srv.genreID("Drama")

	for _, id := range []string{episode, season, person, studio, genre} {
		data := decode[dto.UserItemData](t, h.do(http.MethodPost, "/UserFavoriteItems/"+id, tok, nil))
		if !data.IsFavorite {
			t.Fatalf("favourite %s not kept: %+v", id, data)
		}
		if got := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+id, tok, nil)); got.UserData == nil || !got.UserData.IsFavorite {
			t.Fatalf("item %s: %+v", id, got.UserData)
		}
	}
	list := func(path string) []string {
		t.Helper()
		return itemNames(decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, path, tok, nil)).Items)
	}
	if got := list("/Items?Filters=IsFavorite&Recursive=true&IncludeItemTypes=Episode"); len(got) != 1 || got[0] != "Second" {
		t.Fatalf("favourite episodes = %v", got)
	}
	if got := list("/Items?Filters=IsFavorite&Recursive=true&IncludeItemTypes=Series"); len(got) != 0 {
		t.Fatalf("favourite series = %v", got)
	}
	if got := list("/Persons?Filters=IsFavorite"); len(got) != 1 || got[0] != "Keanu Reeves" {
		t.Fatalf("favourite people = %v", got)
	}
	if got := list("/Studios?isFavorite=true"); len(got) != 1 || got[0] != "HBO" {
		t.Fatalf("favourite studios = %v", got)
	}
	if got := list("/Genres?isFavorite=true"); len(got) != 1 || got[0] != "Drama" {
		t.Fatalf("favourite genres = %v", got)
	}
	// Listed episodes and seasons show the heart.
	again := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil))
	if again.Items[0].UserData.IsFavorite || !again.Items[1].UserData.IsFavorite {
		t.Fatal("episode hearts wrong")
	}
	seasons := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Seasons", tok, nil))
	for _, s := range seasons.Items {
		if s.UserData.IsFavorite != (s.ID == season) {
			t.Fatalf("season %s heart = %v", s.Name, s.UserData.IsFavorite)
		}
	}

	if data := decode[dto.UserItemData](t, h.do(http.MethodDelete, "/UserFavoriteItems/"+episode, tok, nil)); data.IsFavorite {
		t.Fatal("unfavourite kept the heart")
	}
	if got := list("/Items?Filters=IsFavorite&Recursive=true&IncludeItemTypes=Episode"); len(got) != 0 {
		t.Fatalf("after removal = %v", got)
	}
	// Other profiles do not see them.
	h.srv.favorites.set(favoriteKey("someone-else", person), []byte(`{"r":{"k":"person","s":"tmdb:person:1"}}`))
	if got := h.srv.bridgeFavorites("someone-else"); len(got) != 1 {
		t.Fatalf("other profile = %v", got)
	}
	if got := list("/Persons?Filters=IsFavorite"); len(got) != 1 {
		t.Fatalf("people after another profile's = %v", got)
	}
}

// Movie and series favourites stay the watchlist.
func TestFavoriteMovieStaysWatchlist(t *testing.T) {
	h, tok := browseHarness(t)
	movie := deriveID(refMovie, "tmdb:movie:27205")
	h.srv.ids.put(refMovie, "tmdb:movie:27205", refContext{Name: "Inception", ExternalIDs: map[string]string{"tmdb": "27205"}})
	if data := decode[dto.UserItemData](t, h.do(http.MethodPost, "/UserFavoriteItems/"+movie, tok, nil)); !data.IsFavorite {
		t.Fatalf("movie favourite = %+v", data)
	}
	wl := h.srv.deps.Watchlist.(*fakeWatchlist)
	if len(wl.items) != 2 || wl.items[1].ID != "tmdb:movie:27205" {
		t.Fatalf("watchlist = %+v", wl.items)
	}
	if got := h.srv.bridgeFavorites(h.alice.ID); len(got) != 0 {
		t.Fatalf("bridge favourites = %v", got)
	}
}

func TestBridgeFavoritesPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "favorites.json")
	store := newNamedPrefsStore(path, "favorites", maxFavoritesPerProfile)
	store.set(favoriteKey("p1", deriveID(refPerson, "tmdb:person:1")), []byte(`{"r":{"k":"person","s":"tmdb:person:1","c":{"n":"Someone"}},"a":1}`))
	store.close()

	h := newHarness(t, config.JellyfinBridgeSettings{})
	h.srv.favorites.close()
	h.srv.favorites = newNamedPrefsStore(path, "favorites", maxFavoritesPerProfile)
	got := h.srv.bridgeFavorites("p1", refPerson)
	if len(got) != 1 || got[0] != deriveID(refPerson, "tmdb:person:1") {
		t.Fatalf("persisted = %v", got)
	}
	// The ID index learns the item back.
	if ref, ok := h.srv.ids.get(deriveID(refPerson, "tmdb:person:1")); !ok || ref.Ctx.Name != "Someone" {
		t.Fatalf("ref = %+v %v", ref, ok)
	}
}

// POST /UserItems/{id}/UserData sets favourite, played and position at once.
func TestUpdateUserData(t *testing.T) {
	h, tok := browseHarness(t)
	series := h.srv.ids.put(refSeries, "tmdb:tv:1399", refContext{Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}})
	episodes := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil))
	episode := episodes.Items[1].ID

	data := decode[dto.UserItemData](t, h.do(http.MethodPost, "/UserItems/"+episode+"/UserData", tok, map[string]any{"IsFavorite": true, "Played": true}))
	if !data.IsFavorite || !data.Played {
		t.Fatalf("user data = %+v", data)
	}
	if len(h.history.watched) != 1 || !h.history.watched[0].Watched {
		t.Fatalf("history = %+v", h.history.watched)
	}
	data = decode[dto.UserItemData](t, h.do(http.MethodPost, "/Users/"+h.alice.ID+"/Items/"+episode+"/UserData", tok, map[string]any{"PlaybackPositionTicks": 6000000000}))
	if !data.IsFavorite {
		t.Fatalf("favourite lost = %+v", data)
	}
	if len(h.history.progress) != 1 || h.history.progress[0].Position != 600 {
		t.Fatalf("progress = %+v", h.history.progress)
	}
	if got := decode[dto.UserItemData](t, h.do(http.MethodGet, "/Users/"+h.alice.ID+"/Items/"+episode+"/UserData", tok, nil)); !got.IsFavorite {
		t.Fatalf("get = %+v", got)
	}
	if rec := h.do(http.MethodPost, "/UserItems/0123456789abcdef0123456789abcdef/UserData", tok, map[string]any{"IsFavorite": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown item: %d", rec.Code)
	}
}

// Clients send the whole user data to toggle the heart: Played and the
// position come along and must not re-mark (or un-watch a whole series).
func TestUpdateUserDataAppliesOnlyChanges(t *testing.T) {
	h, tok := browseHarness(t)
	series := h.srv.titleItem(nil, titleFromMetadata(models.Title{ID: "tmdb:tv:1399", Name: "Game of Thrones", MediaType: "series", TMDBID: 1399})).ID
	h.history.watched = nil
	counted := &countingHistory{fakeHistory: h.history}
	h.srv.deps.History = counted
	data := decode[dto.UserItemData](t, h.do(http.MethodPost, "/UserItems/"+series+"/UserData", tok, map[string]any{"IsFavorite": true, "Played": false, "PlaybackPositionTicks": 0}))
	if !data.IsFavorite || counted.writes != 0 {
		t.Fatalf("series: %+v, history writes %d", data, counted.writes)
	}
	// Played on a series is no cascade either.
	h.do(http.MethodPost, "/UserItems/"+series+"/UserData", tok, map[string]any{"Played": true})
	if counted.writes != 0 {
		t.Fatalf("series marked through UserData: %d writes", counted.writes)
	}

	episodes := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil))
	episode := episodes.Items[0].ID
	for range 2 {
		h.do(http.MethodPost, "/UserItems/"+episode+"/UserData", tok, map[string]any{"Played": true, "IsFavorite": false})
	}
	if counted.writes != 1 {
		t.Fatalf("episode marked %d times", counted.writes)
	}
	progress := len(h.history.progress)
	h.do(http.MethodPost, "/UserItems/"+episode+"/UserData", tok, map[string]any{"IsFavorite": true, "Played": true, "PlaybackPositionTicks": 0})
	if counted.writes != 1 || len(h.history.progress) != progress {
		t.Fatalf("heart toggle wrote history: %d watched, %d progress", counted.writes, len(h.history.progress))
	}
}

// countingHistory counts watch-history writes.
type countingHistory struct {
	*fakeHistory
	writes int
}

func (c *countingHistory) UpdateWatchHistory(id string, u models.WatchHistoryUpdate) (models.WatchHistoryItem, error) {
	c.writes++
	return c.fakeHistory.UpdateWatchHistory(id, u)
}
