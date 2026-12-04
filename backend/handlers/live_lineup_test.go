package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/livelineup"
)

const lineupTestPlaylist = `#EXTM3U
#EXTINF:-1 tvg-id="n1" group-title="News",News One
https://media.example/n1.ts
#EXTINF:-1 tvg-id="s1" group-title="Sports",Sports One
https://media.example/s1.ts
#EXTINF:-1 tvg-id="a1" group-title="Adult",Adult One
https://media.example/a1.ts
#EXTINF:-1 tvg-id="n2" group-title="News",Alpha News
https://media.example/n2.ts
#EXTINF:-1 tvg-id="s2" group-title="Sports",Sports Two
https://media.example/s2.ts
`

type lineupTestUsers map[string]models.User

func (u lineupTestUsers) Get(id string) (models.User, bool) { p, ok := u[id]; return p, ok }
func (u lineupTestUsers) List() []models.User {
	out := make([]models.User, 0, len(u))
	for _, user := range u {
		out = append(out, user)
	}
	return out
}

type lineupTestAccounts map[string]models.Account

func (a lineupTestAccounts) Get(id string) (models.Account, bool) { v, ok := a[id]; return v, ok }
func (a lineupTestAccounts) List() []models.Account {
	out := make([]models.Account, 0, len(a))
	for _, account := range a {
		out = append(out, account)
	}
	return out
}

// lineupFixture is a server with one playlist source every household has, a
// household with an adult and a kids profile, and a second household.
type lineupFixture struct {
	t       *testing.T
	live    *LiveHandler
	handler *LiveLineupHandler
	manager *config.Manager
}

func newLineupFixture(t *testing.T) *lineupFixture {
	t.Helper()
	return newLineupFixtureWith(t, nil, nil)
}

// lineupTestProfileSettings is the per-profile settings store of a fixture.
type lineupTestProfileSettings map[string]*models.UserSettings

func (s lineupTestProfileSettings) Get(id string) (*models.UserSettings, error) { return s[id], nil }
func (s lineupTestProfileSettings) Update(id string, settings models.UserSettings) error {
	s[id] = &settings
	return nil
}

// newLineupFixtureWith also takes a change to the server's Live TV settings
// and the profiles' own settings.
func newLineupFixtureWith(t *testing.T, configure func(*config.LiveSettings), profileSettings lineupTestProfileSettings) *lineupFixture {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(lineupTestPlaylist))
	}))
	t.Cleanup(provider.Close)
	manager := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	liveSettings := config.LiveSettings{Sources: []config.LivePlaylistSource{
		{ID: "family", Name: "Family", Mode: "m3u", PlaylistURL: provider.URL + "/list.m3u"},
	}}
	if configure != nil {
		configure(&liveSettings)
	}
	if err := manager.Save(config.Settings{Live: liveSettings}); err != nil {
		t.Fatal(err)
	}
	users := lineupTestUsers{
		"adult": {ID: "adult", AccountID: "household", Name: "Grown-up"},
		"teen":  {ID: "teen", AccountID: "household", Name: "Teen"},
		"kid":   {ID: "kid", AccountID: "household", Name: "Kid", IsKidsProfile: true},
		"bernd": {ID: "bernd", AccountID: "other", Name: "Bernd"},
	}
	accounts := lineupTestAccounts{
		"master":    {ID: "master", Username: "admin", IsMaster: true},
		"household": {ID: "household", Username: "household"},
		"other":     {ID: "other", Username: "other"},
	}
	var profileProvider LiveUserSettingsProvider
	if profileSettings != nil {
		profileProvider = profileSettings
	}
	live := NewLiveHandler(provider.Client(), false, "", 24, 0, 0, false, manager, profileProvider)
	live.SetUsersService(users)
	lineups := livelineup.NewService(nil)
	live.SetLineups(lineups)
	return &lineupFixture{t: t, live: live, manager: manager,
		handler: &LiveLineupHandler{Live: live, Lineups: lineups, Config: manager, Users: users, Accounts: accounts}}
}

