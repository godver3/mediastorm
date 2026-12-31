package plexbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

const (
	channelGUID = "c0000000000000000000000000000001"
	filmGUID    = "f0000000000000000000000000000001"
)

// testCore stands in for the Jellyfin bridge.
type testCore struct {
	mu      sync.Mutex
	routes  map[string]http.HandlerFunc
	calls   []string
	callers []jellyfinbridge.Caller
	seasons map[string][2]int // show -> all, besides specials
}

func (c *testCore) ServeAs(w http.ResponseWriter, r *http.Request, caller jellyfinbridge.Caller) {
	key := r.Method + " " + r.URL.Path
	c.mu.Lock()
	c.calls = append(c.calls, key)
	c.callers = append(c.callers, caller)
	h := c.routes[key]
	c.mu.Unlock()
	if h == nil {
		http.NotFound(w, r)
		return
	}
	h(w, r)
}

func (c *testCore) handle(route string, h http.HandlerFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.routes[route] = h
}

func (c *testCore) Seasons(_ context.Context, _ jellyfinbridge.Caller, id string) (all, numbered int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.seasons[id]
	return n[0], n[1], ok
}

func (c *testCore) answer(route string, v any) {
	c.handle(route, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(v) })
}

func (c *testCore) asked(route string) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, call := range c.calls {
		if call == route {
			n++
		}
	}
	return n
}

// The accounts a1 (profiles p1 and p2) and a2 (p3). A profile's token is
// "plex-" and its ID.
type testUsers struct{}

func (testUsers) ListAll() []models.User {
	return []models.User{{ID: "p1", Name: "One", AccountID: "a1"}, {ID: "p2", Name: "Two", AccountID: "a1"}, {ID: "p3", Name: "Three", AccountID: "a2"}}
}

func (u testUsers) Get(id string) (models.User, bool) {
	for _, p := range u.ListAll() {
		if p.ID == id {
			return p, true
		}
	}
	return models.User{}, false
}

func (u testUsers) BelongsToAccount(profile, account string) bool {
	p, ok := u.Get(profile)
	return ok && p.AccountID == account
}

type testSessions struct{}

func (testSessions) ValidateScoped(token, scope string) (models.Session, error) {
	if scope != models.SessionScopePlex {
		return models.Session{}, errors.New("wrong scope")
	}
	if token == "foreign" { // a session of a1 for a profile that is not its own
		return models.Session{Token: token, AccountID: "a1", ScopeResource: "p3"}, nil
	}
	id, ok := strings.CutPrefix(token, "plex-")
	p, found := testUsers{}.Get(id)
	if !ok || !found {
		return models.Session{}, errors.New("unknown")
	}
	return models.Session{Token: token, AccountID: p.AccountID, ScopeResource: id}, nil
}

type testServer struct {
	*Server
	t         *testing.T
	core      *testCore
	profile   string
	anonymous bool
}

// New builds a main server on its own.
func New(deps Deps, cfg config.PlexBridgeSettings, machineID string) *Server {
	dir := bridgeDir(deps.CacheDir)
	return newServer(deps, cfg, machineID, dir, newCommon(dir), nil)
}

func newTestServer(t *testing.T) *testServer {
	core := &testCore{routes: map[string]http.HandlerFunc{}}
	s := New(Deps{CacheDir: t.TempDir(), Core: core, Sessions: testSessions{}, Users: testUsers{}}, config.PlexBridgeSettings{}, strings.Repeat("a", 40))
	t.Cleanup(func() { s.ids.close() })
	core.answer("GET /userviews", dto.QueryResult[dto.BaseItemDto]{})
	return &testServer{Server: s, t: t, core: core, profile: "p1"}
}

