package plexbridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// coreList is a core playlist of two-second segments.
func coreList(first, count int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
	for i := first; i < first+count; i++ {
		fmt.Fprintf(&b, "#EXTINF:2.000000,\nsegment%d.ts?token=secret\n", i)
	}
	return b.String()
}

func listed(body []byte) (files []string) {
	for _, line := range strings.Split(string(body), "\n") {
		if line != "" && line[0] != '#' {
			files = append(files, line)
		}
	}
	return files
}

func TestLiveRecordingKeepsItsTimes(t *testing.T) {
	tuned := time.Unix(1_800_000_000, 0)
	l := &live{created: tuned}
	if l.playlist(&beginning{wanted: -1}, tuned) != nil {
		t.Fatal("nothing is recorded yet")
	}
	// The first look is three seconds late, a later one is not.
	l.note(coreList(0, 5), tuned.Add(13*time.Second))
	if began, _, _ := l.recorded(); !began.Equal(tuned.Add(3 * time.Second)) {
		t.Fatalf("began %v", began)
	}
	l.note(coreList(0, 10), tuned.Add(20*time.Second))
	began, from, to := l.recorded()
	if !began.Equal(tuned) || from != 0 || to != 20 {
		t.Fatalf("recorded %v, %v to %v", began, from, to)
	}
	// The window moves: what is left keeps its place.
	l.note(coreList(4, 10), tuned.Add(28*time.Second))
	if began, from, to := l.recorded(); !began.Equal(tuned) || from != 8 || to != 28 {
		t.Fatalf("recorded %v, %v to %v", began, from, to)
	}
	// Nobody looked for a minute: the segments in between are gone.
	l.note(coreList(44, 10), tuned.Add(108*time.Second))
	if _, from, to := l.recorded(); from != 88 || to != 108 {
		t.Fatalf("recorded %v to %v", from, to)
	}
	l.note("#EXTM3U\n", tuned.Add(110*time.Second))
	if _, _, to := l.recorded(); to != 108 {
		t.Fatal("an empty playlist must not forget the recording")
	}
}

func TestLivePlaylistBeginsWhereAsked(t *testing.T) {
	tuned := time.Unix(1_800_000_000, 0)
	now := tuned.Add(60 * time.Second)
	l := &live{}
	l.note(coreList(0, 30), now)

	present := beginning{wanted: -1}
	body := l.playlist(&present, now)
	if files := listed(body); !slices.Equal(files, []string{"segment27.ts", "segment28.ts", "segment29.ts"}) {
		t.Fatalf("the present begins with %v", files)
	}
	if s := string(body); !strings.Contains(s, "#EXT-X-MEDIA-SEQUENCE:0\n") || !strings.Contains(s, "#EXT-X-PROGRAM-DATE-TIME:2027-01-15T08:00:54.000Z\n") || strings.Contains(s, "token") {
		t.Fatalf("playlist:\n%s", s)
	}

	// The past comes bit by bit, so that a player starting near the end of the
	// playlist starts at its beginning.
	past := beginning{wanted: 11}
	if files := listed(l.playlist(&past, now)); !slices.Equal(files, []string{"segment5.ts", "segment6.ts", "segment7.ts"}) {
		t.Fatalf("11 s begins with %v", files)
	}
	if files := listed(l.playlist(&past, now.Add(time.Second))); len(files) != 8 || files[0] != "segment5.ts" {
		t.Fatalf("a second later: %v", files)
	}
	if files := listed(l.playlist(&past, now.Add(time.Minute))); files[len(files)-1] != "segment29.ts" {
		t.Fatalf("a minute later: %v", files)
	}

	// Segments that leave the window are counted.
	l.note(coreList(8, 30), now.Add(16*time.Second))
	body = l.playlist(&past, now.Add(16*time.Second))
	if files := listed(body); files[0] != "segment8.ts" || !strings.Contains(string(body), "#EXT-X-MEDIA-SEQUENCE:3\n") {
		t.Fatalf("after the window moved:\n%.200s", body)
	}

	for _, wanted := range []float64{1e6, 75.9} { // beyond the newest: the newest
		b := beginning{wanted: wanted}
		if files := listed(l.playlist(&b, now)); !slices.Equal(files, []string{"segment37.ts"}) {
			t.Fatalf("%v s begins with %v", wanted, files)
		}
	}
}

