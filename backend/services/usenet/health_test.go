package usenet

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/textproto"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/usenetpool"
	"novastream/models"
)

// probePool is a pool fake that answers health probes from a table.
type probePool struct {
	mu      sync.Mutex
	results map[string]usenetpool.ProbeResult
	errs    map[string]error
	delay   time.Duration
	calls   []string
	active  atomic.Int32
	peak    atomic.Int32
}

func (p *probePool) Probe(ctx context.Context, id string) (usenetpool.ProbeResult, error) {
	n := p.active.Add(1)
	defer p.active.Add(-1)
	for {
		m := p.peak.Load()
		if n <= m || p.peak.CompareAndSwap(m, n) {
			break
		}
	}
	p.mu.Lock()
	p.calls = append(p.calls, id)
	res, ok := p.results[id]
	err := p.errs[id]
	p.mu.Unlock()
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return usenetpool.ProbeResult{}, ctx.Err()
		}
	}
	if err != nil {
		return usenetpool.ProbeResult{}, err
	}
	if !ok {
		return usenetpool.ProbeResult{}, fmt.Errorf("%w: %s", usenetpool.ErrArticleNotFoundInProviders, id)
	}
	return res, nil
}

func (p *probePool) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *probePool) Body(context.Context, string, io.Writer, []string) (int64, error) {
	return 0, errors.New("not used")
}
func (p *probePool) BodyReader(context.Context, string, []string) (usenetpool.ArticleBodyReader, error) {
	return nil, errors.New("not used")
}
func (p *probePool) GetMetricsSnapshot() usenetpool.PoolMetricsSnapshot {
	return usenetpool.PoolMetricsSnapshot{}
}
func (p *probePool) Quit() {}

const testPartSize = 1000

// testRelease is an NZB of one file with n segments, and a probePool that
// holds every article with consistent yEnc headers.
func testRelease(n int) ([]byte, *probePool) { return testReleaseNamed("seg", n) }

func testReleaseNamed(prefix string, n int) ([]byte, *probePool) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;movie.mkv&quot; yEnc"><segments>`)
	pool := &probePool{results: map[string]usenetpool.ProbeResult{}, errs: map[string]error{}}
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("%s%05d@test", prefix, i)
		fmt.Fprintf(&b, `<segment bytes="%d" number="%d">%s</segment>`, testPartSize, i, id)
		pool.results[id] = usenetpool.ProbeResult{
			HasHeaders: true,
			Decoded:    testPartSize,
			Headers: usenetpool.YencHeaders{
				FileName: "movie.mkv", FileSize: int64(n * testPartSize),
				PartNumber: int64(i), TotalParts: int64(n),
				Offset: int64((i - 1) * testPartSize), PartSize: testPartSize,
			},
		}
	}
	b.WriteString(`</segments></file></nzb>`)
	return []byte(b.String()), pool
}

func healthService(t *testing.T, pool *probePool) *Service {
	t.Helper()
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{{Name: "p", Host: "news.example", Port: 563, Connections: 20, Enabled: true}}
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatal(err)
	}
	svc := NewService(mgr, &stubPoolManager{pool: pool})
	svc.dialer = func(context.Context, config.UsenetSettings) (statClient, error) {
		t.Error("dialer used although the pool serves all providers")
		return nil, errors.New("no dialer")
	}
	return svc
}

func check(t *testing.T, svc *Service, nzb []byte) (*models.NZBHealthCheck, error) {
	t.Helper()
	return svc.CheckHealthWithNZB(context.Background(), models.NZBResult{Title: "Movie"}, nzb, "movie.nzb")
}

