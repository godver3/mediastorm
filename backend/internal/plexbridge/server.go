// Package plexbridge makes mediastorm look like a Plex Media Server, so that
// Plex apps can browse and play a mediastorm profile.
//
// It is a translator: it speaks Plex to the client (XML or JSON, numeric ids,
// hubs, decisions, timelines) and asks the Jellyfin bridge in-process for
// everything behind it (libraries, access rules, playback, watch state). Both
// bridges therefore show the same libraries and share every fix.
package plexbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/internal/jellyfinbridge"
	"novastream/models"
)

// Version is the server version reported to clients, which switch features by
// it: the release the bridge is compared with. Change it only together with
// the reference.
const Version = "1.43.6.11212-fa660d0cd"

// Core is the Jellyfin bridge (jellyfinbridge.Controller).
type Core interface {
	ServeAs(http.ResponseWriter, *http.Request, jellyfinbridge.Caller)
}

// SessionService checks the bridge's own tokens.
type SessionService interface {
	ValidateScoped(token, scope string) (models.Session, error)
}

// UserService finds profiles.
type UserService interface {
	Get(id string) (models.User, bool)
	ListAll() []models.User
	BelongsToAccount(profileID, accountID string) bool
}

// AccountService tells whether an account is there and may still sign in.
type AccountService interface {
	IsExpired(id string) bool
	Get(id string) (models.Account, bool)
}

// Deps wires the bridge to mediastorm.
type Deps struct {
	CacheDir string
	Core     Core
	Sessions SessionService
	Users    UserService
	Accounts AccountService
	// Settings returns the current settings, so that most changes apply
	// without a restart.
	Settings func() (config.PlexBridgeSettings, error)
	// Locked reports whether a profile may only be used with its PIN (nil:
	// none).
	Locked func(profile string) bool
	// FFmpeg is the program that repacks segments for DASH ("": from PATH).
	FFmpeg func() string
	// Converts reports whether mediastorm can convert files (nil: it can).
	Converts func() bool
	// KeepsAudio reports whether audio is never converted (nil: it may be).
	KeepsAudio func() bool
	// PlexTV replaces plex.tv and its other hosts with one base URL, for
	// tests; "" is the real service.
	PlexTV string
}

// common is what the servers of one bridge share: the numbers of things, and
// what profiles keep (ratings, lists, track choices). A profile finds them the
// same on every server that shows it, and each file has one writer.
type common struct {
	ids    *idTable
	store  *store
	events *events
	// logoKey signs logo paths (logo.go): they name no server, so any must
	// know its own.
	logoKey []byte
	claims  sync.Map // *sync.Mutex by machine ID (claiming)
	// booking is held while a profile plans a recording, on whichever server:
	// *sync.Mutex by profile.
	booking sync.Map
}

// claiming is held while an identity is claimed at plex.tv: the server that
// was replaced meanwhile may still be giving it back.
func (c *common) claiming(machine string) *sync.Mutex {
	m, _ := c.claims.LoadOrStore(machine, &sync.Mutex{})
	return m.(*sync.Mutex)
}

func newCommon(dir string) *common {
	return &common{ids: newIDTable(within(dir, "ids.json")), store: newStore(within(dir, "choices.json")), events: newEvents(), logoKey: logoKey(dir)}
}

// within is a file in dir, or "" (kept in memory only) without one.
func within(dir, name string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

// only limits a server to one profile of one account (own.go).
type only struct{ profile, account string }

// Server is one Plex Media Server as apps see it: one identity, which can be
// linked to one Plex account. The main one listens; those of people's own
// accounts are guests on its port (shared_port.go).
type Server struct {
	deps      Deps
	cfg       config.PlexBridgeSettings
	machineID string
	only      *only // nil: the main server
	*common
	plays   *plays
	queues  *queues
	lives   *lives
	link    *link
	tokens  transients
	started time.Time
	strange sync.Once // the first name refused by homeName is logged
	last    atomic.Pointer[config.PlexBridgeSettings]
	handler http.Handler
	quit    chan struct{} // closed when the server stops

	guests func() []*Server // the other servers on this one's port; nil: none
	gate   sync.RWMutex     // read-locked by every request of a guest
	cut    context.Context  // ends what a guest that left is still sending
	cutOff context.CancelFunc

	mu      sync.Mutex
	httpSrv *http.Server
}

// bridgeDir is where the bridge keeps its files ("": nowhere).
func bridgeDir(cacheDir string) string { return within(cacheDir, "plex_bridge") }

// newServer builds a server; machineID is its permanent identity and dir its
// folder, for the link and the certificate.
func newServer(deps Deps, cfg config.PlexBridgeSettings, machineID, dir string, shared *common, limit *only) *Server {
	s := &Server{deps: deps, cfg: cfg, machineID: machineID, only: limit, common: shared,
		plays: newPlays(), queues: newQueues(), lives: newLives(), started: time.Now(), quit: make(chan struct{})}
	s.lives.ended = func(l *live) { s.grabActivity(l, "ended") }
	s.link = newLink(s, deps.PlexTV, dir)
	s.cut, s.cutOff = context.WithCancel(context.Background())
	r := mux.NewRouter()
	r.UseEncodedPath()
	r.SkipClean(true)
	s.routes(r)
	miss := func(w http.ResponseWriter, r *http.Request) {
		log.Printf("[plex-bridge] unhandled %s %q", r.Method, r.URL.Path)
		fail(w, http.StatusNotFound)
	}
	r.NotFoundHandler = http.HandlerFunc(miss)
	r.MethodNotAllowedHandler = http.HandlerFunc(miss)
	s.handler = s.front(r)
	return s
}

// EnsureMachineID returns the permanent machineIdentifier, made on first use.
// Clients know a server by it.
func EnsureMachineID(cacheDir string) (string, error) {
	path := filepath.Join(cacheDir, "plex_bridge", "machine_id")
	if raw, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(raw)); len(id) == 40 {
			return id, nil
		}
	}
	buf := make([]byte, 20)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := hex.EncodeToString(buf)
	return id, writeSecret(path, []byte(id+"\n"))
}

