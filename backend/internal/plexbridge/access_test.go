package plexbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"novastream/config"
)

// A browser in the right network is no proof that its user asks: any page
// opened there could.
func TestWebsitesAreNotTheLocalNetwork(t *testing.T) {
	s := newTestServer(t)
	s.cfg = config.PlexBridgeSettings{LocalProfileID: "p1", LocalNetworks: []string{"192.168.1.0/24"}, PublishURLs: []string{"https://plex.example.org:32400"}}
	for _, c := range []struct {
		what, host string
		headers    map[string]string
		code       int
	}{
		{"an app", "192.168.1.5:32400", nil, 200},
		{"an app by IPv6", "[fd00::5]:32400", nil, 200},
		{"an app by a home's name", "nas.lan:32400", nil, 200},
		{"an app by a single name", "nas:32400", nil, 200},
		{"an app by plex.tv's name", "192-168-1-5.0123.plex.direct:32400", nil, 200},
		{"an app by a published name", "plex.example.org:32400", nil, 200},
		{"another name (DNS rebinding)", "evil.example:32400", nil, 401},
		{"Plex Web", "192.168.1.5:32400", map[string]string{"Origin": "https://app.plex.tv", "Sec-Fetch-Site": "cross-site"}, 200},
		{"a page of this host", "192.168.1.5:32400", map[string]string{"Origin": "http://192.168.1.5:8080"}, 200},
		{"the address typed in", "192.168.1.5:32400", map[string]string{"Sec-Fetch-Site": "none"}, 200},
		{"another page", "192.168.1.5:32400", map[string]string{"Origin": "https://evil.example"}, 401},
		{"a page that hides its name", "192.168.1.5:32400", map[string]string{"Origin": "null"}, 401},
		{"a picture in another page", "192.168.1.5:32400", map[string]string{"Referer": "https://evil.example/"}, 401},
		{"a picture without a referrer", "192.168.1.5:32400", map[string]string{"Sec-Fetch-Site": "cross-site"}, 401},
		{"a page with a like name", "192.168.1.5:32400", map[string]string{"Origin": "https://app.plex.tv.evil.example"}, 401},
		{"an app by the router's name", "nas.fritz.box:32400", nil, 200},
		{"a picture in a browser", "192.168.1.5:32400", map[string]string{"User-Agent": "Mozilla/5.0"}, 200},
	} {
		r := httptest.NewRequest("GET", "/library/sections", nil)
		r.RemoteAddr, r.Host = "192.168.1.20:5000", c.host
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		if _, code := s.identify(r); code != map[int]int{200: 0, 401: 401}[c.code] {
			t.Errorf("%s: %d, want %d", c.what, code, c.code)
		}
	}
	// Over plain HTTP a browser does not say that a page has it ask.
	for id, want := range map[string]int{"": 401, "tv1": 0} {
		r := httptest.NewRequest("GET", "/:/scrobble?key=1&X-Plex-Client-Identifier=x", nil)
		r.RemoteAddr, r.Host = "192.168.1.20:5000", "192.168.1.5:32400"
		r.Header.Set("User-Agent", "Mozilla/5.0")
		if id != "" {
			r.Header.Set("X-Plex-Client-Identifier", id)
		}
		if _, code := s.identify(r); code != want {
			t.Errorf("a change by %q: %d, want %d", id, code, want)
		}
	}
	for _, path := range []string{"/actions/removeFromContinueWatching?ratingKey=1", "/security/token?type=delegation"} {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr, r.Host = "192.168.1.20:5000", "192.168.1.5:32400"
		r.Header.Set("User-Agent", "Mozilla/5.0")
		if _, code := s.identify(r); code != 401 {
			t.Errorf("%s by a page: %d", path, code)
		}
	}
}

