package plexbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// rule puts a show's rule into the core that no request made.
func (c *recorder) rule(set map[string]any) {
	r := map[string]any{"Id": "b9", "Name": "Show", "ChannelId": channelGUID, "ChannelName": "Eins", "KeepUntil": "UntilDeleted", "RecordNewOnly": false, "RecordAnyChannel": false}
	for k, v := range set {
		r[k] = v
	}
	c.series["p1"] = append(c.series["p1"], r)
}

// A rule goes on recording a channel the profile has hidden since. Apps send
// all its settings back when one changes.
func TestRuleOnHiddenChannel(t *testing.T) {
	s, c := newRecorder(t)
	c.rule(map[string]any{"ChannelId": ""})
	rule := s.tree("GET", "/media/subscriptions").child("MediaSubscription")
	all := "/media/subscriptions/" + rule.str("key") + "?"
	for _, o := range rule.list("Setting") {
		if o.str("id") != "endOffsetMinutes" {
			all += "prefs%5B" + o.str("id") + "%5D=" + o.str("value") + "&"
		}
	}
	if !strings.Contains(all, "lineupChannel") {
		t.Fatalf("settings: %s", all)
	}
	if a := s.tree("PUT", all+"prefs%5BendOffsetMinutes%5D=8").child("MediaSubscription"); option(a, "endOffsetMinutes").str("value") != "8" {
		t.Errorf("changed: %v", a.attrs)
	}
}

// A rule stays on its channel, which the core would not say.
func TestRuleCannotMove(t *testing.T) {
	s, c := newRecorder(t)
	c.rule(nil)
	c.rule(map[string]any{"Id": "b8", "Name": "Old", "RecordAnyChannel": true, "ChannelId": ""})
	rules := s.tree("GET", "/media/subscriptions").list("MediaSubscription")
	for i, to := range []string{"", text(s.ids.num(channelGUID))} {
		if w := s.get("PUT", "/media/subscriptions/"+rules[i].str("key")+"?prefs%5BlineupChannel%5D="+to); w.Code != http.StatusBadRequest {
			t.Errorf("%s to %q: %d", rules[i].str("title"), to, w.Code)
		}
	}
	if len(c.asked) != 0 {
		t.Errorf("asked for %v", c.asked)
	}
}

// When the recordings cannot be read nobody hears that there are none, and
// nothing is planned a second time.
func TestRecordingsUnreadable(t *testing.T) {
	s, c := newRecorder(t)
	offered := s.templates(showLater)
	made := s.tree("POST", s.save(offered[0])).child("MediaSubscription")
	rule, grab := "/media/subscriptions/"+made.str("key"), made.child("MediaGrabOperation").str("key")
	asked := len(c.asked)
	c.mu.Lock()
	c.broken = true
	c.mu.Unlock()
	for _, x := range [][2]string{{"GET", "/media/subscriptions"}, {"GET", rule}, {"PUT", rule}, {"DELETE", rule}, {"GET", grab}, {"DELETE", grab},
		{"GET", "/media/subscriptions/scheduled"}, {"POST", s.save(offered[0])}, {"POST", s.save(offered[1])},
		{"GET", "/media/providers/2/media/subscriptions/mapping/" + text(s.ids.brief(showLater))}} {
		if w := s.get(x[0], x[1]); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: %d", x[0], x[1], w.Code)
		}
	}
	if w := s.get("GET", "/media/grabbers/operations"); w.Code != 200 { // live TV has it too
		t.Errorf("operations: %d", w.Code)
	}
	if len(c.asked) != asked || len(c.timers["p1"]) != 1 {
		t.Errorf("planned: %v", c.timers["p1"])
	}
}

// One episode was planned alone before its show got a rule: what records it,
// and what can be cancelled, is its own rule.
func TestProgrammeWithItsOwnRule(t *testing.T) {
	s, _ := newRecorder(t)
	offered := s.templates(showLater)
	one := s.tree("POST", s.save(offered[0])).child("MediaSubscription").str("key")
	show := s.tree("POST", s.save(offered[1])).child("MediaSubscription").str("key")
	p := s.tree("GET", "/"+epgID+"/metadata/"+text(s.ids.brief(showLater))).child("Metadata")
	if p.str("subscriptionID") != one || p.str("grandparentSubscriptionID") != "" {
		t.Errorf("mark: %v", p.attrs)
	}
	m := s.tree("GET", "/media/providers/2/media/subscriptions/mapping/"+text(s.ids.brief(showLater))+","+text(s.ids.brief(showNow))+","+text(s.ids.brief(filmLater))).list("MediaSubscription")
	if len(m) != 2 || m[0].str("id") != one || m[1].str("id") != show || m[1].str("itemRatingKey") != text(s.ids.brief(showNow)) {
		t.Errorf("mapping: %v", m)
	}
}

