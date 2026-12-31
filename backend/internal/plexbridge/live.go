package plexbridge

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
)

// Watching live TV. An app tunes a channel and gets a live session: the server
// records the channel from then on. What it plays is a conversion of that
// session, which begins at the present or, with an offset, in what has been
// recorded. Here the core's live stream is the recording, and a conversion is
// a playlist that begins somewhere in it.

// live is one tuned channel of one client.
type live struct {
	id       string
	session  string // X-Plex-Session-Identifier of the tune request
	activity string // the recording as an activity (X-Plex-Activity)
	caller   jellyfinbridge.Caller
	channel  dto.BaseItemDto
	airing   *dto.BaseItemDto // the programme on at the tune, if the guide knows it
	created  time.Time
	stream   *play // the core's stream

	reading chan struct{} // holds one: the requests of an app read the recording one after the other

	mu      sync.Mutex
	began   time.Time // when the recording's first picture was sent
	list    []piece   // the recorded segments still there, oldest first
	inits   liveInits // for DASH (live_dash.go)
	touched time.Time
	over    bool // released

	// The core's stream may be started anew (retune). Its numbers count from 0
	// again then.
	run    int           // which stream it is
	cut    bool          // nothing of it is in the list yet
	first  int           // its first segment that was new
	shift  int           // added to its numbers
	tries  int           // new streams since the last new segment
	retry  time.Time     // not before
	seenBy time.Time     // when the app will have seen the rest of an ended stream
	seenAt time.Duration // where it was at the last look
}

// piece is a recorded segment. Times are seconds since the recording began.
type piece struct {
	number       int
	start, dur   float64
	file         string
	discontinued bool
	cuts         int // discontinuities up to here
}

func (p piece) end() float64 { return p.start + p.dur }

// liveIdle is how long a live session is kept after the last request. The core
// ends its stream sooner, and gets it back when the app does.
const liveIdle = 15 * time.Minute

type lives struct {
	mu    sync.Mutex
	all   map[string]*live
	ended func(*live) // told of every session that ends
	next  *time.Timer // looks for abandoned ones
}

func newLives() *lives { return &lives{all: map[string]*live{}} }

func (ls *lives) add(l *live) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.all[l.id] = l
	if ls.next == nil {
		ls.next = time.AfterFunc(liveIdle, ls.sweep)
	}
}

// sweep ends the sessions apps have left without a word.
func (ls *lives) sweep() {
	var gone []*live
	ls.mu.Lock()
	for id, l := range ls.all {
		l.mu.Lock()
		idle := time.Since(l.touched)
		l.mu.Unlock()
		if idle > liveIdle {
			delete(ls.all, id)
			gone = append(gone, l)
		}
	}
	if ls.next = nil; len(ls.all) > 0 {
		ls.next = time.AfterFunc(liveIdle/3, ls.sweep)
	}
	ls.mu.Unlock()
	for _, l := range gone {
		ls.end(l)
	}
}

func (ls *lives) remove(l *live) {
	ls.mu.Lock()
	_, had := ls.all[l.id]
	delete(ls.all, l.id)
	ls.mu.Unlock()
	if had {
		ls.end(l)
	}
}

func (ls *lives) end(l *live) {
	if ls.ended != nil {
		ls.ended(l)
	}
}

// find returns a live session of the profile that ok accepts.
func (ls *lives) find(c jellyfinbridge.Caller, ok func(*live) bool) *live {
	for _, l := range ls.of(c) {
		if ok(l) {
			return l
		}
	}
	return nil
}

// of lists the profile's live sessions.
func (ls *lives) of(c jellyfinbridge.Caller) []*live {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	var out []*live
	for _, l := range ls.all {
		if l.caller.Profile.ID == c.Profile.ID {
			out = append(out, l)
		}
	}
	return out
}

const livePath = "/livetv/sessions/"

func (l *live) key() string { return livePath + l.id }

// operation names the recording behind the session.
func (l *live) operation(s *Server) string { return s.channelKey(l.channel) + "-" + l.session }

// liveAt finds the live session a path names.
func (s *Server) liveAt(r *http.Request, path string) *live {
	_, id, ok := strings.Cut(path, livePath)
	if !ok {
		return nil
	}
	if i := strings.IndexAny(id, "/?"); i >= 0 {
		id = id[:i]
	}
	l := s.lives.find(who(r), func(l *live) bool { return l.id == id })
	if l != nil {
		l.touch()
	}
	return l
}

func (l *live) touch() {
	l.mu.Lock()
	l.touched = time.Now()
	l.mu.Unlock()
}

// handleTune starts a live session. A channel that cannot be received is told
// in the answer, not by its status.
func (s *Server) handleTune(w http.ResponseWriter, r *http.Request) {
	refused := func() {
		reply(w, r, container().set("size", 0).set("message", "Could not tune channel. Please check your tuner or antenna.").set("status", -1))
	}
	guid, ok := s.guid(pathVar(r, "channel"))
	if !ok {
		refused()
		return
	}
	channel, err := s.item(r, guid)
	if err != nil || channel.Type != dto.KindTvChannel {
		refused()
		return
	}
	session := param(r, "X-Plex-Session-Identifier")
	if session == "" {
		session = randomHex(12)
	}
	// Switching channels within a session gives the old one's tuner back first.
	if old := s.lives.find(who(r), func(l *live) bool { return l.session == session }); old != nil {
		s.release(r, old)
	}
	now := time.Now()
	l := &live{id: uuid(), session: session, activity: uuid(), caller: who(r), channel: channel, airing: s.airingNow(r, channel.ID, now), created: now, touched: now,
		reading: make(chan struct{}, 1)}
	l.stream = &play{session: session, caller: l.caller, item: channel}
	if err := s.receive(r, l); err != nil {
		refused()
		return
	}
	s.awaitRecording(r, l)
	s.lives.add(l)
	s.grabActivity(l, "started")
	// Plex Web gives up on a tune without the activity ("No activity").
	w.Header().Set("X-Plex-Activity", l.activity)
	w.Header().Add("Access-Control-Expose-Headers", "X-Plex-Activity")
	reply(w, r, container().add(s.subscriptionNode(r, l)))
}