// call runs one editor request as accountID ("master" is the administrator).
func (f *lineupFixture) call(accountID, method, target string, body any, handle http.HandlerFunc) *httptest.ResponseRecorder {
	f.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	r := httptest.NewRequest(method, target, reader)
	ctx := context.WithValue(r.Context(), auth.ContextKeyAccountID, accountID)
	ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, accountID == "master")
	w := httptest.NewRecorder()
	handle(w, r.WithContext(ctx))
	return w
}

func (f *lineupFixture) get(accountID, query string) lineupPayload {
	f.t.Helper()
	w := f.call(accountID, http.MethodGet, "/account/api/live-lineup?"+query, nil, f.handler.Get)
	if w.Code != http.StatusOK {
		f.t.Fatalf("GET %s as %s: %d %s", query, accountID, w.Code, w.Body.String())
	}
	var payload lineupPayload
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		f.t.Fatal(err)
	}
	return payload
}

func (f *lineupFixture) put(accountID, scopeType, scopeID, lineup string) {
	f.t.Helper()
	body := map[string]any{"scope": map[string]string{"type": scopeType, "id": scopeID}, "lineup": json.RawMessage(lineup)}
	if w := f.call(accountID, http.MethodPut, "/account/api/live-lineup", body, f.handler.Put); w.Code != http.StatusOK {
		f.t.Fatalf("PUT %s/%s as %s: %d %s", scopeType, scopeID, accountID, w.Code, w.Body.String())
	}
}

// appChannels is what the apps' channel list returns for a profile.
func (f *lineupFixture) appChannels(accountID, profileID string) LiveChannelsResponse {
	f.t.Helper()
	w := f.call(accountID, http.MethodGet, "/api/live/channels?profileId="+profileID, nil, f.live.GetChannels)
	if w.Code != http.StatusOK {
		f.t.Fatalf("channels for %s: %d %s", profileID, w.Code, w.Body.String())
	}
	var response LiveChannelsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		f.t.Fatal(err)
	}
	return response
}

func channelNames(channels []LiveChannel) string {
	names := make([]string, len(channels))
	for i, channel := range channels {
		names[i] = channel.Name
	}
	return strings.Join(names, ",")
}

// channelID returns the provider-local ID the editor uses for a channel.
func (f *lineupFixture) channelID(category, name string) string {
	f.t.Helper()
	w := f.call("master", http.MethodGet, "/admin/api/live-lineup/channels?scope=server&source=family&category="+url.QueryEscape(category), nil, f.handler.Channels)
	var payload lineupChannelsPayload
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || w.Code != http.StatusOK {
		f.t.Fatalf("channels of %s: %d %s", category, w.Code, w.Body.String())
	}
	for _, channel := range payload.Channels {
		if channel.Name == name {
			return channel.ID
		}
	}
	f.t.Fatalf("channel %q not in %q: %s", name, category, w.Body.String())
	return ""
}

