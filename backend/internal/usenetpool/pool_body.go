package usenetpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	nntp "github.com/javi11/nntppool/v5"
)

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
	empty := false // a provider answered with an article that holds nothing
	for _, backups := range []bool{false, true} {
		for {
			pr, err := p.acquire(ctx, tried, backups, hooks.avoid())
			if err != nil {
				if errors.Is(err, errNoCandidate) {
					break
				}
				return 0, err
			}
			hooks.noteAttempt(pr)
			res := p.attempt(ctx, pr, id, w, hooks, !hooks.patient() && p.hasAlternative(tried, pr))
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
				empty = empty || res.empty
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
		return 0, &notFoundError{id: id, unavailable: down, empty: empty}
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
	empty       bool // also ErrArticleEmpty
}

func (e *notFoundError) Error() string {
	if e.empty {
		return ErrArticleNotFoundInProviders.Error() + ": " + e.id + " (" + ErrArticleEmpty.Error() + ")"
	}
	return ErrArticleNotFoundInProviders.Error() + ": " + e.id
}

func (e *notFoundError) Is(target error) bool {
	return e.empty && target == ErrArticleEmpty || e.unavailable > 0 && target == ErrProviderUnavailable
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
	leg     *backupLeg // set for the requests of BodyWithBackup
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

type fetchResult struct {
	n            int64
	writerFailed bool // the caller's writer, not the provider, failed
	down         bool // the failure marked the provider down
	empty        bool // the provider answered with an article that holds nothing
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
		// zeroFile: the yEnc headers name a file of 0 bytes, whose article
		// rightly holds nothing.
		zeroFile atomic.Bool
	)
	if hooks != nil && hooks.onStart != nil {
		hooks.onStart()
	}
	sw := &safeWriter{w: w, cancel: cancel, started: &started}
	onMeta := func(m nntp.YEncMeta) {
		started.Store(true)
		partSize.Store(m.PartSize)
		zeroFile.Store(m.FileSize == 0)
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
	if err == nil && n == 0 && !zeroFile.Load() {
		// "222 body follows" and then no data: an empty body, or one that is
		// not yEnc, which v5 drops. v5 reports a success; passed on as one,
		// the reader would take the article for complete and leave its bytes
		// out of the file.
		wireBytes := 0
		if body != nil {
			wireBytes = body.BytesConsumed
		}
		p.log.Warn("Usenet provider sent an empty article", "provider", pr.id, "message_id", id, "wire_bytes", wireBytes)
		res.empty, err = true, errEmptyAnswer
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
