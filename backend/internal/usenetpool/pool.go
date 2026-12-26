// Package usenetpool is mediastorm's NNTP connection pool. It runs one
// nntppool v5 client per provider and puts its own dispatcher in front of
// them: v5 picks providers by speed alone, counts connected rather than busy
// connections, gives up on a provider when its queue is full and cannot change
// its strategy at runtime, while mediastorm needs the two load modes users
// choose between (fill and balanced), waiting on every provider for the first
// free connection, and a mode switch without dropping connections.
//
// The dispatcher holds a slot per connection, so a request only reaches a
// provider that has a connection free for it. Because each v5 client knows
// only its own provider, the dispatcher also does what v5 would do between
// providers: it fails over from a provider that sends nothing in time, takes
// providers that keep failing (or refuse the login) out of rotation for a
// while, and keeps a slot busy while v5 drains a cancelled body. v5 handles
// everything on the wire (DATE pings, yEnc decoding and CRC, draining
// aborted bodies, timeouts within a request, reconnects).
package usenetpool

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	nntp "github.com/javi11/nntppool/v5"
)

// ErrArticleNotFoundInProviders is returned when every provider asked
// answered that it does not have the article.
var ErrArticleNotFoundInProviders = errors.New("the article is not found in any of your providers")

// An ErrArticleNotFoundInProviders also matches these where they apply.
var (
	// ErrArticleEmpty: at least one provider answered with an article that
	// holds no data (nothing at all, or something that is not yEnc).
	ErrArticleEmpty = errors.New("the article is empty")
	// ErrProviderUnavailable: at least one provider could not be asked, so
	// the article may still exist.
	ErrProviderUnavailable = errors.New("a provider could not be asked")
)

// errEmptyAnswer is a provider's successful answer without any data. It counts
// as a miss: another provider may hold the article.
var errEmptyAnswer = fmt.Errorf("usenetpool: provider sent an empty article: %w", nntp.ErrArticleNotFound)

// ErrNoProviders is returned by New without providers.
var ErrNoProviders = errors.New("usenetpool: no providers configured")

// ProviderConfig is one Usenet server.
type ProviderConfig struct {
	Host           string
	Port           int
	Username       string
	Password       string
	MaxConnections int
	TLS            bool
	// IdleTimeout closes a connection unused this long (0: never).
	IdleTimeout time.Duration
	// IsBackupProvider: only asked after every primary missed the article or
	// failed.
	IsBackupProvider bool
}

// ID names the provider in metrics and logs: host, plus the user when two
// accounts share a host.
func (p ProviderConfig) ID() string {
	if p.Username != "" {
		return p.Host + "+" + p.Username
	}
	return p.Host
}

// Config configures a pool.
type Config struct {
	Providers []ProviderConfig
	// LoadMode is the initial load mode; SetLoadMode changes it later.
	LoadMode LoadMode
	Logger   *slog.Logger
}

//go:generate go run go.uber.org/mock/mockgen@v0.6.0 -source=pool.go -destination=usenetpoolmock/pool.go -package=usenetpoolmock -exclude_interfaces=fetcher,LoadModeSetter

// Pool is what mediastorm needs from a connection pool.
type Pool interface {
	// Body streams an article's decoded body to w and returns how many
	// bytes reached w, also when it fails. After bytes reached w it does not
	// fail over to another provider (that would duplicate them).
	Body(ctx context.Context, msgID string, w io.Writer, groups []string) (int64, error)
	// BodyReader returns an article body as a reader with its yEnc headers.
	// Missing articles fail here, before the reader is returned.
	BodyReader(ctx context.Context, msgID string, groups []string) (ArticleBodyReader, error)
	// GetMetricsSnapshot returns the pool's counters.
	GetMetricsSnapshot() PoolMetricsSnapshot
	// Quit closes all connections; requests still running fail.
	Quit()
}

// LoadModeSetter is implemented by pools whose load mode can change at
// runtime without a rebuild.
type LoadModeSetter interface {
	SetLoadMode(LoadMode)
}

// fetcher is the part of an nntppool v5 client the pool uses (tests replace
// it).
type fetcher interface {
	Fetch(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error)
	Stats() nntp.ClientStats
	Close() error
}

type provider struct {
	cfg    ProviderConfig
	id     string
	client fetcher
	slots  int

	inUse int // guarded by pool.mu
	// failStreak counts failures in a row; downUntil is set when they took
	// the provider down (see markFailure). Both guarded by pool.mu.
	failStreak int
	downUntil  time.Time
	articles   atomic.Int64
	bytes      atomic.Int64
	errors     atomic.Int64
	missing    atomic.Int64
	lastOK     atomic.Int64 // unix nanos of the last delivered article
	lastFail   atomic.Int64 // unix nanos of the last failed request (not 430)
	speed      providerSpeed
}

