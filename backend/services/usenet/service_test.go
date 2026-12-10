package usenet

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"novastream/internal/usenetpool"

	"novastream/config"
	"novastream/internal/httpheaders"
	"novastream/models"
)

type stubClient struct {
	results map[string]bool
	// probes, when set, gives the article a found article reads as.
	probes map[string]articleProbe
	// delay holds each probe; active and peak count probes in flight,
	// shared between the clients of one provider.
	delay  time.Duration
	active *atomic.Int32
	peak   *atomic.Int32
	mu     sync.Mutex
	calls  []string
}

func (s *stubClient) ProbeArticle(ctx context.Context, messageID string) (articleProbe, bool, error) {
	if s.active != nil {
		n := s.active.Add(1)
		defer s.active.Add(-1)
		for m := s.peak.Load(); n > m && !s.peak.CompareAndSwap(m, n); m = s.peak.Load() {
		}
	}
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, messageID)
	p, ok := s.probes[messageID]
	if !ok {
		p = articleProbe{decoded: -1}
	}
	if res, ok := s.results[messageID]; ok {
		return p, res, nil
	}
	return p, true, nil // present by default
}

func (s *stubClient) Close() error { return nil }

type stubPoolManager struct {
	pool usenetpool.Pool
}

func (s *stubPoolManager) GetPool() (usenetpool.Pool, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("no pool configured")
	}
	return s.pool, nil
}

func (s *stubPoolManager) SetProviders(providers []usenetpool.ProviderConfig) error { return nil }

func (s *stubPoolManager) ClearPool() error {
	s.pool = nil
	return nil
}

func (s *stubPoolManager) HasPool() bool { return s.pool != nil }

func (s *stubPoolManager) AvailableConnections() int { return 0 }

func TestExtractSegmentIDs(t *testing.T) {
	sample := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <file subject="Example">
    <segments>
      <segment bytes="123" number="1">&lt;item1@test&gt;</segment>
      <segment bytes="124" number="2">&lt;item2@test&gt;</segment>
    </segments>
  </file>
</nzb>`)

	ids, total, has7z, subjects, err := extractSegmentIDs(sample)
	if err != nil {
		t.Fatalf("extractSegmentIDs returned error: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected total 2, got %d", total)
	}
	if len(ids) != 2 || ids[0] != "<item1@test>" || ids[1] != "<item2@test>" {
		t.Fatalf("unexpected ids: %#v", ids)
	}
	if has7z {
		t.Fatalf("expected has7z=false for sample without 7z")
	}
	if len(subjects) != 1 || subjects[0] != "Example" {
		t.Fatalf("unexpected subjects: %#v", subjects)
	}
}

func TestExtractSegmentIDsDetects7z(t *testing.T) {
	sample := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <file subject="[1/8] &quot;Movie.7z&quot; yEnc">
    <segments>
      <segment bytes="123" number="1">&lt;item1@test&gt;</segment>
    </segments>
  </file>
</nzb>`)

	_, total, has7z, subjects, err := extractSegmentIDs(sample)
	if err != nil {
		t.Fatalf("extractSegmentIDs returned error: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected total 1, got %d", total)
	}
	if !has7z {
		t.Fatalf("expected has7z=true when subject contains 7z")
	}
	if len(subjects) != 1 || !strings.Contains(subjects[0], "Movie.7z") {
		t.Fatalf("expected subject to include Movie.7z, got %#v", subjects)
	}
}

