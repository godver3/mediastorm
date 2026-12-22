package usenetpool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nntp "github.com/javi11/nntppool/v5"
)

// fakeClient stands in for one provider's v5 client.
type fakeClient struct {
	fetch  func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error)
	mu     sync.Mutex
	calls  []string
	closed bool
	stats  nntp.ClientStats
}

func (f *fakeClient) Fetch(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
	f.mu.Lock()
	f.calls = append(f.calls, r.MessageID)
	f.mu.Unlock()
	return f.fetch(ctx, r)
}

func (f *fakeClient) Stats() nntp.ClientStats { return f.stats }

func (f *fakeClient) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeClient) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func deliver(data string) func(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
	return func(_ context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		n, err := r.Writer.Write([]byte(data))
		return &nntp.ArticleBody{BytesDecoded: n}, err
	}
}

func missing(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
	return nil, nntp.ErrArticleNotFound
}

var errBroken = errors.New("connection reset by peer")

func failing(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
	return nil, fmt.Errorf("nntp: all providers exhausted: %w", errBroken)
}

// newTestPool builds a pool over fake clients, one per config, in order.
func newTestPool(t *testing.T, cfgs []ProviderConfig, clients []*fakeClient) *pool {
	t.Helper()
	if len(cfgs) != len(clients) {
		t.Fatal("one client per provider")
	}
	byName := map[string]*fakeClient{}
	for i := range cfgs {
		byName[v5Name(cfgs, i)] = clients[i]
	}
	orig := newClient
	newClient = func(_ context.Context, p nntp.Provider) (fetcher, error) {
		if c, ok := byName[p.Name]; ok {
			return c, nil
		}
		return nil, fmt.Errorf("unexpected provider %q", p.Name)
	}
	t.Cleanup(func() { newClient = orig })
	pl, err := New(Config{Providers: cfgs, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(pl.Quit)
	return pl.(*pool)
}

// v5Name is the name New gives the i-th provider.
func v5Name(cfgs []ProviderConfig, i int) string {
	seen := map[string]int{}
	name := ""
	for j := 0; j <= i; j++ {
		id := cfgs[j].ID()
		name = id
		if n := seen[id]; n > 0 {
			name = fmt.Sprintf("%s#%d", id, n+1)
		}
		seen[id]++
	}
	return name
}

func prov(host string, conns int) ProviderConfig {
	return ProviderConfig{Host: host, Port: 563, MaxConnections: conns}
}

func TestBodyStreamsFromFirstProvider(t *testing.T) {
	a, b := &fakeClient{fetch: deliver("hello")}, &fakeClient{fetch: deliver("other")}
	p := newTestPool(t, []ProviderConfig{prov("a", 2), prov("b", 2)}, []*fakeClient{a, b})

	var buf bytes.Buffer
	n, err := p.Body(context.Background(), "<id@x>", &buf, nil)
	if err != nil || n != 5 || buf.String() != "hello" {
		t.Fatalf("Body = %d, %v, %q", n, err, buf.String())
	}
	if a.calls[0] != "id@x" {
		t.Fatalf("message ID sent as %q, want brackets stripped", a.calls[0])
	}
	if b.callCount() != 0 {
		t.Fatal("second provider asked although the first delivered")
	}
}

func TestBodyMissingEverywhereIsNotFound(t *testing.T) {
	a, b, c := &fakeClient{fetch: missing}, &fakeClient{fetch: missing}, &fakeClient{fetch: missing}
	bk := prov("c", 1)
	bk.IsBackupProvider = true
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1), bk}, []*fakeClient{a, b, c})

	n, err := p.Body(context.Background(), "id", io.Discard, nil)
	if n != 0 || !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Body = %d, %v; want not found in providers", n, err)
	}
	if a.callCount() != 1 || b.callCount() != 1 || c.callCount() != 1 {
		t.Fatalf("calls a=%d b=%d c=%d, want every provider asked once", a.callCount(), b.callCount(), c.callCount())
	}
}

func empty(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
	return &nntp.ArticleBody{}, nil
}

