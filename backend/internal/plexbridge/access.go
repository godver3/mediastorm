package plexbridge

import (
	"context"
	"errors"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/models"
)

// Who a request comes from, and which profile it may use.

type callerKey struct{}

// visitor is a caller and how they got in.
type visitor struct {
	jellyfinbridge.Caller
	by entry
}

// entry is what let somebody in, so that it can be asked later whether it
// still would.
type entry struct {
	profile string
	member  int64  // the Plex account, or 0
	session string // or a token of the bridge; neither: a local network without sign-in
	from    string // the address in that network
}

func visitorOf(r *http.Request) visitor {
	v, _ := r.Context().Value(callerKey{}).(visitor)
	return v
}

// who returns the client of an authenticated request. The core lists a file
// that holds several episodes once per episode for it, as Plex does, and its
// live recordings begin with the source's DVR window, as far as it reaches.
func who(r *http.Request) jellyfinbridge.Caller {
	c := visitorOf(r).Caller
	c.OneItemPerEpisode, c.LiveBacklog, c.TimersOwnRule = true, true, true
	return c
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, known := r.Context().Value(callerKey{}).(visitor); known {
			next(w, r) // the bridge asks itself (uriItems)
			return
		}
		c, code := s.identify(r)
		if code != 0 {
			fail(w, code)
			return
		}
		next(w, r.WithContext(remembering(context.WithValue(r.Context(), callerKey{}, c))))
	}
}

// authenticate finds the profile behind a request.
func (s *Server) authenticate(r *http.Request) (visitor, bool) {
	c, code := s.identify(r)
	return c, code == 0
}

// identify finds the profile behind a request: by a token from plex.tv, by a
// token of the bridge or a transient one, or, without one, the profile set
// for local networks.
// It returns the status to refuse with, or 0.
func (s *Server) identify(r *http.Request) (visitor, int) {
	if c, ok := s.fromTransient(r); ok {
		return c, 0
	}
	c, ok, _ := s.fromPlexTV(r, false)
	if ok {
		return c, 0
	}
	c, ok = s.fromBridge(r)
	if ok {
		return c, 0
	}
	c, ok, offline := s.fromPlexTV(r, true)
	if ok {
		return c, 0
	}
	if offline {
		return c, http.StatusServiceUnavailable
	}
	return c, http.StatusUnauthorized
}

// fromPlexTV accepts the tokens plex.tv gives to the owner and the people
// the server is shared with; only with ask is plex.tv asked about a new one.
// offline is set when plex.tv would have to be asked and cannot be.
func (s *Server) fromPlexTV(r *http.Request, ask bool) (c visitor, ok, offline bool) {
	token := param(r, "X-Plex-Token")
	if token == "" || s.link == nil {
		return c, false, false
	}
	m, err := s.link.known(token)
	if ask && errors.Is(err, errUnknown) && r.Context().Value(awayKey{}) != nil {
		return c, false, true
	}
	if ask && errors.Is(err, errUnknown) {
		m, err = s.link.ask(r.Context(), token, clientHost(r))
	}
	if err != nil {
		return c, false, errors.Is(err, errOffline)
	}
	c, ok = s.callerFor(m)
	if !ok {
		return c, false, false
	}
	return asDevice(c, r), true, false
}

// asDevice names the app and device a request comes from.
func asDevice(c visitor, r *http.Request) visitor {
	c.Client, c.Device, c.DeviceID, c.Version = param(r, "X-Plex-Product"), param(r, "X-Plex-Device-Name"), param(r, "X-Plex-Client-Identifier"), param(r, "X-Plex-Version")
	if c.Device == "" {
		c.Device = param(r, "X-Plex-Device")
	}
	return c
}

// profile returns the profile with this ID if it may be used now: its account
// is there and has not expired, and a server of one's own knows no other.
// Profiles from before there were accounts have none, which is no reason to
// refuse them.
func (s *Server) profile(id string) (models.User, bool) {
	p, ok := s.deps.Users.Get(id)
	if !ok || s.only != nil && (p.ID != s.only.profile || p.AccountID != s.only.account) {
		return models.User{}, false
	}
	if a := s.deps.Accounts; a != nil {
		_, there := a.Get(p.AccountID)
		if a.IsExpired(p.AccountID) || !there && p.AccountID != "" && p.AccountID != models.DefaultAccountID {
			return models.User{}, false
		}
	}
	return p, true
}

