package handlers

import (
	"context"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/models"
	"novastream/services/indexer"
)

func (h *PrequeueHandler) searchCombinedPrequeueCandidates(ctx context.Context, opts indexer.SearchOptions, targetEpisode *models.EpisodeReference, previousRelease releaseFingerprint) ([]models.NZBResult, int, int, error) {
	scoredResults, err := h.indexerSvc.SearchWithScoring(ctx, combinedPrequeueSearchOptions(opts))
	if err != nil {
		return nil, 0, 0, err
	}

	badStreamCount := 0
	if h.badStreamsSvc != nil {
		for i := range scoredResults {
			if !h.badStreamsSvc.IsBad(scoredResults[i].NZBResult) {
				continue
			}
			badStreamCount++
			scoredResults[i].FilterStatus = "filtered"
			if scoredResults[i].FilterReason == "" {
				scoredResults[i].FilterReason = "marked bad stream"
			} else if !strings.Contains(strings.ToLower(scoredResults[i].FilterReason), "marked bad stream") {
				scoredResults[i].FilterReason += "; marked bad stream"
			}
		}
	}
	logPrequeueCandidateList(scoredResults, "combined")

	results := make([]models.NZBResult, 0, len(scoredResults))
	for _, scored := range scoredResults {
		if scored.FilterStatus == "filtered" {
			continue
		}
		candidate := scored.NZBResult
		annotateResultEpisode(&candidate, targetEpisode)
		results = append(results, candidate)
	}
	if previousRelease.valid() {
		var matched int
		results, matched = preferSameReleaseOrder(results, previousRelease)
		if matched > 0 {
			log.Printf("[prequeue] Prefer same release: moved %d candidate(s) from %s to the front (first: %q)",
				matched, previousRelease.describe(), results[0].Title)
		} else {
			log.Printf("[prequeue] Prefer same release: no candidate from %s; keeping normal ranking", previousRelease.describe())
		}
	}
	// After the same-release preference: the previous episode's release may be the damaged one.
	results = demoteDamagedCandidates(results, h.badStreamsSvc)
	if opts.MaxResults > 0 && len(results) > opts.MaxResults {
		results = results[:opts.MaxResults]
	}
	return results, badStreamCount, len(scoredResults), nil
}

// prequeueFeedState carries the aggregate outcome of the streaming search feeder
// to the worker: how many candidates made it past bad-stream marking, which
// enabled sources failed outright, and a done channel the worker joins after the
// resolution phase so it can read the settled values.
type prequeueFeedState struct {
	done           chan struct{}
	mu             sync.Mutex
	badStreamCount int
	sourceFailures int
	enabledSources int
	fedCount       int
}

func newPrequeueFeedState() *prequeueFeedState {
	return &prequeueFeedState{done: make(chan struct{})}
}

func (s *prequeueFeedState) allSourcesFailed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabledSources > 0 && s.sourceFailures == s.enabledSources
}

func (s *prequeueFeedState) snapshot() (badStreams, fed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.badStreamCount, s.fedCount
}

// prequeueFeederConfig is the stream-feeder's per-prequeue configuration.
type prequeueFeederConfig struct {
	prequeueID    string
	maxCandidates int // cap on total candidates fed (searchOpts.MaxResults)
	targetEpisode *models.EpisodeReference
	workerStart   time.Time
}

type prequeuePreparedSource struct {
	source     string
	candidates []prequeueRankedCandidate
}

