package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"novastream/internal/usenetpool"
)

// The test file has 16 articles of 500 KB, a00 to a15. The head and tail limits
// leave a03 to a10 to be filled.
const (
	gapTestSize     = 500_000
	gapTestArticles = 16
	gapTestFileSize = gapTestArticles * gapTestSize
)

var testGapLimits = GapLimits{InARow: 2, PerSpan: 5, PerFile: 40}

var errTestEmpty = fmt.Errorf("%w: %w", usenetpool.ErrArticleNotFoundInProviders, usenetpool.ErrArticleEmpty)

// articlePool serves the test file's articles and fails those in errs.
type articlePool struct {
	usenetpool.Pool
	errs  map[string]error
	mu    sync.Mutex
	calls map[string]int
}

func (p *articlePool) Body(_ context.Context, id string, w io.Writer, _ []string) (int64, error) {
	p.mu.Lock()
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	p.calls[id]++
	p.mu.Unlock()
	if err := p.errs[id]; err != nil {
		return 0, err
	}
	n, err := w.Write(articleData(id))
	return int64(n), err
}

func (p *articlePool) GetMetricsSnapshot() usenetpool.PoolMetricsSnapshot {
	return usenetpool.PoolMetricsSnapshot{}
}

func (p *articlePool) callCount(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[id]
}

func gapTestID(i int) string { return fmt.Sprintf("a%02d", i) }

func articleData(id string) []byte {
	return bytes.Repeat([]byte{'A' + id[1]*10 + id[2]}, gapTestSize)
}

// openPlayback opens a range as playback does, with nothing held from before.
func openPlayback(p usenetpool.Pool, ml SegmentLoader, start, end int64, gaps *GapFiller) io.ReadCloser {
	return NewReadAhead(DefaultReadAheadLimits).Open(context.Background(), ReadAheadFile{
		Key: "test", Segments: ml, Workers: 4, Label: "test", Gaps: gaps,
		Pool: func() (usenetpool.Pool, error) { return p, nil },
	}, start, end)
}

func gapTestRange(start, end int64) segmentRange {
	return GetSegmentsInRange(start, end, gapTestLoader())
}

func gapTestLoader() *mockLoader {
	ml := &mockLoader{}
	for i := range gapTestArticles {
		ml.segments = append(ml.segments, Segment{Id: gapTestID(i), Size: gapTestSize})
		ml.groups = append(ml.groups, nil)
	}
	return ml
}

func gapTestFile(holes ...int) []byte {
	var file []byte
	for i := range gapTestArticles {
		file = append(file, articleData(gapTestID(i))...)
	}
	for _, h := range holes {
		copy(file[h*gapTestSize:], bytes.Repeat([]byte{gapFillByte}, gapTestSize))
	}
	return file
}

func readRange(t *testing.T, p *articlePool, start, end int64, gaps *GapFiller) ([]byte, error) {
	t.Helper()
	r := openPlayback(p, gapTestLoader(), start, end, gaps)
	defer r.Close()
	return io.ReadAll(r)
}

// Everything after an empty article keeps its place in the file.
func TestPlaybackReaderFillsEmptyArticles(t *testing.T) {
	const s = gapTestSize
	p := &articlePool{errs: map[string]error{"a03": errTestEmpty, "a05": errTestEmpty}}
	want := gapTestFile(3, 5)
	gaps := NewGapFiller(gapTestFileSize, testGapLimits, nil)
	for _, r := range [][2]int64{{0, gapTestFileSize - 1}, {2*s + 5, 3*s + 7}, {3*s + 9, 5*s + 1}, {6*s - 1, 6*s + 1}} {
		got, err := readRange(t, p, r[0], r[1], gaps)
		if err != nil || !bytes.Equal(got, want[r[0]:r[1]+1]) {
			t.Fatalf("range %v: %d bytes, %v; want %d with the gaps filled", r, len(got), err, r[1]-r[0]+1)
		}
	}
	if n := p.callCount("a05"); n != 4 { // each read looks past its end
		t.Fatalf("empty article asked for %d times in 4 reads, want no retries", n)
	}
	if gap := gaps.gaps["a03"]; gap != (fileGap{3 * s, 4 * s}) {
		t.Fatalf("gap recorded as %+v, want the whole article", gap)
	}
}

