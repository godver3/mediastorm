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
	"syscall"
	"time"

	nntp "github.com/javi11/nntppool/v5"
)

// ErrArticleNotFoundInProviders is returned when every provider asked
// answered that it does not have the article.
var ErrArticleNotFoundInProviders = errors.New("the article is not found in any of your providers")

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

// body fetches one article: providers in load-mode order, waiting for the
// first free connection, moving on after a miss or a failure while nothing
// has reached w; backups only after every primary missed or failed.
// Providers that are down (see markFailure) are skipped while another one
// can serve. It is "not found" only when every provider asked said so; a
// provider that could not serve at all says nothing about the article.
func (p *pool) body(ctx context.Context, msgID string, w io.Writer, hooks *fetchHooks) (int64, error) {
	id := normalizeMessageID(msgID)
	if id == "" {
		return 0, nntp.ErrNoMessageID
	}
	if w == nil {
		w = io.Discard
	}
	tried := make([]bool, len(p.providers))
	// retried marks providers already given a second try after their
	// connection died under the request.
	retried := make([]bool, len(p.providers))
	var failErr error // the last failure other than a miss
	var downErr error // the last failure that took a provider down
	down := 0         // attempts on providers that could not serve
	missed, asked := 0, 0
	for _, backups := range []bool{false, true} {
		for {
			pr, err := p.acquire(ctx, tried, backups)
			if err != nil {
				if errors.Is(err, errNoCandidate) {
					break
				}
				return 0, err
			}
			res := p.attempt(ctx, pr, id, w, hooks, p.hasAlternative(tried, pr))
			err = res.err
			if err == nil {
				return res.n, nil
			}
			if res.n > 0 || res.writerFailed || ctx.Err() != nil {
				return res.n, err
			}
			if i := p.index(pr); !res.down && !retried[i] && connectionDied(err) {
				// A pooled connection the server had already closed (after an
				// aborted article, say). v5 retries that on a fresh connection
				// itself, but under load the retry can meet the dying socket
				// too; with one provider the request would fail. Once more.
				retried[i] = true
				continue
			}
			for i, other := range p.providers {
				// Accounts on one server share its storage: a miss on one is
				// a miss on all of them.
				if other == pr || (errors.Is(err, nntp.ErrArticleNotFound) && sameServer(other.cfg, pr.cfg)) {
					tried[i] = true
				}
			}
			switch {
			case errors.Is(err, nntp.ErrArticleNotFound):
				asked++
				missed++
			case res.down:
				// The provider cannot serve anything right now.
				downErr = err
				down++
			default:
				asked++
				failErr = err
			}
		}
	}
	switch {
	case asked == 0 && downErr != nil:
		return 0, fmt.Errorf("usenetpool: no provider available for %s: %w", id, downErr)
	case asked == 0:
		return 0, fmt.Errorf("usenetpool: no provider available for %s", id)
	case missed == asked:
		for _, t := range tried {
			if !t {
				down++
			}
		}
		return 0, &notFoundError{id: id, unavailable: down}
	default:
		return 0, fmt.Errorf("usenetpool: article %s: %w", id, failErr)
	}
}

// notFoundError is ErrArticleNotFoundInProviders, with the number of
// providers that could not be asked (down, or failing before they could
// answer). Playback treats it as not found; a health probe must not.
type notFoundError struct {
	id          string
	unavailable int
}

func (e *notFoundError) Error() string {
	return ErrArticleNotFoundInProviders.Error() + ": " + e.id
}

func (e *notFoundError) Unwrap() error { return ErrArticleNotFoundInProviders }

func (p *pool) index(pr *provider) int {
	for i, other := range p.providers {
		if other == pr {
			return i
		}
	}
	return -1
}

// connectionDied reports a request that failed because its connection was
// gone, not because of anything the provider answered.
func connectionDied(err error) bool {
	return errors.Is(err, nntp.ErrConnectionDied) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}

func sameServer(a, b ProviderConfig) bool {
	return strings.EqualFold(a.Host, b.Host) && a.Port == b.Port
}

