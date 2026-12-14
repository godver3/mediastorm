package handlers

import (
	"context"
	"sync"
	"time"

	"novastream/models"
)

func newSliceCandidateSource(candidates []models.NZBResult) *sliceCandidateSource {
	ch := make(chan streamedCandidate, len(candidates))
	for i, c := range candidates {
		ch <- streamedCandidate{idx: i, cand: c}
	}
	close(ch)
	return &sliceCandidateSource{ch: ch, n: len(candidates), all: candidates}
}

func (s *sliceCandidateSource) Next(ctx context.Context) (int, models.NZBResult, bool) {
	select {
	case <-ctx.Done():
		return 0, models.NZBResult{}, false
	case it, ok := <-s.ch:
		return it.idx, it.cand, ok
	}
}

func (s *sliceCandidateSource) Total() int { return s.n }

func (s *sliceCandidateSource) Snapshot() []models.NZBResult {
	return append([]models.NZBResult(nil), s.all...)
}

// streamCandidateSource hands candidates to the resolution race as search
// sources publish them. The feeder calls Feed (single feeder at a time) until
// it returns false, which happens once the race has concluded (Stop) or every
// source has settled and the feeder called Close. Snapshot reflects everything
// fed so far, so a winner's migration list always contains the winning
// candidate even when later sources were still feeding (their candidates simply
// never reached the queue).
type streamCandidateSource struct {
	ch      chan streamedCandidate
	done    chan struct{}
	mu      sync.Mutex
	total   int
	acc     []models.NZBResult
	buckets []int
	stopped bool
}

func newStreamCandidateSource() *streamCandidateSource {
	return &streamCandidateSource{ch: make(chan streamedCandidate), done: make(chan struct{})}
}

// Feed publishes one candidate in feed order. It returns false when the source
// has been stopped (the race adopted a winner and no longer consumes) or closed
// (no more candidates will arrive). The mutex is never held across the channel
// send, so Stop/Close can always acquire it and unblock an in-flight Feed.
func (s *streamCandidateSource) Feed(cand models.NZBResult) bool {
	return s.feedRanked(prequeueRankedCandidate{result: cand})
}

func (s *streamCandidateSource) feedRanked(cand prequeueRankedCandidate) bool {
	it, ok := s.reserve(cand)
	if !ok {
		return false
	}

	select {
	case s.ch <- it:
		return true
	case <-s.done:
		s.rollback(it)
		return false
	}
}

// reserve commits a candidate to the source before it is published. The
// feeder may roll the tail reservation back when a newly completed search
// source interrupts a blocked handoff, allowing that source to be considered
// immediately without polluting migration snapshots.
func (s *streamCandidateSource) reserve(cand prequeueRankedCandidate) (streamedCandidate, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return streamedCandidate{}, false
	}
	idx := s.total
	// Commit before publishing. Once Next receives the candidate, a cached
	// resolution can complete immediately and take a migration snapshot; the
	// winning candidate must already be present in that snapshot.
	s.total++
	s.acc = append(s.acc, cand.result)
	s.buckets = append(s.buckets, cand.bucket)
	return streamedCandidate{idx: idx, cand: cand.result, bucket: cand.bucket}, true
}

func (s *streamCandidateSource) rollback(it streamedCandidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Feed is single-writer, so an unpublished reservation is the tail entry.
	if s.total == it.idx+1 && len(s.acc) == it.idx+1 {
		s.total = it.idx
		s.acc = s.acc[:it.idx]
		s.buckets = s.buckets[:it.idx]
	}
}

// Stop unblocks a blocked feeder and makes Next report exhaustion, for when the
// race adopts a winner before all sources have finished feeding.
func (s *streamCandidateSource) Stop() {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.done)
	}
	s.mu.Unlock()
}

// Close marks the source exhausted: the race concludes once every handed
// candidate has been processed. The feeder calls it exactly once after every
// enabled source has settled. Like Stop, it is idempotent — the first caller
// wins — so a later Stop (the worker's unconditional winner/exhaustion teardown)
// is a no-op instead of a double close.
func (s *streamCandidateSource) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	close(s.done)
}

func (s *streamCandidateSource) Next(ctx context.Context) (int, models.NZBResult, bool) {
	select {
	case <-ctx.Done():
		return 0, models.NZBResult{}, false
	case <-s.done:
		return 0, models.NZBResult{}, false
	case it, ok := <-s.ch:
		return it.idx, it.cand, ok
	}
}

func (s *streamCandidateSource) bucket(index int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.buckets) {
		return 0
	}
	return s.buckets[index]
}

func (s *streamCandidateSource) Total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

func (s *streamCandidateSource) Snapshot() []models.NZBResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]models.NZBResult(nil), s.acc...)
}

// racePrequeueResolutions resolves candidates concurrently (bounded to width in
// flight at once) and returns the best-ranked fully validated candidate — the
// prequeue analog of the debrid multiprovider's checkFastestMode. Candidates are
// pulled from src in feed order, so a streaming source lets the race begin on
// the first-ready search source's candidates while later sources are still
// feeding. The lowest-indexed deprioritized unknown-track candidate is kept as a
// fallback and returned only when nothing validates.
//
// settle > 0 selects a bounded grace window: once a candidate validates while
// a better-ranked candidate is still in flight, the race keeps the losers alive
// for up to settle and prefers the best-ranked candidate that validates within
// it (so a better-ranked release that lost the finish by milliseconds still
// beats a faster but worse-ranked one). settle <= 0 disables that grace: when
// endEarly is enabled, the first valid candidate wins immediately.
//
// endEarly controls whether the race may conclude before every concurrent
// candidate reports. With endEarly=true, a valid candidate wins immediately
// unless a positive settle window gives a better-ranked in-flight candidate a
// brief grace period. With endEarly=false (the default), settle is ignored and
// the race keeps going until the stream drains, then selects the best-ranked
// valid candidate.
//
// On a winner (settled or not), losing workers are cancelled and released; on
// exhaustion every handed candidate has already reported, so the caller may
// safely observe shared candidate state afterwards. report (optional) receives
// the 0-based in-flight candidate window whenever it changes, so callers can
// publish honest "racing candidates X–Y" progress.
func racePrequeueResolutions(ctx context.Context, src prequeueCandidateSource, width int, process prequeueCandidateProcessor, report func(inFlightMin, inFlightMax int), settle time.Duration, endEarly bool, opts ...raceOption) (winner *candidateResolution, usedFallback bool, err error) {
	return racePrequeueResolutionsWithJoinTimeout(ctx, src, width, process, report, settle, endEarly, prequeueResolutionWorkerJoinTimeout, opts...)
}

// raceConfig bounds the search for a candidate the client plays without
// video transcoding: after maxPutBacks put-back candidates, or putBackWait
// after the first, no further candidates are started; those in flight
// finish, and if none validates the best put-back one plays. Zero values
// do not bound.
type raceConfig struct {
	maxPutBacks int
	putBackWait time.Duration
}

type raceOption func(*raceConfig)

// Put-back budget of a prequeue that avoids video transcoding: three
// releases, like the Jellyfin bridge's Auto, or 30 seconds.
const (
	prequeueMaxPutBacks = 3
	prequeuePutBackWait = 30 * time.Second
)

func withPutBackBudget(maxPutBacks int, wait time.Duration) raceOption {
	return func(c *raceConfig) { c.maxPutBacks, c.putBackWait = maxPutBacks, wait }
}
