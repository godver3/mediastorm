package usenet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"novastream/internal/usenetpool"
)

const (
	// backupAfter is how long a player waits for an article of which nothing
	// has arrived before it is requested a second time.
	backupAfter = 700 * time.Millisecond
	// aheadBackupAfter is the same for an article nobody waits for yet.
	aheadBackupAfter = 2500 * time.Millisecond
	// bodyStallTimeout ends a fetch that stopped halfway through an article a
	// player waits for. The next one carries on from there.
	bodyStallTimeout = 3 * time.Second
)

// article is one article of a played file. Readers get its bytes as they come.
type article struct {
	span
	cancel context.CancelFunc

	mu       sync.Mutex
	data     []byte // the article up to size, unusable bytes included
	done     bool
	dropped  bool // no longer held; its buffer serves another article
	err      error
	changed  chan struct{} // closed when data arrives or the fetch ends; nil: nobody waits
	waiters  int
	waitedAt time.Time // since when somebody has been waiting
	dataAt   time.Time // when data last arrived
}

func (a *article) finished() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.done
}

// read copies bytes from off on, off counting from the article's first usable
// byte. It waits until there are some and returns io.EOF after the last.
func (a *article) read(ctx context.Context, closed <-chan struct{}, p []byte, off int64) (int, error) {
	for {
		a.mu.Lock()
		if a.dropped {
			a.mu.Unlock()
			return 0, errArticleDropped
		}
		if at := a.skip + off; at < int64(len(a.data)) {
			n := copy(p, a.data[at:])
			a.mu.Unlock()
			return n, nil
		}
		if a.done {
			err := a.err
			a.mu.Unlock()
			if err == nil {
				err = io.EOF
			}
			return 0, err
		}
		if a.changed == nil {
			a.changed = make(chan struct{})
		}
		changed := a.changed
		if a.waiters++; a.waiters == 1 {
			a.waitedAt = time.Now()
		}
		a.mu.Unlock()

		var err error
		select {
		case <-changed:
		case <-ctx.Done():
			err = ctx.Err()
		case <-closed:
			err = io.ErrClosedPipe
		}
		a.mu.Lock()
		a.waiters--
		a.mu.Unlock()
		if err != nil {
			return 0, err
		}
	}
}

func (a *article) wake() {
	if a.changed != nil {
		close(a.changed)
		a.changed = nil
	}
}

// append takes data from a fetch.
func (a *article) append(b []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dropped {
		return // the fetch was cancelled and is about to end
	}
	if a.data == nil {
		a.data = newArticleBuffer(a.size)
	}
	if room := a.size - int64(len(a.data)); int64(len(b)) > room {
		b = b[:room]
	}
	a.data = append(a.data, b...)
	a.dataAt = time.Now()
	a.wake()
}

// release cancels the fetch and gives the buffer back.
func (a *article) release() {
	a.cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.data != nil {
		buf := a.data[:0]
		articleBuffers.Put(&buf)
	}
	a.data, a.dropped = nil, true
	a.wake()
}

// articleBuffers holds the buffers of dropped articles. Playback needs a new one
// of the same size every fraction of a second; left to the garbage collector they
// double the memory a stream takes.
var articleBuffers sync.Pool

func newArticleBuffer(size int64) []byte {
	if buf, ok := articleBuffers.Get().(*[]byte); ok && int64(cap(*buf)) >= size {
		return *buf
	}
	return make([]byte, 0, size)
}

func (a *article) finish(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done, a.err = true, err
	a.wake()
}

func (a *article) got() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return int64(len(a.data))
}

// waiting returns for how long a reader has been waiting for bytes, 0 if none is.
func (a *article) waiting() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiters == 0 {
		return 0
	}
	return time.Since(a.waitedAt)
}

// backupDue says whether to ask for the article a second time.
func (a *article) backupDue(sent time.Time) bool {
	return a.waiting() >= backupAfter && time.Since(sent) >= backupAfter || time.Since(sent) >= aheadBackupAfter
}

func (a *article) stalled(since time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiters == 0 || len(a.data) == 0 {
		return false
	}
	for _, t := range []time.Time{a.waitedAt, a.dataAt} {
		if t.After(since) {
			since = t
		}
	}
	return time.Since(since) >= bodyStallTimeout
}

// resumeWriter passes on what comes after the first skip bytes.
type resumeWriter struct {
	a    *article
	skip int64
}

func (w *resumeWriter) Write(b []byte) (int, error) {
	n := len(b)
	known := min(w.skip, int64(n))
	w.skip -= known
	if b = b[known:]; len(b) > 0 {
		w.a.append(b)
	}
	return n, nil
}

var (
	errBodyStalled    = errors.New("the article stopped arriving")
	errArticleDropped = errors.New("the article is no longer held")
)

// run fetches the article, in up to segmentFetchAttempts tries. A later try
// carries on where the last one broke off.
func (a *article) run(ctx context.Context, log *slog.Logger, pool func() (usenetpool.Pool, error)) {
	for attempt := 1; ; attempt++ {
		err := a.try(ctx, log, pool)
		if err == nil || ctx.Err() != nil ||
			attempt == segmentFetchAttempts ||
			// Every provider has answered; asking again gives the same.
			errors.Is(err, usenetpool.ErrArticleEmpty) && !errors.Is(err, usenetpool.ErrProviderUnavailable) {
			if err != nil && ctx.Err() == nil {
				log.Warn("usenet.segment.fetch_error", "segment_id", a.id, "attempts", attempt, "bytes_fetched", a.got(), "error", err)
			}
			a.finish(err)
			return
		}
		delay := time.Duration(attempt*attempt) * 250 * time.Millisecond
		log.Warn("usenet.segment.fetch_retry", "segment_id", a.id, "attempt", attempt, "delay", delay.String(),
			"bytes_fetched", a.got(), "waited", a.waiting().Round(time.Millisecond).String(), "error", err)
		select {
		case <-ctx.Done():
			a.finish(ctx.Err())
			return
		case <-time.After(delay):
		}
	}
}

func (a *article) try(ctx context.Context, log *slog.Logger, pool func() (usenetpool.Pool, error)) error {
	cp, err := pool()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	start := time.Now()
	go func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if a.stalled(start) {
					cancel(errBodyStalled)
					return
				}
			}
		}
	}()

	w := &resumeWriter{a: a, skip: a.got()}
	if bf, ok := cp.(usenetpool.BackupFetcher); ok {
		var res usenetpool.BodyResult
		playerWaiting := false // when the backup was sent
		res, err = bf.BodyWithBackup(ctx, a.id, w, func(sent time.Time) bool {
			playerWaiting = a.waiting() > 0
			return a.backupDue(sent)
		})
		if res.Asked {
			log.Info("usenet.segment.backup_request", "segment_id", a.id, "backup_won", res.BackupWon,
				"player_waiting", playerWaiting, "took", time.Since(start).Round(time.Millisecond).String(), "error", err)
		}
	} else {
		_, err = cp.Body(ctx, a.id, w, a.groups)
	}
	if err != nil && context.Cause(ctx) == errBodyStalled {
		return errBodyStalled
	}
	return err
}