func TestPlanHealthSamples(t *testing.T) {
	for _, total := range []int{1, 5, 20, 2800, 11000, 60000} {
		nzb, _ := testRelease(total)
		meta, err := extractNZBMetadata(nzb)
		if err != nil {
			t.Fatal(err)
		}
		plan := planHealthSamples(meta, nzb)
		mid := min(maxMidFileProbes, minMidFileProbes+total/articlesPerExtraProbe)
		want := min(total, mid+2)
		if len(plan) != want {
			t.Fatalf("%d articles: %d samples, want %d", total, len(plan), want)
		}
		seen := map[string]bool{}
		for _, s := range plan {
			if seen[s.ID] {
				t.Fatalf("%d articles: %s sampled twice", total, s.ID)
			}
			seen[s.ID] = true
			if s.number != s.seg+1 || !s.numberingTrusted || s.fileSegments != total {
				t.Fatalf("%d articles: sample %+v", total, s)
			}
		}
		if plan[0].seg != 0 || plan[len(plan)-1].seg != total-1 {
			t.Fatalf("%d articles: first/last not sampled: %+v", total, plan)
		}
		if total > mid+2 {
			// One mid-file sample in each of mid equal bands of the interior.
			interior := total - 2
			for k := 0; k < mid; k++ {
				lo, hi := 1+k*interior/mid, 1+(k+1)*interior/mid
				if s := plan[k+1].seg; s < lo || s >= hi {
					t.Fatalf("%d articles: band %d [%d,%d) has sample %d: %+v", total, k, lo, hi, s, plan)
				}
			}
		}
		again := planHealthSamples(meta, nzb)
		for i := range plan {
			if plan[i].ID != again[i].ID {
				t.Fatalf("%d articles: plan not stable", total)
			}
		}
	}
}

func TestPlanHealthSamplesPayloadOnly(t *testing.T) {
	nzb := []byte(`<?xml version="1.0"?><nzb>
<file subject="&quot;x.par2&quot; yEnc"><segments><segment number="1">par@t</segment></segments></file>
<file subject="&quot;x.nfo&quot; yEnc"><segments><segment number="1">nfo@t</segment></segments></file>
<file subject="&quot;x-sample.mkv&quot; yEnc"><segments><segment number="1">sample@t</segment></segments></file>
<file subject="&quot;x.7z.001&quot; yEnc"><segments><segment number="1">a1@t</segment><segment number="2">a2@t</segment><segment number="3">a3@t</segment></segments></file>
<file subject="&quot;x.7z.002&quot; yEnc"><segments><segment number="2">b2@t</segment><segment number="1">b1@t</segment></segments></file>
</nzb>`)
	meta, err := extractNZBMetadata(nzb)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range planHealthSamples(meta, nzb) {
		ids = append(ids, s.ID)
	}
	if got := strings.Join(ids, ","); got != "a1@t,a2@t,a3@t,b1@t,b2@t" {
		t.Fatalf("sampled %s, want the 7z volumes only, in segment order", got)
	}
}

func TestHealthRejectsMidFileTakedown(t *testing.T) {
	nzb, pool := testRelease(400)
	// The ends are there, a block in the middle is gone (a takedown that a
	// STAT check would not see).
	for i := 100; i <= 300; i++ {
		delete(pool.results, fmt.Sprintf("seg%05d@test", i))
	}
	res, err := check(t, healthService(t, pool), nzb)
	if err != nil {
		t.Fatal(err)
	}
	if res.Healthy || res.Status != "missing_segments" || len(res.MissingSegments) == 0 {
		t.Fatalf("result = %+v, want missing_segments", res)
	}
}

func TestHealthStopsAtFirstMiss(t *testing.T) {
	nzb, pool := testRelease(20000)
	pool.delay = 20 * time.Millisecond
	for id := range pool.results {
		if id != "seg00001@test" {
			delete(pool.results, id)
		}
	}
	plan := len(planHealthSamples(mustMeta(t, nzb), nzb))
	if _, err := check(t, healthService(t, pool), nzb); err != nil {
		t.Fatal(err)
	}
	if n := pool.callCount(); n >= plan {
		t.Fatalf("%d of %d probes ran after a miss", n, plan)
	}
	if p := pool.peak.Load(); p > probesPerCheck {
		t.Fatalf("%d probes at once, want at most %d", p, probesPerCheck)
	}
}

