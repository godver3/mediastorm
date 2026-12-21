package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/accounts"
	"novastream/services/customlists"
	"novastream/services/hiddenitems"
	"novastream/services/history"
	"novastream/services/user_settings"
	"novastream/services/users"
	"novastream/services/watchlist"
)

type profileCopyFixture struct {
	h             *AdminUIHandler
	users         *users.Service
	settings      *user_settings.Service
	copies        ProfileCopyServices
	source, other models.User
	home, cottage string
}

const copyPassword = "fixture-account-password"

func newProfileCopyFixture(t *testing.T) *profileCopyFixture {
	t.Helper()
	t.Setenv("STRMR_INITIAL_ADMIN_PASSWORD", copyPassword)
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	f := &profileCopyFixture{}
	var err error
	f.users, err = users.NewService(dir)
	must(err)
	f.settings, err = user_settings.NewService(dir)
	must(err)
	f.copies.History, err = history.NewService(dir)
	must(err)
	f.copies.Watchlist, err = watchlist.NewService(dir)
	must(err)
	f.copies.CustomLists, err = customlists.NewService(dir)
	must(err)
	f.copies.HiddenItems, err = hiddenitems.NewService(dir)
	must(err)
	accountService, err := accounts.NewService(dir)
	must(err)
	home, err := accountService.Create("home", copyPassword)
	must(err)
	cottage, err := accountService.Create("cottage", copyPassword)
	must(err)
	f.home, f.cottage = home.ID, cottage.ID
	f.source, err = f.users.CreateForAccount(f.home, "Liam")
	must(err)
	f.other, err = f.users.CreateForAccount(f.cottage, "Emma")
	must(err)
	f.h = &AdminUIHandler{
		usersService: f.users, userSettingsService: f.settings, profileCopies: f.copies,
		configManager: config.NewManager(filepath.Join(dir, "settings.json")),
	}
	f.h.SetAccountsService(accountService)
	return f
}

func (f *profileCopyFixture) call(handler http.HandlerFunc, session models.Session, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/admin/api/profiles", strings.NewReader(body))
	ctx := context.WithValue(r.Context(), adminSessionContextKey{}, &session)
	r = r.WithContext(context.WithValue(ctx, auth.ContextKeyAccountID, session.AccountID))
	r.Header.Set("X-Account-Password", copyPassword)
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

var copyMaster = models.Session{IsMaster: true, AccountID: "master"}

func TestCreateProfileCopyTakesEverythingButAccess(t *testing.T) {
	f := newProfileCopyFixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	id := f.source.ID
	_, err := f.users.SetKidsProfile(id, true)
	must(err)
	_, err = f.users.SetKidsMaxMovieRating(id, "PG")
	must(err)
	_, err = f.users.SetPin(id, "1234")
	must(err)
	_, err = f.users.SetAllowShareLinks(id, true)
	must(err)
	_, err = f.users.SetTraktAccountID(id, "trakt-1")
	must(err)
	_, err = f.users.SetIconFile(id, []byte("icon"), "image/png")
	must(err)

	list, err := f.copies.CustomLists.CreateList(id, "Weekend")
	must(err)
	_, err = f.copies.CustomLists.AddItem(id, list.ID, models.WatchlistUpsert{ID: "tmdb:1", MediaType: "movie", Name: "One"})
	must(err)
	synced := time.Now()
	_, err = f.copies.Watchlist.AddOrUpdate(id, models.WatchlistUpsert{ID: "tmdb:2", MediaType: "movie", Name: "Two", SyncSource: "plex:a:b", SyncedAt: &synced})
	must(err)
	watchedAt := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = f.copies.History.ImportWatchHistory(id, []models.WatchHistoryUpdate{{MediaType: "movie", ItemID: "tmdb:3", Name: "Three", Watched: models.BoolPtr(true), WatchedAt: watchedAt}})
	must(err)
	_, err = f.copies.HiddenItems.Hide(id, models.HiddenItemUpsert{ID: "tmdb:4", MediaType: "movie", Name: "Four"})
	must(err)

	settings := models.UserSettings{}
	settings.Playback.PreferredAudioLanguage = "fra"
	settings.Playback.MaxConcurrentStreams = models.IntPtr(2)
	settings.LiveTV.FavoriteChannels = []string{"news"}
	settings.LiveTV.XtreamPassword = models.StringPtr("secret")
	settings.QualityPresets = &models.QualityPresetSelection{PickerPresets: models.StringSlicePtr([]string{"simple"})}
	settings.HomeShelves.Shelves = []models.ShelfConfig{
		{ID: "weekend", Enabled: true, ListURL: customListShelfURLPrefix + list.ID},
		{ID: "trakt", Enabled: true, TraktAccountID: "trakt-1"},
		{ID: "continue-watching", Enabled: true},
	}
	must(f.settings.Update(id, settings))

	w := f.call(f.h.CreateProfile, copyMaster, `{"name":"Liam 2","accountId":"`+f.cottage+`","copyFrom":"`+id+`","copyWatchData":true}`)
	var created profileCopyResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &created) != nil || len(created.CopyWarnings) != 0 {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body)
	}

	user, _ := f.users.Get(created.ID)
	if user.AccountID != f.cottage || !user.IsKidsProfile || user.KidsMaxMovieRating != "PG" || !user.HasIcon() || user.IconURL == mustUser(t, f, id).IconURL {
		t.Fatalf("copied person = %+v", user)
	}
	if user.HasPin() || user.AllowShareLinks || user.TraktAccountID != "" {
		t.Fatalf("copy took access from the source: %+v", user)
	}

	got, _ := f.settings.Get(user.ID)
	if got.Playback.PreferredAudioLanguage != "fra" || len(got.LiveTV.FavoriteChannels) != 1 || got.QualityPresets == nil || got.QualityPresets.PickerPresets == nil {
		t.Fatalf("settings not copied: %+v", got)
	}
	if got.Playback.MaxConcurrentStreams != nil || got.LiveTV.XtreamPassword != nil {
		t.Fatal("stream limit or provider login was copied")
	}
	lists, _ := f.copies.CustomLists.ListLists(user.ID)
	if len(lists) != 1 || lists[0].ID == list.ID || lists[0].ItemCount != 1 {
		t.Fatalf("lists = %+v", lists)
	}
	shelves := got.HomeShelves.Shelves
	if len(shelves) != 2 || shelves[0].ListURL != customListShelfURLPrefix+lists[0].ID || shelves[1].ID != "continue-watching" {
		t.Fatalf("shelves = %+v", shelves)
	}
	items, _ := f.copies.Watchlist.List(user.ID)
	if len(items) != 1 || items[0].SyncSource != "" || items[0].SyncedAt != nil {
		t.Fatalf("watchlist = %+v", items)
	}
	watched, _ := f.copies.History.ListWatchHistory(user.ID)
	if len(watched) != 1 || !watched[0].WatchedAt.Equal(watchedAt) {
		t.Fatalf("history = %+v", watched)
	}
	if hidden, _ := f.copies.HiddenItems.List(user.ID); len(hidden) != 1 {
		t.Fatalf("hidden = %+v", hidden)
	}
}