func (s *testServer) get(method, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if !s.anonymous {
		r.Header.Set("X-Plex-Token", "plex-"+s.profile)
		r.Header.Set("X-Plex-Client-Identifier", "device-"+s.profile)
	}
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// answer is a parsed JSON answer.
type answer struct{ attrs map[string]any }

func (a *answer) str(name string) string {
	if v, ok := a.attrs[name]; ok {
		return fmt.Sprint(v)
	}
	return ""
}

func (a *answer) list(name string) (out []*answer) {
	switch v := a.attrs[name].(type) {
	case map[string]any:
		return []*answer{{v}}
	case []any:
		for _, x := range v {
			if m, ok := x.(map[string]any); ok {
				out = append(out, &answer{m})
			}
		}
	}
	return out
}

func (a *answer) child(name string) *answer {
	if l := a.list(name); len(l) > 0 {
		return l[0]
	}
	return nil
}

func (s *testServer) tree(method, path string) *answer {
	s.t.Helper()
	w := s.get(method, path)
	if w.Code != http.StatusOK {
		s.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	dec := json.NewDecoder(w.Body)
	dec.UseNumber()
	var body map[string]map[string]any
	if err := dec.Decode(&body); err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	return &answer{body["MediaContainer"]}
}

func TestWhatThePhoneAppAsksAfterSigningInAndPlaying(t *testing.T) {
	s := newTestServer(t)
	const film, episode, other = "f0000000000000000000000000000001", "e0000000000000000000000000000001", "f0000000000000000000000000000002"
	s.core.answer("GET /items/"+film, dto.BaseItemDto{ID: film, Name: "Film", Type: dto.KindMovie})
	s.core.answer("GET /items/"+episode, dto.BaseItemDto{ID: episode, Name: "Pilot", Type: dto.KindEpisode})
	s.core.answer("GET /items/"+film+"/similar", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{{ID: other, Name: "Other", Type: dto.KindMovie}}})
	if w := s.get("PUT", "/updater/check?download=0"); w.Code != http.StatusOK {
		t.Errorf("update check: %d", w.Code)
	}
	// After a film: related films, as the real server; after an episode:
	// nothing.
	a := s.tree("GET", "/hubs/metadata/"+text(s.ids.num(film))+"/postplay")
	hubs := a.list("Hub")
	if len(hubs) != 1 || hubs[0].str("hubIdentifier") != "movie.similar" || len(hubs[0].list("Metadata")) != 1 {
		t.Errorf("after a film: %v", a.attrs)
	}
	if a := s.tree("GET", "/hubs/metadata/"+text(s.ids.num(episode))+"/postplay"); len(a.list("Hub")) != 0 || a.str("size") != "0" {
		t.Errorf("after an episode without a show: %v", a.attrs)
	}

	// Of a show nobody started nothing comes next; once one episode is
	// half-watched, it comes after every other one.
	const show, first, second = "s0000000000000000000000000000001", "e0000000000000000000000000000002", "e0000000000000000000000000000003"
	one, two := 1, 2
	eps := []dto.BaseItemDto{
		{ID: first, Name: "One", Type: dto.KindEpisode, SeriesID: show, ParentIndexNumber: &one, IndexNumber: &one},
		{ID: second, Name: "Two", Type: dto.KindEpisode, SeriesID: show, ParentIndexNumber: &one, IndexNumber: &two},
	}
	for _, ep := range eps {
		s.core.answer("GET /items/"+ep.ID, ep)
	}
	s.core.answer("GET /shows/"+show+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: eps})
	after := func(id string) []*answer {
		return s.tree("GET", "/hubs/metadata/"+text(s.ids.num(id))+"/postplay").list("Hub")
	}
	if h := after(second); len(h) != 0 {
		t.Errorf("after an episode of a show nobody started: %d hubs", len(h))
	}
	eps[0].UserData = &dto.UserItemData{PlaybackPositionTicks: 600_000_000}
	s.core.answer("GET /shows/"+show+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: eps})
	h := after(second)
	if len(h) != 1 || h[0].str("hubIdentifier") != "tv.upnext" || h[0].str("upNext") != "true" || h[0].str("key") != "" ||
		len(h[0].list("Metadata")) != 1 || h[0].list("Metadata")[0].str("title") != "One" {
		t.Errorf("after the second episode: %v", h)
	}
	if h := after(first); len(h) != 0 {
		t.Errorf("the half-watched episode is offered after itself: %v", h)
	}
}

func TestWhoMaySignIn(t *testing.T) {
	s := newTestServer(t)
	ask := func(change func(*http.Request)) int {
		r := httptest.NewRequest("GET", "/library/sections", nil)
		r.RemoteAddr, r.Host = "192.168.1.20:5000", "192.168.1.5:32400"
		change(r)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}
	token := func(v string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("X-Plex-Token", v) }
	}
	if got := ask(token("plex-p1")); got != 200 {
		t.Errorf("a valid token: %d", got)
	}
	for name, change := range map[string]func(*http.Request){
		"no token": func(*http.Request) {}, "an unknown token": token("x"), "a token for another account's profile": token("foreign"),
	} {
		if got := ask(change); got != 401 {
			t.Errorf("%s: %d", name, got)
		}
	}

	// A profile may be open to the local network.
	s.cfg = config.PlexBridgeSettings{LocalProfileID: "p1", LocalNetworks: []string{"192.168.1.0/24"}}
	if got := ask(func(*http.Request) {}); got != 200 {
		t.Errorf("the local network: %d", got)
	}
	for name, change := range map[string]func(*http.Request){
		"another network":           func(r *http.Request) { r.RemoteAddr = "10.0.0.1:5000" },
		"through a proxy":           func(r *http.Request) { r.Header.Set("X-Forwarded-For", "192.168.1.5") },
		"a proxy that names itself": func(r *http.Request) { r.Header.Set("Via", "1.1 proxy") },
		"a proxy that names a host": func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "plex.example.org") },
		"a proxy with HTTP/1.0":     func(r *http.Request) { r.Proto, r.ProtoMinor = "HTTP/1.0", 0 },
		"a wrong token from inside": token("x"),
	} {
		if got := ask(change); got != 401 {
			t.Errorf("%s: %d", name, got)
		}
	}
	// Nobody could enter a PIN.
	s.deps.Locked = func(profile string) bool { return profile == "p1" }
	if got := ask(func(*http.Request) {}); got != 401 {
		t.Errorf("a profile with a PIN: %d", got)
	}
	if got := ask(token("plex-p1")); got != 200 {
		t.Errorf("signed in to a profile with a PIN: %d", got)
	}
	// Who the server is everyone may know: apps ask before they sign in.
	s.cfg = config.PlexBridgeSettings{}
	s.anonymous = true
	if got := s.get("GET", "/identity").Code; got != 200 {
		t.Errorf("/identity: %d", got)
	}
}

func TestNumbersStayTheSame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ids.json")
	ids := newIDTable(path)
	film, guide := ids.num("film"), ids.brief("programme")
	if film <= 0 || ids.num("film") != film || ids.num("other") == film || ids.num("") != 0 {
		t.Fatal("numbers are not stable")
	}
	if key, ok := ids.key(guide); !ok || key != "programme" {
		t.Fatal("a brief number is not known")
	}
	ids.close()

	again := newIDTable(path)
	defer again.close()
	if key, ok := again.key(film); !ok || key != "film" {
		t.Fatal("a number is lost after a restart")
	}
	if _, ok := again.key(guide); ok {
		t.Fatal("a brief number was stored")
	}
	if again.brief("programme") != guide {
		t.Fatal("a brief number changed")
	}
	if again.num("programme") != guide {
		t.Fatal("a brief number changed as it was to last")
	}
	again.close()
	last := newIDTable(path)
	defer last.close()
	if key, ok := last.key(guide); !ok || key != "programme" {
		t.Fatal("a number that was to last after all is lost")
	}
}

