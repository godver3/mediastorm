package plexbridge

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/models"
)

// What happens at an awkward moment: while plex.tv is still answering, or
// between two steps.

// theClaim is the answer that comes when plex.tv lists the server already and
// the bridge does not know yet.
func theClaim(r *http.Request) bool {
	return r.URL.Path == "/api/v2/user" && strings.HasPrefix(r.Header.Get("X-Plex-Token"), "srv-")
}

// Giving up, or the admin's settings, end a link that plex.tv has just made.
// It must not stay on the list there: nobody else could link the profile.
func TestGivingUpDuringTheClaim(t *testing.T) {
	ctx := context.Background()
	for what, giveUp := range map[string]func(*house){
		"by the user": func(h *house) { _ = h.UnlinkOwn(ctx, "p3") },
		"by switching the bridge off and on": func(h *house) {
			_ = h.apply(func(c *config.PlexBridgeSettings) { c.Enabled = false })
			_ = h.apply(func(c *config.PlexBridgeSettings) { c.Enabled = true })
		},
		"by switching off and on": func(h *house) {
			_ = h.apply(func(c *config.PlexBridgeSettings) { c.OwnAccounts = false })
			_ = h.apply(func(c *config.PlexBridgeSettings) { c.OwnAccounts = true })
		},
	} {
		t.Run(what, func(t *testing.T) {
			h := newHouse(t)
			claim := h.tv.holdNext(theClaim)
			page, err := h.LinkOwn(ctx, "p3", "a2")
			if err != nil {
				t.Fatal(err)
			}
			h.approve(page, 2)
			<-claim.reached
			machine := h.entry("p3").Machine
			if h.tv.device(machine) == nil {
				t.Fatal("plex.tv does not list the server: the test holds the wrong answer")
			}
			giveUp(h)
			// The next one is already waiting when the last one comes back.
			page, err = h.LinkOwn(ctx, "p3", "a2")
			if err != nil {
				t.Fatal(err)
			}
			h.approve(page, 3)
			close(claim.release)
			waitFor(t, "the other Plex account linked", func() bool { return h.Own("p3", "a2").Listed })
			if s, d := h.Own("p3", "a2"), h.tv.device(machine); s.Owner != "person3" || d == nil || d.owner != 3 {
				t.Errorf("here %+v, at plex.tv %+v", s, d)
			}
		})
	}
}

func TestAProfileDeletedDuringTheClaim(t *testing.T) {
	h := newHouse(t)
	claim := h.tv.holdNext(theClaim)
	page, err := h.LinkOwn(context.Background(), "p3", "a2")
	if err != nil {
		t.Fatal(err)
	}
	h.approve(page, 2)
	<-claim.reached
	machine := h.entry("p3").Machine
	h.people.remove("p3")
	h.own.sweep(context.Background(), time.Now())
	close(claim.release)
	waitFor(t, "plex.tv forgets the server", func() bool { return h.tv.device(machine) == nil })
	if h.entry("p3") != nil {
		t.Error("still there")
	}
}

