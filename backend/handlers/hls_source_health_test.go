package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"novastream/config"
	nzbfilesystemlegacy "novastream/internal/nzbfilesystem"
	"novastream/internal/usenet"
	"novastream/models"
	"novastream/services/badstreams"
)

func missingArticleErr() error {
	return &nzbfilesystemlegacy.PartialContentError{
		BytesRead:     1024,
		TotalExpected: 2048,
		UnderlyingErr: &usenet.ArticleNotFoundError{UnderlyingErr: errors.New("article not found"), BytesRead: 1024},
	}
}

// resetFailureRegistry gives a test an empty shared failure registry.
func resetFailureRegistry(t *testing.T) {
	t.Helper()
	defaultStreamFailureRegistry.mu.Lock()
	saved := defaultStreamFailureRegistry.records
	defaultStreamFailureRegistry.records = map[string]streamFailureRecord{}
	defaultStreamFailureRegistry.mu.Unlock()
	t.Cleanup(func() {
		defaultStreamFailureRegistry.mu.Lock()
		defaultStreamFailureRegistry.records = saved
		defaultStreamFailureRegistry.mu.Unlock()
	})
}

func registerHLSSession(m *HLSManager, session *HLSSession) {
	m.mu.Lock()
	m.sessions[session.ID] = session
	m.mu.Unlock()
}

func TestConfirmedStreamFailureIsContentOnly(t *testing.T) {
	resetFailureRegistry(t)
	if _, ok := defaultStreamFailureRegistry.recordRecognizedFailure("/webdav/movies/broken.mkv", missingArticleErr()); !ok {
		t.Fatal("missing articles were not recognized")
	}
	// Callers name the path with or without the WebDAV prefix.
	if reason, ok := ConfirmedStreamFailure("movies/broken.mkv"); !ok || reason != "article_not_found" {
		t.Fatalf("ConfirmedStreamFailure = %q, %v", reason, ok)
	}
	// A provider outage is transient: the release itself is fine.
	if _, ok := defaultStreamFailureRegistry.recordRecognizedFailure("/webdav/movies/outage.mkv", errors.New("provider temporarily unavailable")); !ok {
		t.Fatal("provider outage was not recognized")
	}
	if _, ok := ConfirmedStreamFailure("/webdav/movies/outage.mkv"); ok {
		t.Fatal("a provider outage counted as a content failure")
	}
	if _, ok := ConfirmedStreamFailure("/webdav/movies/fine.mkv"); ok {
		t.Fatal("a path without failures reported one")
	}
}

func TestHLSPipeReadFailureIsReported(t *testing.T) {
	resetFailureRegistry(t)
	service := badstreams.New(filepath.Join(t.TempDir(), "bad_streams.json"))
	SetStreamReleaseBadStreams(service)
	t.Cleanup(func() { SetStreamReleaseBadStreams(nil) })
	rememberStreamRelease("/webdav/movies/pipe.mkv", models.NZBResult{Title: "Pipe.Movie-GRP", ServiceType: models.ServiceTypeUsenet})

	m := NewHLSManager(t.TempDir(), "", "", nil)
	var invalidated []string
	m.onFailedPath = func(path string) { invalidated = append(invalidated, path) }
	session := &HLSSession{ID: "pipe1", Path: "/movies/pipe.mkv", OriginalPath: "/webdav/movies/pipe.mkv", OutputDir: t.TempDir()}
	registerHLSSession(m, session)

	reader := m.sourceMonitor(session).wrap(io.MultiReader(strings.NewReader("data"), &failingReader{err: missingArticleErr()}), nil, 0)
	if _, err := io.ReadAll(reader); err == nil {
		t.Fatal("the read error was swallowed")
	}
	if _, ok := ConfirmedStreamFailure("/webdav/movies/pipe.mkv"); !ok {
		t.Fatal("the pipe's missing articles were not recorded")
	}
	health, _ := m.SourceHealth("pipe1")
	if health.ContentFailure != "article_not_found" {
		t.Fatalf("health = %+v", health)
	}
	if !service.IsBad(models.NZBResult{Title: "Pipe.Movie-GRP", ServiceType: models.ServiceTypeUsenet}) {
		t.Fatal("the release was not marked bad")
	}
	if len(invalidated) != 1 || invalidated[0] != "/webdav/movies/pipe.mkv" {
		t.Fatalf("invalidated prequeues for %v", invalidated)
	}
	// Repeated reads of the same damage report it once.
	_, _ = io.ReadAll(m.sourceMonitor(session).wrap(&failingReader{err: missingArticleErr()}, nil, 0))
	if len(invalidated) != 1 {
		t.Fatalf("reported again: %v", invalidated)
	}
}

