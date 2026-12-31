package jellyfinbridge

import (
	"net/http"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// watchedEpisodes are the episode numbers the history marks watched.
func watchedEpisodes(h *harness) map[int]bool {
	h.history.mu.Lock()
	defer h.history.mu.Unlock()
	out := map[int]bool{}
	for _, w := range h.history.watched {
		if w.Watched {
			out[w.EpisodeNumber] = true
		}
	}
	return out
}

// pioneerWithSingleVersion is pioneerGroup with a second, single-episode
// file of episode 5 listed first.
func pioneerWithSingleVersion() models.LocalMediaItemGroup {
	g := pioneerGroup()
	g.TVDBID = 1
	g.Seasons[1].Episodes[1].Items = append([]models.LocalMediaItem{{ID: "f5-single", FileName: "s01e05.mkv",
		LibraryType: models.LocalMediaLibraryTypeShow, SeasonNumber: 1, EpisodeNumber: 5}}, g.Seasons[1].Episodes[1].Items...)
	return g
}

// Watching the version that holds episode 5 alone watches no later episode;
// watching the one that holds 5-6 does, at 90 % without a stop report.
func TestWatchingAVersionMarksOnlyWhatItHolds(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	series, played := serveLocalShow(h, pioneerWithSingleVersion())
	eps := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items
	ep5 := eps[1].ID

	watch := func(mediaSourceID string) {
		t.Helper()
		info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+ep5+"/PlaybackInfo", tok, map[string]any{"MediaSourceId": mediaSourceID}))
		if rec := h.do(http.MethodPost, "/Sessions/Playing/Progress", tok, map[string]any{
			"ItemId": ep5, "MediaSourceId": info.MediaSources[0].ID, "PlaySessionId": info.PlaySessionID, "PositionTicks": int64(230) * ticksPerSecond,
		}); rec.Code != http.StatusNoContent {
			t.Fatalf("progress = %d", rec.Code)
		}
	}
	watch(deriveID(refLocal, "f5-single"))
	if *played != "f5-single" {
		t.Fatalf("played %q, want the single version", *played)
	}
	if w := watchedEpisodes(h); w[6] {
		t.Fatalf("the single version watched episode 6: %v", w)
	}
	watch(deriveID(refLocal, "f5"))
	if *played != "f5" {
		t.Fatalf("played %q, want the double version", *played)
	}
	if w := watchedEpisodes(h); !w[6] {
		t.Fatalf("the double version did not watch episode 6: %v", w)
	}
}

// Marking a local show or season played marks its episodes.
func TestMarkingALocalShowPlayed(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	g := pioneerGroup()
	g.TVDBID = 1
	series, _ := serveLocalShow(h, g)
	seasons := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Seasons", tok, nil)).Items
	var season1 string
	for _, s := range seasons {
		if deref(s.IndexNumber) == 1 {
			season1 = s.ID
		}
	}
	if rec := h.do(http.MethodPost, "/UserPlayedItems/"+season1, tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("played: %d", rec.Code)
	}
	if w := watchedEpisodes(h); !w[4] || !w[5] || !w[6] || len(w) != 3 {
		t.Fatalf("season 1 marked %v, want 4, 5 and 6", w)
	}
	if rec := h.do(http.MethodPost, "/UserPlayedItems/"+series, tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("played: %d", rec.Code)
	}
	if w := watchedEpisodes(h); !w[1] {
		t.Fatalf("the show marked %v, want its special too", w)
	}
}

// A watched show is played although a special is not; a show without
// external IDs keeps no watch state to show.
func TestLocalShowCounts(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	g := pioneerGroup()
	g.TVDBID = 1
	series, _ := serveLocalShow(h, g)
	eps := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items
	for _, ep := range eps {
		h.do(http.MethodPost, "/UserPlayedItems/"+ep.ID, tok, nil)
	}
	whole := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+series, tok, nil))
	if whole.UserData == nil || !whole.UserData.Played || deref(whole.UserData.UnplayedItemCount) != 0 {
		t.Fatalf("show user data = %+v, want played with the special unwatched", whole.UserData)
	}

	unmatched := pioneerGroup()
	series, _ = serveLocalShow(h, unmatched)
	whole = decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+series, tok, nil))
	if whole.UserData != nil && whole.UserData.UnplayedItemCount != nil {
		t.Fatalf("unmatched show counts %d unplayed", *whole.UserData.UnplayedItemCount)
	}
}

// An informational PlaybackInfo describes the device's play session of the
// file instead of opening and probing another.
func TestInformationalLocalPlaybackInfoReusesTheSession(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	probes := 0
	h.srv.deps.Handlers.ProbeVideo = func(w http.ResponseWriter, _ *http.Request) {
		probes++
		writeJSON(w, http.StatusOK, map[string]any{"durationSeconds": 240, "videoStreams": []map[string]any{{"index": 0, "codecName": "h264"}}})
	}
	series, _ := pioneerOne(h)
	ep := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items[0].ID
	first := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+ep+"/PlaybackInfo", tok, map[string]any{}))
	again := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+ep+"/PlaybackInfo?IsPlayback=false", tok, map[string]any{"IsPlayback": false}))
	if again.PlaySessionID != first.PlaySessionID || probes != 1 {
		t.Fatalf("session %s then %s, %d probes; want the same session and one probe", first.PlaySessionID, again.PlaySessionID, probes)
	}
}

// Track preferences for a local episode are those of the series it was
// matched to.
func TestLocalTracksUseTheMatchedTitle(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	var asked string
	h.srv.deps.SelectTracks = func(_, _, titleID string, _ []models.AudioStreamInfo, _ []models.SubtitleStreamInfo) *models.TrackSelection {
		asked = titleID
		return nil
	}
	h.srv.deps.Handlers.ProbeVideo = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"durationSeconds": 240, "audioStreams": []map[string]any{{"index": 1, "codecName": "aac", "language": "ger"}}})
	}
	g := pioneerGroup()
	g.TVDBID = 1
	g.Seasons[1].Episodes[0].Items[0].MatchedTitleID = "tvdb:series:1"
	series, _ := serveLocalShow(h, g)
	ep := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items[0].ID
	decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+ep+"/PlaybackInfo", tok, map[string]any{}))
	if asked != "tvdb:series:1" {
		t.Fatalf("track preferences asked for %q, want the matched series", asked)
	}
}

// An informational PlaybackInfo for an NZB file does not resolve its release.
func TestInformationalLocalPlaybackInfoLeavesNZBAlone(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	g := pioneerGroup()
	g.Seasons[1].Episodes[0].Items[0].FileName = "Pioneer.One.S01E04.1080p.nzb"
	series, played := serveLocalShow(h, g)
	ep := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)).Items[0].ID
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+ep+"/PlaybackInfo?IsPlayback=false", tok, map[string]any{"IsPlayback": false}))
	if *played != "" || info.PlaySessionID != "" || len(info.MediaSources) != 1 || info.MediaSources[0].Container != "mkv" {
		t.Fatalf("opened %q, answer %+v", *played, info)
	}
	if info = decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+ep+"/PlaybackInfo", tok, map[string]any{})); *played != "f4" || info.PlaySessionID == "" {
		t.Fatalf("playing it opened %q, answer %+v", *played, info)
	}
}