func TestLiveLineupScopeAuthorization(t *testing.T) {
	f := newLineupFixture(t)
	cases := []struct {
		account, query string
		want           int
	}{
		{"master", "", http.StatusOK},
		{"master", "scope=account&id=household", http.StatusOK},
		{"master", "scope=profile&id=bernd", http.StatusOK},
		{"master", "scope=account&id=nobody", http.StatusNotFound},
		{"master", "scope=profile&id=kid", http.StatusBadRequest},
		{"master", "scope=galaxy", http.StatusBadRequest},
		{"household", "", http.StatusOK},
		{"household", "scope=profile&id=adult", http.StatusOK},
		{"household", "scope=server", http.StatusForbidden},
		{"household", "scope=account&id=other", http.StatusNotFound},
		{"household", "scope=profile&id=bernd", http.StatusNotFound},
		{"household", "scope=profile&id=kid", http.StatusBadRequest},
	}
	for _, tc := range cases {
		for name, handle := range map[string]http.HandlerFunc{"get": f.handler.Get, "reset": f.handler.Reset} {
			method := http.MethodGet
			if name == "reset" {
				method = http.MethodDelete
			}
			if w := f.call(tc.account, method, "/account/api/live-lineup?"+tc.query, nil, handle); w.Code != tc.want {
				t.Errorf("%s %q as %s: %d, want %d (%s)", name, tc.query, tc.account, w.Code, tc.want, w.Body.String())
			}
		}
	}
	// A save names its scope in the body; the same checks apply.
	body := map[string]any{"scope": map[string]string{"type": "account", "id": "other"}, "lineup": map[string]any{}}
	if w := f.call("household", http.MethodPut, "/account/api/live-lineup", body, f.handler.Put); w.Code != http.StatusNotFound {
		t.Errorf("household saved another household's lineup: %d", w.Code)
	}
	body["scope"] = map[string]string{"type": "server"}
	if w := f.call("household", http.MethodPut, "/account/api/live-lineup", body, f.handler.Put); w.Code != http.StatusForbidden {
		t.Errorf("household saved the server lineup: %d", w.Code)
	}

	if got := f.get("master", ""); got.Scope.Type != livelineup.ScopeServer || !got.IsMaster || len(got.Accounts) != 3 {
		t.Errorf("administrator default: %+v", got.Scope)
	}
	got := f.get("household", "")
	if got.Scope.Type != livelineup.ScopeAccount || got.Scope.ID != "household" || got.IsMaster {
		t.Errorf("household default scope: %+v", got.Scope)
	}
	if len(got.Accounts) != 1 || got.Accounts[0].ID != "household" || len(got.Accounts[0].Profiles) != 3 {
		t.Errorf("household sees other households: %+v", got.Accounts)
	}
	if got.Sources[0].Access != nil {
		t.Error("household was told who else has the source")
	}
}

func TestLiveLineupAppliesToAppsByLevel(t *testing.T) {
	f := newLineupFixture(t)
	if got := f.appChannels("household", "adult"); channelNames(got.Channels) != "News One,Sports One,Adult One,Alpha News,Sports Two" {
		t.Fatalf("without a lineup the provider's list changed: %s", channelNames(got.Channels))
	}

	n1 := f.channelID("News", "News One")
	// Server: Sports first, News renamed and sorted by name, one channel renamed.
	f.put("master", "server", "", `{"categoryOrder":[{"source":"family","name":"Sports"}],
		"sources":{"family":{"categories":{"News":{"name":"World News","sort":"name","channels":{"`+n1+`":{"name":"Zulu News"}}}}}}}`)
	// Household: hides Adult. Profile teen: hides Sports, shows Adult again.
	f.put("household", "account", "household", `{"sources":{"family":{"categories":{"Adult":{"enabled":false}}}}}`)
	f.put("household", "profile", "teen", `{"sources":{"family":{"categories":{"Sports":{"enabled":false},"Adult":{"enabled":true}}}}}`)

	adult := f.appChannels("household", "adult")
	if got := channelNames(adult.Channels); got != "Sports One,Sports Two,Alpha News,Zulu News" {
		t.Errorf("household profile: %s", got)
	}
	if got := strings.Join(adult.AvailableCategories, ","); got != "Sports,World News" {
		t.Errorf("household categories: %s", got)
	}
	for _, channel := range adult.Channels {
		if channel.Group == "News" {
			t.Errorf("%s kept the provider's category name", channel.Name)
		}
	}
	// Categories the order does not list keep the provider's interleaving.
	if got := channelNames(f.appChannels("household", "teen").Channels); got != "Alpha News,Adult One,Zulu News" {
		t.Errorf("profile override: %s", got)
	}
	if got := channelNames(f.appChannels("other", "bernd").Channels); got != "Sports One,Sports Two,Alpha News,Adult One,Zulu News" {
		t.Errorf("other household got more than the server lineup: %s", got)
	}

	// Removing a level's override returns it to its parent.
	if w := f.call("household", http.MethodDelete, "/account/api/live-lineup?scope=profile&id=teen", nil, f.handler.Reset); w.Code != http.StatusOK {
		t.Fatalf("reset profile: %d %s", w.Code, w.Body.String())
	}
	if got := channelNames(f.appChannels("household", "teen").Channels); got != "Sports One,Sports Two,Alpha News,Zulu News" {
		t.Errorf("profile after reset: %s", got)
	}
}