func TestClashingNumbersDiffer(t *testing.T) {
	ids := newIDTable("")
	defer ids.close()
	n := ids.num("a")
	ids.mu.Lock() // another key that had the same hash
	delete(ids.byKey, "a")
	ids.byNum[n], ids.byKey["b"] = "b", n
	ids.mu.Unlock()
	if m := ids.num("a"); m == n {
		t.Fatal("two keys share a number")
	}
}

func TestChoicesAreKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "choices.json")
	st := newStore(path)
	audio := 2
	st.change(func(d *storeData) { d.Tracks["p1|f#v"] = choice{Audio: &audio} })
	st.rate("p1", "f", 8)
	list := st.createList(userList{Profile: "p1", Title: "Evening"}, []string{"a", "b", "a"})

	st = newStore(path)
	if c := st.tracks("p1", "f#v"); c.Audio == nil || *c.Audio != 2 || c.Subtitle != nil {
		t.Fatalf("tracks: %+v", c)
	}
	if st.rating("p1", "f") != 8 || st.rating("p2", "f") != 0 {
		t.Fatal("ratings belong to a profile")
	}
	if l := st.lists("p1", false); len(l) != 1 || len(l[0].Items) != 3 {
		t.Fatalf("lists: %+v", l)
	}
	if _, ok := st.list("p2", list.ID, nil); ok || len(st.lists("p1", true)) != 0 {
		t.Fatal("a list shows up elsewhere")
	}
	st.deleteList("p2", list.ID)
	if len(st.lists("p1", false)) != 1 {
		t.Fatal("another profile deleted the list")
	}
}

func TestHiddenTitlesComeBack(t *testing.T) {
	st := newStore("")
	at := time.Now()
	it := dto.BaseItemDto{ID: "f", UserData: &dto.UserItemData{LastPlayedDate: &at}}
	st.hide("p1", it)
	if !st.hidden("p1", it) || st.hidden("p2", it) {
		t.Fatal("hidden for the wrong profile")
	}
	later := at.Add(time.Hour)
	it.UserData = &dto.UserItemData{LastPlayedDate: &later}
	if st.hidden("p1", it) {
		t.Fatal("played again and still hidden")
	}
}

func TestMove(t *testing.T) {
	items := []listEntry{{1, "a"}, {2, "b"}, {3, "c"}}
	for _, c := range []struct {
		n, after int64
		want     string
	}{{3, 0, "cab"}, {1, 3, "bca"}, {1, 2, "bac"}, {2, 1, "abc"}, {9, 1, "abc"}} {
		got := ""
		for _, e := range move(items, c.n, c.after) {
			got += e.Item
		}
		if got != c.want {
			t.Errorf("move %d after %d: %s, want %s", c.n, c.after, got, c.want)
		}
	}
}

func TestChosenTrackThatIsGone(t *testing.T) {
	two, seven, none := 2, 7, -1
	src := dto.MediaSourceInfo{MediaStreams: []dto.MediaStream{{Type: "Audio", Index: 1}, {Type: "Audio", Index: 2}, {Type: "Subtitle", Index: 3}}}
	choice{Audio: &two, Subtitle: &none}.apply(&src)
	if *src.DefaultAudioStreamIndex != 2 || *src.DefaultSubtitleStreamIndex != -1 {
		t.Fatalf("got %d, %d", *src.DefaultAudioStreamIndex, *src.DefaultSubtitleStreamIndex)
	}
	choice{Audio: &seven, Subtitle: &two}.apply(&src) // 2 is no subtitle
	if *src.DefaultAudioStreamIndex != 2 || *src.DefaultSubtitleStreamIndex != -1 {
		t.Fatal("a track that is not there was chosen")
	}
}

// The next release has its tracks in another order, or others.
func TestAChoiceInAnotherRelease(t *testing.T) {
	sound := func(index int, language, title string) dto.MediaStream {
		return dto.MediaStream{Type: "Audio", Index: index, Codec: "ac3", Language: language, Title: title}
	}
	text := func(index int, language string, forced bool) dto.MediaStream {
		return dto.MediaStream{Type: "Subtitle", Index: index, Codec: "subrip", Language: language, IsForced: forced}
	}
	first := []dto.MediaStream{sound(1, "ger", ""), sound(2, "eng", ""), sound(3, "eng", "Commentary"), text(4, "eng", true), text(5, "eng", false)}
	pick := func(audio, subtitle int) choice {
		return choice{&audio, trackAt(first, "Audio", audio), &subtitle, trackAt(first, "Subtitle", subtitle)}
	}
	show := func(n *int) int {
		if n == nil {
			return 0
		}
		return *n
	}
	for _, c := range []struct {
		what            string
		pick            choice
		streams         []dto.MediaStream
		audio, subtitle int
	}{
		{"the same release", pick(2, 5), first, 2, 5},
		{"another order", pick(2, 5), []dto.MediaStream{sound(1, "eng", ""), sound(2, "rus", ""), text(3, "eng", false), text(5, "rus", false)}, 1, 3},
		{"the language is missing", pick(2, 5), []dto.MediaStream{sound(1, "ger", ""), sound(2, "rus", ""), text(5, "rus", false)}, 0, 0},
		{"another title", pick(1, 4), []dto.MediaStream{sound(1, "eng", ""), sound(2, "ger", "Stereo"), text(3, "eng", false), text(4, "eng", true)}, 2, 4},
		{"no commentary asked for", pick(2, -1), []dto.MediaStream{sound(1, "eng", "Commentary"), sound(2, "eng", "Surround")}, 2, -1},
		{"a commentary asked for", pick(3, -1), []dto.MediaStream{sound(1, "eng", "Surround"), sound(2, "eng", "Commentary by the cast")}, 2, -1},
	} {
		if a, sub := c.pick.on(c.streams); show(a) != c.audio || show(sub) != c.subtitle {
			t.Errorf("%s: %d and %d, want %d and %d", c.what, show(a), show(sub), c.audio, c.subtitle)
		}
	}
}

