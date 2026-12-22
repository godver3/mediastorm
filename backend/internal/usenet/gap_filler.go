package usenet

import (
	"cmp"
	"errors"
	"slices"
	"sync"
	"time"

	"novastream/internal/usenetpool"
)

// GapLimits says how many gaps are filled. A gap is one article, about 700 KB: a
// second or two of video. Players get over a few of them; a release with more is
// damaged and better replaced, so beyond these limits the article counts as
// missing.
type GapLimits struct {
	InARow  int
	PerSpan int // within gapSpan
	PerFile int
}

const (
	gapSpan = 100 << 20
	// The start and the end of the file are not filled. A Matroska file has its
	// headers and usually its seek index there, and a player that finds filler
	// in place of those fails without the server noticing.
	gapFreeHead = 1 << 20
	gapFreeTail = 2 << 20
	// gapNoticeInterval is how often a file's filled gaps are reported at most.
	gapNoticeInterval = time.Minute
)

// gapFillByte fills a gap. Not zero: Media3's Matroska reader (ExoPlayer) throws
// on an element ID that starts with a zero byte, while 0x01 announces an ID
// longer than Matroska allows, which makes it search for the next cluster and go
// on there. FFmpeg does that for either value.
const gapFillByte = 0x01

// GapFiller decides which articles without data a playback gets filler bytes
// for. There is one per file, shared by everything that reads it: players ask for
// a file in many requests, and the limits have to hold across them.
type GapFiller struct {
	fileSize int64
	notify   func()
	mu       sync.Mutex
	limits   GapLimits
	gaps     map[string]fileGap // by article ID
	notified time.Time
}

// fileGap is the part of the file a filled article covers: [start, end).
type fileGap struct{ start, end int64 }

// NewGapFiller returns a GapFiller for a file of the given size. notify, if not
// nil, is called when gaps are filled, at most once per gapNoticeInterval; it
// runs on the read path and must return quickly.
func NewGapFiller(fileSize int64, limits GapLimits, notify func()) *GapFiller {
	return &GapFiller{fileSize: fileSize, limits: limits, notify: notify, gaps: map[string]fileGap{}}
}

// SetLimits changes the limits for gaps not filled yet.
func (g *GapFiller) SetLimits(limits GapLimits) {
	g.mu.Lock()
	g.limits = limits
	g.mu.Unlock()
}

// noProviderHas reports whether err makes an article a gap. A missing article may
// still exist while a provider could not be asked, so the stream ends and can move
// to another release. An empty one is filled even then: it was asked for again
// first, and a provider did list it.
func noProviderHas(err error) bool {
	return errors.Is(err, usenetpool.ErrArticleEmpty) || !errors.Is(err, usenetpool.ErrProviderUnavailable)
}

// allow reports whether the article id, which covers [start, end) of the file
// and whose fetch failed with err, may be filled, and counts it if so. What was
// filled once stays filled, so that a seek back over a gap works.
func (g *GapFiller) allow(id string, start, end int64, err error) bool {
	if g == nil || !errors.Is(err, usenetpool.ErrArticleNotFoundInProviders) {
		return false
	}
	g.mu.Lock()
	allowed := g.add(id, start, end, err)
	notify := allowed && g.notify != nil && time.Since(g.notified) >= gapNoticeInterval
	if notify {
		g.notified = time.Now()
	}
	g.mu.Unlock()
	if notify {
		g.notify()
	}
	return allowed
}

// add is allow for the caller that holds g.mu.
func (g *GapFiller) add(id string, start, end int64, err error) bool {
	gap, known := g.gaps[id]
	switch {
	case !known && !noProviderHas(err):
		return false
	case !known:
		gap = fileGap{start, end}
	case start >= gap.start && end <= gap.end:
		return true
	default:
		// The file lists an article twice when a RAR volume ends inside it.
		gap = fileGap{min(gap.start, start), max(gap.end, end)}
	}
	if gap.start < gapFreeHead || gap.end > g.fileSize-gapFreeTail || !g.withinLimits(id, gap) {
		return false
	}
	g.gaps[id] = gap
	return true
}

// withinLimits checks the limits as they would be with gap recorded for the
// article id. Seeks add gaps in any order, so it looks at both sides of it.
func (g *GapFiller) withinLimits(id string, gap fileGap) bool {
	all := []fileGap{gap}
	for knownID, known := range g.gaps {
		if knownID != id {
			all = append(all, known)
		}
	}
	if len(all) > g.limits.PerFile {
		return false
	}
	slices.SortFunc(all, func(a, b fileGap) int { return cmp.Compare(a.start, b.start) })
	inARow := 1
	for i := range all {
		if i > 0 && all[i].start <= all[i-1].end {
			inARow++
		} else {
			inARow = 1
		}
		if inARow > g.limits.InARow {
			return false
		}
		if n := g.limits.PerSpan; i >= n && all[i].start-all[i-n].start < gapSpan {
			return false
		}
	}
	return true
}

// fillReader reads gapFillByte forever.
type fillReader struct{}

func (fillReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = gapFillByte
	}
	return len(p), nil
}
