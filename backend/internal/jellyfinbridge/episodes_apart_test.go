package jellyfinbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// askAs sends a request to the core as another bridge's caller.
func askAs(t *testing.T, h *harness, caller Caller, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	var req *http.Request
	if body != nil {
		raw, _ := json.Marshal(body)
		req = httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	h.srv.ServeAs(rec, req, caller)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	return rec
}

func apartCaller(h *harness) Caller {
	return Caller{Profile: h.alice, Session: models.Session{AccountID: h.alice.AccountID}, OneItemPerEpisode: true}
}

// Other bridges can ask for a file that holds several episodes once per
// episode, as Plex lists it: both entries play the file, and each is watched
// on its own.
func TestFileWithSeveralEpisodesApart(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	series, played := pioneerOne(h)
	caller := apartCaller(h)
	ask := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		return askAs(t, h, caller, method, path, body)
	}

	apart := decode[dto.QueryResult[dto.BaseItemDto]](t, ask(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", nil)).Items
	if len(apart) != 3 || deref(apart[2].IndexNumber) != 6 || apart[2].Name != "War of the World" || apart[2].Overview != "The second half." ||
		apart[1].IndexNumberEnd != nil || apart[2].ID == apart[1].ID {
		t.Fatalf("episodes apart = %+v", apart)
	}
	second := decode[dto.BaseItemDto](t, ask(http.MethodGet, "/Items/"+apart[2].ID, nil))
	if second.Name != "War of the World" || deref(second.IndexNumber) != 6 || deref(second.ParentIndexNumber) != 1 {
		t.Fatalf("second episode = %+v", second)
	}
	info := decode[dto.PlaybackInfoResponse](t, ask(http.MethodPost, "/Items/"+apart[2].ID+"/PlaybackInfo", map[string]any{"IsPlayback": false}))
	if *played != "f5" || len(info.MediaSources) != 1 {
		t.Fatalf("second episode plays %q: %+v", *played, info)
	}
	whole := decode[dto.BaseItemDto](t, ask(http.MethodGet, "/Items/"+series, nil))
	if deref(whole.RecursiveItemCount) != 4 {
		t.Fatalf("series counts %d episodes apart, want 4", deref(whole.RecursiveItemCount))
	}
	seasons := decode[dto.QueryResult[dto.BaseItemDto]](t, ask(http.MethodGet, "/Shows/"+series+"/Seasons", nil)).Items
	if len(seasons) != 2 || deref(seasons[1].ChildCount) != 3 || (seasons[1].UserData != nil && seasons[1].UserData.UnplayedItemCount != nil) {
		t.Fatalf("seasons apart = %+v", seasons)
	}
	if ref, ok := h.srv.ids.get(apart[2].ID); !ok {
		t.Fatal("second episode has no ref")
	} else if kind, id, ok := localProgressIdentity(ref); ok || kind != "" || id != "" {
		t.Fatalf("an unmatched file has no catalog identity: %q %q", kind, id)
	}

	// Its season count leaves the specials out.
	c := &Controller{idle: h.srv}
	if all, numbered, ok := c.Seasons(context.Background(), caller, series); !ok || all != 2 || numbered != 1 {
		t.Fatalf("seasons = %d/%d/%v", all, numbered, ok)
	}
}

// Listed apart, every episode comes once and in order: one with a file of its
// own keeps it, and overlapping files list a shared episode once.
func TestEpisodesApartInOrder(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	file := func(id string, episode, end int) models.LocalMediaItem {
		return models.LocalMediaItem{ID: id, FileName: id + ".mkv", LibraryType: models.LocalMediaLibraryTypeShow, SeasonNumber: 1,
			EpisodeNumber: episode, EpisodeNumberEnd: end}
	}
	group := func(n int, files ...models.LocalMediaItem) models.LocalMediaEpisodeGroup {
		return models.LocalMediaEpisodeGroup{EpisodeNumber: n, Items: files}
	}
	g := models.LocalMediaItemGroup{ID: "runs", Title: "Runs", LibraryType: models.LocalMediaLibraryTypeShow, Seasons: []models.LocalMediaSeasonGroup{{
		SeasonNumber: 1, Episodes: []models.LocalMediaEpisodeGroup{
			group(4, file("e04-e06", 4, 6)), group(5, file("e05", 5, 0)), group(7, file("e07", 7, 0)),
			group(8, file("e08-e10", 8, 10)), group(9, file("e09-e10", 9, 10)),
			group(11, file("e11", 11, 0), file("e11-e12", 11, 12)),
		},
	}}}
	series, played := serveLocalShow(h, g)
	eps := decode[dto.QueryResult[dto.BaseItemDto]](t, askAs(t, h, apartCaller(h), http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", nil)).Items
	got := ""
	for _, ep := range eps {
		got += fmt.Sprintf("%d ", deref(ep.IndexNumber))
	}
	if got != "4 5 6 7 8 9 10 11 12 " {
		t.Fatalf("episodes apart: %s", got)
	}
	// Episode 12 is only in the second version of 11.
	decode[dto.PlaybackInfoResponse](t, askAs(t, h, apartCaller(h), http.MethodPost, "/Items/"+eps[8].ID+"/PlaybackInfo", map[string]any{"IsPlayback": false}))
	if *played != "e11-e12" {
		t.Fatalf("episode 12 plays %q", *played)
	}
	for i, want := range map[int]int{7: 2, 8: 1} {
		if it := decode[dto.BaseItemDto](t, askAs(t, h, apartCaller(h), http.MethodGet, "/Items/"+eps[i].ID, nil)); len(it.MediaSources) != want {
			t.Fatalf("episode %d has %d versions, want %d", deref(it.IndexNumber), len(it.MediaSources), want)
		}
	}
}

// Listed apart, watching episode 5 leaves episode 6 alone.
func TestWatchingOneEpisodeOfAFileApart(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	g := pioneerGroup()
	g.TVDBID = 1
	series, _ := serveLocalShow(h, g)
	caller := apartCaller(h)
	eps := decode[dto.QueryResult[dto.BaseItemDto]](t, askAs(t, h, caller, http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", nil)).Items
	askAs(t, h, caller, http.MethodPost, "/UserPlayedItems/"+eps[1].ID, nil)
	if len(h.history.watched) != 1 || h.history.watched[0].EpisodeNumber != 5 {
		t.Fatalf("watched = %+v", h.history.watched)
	}
}

// A catalog series' season count is known once its details were read, and
// then replaces the placeholder in lists.
func TestCatalogSeasonCount(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	series := h.srv.seriesRefFrom(titleInfo{MediaType: "series", ID: "tvdb:series:1", Name: "Show", ExternalIDs: map[string]string{"tvdb": "1"}})
	c := &Controller{idle: h.srv}
	if _, _, ok := c.Seasons(context.Background(), Caller{Profile: h.alice}, series.GUID); ok {
		t.Fatal("season count known before the details")
	}
	if n := deref(h.srv.titleItem(nil, series.Info).ChildCount); n != 1 {
		t.Fatalf("placeholder = %d", n)
	}
	aired := []models.SeriesEpisode{{SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2020-01-01"}}
	h.srv.noteSeasons(series, &models.SeriesDetails{Seasons: []models.SeriesSeason{
		{Number: 0, Episodes: aired}, {Number: 1, Episodes: aired}, {Number: 2, Episodes: aired}, {Number: 3},
	}})
	if all, numbered, ok := c.Seasons(context.Background(), Caller{Profile: h.alice}, series.GUID); !ok || all != 3 || numbered != 2 {
		t.Fatalf("seasons = %d/%d/%v", all, numbered, ok)
	}
	if n := deref(h.srv.titleItem(nil, series.Info).ChildCount); n != 3 {
		t.Fatalf("listed with %d seasons", n)
	}
}

// A series' season list counts its seasons, which the series page then
// tells under the ID it answers with.
func TestSeriesPageCountsSeasons(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	series := h.srv.seriesRefFrom(titleInfo{MediaType: "series", ID: "tvdb:series:7", Name: "Seven", ExternalIDs: map[string]string{"tvdb": "7"}})
	page := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+series.GUID, tok, nil))
	decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+page.ID+"/Seasons", tok, nil))
	c := &Controller{idle: h.srv}
	for _, id := range []string{series.GUID, page.ID} {
		if all, numbered, ok := c.Seasons(context.Background(), Caller{Profile: h.alice}, id); !ok || all != 1 || numbered != 1 {
			t.Fatalf("seasons of %s = %d/%d/%v", id, all, numbered, ok)
		}
	}
}