func TestLiveLineupBlocksAreInvisibleAndBinding(t *testing.T) {
	f := newLineupFixture(t)
	s2 := f.channelID("Sports", "Sports Two")
	f.put("master", "server", "", `{"sources":{"family":{"categories":{"Adult":{"access":"block","name":"After dark"}}}}}`)
	f.put("master", "account", "household", `{"sources":{"family":{"categories":{"Sports":{"channels":{"`+s2+`":{"access":"block"}}}}}}}`)

	// What the household is shown never mentions what it may not use.
	w := f.call("household", http.MethodGet, "/account/api/live-lineup", nil, f.handler.Get)
	for _, leak := range []string{"Adult", "After dark", "access", "block", s2} {
		if strings.Contains(w.Body.String(), leak) {
			t.Errorf("household payload mentions %q: %s", leak, w.Body.String())
		}
	}
	view := f.get("household", "")
	if view.Sources[0].Channels != 3 || len(view.Sources[0].Categories) != 2 {
		t.Errorf("household counts include blocked items: %+v", view.Sources[0])
	}
	if view.Accounts[0].Customised {
		t.Error("household was told the administrator stored rules for it")
	}
	for _, query := range []string{"scope=account&id=household&source=family&category=Sports", "q=o", "scope=profile&id=adult&source=family&category=Adult"} {
		w := f.call("household", http.MethodGet, "/account/api/live-lineup/channels?"+query, nil, f.handler.Channels)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Adult") || strings.Contains(w.Body.String(), "Sports Two") {
			t.Errorf("household channel list %q: %d %s", query, w.Code, w.Body.String())
		}
	}

	// A household save cannot lift a block, and does not erase the ones it
	// could not see.
	f.put("household", "account", "household", `{"sources":{"family":{"defaultAccess":"allow","newCategories":true,"categories":{
		"Adult":{"access":"allow","enabled":true},
		"Sports":{"name":"Games","channels":{"`+s2+`":{"access":"allow","enabled":true}}}}}}}`)
	f.put("household", "profile", "adult", `{"sources":{"family":{"categories":{"Adult":{"access":"allow","enabled":true}}}}}`)
	adult := f.appChannels("household", "adult")
	if got := channelNames(adult.Channels); got != "News One,Sports One,Alpha News" {
		t.Errorf("household lifted a block: %s", got)
	}
	if adult.Channels[1].Group != "Games" {
		t.Errorf("household's own rename was lost: %+v", adult.Channels[1])
	}
	stored := f.get("master", "scope=account&id=household").Own
	if stored.Sources["family"].Categories["Sports"].Channels[s2].Access != livelineup.AccessBlock || stored.Sources["family"].DefaultAccess != "" {
		t.Errorf("household save changed the access rules: %+v", stored.Sources["family"])
	}

	// A household reset keeps the administrator's block; so does the
	// administrator's own "keep blocks" reset. A full reset removes it.
	for _, account := range []string{"household", "master"} {
		target := "/account/api/live-lineup?scope=account&id=household"
		if account == "master" {
			target += "&keepAccess=1"
		}
		if w := f.call(account, http.MethodDelete, target, nil, f.handler.Reset); w.Code != http.StatusOK {
			t.Fatalf("reset as %s: %d %s", account, w.Code, w.Body.String())
		}
		adult = f.appChannels("household", "adult")
		if got := channelNames(adult.Channels); got != "News One,Sports One,Alpha News" || adult.Channels[1].Group != "Sports" {
			t.Errorf("after %s reset: %s (%s)", account, got, adult.Channels[1].Group)
		}
	}
	if w := f.call("master", http.MethodDelete, "/admin/api/live-lineup?scope=account&id=household", nil, f.handler.Reset); w.Code != http.StatusOK {
		t.Fatalf("full reset: %d", w.Code)
	}
	if got := channelNames(f.appChannels("household", "adult").Channels); got != "News One,Sports One,Alpha News,Sports Two" {
		t.Errorf("after full reset: %s", got)
	}
	// The other household only ever had the server's block.
	if got := channelNames(f.appChannels("other", "bernd").Channels); got != "News One,Sports One,Alpha News,Sports Two" {
		t.Errorf("other household: %s", got)
	}
}