// prequeueSearchFeeder consumes and prepares the split sources concurrently,
// then publishes their candidates through one event loop. A blocked candidate
// handoff remains interruptible by a newly prepared source, so the first batch
// cannot delay a later source behind slow resolution attempts. Once both are
// ready, candidates are interleaved while retaining each source's local rank.
func (h *PrequeueHandler) prequeueSearchFeeder(ctx context.Context, src *streamCandidateSource, usenetCh, debridCh <-chan indexer.ScoredSplitSearchResult, state *prequeueFeedState, cfg prequeueFeederConfig) {
	var prepareWG sync.WaitGroup
	defer func() {
		prepareWG.Wait()
		close(state.done)
	}()

	preparedCh := make(chan prequeuePreparedSource, 2)
	prepare := func(ch <-chan indexer.ScoredSplitSearchResult) {
		select {
		case <-ctx.Done():
			return
		case res, ok := <-ch:
			if !ok {
				select {
				case preparedCh <- prequeuePreparedSource{}:
				case <-ctx.Done():
				}
				return
			}
			batch := h.prepareSourceResults(ctx, state, cfg, res)
			select {
			case preparedCh <- prequeuePreparedSource{source: res.Source, candidates: batch}:
			case <-ctx.Done():
			}
		}
	}
	prepareWG.Add(2)
	go func() {
		defer prepareWG.Done()
		prepare(usenetCh)
	}()
	go func() {
		defer prepareWG.Done()
		prepare(debridCh)
	}()

	queues := make(map[string][]prequeueRankedCandidate, 2)
	fedBySource := make(map[string]int, 2)
	order := make([]string, 0, 2)
	nextSource := 0
	settled := 0
	fed := 0
	sourceLimit := cfg.maxCandidates
	if cfg.maxCandidates > 1 {
		sourceLimit = (cfg.maxCandidates + 1) / 2
	}

	addPrepared := func(prepared prequeuePreparedSource) {
		settled++
		if prepared.source == "" || len(prepared.candidates) == 0 {
			return
		}
		if _, exists := queues[prepared.source]; !exists {
			order = append(order, prepared.source)
		}
		queues[prepared.source] = append(queues[prepared.source], prepared.candidates...)
		// A source that completed while another candidate was blocked gets the
		// next handoff. Subsequent picks rotate across both ready sources.
		for i, source := range order {
			if source == prepared.source {
				nextSource = i
				break
			}
		}
	}

	pickCandidate := func() (string, prequeueRankedCandidate, bool) {
		if cfg.maxCandidates > 0 && fed >= cfg.maxCandidates {
			return "", prequeueRankedCandidate{}, false
		}
		damagedToo := false
		scan := func(enforceReservation bool) (string, prequeueRankedCandidate, bool) {
			for offset := 0; offset < len(order); offset++ {
				i := (nextSource + offset) % len(order)
				source := order[i]
				if len(queues[source]) == 0 || (!damagedToo && queues[source][0].bucket >= damagedCandidateBucket) {
					continue
				}
				if enforceReservation && sourceLimit > 0 && fedBySource[source] >= sourceLimit {
					continue
				}
				nextSource = (i + 1) % len(order)
				return source, queues[source][0], true
			}
			return "", prequeueRankedCandidate{}, false
		}

		// Until both sources settle, retain half the budget for the source still
		// in flight. Once settled, consume both reserved shares before releasing
		// genuinely unused capacity to a source with remaining candidates.
		if cfg.maxCandidates > 1 {
			if source, candidate, ok := scan(true); ok {
				return source, candidate, true
			}
			if settled < 2 {
				return "", prequeueRankedCandidate{}, false
			}
		}
		if source, candidate, ok := scan(false); ok || settled < 2 {
			return source, candidate, ok
		}
		// Damaged releases only once neither source has another one left.
		damagedToo = true
		return scan(false)
	}

	for {
		source, candidate, hasCandidate := pickCandidate()
		if !hasCandidate {
			if settled == 2 || (cfg.maxCandidates > 0 && fed >= cfg.maxCandidates) {
				src.Close()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-src.done:
				return
			case prepared := <-preparedCh:
				addPrepared(prepared)
			}
			continue
		}

		it, ok := src.reserve(candidate)
		if !ok {
			return
		}
		select {
		case <-ctx.Done():
			src.rollback(it)
			return
		case <-src.done:
			src.rollback(it)
			return
		case prepared := <-preparedCh:
			// Do not make a completed source wait for the current source's next
			// worker slot. Roll back this unpublished tail and reprioritize.
			src.rollback(it)
			if prepared.source != "" && len(prepared.candidates) > 0 {
				log.Printf("[prequeue] %s source ready with %d candidate(s); interrupting blocked %s handoff", prepared.source, len(prepared.candidates), source)
			}
			addPrepared(prepared)
		case src.ch <- it:
			queues[source] = queues[source][1:]
			fed++
			fedBySource[source]++
			state.mu.Lock()
			state.fedCount = fed
			state.mu.Unlock()
		}
	}
}