type pool struct {
	providers []*provider
	log       *slog.Logger

	mu      sync.Mutex
	changed chan struct{} // closed and replaced whenever a slot frees up
	closed  bool

	loadMode atomic.Value // LoadMode
	rotation atomic.Uint64
}

// newClient builds the v5 client for one provider (tests replace it).
var newClient = func(ctx context.Context, p nntp.Provider) (fetcher, error) {
	return nntp.NewClient(ctx, []nntp.Provider{p})
}

// New starts a pool. Each provider gets a DATE ping (concurrently); New
// returns once every provider answered or failed, at most handshakeTimeout
// per step of the login. A provider that failed its ping is still added
// and is taken down by its first failed request.
func New(cfg Config) (Pool, error) {
	if len(cfg.Providers) == 0 {
		return nil, ErrNoProviders
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	p := &pool{log: log, changed: make(chan struct{})}
	p.loadMode.Store(ParseLoadMode(string(cfg.LoadMode)))

	seen := map[string]int{}
	for _, pc := range cfg.Providers {
		if pc.MaxConnections <= 0 {
			pc.MaxConnections = 1
		}
		id := pc.ID()
		if n := seen[id]; n > 0 {
			id = id + "#" + strconv.Itoa(n+1)
		}
		seen[pc.ID()]++
		p.providers = append(p.providers, &provider{cfg: pc, id: id, slots: pc.MaxConnections})
	}

	var wg sync.WaitGroup
	errs := make([]error, len(p.providers))
	for i, pr := range p.providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pr.client, errs[i] = newClient(context.Background(), v5Provider(pr.cfg, pr.id))
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		for _, pr := range p.providers {
			if pr.client != nil {
				_ = pr.client.Close()
			}
		}
		return nil, fmt.Errorf("usenetpool: %w", err)
	}
	for _, pr := range p.providers {
		for _, ps := range pr.client.Stats().Providers {
			if ps.Ping.Err != nil {
				log.Warn("Usenet provider did not answer its first ping", "provider", pr.id, "error", ps.Ping.Err)
				// Out of rotation until it answers a request (asked anyway when
				// no other provider is up).
				pr.failStreak = failuresBeforeDown
				pr.downUntil = nowFunc().Add(minDownTime)
			}
		}
	}
	return p, nil
}

const (
	// reconnectDelay re-adds a provider v5 dropped after a 502 (v5 keeps it
	// dropped for good without it). Short, because v5 drops the provider
	// for every request on that client, not just the connection that got
	// the 502; the dispatcher keeps away from it meanwhile (markFailure).
	reconnectDelay = 5 * time.Second
	// responseTimeout is how long a provider may take to start answering a
	// request. Left to itself v5 gives up after 2 s and closes the connection,
	// but some providers now and then take 2 to 3.5 s for an article they do
	// have. Where another provider can take over, firstByteTimeout is shorter.
	responseTimeout = 5 * time.Second
)

// handshakeTimeout bounds dialling, TLS and each read of the login (the
// greeting, AUTHINFO, the DATE ping). v5 sets no read deadline for those,
// so a server that accepts the connection and never answers (plain NNTP on a
// TLS port) would hang New and the connection for good. A var for tests.
var handshakeTimeout = 15 * time.Second

// warmConnections is how many connections per provider stay open without
// traffic.
const warmConnections = 2

// Backoff between dials after failed connects or logins: v5 redials a warm
// slot a second after it fails, which a wrong password or a closed account
// would turn into a login every second for good. Vars for tests.
var (
	minLoginBackoff = 5 * time.Second
	maxLoginBackoff = 5 * time.Minute
)

// loginGuard counts a provider's failed connects and logins in a row, and
// makes the next dial wait the longer the more there were.
type loginGuard struct {
	failures atomic.Int32
}

func (g *loginGuard) failed() { g.failures.Add(1) }

func (g *loginGuard) succeeded() { g.failures.Store(0) }

func (g *loginGuard) backoff() time.Duration {
	n := g.failures.Load()
	if n <= 0 {
		return 0
	}
	d := minLoginBackoff
	for i := int32(1); i < n && d < maxLoginBackoff; i++ {
		d *= 2
	}
	return min(d, maxLoginBackoff)
}