type failingReader struct{ err error }

func (f *failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestThrottlingProxyReportsZeroFill(t *testing.T) {
	resetFailureRegistry(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte{0x47, 1, 2})
		_, _ = w.Write(make([]byte, zeroFillRunThreshold+1024))
	}))
	defer upstream.Close()
	m := NewHLSManager(t.TempDir(), "", "", nil)
	m.SetConfigManager(newEngineConfig(t, config.UsenetEngineSettings{
		Name: "AltMount", Type: "altmount", Enabled: true, WebDAVBaseURL: upstream.URL + "/webdav/", Category: "mediastorm",
	}))
	streamURL := upstream.URL + "/webdav/mediastorm/Zero.Movie-GRP/Zero.Movie-GRP.mkv"
	session := &HLSSession{ID: "zero1", Path: streamURL, OriginalPath: streamURL, OutputDir: t.TempDir()}
	registerHLSSession(m, session)
	proxy, localURL, err := newThrottlingProxy(streamURL, session, m.applyExternalUsenetWebDAVAuth, m.sourceMonitor(session))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		health, _ := m.SourceHealth("zero1")
		if _, ok := ConfirmedStreamFailure(streamURL); ok && health.ContentFailure == zeroFilledFailureReason {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("zero fill not reported: health %+v", health)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestThrottlingProxyRecordsGoneAndBlockedUpstream(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "gone") {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return // the proxy's connection warm-up
		}
		_, _ = w.Write([]byte("head"))
		w.(http.Flusher).Flush()
		<-release // the source stops delivering
	}))
	defer upstream.Close()
	m := NewHLSManager(t.TempDir(), "", "", nil)

	gone := &HLSSession{ID: "gone1", Path: upstream.URL + "/gone.mkv", OutputDir: t.TempDir()}
	registerHLSSession(m, gone)
	proxy, localURL, err := newThrottlingProxy(gone.Path, gone, nil, m.sourceMonitor(gone))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if health, _ := m.SourceHealth("gone1"); health.UpstreamStatus != http.StatusNotFound {
		t.Fatalf("health after 404 = %+v", health)
	}

	stalled := &HLSSession{ID: "stall1", Path: upstream.URL + "/stall.mkv", OutputDir: t.TempDir()}
	registerHLSSession(m, stalled)
	proxy2, localURL2, err := newThrottlingProxy(stalled.Path, stalled, nil, m.sourceMonitor(stalled))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy2.Close()
	defer close(release) // before the proxy closes: its handler waits on the source
	go func() {
		// FFmpeg's side: the proxy answers once data flows.
		if resp, err := http.Get(localURL2); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if health, _ := m.SourceHealth("stall1"); health.SourceBlockedFor >= 200*time.Millisecond {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a source that stopped delivering was not reported as blocked")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHLSSourceHealthRecoveryAndSegmentTimeouts(t *testing.T) {
	m := NewHLSManager(t.TempDir(), "", "", nil)
	h := &VideoHandler{hlsManager: m}
	session := &HLSSession{ID: "rec1", OutputDir: t.TempDir()}
	registerHLSSession(m, session)
	if health, ok := h.HLSSourceHealth("rec1"); !ok || health.RecoveryExhausted || health.SegmentTimeouts != 0 {
		t.Fatalf("fresh session health = %+v, %v", health, ok)
	}
	session.noteRecoveryExhausted()
	session.noteSegmentTimeout()
	health, _ := h.HLSSourceHealth("rec1")
	if !health.RecoveryExhausted || health.SegmentTimeouts != 1 || time.Since(health.LastSegmentTimeout) > time.Second {
		t.Fatalf("health = %+v", health)
	}
	if _, ok := h.HLSSourceHealth("missing"); ok {
		t.Fatal("health for an unknown session")
	}
}

func TestVideoHandlerReportContentFailure(t *testing.T) {
	resetFailureRegistry(t)
	h := &VideoHandler{}
	h.ReportContentFailure("/movies/webdav.mkv", errors.New("connection reset"))
	if _, ok := ConfirmedStreamFailure("/webdav/movies/webdav.mkv"); ok {
		t.Fatal("an unrecognized error was recorded")
	}
	h.ReportContentFailure("/movies/webdav.mkv", missingArticleErr())
	if _, ok := ConfirmedStreamFailure("/webdav/movies/webdav.mkv"); !ok {
		t.Fatal("WebDAV read failure was not recorded under the stream path")
	}
}

// A segment past the end of a completed output, or one the player stopped
// waiting for, is no sign of a failing source.
func TestSegmentTimeoutsCountOnlyMissingSegments(t *testing.T) {
	m := NewHLSManager(t.TempDir(), "", "", nil)
	done := &HLSSession{ID: "done1", OutputDir: t.TempDir(), Completed: true, MinSegmentRequested: -1, MaxSegmentRequested: -1}
	registerHLSSession(m, done)
	rec := httptest.NewRecorder()
	m.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/segment50.ts", nil), "done1", "segment50.ts")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("segment after the end = %d", rec.Code)
	}
	if health, _ := m.SourceHealth("done1"); health.SegmentTimeouts != 0 || !health.Completed {
		t.Fatalf("health after the end = %+v", health)
	}

	running := &HLSSession{ID: "run1", OutputDir: t.TempDir(), MinSegmentRequested: -1, MaxSegmentRequested: -1}
	registerHLSSession(m, running)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	m.ServeSegment(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/segment3.ts", nil).WithContext(ctx), "run1", "segment3.ts")
	if time.Since(start) > 5*time.Second {
		t.Fatal("a dropped request kept waiting for its segment")
	}
	if health, _ := m.SourceHealth("run1"); health.SegmentTimeouts != 0 {
		t.Fatalf("a dropped request counted as a timeout: %+v", health)
	}

	running.noteSegmentTimeout()
	running.noteSegmentTimeout()
	health, _ := m.SourceHealth("run1")
	if health.SegmentTimeouts != 2 || health.PreviousSegmentTimeout.IsZero() || health.PreviousSegmentTimeout.After(health.LastSegmentTimeout) {
		t.Fatalf("health after two timeouts = %+v", health)
	}
}

// A 404 is cleared when the upstream answers again or FFmpeg starts over;
// a read still waiting stays blocked when another one finishes.
func TestSourceHealthRecoversAndTracksEachRead(t *testing.T) {
	m := NewHLSManager(t.TempDir(), "", "", nil)
	session := &HLSSession{ID: "up1", OutputDir: t.TempDir()}
	registerHLSSession(m, session)
	mon := m.sourceMonitor(session)
	mon.upstreamStatus(http.StatusGone)
	mon.upstreamStatus(http.StatusTooManyRequests)
	if health, _ := m.SourceHealth("up1"); health.UpstreamStatus != http.StatusGone {
		t.Fatalf("health after 410, 429 = %+v", health)
	}
	mon.upstreamStatus(http.StatusPartialContent)
	if health, _ := m.SourceHealth("up1"); health.UpstreamStatus != 0 {
		t.Fatalf("a renewed link stayed gone: %+v", health)
	}
	mon.upstreamStatus(http.StatusNotFound)
	session.noteRecoveryExhausted()
	session.mu.Lock()
	session.sourceHealth.restarted()
	session.mu.Unlock()
	if health, _ := m.SourceHealth("up1"); health.UpstreamStatus != 0 || health.RecoveryExhausted {
		t.Fatalf("a restart kept the old failures: %+v", health)
	}

	blocked := make(chan struct{})
	slow := mon.wrap(readerFunc(func(p []byte) (int, error) { <-blocked; return 0, io.EOF }), nil, 0)
	fast := mon.wrap(strings.NewReader("data"), nil, 0)
	go func() { _, _ = slow.Read(make([]byte, 8)) }()
	defer close(blocked)
	time.Sleep(50 * time.Millisecond)
	_, _ = io.ReadAll(fast)
	if health, _ := m.SourceHealth("up1"); health.SourceBlockedFor < 40*time.Millisecond {
		t.Fatalf("a finished read cleared one still waiting: %+v", health)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The WebDAV server's readers (thumbnails, probes, external mounts) report
// damage to the file, not provider trouble.
func TestReportContentFailureIgnoresProviderTrouble(t *testing.T) {
	resetFailureRegistry(t)
	h := &VideoHandler{}
	h.ReportContentFailure("/movies/outage.mkv", errors.New("provider temporarily unavailable"))
	defaultStreamFailureRegistry.mu.Lock()
	recorded := len(defaultStreamFailureRegistry.records)
	defaultStreamFailureRegistry.mu.Unlock()
	if recorded != 0 {
		t.Fatalf("a provider outage seen by a WebDAV reader was recorded (%d records)", recorded)
	}
}
