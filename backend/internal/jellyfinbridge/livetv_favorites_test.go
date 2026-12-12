package jellyfinbridge

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
)

// favoritesHarness is a guide with three channels and in-memory channel
// favourites per profile.
func favoritesHarness(t *testing.T) (*harness, string, func(string) []string) {
	t.Helper()
	now := time.Now().Truncate(time.Minute)
	h, tok := guideHarness(t, []map[string]any{
		{"id": "ch-1", "name": "Charlie", "url": "http://tv.example/1.ts", "tvgId": "one"},
		{"id": "ch-2", "name": "Alpha", "url": "http://tv.example/2.ts", "tvgId": "two"},
		{"id": "ch-3", "name": "Bravo", "url": "http://tv.example/3.ts", "tvgId": "three"},
	}, listEPG{
		"one":   {{Title: "One now", Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)}},
		"two":   {{Title: "Two now", Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)}},
		"three": {{Title: "Three now", Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)}},
	})
	var mu sync.Mutex
	favs := map[string][]string{}
	h.srv.deps.ChannelFavorites = func(profileID string) []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), favs[profileID]...)
	}
	h.srv.deps.SetChannelFavorite = func(profileID, channelID string, favorite bool) error {
		mu.Lock()
		defer mu.Unlock()
		var kept []string
		for _, id := range favs[profileID] {
			if id != channelID {
				kept = append(kept, id)
			}
		}
		if favorite {
			kept = append(kept, channelID)
		}
		favs[profileID] = kept
		return nil
	}
	return h, tok, func(profileID string) []string { return h.srv.deps.ChannelFavorites(profileID) }
}

func TestChannelFavorites(t *testing.T) {
	h, tok, favs := favoritesHarness(t)
	channels := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels", tok, nil))
	bravo := channels.Items[2].ID

	// The heart (Android TV's guide, jellyfin-web) stores a mediastorm
	// favourite channel and answers with the new user data.
	rec := h.do(http.MethodPost, "/UserFavoriteItems/"+bravo, tok, nil)
	if data := decode[dto.UserItemData](t, rec); rec.Code != http.StatusOK || !data.IsFavorite {
		t.Fatalf("favourite = %d %+v", rec.Code, data)
	}
	if got := favs(h.alice.ID); len(got) != 1 || got[0] != "ch-3" {
		t.Fatalf("stored favourites = %v", got)
	}
	if item := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/LiveTv/Channels/"+bravo, tok, nil)); item.UserData == nil || !item.UserData.IsFavorite {
		t.Fatalf("channel user data = %+v", item.UserData)
	}

	// Android TV's "Favorite channels" and "Other channels" rows.
	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?IsFavorite=true", tok, nil))
	if guideNames(got.Items) != "Bravo" || !got.Items[0].UserData.IsFavorite {
		t.Fatalf("favourite channels = %s", guideNames(got.Items))
	}
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?IsFavorite=false", tok, nil))
	if guideNames(got.Items) != "Charlie,Alpha" {
		t.Fatalf("other channels = %s", guideNames(got.Items))
	}
	// "Favourites at the top", in lineup order otherwise (Android TV sends
	// SortBy=SortName: for Jellyfin channels that is their number).
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?EnableFavoriteSorting=true&SortBy=SortName", tok, nil))
	if guideNames(got.Items) != "Bravo,Charlie,Alpha" {
		t.Fatalf("favourites first = %s", guideNames(got.Items))
	}
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?SortBy=Name", tok, nil))
	if guideNames(got.Items) != "Alpha,Bravo,Charlie" {
		t.Fatalf("by name = %s", guideNames(got.Items))
	}
	// "On now" puts favourite channels first.
	onNow := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs/Recommended?IsAiring=true", tok, nil))
	if guideNames(onNow.Items) != "Three now,One now,Two now" {
		t.Fatalf("on now = %s", guideNames(onNow.Items))
	}

	// Another profile has its own favourites.
	other := h.login("bob/Living Room", "bob-pass")
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?IsFavorite=true", other, nil))
	if len(got.Items) != 0 {
		t.Fatalf("bob's favourites = %s", guideNames(got.Items))
	}

	rec = h.do(http.MethodDelete, "/UserFavoriteItems/"+bravo, tok, nil)
	if data := decode[dto.UserItemData](t, rec); data.IsFavorite || len(favs(h.alice.ID)) != 0 {
		t.Fatalf("unfavourite = %+v %v", data, favs(h.alice.ID))
	}
}