func TestLiveGoesOnAfterANewStream(t *testing.T) {
	tuned := time.Unix(1_800_000_000, 0)
	l := &live{}
	l.note(coreList(0, 10), tuned.Add(20*time.Second))
	b := beginning{wanted: 10}
	l.playlist(&b, tuned.Add(20*time.Second))

	l.cut = true
	l.note("#EXTM3U\n", tuned.Add(300*time.Second))
	if _, _, to := l.recorded(); to != 20 {
		t.Fatal("what was recorded stays until there is something new")
	}
	l.note(coreList(0, 2), tuned.Add(304*time.Second))
	began, from, to := l.recorded()
	if !began.Equal(tuned) || from != 300 || to != 304 {
		t.Fatalf("recorded %v, %v to %v", began, from, to)
	}
	body := string(l.playlist(&b, tuned.Add(304*time.Second)))
	// Segments 5 to 9 are gone and the new ones are 10 and 11.
	if !strings.Contains(body, "#EXT-X-MEDIA-SEQUENCE:5\n#EXT-X-DISCONTINUITY-SEQUENCE:1\n") || !slices.Equal(listed([]byte(body)), []string{"segment0.ts", "segment1.ts"}) {
		t.Fatalf("playlist:\n%s", body)
	}
	// It counts on when more of the new stream has gone.
	l.note(coreList(5, 3), tuned.Add(316*time.Second))
	if body := string(l.playlist(&b, tuned.Add(316*time.Second))); !strings.Contains(body, "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") {
		t.Fatalf("later:\n%s", body)
	}
	fresh := beginning{wanted: -1}
	if body := string(l.playlist(&fresh, tuned.Add(316*time.Second))); strings.Contains(body, "DISCONTINUITY") {
		t.Fatalf("begun after it:\n%s", body)
	}
}

// The source's DVR window comes again with every new stream.
func TestANewStreamDoesNotRepeatTheWindow(t *testing.T) {
	tuned := time.Unix(1_800_000_000, 0)
	l := &live{}
	l.note(coreList(0, 300), tuned) // ten minutes from before the tune
	began, _, _ := l.recorded()
	b := beginning{wanted: -1}
	l.playlist(&b, tuned)

	l.note(coreList(0, 350), tuned.Add(100*time.Second))
	l.cut = true // it broke; the window holds the 20 seconds since
	l.note(coreList(0, 300), tuned.Add(120*time.Second))
	if again, from, to := l.recorded(); !again.Equal(began) || from != 700 || to != 720 {
		t.Fatalf("recorded %v, %v to %v; it began %v", again, from, to, began)
	}
	want := "#EXT-X-MEDIA-SEQUENCE:53\n#EXT-X-DISCONTINUITY-SEQUENCE:1\n"
	if body := string(l.playlist(&b, tuned.Add(120*time.Second))); !strings.Contains(body, want) || listed([]byte(body))[0] != "segment290.ts" {
		t.Fatalf("playlist:\n%s", body)
	}
	l.note(coreList(2, 300), tuned.Add(124*time.Second))
	if _, from, to := l.recorded(); from != 700 || to != 724 || len(l.list) != 12 {
		t.Fatalf("later: %v to %v in %d", from, to, len(l.list))
	}
}

// channel is liveCore with a stream that can break.
type channel struct {
	mu     sync.Mutex
	state  string // "", "ended", "never" (no picture came), "away" (no stream at all)
	source string // the state a new stream has
	made   int
	ended  int
}

func (c *channel) set(state, source string) {
	c.mu.Lock()
	c.state, c.source = state, source
	c.mu.Unlock()
}

func (c *channel) streams() int { c.mu.Lock(); defer c.mu.Unlock(); return c.made }

