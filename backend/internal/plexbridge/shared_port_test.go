package plexbridge

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"novastream/config"
)

func TestDirectHash(t *testing.T) {
	for name, want := range map[string]string{
		"192-168-1-5.abc.plex.direct": "abc", "*.ABC.Plex.Direct": "abc", "1-2-3-4.abc.plex.direct.": "abc", "abc.plex.direct": "abc",
		"plex.direct": "", ".plex.direct": "", "abc.plex.direct.example.org": "", "192.168.1.5": "", "": "",
	} {
		if got := directHash(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}

// By a bare address the sender of a request tells which server is meant.
func TestWithoutANameTheTokenDecides(t *testing.T) {
	h := newHouse(t)
	h.Shutdown(context.Background())
	h.oldLink(oldMachine, 1)
	h.boot()
	_ = h.apply(func(c *config.PlexBridgeSettings) { c.Profiles = map[string]string{"1": "p1"} })
	mine, both := h.link("p3", 2), h.link("p2", 1)
	_, transient := h.ask(mine.Machine, h.serverToken(mine.Machine), "/security/token")
	_, transient, _ = strings.Cut(transient, `"token":"`)
	transient, _, _ = strings.Cut(transient, `"`)
	h.tv.do(func() { h.tv.asked = 0 })
	for _, c := range []struct {
		what, token, machine string
		code                 int
	}{
		{"no token", "", oldMachine, 401},
		{"the main server's token", "srv-old", oldMachine, 200},
		{"an own server's token", h.serverToken(mine.Machine), mine.Machine, 200},
		{"the other own server's token", h.serverToken(both.Machine), both.Machine, 200},
		{"a transient token of an own server", transient, mine.Machine, 200},
		{"an account with an own server", "acct-2", mine.Machine, 200},
		{"an account with both: the main server's comes first", "acct-1", oldMachine, 200},
		{"an account without a server", "acct-7", oldMachine, 401},
		{"nobody's token", "rubbish", oldMachine, 401},
		{"a token of the bridge", "plex-p3", oldMachine, 200},
	} {
		if _, body := h.ask("", c.token, "/identity"); !strings.Contains(body, c.machine) {
			t.Errorf("%s: not on %s: %s", c.what, c.machine, body)
		}
		if code, _ := h.ask("", c.token, "/library/sections"); code != c.code {
			t.Errorf("%s: %d, want %d", c.what, code, c.code)
		}
	}
	// One question for each token, and one more by the server that acct-2 is for.
	h.tv.do(func() {
		if h.tv.asked != 4 {
			t.Errorf("plex.tv was asked %d times whose token it is", h.tv.asked)
		}
	})
}

// plex.tv has ended the main server's link: another server asks about people.
func TestARefusedMainServerDoesNotSignOthersOut(t *testing.T) {
	h := newHouse(t)
	h.Shutdown(context.Background())
	h.oldLink(oldMachine, 1)
	h.boot()
	mine := h.link("p3", 2)
	main := h.Controller.server.link
	main.mu.Lock()
	main.refused = refusals
	main.mu.Unlock()
	if code, _ := h.ask("", "acct-2", "/library/sections"); code != 200 {
		t.Errorf("an account with an own server: %d", code)
	}
	if _, body := h.ask("", "acct-2", "/identity"); !strings.Contains(body, mine.Machine) {
		t.Errorf("another server: %s", body)
	}
	if code, _ := h.ask("", "acct-1", "/library/sections"); code != 401 {
		t.Errorf("the owner of the ended link: %d", code)
	}
}

// The name decides, whatever the token says; one that is gone is nobody's.
func TestTheNameDecides(t *testing.T) {
	h := newHouse(t)
	h.Shutdown(context.Background())
	h.oldLink(oldMachine, 1)
	h.boot()
	h.certify(oldMachine)
	mine, other := h.link("p3", 2), h.link("p1", 1)
	mineToken, otherToken := h.serverToken(mine.Machine), h.serverToken(other.Machine)
	if _, body := h.ask(mine.Machine, otherToken, "/identity"); !strings.Contains(body, mine.Machine) {
		t.Errorf("another server's token changed the server: %s", body)
	}
	if err := h.UnlinkOwn(context.Background(), "p3"); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.ask(mine.Machine, mineToken, "/identity"); code != -1 {
		t.Errorf("unlinked, the name still has a certificate: %d", code)
	}
	// A connection from before, or an app that does not check certificates.
	r, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/library/sections", h.port), nil)
	r.Host = direct(mine.Machine)
	for _, token := range []string{mineToken, otherToken, "srv-old"} {
		r.Header.Set("X-Plex-Token", token)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 503 {
			t.Errorf("under the name of a server that is gone: %d", res.StatusCode)
		}
	}
}

// While plex.tv is away, an own server lets in whom it knew before, and the
// others are told to come back.
func TestWithoutANameWhilePlexTVIsAway(t *testing.T) {
	h := newHouse(t)
	h.Shutdown(context.Background())
	h.oldLink(oldMachine, 1)
	h.boot()
	mine := h.link("p3", 2)
	if code, _ := h.ask("", "acct-2", "/library/sections"); code != 200 {
		t.Fatalf("before: %d", code)
	}
	for _, l := range []*link{h.main().link, h.server(mine.Machine).link} {
		l.mu.Lock()
		for k, v := range l.verdicts {
			v.until = time.Now().Add(-time.Second)
			l.verdicts[k] = v
		}
		l.mu.Unlock()
	}
	h.tv.do(func() { h.tv.down = true })
	if code, _ := h.ask("", "acct-2", "/library/sections"); code != 200 {
		t.Errorf("known: %d", code)
	}
	if code, _ := h.ask("", "acct-9", "/library/sections"); code != 503 {
		t.Errorf("unknown: %d", code)
	}
	l := h.main().link
	l.asks.mu.Lock()
	defer l.asks.mu.Unlock()
	if n := l.asks.from["127.0.0.1"]; n > 2 {
		t.Errorf("%d questions for two tokens", n)
	}
}

// A server that is stopping says so itself: a refusal by another one would
// sign its apps out.
func TestAServerThatStopsIsNotReplaced(t *testing.T) {
	h := newHouse(t)
	h.Shutdown(context.Background())
	h.oldLink(oldMachine, 1)
	h.boot()
	h.certify(oldMachine)
	mine := h.link("p3", 2)
	token := h.serverToken(mine.Machine)
	busy, release := make(chan struct{}), make(chan struct{})
	h.core.handle("GET /videos/1/hls/2/segment1.ts", func(http.ResponseWriter, *http.Request) { close(busy); <-release })
	srv := h.server(mine.Machine)
	c, _ := srv.callerFor(linkMember{ID: 2})
	p := srv.plays.open(c, "c1")
	p.base = "/videos/1/hls/2/"
	go h.ask("", "", "/video/:/transcode/universal/session/c1/"+p.secret+"/segment1.ts")
	<-busy
	stopped := make(chan struct{})
	go func() { _ = h.apply(func(c *config.PlexBridgeSettings) { c.OwnAccounts = false }); close(stopped) }()
	<-srv.quit
	waitFor(t, "no more visitors", func() bool { code, _ := h.ask("", token, "/identity"); return code == 503 })
	close(release)
	<-stopped
	if code, _ := h.ask(mine.Machine, token, "/identity"); code != -1 {
		t.Errorf("switched off, by name: %d", code)
	}
}

func TestPreflightAsksNobody(t *testing.T) {
	h := newHouse(t)
	h.link("p3", 2)
	h.tv.do(func() { h.tv.asked = 0 })
	r := httptest.NewRequest(http.MethodOptions, "/library/sections?X-Plex-Token=acct-9", nil)
	r.Header.Set("Origin", "https://app.plex.tv")
	r.Header.Set("Access-Control-Request-Method", "GET")
	w := httptest.NewRecorder()
	h.main().Handler().ServeHTTP(w, r)
	h.tv.do(func() {
		if w.Code != 200 || h.tv.asked != 0 {
			t.Errorf("%d, plex.tv asked %d times", w.Code, h.tv.asked)
		}
	})
}

// What players load without a token is found without a name as well.
func TestAddressesWithoutAToken(t *testing.T) {
	h := newHouse(t)
	mine := h.link("p3", 2)
	h.core.handle("GET /videos/1/hls/2/segment1.ts", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "picture") })
	srv := h.server(mine.Machine)
	c, _ := srv.callerFor(linkMember{ID: 2})
	p := srv.plays.open(c, "c1")
	p.base = "/videos/1/hls/2/"
	at := "/video/:/transcode/universal/session/c1/" + p.secret + "/segment1.ts"
	if code, body := h.ask("", "", at); code != 200 || body != "picture" {
		t.Errorf("a playback: %d", code)
	}
	// Logos go by the main server, which must take an own server's signature.
	if a, b := srv.logoSignature("1", "2"), h.main().logoSignature("1", "2"); a != b {
		t.Error("a logo's address is good on one server only")
	}
}

// A server that goes takes what it is still sending with it, at once or after
// the wait it is given; the port stays open for the others.
func TestAServerThatLeavesEndsItsAnswers(t *testing.T) {
	h := newHouse(t)
	mine := h.link("p3", 2)
	gone := make(chan struct{})
	h.core.handle("GET /videos/1/hls/2/segment1.ts", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "start")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	})
	srv := h.server(mine.Machine)
	c, _ := srv.callerFor(linkMember{ID: 2})
	p := srv.plays.open(c, "c1")
	p.base = "/videos/1/hls/2/"
	res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/video/:/transcode/universal/session/c1/%s/segment1.ts", h.port, p.secret))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = srv.Shutdown(short)
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the answer goes on")
	}
	if _, err := io.ReadAll(res.Body); err == nil {
		t.Error("the app takes the answer for complete")
	}
	if code, _ := h.ask(mine.Machine, h.serverToken(mine.Machine), "/identity"); code != 503 {
		t.Errorf("a server that has left answers %d", code)
	}
	if code, _ := h.ask("", "", "/identity"); code != 200 {
		t.Errorf("the main server: %d", code)
	}
}