func TestVersionsWithOneName(t *testing.T) {
	sources := []dto.MediaSourceInfo{{Name: "4K"}, {Name: "4K"}, {Name: "4K"}, {Name: "HD"}}
	keys := map[string]bool{}
	for i := range sources {
		keys[mediaKey("f", sources, i)] = true
	}
	if len(keys) != len(sources) || !keys["f#v:4K"] || !keys["f#v:HD"] {
		t.Fatalf("%v", keys)
	}
}

func TestSettingsThatCannotBeRead(t *testing.T) {
	s := newTestServer(t)
	var broken error
	s.deps.Settings = func() (config.PlexBridgeSettings, error) {
		return config.PlexBridgeSettings{Profiles: map[string]string{"1": "p2"}}, broken
	}
	s.cfg = config.PlexBridgeSettings{Profiles: map[string]string{"1": "p1"}}
	s.settings()
	broken = errors.New("half written")
	if got := s.settings().Profiles["1"]; got != "p2" {
		t.Fatalf("the settings of the start are back: %s", got)
	}
}

func TestBlurColors(t *testing.T) {
	s := newTestServer(t)
	const film = "f0000000000000000000000000000003"
	pic := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for y := range 20 {
		for x := range 40 {
			c := color.RGBA{A: 255}
			switch {
			case x < 20 && y < 10:
				c.R = 240 // red top left
			case y < 10:
				c.G = 240 // green top right
			case x >= 20:
				c.B = 240 // blue bottom right
			}
			pic.Set(x, y, c)
		}
	}
	var body bytes.Buffer
	if err := png.Encode(&body, pic); err != nil {
		t.Fatal(err)
	}
	s.core.handle("GET /items/"+film+"/images/primary", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(body.Bytes())
	})
	path := "/service/ultrablur/colors?url=" + url.QueryEscape("/library/metadata/"+text(s.ids.num(film))+"/thumb/1")
	// A third of each quarter's colour; scaling blurs the edges a little.
	near := func(got, want string) bool {
		var g, w [3]int
		_, e1 := fmt.Sscanf(got, "%02x%02x%02x", &g[0], &g[1], &g[2])
		_, e2 := fmt.Sscanf(want, "%02x%02x%02x", &w[0], &w[1], &w[2])
		for i := range g {
			if g[i] < w[i]-3 || g[i] > w[i]+3 {
				return false
			}
		}
		return e1 == nil && e2 == nil
	}
	c := s.tree("GET", path).child("UltraBlurColors")
	if c == nil || !near(c.str("topLeft"), "500000") || !near(c.str("topRight"), "005000") || !near(c.str("bottomRight"), "000050") || !near(c.str("bottomLeft"), "000000") {
		t.Errorf("colours: %v", c)
	}
	if w := s.get("GET", "/service/ultrablur/colors?url=%2Flibrary%2Fmetadata%2F1%2Fthumb"); w.Code != http.StatusNotFound {
		t.Errorf("a picture that is not there: %d", w.Code)
	}
}

func TestSubtitleNames(t *testing.T) {
	s := newTestServer(t)
	for _, c := range []struct {
		st          dto.MediaStream
		short, long string
	}{
		{dto.MediaStream{Type: "Subtitle", Index: 3, Codec: "pgssub", Language: "eng", Title: "Bitmap"}, "English (PGS)", "Bitmap (English PGS)"},
		{dto.MediaStream{Type: "Subtitle", Index: 4, Codec: "srt", Language: "deu", IsExternal: true}, "Deutsch (SRT External)", "Deutsch (SRT External)"},
	} {
		n := s.stream("p", c.st, dto.MediaSourceInfo{})
		if n.str("displayTitle") != c.short || n.str("extendedDisplayTitle") != c.long {
			t.Errorf("%+v: %q, %q", c.st, n.str("displayTitle"), n.str("extendedDisplayTitle"))
		}
	}
}

// A queue started on an episode with continuous=1 holds the rest of its
// season, like on a real server: neither the next season nor the specials.
func TestContinuousQueueEndsWithTheSeason(t *testing.T) {
	s := newTestServer(t)
	const show = "s0000000000000000000000000000001"
	zero, one, two := 0, 1, 2
	ep := func(id, name string, season, index *int) dto.BaseItemDto {
		return dto.BaseItemDto{ID: id, Name: name, Type: dto.KindEpisode, SeriesID: show, ParentIndexNumber: season, IndexNumber: index}
	}
	eps := []dto.BaseItemDto{
		ep("e0000000000000000000000000000011", "1x1", &one, &one), ep("e0000000000000000000000000000012", "1x2", &one, &two),
		ep("e0000000000000000000000000000021", "2x1", &two, &one), ep("e0000000000000000000000000000001", "0x1", &zero, &one),
	}
	for _, e := range eps {
		s.core.answer("GET /items/"+e.ID, e)
	}
	s.core.answer("GET /items", dto.QueryResult[dto.BaseItemDto]{Items: eps})
	s.core.answer("GET /shows/"+show+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: eps})
	for start, want := range map[int]string{0: "1x1 1x2", 1: "1x2", 2: "2x1"} {
		uri := "server://" + strings.Repeat("a", 40) + "/com.plexapp.plugins.library/library/metadata/" + text(s.ids.num(eps[start].ID))
		q := s.tree("POST", "/playQueues?type=video&continuous=1&uri="+url.QueryEscape(uri))
		var got []string
		for _, m := range q.list("Metadata") {
			got = append(got, m.str("title"))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("from %s: %v, want %s", eps[start].Name, got, want)
		}
	}
}