// Asked for a show it has a rule for, the core changes that rule: it resumes
// a paused one or switches it between new and all airings. The rule may be on
// another channel with the same guide.
func TestCoreChangesRuleInstead(t *testing.T) {
	for _, paused := range []bool{true, false} {
		s, c := newRecorder(t)
		show := s.templates(showLater)[1]
		other := map[string]any{"ChannelId": secondGUID, "RecordNewOnly": true}
		if !paused {
			c.rule(other)
		}
		c.instead = func() {
			if paused {
				c.rule(other)
			} else {
				c.series["p1"][0]["RecordNewOnly"] = false
			}
		}
		a := s.tree("POST", s.save(show)).child("MediaSubscription")
		if a.str("title") != "Show" || len(c.series["p1"]) != 1 {
			t.Errorf("paused %v: %v", paused, a.attrs)
		}
	}
}

// An app's connection ends with the server, and with it the looking for
// recordings.
func TestConnectionsEndWithServer(t *testing.T) {
	s, _ := newRecorder(t)
	s.core.answer("GET /livetv/recordings", dto.QueryResult[dto.BaseItemDto]{})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /:/websockets/notifications?X-Plex-Token=plex-p1 HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: a\r\n\r\n")
	in := bufio.NewReader(conn)
	if res, err := http.ReadResponse(in, nil); err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("socket: %v %v", res, err)
	}
	stream := make(chan struct{})
	go func() { s.get("GET", "/:/eventsource/notifications"); close(stream) }()
	watching := func() int {
		s.events.mu.Lock()
		defer s.events.mu.Unlock()
		n := 0
		for _, w := range s.events.watches {
			n += w.apps
		}
		return n
	}
	wait := func(want int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); watching() != want; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d apps are watched, want %d", watching(), want)
			}
		}
	}
	wait(2)
	for range 2 {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := in.ReadByte(); err != io.EOF {
		t.Errorf("the socket: %v", err)
	}
	<-stream
	wait(0)
}

// A profile can be shown by two servers. Each looks at the recordings for its
// own apps, so when one stops, the other's apps still hear of them, once; and
// planning on both at once is held by one lock.
func TestRecordingsOnTwoServers(t *testing.T) {
	old := recordingInterval
	recordingInterval = 10 * time.Millisecond
	t.Cleanup(func() { recordingInterval = old })
	s, _ := newRecorder(t)
	var status atomic.Value
	status.Store("InProgress")
	s.core.handle("GET /livetv/recordings", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{{ID: "e1", Name: "Film", Status: status.Load().(string)}}})
	})
	own := newServer(s.deps, s.cfg, strings.Repeat("b", 40), t.TempDir(), s.common, nil)
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Plex-Token", "plex-p1")
	heard := map[*Server]*listener{}
	for _, x := range []*Server{s.Server, own} {
		x.auth(func(_ http.ResponseWriter, r *http.Request) { t.Cleanup(x.watchRecordings(r)) })(httptest.NewRecorder(), r)
		l, leave := s.events.listen(x, "p1")
		t.Cleanup(leave)
		heard[x] = l
	}
	hears := func(x *Server, want bool) {
		t.Helper()
		wait := 5 * time.Second
		if !want {
			wait = 20 * recordingInterval
		}
		select {
		case <-heard[x].out:
			if !want {
				t.Error("announced where it should not be")
			}
		case <-time.After(wait):
			if want {
				t.Error("nothing was announced")
			}
		}
	}
	time.Sleep(5 * recordingInterval) // both have looked once
	status.Store("Completed")
	hears(s.Server, true)
	hears(own, true)
	hears(own, false) // not a second time, by the other server
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * recordingInterval)
	status.Store("Error")
	hears(own, true)
	hears(s.Server, false)

	lock, _ := s.booking.LoadOrStore("p1", new(sync.Mutex))
	if same, _ := own.booking.LoadOrStore("p1", new(sync.Mutex)); same != lock {
		t.Error("two servers can plan the same recording at once")
	}
}