// fetchHooks lets a caller watch a fetch: onMeta gets the yEnc headers of
// each attempt, onDone the provider that delivered the article and whether
// it failed its CRC check.
type fetchHooks struct {
	onStart func() // an attempt on another provider begins
	onMeta  func(nntp.YEncMeta)
	onDone  func(provider string, crcMismatch bool)
}

const (
	// firstByteTimeout fails an attempt over to another provider when
	// neither the yEnc headers nor a body byte arrived in time. Without it a
	// provider that stops answering holds the request until v5's own
	// timeouts (8 s and more), while v5's failover only works between the
	// providers of one client. Only used when another provider is left.
	firstByteTimeout = 2500 * time.Millisecond
	// assumedPartSize stands in for an article whose headers never came.
	assumedPartSize = 768 << 10
	// maxDrainHold caps how long a slot stays held after a cancelled body.
	maxDrainHold = 3 * time.Second
)

var errFirstByteTimeout = errors.New("usenetpool: provider sent nothing in time")

type fetchResult struct {
	n            int64
	writerFailed bool // the caller's writer, not the provider, failed
	down         bool // the failure marked the provider down
	hold         time.Duration
	err          error
}

// attempt runs fetchFrom on an acquired slot and gives the slot back, after
// the drain time fetchFrom asks for.
func (p *pool) attempt(ctx context.Context, pr *provider, id string, w io.Writer, hooks *fetchHooks, canFailOver bool) fetchResult {
	released := false
	defer func() {
		if !released {
			p.release(pr) // fetchFrom panicked
		}
	}()
	res := p.fetchFrom(ctx, pr, id, w, hooks, canFailOver)
	released = true
	p.releaseAfter(pr, res.hold)
	return res
}

// fetchFrom asks one provider for the article and keeps its counters.
func (p *pool) fetchFrom(ctx context.Context, pr *provider, id string, w io.Writer, hooks *fetchHooks, canFailOver bool) (res fetchResult) {
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		started  atomic.Bool
		timedOut atomic.Bool
		partSize atomic.Int64
	)
	if hooks != nil && hooks.onStart != nil {
		hooks.onStart()
	}
	sw := &safeWriter{w: w, cancel: cancel, started: &started}
	onMeta := func(m nntp.YEncMeta) {
		started.Store(true)
		partSize.Store(m.PartSize)
		if hooks != nil && hooks.onMeta != nil {
			hooks.onMeta(m)
		}
	}
	// Whether this attempt has to wait for v5 to dial a connection: a slow
	// connect is not a silent provider (see the first-byte timeout below).
	// Checked for every attempt, not only failover ones: a caller that gives
	// up (a health probe cancels its siblings once one sample decides) must
	// not count a dial in progress against the provider either.
	cold := p.mustDial(pr)
	if canFailOver {
		t := time.AfterFunc(firstByteTimeout, func() {
			if !started.Load() {
				timedOut.Store(true)
				cancel()
			}
		})
		defer t.Stop()
	}
	start := time.Now()
	body, err := pr.client.Fetch(attemptCtx, nntp.Req{MessageID: id, Writer: sw, OnMeta: onMeta})
	n, werr := sw.finish()
	res.n = n
	if timedOut.Load() && n == 0 && ctx.Err() == nil {
		err = errFirstByteTimeout
	}
	if werr != nil || (err != nil && ctx.Err() != nil) {
		// Cancelled mid-body (the caller's writer failed, or the caller went
		// away). v5 drains the rest of a body up to 1 MiB to keep the
		// connection in step and closes the connection beyond that; until
		// the drain is done the connection is not free, so the slot stays
		// held for about as long.
		// started, not n: a reader closed while v5's first write was
		// blocked in the pipe has n == 0, yet v5 still drains the body.
		if n > 0 || started.Load() || partSize.Load() > 0 {
			res.hold = pr.drainTime(n, partSize.Load())
		} else if !started.Load() && !cold && time.Since(start) >= firstByteTimeout {
			// The caller gave up on a provider that sent nothing on a
			// connection it already had: count it, so a silent provider is
			// not picked again and again.
			p.markFailure(pr, errFirstByteTimeout)
		}
		if werr != nil {
			res.writerFailed, res.err = true, werr
			return res
		}
		res.err = err
		return res
	}
	crcMismatch := false
	if errors.Is(err, nntp.ErrCRCMismatch) {
		// The bytes were already streamed; a bad CRC is a damaged article,
		// which the player gets to see as is (the v2 pool did not even
		// check). Logged so it is noticed.
		p.log.Warn("Usenet article failed its yEnc CRC check", "provider", pr.id, "message_id", id)
		err, crcMismatch = nil, true
	}
	if err != nil {
		if errors.Is(err, nntp.ErrArticleNotFound) {
			pr.missing.Add(1)
			pr.speed.recordMiss()
			p.markOK(pr)
		} else if !cold || !errors.Is(err, errFirstByteTimeout) {
			// A first-byte timeout while still dialling fails over but is not
			// counted against the provider. TCP connects sometimes take
			// seconds, and with 10 s idle timeouts a lightly used provider
			// dials for most requests, so counting these took healthy
			// providers out of rotation. v5 keeps dialling in its own slot; a
			// dial that fails comes back as an error and counts then.
			res.down = p.markFailure(pr, err)
		}
		res.err = err
		return res
	}
	pr.articles.Add(1)
	pr.bytes.Add(n)
	pr.lastOK.Store(time.Now().UnixNano())
	p.markOK(pr)
	if hooks != nil && hooks.onDone != nil {
		hooks.onDone(pr.id, crcMismatch)
	}
	if body != nil && body.BytesDecoded > 0 {
		pr.speed.recordSpeed(int64(body.BytesDecoded), time.Since(start))
	} else {
		pr.speed.recordSpeed(n, time.Since(start))
	}
	return res
}