func TestEmptyArticleAsksBackupsAndCountsAsMissing(t *testing.T) {
	a, b := &fakeClient{fetch: empty}, &fakeClient{fetch: deliver("hello")}
	bk := prov("b", 1)
	bk.IsBackupProvider = true
	p := newTestPool(t, []ProviderConfig{prov("a", 1), bk}, []*fakeClient{a, b})

	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "id", &buf, nil); err != nil || buf.String() != "hello" {
		t.Fatalf("Body = %v, %q; want the backup's article", err, buf.String())
	}
	if m := p.GetMetricsSnapshot().ProviderMetrics["a"]; m.ArticlesDownloaded != 0 || m.ArticlesMissing != 1 || m.TotalErrors != 0 {
		t.Fatalf("metrics of the empty answer = %+v, want one miss", m)
	}
}

// Empty on one provider and unknown to the others is still "empty".
func TestEmptyAndMissingIsEmpty(t *testing.T) {
	a, b := &fakeClient{fetch: empty}, &fakeClient{fetch: missing}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})
	if _, err := p.Body(context.Background(), "id", io.Discard, nil); !errors.Is(err, ErrArticleEmpty) || !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Body = %v, want empty and not found", err)
	}
	a.fetch = missing
	if _, err := p.Body(context.Background(), "id", io.Discard, nil); errors.Is(err, ErrArticleEmpty) || !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Body = %v, want not found and not empty", err)
	}
}

// The article of a 0-byte file rightly holds nothing.
func TestZeroByteFileIsNotAnEmptyArticle(t *testing.T) {
	a := &fakeClient{fetch: func(_ context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		r.OnMeta(nntp.YEncMeta{FileName: "empty.sfv"})
		return &nntp.ArticleBody{}, nil
	}}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})
	if n, err := p.Body(context.Background(), "id", io.Discard, nil); n != 0 || err != nil {
		t.Fatalf("Body = %d, %v; want an empty delivery", n, err)
	}
}

func TestBackupOnlyAfterPrimaries(t *testing.T) {
	var order []string
	var mu sync.Mutex
	record := func(name string, f func(context.Context, nntp.Req) (*nntp.ArticleBody, error)) func(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
		return func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			return f(ctx, r)
		}
	}
	bk := prov("backup", 1)
	bk.IsBackupProvider = true
	cfgs := []ProviderConfig{bk, prov("a", 1), prov("b", 1)}
	clients := []*fakeClient{{fetch: record("backup", deliver("x"))}, {fetch: record("a", missing)}, {fetch: record("b", failing)}}
	p := newTestPool(t, cfgs, clients)

	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "id", &buf, nil); err != nil || buf.String() != "x" {
		t.Fatalf("Body = %v, %q", err, buf.String())
	}
	if fmt.Sprint(order) != "[a b backup]" {
		t.Fatalf("order = %v, want primaries in list order, then the backup", order)
	}
}

func TestFailureIsNotReportedAsMissing(t *testing.T) {
	a, b := &fakeClient{fetch: missing}, &fakeClient{fetch: failing}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	_, err := p.Body(context.Background(), "id", io.Discard, nil)
	if err == nil || errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("err = %v; a provider that failed may still have the article", err)
	}
	if !errors.Is(err, errBroken) {
		t.Fatalf("err = %v, want the failure wrapped", err)
	}
}

func TestNoFailoverAfterBytesReachedWriter(t *testing.T) {
	a := &fakeClient{fetch: func(_ context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		_, _ = r.Writer.Write([]byte("par"))
		return nil, errBroken
	}}
	b := &fakeClient{fetch: deliver("whole")}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	var buf bytes.Buffer
	n, err := p.Body(context.Background(), "id", &buf, nil)
	if n != 3 || !errors.Is(err, errBroken) || buf.String() != "par" {
		t.Fatalf("Body = %d, %v, %q; want the partial bytes and the error", n, err, buf.String())
	}
	if b.callCount() != 0 {
		t.Fatal("asked another provider after bytes reached the writer: they would be duplicated")
	}
}

type failAfterWriter struct {
	limit int
	n     int
}

var errReaderGone = errors.New("io: read/write on closed pipe")