func mustUser(t *testing.T, f *profileCopyFixture, id string) models.User {
	t.Helper()
	user, ok := f.users.Get(id)
	if !ok {
		t.Fatalf("no user %s", id)
	}
	return user
}

func TestCreateProfileCopyLimits(t *testing.T) {
	f := newProfileCopyFixture(t)
	household := models.Session{AccountID: f.home}
	for name, tc := range map[string]struct {
		session models.Session
		body    string
		want    int
	}{
		"other household's person": {household, `{"name":"X","copyFrom":"` + f.other.ID + `"}`, http.StatusNotFound},
		"own person":               {household, `{"name":"X","copyFrom":"` + f.source.ID + `"}`, http.StatusOK},
		"missing person":           {copyMaster, `{"name":"X","accountId":"` + f.home + `","copyFrom":"nobody"}`, http.StatusNotFound},
		"adult history to kids":    {copyMaster, `{"name":"X","accountId":"` + f.home + `","copyFrom":"` + f.source.ID + `","isKidsProfile":true,"copyWatchData":true}`, http.StatusBadRequest},
	} {
		before := len(f.users.ListAll())
		w := f.call(f.h.CreateProfile, tc.session, tc.body)
		if w.Code != tc.want {
			t.Errorf("%s: HTTP %d, want %d: %s", name, w.Code, tc.want, w.Body)
		}
		if tc.want != http.StatusOK && len(f.users.ListAll()) != before {
			t.Errorf("%s: a person was created", name)
		}
	}
}

