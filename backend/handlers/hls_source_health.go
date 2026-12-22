package handlers

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"

	"novastream/internal/requestsecurity"
)

// HLS sessions read their source through the throttling proxy (direct URLs,
// the local WebDAV) or a pipe. Neither path reported what went wrong with the
// source: a missing article, a zero-filled hole from an external Usenet
// engine or an upstream that answers 404 only showed up as FFmpeg input
// errors, three same-source recovery attempts and finally SEGMENT_TIMEOUT.
// hlsSourceMonitor records them the way the direct stream handler does (the
// failure registry, the migration signal, the bad-release mark) and keeps a
// per-session health summary for in-process callers (the Jellyfin bridge).

// contentFailureReportInterval keeps repeated reads of one damaged file from
// marking and logging it over and over.
const contentFailureReportInterval = 30 * time.Second

// hlsSourceHealth is what an HLS session knows about its source. Guarded by
// the session's mu.
type hlsSourceHealth struct {
	contentFailure         string // recognized content failure reason (missing articles, zero fill)
	upstreamStatus         int    // 404 or 410 from the upstream of a direct URL, until it answers again
	recoveryExhausted      bool   // same-source recovery attempts used up
	segmentTimeouts        int
	lastSegmentTimeout     time.Time
	previousSegmentTimeout time.Time
}

// restarted clears what a fresh FFmpeg start (a seek, a restart of the copy
// timeline) tries again. Callers hold the session's mu.
func (h *hlsSourceHealth) restarted() {
	h.recoveryExhausted = false
	h.upstreamStatus = 0
}

// HLSSourceHealth is a snapshot of an HLS session's source health.
type HLSSourceHealth struct {
	Live      bool
	Completed bool
	// FatalError is set when FFmpeg found the stream unplayable.
	FatalError string
	// ContentFailure is a recognized content failure of the source (the
	// failure registry's reason), such as missing articles or zero fill.
	ContentFailure string
	// UpstreamStatus is a 404 or 410 the source's upstream answered.
	UpstreamStatus int
	// RecoveryExhausted: FFmpeg's input failed and the same-source recovery
	// attempts are used up.
	RecoveryExhausted bool
	// SourceBlockedFor is how long the current read from the source has been
	// waiting (0 when no read is blocked).
	SourceBlockedFor time.Duration
	// SegmentTimeouts counts the segments FFmpeg did not make within the
	// wait (not ones past the end of a completed output or dropped by the
	// player); Last and PreviousSegmentTimeout are when the last two were.
	SegmentTimeouts        int
	LastSegmentTimeout     time.Time
	PreviousSegmentTimeout time.Time
}

// SourceHealth returns the source health of an HLS session.
func (m *HLSManager) SourceHealth(sessionID string) (HLSSourceHealth, bool) {
	session, ok := m.GetSession(sessionID)
	if !ok {
		return HLSSourceHealth{}, false
	}
	return session.sourceHealthSnapshot(time.Now()), true
}

// HLSSourceHealth exposes SourceHealth for in-process callers.
func (h *VideoHandler) HLSSourceHealth(sessionID string) (HLSSourceHealth, bool) {
	if h == nil || h.hlsManager == nil {
		return HLSSourceHealth{}, false
	}
	return h.hlsManager.SourceHealth(sessionID)
}

func (session *HLSSession) sourceHealthSnapshot(now time.Time) HLSSourceHealth {
	session.mu.RLock()
	health := HLSSourceHealth{
		Live:                   session.IsLive,
		Completed:              session.Completed,
		FatalError:             session.FatalError,
		ContentFailure:         session.sourceHealth.contentFailure,
		UpstreamStatus:         session.sourceHealth.upstreamStatus,
		RecoveryExhausted:      session.sourceHealth.recoveryExhausted,
		SegmentTimeouts:        session.sourceHealth.segmentTimeouts,
		LastSegmentTimeout:     session.sourceHealth.lastSegmentTimeout,
		PreviousSegmentTimeout: session.sourceHealth.previousSegmentTimeout,
	}
	session.mu.RUnlock()
	health.SourceBlockedFor = session.sourceRead.blockedFor(now)
	return health
}