func breakable(t *testing.T, s *testServer) *channel {
	liveCore(t, s)
	c := &channel{}
	s.core.handle("GET /videos/"+channelGUID+"/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.source == "away" {
			http.Error(w, "away", http.StatusServiceUnavailable)
			return
		}
		c.state = c.source
		c.made++
		http.Redirect(w, r, "/videos/"+channelGUID+"/hls/h1/stream.m3u8?token=secret", http.StatusFound)
	})
	s.core.handle("GET /videos/"+channelGUID+"/hls/h1/stream.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch c.state {
		case "never":
			http.Error(w, "live stream failed", http.StatusBadGateway)
			return
		case "ended":
			w.Header().Set("X-Live-Ended", "true")
		}
		fmt.Fprint(w, coreList(0, 10))
	})
	s.core.handle("DELETE /videos/activeencodings", func(w http.ResponseWriter, _ *http.Request) {
		c.mu.Lock()
		c.ended++
		c.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	return c
}

// watchChannel tunes the channel and starts to play it.
func (s *testServer) watchChannel() (l *live, playlist, timeline string) {
	const session = "X-Plex-Session-Identifier=tv1"
	path := s.tree("POST", "/livetv/dvrs/1/channels/"+text(s.ids.num(channelGUID))+"/tune?"+session).child("MediaSubscription").child("MediaGrabOperation").child("Metadata").str("key")
	q := "path=" + url.QueryEscape(path) + "&protocol=hls&session=c1&" + session
	playlist = universal + listed(s.get("GET", universal+"start.m3u8?"+q).Body.Bytes())[0]
	s.get("GET", playlist)
	for _, l = range s.lives.all {
	}
	return l, playlist, "/:/timeline?key=" + url.QueryEscape(path) + "&" + session
}

// pass lets time go by for a live session.
func (l *live) pass(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.began, l.retry = l.began.Add(-d), l.retry.Add(-d)
	if !l.seenBy.IsZero() {
		l.seenBy = l.seenBy.Add(-d)
	}
}

func TestABrokenChannelIsTunedAgain(t *testing.T) {
	s := newTestServer(t)
	c := breakable(t, s)
	l, playlist, timeline := s.watchChannel()
	c.set("ended", "")
	// Not while it is paused, whoever asks.
	s.get("GET", timeline+"&time=1000&state=paused")
	if s.get("GET", playlist); c.streams() != 1 {
		t.Fatal("a paused channel was tuned again")
	}
	l.pass(30 * time.Second)
	// The player and the timeline ask at the same time: one new stream.
	var asking sync.WaitGroup
	for _, url := range []string{playlist, timeline + "&time=1000&state=playing", playlist, timeline + "&time=1000&state=playing"} {
		asking.Add(1)
		go func() {
			defer asking.Done()
			s.get("GET", url)
		}()
	}
	asking.Wait()
	if n := c.streams(); n != 2 || c.ended != 1 {
		t.Fatalf("%d streams, %d ended", n, c.ended)
	}
	if body := s.get("GET", playlist).Body.String(); !strings.Contains(body, "#EXT-X-DISCONTINUITY") {
		t.Fatalf("playlist:\n%s", body)
	}
}

// Who is behind sees what is left first.
func TestTheRestOfABrokenChannelIsSeenFirst(t *testing.T) {
	s := newTestServer(t)
	c := breakable(t, s)
	l, playlist, timeline := s.watchChannel()
	p := s.plays.all[0]
	p.mu.Lock()
	p.begin.start = 0 // 20 seconds behind
	p.mu.Unlock()
	s.get("GET", timeline+"&time=1000&state=playing")
	c.set("ended", "")
	if s.get("GET", playlist); c.streams() != 1 {
		t.Fatal("the rest is gone")
	}
	l.pass(14 * time.Second) // also if the app's time stands still
	if s.get("GET", playlist); c.streams() != 2 {
		t.Fatal("it is never tuned again")
	}
}

// Going back in a stream that has ended, or starting there, loses nothing.
func TestGoingBackInABrokenChannel(t *testing.T) {
	now := time.Now()
	s := newTestServer(t)
	l := &live{caller: who(httptestRequest(s, "/"))}
	l.note(coreList(0, 300), now) // ten minutes
	p := s.plays.open(visitor{l.caller, entry{profile: l.caller.Profile.ID, session: "plex-" + l.caller.Profile.ID}}, "c1")
	for _, c := range []struct {
		what   string
		state  string
		begin  beginning
		offset int64
		after  time.Duration
		want   bool
	}{
		{"near the end", "playing", beginning{set: true, start: 550}, 1000, 0, true},
		{"back to the start", "playing", beginning{set: true}, 100_000, time.Second, true},
		{"later there", "playing", beginning{set: true}, 150_000, 51 * time.Second, true},
		{"the end", "playing", beginning{set: true}, 596_000, 52 * time.Second, false},
		{"a start in the past", "", beginning{wanted: 250}, 0, 53 * time.Second, true},
		{"the same, placed", "", beginning{set: true, wanted: 250, start: 250, at: now.Add(53 * time.Second)}, 0, 54 * time.Second, true},
		{"the same, much later", "", beginning{set: true, wanted: 250, start: 250, at: now.Add(53 * time.Second)}, 0, 600 * time.Second, false},
		{"a start at the present", "", beginning{wanted: -1}, 0, 601 * time.Second, false},
	} {
		p.mu.Lock()
		p.live, p.state, p.begin, p.offset = l, c.state, c.begin, c.offset
		p.mu.Unlock()
		if got := s.watching(l, now.Add(c.after)); got != c.want {
			t.Errorf("%s: %v", c.what, got)
		}
	}
}

// The source is often still away when a stream has just been given up.
func TestABrokenChannelIsTriedUntilItIsBack(t *testing.T) {
	for _, source := range []string{"away", "never"} {
		s := newTestServer(t)
		c := breakable(t, s)
		l, playlist, _ := s.watchChannel()
		c.set("ended", source)
		s.get("GET", playlist)
		tried := s.core.asked("POST /items/" + channelGUID + "/playbackinfo")
		for range 3 {
			if w := s.get("GET", playlist); w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: %d", source, w.Code)
			}
		}
		if n := s.core.asked("POST /items/" + channelGUID + "/playbackinfo"); n != tried {
			t.Errorf("%s: %d more tries at once", source, n-tried)
		}
		for range 3 {
			l.pass(time.Minute)
			s.get("GET", playlist)
		}
		if l.tries < 4 {
			t.Errorf("%s: tried %d times", source, l.tries)
		}
		c.set(c.state, "")
		l.pass(time.Minute)
		if w := s.get("GET", playlist); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXT-X-DISCONTINUITY") || l.tries != 0 {
			t.Errorf("%s: back, but %d %s", source, w.Code, w.Body)
		}
	}
}

