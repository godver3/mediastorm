package importer

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/javi11/nzbparser"
	"novastream/internal/usenetpool"
)

// fakePoolReader wraps an ArticleBodyReader so we can inject the pathological
// behaviors surfaced by upstream nntppool's BodyReader race.
type fakePoolReader struct {
	panicOnHeaders bool
	panicOnRead    bool
	panicOnClose   bool
}

func (f *fakePoolReader) Read(p []byte) (int, error) {
	if f.panicOnRead {
		panic("nil internal reader")
	}
	return 0, io.EOF
}
func (f *fakePoolReader) Close() error {
	if f.panicOnClose {
		panic("nil internal reader")
	}
	return nil
}
func (f *fakePoolReader) GetYencHeaders() (usenetpool.YencHeaders, error) {
	if f.panicOnHeaders {
		// Mimic nntppool v1.5.5 returning a wrapper whose inner reader is a
		// typed nil: calling a method on it dereferences a nil pointer (addr
		// 0x20) and would crash the whole process without containment.
		var r *fakePoolReader
		return r.GetYencHeaders()
	}
	return usenetpool.YencHeaders{}, errors.New("unexpected headers")
}

type fakeUsenetPool struct {
	reader      usenetpool.ArticleBodyReader
	returnNilOk bool
	bodyCalls   atomic.Int32
}

func (f *fakeUsenetPool) BodyReader(_ context.Context, _ string, _ []string) (usenetpool.ArticleBodyReader, error) {
	f.bodyCalls.Add(1)
	if f.returnNilOk {
		return nil, nil // mimic the upstream race returning a nil reader with no error
	}
	return f.reader, nil
}

func (f *fakeUsenetPool) Body(context.Context, string, io.Writer, []string) (int64, error) {
	return 0, errors.New("not implemented")
}
func (f *fakeUsenetPool) GetMetricsSnapshot() usenetpool.PoolMetricsSnapshot {
	return usenetpool.PoolMetricsSnapshot{}
}
func (f *fakeUsenetPool) Quit() {}

type fakePoolManager struct{ pool *fakeUsenetPool }

func (m *fakePoolManager) GetPool() (usenetpool.Pool, error) { return m.pool, nil }
func (m *fakePoolManager) SetProviders([]usenetpool.ProviderConfig) error {
	return nil
}
func (m *fakePoolManager) ClearPool() error          { return nil }
func (m *fakePoolManager) HasPool() bool             { return m.pool != nil }
func (m *fakePoolManager) AvailableConnections() int { return 0 }

func TestFetchYencHeadersNilReaderNoPanic(t *testing.T) {
	pool := &fakeUsenetPool{returnNilOk: true}
	p := NewParser(&fakePoolManager{pool: pool})

	_, err := p.fetchYencHeaders(context.Background(), nzbparser.NzbSegment{ID: "seg1", Bytes: 100}, []string{"alt.binaries.test"})

	if err == nil {
		t.Fatal("expected an error when the pool returns a nil body reader")
	}
	if IsNonRetryable(err) {
		t.Fatalf("nil-reader race must stay retryable so the retry loop can recover, got non-retryable: %v", err)
	}
	if pool.bodyCalls.Load() != 3 {
		t.Fatalf("expected the retry loop to attempt 3 times, got %d", pool.bodyCalls.Load())
	}
}

func TestFetchYencHeadersPanickingReaderNoCrash(t *testing.T) {
	pool := &fakeUsenetPool{reader: &fakePoolReader{panicOnHeaders: true}}
	p := NewParser(&fakePoolManager{pool: pool})

	// Historical behavior: the nil deref in nntppool's GetYencHeaders panicked
	// out of the server (SIGSEGV). It must now surface as a retryable error.
	_, err := p.fetchYencHeaders(context.Background(), nzbparser.NzbSegment{ID: "seg1", Bytes: 100}, nil)

	if err == nil {
		t.Fatal("expected an error from the panicking reader")
	}
	if IsNonRetryable(err) {
		t.Fatalf("pool-reader panic must stay retryable, got non-retryable: %v", err)
	}
	if pool.bodyCalls.Load() != 3 {
		t.Fatalf("expected the retry loop to attempt 3 times, got %d", pool.bodyCalls.Load())
	}
}

func TestFetchActualFileSizeNilReaderNoPanic(t *testing.T) {
	pool := &fakeUsenetPool{returnNilOk: true}
	p := NewParser(&fakePoolManager{pool: pool})

	file := nzbparser.NzbFile{
		Segments: []nzbparser.NzbSegment{{ID: "seg1", Bytes: 100}},
	}
	_, err := p.fetchActualFileSizeFromYencHeader(file)
	if err == nil {
		t.Fatal("expected an error when the pool returns a nil body reader")
	}
}

func TestFetchActualFileSizePanickingReaderNoCrash(t *testing.T) {
	pool := &fakeUsenetPool{reader: &fakePoolReader{panicOnHeaders: true}}
	p := NewParser(&fakePoolManager{pool: pool})

	file := nzbparser.NzbFile{
		Segments: []nzbparser.NzbSegment{{ID: "seg1", Bytes: 100}},
	}
	_, err := p.fetchActualFileSizeFromYencHeader(file)
	if err == nil {
		t.Fatal("expected an error from the panicking reader")
	}
}

func TestGuardedNNTPBodyReaderContainsReadAndClosePanics(t *testing.T) {
	reader := guardNNTPBodyReader(&fakePoolReader{panicOnRead: true, panicOnClose: true})

	if _, err := reader.Read(make([]byte, 64)); err == nil {
		t.Fatal("expected the guarded reader to convert a Read panic into an error")
	}
	if err := reader.Close(); err == nil {
		t.Fatal("expected the guarded reader to convert a Close panic into an error")
	}
}

func TestStreamParsePAR2PanickingPoolReaderNoCrash(t *testing.T) {
	d := NewDeobfuscator(nil)
	reader := guardNNTPBodyReader(&fakePoolReader{panicOnRead: true})

	if got := d.streamParsePAR2(reader, "obfuscated.bin"); got != "" {
		t.Fatalf("streamParsePAR2() = %q, want empty fallback", got)
	}
}