// "Recently played" order (jellyfin-web's and Android TV's channel order
// setting): the channels tuned last first, the others in lineup order.
func TestChannelsByDatePlayed(t *testing.T) {
	h, tok, _ := favoritesHarness(t)
	h.srv.deps.Handlers.LiveHLSStart = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"sessionId": "live1", "playlistUrl": "/video/hls/live1/stream.m3u8"})
	}
	channels := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels", tok, nil))
	for _, i := range []int{1, 2} { // Alpha, then Bravo
		h.do(http.MethodPost, "/Items/"+channels.Items[i].ID+"/PlaybackInfo", tok, map[string]any{})
		time.Sleep(10 * time.Millisecond)
	}
	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?SortBy=DatePlayed&SortOrder=Descending", tok, nil))
	if guideNames(got.Items) != "Bravo,Alpha,Charlie" {
		t.Fatalf("recently played = %s", guideNames(got.Items))
	}
	if got.Items[0].UserData.LastPlayedDate == nil || got.Items[2].UserData.LastPlayedDate != nil {
		t.Fatalf("last played dates = %+v / %+v", got.Items[0].UserData, got.Items[2].UserData)
	}
}

// Live TV state survives a restart and makes room when a profile is full.
func TestLiveStatePersistsAndPrunes(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, config.JellyfinBridgeSettings{})
	h.srv.deps.CacheDir = dir
	h.srv.liveStateSet("p1", liveStateChannel, "ch-1", liveStateEntry{At: time.Unix(1000, 0).UTC()})
	h.srv.stopLiveTV()
	again := &Server{deps: Deps{CacheDir: dir}}
	if e, ok := again.liveStateGet("p1", liveStateChannel, "ch-1"); !ok || !e.At.Equal(time.Unix(1000, 0)) {
		t.Fatalf("reloaded entry = %+v %v", e, ok)
	}
	defer again.stopLiveTV()
	for i := 0; i < maxLiveStatePerProfile+5; i++ {
		again.liveStateSet("p2", liveStateChannel, itoa(i), liveStateEntry{At: time.Unix(int64(2000+i), 0)})
	}
	if _, ok := again.liveStateGet("p2", liveStateChannel, itoa(maxLiveStatePerProfile+4)); !ok {
		t.Fatal("newest entry not stored")
	}
	if _, ok := again.liveStateGet("p2", liveStateChannel, "0"); ok {
		t.Fatal("oldest entry kept")
	}
	if _, ok := again.liveStateGet("p1", liveStateChannel, "ch-1"); !ok {
		t.Fatal("another profile's entry pruned")
	}
}

// The state of deleted profiles is dropped when the state is loaded.
func TestLiveStateDropsDeletedProfiles(t *testing.T) {
	dir := t.TempDir()
	first := &Server{deps: Deps{CacheDir: dir}}
	h := newHarness(t, config.JellyfinBridgeSettings{})
	first.liveStateSet(h.alice.ID, liveStateChannel, "ch-1", liveStateEntry{At: time.Unix(1000, 0).UTC()})
	first.liveStateSet("deleted-profile", liveStateChannel, "ch-1", liveStateEntry{At: time.Unix(1000, 0).UTC()})
	first.stopLiveTV()
	again := &Server{deps: Deps{CacheDir: dir, Users: h.users}}
	defer again.stopLiveTV()
	if _, ok := again.liveStateGet(h.alice.ID, liveStateChannel, "ch-1"); !ok {
		t.Fatal("existing profile's state dropped")
	}
	if _, ok := again.liveStateGet("deleted-profile", liveStateChannel, "ch-1"); ok {
		t.Fatal("deleted profile's state kept")
	}
}