func TestServiceCheckHealth(t *testing.T) {
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{
		{
			Name:        "Test Provider",
			Host:        "news.example",
			Port:        563,
			SSL:         true,
			Username:    "user",
			Password:    "pass",
			Connections: 8,
			Enabled:     true,
		},
	}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	sampleNZB := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <file subject="Example">
    <segments>
      <segment bytes="123" number="1">&lt;item1@test&gt;</segment>
      <segment bytes="124" number="2">&lt;item2@test&gt;</segment>
    </segments>
  </file>
</nzb>`)

	stub := &stubClient{results: map[string]bool{
		"<item1@test>": true,
		"<item2@test>": false,
	}}

	svc := NewService(mgr, nil)
	svc.dialer = func(ctx context.Context, settings config.UsenetSettings) (statClient, error) {
		return stub, nil
	}
	svc.httpClient = newStaticHTTPClient(t, http.StatusOK, sampleNZB, http.Header{
		"Content-Type": {"application/xml"},
	})

	candidate := models.NZBResult{Title: "Example", DownloadURL: "https://example.com/test.nzb"}

	res, err := svc.CheckHealth(context.Background(), candidate)
	if err != nil {
		t.Fatalf("CheckHealth returned error: %v", err)
	}

	if res.Healthy {
		t.Fatalf("expected unhealthy result due to missing segment")
	}
	if res.Status != "missing_segments" {
		t.Fatalf("unexpected status: %s", res.Status)
	}
	if res.CheckedSegments != 2 || res.TotalSegments != 2 {
		t.Fatalf("unexpected segment counts: %+v", res)
	}
	if len(res.MissingSegments) != 1 || res.MissingSegments[0] != "<item2@test>" {
		t.Fatalf("unexpected missing segments: %+v", res.MissingSegments)
	}
	stub.mu.Lock()
	callCount := len(stub.calls)
	stub.mu.Unlock()
	if callCount != 2 {
		t.Fatalf("expected 2 NNTP checks, got %d", callCount)
	}
}

func TestServiceAllowsSevenZipArchives(t *testing.T) {
	// 7z archives are now supported (for uncompressed/store mode)
	// The health check should pass and actually check segments
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{
		{
			Name:        "Test Provider",
			Host:        "news.example",
			Port:        563,
			SSL:         true,
			Username:    "user",
			Password:    "pass",
			Connections: 8,
			Enabled:     true,
		},
	}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	sampleNZB := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <file subject="[1/8] &quot;Movie.Part1.7z&quot; yEnc">
    <segments>
      <segment bytes="123" number="1">&lt;item1@test&gt;</segment>
    </segments>
  </file>
</nzb>`)

	stub := &stubClient{results: map[string]bool{
		"<item1@test>": true,
	}}

	svc := NewService(mgr, nil)
	svc.httpClient = newStaticHTTPClient(t, http.StatusOK, sampleNZB, http.Header{
		"Content-Type": {"application/xml"},
	})
	svc.dialer = func(ctx context.Context, settings config.UsenetSettings) (statClient, error) {
		return stub, nil
	}

	candidate := models.NZBResult{Title: "Movie", DownloadURL: "https://example.com/movie.nzb"}

	res, err := svc.CheckHealth(context.Background(), candidate)
	if err != nil {
		t.Fatalf("CheckHealth returned error: %v", err)
	}

	if !res.Healthy {
		t.Fatalf("expected healthy result for 7z archive, got status: %s", res.Status)
	}
	if res.TotalSegments != 1 {
		t.Fatalf("expected total segments to reflect parsed NZB, got %d", res.TotalSegments)
	}
	if res.CheckedSegments != 1 {
		t.Fatalf("expected 1 checked segment, got %d", res.CheckedSegments)
	}
}