func TestAbandonedSessionsEnd(t *testing.T) {
	ls, ended := newLives(), 0
	ls.ended = func(*live) { ended++ }
	old, used := &live{id: "old", touched: time.Now().Add(-2 * liveIdle)}, &live{id: "used", touched: time.Now()}
	ls.add(old)
	ls.add(used)
	if ls.next == nil {
		t.Fatal("nobody looks for them")
	}
	ls.next.Stop()
	if ls.sweep(); ended != 1 || len(ls.all) != 1 || ls.next == nil {
		t.Fatalf("%d ended, %d left", ended, len(ls.all))
	}
	ls.next.Stop()
	used.touched = old.touched
	if ls.sweep(); ended != 2 || ls.next != nil {
		t.Fatalf("%d ended", ended)
	}
}

// liveCore is a core with one channel.
func liveCore(t *testing.T, s *testServer) {
	segments := 10
	s.core.answer("GET /items/"+channelGUID, dto.BaseItemDto{ID: channelGUID, Name: "Lab", Type: dto.KindTvChannel})
	s.core.answer("GET /items/"+filmGUID, dto.BaseItemDto{ID: filmGUID, Name: "Film", Type: dto.KindMovie})
	s.core.answer("POST /items/"+channelGUID+"/playbackinfo", dto.PlaybackInfoResponse{PlaySessionID: "core1",
		MediaSources: []dto.MediaSourceInfo{{ID: "src", TranscodingURL: "/videos/" + channelGUID + "/master.m3u8?PlaySessionId=core1"}}})
	s.core.handle("GET /videos/"+channelGUID+"/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/videos/"+channelGUID+"/hls/h1/stream.m3u8?token=secret", http.StatusFound)
	})
	s.core.handle("GET /videos/"+channelGUID+"/hls/h1/stream.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, coreList(0, segments))
	})
	s.core.handle("GET /videos/"+channelGUID+"/hls/h1/segment7.ts", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "picture") })
	for _, path := range []string{"POST /sessions/playing", "POST /sessions/playing/progress", "POST /sessions/playing/stopped", "DELETE /videos/activeencodings"} {
		s.core.handle(path, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
}

func TestLiveSession(t *testing.T) {
	s := newTestServer(t)
	liveCore(t, s)
	key := text(s.ids.num(channelGUID))
	const session = "X-Plex-Session-Identifier=tv1"

	for _, bad := range []string{"nope", "12", text(s.ids.num(filmGUID))} {
		if a := s.tree("POST", "/livetv/dvrs/1/channels/"+bad+"/tune?"+session); a.str("status") != "-1" || a.str("message") == "" {
			t.Fatalf("tuning %s: %v", bad, a.attrs)
		}
	}

	begins := time.Now().Add(-20 * time.Minute).Truncate(time.Second)
	ends := begins.Add(time.Hour)
	s.core.answer("GET /livetv/programs", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{{ID: "prog1", Name: "News", ChannelID: channelGUID,
		StartDate: &begins, EndDate: &ends}}})
	sub := s.tree("POST", "/livetv/dvrs/1/channels/"+key+"/tune?"+session).child("MediaSubscription")
	op := sub.child("MediaGrabOperation")
	item := op.child("Metadata")
	path := item.str("key")
	if !strings.HasPrefix(path, "/livetv/sessions/") || item.str("live") != "true" || item.child("Media").child("Part") == nil {
		t.Fatalf("tuned: %v", item.attrs)
	}
	// Plex Web offers to watch from the programme's start when the recording
	// reaches back that far: it reads the recording from the item, the
	// programme's start from the item's times, and needs it on air in the
	// timeline.
	if rec := item.child("TranscodeSession"); rec == nil || rec.str("maxOffsetAvailable") == "" || rec.str("maxOffsetAvailable") == "0" {
		t.Fatalf("the tune does not tell what is recorded: %v", item.attrs)
	}
	if m := item.child("Media"); m.str("beginsAt") != strconv.FormatInt(begins.Unix(), 10) || m.str("endsAt") != strconv.FormatInt(ends.Unix(), 10) || m.str("onAir") != "true" {
		t.Fatalf("the tuned item's times: %v", m.attrs)
	}
	if on := sub.child("Timeline").child("Metadata").child("Media"); on == nil || on.str("onAir") != "true" || on.str("beginsAt") != strconv.FormatInt(begins.Unix(), 10) {
		t.Fatalf("the timeline lacks the programme on air")
	}

	q := "path=" + url.QueryEscape(path) + "&protocol=hls&hasMDE=1&directPlay=0&session=c1&" + session
	// The session converted a film with a subtitle in its segments before.
	film := s.tree("GET", universal+"decision?"+s.film(2, "aac")("subtitles=auto&session=c1&"+session))
	if box := film.child("Metadata").child("Media").str("container"); box != "mkv" {
		t.Fatalf("the film's segments: %s", box)
	}
	d := s.tree("GET", "/video/:/transcode/universal/decision?"+q)
	if d.str("generalDecisionCode") != "1001" || d.child("Metadata").child("Media").child("Part").str("decision") != "transcode" {
		t.Fatalf("decision: %v", d.attrs)
	}
	master := s.get("GET", "/video/:/transcode/universal/start.m3u8?"+q)
	variant := "/video/:/transcode/universal/" + listed(master.Body.Bytes())[0]
	s.anonymous = true // players send no token
	list := s.get("GET", variant)
	if files := listed(list.Body.Bytes()); !slices.Equal(files, []string{"segment7.ts", "segment8.ts", "segment9.ts"}) {
		t.Fatalf("playlist: %v", files)
	}
	if seg := s.get("GET", strings.Replace(variant, "index.m3u8", "segment7.ts", 1)); seg.Body.String() != "picture" {
		t.Fatalf("segment: %d %s", seg.Code, seg.Body)
	}
	s.anonymous = false

	a := s.tree("GET", "/:/timeline?key="+url.QueryEscape(path)+"&ratingKey="+item.str("ratingKey")+"&state=playing&time=1000&"+session)
	if buffer := a.child("CaptureBuffer"); buffer == nil || buffer.child("TranscodeSession").str("maxOffsetAvailable") != "20" {
		t.Fatalf("timeline: %v", a.attrs)
	}
	if now := s.tree("GET", "/status/sessions").child("Metadata"); now == nil || now.str("key") != path {
		t.Fatal("the channel is not among what is playing")
	}

	// Another profile neither sees nor ends the session.
	s.profile = "p2"
	if n := len(s.tree("GET", "/livetv/sessions").list("Metadata")); n != 0 {
		t.Fatalf("another profile sees %d sessions", n)
	}
	for _, call := range []string{"GET " + path, "DELETE /media/grabbers/operations/" + op.str("id"), "GET /:/timeline?state=stopped&key=" + url.QueryEscape(path)} {
		method, at, _ := strings.Cut(call, " ")
		if got := s.get(method, at); got.Code != http.StatusNotFound {
			t.Fatalf("another profile: %s answers %d", call, got.Code)
		}
	}
	s.profile = "p1"

	// Stopping a conversion keeps the recording, releasing the channel ends it.
	s.get("GET", "/video/:/transcode/universal/stop?session=c1&"+session)
	if s.core.asked("DELETE /videos/activeencodings") != 0 {
		t.Fatal("a stopped conversion ended the recording")
	}
	if got := s.get("DELETE", "/media/grabbers/operations/"+op.str("id")); got.Code != http.StatusOK || s.core.asked("DELETE /videos/activeencodings") != 1 {
		t.Fatalf("release: %d, core asked %d times", got.Code, s.core.asked("DELETE /videos/activeencodings"))
	}
	if n := len(s.tree("GET", "/livetv/sessions").list("Metadata")); n != 0 {
		t.Fatal("a released channel is still listed")
	}
	s.anonymous = true
	if got := s.get("GET", variant); got.Code != http.StatusNotFound {
		t.Fatalf("its playlist answers %d", got.Code)
	}
}

