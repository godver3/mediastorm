package usenet

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"novastream/internal/usenetpool"
)

// What the pool reports when the connection to the only provider drops.
var errTestDropped = fmt.Errorf("usenetpool: no provider available for x: %w", io.EOF)

// droppedFile is a file of the gap test's size in which the bytes tell their place.
var droppedFile = func() []byte {
	file := make([]byte, gapTestFileSize)
	for i := range file {
		file[i] = byte(i ^ i>>8 ^ i>>16)
	}
	return file
}()

// droppingPool serves droppedFile in the gap test's articles. Each fetch of an
// article takes the next entry of drops: the connection is lost after that many
// bytes. With always, the last entry stays.
type droppingPool struct {
	articlePool
	always bool
	mu     sync.Mutex
	drops  map[string][]int
	// then answers the fetches after the drops.
	then map[string]error
	// err is what a drop is reported as; nil for errTestDropped.
	err error
}

func (p *droppingPool) Body(_ context.Context, id string, w io.Writer, _ []string) (int64, error) {
	p.mu.Lock()
	drops := p.drops[id]
	if len(drops) > 0 && (!p.always || len(drops) > 1) {
		p.drops[id] = drops[1:]
	}
	p.mu.Unlock()
	var at int
	if _, err := fmt.Sscanf(id, "a%d", &at); err != nil {
		return 0, err
	}
	article := droppedFile[at*gapTestSize:][:gapTestSize]
	if len(drops) > 0 {
		dropped := cmp.Or(p.err, errTestDropped)
		if drops[0] == 0 {
			return 0, dropped
		}
		n, err := w.Write(article[:drops[0]])
		if err == nil {
			err = dropped
		}
		return int64(n), err
	}
	if err := p.then[id]; err != nil {
		return 0, err
	}
	n, err := w.Write(article)
	return int64(n), err
}

// readers are the two ways to read a file: the importer's, and playback's.
var readers = map[string]func(context.Context, *testing.T, usenetpool.Pool, int64, int64) io.ReadCloser{
	"import": func(ctx context.Context, t *testing.T, p usenetpool.Pool, start, end int64) io.ReadCloser {
		r, err := NewUsenetReaderWithActivity(ctx, p, gapTestRange(start, end), 4, "test")
		if err != nil {
			t.Fatal(err)
		}
		return r
	},
	"playback": func(ctx context.Context, _ *testing.T, p usenetpool.Pool, start, end int64) io.ReadCloser {
		return NewReadAhead(DefaultReadAheadLimits).Open(ctx, ReadAheadFile{
			Key: "test", Segments: gapTestLoader(), Workers: 4, Label: "test", Gaps: NewGapFiller(gapTestFileSize, testGapLimits, nil),
			Pool: func() (usenetpool.Pool, error) { return p, nil },
		}, start, end)
	},
}

func readDropping(t *testing.T, reader string, p *droppingPool, start int64) ([]byte, error) {
	t.Helper()
	r := readers[reader](context.Background(), t, p, start, gapTestFileSize-1)
	defer r.Close()
	return io.ReadAll(r)
}

// A connection that keeps dropping ends the read with an error at the byte it got
// to. Nobody up the chain may take that error for the end of the file, or for an
// article that is missing.
func TestReadEndsWithAnErrorWhenTheConnectionKeepsDropping(t *testing.T) {
	for reader := range readers {
		for _, after := range []int{0, 200_000} {
			t.Run(fmt.Sprintf("%s, after %d bytes", reader, after), func(t *testing.T) {
				t.Parallel()
				p := &droppingPool{always: true, drops: map[string][]int{"a05": {after}}}
				got, err := readDropping(t, reader, p, 0)
				var missing *ArticleNotFoundError
				if err == nil || errors.Is(err, io.EOF) || errors.As(err, &missing) {
					t.Errorf("error = %v, want a lost connection", err)
				}
				if want := droppedFile[:5*gapTestSize+after]; !bytes.Equal(got, want) {
					t.Errorf("read %d bytes, want the %d before the drop", len(got), len(want))
				}
			})
		}
	}
}

// An article that breaks off is fetched again and read on from the same byte.
func TestReadGoesOnAfterADroppedConnection(t *testing.T) {
	for _, tt := range []struct {
		name  string
		start int64
		drops []int
		err   error
	}{
		{"mid-article", 0, []int{200_000}, nil},
		{"twice", 0, []int{200_000, 300_000}, nil},
		{"twice, earlier the second time", 0, []int{200_000, 100_000}, nil},
		{"all attempts before the first byte", 0, []int{0, 0, 0}, nil},
		{"before the first byte, then mid-article", 0, []int{0, 200_000}, nil},
		{"range from inside the article", 5*gapTestSize + 1000, []int{200_000}, nil},
		{"before the range starts", 5*gapTestSize + 300_000, []int{200_000}, nil},
		{"twice, range from inside the article", 5*gapTestSize + 1000, []int{200_000, 300_000}, nil},
		{"before the range starts, then behind", 5*gapTestSize + 300_000, []int{200_000, 400_000}, nil},
		{"provider refuses connections", 0, []int{0, 0, 0}, errors.New("dial tcp: connection refused")},
		{"provider times out", 0, []int{200_000}, errors.New("read tcp: i/o timeout")},
	} {
		for reader := range readers {
			t.Run(reader+", "+tt.name, func(t *testing.T) {
				t.Parallel()
				p := &droppingPool{drops: map[string][]int{"a05": tt.drops}, err: tt.err}
				got, err := readDropping(t, reader, p, tt.start)
				if err != nil {
					t.Errorf("error = %v", err)
				}
				if want := droppedFile[tt.start:]; !bytes.Equal(got, want) {
					t.Errorf("read %d bytes, want %d", len(got), len(want))
				}
			})
		}
	}
}