// A hidden channel is a preference: it stays usable (guide, recordings, a
// saved favourite). A blocked one is not.
func TestLiveLineupHiddenStaysUsableBlockedDoesNot(t *testing.T) {
	f := newLineupFixture(t)
	f.put("master", "server", "", `{"sources":{"family":{"categories":{"Adult":{"access":"block"}}}}}`)
	f.put("household", "account", "household", `{"sources":{"family":{"categories":{"Sports":{"enabled":false}}}}}`)

	request := func(ctx context.Context) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/live/channels?profileId=adult", nil)
		return r.WithContext(context.WithValue(ctx, auth.ContextKeyAccountID, "household"))
	}
	shown, err := f.live.FetchFilteredChannelsForRequest(request(context.Background()))
	if err != nil || channelNames(shown) != "News One,Alpha News" {
		t.Errorf("shown: %s (%v)", channelNames(shown), err)
	}
	usable, err := f.live.FetchFilteredChannelsForRequest(request(withLiveLineupAccessOnly(context.Background())))
	if err != nil || channelNames(usable) != "News One,Sports One,Alpha News,Sports Two" {
		t.Errorf("usable: %s (%v)", channelNames(usable), err)
	}
	if restricted, err := f.live.lineupBlocksChannels(context.Background()); err != nil || !restricted {
		t.Errorf("a blocking lineup did not turn on channel permission checks: %v %v", restricted, err)
	}
}

func TestLiveLineupSourceAccess(t *testing.T) {
	f := newLineupFixture(t)
	set := func(body map[string]any) {
		t.Helper()
		if w := f.call("master", http.MethodPut, "/admin/api/live-lineup/source-access", body, f.handler.SourceAccess); w.Code != http.StatusOK {
			t.Fatalf("source access: %d %s", w.Code, w.Body.String())
		}
	}
	set(map[string]any{"source": "family", "accounts": []string{"other", "nobody", "other"}})
	settings, err := f.manager.Load()
	if err != nil {
		t.Fatal(err)
	}
	if assigned := settings.Live.Sources[0].AllowedAccounts; assigned == nil || strings.Join(*assigned, ",") != "other" {
		t.Fatalf("assignment: %v", assigned)
	}
	if w := f.call("household", http.MethodGet, "/api/live/channels?profileId=adult", nil, f.live.GetChannels); w.Code != http.StatusConflict {
		t.Errorf("household kept a source it lost: %d %s", w.Code, w.Body.String())
	}
	// The household's editor has nothing left; the administrator still sees
	// the source there, marked as not given.
	if got := f.get("household", ""); len(got.Sources) != 0 {
		t.Errorf("household editor lists a source it lost: %+v", got.Sources)
	}
	admin := f.get("master", "scope=account&id=household")
	if len(admin.Sources) != 1 || admin.Sources[0].Granted || len(admin.Sources[0].Categories) != 0 {
		t.Errorf("administrator view of a source not given: %+v", admin.Sources)
	}
	set(map[string]any{"source": "family", "everyone": true})
	if settings, _ = f.manager.Load(); settings.Live.Sources[0].AllowedAccounts != nil {
		t.Errorf("everyone left an assignment: %v", settings.Live.Sources[0].AllowedAccounts)
	}
	if w := f.call("master", http.MethodPut, "/admin/api/live-lineup/source-access", map[string]any{"source": "missing"}, f.handler.SourceAccess); w.Code != http.StatusNotFound {
		t.Errorf("unknown source: %d", w.Code)
	}
}