func TestTuningAgainGivesTheTunerBack(t *testing.T) {
	s := newTestServer(t)
	liveCore(t, s)
	tune := "/livetv/dvrs/1/channels/" + text(s.ids.num(channelGUID)) + "/tune?X-Plex-Session-Identifier="
	s.get("POST", tune+"tv1")
	s.get("POST", tune+"tv1")
	if n := s.core.asked("DELETE /videos/activeencodings"); n != 1 {
		t.Fatalf("the old stream was ended %d times", n)
	}
	s.get("POST", tune+"tv2")
	if n := len(s.tree("GET", "/livetv/sessions").list("Metadata")); n != 2 {
		t.Fatalf("%d sessions", n)
	}
}

// Plex Web refuses a tune whose answer names no activity, and follows the
// activity by its notifications.
func TestTuneNamesItsActivity(t *testing.T) {
	s := newTestServer(t)
	liveCore(t, s)
	heard, leave := s.events.listen(s.Server, "p1")
	defer leave()
	next := func(want string) map[string]any {
		t.Helper()
		select {
		case n := <-heard.out:
			var body struct {
				ActivityNotification []map[string]any
			}
			if n.kind != "activity" || json.Unmarshal(n.body, &body) != nil || len(body.ActivityNotification) != 1 || body.ActivityNotification[0]["event"] != want {
				t.Fatalf("%s: %s %s", want, n.kind, n.body)
			}
			return body.ActivityNotification[0]
		case <-time.After(time.Second):
			t.Fatalf("no %s activity", want)
		}
		return nil
	}

	r := httptest.NewRequest("POST", "/livetv/dvrs/1/channels/"+text(s.ids.num(channelGUID))+"/tune?X-Plex-Session-Identifier=tv1", nil)
	r.Header.Set("X-Plex-Token", "plex-p1")
	r.Header.Set("X-Plex-Client-Identifier", "device-p1")
	r.Header.Set("Origin", "https://app.plex.tv")
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	id := w.Header().Get("X-Plex-Activity")
	if id == "" || !strings.Contains(strings.Join(w.Header().Values("Access-Control-Expose-Headers"), ","), "X-Plex-Activity") {
		t.Fatalf("tune answer headers: %v", w.Header())
	}
	started := next("started")
	activity, _ := started["Activity"].(map[string]any)
	if started["uuid"] != id || activity["type"] != "grabber.grab" || activity["uuid"] != id {
		t.Fatalf("started: %v", started)
	}

	var tuned struct{ MediaContainer map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &tuned); err != nil {
		t.Fatal(err)
	}
	sub := (&answer{tuned.MediaContainer}).child("MediaSubscription")
	op := sub.child("MediaGrabOperation")

	// Without notifications Plex Web looks for the activity in the list, and
	// it reads the subscription again by its key.
	if a := s.tree("GET", "/activities").child("Activity"); a == nil || a.str("uuid") != id || a.child("Context").str("subscriptionID") != sub.str("key") {
		t.Fatalf("activities: %v", a)
	}
	if again := s.tree("GET", "/media/subscriptions/"+sub.str("key")).child("MediaSubscription"); again == nil || again.child("MediaGrabOperation").str("id") != op.str("id") {
		t.Fatal("the subscription cannot be read again")
	}
	s.profile = "p2"
	if s.tree("GET", "/activities").child("Activity") != nil || s.get("GET", "/media/subscriptions/"+sub.str("key")).Code != http.StatusNotFound {
		t.Fatal("another profile sees the session")
	}
	s.profile = "p1"

	s.get("DELETE", "/media/grabbers/operations/"+op.str("id"))
	if ended := next("ended"); ended["uuid"] != id {
		t.Fatalf("ended: %v", ended)
	}
	if s.tree("GET", "/activities").child("Activity") != nil || s.get("GET", "/media/subscriptions/"+sub.str("key")).Code != http.StatusNotFound {
		t.Fatal("a released session is still an activity")
	}
}

