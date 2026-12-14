package handlers

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// PlaybackLatencySample is one click→first-frame measurement of the VOD
// playback path. All timestamps are server wall-clock.
//
//	t0 ClientRequestedAt       - client POST /playback/prequeue arrived
//	t1 PrequeueReadyAt         - prequeue worker marked the entry ready
//	t2 HLSSessionCreatedAt     - HLS session created (StreamStartTime)
//	t3 FirstSegmentReadyAt     - first media segment present on disk
//	t4 FirstSegmentSentAt      - first segment response began streaming
//
// Native (non-HLS) clients never reach t2+; their timeline ends at t1 and is
// reported by the PREQUEUE_LATENCY log line instead.
type PlaybackLatencySample struct {
	ID         string `json:"id"`
	PrequeueID string `json:"prequeueId,omitempty"`
	SessionID  string `json:"sessionId,omitempty"`
	TitleID    string `json:"titleId,omitempty"`
	UserID     string `json:"userId,omitempty"`
	ImdbID     string `json:"imdbId,omitempty"` // re-scoping a bench needs the same search context as the original click
	Year       int    `json:"year,omitempty"`
	TitleName  string `json:"titleName,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`

	// ReleaseName is the selected release (e.g. "Her.2013.1080p.BluRay...-d3g")
	// so benchmark runs can be compared apples-to-apples per release. Backfilled
	// from the prequeue's selected result once resolution makes its choice.
	ReleaseName string `json:"releaseName,omitempty"`

	// Candidates lists every candidate the resolution race tried for this
	// prequeue, with its outcome and wall-clock duration, so dead-release
	// rejections (probe_rejected / articles_unavailable) are measurable even
	// when they lose the race to a faster candidate.
	Candidates []PlaybackCandidateAttempt `json:"candidates,omitempty"`

	ServiceType     string `json:"serviceType,omitempty"`     // "usenet" | "debrid" | ""
	ServiceProvider string `json:"serviceProvider,omitempty"` // indexer / debrid provider when known

	ClientRequestedAt   time.Time `json:"clientRequestedAt,omitempty"`   // t0
	PrequeueReadyAt     time.Time `json:"prequeueReadyAt,omitempty"`     // t1
	HLSSessionCreatedAt time.Time `json:"hlsSessionCreatedAt,omitempty"` // t2
	FirstSegmentReadyAt time.Time `json:"firstSegmentReadyAt,omitempty"` // t3
	FirstSegmentSentAt  time.Time `json:"firstSegmentSentAt,omitempty"`  // t4

	// Derived durations in milliseconds. -1 when the phase could not be
	// measured (missing endpoints).
	TotalMs        int64 `json:"totalMs"`        // t0→t4
	PrequeueMs     int64 `json:"prequeueMs"`     // t0→t1 (search+resolve+probe)
	HLSCreateMs    int64 `json:"hlsCreateMs"`    // t1→t2 (session spin-up; from t0 when t1 unknown)
	FFmpegWarmupMs int64 `json:"ffmpegWarmupMs"` // t2→t3 (first segment on disk, incl. playlist fetch)
	ServeWaitMs    int64 `json:"serveWaitMs"`    // t3→t4 (segment file ready → response sent)

	Complete bool     `json:"complete"` // true when t0..t4 all present
	Notes    []string `json:"notes,omitempty"`
}

type pendingPrequeueTimes struct {
	requestedAt time.Time // t0
	readyAt     time.Time // t1
	titleID     string
	userID      string
	imdbID      string
	year        int
	titleName   string
	mediaType   string
	releaseName string
	// candidates maps 1-based feed index → last reported attempt outcome.
	candidates map[int]PlaybackCandidateAttempt
}

// PrequeueCandidateOutcome describes what happened to one prequeue candidate
// during the resolution race. Values are stable, kebab-case strings suitable
// for log greps and bench CSV summaries.
const (
	// PrequeueCandidateAdopted: fully validated; became the selected release.
	PrequeueCandidateAdopted = "adopted"
	// PrequeueCandidateProbeRejected: rejected by the cheap availability
	// probe before any full download (sampled segments missing from all providers).
	PrequeueCandidateProbeRejected = "probe_rejected"
	// PrequeueCandidateArticlesUnavailable: full resolve failed because the
	// articles are unavailable from every provider.
	PrequeueCandidateArticlesUnavailable = "articles_unavailable"
	// PrequeueCandidateFailed: resolve/probe/validation failed for another reason.
	PrequeueCandidateFailed = "failed"
	// PrequeueCandidateDeprioritized: unknown-track fallback; usable only when
	// nothing else validates (flipped to adopted if it ends up winning).
	PrequeueCandidateDeprioritized = "deprioritized"
	// PrequeueCandidateSuperseded: cancelled mid-flight when another candidate won.
	PrequeueCandidateSuperseded = "superseded"
)

