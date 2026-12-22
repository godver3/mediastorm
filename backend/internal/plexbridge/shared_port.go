package plexbridge

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

// One port for all servers. The main server listens; the servers of people's
// own accounts are its guests. Apps reach a server as
// 192-168-1-5.<hash>.plex.direct, where the hash is that of the server's
// certificate, and say so before anything else: in the TLS handshake and
// again in the Host header. That name decides.
//
// Over plain HTTP, by a bare address, there is no such name. Then whoever
// sends the request does: a token belongs to a server, and so does the secret
// in a playback's address. What tells nothing goes to the main server.

const directDomain = ".plex.direct"

// askFor is how long finding the server for a token may wait for plex.tv.
const askFor = 5 * time.Second

// awayKey marks a request whose token plex.tv has just failed to tell about:
// the server it is for need not wait for that again.
type awayKey struct{}

// directHash is the hash in a plex.direct name, or "".
func directHash(name string) string {
	name, ok := strings.CutSuffix(strings.ToLower(strings.TrimSuffix(name, ".")), directDomain)
	if !ok {
		return ""
	}
	return name[strings.LastIndexByte(name, '.')+1:]
}

// direct is the hash in the names of this server's certificate, or "".
func (l *link) direct() string {
	c := l.cert.Load()
	if c == nil || c.Leaf == nil {
		return ""
	}
	for _, name := range append([]string{c.Leaf.Subject.CommonName}, c.Leaf.DNSNames...) {
		if h := directHash(name); h != "" {
			return h
		}
	}
	return ""
}

// sharing are the servers on this one's port, itself first.
func (s *Server) sharing() []*Server {
	if s.guests == nil {
		return []*Server{s}
	}
	return append([]*Server{s}, s.guests()...)
}

// named is the server with a plex.direct name, or nil.
func named(all []*Server, name string) *Server {
	hash := directHash(name)
	if hash == "" {
		return nil
	}
	for _, x := range all {
		if x.link.direct() == hash {
			return x
		}
	}
	return nil
}

// certificate is what the port shows to an app that asks for a name: that
// server's, else the first there is. nil: there is none at all.
func (s *Server) certificate(name string) *tls.Certificate {
	all := s.sharing()
	if x := named(all, name); x != nil {
		all = []*Server{x}
	}
	for _, x := range all {
		if c := x.link.cert.Load(); c != nil {
			return c
		}
	}
	return nil
}

// answer hands a request to the server it is for.
func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	x, away := s.meant(r)
	if away {
		r = r.WithContext(context.WithValue(r.Context(), awayKey{}, true))
	}
	switch x {
	case nil:
		fail(w, http.StatusServiceUnavailable)
	case s:
		s.handler.ServeHTTP(w, r)
	default:
		x.visit(w, r)
	}
}

// meant is the server a request is for; nil: one that is not here. away is
// set when plex.tv would have to tell and cannot.
func (s *Server) meant(r *http.Request) (x *Server, away bool) {
	all := s.sharing()
	if r.Method == http.MethodOptions {
		return s, false // the same answer everywhere, without a token
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	names := []string{host}
	if r.TLS != nil {
		names = append(names, r.TLS.ServerName)
	}
	for _, name := range names {
		if x := named(all, name); x != nil {
			return x, false
		}
	}
	// The name of a server that is gone or switched off: no other stands in
	// for it. Apps then try again later, where a refusal would sign them out.
	if slices.ContainsFunc(names, func(n string) bool { return directHash(n) != "" }) && s.certificate("") != nil {
		return nil, false
	}
	if len(all) == 1 {
		return s, false
	}
	if token := param(r, "X-Plex-Token"); token != "" {
		return s.byToken(r, all, token)
	}
	if _, rest, ok := strings.Cut(r.URL.Path, "/transcode/universal/session/"); ok {
		if parts := strings.Split(rest, "/"); len(parts) > 2 {
			for _, x := range all {
				if x.plays.bySecret(parts[1]) != nil {
					return x, false
				}
			}
		}
	}
	// A manifest once more (Server.again).
	if strings.Contains(r.URL.Path, "/transcode/universal/start") {
		for _, x := range all {
			if x.plays.started(param(r, "session"), hostOf(r)) != nil {
				return x, false
			}
		}
	}
	return s, false
}

// byToken is the server that lets the sender of a token in. plex.tv is asked
// at most once about a token, by whichever server is linked, not by each.
func (s *Server) byToken(r *http.Request, all []*Server, token string) (x *Server, away bool) {
	var asker *Server
	for _, x := range all {
		if _, ok := x.fromTransient(r); ok {
			return x, false
		}
		if _, ok, _ := x.fromPlexTV(r, false); ok {
			return x, false
		}
		if asker == nil && x.link.canAsk() {
			asker = x
		}
	}
	if asker == nil || looksLocal(token) {
		return s, false // tokens of the bridge itself are good on the main server
	}
	// Who let the sender in before asks again itself, and may do without an
	// answer for a while.
	for _, x := range all {
		if m, ok := x.link.vouched(token); ok {
			if _, ok := x.callerFor(m); ok {
				return x, false
			}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), askFor)
	defer cancel()
	_, ok, offline := asker.fromPlexTV(r.WithContext(ctx), true)
	if ok || offline {
		return asker, offline
	}
	if id := asker.link.person(token); id != 0 {
		for _, x := range all[1:] {
			if x.link.ownerID() == id {
				return x, false
			}
		}
	}
	return s, false
}

// visit answers a request on another server's port. It ends with this server,
// not with the port: like http.Server.Shutdown, leave waits a while for what
// is under way and then cuts it off.
func (s *Server) visit(w http.ResponseWriter, r *http.Request) {
	if !s.gate.TryRLock() {
		fail(w, http.StatusServiceUnavailable)
		return
	}
	defer s.gate.RUnlock()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.cut, func() {
		cancel()
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
	})
	defer stop()
	s.handler.ServeHTTP(w, r.WithContext(ctx))
}

// leave lets no more visitors in and waits for those that are there.
func (s *Server) leave(ctx context.Context) {
	defer s.cutOff()
	left := make(chan struct{})
	go func() {
		s.gate.Lock() // for good
		close(left)
	}()
	select {
	case <-left:
	case <-ctx.Done():
	}
}