// Players load a stream's files with nothing but its secret, for hours.
func TestPlaybackEndsWithItsAccess(t *testing.T) {
	for what, c := range map[string]struct {
		token string
		end   func(*testing.T, *tvFake, *Server)
	}{
		"another profile": {"acct-member", func(_ *testing.T, _ *tvFake, s *Server) { s.cfg.Profiles = map[string]string{"1": "p1", "2": "p3"} }},
		"no profile":      {"acct-member", func(_ *testing.T, _ *tvFake, s *Server) { s.cfg.Profiles = map[string]string{"1": "p1"} }},
		"no longer shared with": {"acct-member", func(t *testing.T, f *tvFake, s *Server) {
			f.do(func() { f.noMember = true })
			if err := s.link.sync(context.Background()); err != nil {
				t.Fatal(err)
			}
		}},
		"unlinked": {"acct-owner", func(t *testing.T, _ *tvFake, s *Server) {
			if err := s.link.unlink(context.Background()); err != nil {
				t.Fatal(err)
			}
		}},
		"no local access":       {"", func(_ *testing.T, _ *tvFake, s *Server) { s.cfg.LocalProfileID = "" }},
		"another network":       {"", func(_ *testing.T, _ *tvFake, s *Server) { s.cfg.LocalNetworks = []string{"10.0.0.0/8"} }},
		"another local profile": {"", func(_ *testing.T, _ *tvFake, s *Server) { s.cfg.LocalProfileID = "p2" }},
	} {
		t.Run(what, func(t *testing.T) {
			f := newTVFake(t)
			s := newLinkedServer(t, f)
			s.cfg.LocalProfileID, s.cfg.LocalNetworks = "p1", []string{"192.0.2.0/24"}
			linkAndSettle(t, s)
			r := httptest.NewRequest("GET", "/library/sections", nil)
			r.Host = "192.168.1.5:32400"
			if c.token != "" {
				r.Header.Set("X-Plex-Token", c.token)
			}
			v, code := s.identify(r)
			if code != 0 {
				t.Fatalf("not let in: %d", code)
			}
			p := s.plays.open(v, "c1")
			p.base = "/videos/1/hls/2/"
			s.deps.Core.(*testCore).handle("GET /videos/1/hls/2/segment1.ts", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "picture") })
			load := func() int {
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, httptest.NewRequest("GET", universal+"session/c1/"+p.secret+"/segment1.ts", nil))
				return w.Code
			}
			if got := load(); got != http.StatusOK {
				t.Fatalf("before: %d", got)
			}
			if c.end(t, f, s); load() != http.StatusNotFound {
				t.Error("it plays on")
			}
		})
	}
}

// Plex Web asks for a token at every page.
func TestOneTokenForAWhile(t *testing.T) {
	var all transients
	now := time.Now()
	one, two := entry{profile: "p1", member: 1}, entry{profile: "p2", member: 1}
	first := all.issue(one, now)
	if all.issue(one, now.Add(time.Minute)) != first || all.issue(two, now) == first {
		t.Fatal("a token for each question, or one for all")
	}
	if all.issue(one, now.Add(transientLife*3/4)) == first {
		t.Fatal("a token that is about to end was given out")
	}
}

// A list is named by a path; one that is a film must not be read into memory.
func TestListsAreNoFiles(t *testing.T) {
	s := newTestServer(t)
	for path, want := range map[string]bool{
		"/library/metadata/12/children": true, "/library/sections/3/all": true, "/library/metadata/12/allLeaves/": true, "/playlists/4/items": true,
		"/library/collections/9/children": true, "/hubs/home/recentlyAdded": true,
		"/library/parts/1/2/file.mkv": false, "/library/streams/7": false, "/playlists/4/composite/1": false, "/library/metadata/12/thumb/1": false,
		"/video/:/transcode/universal/start.m3u8": false, "/library/metadata/../parts/1/2/file.mkv": false, "/hubs/../library/parts/1/2/file.mkv": false,
	} {
		if ownList.MatchString(path) != want {
			t.Errorf("%s: %v", path, !want)
		}
	}
	r := httptest.NewRequest("GET", "/playQueues", nil)
	r = r.WithContext(context.WithValue(r.Context(), callerKey{}, visitor{Caller: who(r)}))
	if got := s.uriItems(r, "server://x/com.plexapp.plugins.library/library/parts/1/2/file.mkv"); len(got) != 0 || len(s.core.calls) != 0 {
		t.Errorf("%v, the core was asked for %v", got, s.core.calls)
	}
}

// transientOf is the transient token an account gets.
func transientOf(t *testing.T, s *Server, token string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/security/token", nil)
	r.Header.Set("X-Plex-Token", token)
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var res struct{ MediaContainer struct{ Token string } }
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.MediaContainer.Token == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return res.MediaContainer.Token
}

