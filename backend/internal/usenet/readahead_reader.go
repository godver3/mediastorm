package usenet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"novastream/internal/usenetpool"
)

// aheadReader reads a range of a file out of a ReadAhead.
type aheadReader struct {
	ctx    context.Context
	cache  *ReadAhead
	file   *playedFile
	cursor *cursor
	gaps   *GapFiller

	pos, end  int64 // the next byte and the last one, in the file
	index     int   // the article that holds pos
	cur       *article
	read      int64    // bytes delivered
	fromCur   bool     // some of them from the article at pos
	filling   bool     // the rest of the article at pos is filler
	refetched *article // the article fetched anew after cur failed

	activityID int64
	closeOnce  sync.Once
	closed     chan struct{}
}

func newAheadReader(ctx context.Context, c *ReadAhead, file *playedFile, cur *cursor, f ReadAheadFile, start, end int64) *aheadReader {
	r := &aheadReader{
		ctx: ctx, cache: c, file: file, cursor: cur, gaps: f.Gaps,
		pos: start, end: end, index: file.indexAt(start),
		activityID: atomic.AddInt64(&readerIDCounter, 1),
		closed:     make(chan struct{}),
	}
	atomic.AddInt64(&activeReaders, 1)
	registerActivity(ActivityUsage{
		ID: r.activityID, Label: f.Label, StartedAt: time.Now().UTC(),
		Segments:       max(file.indexAt(end)-r.index+1, 0),
		EstimatedBytes: min(max(end-start+1, 0), c.limits.PerStream),
		MaxWorkers:     f.Workers,
	})
	return r
}

func (r *aheadReader) Close() error {
	r.closeOnce.Do(func() {
		close(r.closed)
		atomic.AddInt64(&activeReaders, -1)
		unregisterActivity(r.activityID)
		r.cache.leave(r.file, r.cursor)
	})
	return nil
}

// Read fills p unless the range ends or fails before that.
func (r *aheadReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		select {
		case <-r.closed:
			return n, io.ErrClosedPipe
		default:
		}
		if r.pos > r.end || r.index >= len(r.file.spans) {
			if n > 0 {
				return n, nil
			}
			return 0, io.EOF
		}
		nn, err := r.readArticle(p[n:])
		n += nn
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// readArticle reads from the article at pos. 0, nil: go on with the next one.
func (r *aheadReader) readArticle(p []byte) (int, error) {
	s := r.file.spans[r.index]
	if left := r.end - r.pos + 1; int64(len(p)) > left {
		p = p[:left]
	}
	if r.cur == nil {
		r.cur = r.cache.article(r.file, r.index, nil)
	}
	n, err := r.cur.read(r.ctx, r.closed, p, r.pos-s.start)
	switch {
	case err == nil:
	case err == io.EOF:
		// The article is shorter than the file's index says. The error of a lost
		// connection may wrap io.EOF: that is not the end of the article.
		slog.Warn("usenet segment incomplete", "segment_id", s.id, "missing", s.end()-r.pos)
		r.next(s.end())
		return 0, nil
	case r.ctx.Err() != nil || errors.Is(err, io.ErrClosedPipe):
		return 0, err
	case r.fill(s, err):
		n = min(len(p), int(s.end()-r.pos))
		_, _ = fillReader{}.Read(p[:n])
	case r.refetched != r.cur && !goneEverywhere(err):
		// Fetched ahead at a bad moment, maybe a while ago: once more, now
		// that it is needed.
		r.cur = r.cache.article(r.file, r.index, r.cur)
		r.refetched = r.cur
		return 0, nil
	default:
		if errors.Is(err, usenetpool.ErrArticleNotFoundInProviders) {
			slog.Warn("usenet segment missing from providers", "segment_id", s.id, "total_bytes", r.read, "error", err)
			err = &ArticleNotFoundError{UnderlyingErr: err, BytesRead: r.read}
		} else if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = brokenOffError(err)
		}
		return 0, err
	}
	r.read += int64(n)
	r.fromCur = true
	read, index := r.read, r.index
	updateActivity(r.activityID, func(u *ActivityUsage) { u.BytesRead, u.CurrentSegment = read, index+1 })
	if at := r.pos + int64(n); at < s.end() {
		r.pos = at
	} else {
		r.next(at)
	}
	return n, nil
}

func (r *aheadReader) next(pos int64) {
	r.pos, r.cur, r.fromCur, r.filling = pos, nil, false, false
	r.index++
	r.cache.advance(r.file, r.cursor, pos)
}

// fill reports whether filler takes the place of article s, whose fetch failed.
func (r *aheadReader) fill(s span, err error) bool {
	if r.filling {
		return true
	}
	// Nothing goes behind data, not even when the article was fetched anew since.
	if r.fromCur || r.cur.got() > 0 || !r.gaps.allow(s.id, s.start, s.end(), err) {
		return false
	}
	r.filling = true
	slog.Warn("usenet segment has no data, filling the gap", "segment_id", s.id, "offset", s.start, "bytes", s.end()-r.pos, "error", err)
	return true
}

// goneEverywhere reports an article that every provider said it does not have.
func goneEverywhere(err error) bool {
	return errors.Is(err, usenetpool.ErrArticleNotFoundInProviders) && !errors.Is(err, usenetpool.ErrProviderUnavailable)
}
