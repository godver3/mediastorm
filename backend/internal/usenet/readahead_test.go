package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"testing"
	"time"

	"novastream/internal/usenetpool"
)

const aheadArticle = 1 << 20

// aheadPool serves articles of 1 MB made from their number, and can hold or
// break them.
type aheadPool struct {
	usenetpool.Pool
	mu     sync.Mutex
	calls  map[string]int
	ended  int                      // fetches cancelled
	hold   map[string]chan struct{} // answered once closed
	breaks map[string]int           // fetches that stop halfway
	fails  map[string]int           // fetches that fail at once
}

func (p *aheadPool) GetMetricsSnapshot() usenetpool.PoolMetricsSnapshot {
	return usenetpool.PoolMetricsSnapshot{}
}

func (p *aheadPool) Body(ctx context.Context, id string, w io.Writer, _ []string) (int64, error) {
	p.mu.Lock()
	p.calls[id]++
	hold := p.hold[id]
	broken, failing := p.breaks[id] > 0, p.fails[id] > 0
	if broken {
		p.breaks[id]--
	}
	if failing {
		p.fails[id]--
	}
	p.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			p.mu.Lock()
			p.ended++
			p.mu.Unlock()
			return 0, ctx.Err()
		}
	}
	data := aheadData(id)
	switch {
	case failing:
		return 0, errors.New("connection lost")
	case broken:
		n, _ := w.Write(data[:len(data)/2])
		return int64(n), errors.New("connection lost")
	}
	var n int
	for len(data) > 0 {
		m, err := w.Write(data[:min(len(data), 100_000)])
		n, data = n+m, data[m:]
		if err != nil {
			return int64(n), err
		}
	}
	return int64(n), nil
}

func (p *aheadPool) called(i int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[fmt.Sprint(i)]
}

func aheadData(id string) []byte {
	var i int64
	_, _ = fmt.Sscan(id, &i)
	b := make([]byte, aheadArticle)
	rand.New(rand.NewSource(i)).Read(b)
	return b
}

func newAheadPool() *aheadPool {
	return &aheadPool{calls: map[string]int{}, hold: map[string]chan struct{}{}, breaks: map[string]int{}, fails: map[string]int{}}
}

func aheadFile(p *aheadPool, name string, articles int) ReadAheadFile {
	ml := &mockLoader{}
	for i := range articles {
		ml.segments = append(ml.segments, Segment{Id: fmt.Sprint(i), Size: aheadArticle})
		ml.groups = append(ml.groups, nil)
	}
	return ReadAheadFile{Key: name, Segments: ml, Workers: 15, Pool: func() (usenetpool.Pool, error) { return p, nil }}
}