func (session *HLSSession) noteSegmentTimeout() {
	session.mu.Lock()
	session.sourceHealth.segmentTimeouts++
	session.sourceHealth.previousSegmentTimeout = session.sourceHealth.lastSegmentTimeout
	session.sourceHealth.lastSegmentTimeout = time.Now()
	session.mu.Unlock()
}

// sourceReadWatch tracks the session's reads from its source that are
// waiting: the throttling proxy may have several upstream requests open (a
// seek opens a new one before the old one ends).
type sourceReadWatch struct {
	mu    sync.Mutex
	reads map[*sourceHealthReader]time.Time
}

func (w *sourceReadWatch) begin(r *sourceHealthReader) {
	w.mu.Lock()
	if w.reads == nil {
		w.reads = map[*sourceHealthReader]time.Time{}
	}
	w.reads[r] = time.Now()
	w.mu.Unlock()
}

func (w *sourceReadWatch) end(r *sourceHealthReader) {
	w.mu.Lock()
	delete(w.reads, r)
	w.mu.Unlock()
}

// blockedFor is how long the longest waiting read has been waiting.
func (w *sourceReadWatch) blockedFor(now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	var longest time.Duration
	for _, started := range w.reads {
		longest = max(longest, now.Sub(started))
	}
	return longest
}

func (session *HLSSession) noteRecoveryExhausted() {
	session.mu.Lock()
	session.sourceHealth.recoveryExhausted = true
	session.mu.Unlock()
}

// hlsSourceMonitor watches what one HLS session reads from its source.
type hlsSourceMonitor struct {
	session *HLSSession
	// path is the source as the session's creator named it: failures are
	// recorded under it, so callers that know the stream by that path (the
	// Jellyfin bridge, the release registry) find them.
	path string
	cfg  ConfigProvider
	// onFailedPath drops ready prequeues pointing at a failed path.
	onFailedPath func(path string)
}

// sourceMonitor returns the monitor for a session's source reads.
func (m *HLSManager) sourceMonitor(session *HLSSession) *hlsSourceMonitor {
	path := session.OriginalPath
	if path == "" {
		path = session.Path
	}
	mon := &hlsSourceMonitor{session: session, path: path}
	if m != nil {
		mon.cfg, mon.onFailedPath = m.configManager, m.onFailedPath
	}
	return mon
}

// upstreamStatus notes the status the source's upstream answered. Only "the
// file is gone" counts: rate limits and server errors may pass. A success
// clears an earlier 404/410 (a link that was renewed).
func (mon *hlsSourceMonitor) upstreamStatus(code int) {
	if mon == nil {
		return
	}
	gone := code == http.StatusNotFound || code == http.StatusGone
	if !gone && (code < 200 || code >= 300) {
		return
	}
	mon.session.mu.Lock()
	if gone {
		mon.session.sourceHealth.upstreamStatus = code
	} else {
		mon.session.sourceHealth.upstreamStatus = 0
	}
	mon.session.mu.Unlock()
}

// readFailed records a failed open of or read from the source. Only failures
// the failure registry recognizes as content failures (or provider trouble)
// are recorded; a cancelled read is the session stopping.
func (mon *hlsSourceMonitor) readFailed(err error) {
	if mon == nil || err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return
	}
	reason, ok := missingArticleFailureReason(err)
	if !ok {
		return
	}
	if isContentStreamFailure(reason) {
		mon.session.mu.Lock()
		mon.session.sourceHealth.contentFailure = reason
		mon.session.mu.Unlock()
	}
	if reportStreamContentFailure(mon.path, err) && mon.onFailedPath != nil {
		mon.onFailedPath(mon.path)
	}
}

// zeroFilled records zero fill an external Usenet engine served for missing
// articles.
func (mon *hlsSourceMonitor) zeroFilled(offset int64) {
	mon.session.mu.Lock()
	mon.session.sourceHealth.contentFailure = zeroFilledFailureReason
	mon.session.mu.Unlock()
	if reportZeroFilledStream(defaultStreamFailureRegistry, mon.cfg, mon.path, offset) && mon.onFailedPath != nil {
		mon.onFailedPath(mon.path)
	}
}