func TestGridQuery(t *testing.T) {
	s := newTestServer(t)
	now := time.Unix(1_800_000_000, 0)
	channel := text(s.ids.num(channelGUID))
	for query, want := range map[string]map[string]string{
		"": {"MinEndDate": "2027-01-15T08:00:01Z", "MaxStartDate": "2027-01-15T20:00:00Z", "IsMovie": "", "ChannelIds": ""},
		"endsAt%3E=1800003600&beginsAt%3C=1800007200": {"MinEndDate": "2027-01-15T09:00:01Z", "MaxStartDate": "2027-01-15T10:00:00Z"},
		"beginsAt%3E=now&type=1":                      {"MinStartDate": "2027-01-15T08:00:00Z", "IsMovie": "true"},
		"beginsAt%3C=now&endsAt%3E=now":               {"MinEndDate": "2027-01-15T08:00:01Z", "MaxStartDate": "2027-01-15T08:00:01Z"},
		"type=4":                                      {"IsMovie": "false"},
		"type=1,4":                                    {"IsMovie": ""},
		"channelGridKey=" + channel:                   {"ChannelIds": channelGUID},
	} {
		got, ok := s.gridQuery(httptest.NewRequest("GET", "/grid?"+query, nil), now)
		if !ok {
			t.Errorf("%s: refused", query)
		}
		for k, v := range want {
			if got.Get(k) != v {
				t.Errorf("%s: %s is %q, want %q", query, k, got.Get(k), v)
			}
		}
	}
	if _, ok := s.gridQuery(httptest.NewRequest("GET", "/grid?channelGridKey=99", nil), now); ok {
		t.Error("an unknown channel has programmes")
	}
}