func TestServiceSamplingStrategy(t *testing.T) {
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{
		{
			Name:        "Test Provider",
			Host:        "news.example",
			Port:        563,
			SSL:         true,
			Username:    "user",
			Password:    "pass",
			Connections: 8,
			Enabled:     true,
		},
	}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	var builder strings.Builder
	builder.WriteString(`<?xml version="1.0" encoding="UTF-8"?>\n<nzb>\n  <file subject="Example">\n    <segments>\n`)
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&builder, "      <segment bytes=\"%d\" number=\"%d\">&lt;seg%02d@test&gt;</segment>\n", i+100, i+1, i)
	}
	builder.WriteString("    </segments>\n  </file>\n</nzb>")
	sampleNZB := []byte(builder.String())

	results := make(map[string]bool)
	for i := 0; i < 20; i++ {
		results[fmt.Sprintf("<seg%02d@test>", i)] = true
	}

	stub := &stubClient{results: results}

	svc := NewService(mgr, nil)
	svc.dialer = func(ctx context.Context, settings config.UsenetSettings) (statClient, error) {
		return stub, nil
	}
	svc.httpClient = newStaticHTTPClient(t, http.StatusOK, sampleNZB, http.Header{
		"Content-Type": {"application/xml"},
	})

	candidate := models.NZBResult{Title: "Example", DownloadURL: "https://example.com/test.nzb"}

	res, err := svc.CheckHealth(context.Background(), candidate)
	if err != nil {
		t.Fatalf("CheckHealth returned error: %v", err)
	}

	if res.CheckedSegments != 5 {
		t.Fatalf("expected 5 sampled segments (first, last, 3 mid-file), got %d", res.CheckedSegments)
	}
	if !res.Sampled {
		t.Fatalf("expected sampled flag to be true when only a subset is checked")
	}

	stub.mu.Lock()
	defer stub.mu.Unlock()

	if len(stub.calls) != res.CheckedSegments {
		t.Fatalf("expected %d NNTP checks, got %d", res.CheckedSegments, len(stub.calls))
	}

	callSet := make(map[string]struct{}, len(stub.calls))
	for _, id := range stub.calls {
		callSet[id] = struct{}{}
	}
	if len(callSet) != len(stub.calls) {
		t.Fatalf("expected %d unique segments, got %d", len(stub.calls), len(callSet))
	}

	firstID := "<seg00@test>"
	lastID := "<seg19@test>"
	if _, ok := callSet[firstID]; !ok {
		t.Fatalf("expected first segment %s to be sampled", firstID)
	}
	if _, ok := callSet[lastID]; !ok {
		t.Fatalf("expected last segment %s to be sampled", lastID)
	}

	middleFound := false
	for id := range callSet {
		if id != firstID && id != lastID {
			middleFound = true
			break
		}
	}
	if !middleFound {
		t.Fatalf("expected at least one middle segment to be sampled")
	}

	if !res.Healthy {
		t.Fatalf("expected healthy result when all segments verified")
	}
}

