package plexbridge

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Live TV for Plex in the browser, which plays it as DASH. The manifest is
// dynamic: it lists what is recorded from the conversion's beginning on (the
// present, or the offset asked for) and is asked for again every few seconds.
// Its segments are the recording's, split into picture and sound like a film's
// (dash.go), with their times moved onto the recording's clock counted from
// that beginning, so that a new stream of the core, which counts from 0 again,
// goes on where the old one ended. Plex Web plays from the manifest's start
// and seeks before it with a new conversion.

// universalPath is where conversions live. The live manifest names its files
// by absolute paths: it is asked for again at another address (Location).
const universalPath = "/video/:/transcode/universal/"

// liveInits are the init segments of a live session's tracks, for one stream
// of the core (run).
type liveInits struct {
	mu    sync.Mutex
	run   int // of the live session
	inits [2][]byte
}

// pieces returns what is recorded, and when the recording began.
func (l *live) pieces() ([]piece, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]piece(nil), l.list...), l.began
}

// pieceTime is a time in the recording in ms, as the manifest names it.
func pieceTime(f float64) int64 { return int64(f*1000 + 0.5) }

// sendLiveManifest answers start.mpd and its renewals. Right after the tune it
// waits for the first segments.
func (s *Server) sendLiveManifest(w http.ResponseWriter, r *http.Request, p *play, l *live) {
	var list []piece
	var began time.Time
	for wait := 0; ; wait++ {
		if err := s.refresh(r, l); err != nil {
			failWith(w, err)
			return
		}
		id, base, _ := l.core()
		p.mu.Lock()
		p.coreID, p.base = id, base
		p.mu.Unlock()
		if list, began = l.pieces(); len(list) >= 2 {
			break
		}
		if wait == 40 {
			fail(w, http.StatusServiceUnavailable)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
	var codecs [2]string
	for i := range codecs {
		init, err := s.liveInit(r, p, l, list[len(list)-1], i)
		if errors.Is(err, errNoTrack) && i == 1 {
			break // a channel without sound
		}
		if err != nil {
			s.refuse(w, err)
			return
		}
		codecs[i] = codecString(init)
	}
	p.mu.Lock()
	p.begin.place(list, time.Now()) // where the timeline reports the conversion to begin
	begin := p.begin
	p.mu.Unlock()
	for len(list) > 1 && list[0].number < begin.number {
		list = list[1:]
	}
	send(w, r, "application/dash+xml", liveManifest(p, list, began.Add(seconds(begin.start)), begin.start, codecs, time.Now()))
}

// liveManifest lists recorded segments as a dynamic DASH presentation that
// began at origin, the first one's time in the recording.
func liveManifest(p *play, list []piece, began time.Time, origin float64, codecs [2]string, now time.Time) []byte {
	iso := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
	base := universalPath + "session/" + url.PathEscape(p.session) + "/" + p.secret
	window := list[len(list)-1].end() - list[0].start
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" profiles="urn:mpeg:dash:profile:isoff-live:2011" type="dynamic" availabilityStartTime="%s" publishTime="%s" minimumUpdatePeriod="PT2S" timeShiftBufferDepth="PT%.3fS" suggestedPresentationDelay="PT%dS" minBufferTime="PT4S">
	<Location>%s/live.mpd</Location>
	<Period start="PT0S" id="0">
`, iso(began), iso(now), window, liveDelay, base)
	for i, kind := range []string{"video", "audio"} {
		if codecs[i] == "" {
			continue
		}
		fmt.Fprintf(&b, "\t\t<AdaptationSet segmentAlignment=\"true\" contentType=\"%s\">\n\t\t\t<SegmentTemplate timescale=\"1000\" initialization=\"%s/$RepresentationID$/header\" media=\"%s/$RepresentationID$/$Time$.m4s\">\n\t\t\t\t<SegmentTimeline>\n", kind, base, base)
		for _, s := range timeline(list, origin) {
			fmt.Fprintf(&b, "\t\t\t\t\t<S t=\"%d\" d=\"%d\"", s.t, s.d)
			if s.r > 0 {
				fmt.Fprintf(&b, " r=\"%d\"", s.r)
			}
			b.WriteString("/>\n")
		}
		b.WriteString("\t\t\t\t</SegmentTimeline>\n\t\t\t</SegmentTemplate>\n")
		fmt.Fprintf(&b, "\t\t\t<Representation id=\"%d\" mimeType=\"%s/mp4\" codecs=\"%s\"", i, kind, codecs[i])
		if kind == "video" {
			fmt.Fprintf(&b, " bandwidth=\"%d\"/>\n", p.peak())
		} else {
			b.WriteString(p.soundIn(false))
		}
		b.WriteString("\t\t</AdaptationSet>\n")
	}
	// The player's clock may differ from ours, which says what is live.
	fmt.Fprintf(&b, "\t</Period>\n\t<UTCTiming schemeIdUri=\"urn:mpeg:dash:utc:direct:2014\" value=\"%s\"/>\n</MPD>\n", iso(now))
	return b.Bytes()
}

// span is an entry of a manifest's segment timeline: r more segments of the
// same length follow the first.
type span struct {
	t, d int64
	r    int
}

// timeline lists the recording back to back: each segment begins where the one
// before ends, and the next one's start closes the gap after a new stream.
// Segments of equal length are one entry, which keeps hours of a source's DVR
// window (the core's timeshift backlog) small. Times count from origin.
func timeline(list []piece, origin float64) []span {
	var out []span
	o := pieceTime(origin)
	for n, pc := range list {
		t, end := pieceTime(pc.start)-o, pieceTime(pc.end())-o
		if n+1 < len(list) {
			end = pieceTime(list[n+1].start) - o
		}
		if k := len(out) - 1; k >= 0 && out[k].d == end-t && out[k].t+int64(out[k].r+1)*out[k].d == t {
			out[k].r++
			continue
		}
		out = append(out, span{t: t, d: end - t})
	}
	return out
}

// sendLiveSegment serves a track's init segment ("header") or the segment
// that begins at a time ("<ms>.m4s").
func (s *Server) sendLiveSegment(w http.ResponseWriter, r *http.Request, p *play, l *live, track int, file string) {
	l.touch()
	id, base, _ := l.core()
	p.mu.Lock()
	p.coreID, p.base = id, base
	origin := pieceTime(p.begin.start)
	p.mu.Unlock()
	list, _ := l.pieces()
	if len(list) == 0 {
		fail(w, http.StatusNotFound)
		return
	}
	var body []byte
	var err error
	if file == "header" {
		body, err = s.liveInit(r, p, l, list[len(list)-1], track)
	} else {
		at, perr := strconv.ParseInt(strings.TrimSuffix(file, ".m4s"), 10, 64)
		i := -1
		for n, pc := range list {
			if pieceTime(pc.start)-origin == at {
				i = n
			}
		}
		if perr != nil || i < 0 {
			fail(w, http.StatusNotFound)
			return
		}
		if _, body, err = s.liveTrack(r, p, list[i], track, float64(origin)/1000); errors.Is(err, errNoTrack) {
			var init []byte
			if init, err = s.liveInit(r, p, l, list[len(list)-1], track); err == nil {
				body = emptyFragment(init, float64(at)/1000, list[i].dur)
			}
		}
	}
	if r.Context().Err() != nil {
		return // the player gave up on it (a seek): the core answered nothing
	}
	if err != nil {
		failWith(w, err)
		return
	}
	send(w, r, []string{"video/mp4", "audio/mp4"}[track], body)
}

// liveInit returns a track's init segment for the core's current stream.
func (s *Server) liveInit(r *http.Request, p *play, l *live, newest piece, track int) ([]byte, error) {
	l.mu.Lock()
	run := l.run
	l.mu.Unlock()
	l.inits.mu.Lock()
	if l.inits.run != run {
		l.inits.run, l.inits.inits = run, [2][]byte{}
	}
	init := l.inits.inits[track]
	l.inits.mu.Unlock()
	if init != nil {
		return init, nil
	}
	init, _, err := s.liveTrack(r, p, newest, track, 0)
	if err != nil {
		return nil, err
	}
	l.inits.mu.Lock()
	if l.inits.run == run && l.inits.inits[track] == nil {
		l.inits.inits[track] = init
	}
	l.inits.mu.Unlock()
	return init, nil
}

// liveTrack repacks one track of a recorded segment with its times on the
// recording's clock counted from origin: the segment's earliest time becomes
// its start there.
func (s *Server) liveTrack(r *http.Request, p *play, pc piece, track int, origin float64) (init, media []byte, err error) {
	data, code := s.fetch(r, p, pc.file)
	if code != http.StatusOK {
		return nil, nil, coreError(max(code, 500))
	}
	first, ok := firstTime(data)
	if !ok {
		return nil, nil, fmt.Errorf("live segment %s: no time in it", pc.file)
	}
	init, media, err = s.repack(r, data, track, pc.start-origin-first)
	if err != nil {
		return nil, nil, fmt.Errorf("live segment %s: %w", pc.file, err)
	}
	return init, media, nil
}

// firstTime returns the earliest decode time in an MPEG-TS segment, in
// seconds: of all its sound and picture packets, so that both tracks keep
// their distance.
func firstTime(ts []byte) (float64, bool) {
	stamp := func(b []byte) int64 {
		return int64(b[0]>>1&0x07)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
	}
	best := int64(-1)
	for i := 0; i+188 <= len(ts); i += 188 {
		pkt := ts[i : i+188]
		if pkt[0] != 0x47 || pkt[1]&0x40 == 0 || pkt[3]&0x10 == 0 { // sync, start of a PES, payload
			continue
		}
		at := 4
		if pkt[3]&0x20 != 0 { // adaptation field
			at += 1 + int(pkt[4])
		}
		if at+19 > len(pkt) {
			continue
		}
		pes := pkt[at:]
		id := pes[3]
		if pes[0] != 0 || pes[1] != 0 || pes[2] != 1 || !(id >= 0xC0 && id <= 0xEF || id == 0xBD) {
			continue
		}
		var t int64
		switch pes[7] >> 6 {
		case 2: // PTS only
			t = stamp(pes[9:14])
		case 3: // PTS and DTS
			t = stamp(pes[14:19])
		default:
			continue
		}
		if best < 0 || t < best {
			best = t
		}
	}
	return float64(best) / 90000, best >= 0
}