// readMB reads whole articles first to last and checks them.
func readMB(t *testing.T, r io.Reader, first, last int) {
	t.Helper()
	buf := make([]byte, aheadArticle)
	for i := first; i <= last; i++ {
		if _, err := io.ReadFull(r, buf); err != nil {
			t.Fatalf("article %d: %v", i, err)
		}
		if !bytes.Equal(buf, aheadData(fmt.Sprint(i))) {
			t.Fatalf("article %d has the wrong bytes", i)
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}

func TestNextRequestFindsWhatTheLastOneLeft(t *testing.T) {
	p := newAheadPool()
	c := NewReadAhead(DefaultReadAheadLimits)
	f := aheadFile(p, "film", 400)
	// Requests of 32 MB of which half is read, the next from where that
	// stopped, a bit before it, or a bit after it.
	at := 0
	for _, next := range []int{16, 6, 24, 16, 16} {
		r := c.Open(context.Background(), f, int64(at)<<20, int64(at+32)<<20-1)
		readMB(t, r, at, at+15)
		r.Close()
		at += next
	}
	for i := range at {
		if n := p.called(i); n > 1 {
			t.Fatalf("article %d fetched %d times", i, n)
		}
	}
}

func TestReadAheadGoesOnPastTheEndOfARequest(t *testing.T) {
	p := newAheadPool()
	c := NewReadAhead(DefaultReadAheadLimits)
	f := aheadFile(p, "film", 400)
	r := c.Open(context.Background(), f, 0, 32<<20-1)
	readMB(t, r, 0, 31)
	if n, err := r.Read(make([]byte, 10)); n != 0 || err != io.EOF {
		t.Fatalf("after the range: %d, %v", n, err)
	}
	r.Close()
	eventually(t, "64 MB ahead", func() bool { return p.called(95) == 1 })
	time.Sleep(50 * time.Millisecond)
	if p.called(97) != 0 {
		t.Fatal("fetched more than 64 MB ahead")
	}
}

// One request for the whole file, as most players send: no pause at a block's
// end, nothing twice, and never more than the window in memory.
func TestLongReadStaysWithinItsWindow(t *testing.T) {
	p := newAheadPool()
	c := NewReadAhead(DefaultReadAheadLimits)
	r := c.Open(context.Background(), aheadFile(p, "film", 300), 0, 300<<20-1)
	defer r.Close()
	for i := range 300 {
		readMB(t, r, i, i)
		if held := c.Held(); held > 82<<20 {
			t.Fatalf("%d MB held at %d MB", held>>20, i)
		}
	}
	for i := range 300 {
		if n := p.called(i); n != 1 {
			t.Fatalf("article %d fetched %d times", i, n)
		}
	}
}

func TestStreamsShareTheTotal(t *testing.T) {
	p := newAheadPool()
	limits := ReadAheadLimits{PerStream: 64 << 20, Total: 100 << 20}
	c := NewReadAhead(limits)
	var readers []io.ReadCloser
	for i := range 5 {
		readers = append(readers, c.Open(context.Background(), aheadFile(p, fmt.Sprint("film", i), 300), 0, 300<<20-1))
	}
	for i := range 60 {
		for _, r := range readers {
			readMB(t, r, i, i)
		}
		if held := c.Held(); i > 0 && held > limits.Total+10<<20 {
			t.Fatalf("%d MB held at %d MB", held>>20, i)
		}
	}
	for _, r := range readers {
		r.Close()
	}
	if held := c.Held(); held > limits.Total {
		t.Fatalf("%d MB held after closing", held>>20)
	}
}

func TestALookAtTheHeaderFetchesLittle(t *testing.T) {
	p := newAheadPool()
	c := NewReadAhead(DefaultReadAheadLimits)
	r := c.Open(context.Background(), aheadFile(p, "film", 400), 0, 400<<20-1)
	readMB(t, r, 0, 0)
	time.Sleep(50 * time.Millisecond)
	r.Close()
	time.Sleep(50 * time.Millisecond)
	if held := c.Held(); held > 18<<20 {
		t.Fatalf("%d MB held", held>>20)
	}
}

func TestNothingIsKeptOnceNobodyComesBack(t *testing.T) {
	p := newAheadPool()
	c := NewReadAhead(DefaultReadAheadLimits)
	r := c.Open(context.Background(), aheadFile(p, "film", 400), 0, 400<<20-1)
	readMB(t, r, 0, 9)
	r.Close()
	f := c.files["film"]
	c.expire(f)
	if c.Held() == 0 {
		t.Fatal("dropped at once")
	}
	c.mu.Lock()
	for _, cur := range f.cursors {
		cur.idleSince = time.Now().Add(-keepIdle)
	}
	c.mu.Unlock()
	c.expire(f)
	if c.Held() != 0 || len(c.files) != 0 {
		t.Fatalf("%d bytes and %d files left", c.Held(), len(c.files))
	}
}

func TestSeekAwayEndsFetchesNobodyNeeds(t *testing.T) {
	p := newAheadPool()
	for i := 5; i < 40; i++ {
		p.hold[fmt.Sprint(i)] = make(chan struct{})
	}
	c := NewReadAhead(DefaultReadAheadLimits)
	f := aheadFile(p, "film", 400)
	r := c.Open(context.Background(), f, 0, 400<<20-1)
	readMB(t, r, 0, 4)
	r.Close()
	// The place left is kept for a while; two more push it out.
	for _, at := range []int{100, 200, 300} {
		r = c.Open(context.Background(), f, int64(at)<<20, 400<<20-1)
		readMB(t, r, at, at)
		r.Close()
	}
	eventually(t, "held fetches cancelled", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.ended > 0
	})
}

func TestBrokenArticleIsCarriedOn(t *testing.T) {
	p := newAheadPool()
	p.breaks["3"], p.fails["5"] = 1, 1
	c := NewReadAhead(DefaultReadAheadLimits)
	r := c.Open(context.Background(), aheadFile(p, "film", 10), 0, 10<<20-1)
	defer r.Close()
	readMB(t, r, 0, 9)
	if p.called(3) != 2 || p.called(5) != 2 {
		t.Fatalf("asked %d and %d times", p.called(3), p.called(5))
	}
}

// All tries failed while it was fetched ahead; it is asked for again when the
// player gets there, and the failure is reported only if that fails too.
func TestArticleThatFailedAheadIsAskedForAgain(t *testing.T) {
	for _, tt := range []struct {
		name  string
		fails int
		ok    bool
	}{{"back by then", segmentFetchAttempts, true}, {"still failing", 2 * segmentFetchAttempts, false}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := newAheadPool()
			p.fails["5"] = tt.fails
			c := NewReadAhead(DefaultReadAheadLimits)
			r := c.Open(context.Background(), aheadFile(p, "film", 10), 0, 10<<20-1)
			defer r.Close()
			readMB(t, r, 0, 4)
			eventually(t, "the article failed ahead", func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				a := c.files["film"].articles[5]
				return a != nil && a.finished()
			})
			if tt.ok {
				readMB(t, r, 5, 9)
			} else if n, err := io.ReadFull(r, make([]byte, 10)); n != 0 || err == nil {
				t.Fatalf("read %d bytes, %v", n, err)
			}
		})
	}
}