func TestServiceSamplingPrefersPayloadFiles(t *testing.T) {
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{
		{
			Name:        "Test Provider",
			Host:        "news.example",
			Port:        563,
			SSL:         true,
			Username:    "user",
			Password:    "pass",
			Connections: 8,
			Enabled:     true,
		},
	}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	sampleNZB := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <file subject="[001/004] - &quot;movie.par2&quot; yEnc">
    <segments>
      <segment bytes="123" number="1">&lt;par2@test&gt;</segment>
    </segments>
  </file>
  <file subject="[002/004] - &quot;movie.nfo&quot; yEnc">
    <segments>
      <segment bytes="123" number="1">&lt;nfo@test&gt;</segment>
    </segments>
  </file>
  <file subject="[003/004] - &quot;movie.r00&quot; yEnc">
    <segments>
      <segment bytes="123" number="1">&lt;rar00a@test&gt;</segment>
      <segment bytes="124" number="2">&lt;rar00b@test&gt;</segment>
    </segments>
  </file>
  <file subject="[004/004] - &quot;movie.r01&quot; yEnc">
    <segments>
      <segment bytes="125" number="1">&lt;rar01a@test&gt;</segment>
      <segment bytes="126" number="2">&lt;rar01b@test&gt;</segment>
    </segments>
  </file>
</nzb>`)

	stub := &stubClient{results: map[string]bool{
		"<par2@test>":   true,
		"<nfo@test>":    true,
		"<rar00a@test>": true,
		"<rar00b@test>": true,
		"<rar01a@test>": true,
		"<rar01b@test>": true,
	}}

	svc := NewService(mgr, nil)
	svc.dialer = func(ctx context.Context, settings config.UsenetSettings) (statClient, error) {
		return stub, nil
	}
	svc.httpClient = newStaticHTTPClient(t, http.StatusOK, sampleNZB, http.Header{
		"Content-Type": {"application/xml"},
	})

	candidate := models.NZBResult{Title: "Movie", DownloadURL: "https://example.com/movie.nzb"}

	res, err := svc.CheckHealth(context.Background(), candidate)
	if err != nil {
		t.Fatalf("CheckHealth returned error: %v", err)
	}
	if !res.Healthy {
		t.Fatalf("expected healthy result, got status %s", res.Status)
	}
	if res.CheckedSegments != 4 {
		t.Fatalf("expected all 4 payload segments checked, got %d", res.CheckedSegments)
	}
	if !res.Sampled {
		t.Fatalf("expected sampled flag (par2 and nfo not checked)")
	}

	stub.mu.Lock()
	defer stub.mu.Unlock()
	for _, id := range stub.calls {
		if id == "<par2@test>" || id == "<nfo@test>" {
			t.Fatalf("sampled non-payload segment %s; calls=%v", id, stub.calls)
		}
	}
}

func TestServiceSamplingStrategyLargeNZB(t *testing.T) {
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{
		{
			Name:        "Test Provider",
			Host:        "news.example",
			Port:        563,
			SSL:         true,
			Username:    "user",
			Password:    "pass",
			Connections: 8,
			Enabled:     true,
		},
	}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	segmentCount := 200
	var builder strings.Builder
	builder.WriteString(`<?xml version="1.0" encoding="UTF-8"?>\n<nzb>\n  <file subject="Example">\n    <segments>\n`)
	for i := 0; i < segmentCount; i++ {
		fmt.Fprintf(&builder, "      <segment bytes=\"%d\" number=\"%d\">&lt;seg%03d@test&gt;</segment>\n", i+100, i+1, i)
	}
	builder.WriteString("    </segments>\n  </file>\n</nzb>")
	sampleNZB := []byte(builder.String())

	results := make(map[string]bool)
	for i := 0; i < segmentCount; i++ {
		results[fmt.Sprintf("<seg%03d@test>", i)] = true
	}

	stub := &stubClient{results: results}

	svc := NewService(mgr, nil)
	svc.dialer = func(ctx context.Context, settings config.UsenetSettings) (statClient, error) {
		return stub, nil
	}
	svc.httpClient = newStaticHTTPClient(t, http.StatusOK, sampleNZB, http.Header{
		"Content-Type": {"application/xml"},
	})

	candidate := models.NZBResult{Title: "Example", DownloadURL: "https://example.com/test.nzb"}

	res, err := svc.CheckHealth(context.Background(), candidate)
	if err != nil {
		t.Fatalf("CheckHealth returned error: %v", err)
	}

	if res.CheckedSegments != 5 {
		t.Fatalf("expected 5 sampled segments, got %d", res.CheckedSegments)
	}
	if !res.Sampled {
		t.Fatalf("expected sampled flag to be true")
	}

	stub.mu.Lock()
	defer stub.mu.Unlock()

	if len(stub.calls) != res.CheckedSegments {
		t.Fatalf("expected %d NNTP checks, got %d", res.CheckedSegments, len(stub.calls))
	}

	callSet := make(map[string]struct{}, len(stub.calls))
	for _, id := range stub.calls {
		callSet[id] = struct{}{}
	}
	if len(callSet) != res.CheckedSegments {
		t.Fatalf("expected %d unique segments, got %d", res.CheckedSegments, len(callSet))
	}

	for i := 0; i < 1; i++ {
		id := fmt.Sprintf("<seg%03d@test>", i)
		if _, ok := callSet[id]; !ok {
			t.Fatalf("missing expected leading sample %s", id)
		}
	}
	for i := segmentCount - 1; i < segmentCount; i++ {
		id := fmt.Sprintf("<seg%03d@test>", i)
		if _, ok := callSet[id]; !ok {
			t.Fatalf("missing expected trailing sample %s", id)
		}
	}

	middleHit := false
	for i := 1; i < segmentCount-1; i++ {
		id := fmt.Sprintf("<seg%03d@test>", i)
		if _, ok := callSet[id]; ok {
			middleHit = true
			break
		}
	}
	if !middleHit {
		t.Fatalf("expected at least one middle segment to be sampled")
	}

	if !res.Healthy {
		t.Fatalf("expected healthy result when sampled segments verified")
	}
}

func TestServiceCheckHealthErrorsWithoutHost(t *testing.T) {
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	svc := NewService(mgr, nil)

	_, err := svc.CheckHealth(context.Background(), models.NZBResult{DownloadURL: "https://example.com/file.nzb"})
	if err == nil {
		t.Fatalf("expected error when host missing")
	}
}

func TestServiceCheckHealthSkipsDirectProvidersForExternalEngineProfile(t *testing.T) {
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{}
	cfg.UsenetEngines = []config.UsenetEngineSettings{{
		Name:            "AltMount",
		Type:            "altmount",
		Enabled:         true,
		BaseURL:         "http://altmount.test",
		AllowedProfiles: []string{"profile-1"},
	}}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	svc := NewService(mgr, nil)
	res, err := svc.CheckHealth(context.Background(), models.NZBResult{
		DownloadURL: "https://example.com/file.nzb",
		Attributes:  map[string]string{"profileId": "profile-1"},
	})
	if err != nil {
		t.Fatalf("CheckHealth returned error: %v", err)
	}
	if res == nil || !res.Healthy || res.Status != "external_engine" {
		t.Fatalf("health result = %#v, want healthy external_engine", res)
	}

	_, err = svc.CheckHealth(context.Background(), models.NZBResult{
		DownloadURL: "https://example.com/file.nzb",
		Attributes:  map[string]string{"profileId": "profile-2"},
	})
	if err == nil || !strings.Contains(err.Error(), "no enabled usenet providers configured") {
		t.Fatalf("profile-2 error = %v, want no enabled provider", err)
	}
}

func TestFetchNZBSetsDownloadHeaders(t *testing.T) {
	var receivedUserAgent string
	var receivedAccept string

	svc := NewService(nil, nil)
	svc.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			receivedUserAgent = req.Header.Get("User-Agent")
			receivedAccept = req.Header.Get("Accept")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0"?><nzb></nzb>`)),
				Header:     http.Header{"Content-Disposition": []string{`attachment; filename="test.nzb"`}},
				Request:    req,
			}, nil
		}),
	}

	_, _, err := svc.fetchNZB(context.Background(), "https://example.com/test.nzb", models.NZBResult{Title: "Test"})
	if err != nil {
		t.Fatalf("fetchNZB returned error: %v", err)
	}
	if receivedUserAgent != httpheaders.NZBDownloadUserAgent {
		t.Fatalf("User-Agent = %q, want %q", receivedUserAgent, httpheaders.NZBDownloadUserAgent)
	}
	if receivedAccept == "" {
		t.Fatal("expected Accept header to be set")
	}
}

