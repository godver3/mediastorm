package plexbridge

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// What apps report: the position while playing, and watched or not.

func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(param(r, "key"), livePath) {
		l := s.liveAt(r, param(r, "key"))
		if l == nil {
			fail(w, http.StatusNotFound)
			return
		}
		s.liveTimeline(w, r, l)
		return
	}
	c := who(r)
	key := param(r, "ratingKey")
	if key == "" {
		key = param(r, "key")
		key = key[strings.LastIndexByte(key, '/')+1:]
	}
	guid, ok := s.guid(key)
	if !ok {
		fail(w, http.StatusBadRequest)
		return
	}
	state := param(r, "state")
	at, _ := strconv.ParseInt(param(r, "time"), 10, 64)
	p := s.plays.find(c, param(r, "X-Plex-Session-Identifier"))
	if p == nil || p.itemID() != guid {
		// Not (or no longer) the session of this title.
		p = s.plays.match(c, func(p *play) bool { return p.item.ID == guid })
	}
	if p == nil {
		it, err := s.item(r, guid)
		if err != nil {
			failWith(w, err)
			return
		}
		key := param(r, "X-Plex-Session-Identifier")
		if s.plays.find(c, key) != nil {
			key = "" // it is the next title's by now
		}
		p = s.plays.open(visitorOf(r), "", key)
		p.mu.Lock()
		p.item = it
		p.mu.Unlock()
	}
	p.mu.Lock()
	before := p.state
	p.state, p.touched, p.address, p.client = state, time.Now(), hostOf(r), clientOf(r)
	if at > 0 || state != "stopped" { // a stop may come without its position
		p.offset = at
	}
	core, ran, src, offset := p.playing(), p.runID, p.source, p.offset
	p.mu.Unlock()

	report := map[string]any{"ItemId": guid, "PlaySessionId": core, "IsPaused": state == "paused", "CanSeek": true, "PositionTicks": offset * 10000}
	if src.DefaultAudioStreamIndex != nil {
		report["AudioStreamIndex"] = *src.DefaultAudioStreamIndex
	}
	if src.DefaultSubtitleStreamIndex != nil {
		report["SubtitleStreamIndex"] = *src.DefaultSubtitleStreamIndex
	}
	path := "/sessions/playing/progress"
	switch {
	case state == "stopped":
		path = "/sessions/playing/stopped"
	case before == "":
		path = "/sessions/playing"
	}
	err := s.core(r, http.MethodPost, path, nil, report, nil)
	s.events.playing(s, p)
	if state == "stopped" {
		s.plays.remove(p)
		if ran != core {
			s.endCore(r, p, ran)
		}
	}
	if err != nil {
		failWith(w, err)
		return
	}
	reply(w, r, container().set("size", 0).set("playbackState", "progress").set("skipCount", 0).set("viewCount", 0).set("viewOffset", offset))
}

func hostOf(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}

var clientParams = []struct{ attr, param string }{
	{"device", "X-Plex-Device"}, {"machineIdentifier", "X-Plex-Client-Identifier"}, {"model", "X-Plex-Model"}, {"platform", "X-Plex-Platform"},
	{"platformVersion", "X-Plex-Platform-Version"}, {"product", "X-Plex-Product"}, {"title", "X-Plex-Device-Name"},
	{"vendor", "X-Plex-Device-Vendor"}, {"version", "X-Plex-Version"},
}

func clientOf(r *http.Request) map[string]string {
	out := map[string]string{}
	for _, c := range clientParams {
		out[c.attr] = param(r, c.param)
	}
	return out
}

// handleWatched marks titles watched or unwatched.
func (s *Server) handleWatched(watched bool) http.HandlerFunc {
	method := http.MethodPost
	if !watched {
		method = http.MethodDelete
	}
	return func(w http.ResponseWriter, r *http.Request) {
		keys := param(r, "key")
		if keys == "" {
			keys = param(r, "uri")
		}
		for _, key := range strings.Split(keys[strings.LastIndexByte(keys, '/')+1:], ",") {
			guid, ok := s.guid(key)
			if !ok {
				fail(w, http.StatusBadRequest)
				return
			}
			if err := s.core(r, method, "/userplayeditems/"+guid, nil, nil, nil); err != nil {
				failWith(w, err)
				return
			}
			s.events.changed(s, r, guid)
		}
		done(w)
	}
}