// A show tells its seasons like a real server, all and those besides the
// specials, and no number while the core does not know them. The core lists
// a file that holds several episodes once per episode, as Plex does.
func TestSeasonsOfAShow(t *testing.T) {
	s := newTestServer(t)
	const known, unknown = "s0000000000000000000000000000011", "s0000000000000000000000000000012"
	placeholder := 1
	s.core.seasons = map[string][2]int{known: {3, 2}}
	for _, id := range []string{known, unknown} {
		s.core.answer("GET /items/"+id, dto.BaseItemDto{ID: id, Name: "Show", Type: dto.KindSeries, ChildCount: &placeholder})
	}
	show := s.tree("GET", "/library/metadata/"+text(s.ids.num(known))).child("Metadata")
	if show.str("childCount") != "3" || show.str("seasonCount") != "2" {
		t.Errorf("known show: childCount %q, seasonCount %q", show.str("childCount"), show.str("seasonCount"))
	}
	show = s.tree("GET", "/library/metadata/"+text(s.ids.num(unknown))).child("Metadata")
	if show.str("childCount") != "" || show.str("seasonCount") != "" {
		t.Errorf("unknown show: childCount %q, seasonCount %q", show.str("childCount"), show.str("seasonCount"))
	}
	s.core.mu.Lock()
	defer s.core.mu.Unlock()
	for _, c := range s.core.callers {
		if !c.OneItemPerEpisode {
			t.Fatalf("the core was asked for Jellyfin's episodes: %+v", c)
		}
	}
}

// A film in two versions is as long as the first, whichever was played last:
// the Android app showed "9m" for a 2-minute film after playing its longer
// version.
func TestDurationOfTheFirstVersion(t *testing.T) {
	s := newTestServer(t)
	short, long := int64(120*10_000_000), int64(600*10_000_000)
	it := dto.BaseItemDto{ID: "m", Type: dto.KindMovie, Name: "Two cuts", RunTimeTicks: &long}
	n := s.metadata(it, view{rich: true, sources: []dto.MediaSourceInfo{{ID: "a", RunTimeTicks: &short}, {ID: "b", RunTimeTicks: &long}}})
	if d := n.num("duration"); d != 120_000 {
		t.Errorf("duration %v, want the first version's 120000", d)
	}
	if d := s.metadata(it, view{}).num("duration"); d != 600_000 {
		t.Errorf("without versions: duration %v, want the item's 600000", d)
	}
}