const testNZBURL = "https://api.nzbgeek.info/api?t=get&id=238a58fa5455b88139694cb3377915a4&apikey=dTifiaj5zQWtvzpF6sf5L0XYGTUwFT1N"

func TestFullHealthCheckSpecificNZB(t *testing.T) {
	if os.Getenv("NOVASTREAM_INTEGRATION_TESTS") == "" {
		t.Skip("skipping integration test that fetches a real NZB; set NOVASTREAM_INTEGRATION_TESTS=1 to run")
	}

	ctx := context.Background()

	// Create config with dummy Usenet settings (as in other tests)
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{
		{
			Name:        "Test Provider",
			Host:        "news.example",
			Port:        563,
			SSL:         true,
			Username:    "user",
			Password:    "pass",
			Connections: 20,
			Enabled:     true,
		},
	}

	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatalf("Failed to save config: %v", err)
	}

	// Create service with config manager
	svc := NewService(mgr, nil)

	// Set up mock client to simulate all segments as healthy
	stub := &stubClient{results: make(map[string]bool)} // Start empty, assume all healthy (return false for missing)
	svc.dialer = func(ctx context.Context, settings config.UsenetSettings) (statClient, error) {
		return stub, nil
	}

	httpClient := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, testNZBURL, nil)
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("Failed to fetch NZB: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("NZB fetch failed with status: %s", resp.Status)
	}

	nzbData, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read NZB body: %v", err)
	}

	if len(nzbData) == 0 {
		t.Fatal("NZB body is empty")
	}

	// Parse segments - use the internal extractSegmentIDs from service
	allSegments, total, _, _, err := extractSegmentIDs(nzbData)
	if err != nil {
		t.Fatalf("Failed to parse segments: %v", err)
	}
	t.Logf("Parsed %d total segments", total)

	if len(allSegments) == 0 {
		t.Fatal("No segments found in NZB")
	}

	// Full check - no sampling, use first provider
	missing, _, err := svc.checkSegmentsWithDialer(ctx, allSegments, cfg.Usenet)
	if err != nil {
		t.Fatalf("Full health check failed: %v", err)
	}

	t.Logf("Full health check completed: %d/%d segments accessible, %d missing", total-len(missing), total, len(missing))

	if len(missing) > 0 {
		t.Errorf("Found %d missing segments", len(missing))
		for _, id := range missing[:10] { // log first 10
			t.Logf("Missing: %s", id)
		}
		if len(missing) > 10 {
			t.Logf("... and %d more", len(missing)-10)
		}
	} else {
		t.Log("All segments are healthy and present!")
	}
}