// handleForget takes a title out of Continue Watching. It keeps its position
// and comes back when it is played again.
func (s *Server) handleForget(w http.ResponseWriter, r *http.Request) {
	guid, ok := s.guid(param(r, "ratingKey"))
	if !ok {
		fail(w, http.StatusBadRequest)
		return
	}
	it, err := s.item(r, guid)
	if err != nil {
		failWith(w, err)
		return
	}
	s.store.hide(who(r).Profile.ID, it)
	s.events.changed(s, r, guid)
	done(w)
}

// playing lists what is played that the caller may know of: its own profile's
// playbacks, and the owner of the server everyone's of the owner's account.
func (s *Server) playing(r *http.Request) []*play {
	c := who(r)
	m, err := s.link.known(param(r, "X-Plex-Token"))
	owner := err == nil && m.Owner
	return slices.DeleteFunc(s.plays.active(), func(p *play) bool {
		return p.caller.Profile.ID != c.Profile.ID && !(owner && p.caller.Session.AccountID == c.Session.AccountID)
	})
}

// handleStatus lists what is being played.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	c := container()
	all := s.sections(r)
	for _, p := range s.playing(r) {
		p.mu.Lock()
		it, src, state, offset, client, address, converting, tuned := p.item, p.source, p.state, p.offset, p.client, p.address, p.base != "", p.live
		p.mu.Unlock()
		var n *node
		if tuned != nil {
			n = s.liveNode(tuned)
			markLive(n)
		} else {
			v := view{section: s.sectionOf(p.as(r), all, it), rich: true}
			if len(src.MediaStreams) > 0 {
				v.sources = []dto.MediaSourceInfo{src}
			}
			n = s.metadata(it, v)
			if len(v.sources) > 0 {
				s.mark(n, p)
			}
		}
		n.set("sessionKey", text(p.number)).set("viewOffset", offset)
		user := s.userID(p.caller.Profile.ID)
		player := el("Player").set("address", address)
		for _, f := range clientParams {
			player.opt(f.attr, client[f.attr])
		}
		player.set("state", state).set("local", true).set("relayed", false).set("secure", false).set("userID", user)
		n.add(el("User").set("id", text(user)).set("title", p.caller.Profile.Name).one(), player.one(),
			el("Session").set("id", p.session).set("bandwidth", p.bandwidth()/1000).set("location", "lan").one())
		if converting {
			n.add(s.transcodeNode(p).one())
		}
		c.add(n)
	}
	reply(w, r, c)
}

// userID is the number apps know a profile by.
func (s *Server) userID(profile string) int64 { return s.ids.num("user:" + profile) }

func (s *Server) transcodeNode(p *play) *node {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, box := p.verdict, "mpegts"
	if p.wish.protocol == "dash" {
		box = "mp4"
	} else if v.embed != "" {
		box = "mkv"
	}
	return el("TranscodeSession").set("key", "/transcode/sessions/"+url.PathEscape(p.session)).set("throttled", false).set("complete", false).set("progress", 0).
		set("size", 0).set("speed", 1).set("error", false).set("duration", millis(p.source.RunTimeTicks)).set("videoDecision", copied(v.video)).
		set("audioDecision", copied(v.audio)).set("protocol", p.wish.protocol).set("container", box).
		set("videoCodec", v.videoCodec).set("audioCodec", v.audioCodec).opt("width", v.width).opt("height", v.height).set("transcodeHwRequested", false)
}

func (s *Server) handleTranscodes(w http.ResponseWriter, r *http.Request) {
	c := container()
	for _, p := range s.playing(r) {
		if p.converting() {
			c.add(s.transcodeNode(p))
		}
	}
	reply(w, r, c)
}