// drainTime estimates how long v5 needs to drain the rest of a cancelled
// body: nothing when the rest is over v5's 1 MiB drain limit (it closes the
// connection instead), otherwise the rest at the provider's recent speed.
func (pr *provider) drainTime(got, partSize int64) time.Duration {
	if partSize <= 0 {
		partSize = assumedPartSize
	}
	rest := partSize - got
	if rest <= 0 || rest > 1<<20 {
		return 0
	}
	msPerMB, _, _ := pr.speed.stats(nowFunc())
	if msPerMB <= 0 {
		msPerMB = 1000 // unmeasured: assume 1 MB/s
	}
	d := time.Duration(float64(rest) / (1 << 20) * msPerMB * float64(time.Millisecond))
	return min(d, maxDrainHold)
}

// safeWriter passes bytes on to the caller's writer and counts them. A write
// error is kept and the request cancelled, but never returned to v5: v5 would
// stop reading mid-article and leave the rest on the connection for the next
// request. Once finish is called, late writes are dropped.
type safeWriter struct {
	mu      sync.Mutex
	w       io.Writer
	n       int64
	err     error
	done    bool
	cancel  context.CancelFunc
	started *atomic.Bool
}

func (s *safeWriter) Write(b []byte) (int, error) {
	if s.started != nil {
		s.started.Store(true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || s.err != nil {
		return len(b), nil
	}
	n, err := s.w.Write(b)
	s.n += int64(n)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.err = err
		s.cancel()
	}
	return len(b), nil
}

func (s *safeWriter) finish() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	return s.n, s.err
}

// Quit implements Pool.
func (p *pool) Quit() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, pr := range p.providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = pr.client.Close()
		}()
	}
	wg.Wait()
}

// mustDial reports whether pr has no open connection to spare for a request
// that already holds one of its slots: v5 then dials before sending BODY.
func (p *pool) mustDial(pr *provider) bool {
	if pr.client == nil {
		return false
	}
	p.mu.Lock()
	others := pr.inUse - 1
	p.mu.Unlock()
	open := 0
	for _, ps := range pr.client.Stats().Providers {
		open += ps.ActiveConnections
	}
	return open <= others
}
