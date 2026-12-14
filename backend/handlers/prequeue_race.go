package handlers

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"novastream/internal/mediaresolve"
	"novastream/models"
)

func racePrequeueResolutionsWithJoinTimeout(ctx context.Context, src prequeueCandidateSource, width int, process prequeueCandidateProcessor, report func(inFlightMin, inFlightMax int), settle time.Duration, endEarly bool, joinTimeout time.Duration, opts ...raceOption) (winner *candidateResolution, usedFallback bool, err error) {
	if width <= 0 {
		width = 1
	}
	var cfg raceConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	putBacks := 0
	stopStarting := false // the put-back budget is spent
	var putBackTimer <-chan time.Time

	raceCtx, cancelRace := context.WithCancel(ctx)
	defer cancelRace()

	type raceReport struct {
		idx           int
		bucket        int
		serviceType   models.ContentServiceType
		accepted      *candidateResolution
		deprioritized *candidateResolution
		err           error
	}
	results := make(chan raceReport, 512)

	// Keep consuming the streaming source even when every runnable slot is busy.
	// This lets a later-ready service reach the scheduler instead of sitting
	// behind an already queued candidate from the first service.
	incoming := make(chan streamedCandidate)
	go func() {
		defer close(incoming)
		for {
			idx, cand, ok := src.Next(raceCtx)
			if !ok {
				return
			}
			select {
			case incoming <- streamedCandidate{idx: idx, cand: cand, bucket: prequeueCandidateBucket(src, idx)}:
			case <-raceCtx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	startCandidate := func(it streamedCandidate) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			accepted, deprioritized, perr := process(raceCtx, it.idx, it.cand)
			select {
			case results <- raceReport{idx: it.idx, bucket: it.bucket, serviceType: it.cand.ServiceType, accepted: accepted, deprioritized: deprioritized, err: perr}:
			case <-raceCtx.Done():
			}
		}()
	}

	var fallback *candidateResolution
	var firstErr error
	firstErrIdx := -1
	handed := 0
	reported := 0
	streamExhausted := false
	pending := make([]streamedCandidate, 0, width)
	activeSet := map[int]struct{}{}
	activeBuckets := map[int]int{}
	activeByService := map[models.ContentServiceType]int{}
	cancelAndJoin := func(reason string) {
		cancelRace()
		if waitForPrequeueResolutionWorkers(&wg, joinTimeout) {
			return
		}
		log.Printf("[prequeue] Timed out after %s waiting for cancelled candidate workers (%s); detaching %d worker(s)", joinTimeout, reason, len(activeSet))
	}

	// Settle state: the first validated candidate that cannot immediately win
	// (a positive grace window applies, or endRaceEarly is off)
	// becomes the incumbent (settledBest) and the race keeps racing rather than
	// cancelling the losers. In bounded mode a settleTimer is armed so a
	// better-ranked candidate can still win within the window but cannot stall
	// forever. With endRaceEarly off there is no timer and the race waits for the
	// batch to drain. Either way the window also closes on caller cancellation or
	// when the stream drains.
	var settledBest *candidateResolution
	var settleTimer <-chan time.Time // non-nil only in bounded mode
	publishWindow := func() {
		if report == nil {
			return
		}
		if len(activeSet) == 0 {
			report(-1, -1) // idle: nothing in flight
			return
		}
		min, max := -1, -1
		for idx := range activeSet {
			if min == -1 || idx < min {
				min = idx
			}
			if max == -1 || idx > max {
				max = idx
			}
		}
		report(min, max)
	}
	startReadyCandidates := func() {
		if stopStarting {
			return
		}
		for len(activeSet) < width && len(pending) > 0 {
			bestBucket := -1
			for _, bucket := range activeBuckets {
				if bestBucket < 0 || bucket < bestBucket {
					bestBucket = bucket
				}
			}
			for _, queued := range pending {
				if bestBucket < 0 || queued.bucket < bestBucket {
					bestBucket = queued.bucket
				}
			}
			pick := -1
			for i, it := range pending {
				if it.bucket != bestBucket {
					continue
				}
				serviceType := it.cand.ServiceType
				peerType := models.ServiceTypeUnknown
				switch serviceType {
				case models.ServiceTypeUsenet:
					peerType = models.ServiceTypeDebrid
				case models.ServiceTypeDebrid:
					peerType = models.ServiceTypeUsenet
				}
				peerQueued := false
				if peerType != models.ServiceTypeUnknown {
					for _, queued := range pending {
						if queued.cand.ServiceType == peerType {
							peerQueued = true
							break
						}
					}
				}
				reservePeerSlot := width > 1 && peerType != models.ServiceTypeUnknown &&
					(!streamExhausted || activeByService[peerType] > 0 || peerQueued)
				if reservePeerSlot && activeByService[serviceType] >= width-1 {
					continue
				}
				pick = i
				break
			}
			if pick < 0 {
				return
			}

			it := pending[pick]
			pending = append(pending[:pick], pending[pick+1:]...)
			handed++
			activeSet[it.idx] = struct{}{}
			activeBuckets[it.idx] = it.bucket
			activeByService[it.cand.ServiceType]++
			publishWindow()
			startCandidate(it)
		}
	}

	for {
		startReadyCandidates()
		select {
		case <-ctx.Done():
			cancelAndJoin("caller cancelled")
			return nil, false, ctx.Err()
		case <-putBackTimer:
			putBackTimer = nil
			if !stopStarting {
				stopStarting = true
				log.Printf("[prequeue] put-back budget: %s since the first candidate needing video transcoding; finishing the candidates in flight", cfg.putBackWait)
			}
		case <-settleTimer:
			// Settle window closed: finalize the best-ranked candidate that
			// validated within it, discarding everything else. settledBest is
			// always non-nil here — the timer is only armed when a validation
			// with a better-ranked candidate in flight set it.
			cancelAndJoin("settle window closed")
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return settledBest, false, nil
		case it, ok := <-incoming:
			if ok {
				pending = append(pending, it)
				continue
			}
			streamExhausted = true
			// A closed channel is permanently ready. Disable this select arm after
			// observing closure so the owner blocks on actual worker reports instead
			// of spinning at 100% CPU while slow candidates finish.
			incoming = nil
		case r := <-results:
			reported++
			delete(activeSet, r.idx)
			delete(activeBuckets, r.idx)
			activeByService[r.serviceType]--
			publishWindow()
			if r.accepted != nil {
				if settledBest != nil {
					// Settling: keep whichever validated candidate ranks best (the
					// first validation is the incumbent that opened the wait).
					if prequeueCandidatePrecedes(r.bucket, r.idx, settledBest.bucket, settledBest.index) {
						log.Printf("[prequeue] settle: better-ranked candidate %d validated while settling; preferring it over %d", r.idx, settledBest.index)
						r.accepted.bucket = r.bucket
						settledBest = r.accepted
					}
				} else if better, betterBucket := lowestInFlightPreferredCandidate(activeSet, activeBuckets, r.bucket, r.idx); better >= 0 && (!endEarly || settle > 0 || betterBucket < r.bucket) {
					// A better-ranked candidate is still mid-download (e.g. it
					// lost the finish by milliseconds). We must not discard it. In
					// bounded mode (settle > 0 and endEarly enabled) we arm a timer
					// so it can still win within the window but cannot stall forever.
					// With endEarly disabled this is an unbounded wait for the batch.
					r.accepted.bucket = r.bucket
					settledBest = r.accepted
					if betterBucket < r.bucket {
						log.Printf("[prequeue] candidate %d from bucket %d validated while preferred bucket %d candidate %d is still in flight; waiting for preferred bucket", r.idx, r.bucket, betterBucket, better)
					} else if settle > 0 && endEarly {
						settleTimer = time.After(settle)
						log.Printf("[prequeue] candidate %d validated while better-ranked candidate %d still in flight; settling up to %s", r.idx, better, settle)
					} else {
						log.Printf("[prequeue] candidate %d validated while better-ranked candidate %d still in flight; endRaceEarly off, waiting for the batch to drain", r.idx, better)
					}
				} else if endEarly {
					// Fast path: the winner is already the best-ranked candidate in
					// flight and we may end early — adopt it immediately with zero
					// added latency. Losing workers abort on the cancelled context
					// (the feeder's Stop cue is publisher-side, in the prequeue
					// worker). Join in-flight workers, as the exhaustion path does,
					// so a loser's late stage update can't overwrite the adopted
					// state after we return.
					cancelAndJoin("winner adopted")
					return r.accepted, false, nil
				} else {
					// endEarly is off: even though this validation is the best-ranked
					// in flight, keep racing until the stream drains — a streaming
					// source may still feed a better-ranked candidate (cross-source
					// strict ordering). Prefer the best-ranked that resolves.
					r.accepted.bucket = r.bucket
					settledBest = r.accepted
					log.Printf("[prequeue] candidate %d validated as best-ranked in flight; endRaceEarly off, waiting for the batch to drain", r.idx)
				}
			} else if r.deprioritized != nil {
				r.deprioritized.bucket = r.bucket
				if fallback == nil || prequeueCandidatePrecedes(r.bucket, r.deprioritized.index, fallback.bucket, fallback.index) {
					fallback = r.deprioritized
				}
				if r.deprioritized.putBack {
					putBacks++
					if putBacks == 1 && cfg.putBackWait > 0 {
						putBackTimer = time.After(cfg.putBackWait)
					}
					if cfg.maxPutBacks > 0 && putBacks >= cfg.maxPutBacks && !stopStarting {
						stopStarting = true
						log.Printf("[prequeue] put-back budget: %d candidates need video transcoding; finishing the candidates in flight", putBacks)
					}
				}
			} else if r.err != nil && (firstErrIdx < 0 || r.idx < firstErrIdx) {
				firstErr = r.err
				firstErrIdx = r.idx
			}
			// Fall through to the exhaustion check below even when a
			// settle-accepted result just landed, so a drained stream finalizes
			// the best candidate immediately instead of idling out the window.
		}

		if settledBest != nil && endEarly && settleTimer == nil {
			if better, _ := lowestInFlightPreferredCandidate(activeSet, activeBuckets, settledBest.bucket, settledBest.index); better < 0 {
				cancelAndJoin("preferred bucket exhausted")
				return settledBest, false, nil
			}
		}

		// Every handed candidate has reported and no further candidates are
		// coming: the race is exhausted. "Handed" counts candidates a worker
		// actually received (not just dispatched), so a still-mid-flight worker
		// can never be cut off by the exhaustion check.
		if streamExhausted && len(pending) == 0 && handed == reported {
			break
		}
		// With the put-back budget spent, nothing new starts: once the
		// candidates in flight have reported, the race is over.
		if stopStarting && handed == reported {
			break
		}
	}

	// Nothing validated (or the stream drained during a settle window): if a
	// candidate validated during the settle, prefer it; otherwise fall back to
	// the deprioritized unknown-track result, the lowest-indexed failure
	// observed, or a sentinel when the stream carried no candidates at all.
	cancelRace()
	wg.Wait()
	// A cancellation can land exactly as the exhaustion break fires, after the
	// last result was observed but before the select could surface ctx — never
	// misreport the cancellation as no-results or a failure.
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if settledBest != nil {
		return settledBest, false, nil
	}
	if fallback != nil {
		return fallback, true, nil
	}
	if firstErr != nil {
		return nil, false, fmt.Errorf("all %d candidates failed to resolve (top-ranked failure: %w)", reported, firstErr)
	}
	return nil, false, errNoSearchCandidates
}

func waitForPrequeueResolutionWorkers(wg *sync.WaitGroup, timeout time.Duration) bool {
	if timeout <= 0 {
		wg.Wait()
		return true
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func prequeueCandidatePrecedes(bucket, idx, otherBucket, otherIdx int) bool {
	return bucket < otherBucket || (bucket == otherBucket && idx < otherIdx)
}

// lowestInFlightPreferredCandidate returns the best in-flight candidate that
// precedes the supplied Result Order bucket/index pair.
func lowestInFlightPreferredCandidate(activeSet map[int]struct{}, activeBuckets map[int]int, bucket, idx int) (best, bestBucket int) {
	best = -1
	bestBucket = -1
	for i := range activeSet {
		candidateBucket := activeBuckets[i]
		if prequeueCandidatePrecedes(candidateBucket, i, bucket, idx) &&
			(best == -1 || prequeueCandidatePrecedes(candidateBucket, i, bestBucket, best)) {
			best = i
			bestBucket = candidateBucket
		}
	}
	return best, bestBucket
}

// prequeueCandidateAttempt builds a latency-tracker candidate attempt record
// for the resolution race. index is the 0-based feed order; attempts are
// recorded with 1-based indexes so CSV/log ordering matches the UI's "N of Z".
func prequeueCandidateAttempt(index int, result models.NZBResult, outcome string, start time.Time) PlaybackCandidateAttempt {
	return PlaybackCandidateAttempt{
		Index:       index + 1,
		ReleaseName: result.Title,
		ServiceType: string(result.ServiceType),
		Outcome:     outcome,
		DurationMs:  time.Since(start).Milliseconds(),
	}
}

// prequeueCandidateAbsoluteEpisodeMismatch reports whether a single-episode
// candidate's label carries an episode number that contradicts the target's
// SxxExx and absolute numbering (anime absolute releases such as
// "One Piece - 1153"). It returns the parsed label number for logging.
func prequeueCandidateAbsoluteEpisodeMismatch(result models.NZBResult, target *models.EpisodeReference) (int, bool) {
	if target == nil || target.AbsoluteEpisodeNumber <= 0 || result.EpisodeCount > 1 {
		return 0, false
	}
	parsedEp, hasEpisode := mediaresolve.ParseAbsoluteEpisodeNumber(result.Title)
	if !hasEpisode || parsedEp == target.AbsoluteEpisodeNumber {
		return parsedEp, false
	}
	episodeCode := mediaresolve.EpisodeCode{Season: target.SeasonNumber, Episode: target.EpisodeNumber}
	if result.Attributes["mappedCatalogEpisode"] == fmt.Sprintf("S%02dE%02d", episodeCode.Season, episodeCode.Episode) && result.Attributes["mappedCatalogNumbering"] == models.EpisodeNumberingKey(target.Numbering) {
		if season, err := strconv.Atoi(result.Attributes["targetSeason"]); err == nil && season > 0 {
			episodeCode.Season = season
		}
		if episode, err := strconv.Atoi(result.Attributes["targetEpisode"]); err == nil && episode > 0 {
			episodeCode.Episode = episode
		}
	}
	return parsedEp, !mediaresolve.CandidateMatchesEpisode(result.Title, episodeCode)
}