// With a provider that could not be asked, the article may still be had.
func TestEmptyArticleIsRetriedWhileAProviderIsUnavailable(t *testing.T) {
	p := &articlePool{errs: map[string]error{"a03": fmt.Errorf("%w: %w", errTestEmpty, usenetpool.ErrProviderUnavailable)}}
	got, err := readRange(t, p, 3*gapTestSize, 4*gapTestSize-1, NewGapFiller(gapTestFileSize, testGapLimits, nil))
	if err != nil || len(got) != gapTestSize {
		t.Fatalf("read %d bytes, %v; want the gap filled in the end", len(got), err)
	}
	if n := p.callCount("a03"); n != segmentFetchAttempts {
		t.Fatalf("asked %d times, want %d", n, segmentFetchAttempts)
	}
}

func TestEmptyArticleEndsTheReadWithoutAGapFiller(t *testing.T) {
	p := &articlePool{errs: map[string]error{"a03": errTestEmpty}}
	r, err := NewUsenetReaderWithActivity(context.Background(), p, gapTestRange(0, gapTestFileSize-1), 4, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	var missing *ArticleNotFoundError
	if !errors.As(err, &missing) || missing.BytesRead != 3*gapTestSize || !bytes.Equal(got, gapTestFile()[:3*gapTestSize]) {
		t.Fatalf("read %d bytes, %v; want three articles and then not found", len(got), err)
	}
}

func TestPlaybackReaderStopsWhereFillingEnds(t *testing.T) {
	for _, tt := range []struct {
		name  string
		empty []int
		want  int // articles delivered
	}{
		{"first article", []int{0}, 0},
		{"head", []int{2}, 2},
		{"tail", []int{11}, 11},
		{"three in a row", []int{4, 5, 6}, 6},
		{"sixth in the span", []int{3, 5, 6, 8, 9, 11}, 11},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &articlePool{errs: map[string]error{}}
			for _, i := range tt.empty {
				p.errs[gapTestID(i)] = errTestEmpty
			}
			got, err := readRange(t, p, 0, gapTestFileSize-1, NewGapFiller(gapTestFileSize, testGapLimits, nil))
			var missing *ArticleNotFoundError
			if !errors.As(err, &missing) || len(got) != tt.want*gapTestSize {
				t.Fatalf("read %d bytes, %v; want %d articles and then not found", len(got), err, tt.want)
			}
		})
	}
}

func TestGapFillerLimits(t *testing.T) {
	const mb = 1 << 20
	// gaps of 1 MB by where they start, in MB
	for _, tt := range []struct {
		name    string
		filled  []int64
		refused int64
	}{
		{"sixth within 100 MB", []int64{10, 20, 30, 40, 50}, 109},
		{"sixth before the others", []int64{110, 120, 130, 140, 150}, 60},
		{"sixth between the others", []int64{10, 20, 90, 100, 105}, 50},
		{"third in a row", []int64{10, 11}, 12},
		{"third in a row, backwards", []int64{11, 12}, 10},
		{"between two", []int64{10, 12}, 11},
		{"head", nil, 0},
		{"tail", nil, 998},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGapFiller(1000*mb, testGapLimits, nil)
			allow := func(at int64) bool { return g.allow(fmt.Sprint(at), at*mb, (at+1)*mb, errTestEmpty) }
			for _, at := range tt.filled {
				if !allow(at) {
					t.Fatalf("gap at %d MB refused", at)
				}
			}
			if allow(tt.refused) {
				t.Fatalf("gap at %d MB allowed", tt.refused)
			}
			for _, at := range tt.filled {
				if !allow(at) {
					t.Fatalf("gap at %d MB refused on the second read", at)
				}
			}
			if !allow(500) {
				t.Fatal("gap far from the others refused")
			}
		})
	}

	if (*GapFiller)(nil).allow("id", 500*mb, 501*mb, errTestEmpty) {
		t.Fatal("nil GapFiller filled a gap")
	}
}

