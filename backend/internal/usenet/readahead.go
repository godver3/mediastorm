package usenet

import (
	"context"
	"io"
	"log/slog"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"novastream/internal/usenetpool"
)

// ReadAhead holds the articles around the places where files are being played.
//
// Players read a file in many requests, some of 30 MB of which they take half.
// The articles therefore belong to the file and not to the request: the next
// request finds what the last one left, and fetching goes on past the end of a
// request, so that an article that is slow to come has seconds to arrive before
// the player needs it.
//
// mu guards everything but the articles' data, which has its own lock. It is
// never held while waiting.
type ReadAhead struct {
	limits ReadAheadLimits

	mu      sync.Mutex
	files   map[string]*playedFile
	held    int64 // bytes of all articles held or being fetched
	cursors int   // open ones, over all files
}

// ReadAheadLimits bounds the memory used.
type ReadAheadLimits struct {
	PerStream int64 // fetched ahead of a reader
	Total     int64 // held for all files; open readers share it evenly
}

// DefaultReadAheadLimits: 64 MB is about 20 s of a 25 Mbit/s film.
var DefaultReadAheadLimits = ReadAheadLimits{PerStream: 64 << 20, Total: 256 << 20}

const (
	// A new place in a file starts with minAhead and earns more by being read,
	// so that a look at a file's header does not fetch 64 MB.
	minAhead = 16 << 20
	// keepBehind stays behind a reader: a player's next request often starts
	// before the point where it dropped the last one.
	keepBehind = 16 << 20
	// keepIdle is how long the articles around a closed reader are kept.
	keepIdle = 30 * time.Second
	// maxIdle is how many places without a reader a file keeps. Two, because
	// players visit the index at the end of a file before they play the start.
	maxIdle = 2
)

// playedFile is a file with the articles held for it.
type playedFile struct {
	key      string
	spans    []span
	pool     func() (usenetpool.Pool, error)
	workers  int
	conns    int
	articles map[int]*article // by index in spans
	cursors  []*cursor
}

// span is one article's part of the file.
type span struct {
	id     string
	groups []string
	start  int64 // in the file
	skip   int64 // unusable bytes at the start of the article
	size   int64 // of the article up to the end of its usable bytes
}

func (s span) length() int64 { return s.size - s.skip }
func (s span) end() int64    { return s.start + s.length() }

// cursor is a place in a file that is being read, or was until idleSince.
type cursor struct {
	pos       int64
	run       int64 // bytes read here, over all requests that carried on from it
	open      bool
	idleSince time.Time
}

// ReadAheadFile is what Open needs to know about a file.
type ReadAheadFile struct {
	Key      string // the same for every request for this file, and only for it
	Segments SegmentLoader
	Pool     func() (usenetpool.Pool, error)
	Workers  int    // fetches at a time per reader
	Conns    int    // connections of all providers, 0 if unknown (see fetchesFor)
	Label    string // for the activity list
	Gaps     *GapFiller
}

func NewReadAhead(limits ReadAheadLimits) *ReadAhead {
	return &ReadAhead{limits: limits, files: map[string]*playedFile{}}
}