func (g *loginGuard) wait(ctx context.Context) error {
	d := g.backoff()
	if d == 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func v5Provider(pc ProviderConfig, name string) nntp.Provider {
	host := pc.Host
	if pc.Port > 0 {
		host = net.JoinHostPort(pc.Host, strconv.Itoa(pc.Port))
	}
	p := nntp.Provider{
		Host:           host,
		Name:           name,
		Auth:           nntp.Auth{Username: pc.Username, Password: pc.Password},
		Connections:    pc.MaxConnections,
		IdleTimeout:    pc.IdleTimeout,
		ReconnectDelay: reconnectDelay,
		AttemptTimeout: responseTimeout,
		// A warm floor, as the v2 pool kept: without it every request that
		// finds no idle connection (at the start of playback, after 10 s
		// without traffic, or while the last connection drains a cancelled
		// body) waits for a dial and login, about a second per provider.
		// v5 redials these slots a second after a failure; the dialer backs
		// off after failed logins instead (loginGuard).
		MinConnections: min(warmConnections, pc.MaxConnections),
		Factory:        dialer(host, pc, &loginGuard{}),
	}
	if pc.TLS {
		// Unused while Factory is set, kept for v5's own reporting.
		p.TLSConfig = tlsConfig(pc)
	}
	return p
}

func tlsConfig(pc ProviderConfig) *tls.Config {
	return &tls.Config{ServerName: pc.Host, MinVersion: tls.VersionTLS12}
}

// dialer opens a provider connection with handshakeTimeout on the dial, the
// TLS handshake and the login that v5 runs on it next.
func dialer(addr string, pc ProviderConfig, guard *loginGuard) nntp.ConnFactory {
	return func(ctx context.Context) (net.Conn, error) {
		if err := guard.wait(ctx); err != nil {
			return nil, err
		}
		d := net.Dialer{Timeout: handshakeTimeout, KeepAlive: 30 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			guard.failed()
			return nil, err
		}
		if pc.TLS {
			tc := tls.Client(conn, tlsConfig(pc))
			hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
			err := tc.HandshakeContext(hctx)
			cancel()
			if err != nil {
				_ = conn.Close()
				guard.failed()
				return nil, err
			}
			conn = tc
		}
		return newLoginConn(conn, handshakeTimeout, guard)
	}
}

// loginConn keeps a deadline on a fresh connection until v5 sets its own.
// v5 clears deadlines (a zero time) while it reads the login, which would
// let a silent server block it forever; those clears are ignored until v5
// sets its first real deadline, which it does for every request.
//
// It also tells the provider's loginGuard how the login went: v5 sets its
// first real deadline only once logged in, while an error status or a
// failed read before that is a failed login.
type loginConn struct {
	net.Conn
	guard *loginGuard
	mu    sync.Mutex
	owned bool // v5 set a deadline of its own
	// failed is set once this connection's login counted as failed.
	failed bool
}

func newLoginConn(c net.Conn, timeout time.Duration, guard *loginGuard) (net.Conn, error) {
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = c.Close()
		guard.failed()
		return nil, err
	}
	return &loginConn{Conn: c, guard: guard}, nil
}

func (c *loginConn) pass(t time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.IsZero() && !c.owned {
		c.owned = true
		if !c.failed {
			c.guard.succeeded()
		}
	}
	return c.owned
}

// Read watches the login's replies: a 4xx or 5xx status (a full account,
// a wrong password, service unavailable) or a failed read counts as a
// failed login.
func (c *loginConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owned || c.failed {
		return n, err
	}
	if err != nil || (n > 0 && (b[0] == '4' || b[0] == '5')) {
		c.failed = true
		c.guard.failed()
	}
	return n, err
}

func (c *loginConn) SetDeadline(t time.Time) error {
	if !c.pass(t) {
		return nil
	}
	return c.Conn.SetDeadline(t)
}

func (c *loginConn) SetReadDeadline(t time.Time) error {
	if !c.pass(t) {
		return nil
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *loginConn) SetWriteDeadline(t time.Time) error {
	if !c.pass(t) {
		return nil
	}
	return c.Conn.SetWriteDeadline(t)
}

// normalizeMessageID strips the angle brackets v5 adds itself.
func normalizeMessageID(id string) string {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "<")
	return strings.TrimSuffix(id, ">")
}

// Body implements Pool.
func (p *pool) Body(ctx context.Context, msgID string, w io.Writer, _ []string) (int64, error) {
	return p.body(ctx, msgID, w, nil)
}

var errFirstByteTimeout = errors.New("usenetpool: provider sent nothing in time")