func mustMeta(t *testing.T, nzb []byte) nzbMetadata {
	t.Helper()
	m, err := extractNZBMetadata(nzb)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestHealthCorruptArticles(t *testing.T) {
	cases := map[string]func(r *usenetpool.ProbeResult){
		"wrong part":     func(r *usenetpool.ProbeResult) { r.Headers.PartNumber = 7 },
		"truncated body": func(r *usenetpool.ProbeResult) { r.Decoded = testPartSize / 2 },
		"past file end":  func(r *usenetpool.ProbeResult) { r.Headers.Offset = r.Headers.FileSize },
		"other file":     func(r *usenetpool.ProbeResult) { r.Headers.FileName, r.Headers.FileSize = "other.mkv", 1<<30 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			nzb, pool := testRelease(50)
			plan := planHealthSamples(mustMeta(t, nzb), nzb)
			id := plan[len(plan)/2].ID
			r := pool.results[id]
			mutate(&r)
			pool.results[id] = r
			res, err := check(t, healthService(t, pool), nzb)
			if err != nil {
				t.Fatal(err)
			}
			if res.Healthy || res.Status != "corrupt_segments" || len(res.CorruptSegments) != 1 {
				t.Fatalf("result = %+v, want corrupt_segments", res)
			}
		})
	}
}

func TestHealthOddButUsableArticlesStayHealthy(t *testing.T) {
	nzb, pool := testRelease(50)
	for id, r := range pool.results {
		r.Headers.TotalParts = 49 // posters get this wrong
		r.CRCMismatch = id == "seg00025@test"
		pool.results[id] = r
	}
	res, err := check(t, healthService(t, pool), nzb)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Healthy || len(res.Warnings) == 0 {
		t.Fatalf("result = %+v, want healthy with warnings", res)
	}
}

func TestHealthUndecidedIsAnErrorAndNotCached(t *testing.T) {
	nzb, pool := testRelease(50)
	plan := planHealthSamples(mustMeta(t, nzb), nzb)
	pool.errs[plan[2].ID] = errors.New("usenetpool: article x: i/o timeout")
	svc := healthService(t, pool)
	if res, err := check(t, svc, nzb); err == nil {
		t.Fatalf("result = %+v, want an error (undecided)", res)
	}
	pool.mu.Lock()
	delete(pool.errs, plan[2].ID)
	pool.mu.Unlock()
	res, err := check(t, svc, nzb)
	if err != nil || !res.Healthy || res.Cached {
		t.Fatalf("second check = %+v, %v; want a fresh healthy verdict", res, err)
	}
}

func TestHealthDeadlineIsUndecided(t *testing.T) {
	nzb, pool := testRelease(50)
	pool.delay = time.Second
	svc := healthService(t, pool)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if res, err := svc.CheckHealthWithNZB(ctx, models.NZBResult{}, nzb, "m.nzb"); err == nil {
		t.Fatalf("result = %+v, want an error", res)
	}
}

func TestHealthVerdictsAreCached(t *testing.T) {
	nzb, pool := testRelease(50)
	svc := healthService(t, pool)
	now := time.Now()
	svc.cache.now = func() time.Time { return now }
	if _, err := check(t, svc, nzb); err != nil {
		t.Fatal(err)
	}
	calls := pool.callCount()
	res, err := check(t, svc, nzb)
	if err != nil || !res.Cached || !res.Healthy || pool.callCount() != calls {
		t.Fatalf("second check = %+v, %v (calls %d -> %d), want cached", res, err, calls, pool.callCount())
	}
	now = now.Add(healthyVerdictTTL + time.Second)
	if res, _ := check(t, svc, nzb); res.Cached || pool.callCount() == calls {
		t.Fatal("expired verdict reused")
	}
}

// A run that finished between a caller's cache lookup and its do() is not
// started again.
func TestHealthCacheDoUsesVerdictCachedMeanwhile(t *testing.T) {
	c := newHealthCache()
	c.mu.Lock()
	c.putLocked("k", models.NZBHealthCheck{Healthy: true, Status: "healthy"})
	c.mu.Unlock()
	res, err := c.do(context.Background(), "k", time.Second, func(context.Context) (models.NZBHealthCheck, error) {
		t.Error("check ran although a verdict was cached")
		return models.NZBHealthCheck{}, nil
	})
	if err != nil || !res.Healthy {
		t.Fatalf("do = %+v, %v, want the cached verdict", res, err)
	}
}

