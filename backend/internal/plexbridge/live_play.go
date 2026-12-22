package plexbridge

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// liveTimeline keeps a live session going and answers with what can be played.
func (s *Server) liveTimeline(w http.ResponseWriter, r *http.Request, l *live) {
	state := param(r, "state")
	at, _ := strconv.ParseInt(param(r, "time"), 10, 64)
	p := s.plays.match(who(r), l.plays)
	path := "/sessions/playing/progress"
	if p != nil {
		p.mu.Lock()
		if p.state == "" {
			path = "/sessions/playing"
		}
		p.state, p.touched, p.address, p.client, p.offset = state, time.Now(), hostOf(r), clientOf(r), at
		p.mu.Unlock()
		s.events.playing(s, p)
	}
	if state == "stopped" {
		path = "/sessions/playing/stopped"
	}
	id, _, _ := l.core()
	_ = s.core(r, http.MethodPost, path, nil, map[string]any{"ItemId": l.channel.ID, "PlaySessionId": id, "IsPaused": state == "paused", "CanSeek": true, "PositionTicks": at * 10000}, nil)
	c := container().set("playbackState", "ignore").set("skipCount", 0).set("viewCount", 0).set("viewOffset", -1)
	if state == "stopped" {
		s.release(r, l)
		reply(w, r, c.set("size", 0))
		return
	}
	if err := s.refresh(r, l); err != nil {
		failWith(w, err)
		return
	}
	if p != nil {
		p.mu.Lock()
		begin := p.begin
		p.mu.Unlock()
		if begin.set {
			began, _, to := l.recorded()
			c.add(s.transcodeNode(p).set("context", "streaming").set("timeStamp", stamp(began.Add(seconds(begin.start)))).
				set("maxOffsetAvailable", to-begin.start).set("minOffsetAvailable", 0))
		}
	}
	reply(w, r, c.add(el("CaptureBuffer").set("size", 1).add(l.recorder()).one()))
}