func TestLiveLineupRejectsInvalidDocuments(t *testing.T) {
	f := newLineupFixture(t)
	for _, lineup := range []string{
		`{"sources":{"family":{"categories":{"News":{"sort":"sideways"}}}}}`,
		`{"sources":{"family":{"defaultAccess":"maybe"}}}`,
		`{"sources":{"family":{"categories":{"News":{"name":"` + strings.Repeat("x", livelineup.MaxNameLength+1) + `"}}}}}`,
	} {
		body := map[string]any{"scope": map[string]string{"type": "server"}, "lineup": json.RawMessage(lineup)}
		if w := f.call("master", http.MethodPut, "/admin/api/live-lineup", body, f.handler.Put); w.Code != http.StatusBadRequest {
			t.Errorf("accepted %s: %d %s", lineup[:60], w.Code, w.Body.String())
		}
	}
}

// The retired "Enabled Categories" filter becomes lineup rules: nobody's
// channel list changes, and the filter leaves settings.
func TestLiveLineupMigratesImportFilters(t *testing.T) {
	profileSettings := lineupTestProfileSettings{
		// Replaces the server's list for this profile, as the filter did.
		"teen": {LiveTV: models.LiveTVSettings{FavoriteChannels: []string{"n1"}, Filtering: &models.LiveTVFilterOverrides{EnabledCategories: []string{"Sports", "Adult"}}}},
		"kid":  {LiveTV: models.LiveTVSettings{Filtering: &models.LiveTVFilterOverrides{EnabledCategories: []string{"News"}}}},
	}
	f := newLineupFixtureWith(t, func(live *config.LiveSettings) {
		live.Filtering.EnabledCategories = []string{"News", "Sports", "Gone"}
		live.Filtering.MaxChannels = 4
	}, profileSettings)
	seen := func() map[string]string {
		return map[string]string{
			"adult": channelNames(f.appChannels("household", "adult").Channels),
			"teen":  channelNames(f.appChannels("household", "teen").Channels),
			"bernd": channelNames(f.appChannels("other", "bernd").Channels),
		}
	}
	before := seen()
	if before["adult"] != "News One,Sports One,Alpha News,Sports Two" || before["teen"] != "Sports One,Adult One,Sports Two" {
		t.Fatalf("fixture filters: %v", before)
	}

	for run := 1; run <= 2; run++ {
		if err := f.handler.MigrateImportFilters(context.Background(), profileSettings); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if after := seen(); after["adult"] != before["adult"] || after["teen"] != before["teen"] || after["bernd"] != before["bernd"] {
			t.Fatalf("run %d changed what profiles see: %v, was %v", run, after, before)
		}
	}
	settings, err := f.manager.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.Live.Filtering.EnabledCategories) != 0 || settings.Live.Filtering.MaxChannels != 4 {
		t.Errorf("server filter after the move: %+v", settings.Live.Filtering)
	}
	for id, stored := range profileSettings {
		if liveTVSettingsHaveCategoryFilter(stored.LiveTV) {
			t.Errorf("profile %s kept its filter: %+v", id, stored.LiveTV.Filtering)
		}
	}
	if got := profileSettings["teen"].LiveTV.FavoriteChannels; len(got) != 1 {
		t.Errorf("the move lost other profile settings: %v", got)
	}

	// The administrator now sees every category, with the ones the filter
	// left out blocked; the household is shown and can change only its own.
	admin := f.get("master", "")
	if len(admin.Sources[0].Categories) != 3 || admin.Sources[0].ImportFilter != 0 {
		t.Errorf("administrator catalogue: %+v", admin.Sources[0])
	}
	family := admin.Own.Sources["family"]
	if family.DefaultAccess != livelineup.AccessBlock || family.Categories["News"].Access != livelineup.AccessAllow || family.Categories["Adult"] != nil {
		t.Errorf("server lineup: %+v", family)
	}
	household := f.get("household", "")
	if names := household.Sources[0].Categories; len(names) != 3 {
		// Adult is allowed for this household (the teen's own filter named
		// it) and hidden for its other profiles.
		t.Errorf("household catalogue: %+v", names)
	}
	if other := f.get("other", ""); len(other.Sources[0].Categories) != 2 {
		t.Errorf("other household catalogue: %+v", other.Sources[0].Categories)
	}
	// Hidden for the household, so one click away for it; never for others.
	f.put("household", "account", "household", `{"sources":{"family":{"categories":{"Adult":{"enabled":true}}}}}`)
	if got := channelNames(f.appChannels("household", "adult").Channels); got != "News One,Sports One,Adult One,Alpha News" {
		t.Errorf("household after showing an allowed category: %s", got)
	}
	f.put("other", "account", "other", `{"sources":{"family":{"newCategories":true,"categories":{"Adult":{"enabled":true}}}}}`)
	if got := channelNames(f.appChannels("other", "bernd").Channels); got != before["bernd"] {
		t.Errorf("other household reached a category the filter never imported: %s", got)
	}
}