// PlaybackCandidateAttempt is one candidate-resolution attempt of a prequeue.
// Index is the 1-based feed order; DurationMs covers the attempt itself
// (resolve + availability probe + validation), not the whole prequeue.
type PlaybackCandidateAttempt struct {
	Index       int    `json:"index"` // 1-based feed order
	ReleaseName string `json:"releaseName,omitempty"`
	ServiceType string `json:"serviceType,omitempty"`
	Outcome     string `json:"outcome"`
	DurationMs  int64  `json:"durationMs,omitempty"`
}

// PlaybackLatencyTracker correlates prequeue timestamps with HLS session
// timestamps and retains a rolling window of completed samples.
type PlaybackLatencyTracker struct {
	mu      sync.Mutex
	samples []PlaybackLatencySample // oldest → newest
	max     int
	pending map[string]*pendingPrequeueTimes
	seq     int64
}

func NewPlaybackLatencyTracker(maxSamples int) *PlaybackLatencyTracker {
	if maxSamples <= 0 {
		maxSamples = 400
	}
	return &PlaybackLatencyTracker{
		samples: make([]PlaybackLatencySample, 0, maxSamples),
		max:     maxSamples,
		pending: make(map[string]*pendingPrequeueTimes),
	}
}

// NotePrequeueRequested records t0 for a prequeue. A repeated request for the
// same prequeue (warm re-click) overwrites t0 so the latest click is measured.
func (t *PlaybackLatencyTracker) NotePrequeueRequested(prequeueID, titleID, userID, titleName, mediaType string) {
	if t == nil || prequeueID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for id, p := range t.pending {
		if now.Sub(p.requestedAt) > 30*time.Minute {
			delete(t.pending, id)
		}
	}
	p := t.pending[prequeueID]
	if p == nil {
		p = &pendingPrequeueTimes{}
		t.pending[prequeueID] = p
	}
	p.requestedAt = now
	p.titleID = titleID
	p.userID = userID
	p.titleName = titleName
	p.mediaType = mediaType
}

// NotePrequeueReady records t1 for a prequeue and, when the prequeue phase is
// measurable, emits the PREQUEUE_LATENCY log line (covers native clients whose
// timeline ends at ready).
func (t *PlaybackLatencyTracker) NotePrequeueReady(prequeueID string) {
	if t == nil || prequeueID == "" {
		return
	}
	t.mu.Lock()
	p := t.pending[prequeueID]
	if p == nil {
		p = &pendingPrequeueTimes{}
		t.pending[prequeueID] = p
	}
	p.readyAt = time.Now()
	requestedAt := p.requestedAt
	readyAt := p.readyAt
	titleName := p.titleName
	t.mu.Unlock()

	if !requestedAt.IsZero() {
		log.Printf("[latency] PREQUEUE_LATENCY prequeue=%dms title=%q prequeueId=%s",
			readyAt.Sub(requestedAt).Milliseconds(), titleName, prequeueID)
	}
}

// NotePrequeueRelease records the selected release for a prequeue once the
// resolution phase picks it, so latency samples name the exact release.
func (t *PlaybackLatencyTracker) NotePrequeueRelease(prequeueID, releaseName string) {
	if t == nil || prequeueID == "" || releaseName == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if p := t.pending[prequeueID]; p != nil {
		p.releaseName = releaseName
	}
}

// NotePrequeueMetadata records the extra search context (IMDb id + year) of a
// prequeue request so a later benchmark can re-scope the exact same search.
func (t *PlaybackLatencyTracker) NotePrequeueMetadata(prequeueID, imdbID string, year int) {
	if t == nil || prequeueID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if p := t.pending[prequeueID]; p != nil {
		p.imdbID = imdbID
		p.year = year
	}
}

// NotePrequeueCandidate records one candidate-resolution attempt of a prequeue
// so latency samples carry the per-candidate outcome + duration — the
// measurement surface for dead-release rejections ("probe_rejected in seconds"
// vs "articles_unavailable after minutes"). Upserts by index (each candidate
// reports once; an adopted fallback re-marks its earlier deprioritized attempt
// via MarkPrequeueCandidateAdopted). Also emits a grep-able [latency]
// PREQUEUE_CANDIDATE log line.
func (t *PlaybackLatencyTracker) NotePrequeueCandidate(prequeueID string, attempt PlaybackCandidateAttempt) {
	if t == nil || prequeueID == "" || attempt.Index <= 0 {
		return
	}
	t.mu.Lock()
	p := t.pending[prequeueID]
	if p == nil {
		p = &pendingPrequeueTimes{}
		t.pending[prequeueID] = p
	}
	if p.candidates == nil {
		p.candidates = make(map[int]PlaybackCandidateAttempt)
	}
	p.candidates[attempt.Index] = attempt
	t.mu.Unlock()

	log.Printf("[latency] PREQUEUE_CANDIDATE index=%d release=%q service=%s outcome=%s ms=%d prequeueId=%s",
		attempt.Index, attempt.ReleaseName, orUnknown(attempt.ServiceType), attempt.Outcome, attempt.DurationMs, prequeueID)
}