func TestCheckSegmentsWithDialerFallsBackToSecondaryProvider(t *testing.T) {
	ctx := context.Background()
	segmentID := "missing@example"

	providers := []config.UsenetSettings{
		{Name: "Primary", Host: "primary.example", Enabled: true, Connections: 1},
		{Name: "Backup", Host: "backup.example", Enabled: true, Connections: 1},
	}

	svc := NewService(nil, nil)
	svc.dialer = func(ctx context.Context, settings config.UsenetSettings) (statClient, error) {
		switch settings.Host {
		case "primary.example":
			return &stubClient{results: map[string]bool{segmentID: false}}, nil
		case "backup.example":
			return &stubClient{results: map[string]bool{segmentID: true}}, nil
		default:
			return nil, fmt.Errorf("unexpected host %s", settings.Host)
		}
	}

	missing, found, err := svc.checkSegmentsWithDialer(ctx, []string{segmentID}, providers)
	if err != nil {
		t.Fatalf("checkSegmentsWithDialer returned error: %v", err)
	}
	if _, ok := found[segmentID]; !ok {
		t.Fatalf("found = %v, want the backup's article", found)
	}
	if len(missing) != 0 {
		t.Fatalf("expected no missing segments, got %v", missing)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newStaticHTTPClient(t *testing.T, statusCode int, body []byte, headers http.Header) *http.Client {
	t.Helper()
	baseHeaders := cloneHeader(headers)

	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(bytes.NewReader(body)),
				Header:     cloneHeader(baseHeaders),
				Request:    req,
			}, nil
		}),
	}
}

func cloneHeader(h http.Header) http.Header {
	if len(h) == 0 {
		return make(http.Header)
	}
	out := make(http.Header, len(h))
	for k, v := range h {
		cp := make([]string, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}