func (w *failAfterWriter) Write(b []byte) (int, error) {
	if w.n+len(b) > w.limit {
		k := w.limit - w.n
		w.n = w.limit
		return k, errReaderGone
	}
	w.n += len(b)
	return len(b), nil
}

func TestWriterErrorCancelsAndDoesNotFailOver(t *testing.T) {
	var sawCancel, sawWriteErr bool
	a := &fakeClient{fetch: func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		for range 4 {
			if _, err := r.Writer.Write([]byte("0123456789")); err != nil {
				sawWriteErr = true
			}
		}
		select {
		case <-ctx.Done():
			sawCancel = true
		case <-time.After(time.Second):
		}
		return nil, ctx.Err()
	}}
	b := &fakeClient{fetch: deliver("never")}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	w := &failAfterWriter{limit: 15}
	n, err := p.Body(context.Background(), "id", w, nil)
	if !errors.Is(err, errReaderGone) || n != 15 {
		t.Fatalf("Body = %d, %v; want the writer's error after 15 bytes", n, err)
	}
	if sawWriteErr {
		t.Fatal("v5 saw a write error: it would stop reading mid-article and desync the connection")
	}
	if !sawCancel {
		t.Fatal("the request was not cancelled after the writer failed")
	}
	if b.callCount() != 0 {
		t.Fatal("a writer failure is not the provider's: no failover")
	}
	if got := p.GetMetricsSnapshot().ProviderMetrics["a"].TotalErrors; got != 0 {
		t.Fatalf("provider errors = %d; the caller's writer failing is not the provider's fault", got)
	}
}

func TestCRCMismatchStillDelivers(t *testing.T) {
	a := &fakeClient{fetch: func(_ context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		n, _ := r.Writer.Write([]byte("damaged"))
		return &nntp.ArticleBody{BytesDecoded: n}, nntp.ErrCRCMismatch
	}}
	b := &fakeClient{fetch: deliver("never")}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	var buf bytes.Buffer
	n, err := p.Body(context.Background(), "id", &buf, nil)
	if err != nil || n != 7 || buf.String() != "damaged" {
		t.Fatalf("Body = %d, %v, %q", n, err, buf.String())
	}
	if b.callCount() != 0 {
		t.Fatal("asked another provider after the bytes were streamed")
	}
}

func TestAccountsOnOneHostShareMisses(t *testing.T) {
	u1 := ProviderConfig{Host: "news.example", Username: "one", MaxConnections: 1}
	u2 := ProviderConfig{Host: "NEWS.example", Username: "two", MaxConnections: 1}
	a, b, c := &fakeClient{fetch: missing}, &fakeClient{fetch: deliver("never")}, &fakeClient{fetch: deliver("other")}
	p := newTestPool(t, []ProviderConfig{u1, u2, prov("other", 1)}, []*fakeClient{a, b, c})

	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "id", &buf, nil); err != nil || buf.String() != "other" {
		t.Fatalf("Body = %v, %q", err, buf.String())
	}
	if b.callCount() != 0 {
		t.Fatal("asked a second account on the host that just said it has no such article")
	}
}

func TestSecondAccountOnHostAskedAfterFailure(t *testing.T) {
	u1 := ProviderConfig{Host: "news.example", Username: "one", MaxConnections: 1}
	u2 := ProviderConfig{Host: "news.example", Username: "two", MaxConnections: 1}
	a, b := &fakeClient{fetch: failing}, &fakeClient{fetch: deliver("ok")}
	p := newTestPool(t, []ProviderConfig{u1, u2}, []*fakeClient{a, b})

	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "id", &buf, nil); err != nil || buf.String() != "ok" {
		t.Fatalf("Body = %v, %q; a failed account says nothing about the other's", err, buf.String())
	}
}

// gated delivers once a token arrives on release, after telling started.
func gated(started chan<- string, name string, release <-chan struct{}) func(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
	return func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		started <- name
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		n, err := r.Writer.Write([]byte(name))
		return &nntp.ArticleBody{BytesDecoded: n}, err
	}
}

