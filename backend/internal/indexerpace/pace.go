// Package indexerpace spaces out requests to indexers that block an address
// for sending too many at once.
//
// NZBgeek does: measured on 2026-12-30, the eleventh request within 3.5 seconds
// was answered with HTTP 429 and "Retry-After: 1800", and every request from
// that address was refused for the next 30 minutes. One title search sends
// several queries at the same time, so a few of them in a row are enough.
//
// Every request to a paced host (searches, NZB downloads, caps, admin tests)
// takes its turn here. Other indexers are not affected.
package indexerpace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"novastream/internal/providerbreaker"
)

const (
	burst    = 3
	interval = 3 * time.Second

	// MaxSearchWait bounds how long a search waits for its turn: the results of
	// the other indexers wait for it.
	MaxSearchWait = 10 * time.Second
	// MaxDownloadWait is longer, because a refused download moves playback on to
	// another release.
	MaxDownloadWait = 20 * time.Second

	// minBlock is the shortest Retry-After taken at its word. A few seconds is an
	// anti-hammer hint that says nothing about an exhausted quota.
	minBlock = time.Minute
)

// ErrBusy reports a request that was not sent because too many others were
// already waiting. Unlike a pause, asking again shortly will work.
var ErrBusy = errors.New("too many requests waiting for this indexer")

// Kind says what a request is for.
type Kind int

const (
	Search Kind = iota
	// Download is an NZB grab. A viewer is waiting for it, so it goes before
	// queued searches.
	Download
)

var nzbgeek = newPacer(burst, interval)

func pacerFor(host string) *pacer {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "nzbgeek.info" || strings.HasSuffix(host, ".nzbgeek.info") {
		return nzbgeek
	}
	return nil
}

// Paced reports whether requests to host (without a port) are spaced out.
func Paced(host string) bool { return pacerFor(host) != nil }

// Wait blocks until a request to host may be sent. It returns at once for hosts
// that are not paced. Call it before starting the request's own timeout. An
// error means the request must not be sent.
func Wait(ctx context.Context, host string, kind Kind) error {
	p := pacerFor(host)
	if p == nil {
		return nil
	}
	maxWait := MaxSearchWait
	if kind == Download {
		maxWait = MaxDownloadWait
	}
	return p.wait(ctx, kind, maxWait)
}

// RecordRateLimit pauses provider after it answered with a rate limit and
// returns when the pause ends. A paced host is paused for exactly as long as it
// asked, and its waiting requests are dropped; every other indexer gets the
// breaker's usual cooldown.
func RecordRateLimit(breaker *providerbreaker.Breaker, provider, host string, header http.Header) time.Time {
	now := time.Now()
	hint := providerbreaker.RetryHint(header, now)
	p := pacerFor(host)
	if p == nil || hint < minBlock {
		return breaker.RecordRateLimit(provider, hint)
	}
	until := breaker.RecordPause(provider, hint)
	p.block(now.Add(hint))
	return until
}

// Reset forgets blocks and used turns. The pacers are shared by the whole
// process, so tests that send requests to a paced host start with it.
func Reset() {
	nzbgeek.mu.Lock()
	defer nzbgeek.mu.Unlock()
	nzbgeek.tokens, nzbgeek.last, nzbgeek.blocked = nzbgeek.burst, time.Now(), time.Time{}
}

type waiter struct {
	kind Kind
	// done receives nil when the request may be sent.
	done chan error
}

// pacer is a token bucket with a queue: downloads first, then in order of
// arrival.
type pacer struct {
	mu       sync.Mutex
	burst    float64
	interval time.Duration
	tokens   float64
	last     time.Time
	blocked  time.Time
	queue    []*waiter
	timer    *time.Timer
}

func newPacer(burst int, interval time.Duration) *pacer {
	return &pacer{burst: float64(burst), interval: interval, tokens: float64(burst), last: time.Now()}
}

func blockedError(until time.Time) error {
	return fmt.Errorf("indexer refuses requests from this server until %s (too many requests)", until.Format(time.RFC3339))
}

func (p *pacer) wait(ctx context.Context, kind Kind, maxWait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	now := time.Now()
	if now.Before(p.blocked) {
		until := p.blocked
		p.mu.Unlock()
		return blockedError(until)
	}
	p.refillLocked(now)
	at := len(p.queue)
	if kind == Download {
		if i := slices.IndexFunc(p.queue, func(w *waiter) bool { return w.kind != Download }); i >= 0 {
			at = i
		}
	}
	// Refuse now what would only be refused after waiting.
	if time.Duration((float64(at+1)-p.tokens)*float64(p.interval)) > maxWait {
		p.mu.Unlock()
		return ErrBusy
	}
	w := &waiter{kind: kind, done: make(chan error, 1)}
	p.queue = slices.Insert(p.queue, at, w)
	p.dispatchLocked(now)
	p.mu.Unlock()

	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		return p.leave(w, ctx.Err())
	case <-timer.C:
		// Downloads that arrived later went first.
		return p.leave(w, ErrBusy)
	}
}

// leave takes w out of the queue. A turn it was given at the same moment is
// handed back.
func (p *pacer) leave(w *waiter, reason error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if i := slices.Index(p.queue, w); i >= 0 {
		p.queue = slices.Delete(p.queue, i, i+1)
	} else if err := <-w.done; err == nil {
		p.refillLocked(now)
		p.tokens = min(p.burst, p.tokens+1)
	}
	p.dispatchLocked(now)
	return reason
}

// block refuses every request until the given time, waiting ones included.
func (p *pacer) block(until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if until.After(p.blocked) {
		p.blocked = until
	}
	for _, w := range p.queue {
		w.done <- blockedError(p.blocked)
	}
	p.queue = nil
}

func (p *pacer) refillLocked(now time.Time) {
	if elapsed := now.Sub(p.last); elapsed > 0 {
		p.tokens = min(p.burst, p.tokens+float64(elapsed)/float64(p.interval))
		p.last = now
	}
}

// dispatchLocked gives waiting requests their turn and schedules the next one.
func (p *pacer) dispatchLocked(now time.Time) {
	p.refillLocked(now)
	for len(p.queue) > 0 && p.tokens >= 1 {
		p.tokens--
		p.queue[0].done <- nil
		p.queue = slices.Delete(p.queue, 0, 1)
	}
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	if len(p.queue) > 0 {
		// A millisecond more, so rounding never wakes it just too early.
		next := time.Duration((1-p.tokens)*float64(p.interval)) + time.Millisecond
		p.timer = time.AfterFunc(next, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.dispatchLocked(time.Now())
		})
	}
}