func TestDecision(t *testing.T) {
	width, height, channels, rate := 1920, 1080, 6, 8_000_000
	f := factsOf(dto.MediaSourceInfo{Container: "mkv", Bitrate: &rate, MediaStreams: []dto.MediaStream{
		{Type: "Video", Codec: "h264", Width: &width, Height: &height}, {Type: "Audio", Index: 1, Codec: "ac3", Channels: &channels}}})
	const (
		plays = "add-direct-play-profile(type=videoProfile&container=mkv,mp4&videoCodec=h264&audioCodec=aac,ac3)"
		makes = "+add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=mpegts&videoCodec=h264&audioCodec=aac,ac3)"
	)
	for name, c := range map[string]struct {
		query, profile string
		code           int
		video, audio   bool
	}{
		"plays as it is":         {"directPlay=1", plays, 1000, false, false},
		"the app has decided":    {"directPlay=1&hasMDE=1", "", 1000, false, false},
		"and quality is lowered": {"directPlay=1&hasMDE=1&maxVideoBitrate=4000", makes[1:], 3001, false, true},
		"to what the file has":   {"directPlay=1&hasMDE=1&maxVideoBitrate=8000", makes[1:], 1000, false, false},
		"direct play is off":     {"directPlay=0&directStream=1", plays + makes, 3000, true, true},
		"too little bandwidth":   {"directPlay=1&maxVideoBitrate=4000", plays + makes, 3001, false, true},
		"a smaller picture":      {"directPlay=0&videoResolution=1280x720", plays + makes, 3000, false, true},
		"nothing is said":        {"directPlay=1", strings.ReplaceAll(plays, "mkv,", ""), 3000, true, false},
		"too many channels":      {"directPlay=0", plays + makes + "+add-limitation(scope=videoAudioCodec&scopeName=*&type=upperBound&name=audio.channels&value=2)", 3000, true, false},
		"a limit the file meets": {"directPlay=1", plays + "+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.height&value=1080)", 1000, false, false},
		"a limit it breaks":      {"directPlay=1", plays + "+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.height&value=720)", 3000, false, false},
		"a limit of the box":     {"directPlay=1", plays + "+add-limitation(scope=videoContainer&scopeName=mkv&type=upperBound&name=video.height&value=720)", 3000, true, false},
		"a limit not known of":   {"directPlay=1", plays + makes + "+add-limitation(scope=videoCodec&scopeName=*&type=upperBound&name=video.level&value=41&isRequired=true)", 3000, true, true},
	} {
		r := httptest.NewRequest("GET", "/decision?protocol=hls&"+c.query+"&X-Plex-Client-Profile-Extra="+url.QueryEscape(c.profile), nil)
		v := wishOf(r).judge(f)
		if v.code != c.code || v.direct != (c.code == 1000) || !v.direct && (v.video != c.video || v.audio != c.audio) {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestCopiesFitTheSegments(t *testing.T) {
	for name, c := range map[string]struct {
		target, video, audio string
		copyVideo, copyAudio bool
	}{
		"H.264 in MPEG-TS":               {"hls&container=mpegts", "h264", "eac3", true, true},
		"HEVC in MPEG-TS":                {"hls&container=mpegts", "h265", "dts", true, true},
		"AV1 in MPEG-TS":                 {"hls&container=mpegts", "av1", "aac", false, true},
		"FLAC in MPEG-TS":                {"hls&container=mpegts", "h264", "flac", true, false},
		"Matroska is made from MPEG-TS":  {"hls&container=mkv", "av1", "opus", false, false},
		"AV1 in MP4":                     {"hls&container=mp4", "av1", "flac", true, true},
		"DASH":                           {"dash&container=mp4", "hevc", "opus", true, true},
		"DASH from H.264 is MPEG-TS too": {"dash&container=mp4", "h264", "flac", true, false},
	} {
		f := factsOf(dto.MediaSourceInfo{Container: "mkv", MediaStreams: []dto.MediaStream{{Type: "Video", Codec: c.video}, {Type: "Audio", Index: 1, Codec: c.audio}}})
		protocol, _, _ := strings.Cut(c.target, "&")
		r := httptest.NewRequest("GET", "/decision?protocol="+protocol+"&X-Plex-Client-Profile-Extra="+url.QueryEscape(
			"add-transcode-target(type=videoProfile&protocol="+c.target+"&videoCodec=h264,hevc,av1&audioCodec=aac,ac3,eac3,dca,flac,opus)"), nil)
		w := wishOf(r)
		if v := w.judge(f); v.video != c.copyVideo || v.audio != c.copyAudio {
			t.Errorf("%s: %+v", name, v)
		}
		var profile struct {
			TranscodingProfiles []struct{ Container, VideoCodec, AudioCodec string }
		}
		if err := json.Unmarshal(w.device(), &profile); err != nil {
			t.Fatal(err)
		}
		if ts := profile.TranscodingProfiles[0]; ts.Container != "ts" || strings.Contains(ts.VideoCodec, "av1") || ts.AudioCodec != "aac,ac3,eac3,dts" {
			t.Errorf("%s: the core is told %+v", name, ts)
		}
	}
}

// A picture that fits keeps its bitrate; one that has to shrink gets the rate
// the core picks the size by.
func TestLimitOfAnEncode(t *testing.T) {
	width, height, size, ticks := 3840, 1600, int64(10_000_000_000), int64(8000*10_000_000)
	src := dto.MediaSourceInfo{Container: "mkv", Size: &size, RunTimeTicks: &ticks, MediaStreams: []dto.MediaStream{{Type: "Video", Codec: "hevc", Width: &width, Height: &height}}}
	for query, want := range map[string][3]int64{ // width, height, limit
		"":                          {3840, 1600, 0},
		"videoResolution=3840x2160": {3840, 1600, 0},
		"videoResolution=1920x1080": {1920, 800, 12_000_000},
		"videoResolution=1920x1080&maxVideoBitrate=8000":  {1920, 800, 8_000_000},
		"videoResolution=1920x1080&maxVideoBitrate=20000": {1920, 800, 12_000_000},
		"videoResolution=3840x2160&maxVideoBitrate=8000":  {3840, 1600, 8_000_000},
		"videoResolution=1280x720":                        {1280, 532, 3_000_000},
		"X-Plex-Client-Profile-Extra=" + url.QueryEscape("add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.width&value=1920)"): {1920, 800, 12_000_000},
	} {
		w := wishOf(httptest.NewRequest("GET", "/decision?"+query, nil))
		f := factsOf(src)
		if f.bitrate != 10_000 {
			t.Fatalf("the size and the length make %d kbit/s", f.bitrate)
		}
		v := w.judge(f)
		if w.copyVideo = false; w.judge(f).video {
			t.Error("copied all the same")
		}
		if v.video || int64(v.width) != want[0] || int64(v.height) != want[1] || w.limit(v) != want[2] {
			t.Errorf("%s: %d x %d, %d bit/s", query, v.width, v.height, w.limit(v))
		}
	}
	// As at the core, an unknown rate is a high one, but an app that knows the
	// file is believed.
	unknown := factsOf(dto.MediaSourceInfo{MediaStreams: []dto.MediaStream{{Type: "Video", Codec: "h264"}}})
	if v := wishOf(httptest.NewRequest("GET", "/decision?maxVideoBitrate=8000", nil)).judge(unknown); v.video {
		t.Error("an unknown rate is within a low limit")
	}
	if v := wishOf(httptest.NewRequest("GET", "/decision?maxVideoBitrate=8000&directPlay=1&hasMDE=1", nil)).judge(unknown); !v.direct {
		t.Error("the app's own decision does not count")
	}
}

// A limit for H.264 is none for HEVC, which can be copied in full size.
func TestLimitsAreForTheirCodec(t *testing.T) {
	const profile = "add-transcode-target(type=videoProfile&protocol=hls&container=mpegts&videoCodec=h264,hevc&audioCodec=aac)" +
		"+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.width&value=1920)"
	width, height := 3840, 2160
	f := factsOf(dto.MediaSourceInfo{Container: "mkv", MediaStreams: []dto.MediaStream{{Type: "Video", Codec: "hevc", Width: &width, Height: &height}}})
	for query, want := range map[string]verdict{
		"":                          {video: true, width: 3840, height: 2160, videoCodec: "hevc"},
		"videoResolution=1280x720&": {width: 1280, height: 720, videoCodec: "h264", shrunk: true},
		"directStream=0&":           {width: 1920, height: 1080, videoCodec: "h264", shrunk: true},
	} {
		v := wishOf(httptest.NewRequest("GET", "/decision?"+query+"X-Plex-Client-Profile-Extra="+url.QueryEscape(profile), nil)).judge(f)
		if v.video != want.video || v.width != want.width || v.height != want.height || v.videoCodec != want.videoCodec || v.shrunk != want.shrunk {
			t.Errorf("%q: %+v", query, v)
		}
	}
	// A subtitle drawn into the picture makes H.264, and that MPEG-TS, which
	// has no Opus.
	f = factsOf(dto.MediaSourceInfo{Container: "mkv", MediaStreams: []dto.MediaStream{{Type: "Video", Codec: "hevc"}, {Type: "Audio", Index: 1, Codec: "opus"}}})
	w := wishOf(httptest.NewRequest("GET", "/decision?protocol=dash&X-Plex-Client-Profile-Extra="+url.QueryEscape("add-transcode-target(type=videoProfile&protocol=dash&container=mp4&videoCodec=h264,hevc&audioCodec=aac,opus)"), nil))
	if v := w.judge(f); !v.video || !v.audio {
		t.Errorf("without: %+v", v)
	}
	f.burn = true
	if v := w.judge(f); v.video || v.audio || v.videoCodec != "h264" || v.audioCodec != "aac" || !v.burn {
		t.Errorf("drawn: %+v", v)
	}
}

func TestFilters(t *testing.T) {
	s := newTestServer(t)
	year := func(n int) *int { return &n }
	items := []dto.BaseItemDto{
		{ID: "1", Name: "Alpha", ProductionYear: year(1999), Genres: []string{"Drama"}},
		{ID: "2", Name: "Beta", ProductionYear: year(2010), Genres: []string{"Comedy", "Drama"}, UserData: &dto.UserItemData{Played: true}},
		{ID: "3", Name: "Gamma", Genres: []string{"Comedy"}},
	}
	drama := text(s.ids.num("genre:drama"))
	for query, want := range map[string]string{
		"": "123", "genre=" + drama: "12", "genre!=" + drama: "3", "year=2010": "2", "year>>=1999": "2", "year<=1999": "1", "title=alph": "1",
		"title==alph": "", "title==alpha": "1", "unwatched=1": "13", "genre=" + drama + "&year=2010": "2", "sort=year": "123", "nonsense=1": "123",
		"push=1&year=1999&or=1&year=2010&pop=1":                                     "12",
		"push=1&year=1999&or=1&title=gam&pop=1&genre=" + drama:                      "1",
		"genre!=" + drama + "&push=1&year=1999&or=1&title=gam&pop=1":                "3",
		"push=1&push=1&year=2010&genre=" + drama + "&pop=1&or=1&title==gamma&pop=1": "23",
		"type=1&year%3E%3E=2000&or=1&title=alph&sort=year":                          "12",
		"push=1&nonsense=1&or=1&year=2010&pop=1":                                    "2",
		"push=1&year=1999&or=1&year=2010":                                           "12",
		"push=1&pop=1":                                                              "123",
	} {
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, it := range s.filter(items, q, query) {
			got += it.ID
		}
		if got != want {
			t.Errorf("%q: %s, want %s", query, got, want)
		}
	}
}

func TestAnswersInBothForms(t *testing.T) {
	n := container().add((&node{xml: "Video", json: "Metadata"}).set("title", `A <"B"> & C`).set("live", true).set("year", 2010))
	ask := func(accept string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept", accept)
		w := httptest.NewRecorder()
		reply(w, r, n)
		return w.Body.String()
	}
	if x := ask("text/xml"); !strings.Contains(x, `<Video title="A &lt;&#34;B&#34;&gt; &amp; C" live="1" year="2010"`) && !strings.Contains(x, `<Video title="A &lt;&quot;B&quot;&gt; &amp; C" live="1" year="2010"`) {
		t.Errorf("XML: %s", x)
	}
	if j := ask("application/json"); !strings.Contains(j, `"Metadata":[{"title":"A <\"B\"> & C","live":true,"year":2010`) {
		t.Errorf("JSON: %s", j)
	}
}

func TestPlaylistsLoseTheToken(t *testing.T) {
	in := "#EXTM3U\r\n#EXT-X-MAP:URI=\"/videos/1/hls/2/init.mp4?ApiKey=secret\"\r\n#EXTINF:2,\r\n/videos/1/hls/2/segment1.m4s?token=secret\r\n"
	out := string(relink([]byte(in), "session/a/b/"))
	if strings.Contains(out, "secret") || !strings.Contains(out, `URI="session/a/b/init.mp4"`) || !strings.Contains(out, "\nsession/a/b/segment1.m4s\n") {
		t.Fatalf("got\n%s", out)
	}
}

func TestStreamFilesNeedTheSecret(t *testing.T) {
	s := newTestServer(t)
	p := s.plays.open(visitor{jellyfinbridge.Caller{Profile: models.User{ID: "p1"}}, entry{profile: "p1", session: "plex-p1"}}, "c1")
	p.base = "/videos/1/hls/2/"
	s.core.handle("GET /videos/1/hls/2/segment1.ts", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "picture") })
	s.anonymous = true
	at := func(secret, file string) string {
		return "/video/:/transcode/universal/session/c1/" + secret + "/" + file
	}
	if got := s.get("GET", at(p.secret, "segment1.ts")); got.Body.String() != "picture" {
		t.Fatalf("with the secret: %d", got.Code)
	}
	for _, path := range []string{at("guess", "segment1.ts"), at(p.secret, "..%2F..%2Fitems"), at(p.secret, "..%5Citems"), at(p.secret, "segment1.ts%3Fa=b"), at(p.secret, "segment1.ts%23a")} {
		if got := s.get("GET", path); got.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, got.Code)
		}
	}
	for _, call := range s.core.calls {
		if !strings.HasSuffix(call, "segment1.ts") {
			t.Errorf("the core was asked for %s", call)
		}
	}
}