func TestCopyProfileSettingsSectionsAndUndo(t *testing.T) {
	f := newProfileCopyFixture(t)
	from, to := models.UserSettings{}, models.UserSettings{}
	from.Playback.PreferredAudioLanguage = "fra"
	from.Playback.MaxConcurrentStreams = models.IntPtr(9)
	from.Display.AppLanguage = "fr"
	from.Network.HomeWifiSSID = "Home"
	from.LiveTV.FavoriteChannels = []string{"news"}
	from.QualityPresets = &models.QualityPresetSelection{MoviePreset: models.StringPtr("remux"), SeriesPreset: models.StringPtr("simple")}
	to.Playback.PreferredAudioLanguage = "eng"
	to.Playback.MaxConcurrentStreams = models.IntPtr(1)
	to.Display.AppLanguage = "en"
	to.Network.HomeWifiSSID = "Cottage"
	to.LiveTV.XtreamPassword = models.StringPtr("mine")
	to.QualityPresets = &models.QualityPresetSelection{PickerPresets: models.StringSlicePtr([]string{"simple"})}
	if err := f.settings.Update(f.source.ID, from); err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Update(f.other.ID, to); err != nil {
		t.Fatal(err)
	}
	request := func(sections string) string {
		return `{"profileId":"` + f.other.ID + `","copyFrom":"` + f.source.ID + `","sections":` + sections + `}`
	}

	for _, session := range []models.Session{{AccountID: f.home}, {AccountID: f.cottage}} {
		if w := f.call(f.h.CopyProfileSettings, session, request(`["playback"]`)); w.Code != http.StatusNotFound {
			t.Fatalf("household %s copied across households: HTTP %d", session.AccountID, w.Code)
		}
	}
	for _, sections := range []string{`[]`, `["nonsense"]`} {
		if w := f.call(f.h.CopyProfileSettings, copyMaster, request(sections)); w.Code != http.StatusBadRequest {
			t.Fatalf("sections %s: HTTP %d", sections, w.Code)
		}
	}

	w := f.call(f.h.CopyProfileSettings, copyMaster, request(`["playback","quality","live"]`))
	var result struct {
		UndoToken string `json:"undoToken"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body)
	}
	got, _ := f.settings.Get(f.other.ID)
	if got.Playback.PreferredAudioLanguage != "fra" || len(got.LiveTV.FavoriteChannels) != 1 {
		t.Fatalf("chosen sections not copied: %+v", got)
	}
	if got.Display.AppLanguage != "en" || got.Network.HomeWifiSSID != "Cottage" {
		t.Fatal("a section that was not chosen changed")
	}
	if *got.Playback.MaxConcurrentStreams != 1 || models.StringVal(got.LiveTV.XtreamPassword, "") != "mine" {
		t.Fatal("stream limit or provider login changed")
	}
	if got.QualityPresets.MoviePreset != nil || models.StringVal(got.QualityPresets.SeriesPreset, "") != "simple" || got.QualityPresets.PickerPresets == nil {
		t.Fatalf("quality presets = %+v", got.QualityPresets)
	}

	undo := `{"profileId":"` + f.other.ID + `","undoToken":"` + result.UndoToken + `"}`
	if w := f.call(f.h.UndoCopyProfileSettings, models.Session{AccountID: f.home}, undo); w.Code != http.StatusNotFound {
		t.Fatalf("another household undid the copy: HTTP %d", w.Code)
	}
	if w := f.call(f.h.UndoCopyProfileSettings, copyMaster, undo); w.Code != http.StatusOK {
		t.Fatalf("undo: HTTP %d: %s", w.Code, w.Body)
	}
	if got, _ := f.settings.Get(f.other.ID); got.Playback.PreferredAudioLanguage != "eng" || len(got.LiveTV.FavoriteChannels) != 0 {
		t.Fatalf("undo left %+v", got)
	}
	if w := f.call(f.h.UndoCopyProfileSettings, copyMaster, undo); w.Code != http.StatusConflict {
		t.Fatalf("second undo: HTTP %d", w.Code)
	}
}

func TestMergeCopiedSettingsDropsShelfReferences(t *testing.T) {
	custom := models.ShelfConfig{ID: "mine", ListURL: customListShelfURLPrefix + "list-1"}
	server := models.ShelfConfig{ID: "server-trakt", TraktAccountID: "shared"}
	view := []models.ShelfConfig{custom, server}
	from := models.UserSettings{}
	from.HomeShelves.Shelves = []models.ShelfConfig{custom, server, {ID: "hub", CollectionItems: []models.CollectionHubLink{{SourceShelfID: "mine"}, {SourceShelfID: "server-trakt"}}}}
	from.HomeShelves.TVTopShelfMode, from.HomeShelves.TVTopShelfSourceID = "shelf", "mine"
	from.HomeShelves.Views = map[string]config.HomeViewSettings{"movies": {Mode: "custom", Shelves: &view}}
	from.Display.SimpleModeHomeShelves = models.StringSlicePtr([]string{"mine", "hub"})

	got := mergeCopiedSettings(from, models.UserSettings{}, settingsCopyRules{
		Sections: settingsSections{settingsSectionHome: true}, ServerShelves: map[string]bool{"server-trakt": true},
	})
	home := got.HomeShelves
	if len(home.Shelves) != 2 || len(home.Shelves[1].CollectionItems) != 1 || len(*home.Views["movies"].Shelves) != 1 {
		t.Fatalf("shelves = %+v", home)
	}
	if home.TVTopShelfMode != "" || home.TVTopShelfSourceID != "" || len(*got.Display.SimpleModeHomeShelves) != 1 {
		t.Fatalf("dropped shelf is still referenced: %+v", home)
	}
}