// MarkPrequeueCandidateAdopted flips a previously deprioritized (unknown-track
// fallback) candidate to adopted once it wins the race, preserving its measured
// duration. No-op when no attempt was recorded for the index.
func (t *PlaybackLatencyTracker) MarkPrequeueCandidateAdopted(prequeueID string, index int) {
	if t == nil || prequeueID == "" || index <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pending[prequeueID]
	if p == nil {
		return
	}
	attempt, ok := p.candidates[index]
	if !ok {
		return
	}
	attempt.Outcome = PrequeueCandidateAdopted
	p.candidates[index] = attempt
}

// PrequeueTimes returns the recorded t0/t1 for a prequeue ID.
func (t *PlaybackLatencyTracker) PrequeueTimes(prequeueID string) (requestedAt, readyAt time.Time) {
	if t == nil || prequeueID == "" {
		return time.Time{}, time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pending[prequeueID]
	if p == nil {
		return time.Time{}, time.Time{}
	}
	return p.requestedAt, p.readyAt
}

// Record stores a completed sample, fills derived durations, emits the
// PLAYBACK_LATENCY log line, and drops the pending prequeue state.
func (t *PlaybackLatencyTracker) Record(s PlaybackLatencySample) {
	if t == nil || s.FirstSegmentSentAt.IsZero() {
		return
	}
	prequeueID := s.PrequeueID
	t.mu.Lock()
	if p := t.pending[prequeueID]; p != nil {
		if s.ClientRequestedAt.IsZero() {
			s.ClientRequestedAt = p.requestedAt
		}
		if s.PrequeueReadyAt.IsZero() {
			s.PrequeueReadyAt = p.readyAt
		}
		if s.PrequeueID != "" && s.TitleID == "" {
			s.TitleID = p.titleID
		}
		if s.UserID == "" {
			s.UserID = p.userID
		}
		if s.ImdbID == "" {
			s.ImdbID = p.imdbID
		}
		if s.Year == 0 {
			s.Year = p.year
		}
		if s.TitleName == "" {
			s.TitleName = p.titleName
		}
		if s.ReleaseName == "" {
			s.ReleaseName = p.releaseName
		}
		if s.MediaType == "" {
			s.MediaType = p.mediaType
		}
		if len(s.Candidates) == 0 && len(p.candidates) > 0 {
			s.Candidates = sortedCandidateAttempts(p.candidates)
		}
		delete(t.pending, prequeueID)
	}
	t.mu.Unlock()
	t.storeAndLog(s)
}

// storeAndLog derives durations, appends the sample to the rolling window and
// emits the PLAYBACK_LATENCY line. Callers handle pending-state correlation.
func (t *PlaybackLatencyTracker) storeAndLog(s PlaybackLatencySample) {
	s = deriveLatencyDurations(s)
	t.mu.Lock()
	t.seq++
	s.ID = fmt.Sprintf("L%d", t.seq)
	t.samples = append(t.samples, s)
	if len(t.samples) > t.max {
		t.samples = t.samples[len(t.samples)-t.max:]
	}
	t.mu.Unlock()

	log.Printf("[latency] PLAYBACK_LATENCY total=%dms prequeue=%dms hlsCreate=%dms ffmpegWarmup=%dms serveWait=%dms service=%s title=%q complete=%v prequeueId=%s session=%s",
		s.TotalMs, s.PrequeueMs, s.HLSCreateMs, s.FFmpegWarmupMs, s.ServeWaitMs,
		orUnknown(s.ServiceType), s.TitleName, s.Complete, s.PrequeueID, s.SessionID)
}

// NotePrequeueOnlySample records a prequeue-phase-only sample (t0→t1) when no
// HLS session ever served a media segment (non-HLS stream, or the segment never
// materialized). It surfaces those iterations in the latency table as
// complete=false with a valid prequeueMs — precisely the phase the resolution
// work targets. No-op once a full sample has consumed the pending state.
func (t *PlaybackLatencyTracker) NotePrequeueOnlySample(prequeueID string) {
	if t == nil || prequeueID == "" {
		return
	}
	t.mu.Lock()
	p := t.pending[prequeueID]
	if p == nil {
		t.mu.Unlock()
		return // already recorded (a full sample consumed it) or unknown
	}
	delete(t.pending, prequeueID)
	candidates := sortedCandidateAttempts(p.candidates)
	t.mu.Unlock()

	t.storeAndLog(PlaybackLatencySample{
		PrequeueID:        prequeueID,
		TitleID:           p.titleID,
		UserID:            p.userID,
		ImdbID:            p.imdbID,
		Year:              p.year,
		TitleName:         p.titleName,
		MediaType:         p.mediaType,
		ReleaseName:       p.releaseName,
		ClientRequestedAt: p.requestedAt,
		PrequeueReadyAt:   p.readyAt,
		Candidates:        candidates,
		Notes:             []string{"no HLS session served a segment — prequeue phase only"},
	})
}

// NotePrequeueFailedSample records a prequeue that never reached ready (every
// candidate failed or was rejected, cancelled, ...) as a complete=false row so
// the all-candidates-dead path is measurable with its
// per-candidate attempts. Consumes the pending state like
// NotePrequeueOnlySample; no-op once a full sample already did.
func (t *PlaybackLatencyTracker) NotePrequeueFailedSample(prequeueID, reason string) {
	if t == nil || prequeueID == "" {
		return
	}
	t.mu.Lock()
	p := t.pending[prequeueID]
	if p == nil {
		t.mu.Unlock()
		return // already recorded (a full sample consumed it) or unknown
	}
	delete(t.pending, prequeueID)
	candidates := sortedCandidateAttempts(p.candidates)
	failedAt := time.Now()
	requestedAt := p.requestedAt
	t.mu.Unlock()

	trimmed := strings.TrimSpace(reason)
	if trimmed == "" {
		trimmed = "prequeue failed"
	}
	t.storeAndLog(PlaybackLatencySample{
		PrequeueID:        prequeueID,
		TitleID:           p.titleID,
		UserID:            p.userID,
		ImdbID:            p.imdbID,
		Year:              p.year,
		TitleName:         p.titleName,
		MediaType:         p.mediaType,
		ReleaseName:       p.releaseName,
		ClientRequestedAt: requestedAt,
		PrequeueReadyAt:   failedAt,
		Candidates:        candidates,
		Notes:             []string{"prequeue failed: " + trimmed},
	})
	log.Printf("[latency] PREQUEUE_FAILURE prequeueMs=%dms reason=%q candidates=%d prequeueId=%s",
		time.Since(requestedAt).Milliseconds(), trimmed, len(candidates), prequeueID)
}

func sortedCandidateAttempts(m map[int]PlaybackCandidateAttempt) []PlaybackCandidateAttempt {
	if len(m) == 0 {
		return nil
	}
	out := make([]PlaybackCandidateAttempt, 0, len(m))
	for _, attempt := range m {
		out = append(out, attempt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out
}

func orUnknown(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}

func deriveLatencyDurations(s PlaybackLatencySample) PlaybackLatencySample {
	ms := func(from, to time.Time) int64 {
		if from.IsZero() || to.IsZero() {
			return -1
		}
		return to.Sub(from).Milliseconds()
	}
	s.PrequeueMs = ms(s.ClientRequestedAt, s.PrequeueReadyAt)
	// Ready before the click (shared prewarm work / re-click on an already-ready
	// entry) means the prequeue phase cost the client nothing.
	if s.PrequeueMs < 0 && !s.ClientRequestedAt.IsZero() && !s.PrequeueReadyAt.IsZero() {
		s.PrequeueMs = 0
	}
	// HLS creation is normally after ready (web path). For prequeue-created
	// sessions (HDR/audio transcode) it can precede ready; measure from t0.
	hlsFrom := s.PrequeueReadyAt
	if hlsFrom.IsZero() {
		hlsFrom = s.ClientRequestedAt
	}
	s.HLSCreateMs = ms(hlsFrom, s.HLSSessionCreatedAt)
	if s.HLSCreateMs < 0 && !s.HLSSessionCreatedAt.IsZero() {
		s.HLSCreateMs = -2 // session exists but t1 unknown
	}
	s.FFmpegWarmupMs = ms(s.HLSSessionCreatedAt, s.FirstSegmentReadyAt)
	s.ServeWaitMs = ms(s.FirstSegmentReadyAt, s.FirstSegmentSentAt)
	s.TotalMs = ms(s.ClientRequestedAt, s.FirstSegmentSentAt)
	s.Complete = !s.ClientRequestedAt.IsZero() && !s.PrequeueReadyAt.IsZero() &&
		!s.HLSSessionCreatedAt.IsZero() && !s.FirstSegmentReadyAt.IsZero() && !s.FirstSegmentSentAt.IsZero()
	if !s.ClientRequestedAt.IsZero() && s.FirstSegmentSentAt.IsZero() {
		s.Notes = append(s.Notes, "no first segment served")
	}
	if s.ClientRequestedAt.IsZero() {
		s.Notes = append(s.Notes, "no prequeue correlation (direct HLS start)")
	}
	return s
}