func TestNotificationsStayInTheAccount(t *testing.T) {
	e := newEvents()
	mine, leave := e.listen(nil, "a1")
	defer leave()
	other, leaveOther := e.listen(nil, "a2")
	defer leaveOther()
	e.tell(nil, "a1", "playing", "PlaySessionStateNotification", map[string]any{"state": "playing"})
	if len(mine.out) != 1 || len(other.out) != 0 {
		t.Fatalf("heard by %d and %d", len(mine.out), len(other.out))
	}
	for range 1000 { // a listener that does not read must not block the others
		e.tell(nil, "a1", "playing", "PlaySessionStateNotification", nil)
	}
}

func TestPictureSize(t *testing.T) {
	for _, c := range []struct {
		w, h, boxW, boxH int
		cover, upscale   bool
		want             [2]int
	}{
		{1000, 1500, 200, 200, false, false, [2]int{133, 200}}, {1000, 1500, 200, 200, true, false, [2]int{200, 300}},
		{100, 150, 1000, 1500, false, false, [2]int{100, 150}}, {100, 150, 1000, 1500, false, true, [2]int{1000, 1500}},
		{1000, 500, 100, 0, false, false, [2]int{100, 50}}, {1000, 500, 0, 100, false, false, [2]int{200, 100}},
	} {
		w, h := fit(c.w, c.h, c.boxW, c.boxH, c.cover, c.upscale)
		if [2]int{w, h} != c.want {
			t.Errorf("%+v: %dx%d", c, w, h)
		}
	}
}