// silentPool sends a part of the articles in silent, the first time, and then
// nothing more until it is told to stop.
type silentPool struct {
	droppingPool
	silent map[string]int
}

func (p *silentPool) Body(ctx context.Context, id string, w io.Writer, groups []string) (int64, error) {
	p.mu.Lock()
	after := p.silent[id]
	delete(p.silent, id)
	p.mu.Unlock()
	if after == 0 {
		return p.droppingPool.Body(ctx, id, w, groups)
	}
	var at int
	if _, err := fmt.Sscanf(id, "a%d", &at); err != nil {
		return 0, err
	}
	n, err := w.Write(droppedFile[at*gapTestSize:][:after])
	if err == nil {
		<-ctx.Done()
		err = ctx.Err()
	}
	return int64(n), err
}

// A provider that goes silent within an article is as good as one that hangs up,
// also when all it sent lies before the range.
func TestReadGoesOnAfterASilentProvider(t *testing.T) {
	for reader, open := range readers {
		for _, start := range []int64{0, 5*gapTestSize + 300_000} {
			t.Run(fmt.Sprintf("%s from %d", reader, start), func(t *testing.T) {
				t.Parallel()
				r := open(context.Background(), t, &silentPool{silent: map[string]int{"a05": 200_000}}, start, gapTestFileSize-1)
				defer r.Close()
				got, err := io.ReadAll(r)
				if err != nil || !bytes.Equal(got, droppedFile[start:]) {
					t.Errorf("read %d bytes, %v; want all %d", len(got), err, gapTestFileSize-start)
				}
			})
		}
	}
}

// Closing a reader ends the fetch it had started again.
func TestCloseEndsFetchingAgain(t *testing.T) {
	p := &stuckPool{droppingPool: droppingPool{drops: map[string][]int{"a00": {200_000}}}, stuck: make(chan struct{})}
	r := readers["import"](context.Background(), t, p, 0, gapTestSize-1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, r)
	}()
	<-p.stuck
	_ = r.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read still waits")
	}
}

// lateMiss is a miss while the provider whose connection dropped cannot be asked.
type lateMiss struct{ error }

func (lateMiss) Is(target error) bool { return target == usenetpool.ErrProviderUnavailable }
func (e lateMiss) Unwrap() error      { return e.error }

// The rest of an article is not missing because the provider that delivered its
// start is down and the other ones do not have it. When all of them answer that
// they do not have it, it is.
func TestABrokenOffArticleIsNotAMissingOne(t *testing.T) {
	for _, tt := range []struct {
		name    string
		start   int64
		drops   []int
		then    error
		missing bool
	}{
		{"its provider is down", 0, []int{200_000}, lateMiss{usenetpool.ErrArticleNotFoundInProviders}, false},
		{"its provider is down, nothing read yet", 5*gapTestSize + 300_000, []int{200_000}, lateMiss{usenetpool.ErrArticleNotFoundInProviders}, false},
		{"no provider has it", 0, []int{200_000}, usenetpool.ErrArticleNotFoundInProviders, true},
	} {
		for reader := range readers {
			t.Run(reader+", "+tt.name, func(t *testing.T) {
				t.Parallel()
				p := &droppingPool{drops: map[string][]int{"a05": tt.drops}, then: map[string]error{"a05": tt.then}}
				got, err := readDropping(t, reader, p, tt.start)
				var missing *ArticleNotFoundError
				// Playback moves to another release then as well (noProviderHas).
				want := tt.missing || reader == "playback"
				if err == nil || errors.As(err, &missing) != want {
					t.Errorf("error = %v, want a missing article = %v", err, want)
				}
				if want := droppedFile[min(tt.start, 5*gapTestSize+200_000) : 5*gapTestSize+200_000]; !bytes.Equal(got, want) {
					t.Errorf("read %d bytes, want the %d before the drop", len(got), len(want))
				}
			})
		}
	}
}

// stuckPool drops the first article, and never answers when asked for it again.
type stuckPool struct {
	droppingPool
	stuck chan struct{}
}

func (p *stuckPool) Body(ctx context.Context, id string, w io.Writer, groups []string) (int64, error) {
	if id == gapTestID(0) && p.callCount(id) > 0 {
		close(p.stuck)
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if id == gapTestID(0) {
		p.articlePool.mu.Lock()
		p.calls = map[string]int{id: 1}
		p.articlePool.mu.Unlock()
	}
	return p.droppingPool.Body(ctx, id, w, groups)
}

// A client that goes away ends a read that waits for an article being fetched again.
func TestCancelEndsAReadThatFetchesAgain(t *testing.T) {
	for reader, open := range readers {
		t.Run(reader, func(t *testing.T) {
			p := &stuckPool{droppingPool: droppingPool{drops: map[string][]int{"a00": {200_000}}}, stuck: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := open(ctx, t, p, 0, gapTestSize-1)
			defer r.Close()
			done := make(chan error, 1)
			go func() {
				_, err := io.Copy(io.Discard, r)
				done <- err
			}()
			<-p.stuck
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("error = %v, want context.Canceled", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the read still waits")
			}
		})
	}
}