// prepareSourceResults processes one completed search source batch: bad-stream
// marking, candidate decision logging, the deferred debrid preflight, then
// returning the locally ranked surviving candidates. Source preparation occurs
// concurrently, so a slow debrid torrent preflight cannot delay ready Usenet
// candidates.
func (h *PrequeueHandler) prepareSourceResults(ctx context.Context, state *prequeueFeedState, cfg prequeueFeederConfig, res indexer.ScoredSplitSearchResult) []prequeueRankedCandidate {
	if res.Disabled {
		return nil // source not in the active service mode; nothing to count or feed
	}
	state.mu.Lock()
	state.enabledSources++
	if res.Err != nil {
		state.sourceFailures++
	}
	state.mu.Unlock()
	if res.Err != nil {
		log.Printf("[prequeue] %s search failed (streaming): %v", res.Source, res.Err)
		return nil
	}
	h.updatePrequeueStageDetail(cfg.prequeueID, "ranking", "")

	// Bad-stream marking + decision log (mirrors the non-streaming path).
	if h.badStreamsSvc != nil {
		for i := range res.Scored {
			scored := &res.Scored[i]
			if !h.badStreamsSvc.IsBad(scored.NZBResult) {
				continue
			}
			state.mu.Lock()
			state.badStreamCount++
			state.mu.Unlock()
			scored.FilterStatus = "filtered"
			if scored.FilterReason == "" {
				scored.FilterReason = "marked bad stream"
			} else if !strings.Contains(strings.ToLower(scored.FilterReason), "marked bad stream") {
				scored.FilterReason += "; marked bad stream"
			}
		}
	}
	damaged := demoteDamagedResults(res.Scored, h.badStreamsSvc)
	logPrequeueCandidateList(res.Scored, res.Source)

	passed := make([]models.ScoredNZBResult, 0, len(res.Scored))
	for _, scored := range res.Scored {
		if scored.FilterStatus == "filtered" {
			continue
		}
		passed = append(passed, scored)
	}
	buckets, bucketCriterion, bucketCount := preferenceBucketsWithDamaged(passed, damaged)
	batch := make([]models.NZBResult, 0, len(passed))
	for _, scored := range passed {
		batch = append(batch, scored.NZBResult)
	}
	if len(batch) > 0 {
		log.Printf("[prequeue] %s bulk resolution buckets criterion=%q buckets=%d candidates=%d", res.Source, bucketCriterion, bucketCount, len(batch))
	}

	// Deferred debrid torrent preflight (metainfo download for TorBox hash
	// discovery) before this batch can feed. Usenet resolution is already racing
	// in the worker pool, so this never blocks it; on a usenet win the feed
	// context is cancelled and the preflight aborts.
	if res.Source == "debrid" && len(batch) > 0 && h.playbackSvc != nil {
		preflightStart := time.Now()
		batch = h.playbackSvc.PrepareTorrentCandidates(ctx, batch)
		log.Printf("[prequeue] TIMING: deferred debrid candidate preparation complete (%d prepared, elapsed: %v)",
			len(batch), time.Since(preflightStart))
	}
	ranked := make([]prequeueRankedCandidate, len(batch))
	for i := range batch {
		annotateResultEpisode(&batch[i], cfg.targetEpisode)
		bucket := 0
		if i < len(buckets) {
			bucket = buckets[i]
		}
		ranked[i] = prequeueRankedCandidate{result: batch[i], bucket: bucket}
	}
	return ranked
}

// prequeuePreferenceBuckets partitions a locally sorted source batch using the
// first enabled Result Order criterion that actually differentiates candidates.
// Service Priority is deliberately ignored: it still affects normal ordering,
// but must not split otherwise equivalent candidates into separate bulk tries.
// presetRanked reports whether a quality preset ranked the results. Their
// breakdowns list one entry per matched custom format, so positions do not
// line up across results and must not be compared position by position.
func presetRanked(scored []models.ScoredNZBResult) bool {
	for _, result := range scored {
		if len(result.ScoreBreakdown) > 0 && result.ScoreBreakdown[0].Criterion == indexer.PresetBreakdownCriterion {
			return true
		}
	}
	return false
}

// presetPreferenceBuckets groups preset-ranked results the way the preset
// ranks them: by quality position (higher first), then by total custom
// format score (higher first). Only releases the preset considers equal
// race each other; results without a preset breakdown come last.
func presetPreferenceBuckets(scored []models.ScoredNZBResult) ([]int, string) {
	type key struct{ quality, revision, score int64 }
	keys := make([]key, len(scored))
	has := make([]bool, len(scored))
	var distinct []key
	seen := map[key]bool{}
	for i, result := range scored {
		if len(result.ScoreBreakdown) == 0 || result.ScoreBreakdown[0].Criterion != indexer.PresetBreakdownCriterion {
			continue
		}
		var k key
		for _, item := range result.ScoreBreakdown {
			switch item.Criterion {
			case indexer.PresetQualityCriterion:
				k.quality = item.RankValue
			case indexer.PresetRevisionCriterion:
				k.revision = item.RankValue
			case indexer.PresetFormatScoreCriterion:
				k.score = item.RankValue
			}
		}
		keys[i], has[i] = k, true
		if !seen[k] {
			seen[k] = true
			distinct = append(distinct, k)
		}
	}
	sort.Slice(distinct, func(a, b int) bool {
		if distinct[a].quality != distinct[b].quality {
			return distinct[a].quality > distinct[b].quality
		}
		if distinct[a].revision != distinct[b].revision {
			return distinct[a].revision > distinct[b].revision
		}
		return distinct[a].score > distinct[b].score
	})
	bucketOf := make(map[key]int, len(distinct))
	for bucket, k := range distinct {
		bucketOf[k] = bucket
	}
	buckets := make([]int, len(scored))
	for i := range scored {
		if has[i] {
			buckets[i] = bucketOf[keys[i]]
		} else {
			buckets[i] = len(distinct)
		}
	}
	return buckets, indexer.PresetBreakdownCriterion
}
