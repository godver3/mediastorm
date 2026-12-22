package plexbridge

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
)

// play is one playback of one client: what was decided, where the core's
// stream is and what the client last reported.
type play struct {
	secret  string // in the URLs of playlists and segments, which carry no token
	number  int64  // sessionKey
	session string
	caller  jellyfinbridge.Caller

	mu      sync.Mutex
	by      entry // what let the client in
	item    dto.BaseItemDto
	part    string // key of the version (mediaKey)
	source  dto.MediaSourceInfo
	verdict verdict
	wish    wish
	coreID  string           // the core's play session
	stream  string           // core path of the master playlist, with its query
	text    *dto.MediaStream // the subtitle its segments are to carry
	live    *live            // a conversion of live TV, which has
	begin   beginning        // a place in the recording

	// The stream started last. A new decision leaves it to the player until
	// the next start.
	running string // its master playlist
	runID   string // its play session
	base    string // core path of the HLS session's files
	file    string // its first playlist
	dash    *dashStream
	mkv     *matroska // for segments that carry a subtitle

	state   string
	offset  int64 // ms
	touched time.Time
	address string
	client  map[string]string // for /status/sessions
}

// playIdle is how long a playback without any request is kept.
const playIdle = 3 * time.Hour

// plays finds playbacks. Apps name one by the session of its stream and by
// their own playback session, which are often but not always the same.
type plays struct {
	mu   sync.Mutex
	last int64
	all  []*play
	ids  map[string]*play // profile|session
}

func newPlays() *plays { return &plays{ids: map[string]*play{}} }

func playID(c jellyfinbridge.Caller, session string) string { return c.Profile.ID + "|" + session }

// open returns the playback of a session, making it when new.
func (ps *plays) open(v visitor, session string, also ...string) *play {
	c := v.Caller
	c.OneItemPerEpisode, c.LiveBacklog, c.TimersOwnRule = true, true, true
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for i := len(ps.all) - 1; i >= 0; i-- {
		if p := ps.all[i]; p.idle() > playIdle {
			ps.dropLocked(p)
		}
	}
	if session == "" {
		session = randomHex(12)
	}
	p := ps.ids[playID(c, session)]
	if p == nil {
		ps.last++
		p = &play{secret: randomHex(16), number: ps.last, session: session, caller: c, touched: time.Now()}
		ps.all = append(ps.all, p)
	}
	p.mu.Lock()
	p.by = v.by
	p.mu.Unlock()
	for _, id := range append(also, session) {
		if id != "" {
			ps.ids[playID(c, id)] = p
		}
	}
	return p
}

func (p *play) idle() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Since(p.touched)
}

// entered is what let the client in.
func (p *play) entered() entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.by
}

// chosen returns what was decided last, and the live session it is about.
func (p *play) chosen() (verdict, wish, *live) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.verdict, p.wish, p.live
}

// bandwidth is what a conversion needs on average, in bit/s.
func (p *play) bandwidth() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	rate := int64(4_000_000)
	if known := factsOf(p.source).bitrate; known > 0 {
		rate = known * 1000
	}
	if m := p.wish.maxBitrate * 1000; m > 0 && m < rate {
		rate = m
	}
	return rate
}

// peak is the rate to announce, which no segment should exceed: iOS stops at
// one that does. A copied picture varies. An encoded one is held to a limit,
// or, without one, takes what its quality needs, which its size bounds.
func (p *play) peak() int64 {
	v, w, tuned := p.chosen()
	switch limit := w.limit(v); {
	case tuned != nil:
		return 25_000_000 // copied as a rule, and nobody knows its rate
	case v.video:
		return p.bandwidth() * 2
	case limit > 0:
		return limit * 5 / 4
	case v.width > 0 && v.width <= 1280:
		return 15_000_000
	case v.width > 0 && v.width <= 1920:
		return 30_000_000
	}
	return 50_000_000
}

func (p *play) itemID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.item.ID
}

// converting reports whether the core's stream of the playback was started.
func (p *play) converting() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.base != ""
}

func (p *play) touch() {
	p.mu.Lock()
	p.touched = time.Now()
	p.mu.Unlock()
}

func (ps *plays) find(c jellyfinbridge.Caller, session string) *play {
	if session == "" {
		return nil
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.ids[playID(c, session)]
}

// match returns the client's newest playback that ok accepts.
func (ps *plays) match(c jellyfinbridge.Caller, ok func(*play) bool) *play {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for i := len(ps.all) - 1; i >= 0; i-- {
		p := ps.all[i]
		// A player loading a file sends the token but may not name its device.
		if p.caller.Profile.ID != c.Profile.ID || c.DeviceID != "" && p.caller.DeviceID != c.DeviceID {
			continue
		}
		p.mu.Lock()
		hit := ok(p)
		p.mu.Unlock()
		if hit {
			return p
		}
	}
	return nil
}

func (ps *plays) bySecret(secret string) *play {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, p := range ps.all {
		if p.secret == secret {
			return p
		}
	}
	return nil
}

// started returns the playback whose stream was started from an address and is
// still loaded.
func (ps *plays) started(session, address string) *play {
	if session == "" || address == "" {
		return nil
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, p := range ps.all {
		p.mu.Lock()
		hit := p.session == session && p.address == address && p.base != "" && time.Since(p.touched) < startedFor
		p.mu.Unlock()
		if hit {
			return p
		}
	}
	return nil
}

// shares reports whether another playback runs a stream of the same play
// session of the core.
func (ps *plays) shares(p *play, core string) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, other := range ps.all {
		if other == p {
			continue
		}
		other.mu.Lock()
		hit := other.runID == core && other.base != ""
		other.mu.Unlock()
		if hit {
			return true
		}
	}
	return false
}

// active lists the playbacks clients report about.
func (ps *plays) active() []*play {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var out []*play
	for _, p := range ps.all {
		p.mu.Lock()
		if p.state != "" && p.state != "stopped" && time.Since(p.touched) < 3*time.Minute {
			out = append(out, p)
		}
		p.mu.Unlock()
	}
	return out
}

func (ps *plays) remove(p *play) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.dropLocked(p)
}

func (ps *plays) dropLocked(p *play) {
	for id, other := range ps.ids {
		if other == p {
			delete(ps.ids, id)
		}
	}
	for i, other := range ps.all {
		if other == p {
			ps.all = append(ps.all[:i], ps.all[i+1:]...)
			return
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