func TestHealthConcurrentChecksShareOneRun(t *testing.T) {
	nzb, pool := testRelease(50)
	pool.delay = 50 * time.Millisecond
	svc := healthService(t, pool)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := check(t, svc, nzb); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n, plan := pool.callCount(), len(planHealthSamples(mustMeta(t, nzb), nzb)); n != plan {
		t.Fatalf("%d probes for 3 concurrent checks, want %d", n, plan)
	}
}

func TestHealthProfileLimitedToSomeProvidersUsesDialer(t *testing.T) {
	nzb, pool := testRelease(20)
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{
		{Name: "a", Host: "a.example", Connections: 2, Enabled: true},
		{Name: "b", Host: "b.example", Connections: 2, Enabled: true, AllowedProfiles: []string{"other"}},
	}
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatal(err)
	}
	svc := NewService(mgr, &stubPoolManager{pool: pool})
	var dialed atomic.Int32
	svc.dialer = func(_ context.Context, s config.UsenetSettings) (statClient, error) {
		dialed.Add(1)
		if s.Host != "a.example" {
			t.Errorf("dialed %s, which the profile may not use", s.Host)
		}
		return &stubClient{results: map[string]bool{}}, nil
	}
	res, err := svc.CheckHealthWithNZB(context.Background(), models.NZBResult{Attributes: map[string]string{"profileId": "me"}}, nzb, "m.nzb")
	if err != nil || !res.Healthy {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if dialed.Load() == 0 || pool.callCount() != 0 {
		t.Fatalf("dialed %d, pool probes %d: want the dialer only", dialed.Load(), pool.callCount())
	}
}

func TestReadYencBody(t *testing.T) {
	data := []byte("hello yenc world, with = and . characters\x00\r\n")
	enc := yencEncode(data)
	var raw bytes.Buffer
	fmt.Fprintf(&raw, "=ybegin part=2 total=5 line=128 size=5000 name=my file.mkv\r\n")
	fmt.Fprintf(&raw, "=ypart begin=1001 end=%d\r\n", 1000+len(data))
	raw.Write(enc)
	fmt.Fprintf(&raw, "\r\n=yend size=%d part=2 pcrc32=%08x\r\n.\r\n", len(data), crc32.ChecksumIEEE(data))
	encoded := append([]byte(nil), raw.Bytes()...)

	p, err := readYencBody(textproto.NewReader(bufio.NewReader(&raw)).DotReader())
	if err != nil {
		t.Fatal(err)
	}
	want := yencPart{name: "my file.mkv", fileSize: 5000, part: 2, total: 5, offset: 1000, partSize: int64(len(data))}
	if !p.hasHeaders || p.headers != want || p.decoded != int64(len(data)) || p.crcMismatch {
		t.Fatalf("probe = %+v, want %+v and %d bytes", p, want, len(data))
	}

	bad := bytes.Replace(encoded, []byte(fmt.Sprintf("%08x", crc32.ChecksumIEEE(data))), []byte("00000000"), 1)
	p, err = readYencBody(textproto.NewReader(bufio.NewReader(bytes.NewReader(bad))).DotReader())
	if err != nil || !p.crcMismatch {
		t.Fatalf("bad CRC not seen: %+v, %v", p, err)
	}

	p, err = readYencBody(strings.NewReader("just text\n"))
	if err != nil || p.hasHeaders || p.decoded != -1 {
		t.Fatalf("plain body = %+v, %v", p, err)
	}
}

// yencEncode encodes data as one yEnc line, escaping what yEnc requires,
// and dot-stuffs it for NNTP.
func yencEncode(data []byte) []byte {
	var out []byte
	for i, b := range data {
		c := b + 42
		switch {
		case c == 0, c == '\n', c == '\r', c == '=':
			out = append(out, '=', c+64)
		case c == '.' && i == 0:
			out = append(out, '.', '.')
		default:
			out = append(out, c)
		}
	}
	return out
}

