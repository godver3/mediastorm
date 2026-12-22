package plexbridge

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sync"
	"time"
)

// Apps ask for a transient token (GET /security/token?type=delegation&scope=all) and put it into
// URLs they hand on: to a player, a cast device, an image loader. It stands for the profile that
// asked, for a while, and is not kept across restarts, as with Plex. It is worth no more than what
// it was made with: each use asks again whether that still lets its owner in.

// transientLife is how long a transient token is good for.
const transientLife = 48 * time.Hour

type transients struct {
	mu  sync.Mutex
	all map[string]transient
}

type transient struct {
	entry
	until time.Time
}

// issue makes a token, or returns the one that was made for the same entry
// not long ago.
func (t *transients) issue(e entry, now time.Time) string {
	b := make([]byte, 16)
	rand.Read(b)
	h := hex.EncodeToString(b)
	token := "transient-" + h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.all == nil {
		t.all = map[string]transient{}
	}
	for k, old := range t.all {
		if now.After(old.until) {
			delete(t.all, k)
		} else if old.entry == e && old.until.Sub(now) > transientLife/2 {
			return k
		}
	}
	t.all[token] = transient{e, now.Add(transientLife)}
	return token
}

func (t *transients) find(token string, now time.Time) (transient, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.all[token]
	return v, ok && !now.After(v.until)
}

func (s *Server) handleSecurityToken(w http.ResponseWriter, r *http.Request) {
	now, token := time.Now(), param(r, "X-Plex-Token")
	if _, ok := s.tokens.find(token, now); !ok { // else the same one: it cannot prolong itself
		e := visitorOf(r).by
		e.from = "" // each use is asked where it comes from
		token = s.tokens.issue(e, now)
	}
	reply(w, r, container().set("size", 0).set("token", token))
}

// fromTransient accepts a transient token while its owner would still get in with the same profile.
func (s *Server) fromTransient(r *http.Request) (visitor, bool) {
	v, ok := s.tokens.find(param(r, "X-Plex-Token"), time.Now())
	if !ok {
		return visitor{}, false
	}
	var c visitor
	switch {
	case v.member != 0:
		c, ok = s.fromMember(v.member)
	case v.session != "":
		c, ok = s.fromSession(v.session)
	default:
		c, ok = s.fromLocal(r)
	}
	if !ok || c.Profile.ID != v.profile {
		return visitor{}, false
	}
	return asDevice(c, r), true
}