// awaitRecording waits a little for the core's first segments, so that the
// tune's answer says how far back the recording reaches: with the source's
// DVR window (the core's timeshift backlog) that is before the tune, and Plex
// Web offers to watch the programme from its start.
func (s *Server) awaitRecording(r *http.Request, l *live) {
	for wait := 0; wait < 12; wait++ {
		if s.refresh(r, l) != nil {
			return
		}
		if _, _, to := l.recorded(); to > 0 {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// --- conversion --------------------------------------------------------------

// beginning is where a conversion begins in the recording.
type beginning struct {
	wanted float64 // seconds; negative: the present
	set    bool    // the fields below are known
	number int
	start  float64
	cuts   int // discontinuities before it
	at     time.Time
}

// liveDelay is how many seconds behind the newest picture a conversion of the
// present begins: a player needs some segments to start.
const liveDelay = 6

// decideLive opens the conversion of a live session.
func (s *Server) decideLive(r *http.Request, l *live, w wish) *play {
	p := s.plays.open(visitorOf(r), w.session)
	l.stream.mu.Lock()
	source, id := l.stream.source, l.stream.coreID
	l.stream.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live != l {
		p.state = "" // what was reported is about something else
	}
	p.live, p.item, p.part, p.source, p.coreID, p.stream, p.text = l, l.channel, "", source, id, "", nil
	p.verdict = verdict{code: 3000, text: "App cannot direct play this item. Direct play is disabled.", videoCodec: "h264", audioCodec: "aac"}
	p.wish, p.touched = w, time.Now()
	return p
}

func (s *Server) sendLiveDecision(w http.ResponseWriter, r *http.Request, p *play, l *live) {
	const converted = "Direct play not available; Conversion OK."
	n := s.liveNode(l)
	markLive(n)
	v, _, _ := p.chosen()
	reply(w, r, container().set("directPlayDecisionCode", v.code).set("directPlayDecisionText", v.text).
		set("generalDecisionCode", 1001).set("generalDecisionText", converted).opt("resourceSession", p.caller.DeviceID).
		set("transcodeDecisionCode", 1001).set("transcodeDecisionText", converted).add(n))
}

// markLive says that a live item is converted.
func markLive(n *node) {
	for _, m := range n.all("Media") {
		m.set("selected", true)
		for _, part := range m.all("Part") {
			part.set("selected", true).set("decision", "transcode").unset("key")
			for _, st := range part.all("Stream") {
				st.set("decision", "transcode").set("location", "segments-av")
			}
		}
	}
}

// startLive answers a start request. The playlist itself is made when it is
// loaded. again: the player asks once more and goes on where it is.
func (s *Server) startLive(w http.ResponseWriter, r *http.Request, p *play, again bool) {
	_, wish, l := p.chosen()
	_, base, _ := l.core()
	p.mu.Lock()
	film := ""
	if !again {
		p.begin, p.offset = beginning{wanted: -1}, 0
		if param(r, "offset") != "" {
			p.begin.wanted = wish.offset
		}
		film = p.runID // what the session played before
		p.halt()
	}
	p.base = base
	p.mu.Unlock()
	s.endCore(r, p, film)
	if wish.protocol == "dash" {
		s.sendLiveManifest(w, r, p, l)
		return
	}
	sendPlaylist(w, r, fmt.Appendf(nil, "#EXTM3U\n#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=%d\nsession/%s/%s/index.m3u8\n", p.peak(), url.PathEscape(p.session), p.secret))
}

// sendLive sends a conversion's playlist. Right after the tune it waits for
// the first segment.
func (s *Server) sendLive(w http.ResponseWriter, r *http.Request, p *play, l *live) {
	for wait := 0; wait < 40; wait++ {
		if err := s.refresh(r, l); err != nil {
			failWith(w, err)
			return
		}
		id, base, _ := l.core()
		p.mu.Lock()
		p.coreID, p.base = id, base
		body := l.playlist(&p.begin, time.Now())
		p.mu.Unlock()
		if body != nil {
			sendPlaylist(w, r, body)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
	fail(w, http.StatusServiceUnavailable)
}

// place finds the segment a conversion begins with, once: the one with the
// wanted time, or for the present the one some seconds before the newest end.
func (b *beginning) place(list []piece, now time.Time) {
	if b.set || len(list) == 0 {
		return
	}
	newest := list[len(list)-1]
	from := b.wanted
	if from < 0 {
		from = max(newest.end()-liveDelay, 0)
	}
	first := newest
	for _, p := range list {
		if p.end() > from {
			first = p
			break
		}
	}
	b.set, b.number, b.start, b.cuts, b.at = true, first.number, first.start, first.cuts, now
}

// playlist lists the recording from a conversion's beginning on. A conversion
// of the past is listed bit by bit, as if it were being made: players start
// live playlists near their end.
func (l *live) playlist(b *beginning, now time.Time) []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.list) == 0 {
		return nil
	}
	b.place(l.list, now)
	shown := b.start + liveDelay + 10*now.Sub(b.at).Seconds()
	date := func(p piece) string { return l.began.Add(seconds(p.start)).UTC().Format("2006-01-02T15:04:05.000Z") }
	var body strings.Builder
	target, n, gone, cuts := 1.0, 0, 0, 0
	for _, p := range l.list {
		if p.number < b.number || n > 0 && p.start >= shown {
			continue
		}
		if n == 0 {
			gone, cuts = p.number-b.number, p.cuts-b.cuts
		} else if p.discontinued {
			body.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if n == 0 || p.discontinued {
			fmt.Fprintf(&body, "#EXT-X-PROGRAM-DATE-TIME:%s\n", date(p))
		}
		fmt.Fprintf(&body, "#EXTINF:%.6f,\n%s\n", p.dur, p.file)
		target = max(target, p.dur)
		n++
	}
	if n == 0 {
		return nil
	}
	head := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:4\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", int(target+0.999), gone)
	if cuts > 0 {
		head += fmt.Sprintf("#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", cuts)
	}
	if b.wanted >= 0 {
		head += "#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n"
	}
	return []byte(head + body.String())
}