func TestHealthCallerLeavingDoesNotFailTheOthers(t *testing.T) {
	nzb, pool := testRelease(50)
	pool.delay = 100 * time.Millisecond
	svc := healthService(t, pool)

	first, cancel := context.WithCancel(context.Background())
	errFirst := make(chan error, 1)
	go func() {
		_, err := svc.CheckHealthWithNZB(first, models.NZBResult{}, nzb, "m.nzb")
		errFirst <- err
	}()
	time.Sleep(20 * time.Millisecond)
	second := make(chan error, 1)
	go func() {
		res, err := check(t, svc, nzb)
		if err == nil && !res.Healthy {
			err = fmt.Errorf("result %+v", res)
		}
		second <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-errFirst; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller = %v, want cancelled", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("second caller = %v, want the shared run's verdict", err)
	}
}

func TestHealthRunStopsWhenEveryCallerLeft(t *testing.T) {
	nzb, pool := testRelease(50)
	pool.delay = time.Second
	svc := healthService(t, pool)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _ = svc.CheckHealthWithNZB(ctx, models.NZBResult{}, nzb, "m.nzb")
	deadline := time.Now().Add(2 * time.Second)
	for pool.active.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if pool.active.Load() > 0 || time.Since(start) > 900*time.Millisecond {
		t.Fatalf("probes still running %s after the only caller left", time.Since(start))
	}
}

func TestProbeWeightCapsConcurrentProbes(t *testing.T) {
	for _, c := range []struct{ conns, want int }{{2, 2}, {8, 2}, {12, 3}, {40, 10}, {100, 16}} {
		w := probeWeight([]config.UsenetSettings{{Connections: c.conns}})
		if got := int(probeSemSize / w); got != c.want {
			t.Errorf("%d connections: %d probes at once, want %d", c.conns, got, c.want)
		}
	}

	// Three checks of different releases on 8 connections share 2 probes.
	svc := healthService(t, &probePool{})
	cfg, _ := svc.cfg.Load()
	cfg.Usenet[0].Connections = 8
	if err := svc.cfg.Save(cfg); err != nil {
		t.Fatal(err)
	}
	shared := &probePool{results: map[string]usenetpool.ProbeResult{}, errs: map[string]error{}, delay: 20 * time.Millisecond}
	svc.poolManager = &stubPoolManager{pool: shared}
	var nzbs [][]byte
	for i := range 3 {
		nzb, p := testReleaseNamed(fmt.Sprintf("r%d-", i), 30)
		for id, r := range p.results {
			shared.results[id] = r
		}
		nzbs = append(nzbs, nzb)
	}
	var wg sync.WaitGroup
	for _, nzb := range nzbs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := check(t, svc, nzb); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if p := shared.peak.Load(); p > 2 {
		t.Fatalf("%d probes at once on 8 connections, want at most 2", p)
	}
}

// v5 reports a one-byte part (begin == end) with part size 0; the last
// part of a file can be that short.
func TestHealthOneByteLastPartIsFine(t *testing.T) {
	nzb, pool := testRelease(50)
	plan := planHealthSamples(mustMeta(t, nzb), nzb)
	last := "seg00050@test"
	if plan[len(plan)-1].ID != last {
		t.Fatalf("last sample %s, want %s", plan[len(plan)-1].ID, last)
	}
	r := pool.results[last]
	r.Headers.FileSize = 49*testPartSize + 1
	r.Headers.PartSize, r.Decoded = 0, 1
	pool.results[last] = r
	for id, r := range pool.results {
		r.Headers.FileSize = 49*testPartSize + 1
		pool.results[id] = r
	}
	res, err := check(t, healthService(t, pool), nzb)
	if err != nil || !res.Healthy {
		t.Fatalf("result = %+v, %v; want healthy", res, err)
	}
}

