package plexbridge

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"
)

// Conversions: the core's stream of a playback, from its start to its end.

// startedFor is how long after the last request a player may ask for a start's
// manifest again without signing in.
const startedFor = 10 * time.Minute

// launch starts the core's stream of a playback and learns where its files
// are. One that runs goes on; the core is asked all the same, because it ends
// one that nobody loads for a while. again: it is the stream that ran, not one
// decided since. A stream that ran before is served until then.
func (s *Server) launch(r *http.Request, p *play, again bool) error {
	p.mu.Lock()
	stream, id := p.stream, p.coreID
	if again {
		stream, id = p.running, p.runID
	}
	p.mu.Unlock()
	if stream == "" {
		return errNoVersion
	}
	u, err := url.Parse(stream)
	if err != nil {
		return err
	}
	rec := httptest.NewRecorder()
	s.deps.Core.ServeAs(rec, s.coreRequest(r, http.MethodGet, u.Path, u.Query(), nil), p.caller)
	if rec.Code != http.StatusFound {
		return coreError(max(rec.Code, 500))
	}
	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		return err
	}
	i := strings.LastIndexByte(to.Path, '/')
	p.mu.Lock()
	if p.running == stream && p.base == to.Path[:i+1] {
		if !again {
			p.carry()
		}
		p.mu.Unlock()
		return nil
	}
	old := p.runID
	p.halt()
	p.running, p.runID, p.base, p.file = stream, id, to.Path[:i+1], to.Path[i+1:]
	p.carry()
	p.mu.Unlock()
	if old != id {
		s.endCore(r, p, old)
	}
	return nil
}

// playing is the core's play session to report about: the one of the stream
// that runs, which a later decision does not change. p.mu is held.
func (p *play) playing() string {
	if p.runID != "" && !p.verdict.direct {
		return p.runID
	}
	return p.coreID
}

// halt forgets the stream that runs; p.mu is held.
func (p *play) halt() {
	p.running, p.runID, p.base, p.file, p.dash, p.mkv = "", "", "", "", nil, nil
}

// carry prepares for the subtitle in the stream's segments; p.mu is held.
func (p *play) carry() {
	if p.text == nil {
		p.mkv = nil
	} else if p.mkv == nil || p.mkv.index != p.text.Index {
		p.mkv = newMatroska(*p.text)
	}
}

// endCore ends a play session of the core, unless another playback uses it too:
// the core has one for all of a device's playbacks of a title.
func (s *Server) endCore(r *http.Request, p *play, core string) {
	if core != "" && !s.plays.shares(p, core) {
		_ = s.core(r, http.MethodDelete, "/videos/activeencodings", url.Values{"PlaySessionId": {core}, "DeviceId": {p.caller.DeviceID}}, nil, nil)
	}
}

// load asks the core for a file of the playback's stream.
func (s *Server) load(r *http.Request, p *play, name string) *httptest.ResponseRecorder {
	p.mu.Lock()
	base := p.base
	p.mu.Unlock()
	rec := httptest.NewRecorder()
	if base == "" || name == "" { // ended meanwhile
		rec.WriteHeader(http.StatusNotFound)
		return rec
	}
	req := s.coreRequest(r, http.MethodGet, base+name, nil, nil)
	req.Header.Del("Range")
	s.deps.Core.ServeAs(rec, req, p.caller)
	return rec
}

func (s *Server) fetch(r *http.Request, p *play, name string) ([]byte, int) {
	rec := s.load(r, p, name)
	return rec.Body.Bytes(), rec.Code
}

// again lets a player in that asks for a manifest once more and names nothing
// but the stream's session, as those of Samsung TVs do: at the address the
// stream was started from, while it is played.
func (s *Server) again(next http.HandlerFunc) http.HandlerFunc {
	signedIn := s.auth(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if param(r, "X-Plex-Token") == "" && param(r, "path") == "" {
			if p := s.plays.started(param(r, "session"), hostOf(r)); p != nil {
				if s.holds(p.entered()) {
					next(w, p.as(r))
					return
				}
			}
		}
		signedIn(w, r)
	}
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	var p *play
	if param(r, "path") == "" { // the manifest once more
		if p = s.plays.find(who(r), param(r, "session")); p != nil && !p.converting() {
			p = nil
		}
	}
	resumed := p != nil
	var err error
	if !resumed {
		p, err = s.decide(r)
	}
	if err != nil {
		s.refuse(w, err)
		return
	}
	v, wish, tuned := p.chosen()
	if v.direct {
		s.refuse(w, coreError(http.StatusBadRequest))
		return
	}
	p.mu.Lock()
	p.touched, p.address = time.Now(), hostOf(r)
	p.mu.Unlock()
	if tuned != nil {
		s.startLive(w, r, p, resumed)
		return
	}
	if err := s.launch(r, p, resumed); err != nil {
		s.refuse(w, err)
		return
	}
	if ext := pathVar(r, "ext"); ext == "mpd" || ext == "" && wish.protocol == "dash" {
		s.sendManifest(w, r, p)
		return
	}
	p.mu.Lock()
	m, file := p.mkv, p.file
	p.mu.Unlock()
	body, code := s.fetch(r, p, file)
	if code != http.StatusOK {
		s.refuse(w, coreError(max(code, 500)))
		return
	}
	if m != nil {
		m.restart()
	}
	prefix := "session/" + url.PathEscape(p.session) + "/" + p.secret + "/"
	if bytes.Contains(body, []byte("#EXT-X-STREAM-INF")) {
		if body = relink(body, prefix); m != nil {
			body = matroskaPlaylist(body)
		}
		sendPlaylist(w, r, body)
		return
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "#EXTM3U\n#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=%d", p.peak())
	if v.width > 0 && v.height > 0 {
		fmt.Fprintf(&out, ",RESOLUTION=%dx%d", v.width, v.height)
	}
	out.WriteString("\n" + prefix + file + "\n")
	sendPlaylist(w, r, out.Bytes())
}

// handleStop ends a conversion. Apps also stop one they only asked about.
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if p := s.plays.find(who(r), param(r, "session")); p != nil {
		p.mu.Lock()
		ran, core := p.runID, p.coreID
		p.halt()
		if p.live != nil { // the recording goes on until it is released
			core = ""
		}
		p.mu.Unlock()
		s.endCore(r, p, ran)
		if core != ran {
			s.endCore(r, p, core)
		}
	}
	done(w)
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	p := s.plays.find(who(r), param(r, "session"))
	if p == nil {
		fail(w, http.StatusNotFound)
		return
	}
	p.touch()
	p.mu.Lock()
	core := p.playing()
	p.mu.Unlock()
	_ = s.core(r, http.MethodPost, "/sessions/playing/ping", url.Values{"PlaySessionId": {core}}, nil, nil)
	done(w)
}