func TestWaitingReadEndsWithItsRequest(t *testing.T) {
	p := newAheadPool()
	p.hold["1"] = make(chan struct{})
	c := NewReadAhead(DefaultReadAheadLimits)
	f := aheadFile(p, "film", 10)
	for _, end := range []struct {
		name string
		by   func(cancel func(), r io.Closer)
		want error
	}{
		{"cancelled", func(cancel func(), _ io.Closer) { cancel() }, context.Canceled},
		{"closed", func(_ func(), r io.Closer) { r.Close() }, io.ErrClosedPipe},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		r := c.Open(ctx, f, 0, 10<<20-1)
		readMB(t, r, 0, 0)
		time.AfterFunc(50*time.Millisecond, func() { end.by(cancel, r) })
		if _, err := r.Read(make([]byte, 10)); !errors.Is(err, end.want) {
			t.Fatalf("%s: %v", end.name, err)
		}
		r.Close()
		cancel()
	}
	close(p.hold["1"])
	r := c.Open(context.Background(), f, 1<<20, 10<<20-1)
	defer r.Close()
	readMB(t, r, 1, 9)
	if p.called(1) != 1 {
		t.Fatalf("asked %d times", p.called(1))
	}
}

func TestBackupIsDueSoonerWhenAPlayerWaits(t *testing.T) {
	a := &article{span: span{size: 10}}
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	if a.backupDue(ago(backupAfter * 2)) {
		t.Fatal("due for an article nobody waits for")
	}
	if !a.backupDue(ago(aheadBackupAfter)) {
		t.Fatal("never due ahead of the player")
	}
	a.waiters, a.waitedAt = 1, ago(backupAfter)
	if !a.backupDue(ago(backupAfter*2)) || a.backupDue(ago(backupAfter/2)) {
		t.Fatal("a waiting player: due only after backupAfter")
	}
}

func TestParallelReadersGetTheRightBytes(t *testing.T) {
	const articles = 60
	p := newAheadPool()
	c := NewReadAhead(ReadAheadLimits{PerStream: 20 << 20, Total: 30 << 20})
	want := make([][]byte, articles)
	for i := range want {
		want[i] = aheadData(fmt.Sprint(i))
	}
	file := bytes.Join(want, nil)
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(g)))
			for range 12 {
				start := rnd.Int63n(int64(len(file)))
				end := min(start+rnd.Int63n(12<<20), int64(len(file))-1)
				r := c.Open(context.Background(), aheadFile(p, fmt.Sprint("film", g%2), articles), start, end)
				n := rnd.Int63n(end-start+1) + 1
				got := make([]byte, n)
				_, err := io.ReadFull(r, got)
				if err != nil || !bytes.Equal(got, file[start:start+n]) {
					t.Errorf("%d bytes at %d: wrong, %v", n, start, err)
				}
				r.Close()
			}
		}()
	}
	wg.Wait()
	if c.cursors != 0 {
		t.Fatalf("%d readers left", c.cursors)
	}
}

func TestAReaderThatIsBehindGetsMoreFetches(t *testing.T) {
	for _, tt := range []struct {
		name           string
		conns, readers int
		want           int // fetches of the first reader's file
	}{
		{"plenty of connections", 290, 1, 30},
		{"few connections", 20, 1, 15},
		{"some connections", 32, 1, 24},
		{"shared", 80, 3, 20},
		{"unknown", 0, 1, 15},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newAheadPool()
			for i := 20; i < 200; i++ {
				p.hold[fmt.Sprint(i)] = make(chan struct{})
			}
			c := NewReadAhead(ReadAheadLimits{PerStream: 64 << 20, Total: 1 << 30})
			for i := 1; i < tt.readers; i++ {
				defer c.Open(context.Background(), aheadFile(newAheadPool(), fmt.Sprint("other", i), 100), 0, 100<<20-1).Close()
			}
			f := aheadFile(p, "film", 200)
			f.Conns = tt.conns
			r := c.Open(context.Background(), f, 0, 200<<20-1)
			defer r.Close()
			readMB(t, r, 0, 19)
			fetching := func() (n int) {
				c.mu.Lock()
				defer c.mu.Unlock()
				for _, a := range c.files["film"].articles {
					if !a.finished() {
						n++
					}
				}
				return n
			}
			eventually(t, fmt.Sprintf("%d fetches", tt.want), func() bool { return fetching() == tt.want })
			time.Sleep(20 * time.Millisecond)
			if n := fetching(); n != tt.want {
				t.Fatalf("%d fetches, want %d", n, tt.want)
			}
		})
	}
}

func TestAReaderThatIsAheadGetsItsNormalShare(t *testing.T) {
	p := newAheadPool()
	c := NewReadAhead(DefaultReadAheadLimits)
	f := aheadFile(p, "film", 400)
	f.Conns = 290
	r := c.Open(context.Background(), f, 0, 400<<20-1)
	defer r.Close()
	readMB(t, r, 0, 39)
	eventually(t, "a full window", func() bool { return p.called(100) == 1 })
	c.mu.Lock()
	defer c.mu.Unlock()
	file := c.files["film"]
	if lead := file.lead(40 << 20); lead < 32<<20 {
		t.Fatalf("%d MB ahead", lead>>20)
	}
	if n := c.fetchesFor(file, file.lead(40<<20) < 32<<20); n != 15 {
		t.Fatalf("%d fetches", n)
	}
}
