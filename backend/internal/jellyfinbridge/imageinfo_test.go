package jellyfinbridge

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

func backdropTitle() models.Title {
	return models.Title{
		ID: "tmdb:movie:27205", Name: "Inception", MediaType: "movie", TMDBID: 27205,
		Poster:   &models.Image{URL: "https://image.tmdb.org/t/p/w500/poster.jpg"},
		Backdrop: &models.Image{URL: "https://image.tmdb.org/t/p/original/b0.jpg"},
		Backdrops: []models.Image{
			{URL: "https://image.tmdb.org/t/p/original/b0.jpg"}, // the first again
			{URL: "https://image.tmdb.org/t/p/original/b1.jpg"},
			{URL: "https://image.tmdb.org/t/p/original/b2.jpg"},
		},
		Ratings: []models.Rating{{Source: "imdb", Value: 8.8, Max: 10}, {Source: "tomatoes", Value: 87, Max: 100}},
	}
}

// Titles carry all their backdrops (clients rotate them) and the Rotten
// Tomatoes score as CriticRating.
func TestTitleBackdropsAndCriticRating(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	h.srv.deps.Handlers.ImageProxy = func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.Query().Get("url"))
	}
	tok := h.login("Living Room", "alice-pass")
	item := h.srv.titleItem(nil, titleFromMetadata(backdropTitle()))
	if len(item.BackdropImageTags) != 3 || item.BackdropImageTags[2] != imageTag("https://image.tmdb.org/t/p/original/b2.jpg") {
		t.Fatalf("backdrop tags = %v", item.BackdropImageTags)
	}
	if item.CriticRating == nil || *item.CriticRating != 87 {
		t.Fatalf("critic rating = %v", item.CriticRating)
	}
	// A sparse record (watchlist) of the same title keeps them.
	again := h.srv.titleItem(nil, titleInfo{MediaType: "movie", ID: "tmdb:movie:27205", Name: "Inception", ExternalIDs: map[string]string{"tmdb": "27205"}})
	if len(again.BackdropImageTags) != 3 {
		t.Fatalf("sparse backdrop tags = %v", again.BackdropImageTags)
	}

	get := func(path string) (int, string) {
		rec := h.do(http.MethodGet, path, "", nil)
		return rec.Code, rec.Body.String()
	}
	if code, body := get("/Items/" + item.ID + "/Images/Backdrop/2"); code != http.StatusOK || body != "https://image.tmdb.org/t/p/original/b2.jpg" {
		t.Fatalf("backdrop 2 = %d %q", code, body)
	}
	if code, body := get("/Items/" + item.ID + "/Images/Backdrop/0"); code != http.StatusOK || body != "https://image.tmdb.org/t/p/original/b0.jpg" {
		t.Fatalf("backdrop 0 = %d %q", code, body)
	}
	for _, path := range []string{"/Images/Backdrop/3", "/Images/Art", "/Images/Banner"} {
		if code, _ := get("/Items/" + item.ID + path); code != http.StatusNotFound {
			t.Fatalf("%s = %d", path, code)
		}
	}

	type info struct {
		ImageType  string
		ImageIndex *int
		ImageTag   string
	}
	list := decode[[]info](t, h.do(http.MethodGet, "/Items/"+item.ID+"/Images", tok, nil))
	var backdrops int
	for _, img := range list {
		if img.ImageType == "Backdrop" {
			if img.ImageIndex == nil || *img.ImageIndex != backdrops || img.ImageTag != item.BackdropImageTags[backdrops] {
				t.Fatalf("backdrop info = %+v", img)
			}
			backdrops++
		}
	}
	if backdrops != 3 || list[0].ImageType != dto.ImagePrimary || list[0].ImageTag != item.ImageTags[dto.ImagePrimary] {
		t.Fatalf("image list = %+v", list)
	}
}