// Only the filters of sources in use are moved. A source that is switched off
// keeps its list, and nobody's channel limit changes.
func TestLiveLineupMigrationLeavesUnusedSourceFilters(t *testing.T) {
	off := false
	f := newLineupFixtureWith(t, func(live *config.LiveSettings) {
		live.Filtering = config.LiveTVFilterSettings{EnabledCategories: []string{"Sports"}, MaxChannels: 1}
		live.Sources[0].Filtering.EnabledCategories = []string{"News"}
		live.Sources = append(live.Sources,
			config.LivePlaylistSource{ID: "shared", Name: "Shared", Mode: "m3u", PlaylistURL: live.Sources[0].PlaylistURL},
			config.LivePlaylistSource{ID: "parked", Name: "Parked", Mode: "m3u", PlaylistURL: live.Sources[0].PlaylistURL, Enabled: &off,
				Filtering: config.LiveTVFilterSettings{EnabledCategories: []string{"Adult"}}},
		)
	}, nil)
	before := channelNames(f.appChannels("household", "adult").Channels)
	if before != "News One,Alpha News,Sports One" { // family: News; shared: the shared list and limit
		t.Fatalf("fixture filters: %s", before)
	}
	if err := f.handler.MigrateImportFilters(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if after := channelNames(f.appChannels("household", "adult").Channels); after != before {
		t.Fatalf("the move changed the channel list: %s, was %s", after, before)
	}
	settings, err := f.manager.Load()
	if err != nil {
		t.Fatal(err)
	}
	family, shared, parked := settings.Live.Sources[0].Filtering, settings.Live.Sources[1].Filtering, settings.Live.Sources[2].Filtering
	if len(family.EnabledCategories) != 0 || family.MaxChannels != 0 {
		t.Errorf("family: %+v", family)
	}
	if len(shared.EnabledCategories) != 0 || shared.MaxChannels != 1 {
		t.Errorf("shared kept neither its list nor its limit right: %+v", shared)
	}
	if len(parked.EnabledCategories) != 1 {
		t.Errorf("a switched-off source lost its filter: %+v", parked)
	}
	if len(settings.Live.Filtering.EnabledCategories) != 0 {
		t.Errorf("shared list still set: %+v", settings.Live.Filtering)
	}
	own := f.get("master", "").Own
	if own.Sources["parked"] != nil || own.Sources["family"].DefaultAccess != livelineup.AccessBlock || own.Sources["shared"].Categories["Sports"].Access != livelineup.AccessAllow {
		t.Errorf("server lineup: %+v", own.Sources)
	}
}