// Handler answers for this server and its guests.
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.answer) }

// Start listens; serving continues in the background.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.port()))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("plex bridge listen on %s: %w", addr, err)
	}
	s.httpSrv = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	srv := s.httpSrv
	// HTTP and TLS (plex.direct) share the port, as on a Plex server.
	both := newSniffListener(ln, s.certificate)
	go func() {
		if err := srv.Serve(both); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[plex-bridge] server error: %v", err)
		}
	}()
	log.Printf("[plex-bridge] listening on %s (machine id %s)", addr, s.machineID)
	s.link.start()
	return nil
}

func (s *Server) port() int {
	if s.cfg.Port > 0 {
		return s.cfg.Port
	}
	return config.DefaultPlexBridgePort
}

// Shutdown stops the server for good.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.quit:
		return nil
	default:
		close(s.quit) // apps' notification sockets end with it
	}
	s.link.stop()
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if s.httpSrv == nil {
		s.leave(short)
		return nil
	}
	err := s.httpSrv.Shutdown(short)
	if err != nil {
		_ = s.httpSrv.Close()
	}
	return err
}

func (s *Server) settings() config.PlexBridgeSettings {
	if s.deps.Settings != nil {
		cur, err := s.deps.Settings()
		if err == nil {
			s.last.Store(&cur)
			return cur
		}
		if last := s.last.Load(); last != nil {
			return *last
		}
	}
	return s.cfg
}

// name is what apps call the server. One of a profile's own carries the
// profile's name, so that apps with several of them can tell them apart.
func (s *Server) name() string {
	n := strings.TrimSpace(s.settings().ServerName)
	if n == "" {
		n = "mediastorm"
	}
	if s.only != nil {
		p, _ := s.deps.Users.Get(s.only.profile)
		// It goes into a header, which takes no line breaks and the like.
		who := strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, p.Name))
		if who != "" {
			n += " (" + who + ")"
		}
	}
	return n
}

// front does what every answer needs: the protocol header, CORS and preflight.
func (s *Server) front(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Plex-Protocol", "1.0")
		h.Set("Cache-Control", "no-cache")
		if origin := r.Header.Get("Origin"); origin != "" {
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin, X-Plex-Token")
			h.Set("Access-Control-Expose-Headers", "Location, Date, X-Plex-Container-Start, X-Plex-Container-Total-Size")
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS, DELETE, PUT, HEAD, PATCH")
				if ask := r.Header.Get("Access-Control-Request-Headers"); ask != "" {
					h.Set("Access-Control-Allow-Headers", ask)
				}
				h.Set("Access-Control-Max-Age", "1209600")
				h.Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// param reads an X-Plex-* value, which may come as header or in the query, in
// any case; the header wins. Other parameters are read from the query only.
func param(r *http.Request, name string) string {
	if strings.HasPrefix(name, "X-Plex-") {
		if v := r.Header.Get(name); v != "" {
			return v
		}
	}
	q := r.URL.Query()
	if v := q.Get(name); v != "" {
		return v
	}
	for k, v := range q {
		if strings.EqualFold(k, name) && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

func intParam(r *http.Request, name string, def int) int {
	if n, err := strconv.Atoi(param(r, name)); err == nil {
		return n
	}
	return def
}

func flag(r *http.Request, name string) bool {
	v := param(r, name)
	return v == "1" || strings.EqualFold(v, "true")
}

// coreError is a refusal by the core.
type coreError int

func (e coreError) Error() string { return "core: " + http.StatusText(int(e)) }

// core asks the Jellyfin bridge; out may be nil.
func (s *Server) core(r *http.Request, method, path string, q url.Values, body, out any) error {
	rec := httptest.NewRecorder()
	s.deps.Core.ServeAs(rec, s.coreRequest(r, method, path, q, body), who(r))
	if rec.Code >= 400 {
		return coreError(rec.Code)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		return fmt.Errorf("core %s: %w", path, err)
	}
	return nil
}

func (s *Server) coreRequest(r *http.Request, method, path string, q url.Values, body any) *http.Request {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	req := httptest.NewRequest(method, path, reader).WithContext(r.Context())
	req.RemoteAddr = r.RemoteAddr
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, h := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "User-Agent"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	return req
}

// pass streams a core answer to the client unchanged.
func (s *Server) pass(w http.ResponseWriter, r *http.Request, path string, q url.Values) {
	s.deps.Core.ServeAs(w, s.coreRequest(r, r.Method, path, q, nil), who(r))
}

// failWith turns a core error into an answer.
func failWith(w http.ResponseWriter, err error) {
	var ce coreError
	if errors.As(err, &ce) && (ce == http.StatusNotFound || ce == http.StatusForbidden || ce == http.StatusBadRequest || ce == http.StatusConflict) {
		fail(w, int(ce))
		return
	}
	log.Printf("[plex-bridge] %v", err)
	fail(w, http.StatusServiceUnavailable)
}