// Some posters give every article its own obfuscated yEnc name; only a
// different file size says an article belongs to another file.
func TestHealthYencNamesMayDifferPerArticle(t *testing.T) {
	nzb, pool := testRelease(50)
	for id, r := range pool.results {
		r.Headers.FileName = "x" + id
		pool.results[id] = r
	}
	res, err := check(t, healthService(t, pool), nzb)
	if err != nil || !res.Healthy {
		t.Fatalf("result = %+v, %v; want healthy", res, err)
	}

	nzb, pool = testRelease(50)
	plan := planHealthSamples(mustMeta(t, nzb), nzb)
	id := plan[len(plan)/2].ID
	r := pool.results[id]
	r.Headers.FileSize++
	pool.results[id] = r
	svc := healthService(t, pool)
	res, err = check(t, svc, nzb)
	if err != nil || res.Healthy || len(res.CorruptSegments) == 0 {
		t.Fatalf("result = %+v, %v; want corrupt for a different file size", res, err)
	}
}

// dialerService serves health checks through the dialer only, one provider
// with conns connections, each article answered by probes.
func dialerService(t *testing.T, conns int, client func() *stubClient) *Service {
	t.Helper()
	cfg := config.DefaultSettings()
	cfg.Usenet = []config.UsenetSettings{{Name: "a", Host: "a.example", Connections: conns, Enabled: true}}
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(cfg); err != nil {
		t.Fatal(err)
	}
	svc := NewService(mgr, &stubPoolManager{})
	svc.dialer = func(context.Context, config.UsenetSettings) (statClient, error) { return client(), nil }
	return svc
}

// The dialer path judges what it reads like the pool path does.
func TestHealthDialerJudgesArticles(t *testing.T) {
	nzb, pool := testRelease(50)
	probes := map[string]articleProbe{}
	for id, r := range pool.results {
		probes[id] = fromPoolProbe(r)
	}
	plan := planHealthSamples(mustMeta(t, nzb), nzb)
	id := plan[len(plan)/2].ID
	bad := probes[id]
	bad.decoded = 10
	probes[id] = bad
	svc := dialerService(t, 4, func() *stubClient { return &stubClient{probes: probes} })
	res, err := check(t, svc, nzb)
	if err != nil {
		t.Fatal(err)
	}
	if res.Healthy || len(res.CorruptSegments) != 1 || res.CorruptSegments[0] != id {
		t.Fatalf("result = %+v, want %s corrupt", res, id)
	}
}