// wrap returns body with its reads watched: how long a read waits on the
// source (the session's sourceRead), recognized read errors, and, for an
// external Usenet engine's URL, zero fill. offset is where body starts in the
// file. upstream names the URL actually read (nil for a pipe).
func (mon *hlsSourceMonitor) wrap(body io.Reader, upstream *url.URL, offset int64) io.Reader {
	if mon == nil || body == nil {
		return body
	}
	reader := &sourceHealthReader{r: body, mon: mon, offset: offset}
	if upstream != nil && mon.cfg != nil {
		if _, ok := externalUsenetEngineFor(mon.cfg, upstream); ok {
			reader.zeroFill = &zeroRunDetector{}
		}
	}
	return reader
}

type sourceHealthReader struct {
	r        io.Reader
	mon      *hlsSourceMonitor
	zeroFill *zeroRunDetector
	offset   int64
}

func (s *sourceHealthReader) Read(p []byte) (int, error) {
	watch := &s.mon.session.sourceRead
	watch.begin(s)
	n, err := s.r.Read(p)
	watch.end(s)
	if n > 0 {
		if s.zeroFill.observe(p[:n]) {
			go s.mon.zeroFilled(s.offset + int64(n))
		}
		s.offset += int64(n)
	}
	if err != nil {
		s.mon.readFailed(err)
	}
	return n, err
}

// reportStreamContentFailure records a recognized failure of path and, the
// first time within contentFailureReportInterval, signals migration and marks
// a content failure's release bad. It reports whether it did.
func reportStreamContentFailure(path string, err error) bool {
	reason, ok := missingArticleFailureReason(err)
	if !ok {
		return false
	}
	if previous, recent := defaultStreamFailureRegistry.confirmedRecent(path, contentFailureReportInterval); recent && previous.Reason == reason {
		return false
	}
	record, confirmed := defaultStreamFailureRegistry.recordRecognizedFailure(path, err)
	if !confirmed {
		return false
	}
	log.Printf("[stream-migration] confirmed stream failure path=%q reason=%s err=%v", requestsecurity.URLForLog(path), record.Reason, err)
	reportConfirmedStreamFailure(path, record)
	return true
}

// ReportContentFailure records a failure found while serving path outside the
// stream handlers (the WebDAV server that FFmpeg and other readers use): a
// recognized content failure signals migration, marks the release bad and
// drops ready prequeues for the path, as a failure in the stream handler does.
// Only damage to the file itself counts: the WebDAV server also serves
// thumbnails, probes and external mounts, whose provider trouble (an outage,
// a stream not found) says nothing about a playback.
func (h *VideoHandler) ReportContentFailure(path string, err error) {
	if reason, ok := missingArticleFailureReason(err); !ok || !isContentStreamFailure(reason) {
		return
	}
	if reportStreamContentFailure(path, err) {
		h.invalidatePrequeuesForFailedPath(path)
	}
}

// ReportFilledGap notes that holes left by missing Usenet articles were filled
// while serving path. The playback goes on, so nothing is recorded as a failure
// and no migration is signalled; only later searches stop offering the release.
func (h *VideoHandler) ReportFilledGap(path string) {
	// Marking writes a file, and this is called from the read path.
	go defaultStreamReleaseRegistry.markBad(path, streamFailureRecord{Reason: filledGapFailureReason})
}

// ConfirmedStreamFailure reports the content failure (missing articles, zero
// fill, a corrupted file, blocked content) confirmed for path within the
// confirmation window. Transient trouble such as a provider outage is not one.
func ConfirmedStreamFailure(path string) (string, bool) {
	record, ok := defaultStreamFailureRegistry.confirmedRecent(path, streamFailureConfirmationTTL)
	if !ok || !isContentStreamFailure(record.Reason) {
		return "", false
	}
	return record.Reason, true
}