func TestFillUsesListOrderThenOverflows(t *testing.T) {
	started := make(chan string, 8)
	relA, relB := make(chan struct{}), make(chan struct{})
	a := &fakeClient{fetch: gated(started, "a", relA)}
	b := &fakeClient{fetch: gated(started, "b", relB)}
	p := newTestPool(t, []ProviderConfig{prov("a", 2), prov("b", 2)}, []*fakeClient{a, b})

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = p.Body(context.Background(), "id", io.Discard, nil)
		}()
	}
	got := map[string]int{}
	for range 3 {
		got[<-started]++
	}
	if got["a"] != 2 || got["b"] != 1 {
		t.Fatalf("started = %v, want a filled (2) before b took the overflow", got)
	}
	close(relA)
	close(relB)
	wg.Wait()
}

func TestWaitTakesFirstSlotFreedOnAnyProvider(t *testing.T) {
	started := make(chan string, 8)
	relA, relB := make(chan struct{}, 8), make(chan struct{}, 8)
	a := &fakeClient{fetch: gated(started, "a", relA)}
	b := &fakeClient{fetch: gated(started, "b", relB)}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	results := make(chan string, 3)
	fetch := func() {
		var buf bytes.Buffer
		_, _ = p.Body(context.Background(), "id", &buf, nil)
		results <- buf.String()
	}
	go fetch()
	go fetch()
	<-started
	<-started
	go fetch() // both providers busy: waits

	relB <- struct{}{} // b frees first
	if got := <-results; got != "b" {
		t.Fatalf("first result from %q, want b", got)
	}
	select {
	case who := <-started:
		if who != "b" {
			t.Fatalf("waiting request went to %q, want b (a is still busy)", who)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting request did not take the slot b freed")
	}
	relA <- struct{}{}
	relB <- struct{}{}
	<-results
	<-results
}

func TestNoFreeSlotRespectsContext(t *testing.T) {
	started := make(chan string, 2)
	rel := make(chan struct{})
	a := &fakeClient{fetch: gated(started, "a", rel)}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})

	first := make(chan struct{})
	go func() { _, _ = p.Body(context.Background(), "id", io.Discard, nil); close(first) }()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := p.Body(ctx, "id2", io.Discard, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's deadline", err)
	}
	close(rel)
	<-first
}

func TestQuitUnblocksWaitersAndClosesClients(t *testing.T) {
	started := make(chan string, 2)
	rel := make(chan struct{})
	a := &fakeClient{fetch: gated(started, "a", rel)}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})

	first := make(chan struct{})
	go func() { _, _ = p.Body(context.Background(), "id", io.Discard, nil); close(first) }()
	<-started
	errc := make(chan error, 1)
	go func() {
		_, err := p.Body(context.Background(), "id2", io.Discard, nil)
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond)
	p.Quit()
	select {
	case err := <-errc:
		if !errors.Is(err, errPoolClosed) {
			t.Fatalf("err = %v, want pool closed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting request not released by Quit")
	}
	if !a.closed {
		t.Fatal("client not closed")
	}
	close(rel)
	<-first
	p.Quit() // idempotent
}

func TestBalancedOrder(t *testing.T) {
	cands := []*provider{
		{id: "slow", slots: 10},
		{id: "fast", slots: 10},
		{id: "new", slots: 10},
	}
	p := &pool{providers: cands, changed: make(chan struct{})}
	p.SetLoadMode(LoadModeBalanced)

	// 1 MB in 400 ms vs 100 ms.
	cands[0].speed.recordSpeed(1<<20, 400*time.Millisecond)
	cands[1].speed.recordSpeed(1<<20, 100*time.Millisecond)

	p.mu.Lock()
	order := p.orderLocked(cands, false)
	p.mu.Unlock()
	if order[len(order)-1].id != "slow" {
		t.Fatalf("order = %v, want the slow server last", ids(order))
	}

	// A busy fast server loses to an idle unmeasured one.
	cands[1].inUse = 9
	p.mu.Lock()
	order = p.orderLocked(cands, false)
	p.mu.Unlock()
	if order[0].id != "new" {
		t.Fatalf("order = %v, want the idle server first", ids(order))
	}

	// Fill keeps list order whatever the measurements.
	p.SetLoadMode(LoadModeFill)
	p.mu.Lock()
	order = p.orderLocked(cands, false)
	p.mu.Unlock()
	if fmt.Sprint(ids(order)) != "[slow fast new]" {
		t.Fatalf("fill order = %v", ids(order))
	}
}