// Direct connections take probe slots like pool probes and use at most
// probesPerCheck connections per check.
func TestHealthDialerRespectsProbeLimits(t *testing.T) {
	nzb, _ := testRelease(50)
	var active, peak atomic.Int32
	svc := dialerService(t, 20, func() *stubClient {
		return &stubClient{delay: 20 * time.Millisecond, active: &active, peak: &peak}
	})
	res, err := check(t, svc, nzb)
	if err != nil || !res.Healthy {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if got := peak.Load(); got > probesPerCheck {
		t.Fatalf("%d probes at once, want at most %d", got, probesPerCheck)
	}

	// Slots taken by other checks hold this one back.
	svc = dialerService(t, 8, func() *stubClient { return &stubClient{} })
	w := probeWeight([]config.UsenetSettings{{Connections: 8}})
	if !svc.probeSem.TryAcquire(probeSemSize - w) {
		t.Fatal("could not take the slots")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := svc.CheckHealthWithNZB(ctx, models.NZBResult{Title: "Movie"}, nzb, "movie.nzb"); err == nil {
		t.Fatal("check ran without a free probe slot")
	}
}

func TestReadYencBodyEdgeCases(t *testing.T) {
	read := func(body string) articleProbe {
		t.Helper()
		p, err := readYencBody(textproto.NewReader(bufio.NewReader(strings.NewReader(body))).DotReader())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	line := func(data []byte) string { return string(yencEncode(data)) }

	// Several lines, a dot-stuffed line start mid-body, an escape at the end
	// of a line.
	a, b := []byte("first line\x13"), []byte{'.' - 42, 'x', 'y', 0xd3}
	data := append(append([]byte(nil), a...), b...)
	p := read(fmt.Sprintf("=ybegin part=1 total=2 line=128 size=100 name=f\r\n=ypart begin=1 end=%d\r\n%s\r\n%s\r\n=yend size=%d part=1 pcrc32=%08x\r\n.\r\n",
		len(data), line(a), line(b), len(data), crc32.ChecksumIEEE(data)))
	if p.decoded != int64(len(data)) || p.crcMismatch || p.headers.partSize != int64(len(data)) {
		t.Fatalf("multi-line body = %+v, want %d bytes and a good CRC", p, len(data))
	}

	// A single-part article without =ypart is the whole file; crc32 checks it.
	whole := []byte("whole file")
	p = read(fmt.Sprintf("=ybegin line=128 size=%d name=f\r\n%s\r\n=yend size=%d crc32=%08x\r\n.\r\n",
		len(whole), line(whole), len(whole), crc32.ChecksumIEEE(whole)+1))
	if p.headers.partSize != int64(len(whole)) || p.decoded != int64(len(whole)) || !p.crcMismatch {
		t.Fatalf("single part = %+v, want size %d and a CRC mismatch", p, len(whole))
	}

	// yEnc 1.1 multipart (part= without total=): crc32 is the whole file's
	// and says nothing about this part.
	p = read(fmt.Sprintf("=ybegin part=3 line=128 size=5000 name=f\r\n=ypart begin=2001 end=%d\r\n%s\r\n=yend size=%d part=3 crc32=deadbeef\r\n.\r\n",
		2000+len(whole), line(whole), len(whole)))
	if p.crcMismatch {
		t.Fatal("part checked against the whole file's CRC")
	}

	// A one-byte part.
	p = read("=ybegin part=5 total=5 line=128 size=4001 name=f\r\n=ypart begin=4001 end=4001\r\n" + line([]byte("z")) + "\r\n=yend size=1 part=5\r\n.\r\n")
	if p.headers.partSize != 1 || p.decoded != 1 {
		t.Fatalf("one-byte part = %+v", p)
	}

	// An escape split across fragments of an over-long line.
	long := bytes.Repeat([]byte{'a' - 42}, 32<<10-1)
	long = append(long, byte('\r'+256-42)) // encodes as "=M", the "=" ends the first fragment
	p = read(fmt.Sprintf("=ybegin line=128 size=%d name=f\r\n%s\r\n=yend size=%d\r\n.\r\n", len(long), line(long), len(long)))
	if p.decoded != int64(len(long)) {
		t.Fatalf("over-long line decoded to %d bytes, want %d", p.decoded, len(long))
	}
}

// Indexers such as NZBGeek randomize the <head> metadata on every download:
// the same release must keep its sampling plan and cache key.
func TestHealthPlanIgnoresNZBHeadMetadata(t *testing.T) {
	nzb, _ := testRelease(60000)
	withHead := func(title string) []byte {
		return []byte(strings.Replace(string(nzb), "<nzb>", `<nzb><head><meta type="title">`+title+`.mkv</meta></head>`, 1))
	}
	a, b := withHead("79604U33g9U4c79g20c63i1A6J075806"), withHead("66278o24I1o03c1I6c97L3K62z239082")
	ma, mb := mustMeta(t, a), mustMeta(t, b)
	pa, pb := planHealthSamples(ma, a), planHealthSamples(mb, b)
	if len(pa) != len(pb) {
		t.Fatalf("plans differ in size: %d vs %d", len(pa), len(pb))
	}
	for i := range pa {
		if pa[i].ID != pb[i].ID {
			t.Fatalf("sample %d differs: %s vs %s", i, pa[i].ID, pb[i].ID)
		}
	}
	providers := []config.UsenetSettings{{Host: "news.example", Port: 563, Username: "u", Enabled: true}}
	if healthCacheKey(ma, providers, true) != healthCacheKey(mb, providers, true) {
		t.Fatal("cache keys differ for the same articles")
	}
	other, _ := testRelease(59999)
	if healthCacheKey(mustMeta(t, other), providers, true) == healthCacheKey(ma, providers, true) {
		t.Fatal("cache keys equal for different articles")
	}
}