func TestImageNotModified(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	calls := 0
	h.srv.deps.Handlers.ImageProxy = func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, "jpeg")
	}
	item := h.srv.titleItem(nil, titleFromMetadata(backdropTitle()))
	path := "/Items/" + item.ID + "/Images/Primary?fillWidth=300&tag=" + item.ImageTags[dto.ImagePrimary]
	first := h.do(http.MethodGet, path, "", nil)
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || etag == "" {
		t.Fatalf("first = %d %q", first.Code, etag)
	}
	req, _ := http.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("If-None-Match", etag)
	rec := serveImage(h, req)
	if rec.Code != http.StatusNotModified || calls != 1 {
		t.Fatalf("revalidation = %d (proxy calls %d)", rec.Code, calls)
	}
	// Another size is another response.
	req, _ = http.NewRequest(http.MethodGet, "/Items/"+item.ID+"/Images/Primary?fillWidth=600", nil)
	req.Header.Set("If-None-Match", etag)
	if rec := serveImage(h, req); rec.Code != http.StatusOK {
		t.Fatalf("other size = %d", rec.Code)
	}
}

// A client that cached an ID keeps it while it looks the item up.
func TestIDLookupKeepsRefAlive(t *testing.T) {
	s := newIDStore("")
	id := s.put(refMovie, "tmdb:movie:1", refContext{Name: "Old"})
	old := time.Now().Add(-100 * 24 * time.Hour).Unix()
	s.mu.Lock()
	ref := s.refs[id]
	ref.Seen = old
	s.refs[id] = ref
	s.mu.Unlock()
	if _, ok := s.get(id); !ok {
		t.Fatal("lost")
	}
	s.mu.RLock()
	seen := s.refs[id].Seen
	s.mu.RUnlock()
	if seen <= old {
		t.Fatal("lookup did not refresh Seen")
	}
}

// A title known by its TVDB ID in one record and by its TMDB ID in the
// metadata has two GUIDs. The older one keeps opening the record's own
// identity: a watchlist row with only the TVDB ID stays a favourite under
// it and can be removed through it.
func TestOlderIdentityKeepsItsOwnGUID(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	wl := h.srv.deps.Watchlist.(*fakeWatchlist)
	wl.items = append(wl.items, models.WatchlistItem{ID: "tvdb:series:121361", MediaType: "series", Name: "Game of Thrones", ExternalIDs: map[string]string{"tvdb": "121361"}})
	favs := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?Filters=IsFavorite&Recursive=true&IncludeItemTypes=Series", tok, nil))
	if favs.TotalRecordCount != 1 {
		t.Fatalf("favourite series = %v", itemNames(favs.Items))
	}
	oldID := favs.Items[0].ID
	// Metadata lists the title with its TMDB ID.
	full := titleFromMetadata(models.Title{ID: "tmdb:tv:1399", Name: "Game of Thrones", MediaType: "series", TMDBID: 1399, TVDBID: 121361, IMDBID: "tt0944947"})
	if newID := h.srv.titleItem(nil, full).ID; newID == oldID {
		t.Fatal("same GUID")
	}
	item := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+oldID, tok, nil))
	if item.ID != oldID || item.UserData == nil || !item.UserData.IsFavorite {
		t.Fatalf("old GUID = %s fav %+v", item.ID, item.UserData)
	}
	h.do(http.MethodDelete, "/UserFavoriteItems/"+oldID, tok, nil)
	for _, wi := range wl.items {
		if wi.ID == "tvdb:series:121361" {
			t.Fatalf("watchlist row not removed: %+v", wl.items)
		}
	}
}

// A record with a wrong external ID never takes over another title's GUID,
// not even after its detail page merged it with metadata.
func TestWrongExternalIDDoesNotRedirectAnotherTitle(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	matrix := h.srv.titleItem(nil, titleInfo{MediaType: "movie", ID: "tt0133093", Name: "The Matrix", ExternalIDs: map[string]string{"imdb": "tt0133093"}}).ID
	bogus := h.srv.titleItem(nil, titleInfo{MediaType: "movie", ID: "tmdb:movie:999", Name: "Not The Matrix", ExternalIDs: map[string]string{"tmdb": "999", "imdb": "tt0133093"}}).ID
	h.do(http.MethodGet, "/Items/"+bogus, tok, nil) // detail page: enrich
	if got := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+matrix, tok, nil)); got.ID != matrix || got.Name != "The Matrix" {
		t.Fatalf("The Matrix's GUID opens %q (%s)", got.Name, got.ID)
	}
}

func serveImage(h *harness, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}