func TestBalancedPenalizesMissesAndForgives(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	orig := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = orig })

	a, b := &provider{id: "a", slots: 4}, &provider{id: "b", slots: 4}
	p := &pool{providers: []*provider{a, b}, changed: make(chan struct{})}
	p.SetLoadMode(LoadModeBalanced)
	for range 10 {
		a.speed.recordMiss()
	}
	for range 5 {
		p.mu.Lock()
		order := p.orderLocked(p.providers, false)
		p.mu.Unlock()
		if order[0] != b {
			t.Fatalf("order = %v, want the server that keeps missing last", ids(order))
		}
	}
	// While the misses are fresh, a stays behind even when b is busier.
	b.inUse = 1
	p.mu.Lock()
	first := p.orderLocked(p.providers, false)[0]
	p.mu.Unlock()
	if first != b {
		t.Fatal("fresh misses should outweigh one busy connection")
	}
	// Ten minutes later they are forgotten: the idler server goes first.
	now = now.Add(10 * time.Minute)
	p.mu.Lock()
	first = p.orderLocked(p.providers, false)[0]
	p.mu.Unlock()
	if first != a {
		t.Fatal("old misses still count: a server that missed a while ago would only be asked as a last resort")
	}
}

func TestBackupsKeepListOrderInBalanced(t *testing.T) {
	a, b := &provider{id: "a", slots: 1}, &provider{id: "b", slots: 1}
	p := &pool{providers: []*provider{a, b}, changed: make(chan struct{})}
	p.SetLoadMode(LoadModeBalanced)
	a.speed.recordSpeed(1<<20, time.Second)
	b.speed.recordSpeed(1<<20, time.Millisecond)
	p.mu.Lock()
	order := p.orderLocked(p.providers, true)
	p.mu.Unlock()
	if order[0] != a {
		t.Fatal("backups must keep list order")
	}
}

func TestParseLoadMode(t *testing.T) {
	for in, want := range map[string]LoadMode{"": LoadModeFill, "fill": LoadModeFill, " Balanced ": LoadModeBalanced, "nonsense": LoadModeFill} {
		if got := ParseLoadMode(in); got != want {
			t.Errorf("ParseLoadMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func ids(ps []*provider) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.id
	}
	return out
}

func TestMetricsSnapshot(t *testing.T) {
	big := string(make([]byte, 100<<10))
	calls := 0
	a := &fakeClient{fetch: func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		calls++
		switch calls {
		case 1:
			return deliver(big)(ctx, r)
		case 2:
			return missing(ctx, r)
		default:
			return failing(ctx, r)
		}
	}}
	a.stats = nntp.ClientStats{Providers: []nntp.ProviderStats{{ActiveConnections: 2}}}
	p := newTestPool(t, []ProviderConfig{prov("a", 3)}, []*fakeClient{a})
	ctx := context.Background()
	_, _ = p.Body(ctx, "1", io.Discard, nil)
	_, _ = p.Body(ctx, "2", io.Discard, nil)
	_, _ = p.Body(ctx, "3", io.Discard, nil)

	s := p.GetMetricsSnapshot()
	m := s.ProviderMetrics["a"]
	if m.ArticlesDownloaded != 1 || m.BytesDownloaded != int64(len(big)) || m.ArticlesMissing != 1 || m.TotalErrors != 1 {
		t.Fatalf("metrics = %+v", m)
	}
	if m.MaxConnections != 3 || m.ActiveConnections != 0 || m.OpenConnections != 2 {
		t.Fatalf("connections = %+v", m)
	}
	if m.State != stateDegraded {
		t.Fatalf("state = %q, want degraded after a failure with no success since", m.State)
	}
	if s.BytesDownloaded != m.BytesDownloaded || s.TotalErrors != 1 || s.ArticlesDownloaded != 1 {
		t.Fatalf("totals = %+v", s)
	}
}

func TestProviderIDsStayUnique(t *testing.T) {
	a, b := &fakeClient{fetch: deliver("a")}, &fakeClient{fetch: deliver("b")}
	p := newTestPool(t, []ProviderConfig{prov("same", 1), prov("same", 1)}, []*fakeClient{a, b})
	if len(p.GetMetricsSnapshot().ProviderMetrics) != 2 {
		t.Fatal("two providers with one name collapsed into one metrics entry")
	}
}

func TestNewWithoutProviders(t *testing.T) {
	if _, err := New(Config{}); !errors.Is(err, ErrNoProviders) {
		t.Fatalf("err = %v", err)
	}
}

func TestEmptyMessageID(t *testing.T) {
	a := &fakeClient{fetch: deliver("x")}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})
	if _, err := p.Body(context.Background(), " <> ", io.Discard, nil); !errors.Is(err, nntp.ErrNoMessageID) {
		t.Fatalf("err = %v", err)
	}
	if a.callCount() != 0 {
		t.Fatal("asked a provider for an empty message ID")
	}
}