func TestGapFillerRemembersGaps(t *testing.T) {
	const mb = 1 << 20
	g := NewGapFiller(100_000*mb, testGapLimits, nil)
	if !g.allow("a", 100*mb, 101*mb, errTestEmpty) {
		t.Fatal("gap refused")
	}
	// Seeking back while a provider is down.
	if !g.allow("a", 100*mb, 101*mb, fmt.Errorf("%w: %w", usenetpool.ErrArticleNotFoundInProviders, usenetpool.ErrProviderUnavailable)) {
		t.Fatal("filled gap refused later")
	}
	// The same article again at the start of the next RAR volume.
	if !g.allow("a", 101*mb-9, 102*mb-9, errTestEmpty) || !g.allow("b", 102*mb-9, 103*mb, errTestEmpty) {
		t.Fatal("second part of the gap or its neighbour refused")
	}
	if g.allow("c", 103*mb, 104*mb, errTestEmpty) {
		t.Fatal("third article in a row filled")
	}
	filled := 2
	for at := int64(1000); g.allow(fmt.Sprint(at), at*mb, (at+1)*mb, errTestEmpty); at += 1000 {
		filled++
	}
	if filled != testGapLimits.PerFile {
		t.Fatalf("filled %d gaps in one file, want %d", filled, testGapLimits.PerFile)
	}
}

// In a file unpacked from RAR volumes the first article of each volume starts
// with bytes that are not part of the file.
func TestPlaybackReaderFillsAtAVolumeEdge(t *testing.T) {
	const s, header = gapTestSize, 120
	ml := &mockLoader{}
	for i := range gapTestArticles {
		seg := Segment{Id: gapTestID(i), Size: s}
		if i%4 == 0 {
			seg.Start = header
		}
		ml.segments = append(ml.segments, seg)
		ml.groups = append(ml.groups, nil)
	}
	const size = gapTestFileSize - 4*header
	p := &articlePool{errs: map[string]error{"a07": errTestEmpty, "a08": errTestEmpty}}
	gaps := NewGapFiller(size, testGapLimits, nil)
	r := openPlayback(p, ml, 0, size-1, gaps)
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil || len(got) != size {
		t.Fatalf("read %d bytes, %v; want %d", len(got), err, size)
	}
	hole := bytes.Repeat([]byte{gapFillByte}, 2*s-header)
	if at := 7*s - 2*header; !bytes.Equal(got[at:at+len(hole)], hole) || got[at-1] == gapFillByte || got[at+len(hole)] == gapFillByte {
		t.Fatal("the filler is not exactly where the two articles belong")
	}
	if gaps.allow("a09", 9*s-3*header, 10*s-3*header, errTestEmpty) {
		t.Fatal("third article in a row filled across a volume edge")
	}
}

func TestGapFillerCauses(t *testing.T) {
	const mb = 1 << 20
	missing, unavailable := usenetpool.ErrArticleNotFoundInProviders, usenetpool.ErrProviderUnavailable
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"empty", errTestEmpty, true},
		{"missing", missing, true},
		{"missing, a provider is down", fmt.Errorf("%w: %w", missing, unavailable), false},
		{"empty, a provider is down", fmt.Errorf("%w: %w", errTestEmpty, unavailable), true},
		{"timeout", context.DeadlineExceeded, false},
	} {
		calls := 0
		g := NewGapFiller(1000*mb, testGapLimits, func() { calls++ })
		for i := range int64(2) {
			if got := g.allow(fmt.Sprint(i), (500+i)*mb, (501+i)*mb, tt.err); got != tt.want {
				t.Errorf("%s: filled = %v, want %v", tt.name, got, tt.want)
			}
		}
		if (calls == 1) != tt.want || calls > 1 {
			t.Errorf("%s: told %d times", tt.name, calls)
		}
		g.notified = time.Now().Add(-gapNoticeInterval)
		g.allow("0", 500*mb, 501*mb, tt.err)
		if (calls == 2) != tt.want {
			t.Errorf("%s: told %d times after the interval", tt.name, calls)
		}
	}
}

func TestGapLimitsCanChange(t *testing.T) {
	const mb = 1 << 20
	g := NewGapFiller(1000*mb, GapLimits{InARow: 1, PerSpan: 1, PerFile: 1}, nil)
	allow := func(at int64) bool { return g.allow(fmt.Sprint(at), at*mb, (at+1)*mb, errTestEmpty) }
	if !allow(100) || allow(101) || allow(500) {
		t.Fatal("a limit of one gap did not hold")
	}
	g.SetLimits(GapLimits{InARow: 3, PerSpan: 3, PerFile: 3})
	if !allow(101) || !allow(102) || allow(103) || allow(500) {
		t.Fatal("the new limits do not hold")
	}
}