// refused lists the profiles the settings name that may not be used.
func (s *Server) refused() []string {
	cfg, out := s.settings(), []string{}
	for _, id := range append(slices.Collect(maps.Values(cfg.Profiles)), cfg.LocalProfileID) {
		if _, ok := s.profile(id); !ok && id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// callerFor is the profile set for a Plex user. A server of one's own lets in
// its owner only: not the people it is shared with, nor their Plex Home.
func (s *Server) callerFor(m linkMember) (visitor, bool) {
	var id string
	if s.only == nil {
		id = s.settings().Profiles[strconv.FormatInt(m.ID, 10)]
	} else if m.ID != 0 && m.ID == s.link.ownerID() {
		id = s.only.profile
	}
	if id == "" {
		return visitor{}, false
	}
	profile, ok := s.profile(id)
	if !ok {
		return visitor{}, false
	}
	return visitor{callerOf(profile, time.Hour), entry{profile: profile.ID, member: m.ID}}, true
}

// callerOf is a profile without a session of mediastorm.
func callerOf(p models.User, life time.Duration) jellyfinbridge.Caller {
	return jellyfinbridge.Caller{Profile: p, Session: models.Session{AccountID: p.AccountID, Scope: models.SessionScopePlex, ScopeResource: p.ID, ExpiresAt: time.Now().Add(life)}}
}

// holds reports whether what let somebody in still would, with the same
// profile. Players load a stream's files without saying who they are.
func (s *Server) holds(e entry) bool {
	var v visitor
	var ok bool
	switch {
	case e.member != 0:
		v, ok = s.fromMember(e.member)
	case e.session != "":
		v, ok = s.fromSession(e.session)
	default:
		v, ok = s.fromAddress(e.from)
	}
	return ok && v.Profile.ID == e.profile
}

// fromMember lets in the Plex account of somebody who signed in before.
func (s *Server) fromMember(id int64) (visitor, bool) {
	m, ok := s.link.member(id)
	if !ok {
		return visitor{}, false
	}
	return s.callerFor(m)
}

// fromBridge accepts the bridge's own tokens and, without a token, the
// profile set for local networks.
func (s *Server) fromBridge(r *http.Request) (visitor, bool) {
	var c visitor
	var ok bool
	if token := param(r, "X-Plex-Token"); token != "" {
		c, ok = s.fromSession(token)
	} else {
		c, ok = s.fromLocal(r)
	}
	return asDevice(c, r), ok
}

// fromSession accepts a session of mediastorm made for this bridge. None are
// handed out yet: they serve tests, also on a server without a Plex account.
func (s *Server) fromSession(token string) (c visitor, ok bool) {
	session, err := s.deps.Sessions.ValidateScoped(token, models.SessionScopePlex)
	if err != nil {
		return c, false
	}
	profile, ok := s.profile(session.ScopeResource)
	if !ok || !s.deps.Users.BelongsToAccount(profile.ID, session.AccountID) {
		return c, false
	}
	return visitor{jellyfinbridge.Caller{Profile: profile, Session: session}, entry{profile: profile.ID, session: token}}, true
}

// fromLocal lets in who comes from a network that needs no sign-in (on the
// main server only), unless a website had the browser ask.
func (s *Server) fromLocal(r *http.Request) (c visitor, ok bool) {
	if forwarded(r) {
		return c, false // the address is only the proxy's
	}
	if c, ok = s.fromAddress(clientHost(r)); !ok {
		return c, false
	}
	if cfg := s.settings(); byWebsite(r, cfg.PublishURLs) {
		if !knownName(nameIn("//"+r.Host), cfg.PublishURLs) {
			s.strange.Do(func() {
				log.Printf("[plex-bridge] access without sign-in refused under the name %q; add it to the published addresses if it is this server's", r.Host)
			})
		}
		return visitor{}, false
	}
	return c, true
}

// fromAddress is the profile of the networks that need no sign-in.
func (s *Server) fromAddress(from string) (visitor, bool) {
	cfg := s.settings()
	if s.only != nil || cfg.LocalProfileID == "" || !inNetworks(from, cfg.LocalNetworks) || s.locked(cfg.LocalProfileID) {
		return visitor{}, false
	}
	profile, ok := s.profile(cfg.LocalProfileID)
	if !ok {
		return visitor{}, false
	}
	return visitor{callerOf(profile, 24*time.Hour), entry{profile: profile.ID, from: from}}, true
}

// locked reports whether a profile asks for a PIN, which nobody can enter who
// does not sign in.
func (s *Server) locked(profile string) bool {
	return s.deps.Locked != nil && s.deps.Locked(profile)
}

// byWebsite reports whether a browser asks for a page that is neither Plex Web
// nor from this host. Being in the right network is then no proof of anything:
// any page opened there could ask. It may also have a name of its own lead
// here (DNS rebinding), so the name has to be one that belongs to a home.
func byWebsite(r *http.Request, published []string) bool {
	host := nameIn("//" + r.Host)
	if !knownName(host, published) {
		return true
	}
	from := r.Header.Get("Origin")
	if from == "" {
		from = r.Header.Get("Referer")
	}
	if from == "" {
		return r.Header.Get("Sec-Fetch-Site") == "cross-site" || blindly(r)
	}
	page := nameIn(from)
	return page != host && page != "app.plex.tv"
}

// blindly reports whether a browser changes something without saying for whom.
// Over plain HTTP it does not mention that another page has it ask, if that
// page hides itself; reading is no use to such a page. Apps name themselves
// in a header, which a page cannot add to a picture. Streams stay open: the
// players of TV apps are browsers too and load them without that header.
func blindly(r *http.Request) bool {
	changes := slices.ContainsFunc([]string{"/:/", "/actions/", "/security/"}, func(p string) bool { return strings.HasPrefix(r.URL.Path, p) })
	return changes && strings.HasPrefix(r.UserAgent(), "Mozilla/") && r.Header.Get("X-Plex-Client-Identifier") == ""
}

// knownName reports whether the host of a request is one a home's server has.
func knownName(host string, published []string) bool {
	return homeName(host) || slices.ContainsFunc(published, func(u string) bool { return nameIn(u) == host })
}

// nameIn is the host an address names.
func nameIn(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// homeName reports whether a server in a home is reached by this name: an
// address, a name without a domain or in one that only exists at home (or in
// a tailnet), or the name plex.tv made.
func homeName(host string) bool {
	if net.ParseIP(host) != nil || host != "" && !strings.Contains(host, ".") {
		return true
	}
	return slices.ContainsFunc([]string{".local", ".lan", ".home", ".internal", ".localdomain", ".home.arpa", ".fritz.box", ".speedport.ip", ".ts.net", ".plex.direct"}, func(end string) bool {
		return strings.HasSuffix(host, end)
	})
}

// clientHost is the address a request came from.
func clientHost(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// forwarded reports whether a request shows that a reverse proxy sent it on.
// A proxy may add nothing; HTTP/1.0 is what nginx speaks by default.
func forwarded(r *http.Request) bool {
	if r.ProtoMajor == 1 && r.ProtoMinor == 0 {
		return true
	}
	for name := range r.Header {
		if strings.HasPrefix(name, "X-Forwarded") || slices.Contains([]string{"Forwarded", "Via", "X-Real-Ip", "X-Client-Ip", "Cf-Connecting-Ip", "True-Client-Ip"}, name) {
			return true
		}
	}
	return false
}

// inNetworks reports whether an address is in one of the networks.
func inNetworks(host string, networks []string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range networks {
		n = strings.TrimSpace(n)
		if _, network, err := net.ParseCIDR(n); err == nil && network.Contains(ip) {
			return true
		}
		if one := net.ParseIP(n); one != nil && one.Equal(ip) {
			return true
		}
	}
	return false
}
