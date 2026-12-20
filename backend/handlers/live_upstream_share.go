package handlers

import (
	"context"
	"errors"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Live upstream sharing.
//
// Every live HLS session runs its own FFmpeg, and each FFmpeg used to open its own connection to
// the provider. Two devices on the same channel therefore meant two connections on one IPTV
// account. Most accounts allow exactly one, so the provider kept dropping the older connection,
// FFmpeg reconnected and dropped the other one, and both viewers saw their picture jump back a few
// seconds every ~5s ("Stream ends prematurely ... Will reconnect", timestamp discontinuity).
//
// The hub keeps one upstream connection per channel and fans its MPEG-TS bytes out to the stdin
// of every session's FFmpeg. Sessions stay independent (their own playlist, segment numbering,
// target-specific output and restart supervision); only the provider connection is shared. The
// connection closes as soon as the last session lets go, so a channel switch frees the account
// slot immediately.

const (
	liveUpstreamReadChunk            = 32 * 1024
	liveUpstreamPrimeBytes           = 4 * 1024 * 1024  // a few seconds a late joiner can start from at once
	liveUpstreamSubscriberLag        = 32 * 1024 * 1024 // bytes queued per subscriber before it is dropped
	liveUpstreamSubscriberSlots      = 16384            // queue slots; reads can be tiny, so the byte budget is the real limit
	liveUpstreamReadTimeout          = 20 * time.Second
	liveUpstreamMaxReconnects        = 3
	liveUpstreamHealthyAfter         = 10 * time.Second // a connection that lasted this long resets the reconnect budget
	mpegTSPacketSize                 = 188
	mpegTSSyncByte              byte = 0x47
)

var (
	// errLiveUpstreamNotTS means the source answered with an HLS playlist rather than a
	// transport stream. FFmpeg has to read those itself, so the caller falls back to that.
	errLiveUpstreamNotTS = errors.New("live upstream is not an MPEG-TS stream")
	errLiveUpstreamLag   = errors.New("live upstream subscriber fell behind")
)

type liveUpstreamOpener func(ctx context.Context) (io.ReadCloser, error)

// liveUpstreamSource says how to open a channel's provider connection. Reconnect mirrors FFmpeg's
// -reconnect_streamed for IPTV: a dropped connection is reopened in place so viewers only see a
// discontinuity. Without it (HDHomeRun tuners) the end of the stream ends every subscriber and
// each session's supervisor decides what happens next, as before sharing.
type liveUpstreamSource struct {
	open      liveUpstreamOpener
	reconnect bool
}

type liveUpstreamHub struct {
	mu      sync.Mutex
	streams map[string]*liveUpstream
	// aliases maps a channel as a client asked for it (liveShareAlias) to the provider connection
	// a session resolved it to. Stalker links and Stremio resources resolve to a fresh URL on every
	// tune, so the direct stream for the same channel can only find the session's connection
	// through the channel it asked for.
	aliases map[string]liveUpstreamAlias
}

type liveUpstreamAlias struct {
	key string
	at  time.Time
}

// liveUpstreamAliasTTL bounds how long an alias whose connection is gone is kept.
const liveUpstreamAliasTTL = time.Minute

var sharedLiveUpstreams = newLiveUpstreamHub()

func newLiveUpstreamHub() *liveUpstreamHub {
	return &liveUpstreamHub{streams: make(map[string]*liveUpstream), aliases: make(map[string]liveUpstreamAlias)}
}

// liveShareAlias names a channel as the client asked for it: its live source, the channel URL
// before any Stalker or Stremio resolution, and the Stremio stream picked.
func liveShareAlias(sourceID, requestedURL, stremioStreamIndex string) string {
	requestedURL = strings.TrimSpace(requestedURL)
	if requestedURL == "" {
		return ""
	}
	return strings.TrimSpace(sourceID) + "\x00" + requestedURL + "\x00" + strings.TrimSpace(stremioStreamIndex)
}

// Alias records that alias resolved to the connection for key.
func (h *liveUpstreamHub) Alias(alias, key string) {
	if alias == "" || key == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for name, entry := range h.aliases {
		if h.streams[entry.key] == nil && now.Sub(entry.at) > liveUpstreamAliasTTL {
			delete(h.aliases, name)
		}
	}
	h.aliases[alias] = liveUpstreamAlias{key: key, at: now}
}

// AliasKey returns the connection key alias resolved to, or "".
func (h *liveUpstreamHub) AliasKey(alias string) string {
	if alias == "" {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.aliases[alias].key
}

// JoinChannel joins the connection for key, or else the one alias resolved to (see Join).
func (h *liveUpstreamHub) JoinChannel(key, alias string) (*liveUpstreamSubscriber, string) {
	if sub := h.Join(key); sub != nil {
		return sub, key
	}
	if aliased := h.AliasKey(alias); aliased != "" && aliased != key {
		if sub := h.Join(aliased); sub != nil {
			return sub, aliased
		}
	}
	return nil, ""
}

// Streaming reports whether a connection for key, or the one alias resolved to, is open.
func (h *liveUpstreamHub) Streaming(key, alias string) bool {
	return h.Subscribers(key) > 0 || h.Subscribers(h.AliasKey(alias)) > 0
}

type liveUpstream struct {
	hub    *liveUpstreamHub
	key    string
	label  string
	source liveUpstreamSource
	ctx    context.Context
	cancel context.CancelFunc

	ready   chan struct{} // closed once the first open finished; openErr is set on failure
	openErr error

	mu          sync.Mutex
	body        io.ReadCloser
	subscribers map[*liveUpstreamSubscriber]struct{}
	prime       [][]byte
	primeBytes  int
	ended       bool
}

type liveUpstreamSubscriber struct {
	upstream *liveUpstream
	chunks   chan []byte
	done     chan struct{}
	pending  []byte
	queued   atomic.Int64 // bytes in chunks not yet taken by Read

	mu        sync.Mutex
	err       error
	closeOnce sync.Once
}

// liveUpstreamShareKey identifies the provider connection a live session would open, or returns
// "" when the input cannot be relayed as raw bytes (HLS playlists, non-HTTP transports).
func liveUpstreamShareKey(path string, tuning LiveTuningSettings) string {
	if tuning.ForceHLSInput || inputLooksLikeHLS(path) {
		return ""
	}
	parsed, err := url.Parse(strings.TrimSpace(path))
	if err != nil {
		return ""
	}
	if scheme := strings.ToLower(parsed.Scheme); scheme != "http" && scheme != "https" {
		return ""
	}
	headerKeys := make([]string, 0, len(tuning.RequestHeaders))
	for key := range tuning.RequestHeaders {
		headerKeys = append(headerKeys, key)
	}
	sort.Strings(headerKeys)
	var b strings.Builder
	b.WriteString(strings.TrimSpace(path))
	b.WriteString("\x00")
	b.WriteString(strings.TrimSpace(tuning.ProxyURL))
	if tuning.HDHomeRunInput {
		b.WriteString("\x00hdhomerun")
	}
	for _, key := range headerKeys {
		b.WriteString("\x00")
		b.WriteString(strings.ToLower(key))
		b.WriteString("=")
		b.WriteString(tuning.RequestHeaders[key])
	}
	return b.String()
}

// Subscribe attaches to the channel's upstream, opening it when nobody is reading it yet. The
// first subscriber gets the open error directly, matching what a private connection would have
// returned. `shared` reports whether another session already held the connection.
func (h *liveUpstreamHub) Subscribe(key, label string, source liveUpstreamSource) (sub *liveUpstreamSubscriber, shared bool, err error) {
	for {
		h.mu.Lock()
		upstream := h.streams[key]
		if upstream == nil {
			ctx, cancel := context.WithCancel(context.Background())
			upstream = &liveUpstream{
				hub: h, key: key, label: label, source: source, ctx: ctx, cancel: cancel,
				ready:       make(chan struct{}),
				subscribers: make(map[*liveUpstreamSubscriber]struct{}),
			}
			h.streams[key] = upstream
			sub = upstream.newSubscriber()
			h.mu.Unlock()

			body, openErr := source.open(ctx)
			if openErr != nil {
				upstream.openErr = openErr
				upstream.finish(openErr)
				close(upstream.ready)
				return nil, false, openErr
			}
			upstream.mu.Lock()
			upstream.body = body
			upstream.mu.Unlock()
			close(upstream.ready)
			go upstream.run(body)
			return sub, false, nil
		}
		h.mu.Unlock()

		<-upstream.ready
		if upstream.openErr != nil {
			// The opener this one waited on failed; try for itself rather than inherit an error
			// that may have been transient.
			upstream.waitRemoved()
			continue
		}
		if sub := upstream.attach(); sub != nil {
			return sub, true, nil
		}
		// Ended between lookup and attach (last viewer left, upstream died). Open a fresh one.
		upstream.waitRemoved()
	}
}

// Join attaches to the channel's upstream only when another session already holds it open, and
// returns nil otherwise. The direct live stream uses it so a channel opened full screen from the
// guide's preview rides the preview's connection (starting at once from the primed bytes) rather
// than opening a second one; with nobody on the channel it keeps its own private connection.
func (h *liveUpstreamHub) Join(key string) *liveUpstreamSubscriber {
	if key == "" {
		return nil
	}
	h.mu.Lock()
	upstream := h.streams[key]
	h.mu.Unlock()
	if upstream == nil {
		return nil
	}
	select {
	case <-upstream.ready:
	default:
		return nil
	}
	if upstream.openErr != nil {
		return nil
	}
	return upstream.attach()
}

// joinedLiveBody ends a joined subscriber with the request, so a blocked Read returns when the
// client goes away.
func joinedLiveBody(ctx context.Context, sub *liveUpstreamSubscriber) io.ReadCloser {
	go func() {
		select {
		case <-ctx.Done():
			_ = sub.Close()
		case <-sub.done:
		}
	}()
	return sub
}

// Subscribers reports how many sessions currently read the upstream for key.
func (h *liveUpstreamHub) Subscribers(key string) int {
	h.mu.Lock()
	upstream := h.streams[key]
	h.mu.Unlock()
	if upstream == nil {
		return 0
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return len(upstream.subscribers)
}