func TestV5ProviderSettings(t *testing.T) {
	p := v5Provider(ProviderConfig{Host: "news.example", Port: 563, TLS: true, MaxConnections: 1, IdleTimeout: 10 * time.Second, Username: "u", Password: "p"}, "n")
	if p.Host != "news.example:563" || p.Name != "n" || p.Connections != 1 || p.MinConnections != 1 || p.Factory == nil {
		t.Fatalf("provider = %+v", p)
	}
	if p.TLSConfig == nil || p.TLSConfig.ServerName != "news.example" {
		t.Fatal("TLS config missing the server name")
	}
	if p.IdleTimeout != 10*time.Second || p.ReconnectDelay <= 0 || p.Auth.Username != "u" || p.Auth.Password != "p" {
		t.Fatalf("provider = %+v", p)
	}
	if v6 := v5Provider(ProviderConfig{Host: "::1", Port: 119, MaxConnections: 4}, "n"); v6.Host != "[::1]:119" || v6.TLSConfig != nil || v6.MinConnections != warmConnections {
		t.Fatalf("provider = %+v", v6)
	}
}

func TestDeadConnectionIsRetriedOnceOnTheSameProvider(t *testing.T) {
	var calls atomic.Int32
	a := &fakeClient{fetch: func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("nntp: all providers exhausted: a: %w", io.EOF)
		}
		return deliver("ok")(ctx, r)
	}}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})
	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "id", &buf, nil); err != nil || buf.String() != "ok" {
		t.Fatalf("Body = %v, %q; want the retry to deliver", err, buf.String())
	}

	dead := &fakeClient{fetch: func(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
		return nil, fmt.Errorf("nntp: all providers exhausted: d: %w", nntp.ErrConnectionDied)
	}}
	p = newTestPool(t, []ProviderConfig{prov("d", 1)}, []*fakeClient{dead})
	if _, err := p.Body(context.Background(), "id", io.Discard, nil); err == nil {
		t.Fatal("a provider whose connections keep dying reported success")
	}
	if n := dead.callCount(); n != 2 {
		t.Fatalf("asked %d times, want 2 (one retry)", n)
	}
}

// A reader closed while v5's first write is still blocked has delivered no
// bytes, yet v5 goes on draining the body on that connection: the slot must
// stay held instead of being handed out at once.
func TestSlotHeldWhenFirstWriteFails(t *testing.T) {
	a := &fakeClient{fetch: func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		_, _ = r.Writer.Write([]byte("0123456789"))
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})

	if _, err := p.Body(context.Background(), "id", &failAfterWriter{limit: 0}, nil); !errors.Is(err, errReaderGone) {
		t.Fatalf("Body error = %v; want the writer's error", err)
	}
	if got := p.GetMetricsSnapshot().ProviderMetrics["a"].ActiveConnections; got != 1 {
		t.Fatalf("active connections = %d right after the cancel; want the slot held while v5 drains", got)
	}
}