// Open returns a reader for the bytes start to end (inclusive) of a file.
func (c *ReadAhead) Open(ctx context.Context, f ReadAheadFile, start, end int64) io.ReadCloser {
	if f.Workers <= 0 {
		f.Workers = defaultDownloadWorkers
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	file := c.files[f.Key]
	if file == nil {
		file = &playedFile{key: f.Key, spans: spansOf(f.Segments), articles: map[int]*article{}}
		c.files[f.Key] = file
	}
	file.pool, file.workers, file.conns = f.Pool, f.Workers, f.Conns
	cur := file.cursorAt(start, c.limits.PerStream)
	c.cursors++
	r := newAheadReader(ctx, c, file, cur, f, start, end)
	c.schedule(file)
	return r
}

func spansOf(ml SegmentLoader) []span {
	var spans []span
	var at int64
	for i := 0; ; i++ {
		s, groups, ok := ml.GetSegment(i)
		if !ok {
			return spans
		}
		if s.Size <= s.Start {
			continue // nothing usable
		}
		spans = append(spans, span{id: s.Id, groups: groups, start: at, skip: s.Start, size: s.Size})
		at = spans[len(spans)-1].end()
	}
}

// indexAt returns the article that holds pos, len(spans) past the end.
func (f *playedFile) indexAt(pos int64) int {
	return sort.Search(len(f.spans), func(i int) bool { return f.spans[i].end() > pos })
}

// cursorAt returns an open cursor at pos: the place without a reader that pos
// carries on from, or a new one.
func (f *playedFile) cursorAt(pos, ahead int64) *cursor {
	for _, cur := range f.cursors {
		if !cur.open && pos >= cur.pos-keepBehind && pos <= cur.pos+ahead {
			cur.open, cur.pos = true, pos
			return cur
		}
	}
	cur := &cursor{pos: pos, open: true}
	f.cursors = append(f.cursors, cur)
	return cur
}

// advance notes that the reader at cur got to pos.
func (c *ReadAhead) advance(f *playedFile, cur *cursor, pos int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pos > cur.pos {
		cur.run += pos - cur.pos
	}
	moved := f.indexAt(pos) != f.indexAt(cur.pos)
	cur.pos = pos
	if moved {
		c.schedule(f)
	}
}

// leave closes the reader at cur. What is around it is kept for keepIdle.
func (c *ReadAhead) leave(f *playedFile, cur *cursor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur.open, cur.idleSince = false, time.Now()
	c.cursors--
	idle := 0
	for _, other := range f.cursors {
		if !other.open {
			idle++
		}
	}
	for ; idle > maxIdle; idle-- {
		f.dropOldestIdle()
	}
	c.schedule(f)
	time.AfterFunc(keepIdle+time.Second, func() { c.expire(f) })
}

func (f *playedFile) dropOldestIdle() bool {
	oldest := -1
	for i, cur := range f.cursors {
		if !cur.open && (oldest < 0 || cur.idleSince.Before(f.cursors[oldest].idleSince)) {
			oldest = i
		}
	}
	if oldest < 0 {
		return false
	}
	f.cursors = append(f.cursors[:oldest], f.cursors[oldest+1:]...)
	return true
}

// expire lets go of the places nobody came back to.
func (c *ReadAhead) expire(f *playedFile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := f.cursors[:0]
	for _, cur := range f.cursors {
		if cur.open || time.Since(cur.idleSince) < keepIdle {
			kept = append(kept, cur)
		}
	}
	f.cursors = kept
	c.schedule(f)
}

// want is an article to fetch, distance bytes ahead of whoever reads there.
type want struct {
	index    int
	distance int64
}

// schedule brings the articles held for f in line with its cursors: it drops
// those out of reach and starts fetching the nearest missing ones. The caller
// holds mu.
func (c *ReadAhead) schedule(f *playedFile) {
	open := 0
	for _, cur := range f.cursors {
		if cur.open {
			open++
		}
	}
	share := c.limits.Total / int64(max(c.cursors, 1))
	behind := min(keepBehind, share/5)
	limit := min(c.limits.PerStream, share-behind)

	keep := map[int]bool{}
	var wants []want
	allowed := 0 // fetches at a time
	for _, cur := range f.cursors {
		ahead := min(limit, max(minAhead, 2*cur.run))
		if cur.open {
			allowed += c.fetchesFor(f, f.lead(cur.pos) < limit/2)
		}
		for i := f.indexAt(max(cur.pos-behind, 0)); i < len(f.spans); i++ {
			s := f.spans[i]
			// The article being read is wanted however small the share is.
			if s.start > cur.pos && s.end() > cur.pos+ahead {
				break
			}
			keep[i] = true
			// A place without a reader is worth fetching for only while the
			// file has no other: then the player is between two requests.
			if s.end() > cur.pos && f.articles[i] == nil && (cur.open || open == 0) {
				wants = append(wants, want{i, s.start - cur.pos})
			}
		}
	}
	fetching := 0
	for i, a := range f.articles {
		if !keep[i] {
			c.drop(f, i)
		} else if !a.finished() {
			fetching++
		}
	}
	sort.SliceStable(wants, func(a, b int) bool { return wants[a].distance < wants[b].distance })
	for _, w := range wants {
		if fetching >= max(allowed, f.workers) {
			break
		}
		if f.articles[w.index] == nil {
			c.fetch(f, w.index)
			fetching++
		}
	}
	if len(f.cursors) == 0 && len(f.articles) == 0 && c.files[f.key] == f {
		delete(c.files, f.key)
	}
	c.shrink()
}

// fetchesFor returns how many fetches at a time one reader of f gets: Workers,
// or up to twice that while it is behind. A provider may give a connection only
// 3 or 4 Mbit/s, too little in 15 of them for a 4K remux. A quarter of the
// connections stays out of it, for backup requests and for whoever comes next,
// and the readers share the rest.
func (c *ReadAhead) fetchesFor(f *playedFile, behind bool) int {
	if !behind {
		return f.workers
	}
	return max(f.workers, min(2*f.workers, f.conns*3/4/max(c.cursors, 1)))
}

// lead returns how many bytes from pos on are there without a hole.
func (f *playedFile) lead(pos int64) int64 {
	at := pos
	for i := f.indexAt(pos); i < len(f.spans); i++ {
		if a := f.articles[i]; a == nil || !a.finished() {
			return at - pos
		}
		at = f.spans[i].end()
	}
	return math.MaxInt64 // up to the end of the file
}

// shrink drops places without a reader, the longest left first, while more than
// the total is held.
func (c *ReadAhead) shrink() {
	for c.held > c.limits.Total {
		var file *playedFile
		var oldest *cursor
		for _, f := range c.files {
			for _, cur := range f.cursors {
				if !cur.open && (oldest == nil || cur.idleSince.Before(oldest.idleSince)) {
					file, oldest = f, cur
				}
			}
		}
		if file == nil {
			return
		}
		file.dropOldestIdle()
		c.schedule(file)
	}
}

// fetch starts fetching article i. The caller holds mu.
func (c *ReadAhead) fetch(f *playedFile, i int) *article {
	ctx, cancel := context.WithCancel(context.Background())
	a := &article{span: f.spans[i], cancel: cancel}
	f.articles[i] = a
	c.held += a.size
	atomic.AddInt64(&activeSegments, 1)
	atomic.AddInt64(&estimatedMemory, a.size)
	pool := f.pool
	go func() {
		defer cancel()
		a.run(ctx, slog.Default(), pool)
		c.mu.Lock()
		c.schedule(f)
		c.mu.Unlock()
	}()
	return a
}

// drop lets go of article i. The caller holds mu.
func (c *ReadAhead) drop(f *playedFile, i int) {
	a := f.articles[i]
	a.release()
	delete(f.articles, i)
	c.held -= a.size
	atomic.AddInt64(&activeSegments, -1)
	atomic.AddInt64(&estimatedMemory, -a.size)
}

// article returns article i for a reader that needs it now. again, if not nil,
// is what the reader got before and wants fetched anew.
func (c *ReadAhead) article(f *playedFile, i int, again *article) *article {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := f.articles[i]
	if a != nil && a == again {
		c.drop(f, i)
		a = nil
	}
	if a == nil {
		a = c.fetch(f, i)
	}
	return a
}

// Held returns the bytes held for all files.
func (c *ReadAhead) Held() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held
}