// subscriptionNode is what a live session is recorded by. Plex Web reads it
// again by its key. Its timeline is what is on: Plex Web needs the programme
// on air in it once the recording is known.
func (s *Server) subscriptionNode(r *http.Request, l *live) *node {
	on := s.liveNode(l)
	if l.airing != nil {
		on = s.programmeNode(r, *l.airing)
	}
	return el("MediaSubscription").set("key", text(s.ids.brief("live:"+l.id))).set("type", 4).set("createdAt", l.created.Unix()).
		set("title", "This Episode").set("airingsType", "New Airings Only").set("channelIdentifier", s.channelKey(l.channel)).
		add(s.operationNode(l), el("Timeline").add(on).one(), el("AlsoAiring").one())
}

func (s *Server) handleSubscription(w http.ResponseWriter, r *http.Request) {
	id := pathVar(r, "id")
	l := s.lives.find(who(r), func(l *live) bool { return text(s.ids.brief("live:"+l.id)) == id })
	if l == nil {
		fail(w, http.StatusNotFound)
		return
	}
	l.touch()
	reply(w, r, container().add(s.subscriptionNode(r, l)))
}

// handleActivities lists what the server is doing for the profile: the
// recordings behind its live sessions.
func (s *Server) handleActivities(w http.ResponseWriter, r *http.Request) {
	c := container()
	for _, l := range s.lives.of(who(r)) {
		a := s.activity(l, false)
		ctx, values := el("Context"), a["Context"].(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(values)) {
			ctx.set(k, values[k])
		}
		n := el("Activity")
		for _, k := range []string{"uuid", "type", "cancellable", "userID", "title", "subtitle", "progress"} {
			n.set(k, a[k])
		}
		c.add(n.add(ctx.one()))
	}
	reply(w, r, c.set("size", len(c.kids)))
}

// grabActivity announces a live session as the real server does its
// recording of the channel: an activity "grabber.grab" that starts with the
// tune and ends with the session. The tune's answer names it.
func (s *Server) grabActivity(l *live, event string) {
	s.events.tell(s, l.caller.Profile.ID, "activity", "ActivityNotification", map[string]any{"event": event, "uuid": l.activity, "Activity": s.activity(l, event == "ended")})
}

func (s *Server) activity(l *live, ended bool) map[string]any {
	progress, ctx := 0, map[string]any{"deviceID": dvrKey, "grabber": "tv.plex.grabbers.hdhomerun", "source": "provider://tv.plex.providers.epg.xmltv",
		"subscriptionID": text(s.ids.brief("live:" + l.id))}
	if ended {
		progress = 100
	} else {
		ctx["status"] = "inprogress"
	}
	return map[string]any{"uuid": l.activity, "type": "grabber.grab", "cancellable": true, "userID": 1, "title": "Recording", "subtitle": "Live TV - Session",
		"progress": progress, "Context": ctx}
}

func uuid() string {
	h := randomHex(16)
	return h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:]
}

// receive opens the core's stream of the session's channel.
func (s *Server) receive(r *http.Request, l *live) error {
	var info dto.PlaybackInfoResponse
	ask := map[string]any{"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": true, "EnableTranscoding": true}
	if err := s.core(r, http.MethodPost, "/items/"+l.channel.ID+"/playbackinfo", nil, ask, &info); err != nil {
		return err
	}
	if len(info.MediaSources) == 0 {
		return errNoVersion
	}
	p := l.stream
	p.mu.Lock()
	p.halt()
	p.source, p.coreID, p.stream = info.MediaSources[0], info.PlaySessionID, info.MediaSources[0].TranscodingURL
	p.mu.Unlock()
	return s.launch(r, p, false)
}

// core returns the core's play session and where its files are.
func (l *live) core() (id, base, file string) {
	l.stream.mu.Lock()
	defer l.stream.mu.Unlock()
	return l.stream.coreID, l.stream.base, l.stream.file
}

// release ends a live session and with it the core's stream.
func (s *Server) release(r *http.Request, l *live) {
	s.lives.remove(l)
	for p := s.plays.match(l.caller, l.plays); p != nil; p = s.plays.match(l.caller, l.plays) {
		s.plays.remove(p)
	}
	l.mu.Lock()
	l.over = true
	l.mu.Unlock()
	id, _, _ := l.core()
	_ = s.core(r, http.MethodDelete, "/videos/activeencodings", url.Values{"PlaySessionId": {id}, "DeviceId": {l.caller.DeviceID}}, nil, nil)
}

// plays reports whether a playback is of this session (for plays.match).
func (l *live) plays(p *play) bool { return p.live == l }

func seconds(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// recorded returns the recording's begin and the range that can be played.
func (l *live) recorded() (began time.Time, from, to float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	began = l.began
	if began.IsZero() {
		began = l.created
	}
	if n := len(l.list); n > 0 {
		from, to = l.list[0].start, l.list[n-1].end()
	}
	return began, from, to
}
