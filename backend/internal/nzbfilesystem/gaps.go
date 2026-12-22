package nzbfilesystem

import (
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/usenet"
)

// gapHook receives the name of each file in which a hole left by missing or empty
// articles was filled. Whoever reads the file does not notice; the hook lets the
// playback side remember that its release is damaged.
var gapHook atomic.Pointer[func(name string)]

// SetGapHook sets the function told about each file with filled holes, repeatedly
// but at most once a minute while holes are read (nil removes it). It runs on the
// read path and must return quickly.
func SetGapHook(hook func(name string)) {
	if hook == nil {
		gapHook.Store(nil)
		return
	}
	gapHook.Store(&hook)
}

func notifyGap(name string) {
	if hook := gapHook.Load(); hook != nil {
		(*hook)(name)
	}
}

// gapFillerTTL is how long after its last open a file's gaps are remembered.
const gapFillerTTL = 6 * time.Hour

// gapFillers holds the GapFiller of each file opened lately. A player opens a
// file again for every request.
type gapFillers struct {
	mu     sync.Mutex
	byName map[string]*gapFillerEntry
}

type gapFillerEntry struct {
	filler   *usenet.GapFiller
	article  string // the file's first article: another one is another file
	openedAt time.Time
}

// get returns the GapFiller for playing a file, or nil when articles without data
// must end the read. Filling only helps in containers in which a player finds its
// way back after a hole: Matroska/WebM (at the next cluster) and MPEG-TS (at the
// next packet). In an MP4 the hole breaks the samples its index points into, and
// in an encrypted file the filler reaches the player as random bytes.
func (f *gapFillers) get(name string, meta *metapb.FileMetadata, limits usenet.GapLimits) *usenet.GapFiller {
	if meta.Encryption != metapb.Encryption_NONE || len(meta.SegmentData) == 0 {
		return nil
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv", ".webm", ".ts", ".m2ts", ".mts":
	default:
		return nil
	}
	now := time.Now()
	article := meta.SegmentData[0].Id
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, entry := range f.byName {
		if now.Sub(entry.openedAt) > gapFillerTTL {
			delete(f.byName, key)
		}
	}
	entry := f.byName[name]
	if entry == nil || entry.article != article {
		entry = &gapFillerEntry{filler: usenet.NewGapFiller(meta.FileSize, limits, func() { notifyGap(name) }), article: article}
		if f.byName == nil {
			f.byName = map[string]*gapFillerEntry{}
		}
		f.byName[name] = entry
	}
	entry.filler.SetLimits(limits)
	entry.openedAt = now
	return entry.filler
}