func TestCodecNames(t *testing.T) {
	box := func(s string, b ...byte) []byte { return slices.Concat([]byte{0, 0, 0, 40}, []byte(s), b) }
	for want, init := range map[string][]byte{
		"avc1.640028":      box("avcC", 1, 0x64, 0, 0x28),
		"hvc1.2.4.L153.B0": box("hvcC", 1, 0x02, 0x20, 0, 0, 0, 0xB0, 0, 0, 0, 0, 0, 153),
		"av01.0.08M.10":    box("av1C", 0x81, 0x08, 0x4c, 0),
		"ec-3":             box("dec3"),
	} {
		if got := codecString(init); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

func TestSplitInit(t *testing.T) {
	box := func(kind string, n int) []byte {
		return slices.Concat([]byte{0, 0, 0, byte(8 + n)}, []byte(kind), make([]byte, n))
	}
	init, media := splitInit(slices.Concat(box("ftyp", 4), box("moov", 8), box("moof", 4), box("mdat", 9), box("mfra", 2)))
	if len(init) != 12+16 || len(media) != 12+17 {
		t.Fatalf("%d and %d bytes", len(init), len(media))
	}
	if init, media := splitInit([]byte{0, 0, 0, 99, 'm', 'o', 'o', 'v'}); init != nil || media != nil {
		t.Fatal("a cut file was accepted")
	}
}

func TestSubtitlesBecomeASS(t *testing.T) {
	got := dialogue("\xef\xbb\xbf1\r\n00:00:01,920 --> 00:01:02,005\r\n<i>One</i>\r\n<font color=\"#fff\">two</font> < 3\r\n\r\n2\r\n10:00:00.000 --> 10:00:01.000 X1:0\r\n{\\an8}Up\r\n\r\n3\r\n00:00:05,000 --> 00:00:06,000\r\n\r\n" +
		"4\r\n00:00:07,5 --> 00:00:08,000\r\nBefore\r\n\r\nafter an empty line\r\n")
	want := "Dialogue: 0,0:00:01.92,0:01:02.00,Default,,0,0,0,,{\\i1}One{\\i0}\\Ntwo < 3\n" +
		"Dialogue: 0,10:00:00.00,10:00:01.00,Default,,0,0,0,,{\\an8}Up\n" +
		"Dialogue: 0,0:00:07.50,0:00:08.00,Default,,0,0,0,,Before\\N\\Nafter an empty line\n"
	if got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

func TestSubtitlesThatTakeLong(t *testing.T) {
	w := httptest.NewRecorder()
	a := &assWriter{to: w, header: http.Header{}}
	for range 2 { // the core is still reading
		_, _ = a.Write([]byte("\n"))
		a.Flush()
	}
	if got := w.Body.String(); got != "[Script Info]\n;\n;\n" || !w.Flushed {
		t.Fatalf("while waiting: %q", got)
	}
	_, _ = a.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n\n"))
	a.finish()
	if got := w.Body.String(); !strings.Contains(got, "\n[Events]\n") || !strings.HasSuffix(got, ",,Hi\n") {
		t.Fatalf("at the end: %q", got)
	}

	// Styled lines come as they are, and at once.
	w = httptest.NewRecorder()
	a = &assWriter{to: w, header: http.Header{}, styled: true}
	_, _ = a.Write([]byte("\n"))
	if a.Flush(); w.Body.String() != "\n" || !w.Flushed || w.Header().Get("Content-Type") != "text/x-ssa; charset=utf-8" {
		t.Fatalf("styled, while waiting: %q", w.Body)
	}
	_, _ = a.Write([]byte("[Script Info]\nTitle: x\n"))
	if a.finish(); w.Body.String() != "\n[Script Info]\nTitle: x\n" {
		t.Fatalf("styled: %q", w.Body)
	}

	for _, styled := range []bool{false, true} {
		w = httptest.NewRecorder()
		a = &assWriter{to: w, header: http.Header{}, styled: styled}
		http.NotFound(a, httptest.NewRequest("GET", "/", nil))
		a.finish()
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "404 page") {
			t.Fatalf("a missing subtitle answers %d %s", w.Code, w.Body)
		}
	}
}