// A transient token is worth no more than what it was made with.
func TestTransientTokensEndWithTheirOwner(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	linkAndSettle(t, s)
	member, owner := transientOf(t, s, "acct-member"), transientOf(t, s, "acct-owner")
	if asked(s, member) != 0 || asked(s, owner) != 0 {
		t.Fatal("the tokens do not work")
	}
	profiles := s.cfg.Profiles
	s.cfg.Profiles = map[string]string{"1": "p1", "2": "p3"}
	if code := asked(s, member); code != http.StatusUnauthorized {
		t.Errorf("the member was given another profile: %d", code)
	}
	s.cfg.Profiles = profiles
	f.do(func() { f.noMember = true })
	if err := s.link.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := asked(s, member); code != http.StatusUnauthorized {
		t.Errorf("no longer shared with: %d", code)
	}
	if code := asked(s, owner); code != 0 {
		t.Errorf("the owner: %d", code)
	}
	if err := s.link.unlink(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := asked(s, owner); code != http.StatusUnauthorized {
		t.Errorf("unlinked: %d", code)
	}
}

// Without an answer of plex.tv everyone known stays; once it refuses the
// server's token nothing can be checked any more.
func TestARefusedServerLetsNobodyIn(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	linkAndSettle(t, s)
	token := transientOf(t, s, "acct-member")
	if asked(s, "acct-member") != 0 {
		t.Fatal("the member does not get in")
	}
	try := func() {
		s.link.mu.Lock()
		s.link.asking, s.link.ownerAt = backoff{}, time.Time{}
		s.link.mu.Unlock()
		s.link.tick(context.Background())
	}
	f.do(func() { f.down = true })
	try()
	try()
	if code := asked(s, "acct-member"); code != 0 {
		t.Fatalf("plex.tv is away: %d", code)
	}
	f.do(func() { f.down, f.linked = false, false })
	try()
	if code := asked(s, "acct-member"); code != 0 {
		t.Errorf("refused once: %d", code)
	}
	f.do(func() { f.serversBody = "" })
	try()
	for _, tok := range []string{"acct-member", "access-member", "acct-owner", token} {
		if code := asked(s, tok); code != http.StatusUnauthorized {
			t.Errorf("refused twice, %.8s: %d", tok, code)
		}
	}
	if st := s.link.status(); st.Error == "" {
		t.Error("the admin is not told")
	}
	f.do(func() {
		if f.serversBody != "" {
			t.Error("a refused server still publishes")
		}
	})
	// It was a mistake.
	f.do(func() { f.linked = true })
	try()
	if code := asked(s, "acct-member"); code != 0 {
		t.Errorf("accepted again: %d", code)
	}
	if st := s.link.status(); st.Error != "" {
		t.Errorf("still an error: %s", st.Error)
	}
}

func TestBackoff(t *testing.T) {
	var b backoff
	if b.waiting() {
		t.Fatal("waits without a failure")
	}
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 32, 32} {
		if b.fail(); b.wait != want*time.Minute || !b.waiting() {
			t.Fatalf("failure %d: %v", i+1, b.wait)
		}
	}
}

// What cannot be read is kept, not written over.
func TestUnreadableFilesAreKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "choices.json")
	if err := os.WriteFile(path, []byte(`{"ratings":{"p1|f":8`), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newStore(path)
	st.rate("p1", "g", 5)
	if raw, err := os.ReadFile(path + ".broken"); err != nil || string(raw) != `{"ratings":{"p1|f":8` {
		t.Fatalf("kept %q, %v", raw, err)
	}
	if again := newStore(path); again.rating("p1", "g") != 5 {
		t.Fatal("the new choices are lost")
	}
}

// Others' playbacks are the owner's business alone.
func TestWhoSeesPlaybacks(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	linkAndSettle(t, s)
	ask := func(token string) int {
		r := httptest.NewRequest(http.MethodGet, "/status/sessions", nil)
		r.Header.Set("X-Plex-Token", token)
		c, code := s.identify(r)
		if code != 0 {
			t.Fatalf("%s: %d", token, code)
		}
		return len(s.playing(r.WithContext(context.WithValue(r.Context(), callerKey{}, c))))
	}
	for _, token := range []string{"plex-p1", "plex-p2", "plex-p3"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Plex-Token", token)
		c, _ := s.identify(r)
		s.plays.open(c, token).state = "playing"
	}
	if ask("acct-member") != 1 || ask("plex-p1") != 1 {
		t.Error("a profile sees others' playbacks")
	}
	if n := ask("acct-owner"); n != 2 { // p1 and p2; p3 is another account's
		t.Errorf("the owner sees %d", n)
	}
}
