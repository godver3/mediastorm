package jellyfinbridge

import (
	"net/http"
	"testing"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// A file that holds two episodes is one Jellyfin episode, numbered 5-6.
func TestFileWithSeveralEpisodes(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	series, _ := pioneerOne(h)

	eps := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items
	if len(eps) != 2 || eps[1].Name != "Sea Change" || deref(eps[1].IndexNumber) != 5 || eps[1].IndexNumberEnd == nil || *eps[1].IndexNumberEnd != 6 || eps[0].IndexNumberEnd != nil {
		t.Fatalf("Jellyfin episodes = %+v", eps)
	}
	if one := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+eps[1].ID, tok, nil)); deref(one.IndexNumberEnd) != 6 {
		t.Fatalf("the episode on its own = %+v", one)
	}
	whole := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+series, tok, nil))
	if deref(whole.RecursiveItemCount) != 3 || deref(whole.ChildCount) != 2 {
		t.Fatalf("Jellyfin series counts: %d episodes, %d seasons", deref(whole.RecursiveItemCount), deref(whole.ChildCount))
	}
}

// The file of two episodes may be any version of the first: it is still 5-6.
func TestSeveralEpisodesInALaterVersion(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	g := pioneerGroup()
	g.Seasons[1].Episodes[1].Items = append([]models.LocalMediaItem{{ID: "f5-single", FileName: "s01e05.mkv",
		LibraryType: models.LocalMediaLibraryTypeShow, SeasonNumber: 1, EpisodeNumber: 5}}, g.Seasons[1].Episodes[1].Items...)
	series, _ := serveLocalShow(h, g)
	eps := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items
	if len(eps) != 2 || deref(eps[1].IndexNumberEnd) != 6 {
		t.Fatalf("Jellyfin episodes = %+v", eps)
	}
}

// Watching 5-6 watches episode 6 as well, which other bridges list on its own.
func TestWatchingBothEpisodesOfAFile(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	g := pioneerGroup()
	g.TVDBID = 1
	series, _ := serveLocalShow(h, g)
	eps := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items
	if rec := h.do(http.MethodPost, "/UserPlayedItems/"+eps[1].ID, tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("played: %d", rec.Code)
	}
	watched := map[int]bool{}
	for _, w := range h.history.watched {
		watched[w.EpisodeNumber] = w.Watched
	}
	if len(watched) != 2 || !watched[5] || !watched[6] {
		t.Fatalf("watched = %+v", h.history.watched)
	}
	h.do(http.MethodDelete, "/UserPlayedItems/"+eps[1].ID, tok, nil)
	for _, w := range h.history.watched {
		if w.Watched {
			t.Fatalf("still watched: %+v", w)
		}
	}
}

func pioneerGroup() models.LocalMediaItemGroup {
	file := func(id, name string, episode, end int, later ...models.LocalMediaEpisode) []models.LocalMediaItem {
		return []models.LocalMediaItem{{ID: id, FileName: name, LibraryType: models.LocalMediaLibraryTypeShow, SeasonNumber: 1,
			EpisodeNumber: episode, EpisodeNumberEnd: end, LaterEpisodes: later}}
	}
	return models.LocalMediaItemGroup{ID: "pioneer", Title: "Pioneer One", LibraryType: models.LocalMediaLibraryTypeShow, Seasons: []models.LocalMediaSeasonGroup{
		{SeasonNumber: 0, Episodes: []models.LocalMediaEpisodeGroup{{EpisodeNumber: 1, Items: file("f0", "s00e01.mkv", 1, 0)}}},
		{SeasonNumber: 1, Episodes: []models.LocalMediaEpisodeGroup{
			{EpisodeNumber: 4, EpisodeTitle: "Triangular Diplomacy", Items: file("f4", "s01e04.mkv", 4, 0)},
			{EpisodeNumber: 5, EpisodeTitle: "Sea Change", Items: file("f5", "s01e05-e06.mkv", 5, 6,
				models.LocalMediaEpisode{EpisodeNumber: 6, EpisodeTitle: "War of the World", EpisodeOverview: "The second half."})},
		}},
	}}
}

// pioneerOne serves a local show with specials and a file that holds
// episodes 5 and 6.
func pioneerOne(h *harness) (series string, played *string) {
	return serveLocalShow(h, pioneerGroup())
}

// serveLocalShow serves a local show. It returns the show's ID and the file
// played last.
func serveLocalShow(h *harness, g models.LocalMediaItemGroup) (series string, played *string) {
	h.srv.deps.Handlers.LocalGroups = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, models.LocalMediaGroupListResult{Groups: []models.LocalMediaItemGroup{g}, Total: 1})
	}
	played = new(string)
	h.srv.deps.Handlers.LocalItemPlayback = func(w http.ResponseWriter, r *http.Request) {
		*played = mux.Vars(r)["itemID"]
		writeJSON(w, http.StatusOK, localPlaybackResponse{StreamPath: "/local/" + *played, DurationSeconds: 240, FileName: *played + ".mkv"})
	}
	localGroups.mu.Lock()
	localGroups.entries = map[string]localGroupEntry{}
	localGroups.mu.Unlock()
	return h.srv.localSeriesItem(nil, "lib-tv", g, false).ID, played
}

func deref(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}
