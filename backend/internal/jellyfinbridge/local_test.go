package jellyfinbridge

import (
	"net/http"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

func TestLocalProgressIdentity(t *testing.T) {
	tests := []struct {
		name          string
		ref           itemRef
		wantType      string
		wantID        string
		wantTrackable bool
	}{
		{
			name:          "matched local movie",
			ref:           itemRef{Kind: refLocal, Ctx: refContext{TitleID: "tmdb:movie:10378"}},
			wantType:      "movie",
			wantID:        "tmdb:movie:10378",
			wantTrackable: true,
		},
		{
			// Plex/Jellyfin library items keep a localmedia: title ID but carry
			// the provider's catalog IDs.
			name:          "remote library movie with external IDs",
			ref:           itemRef{Kind: refLocal, Ctx: refContext{TitleID: "localmedia:6caa11ca", ExternalIDs: map[string]string{"tmdb": "10378", "imdb": "tt1254207"}}},
			wantType:      "movie",
			wantID:        "tmdb:movie:10378",
			wantTrackable: true,
		},
		{
			name:          "remote library movie with only an IMDb ID",
			ref:           itemRef{Kind: refLocal, Ctx: refContext{TitleID: "localmedia:6caa11ca", ExternalIDs: map[string]string{"imdb": "tt1254207"}}},
			wantType:      "movie",
			wantID:        "tt1254207",
			wantTrackable: true,
		},
		{
			name: "unmatched local movie",
			ref:  itemRef{Kind: refLocal, Ctx: refContext{TitleID: "localmedia:6caa11ca"}},
		},
		{
			name:          "local episode with series IDs",
			ref:           itemRef{Kind: refLocal, Ctx: refContext{TitleID: "localmedia:abc", ViewKey: "group", ExternalIDs: map[string]string{"tmdb": "1399"}, Season: 1, Episode: 2}},
			wantType:      "episode",
			wantID:        "tmdb:tv:1399:s01e02",
			wantTrackable: true,
		},
		{
			name: "local episode without IDs",
			ref:  itemRef{Kind: refLocal, Ctx: refContext{TitleID: "localmedia:abc", ViewKey: "group", Season: 1, Episode: 2}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotType, gotID, ok := localProgressIdentity(tc.ref)
			if ok != tc.wantTrackable || gotType != tc.wantType || gotID != tc.wantID {
				t.Fatalf("localProgressIdentity = (%q, %q, %v), want (%q, %q, %v)", gotType, gotID, ok, tc.wantType, tc.wantID, tc.wantTrackable)
			}
		})
	}
}

// Seasons of a local series take IsSpecialSeason and AdjacentTo like any.
func TestLocalSeasonsFilters(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	episode := func(id string) []models.LocalMediaEpisodeGroup {
		return []models.LocalMediaEpisodeGroup{{EpisodeNumber: 1, Items: []models.LocalMediaItem{{ID: id}}}}
	}
	g := models.LocalMediaItemGroup{ID: "local-show", Title: "Local Show", Seasons: []models.LocalMediaSeasonGroup{
		{SeasonNumber: 0, Episodes: episode("s0")}, {SeasonNumber: 1, Episodes: episode("s1")}, {SeasonNumber: 2, Episodes: episode("s2")}, {SeasonNumber: 3, Episodes: episode("s3")},
	}}
	h.srv.deps.Handlers.LocalGroups = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, models.LocalMediaGroupListResult{Groups: []models.LocalMediaItemGroup{g}, Total: 1})
	}
	localGroups.mu.Lock()
	localGroups.entries = map[string]localGroupEntry{}
	localGroups.mu.Unlock()
	series := h.srv.localSeriesItem(nil, "lib-tv", g, false).ID
	seasons := func(query string) []string {
		t.Helper()
		return itemNames(decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Seasons?"+query, tok, nil)).Items)
	}
	all := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Seasons", tok, nil)).Items
	if len(all) != 4 {
		t.Fatalf("seasons = %v", itemNames(all))
	}
	if got := seasons("IsSpecialSeason=false"); len(got) != 3 {
		t.Fatalf("regular = %v", got)
	}
	if got := seasons("AdjacentTo=" + all[2].ID); len(got) != 3 || got[0] != all[1].Name || got[2] != all[3].Name {
		t.Fatalf("adjacent = %v", got)
	}
}