// Unlinking the main server while plex.tv makes the link: the same goes for it.
func TestUnlinkingTheMainServerDuringTheClaim(t *testing.T) {
	h := newHouse(t)
	claim := h.tv.holdNext(theClaim)
	page, err := h.Link()
	if err != nil {
		t.Fatal(err)
	}
	h.approve(page, 1)
	<-claim.reached
	if err := h.Unlink(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(claim.release)
	machine := h.Status().MachineID
	waitFor(t, "plex.tv forgets the server", func() bool { return h.tv.device(machine) == nil })
	if h.Status().PlexTV.Linked {
		t.Error("linked after all")
	}
}

// A request for the list of users that is answered after the link has ended
// brings the link back neither in memory nor on disk.
func TestALateSyncBringsNoLinkBack(t *testing.T) {
	h := newHouse(t)
	mine := h.link("p3", 2)
	token := h.serverToken(mine.Machine)
	h.own.mu.Lock()
	l := h.own.all["p3"].srv.link
	h.own.mu.Unlock()
	list := h.tv.holdNext(func(r *http.Request) bool { return r.URL.Path == "/api/v2/server/access_tokens" })
	done := make(chan error)
	// Not on the link's own context: the answer is read however late it is.
	go func() { done <- l.sync(context.Background()) }()
	<-list.reached
	if err := h.UnlinkOwn(context.Background(), "p3"); err != nil {
		t.Fatal(err)
	}
	close(list.release)
	if err := <-done; err == nil {
		t.Error("the sync of a stopped server succeeded")
	}
	file := filepath.Join(h.dir, "plex_bridge", "own", mine.Machine, "plextv.json")
	if raw, err := os.ReadFile(file); err != nil || strings.Contains(string(raw), token) {
		t.Errorf("the token is back on disk (%v)", err)
	}
	h.restart()
	if h.Own("p3", "a2").Linked {
		t.Error("linked again after a restart")
	}
}

func TestStrangersTokensAreNotCheckedForAStoppedServer(t *testing.T) {
	h := newHouse(t)
	h.link("p3", 2)
	h.own.mu.Lock()
	l := h.own.all["p3"].srv.link
	h.own.mu.Unlock()
	l.stop()
	l.mu.Lock()
	l.lastSync = time.Time{}
	l.mu.Unlock()
	if l.syncSoon() {
		t.Error("a stopped server asked plex.tv")
	}
}

func TestSettingsThatChangeWhileWaitingSaySo(t *testing.T) {
	h := newHouse(t)
	if _, err := h.LinkOwn(context.Background(), "p3", "a2"); err != nil {
		t.Fatal(err)
	}
	_ = h.apply(func(c *config.PlexBridgeSettings) { c.OwnAccounts = false })
	_ = h.apply(func(c *config.PlexBridgeSettings) { c.OwnAccounts = true })
	if s := h.Own("p3", "a2"); s.LinkURL != "" || !strings.Contains(s.Error, "link it again") {
		t.Errorf("the user sees %+v", s)
	}
	if e := h.entry("p3"); e.up {
		t.Error("a server nobody waits for is up")
	}
	h.link("p3", 2)
	if s := h.Own("p3", "a2"); strings.Contains(s.Error, "link it again") {
		t.Errorf("still said after linking: %q", s.Error)
	}
}

// An empty file is what a power cut may leave.
func TestTheAdminSeesThatTheListIsBroken(t *testing.T) {
	h := newHouse(t)
	h.link("p3", 2)
	h.Shutdown(context.Background())
	if err := os.WriteFile(filepath.Join(h.dir, "plex_bridge", "own_accounts.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.boot()
	if s := h.Status(); !strings.Contains(s.OwnError, "cannot be read") || !s.Running {
		t.Errorf("status %+v", s)
	}
}

// Profiles from before there were accounts have none. Those whose account was
// deleted, by the admin or after it expired, are refused, and the admin sees it.
func TestProfilesWithoutAnAccountOnTheMainServer(t *testing.T) {
	h := newHouse(t)
	h.Shutdown(context.Background())
	h.oldLink(strings.Repeat("ab", 20), 1)
	h.boot()
	_ = h.apply(func(c *config.PlexBridgeSettings) { c.Profiles = map[string]string{"1": "p1"} })
	is := func(what string, code int, refused ...string) {
		t.Helper()
		if got, _ := h.ask("", "srv-old", "/library/sections"); got != code {
			t.Errorf("%s: %d, want %d", what, got, code)
		}
		if got := h.Status().Refused; !slices.Equal(got, refused) {
			t.Errorf("%s: refused %v, want %v", what, got, refused)
		}
	}
	is("with an account", 200)
	h.people.do(func() { h.people.profiles[0].AccountID = models.DefaultAccountID })
	is("from before accounts", 200)
	h.people.do(func() { h.people.profiles[0].AccountID = "a1"; h.people.accounts["a1"] = true })
	is("expired", 401, "p1")
	h.people.do(func() { delete(h.people.accounts, "a1") })
	is("expired and deleted", 401, "p1")
}

// The addresses of a running playback carry their own secret; they too stop
// working with the profile.
func TestPlaybackEndsWithTheProfile(t *testing.T) {
	h := newHouse(t)
	mine := h.link("p3", 2)
	h.core.handle("GET /videos/1/hls/2/segment1.ts", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "picture") })
	h.own.mu.Lock()
	srv := h.own.all["p3"].srv
	h.own.mu.Unlock()
	owner, _ := h.people.Get("p3")
	c, _ := srv.callerFor(linkMember{ID: 2})
	if c.Profile.ID != owner.ID {
		t.Fatalf("caller %+v", c)
	}
	p := srv.plays.open(c, "c1")
	p.base = "/videos/1/hls/2/"
	at := "/video/:/transcode/universal/session/c1/" + p.secret + "/segment1.ts"
	if code, body := h.ask(mine.Machine, "", at); code != 200 || body != "picture" {
		t.Fatalf("playing: %d", code)
	}
	h.people.do(func() { h.people.accounts["a2"] = true })
	if code, _ := h.ask(mine.Machine, "", at); code != 404 {
		t.Errorf("after the account expired: %d", code)
	}
}
