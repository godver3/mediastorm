package handlers

import (
	"context"
	"log"
	"slices"
	"time"
)

// copyStarts returns the session's segment start times. The slice is never
// modified in place (extensions replace it), so callers may keep it.
func (session *HLSSession) copyStarts() []float64 {
	session.copyMu.RLock()
	defer session.copyMu.RUnlock()
	return session.CopySegmentStarts
}

// copyTimeline returns the segment starts and whether the timeline still
// grows, read together.
func (session *HLSSession) copyTimeline() ([]float64, bool) {
	session.copyMu.RLock()
	defer session.copyMu.RUnlock()
	return session.CopySegmentStarts, session.copyIndex != nil && !session.copyIndex.finished
}

// growingCopyOpen reports whether the session's copy timeline still grows:
// its last segment has no known end and the playlist has no ENDLIST yet.
func (session *HLSSession) growingCopyOpen() bool {
	session.copyMu.RLock()
	defer session.copyMu.RUnlock()
	return session.copyIndex != nil && !session.copyIndex.finished
}

// growingCopyTail returns the segment the current FFmpeg run leaves open: the
// last one of the cut list it was started with, when the index has since
// learned where that segment ends. The run never closes it at the right
// place, so a request for it (or later) needs a new run.
func (session *HLSSession) growingCopyTail() (int, bool) {
	session.copyMu.RLock()
	defer session.copyMu.RUnlock()
	if session.copyIndex == nil || session.copyRunSegments <= 0 {
		return 0, false
	}
	// A run given every start closes its last segment where the file ends,
	// which is that segment's end once the recording has stopped.
	if session.copyRunSegments >= len(session.CopySegmentStarts) {
		return 0, false
	}
	return session.copyRunSegments - 1, true
}

// holdGrowingCopyTail trims a growing timeline's starts so the playlist does
// not list the running FFmpeg run's open segment until growingCopyTailBatch
// segments past it are known. A request for that segment restarts the run, so
// listing it as soon as its end is known would restart FFmpeg for every new
// segment at the live edge; held back, one restart covers the whole batch.
func (session *HLSSession) holdGrowingCopyTail(starts []float64) []float64 {
	session.copyMu.RLock()
	run := session.copyRunSegments
	session.copyMu.RUnlock()
	if run <= 0 || run >= len(starts) {
		return starts
	}
	// starts[:run] lists segments 0..run-2, all closed by the current run.
	if len(starts)-run < growingCopyTailBatch {
		return starts[:run]
	}
	return starts
}

// setCopyRunSegments records how many segments the starting FFmpeg run cuts.
func (session *HLSSession) setCopyRunSegments(n int) {
	session.copyMu.Lock()
	session.copyRunSegments = n
	session.copyMu.Unlock()
}

// extendGrowingCopy brings a growing copy timeline up to date with the file:
// new segments are appended, and once the recording has stopped the index is
// finished and the session gets its duration. force skips the rate limit.
func (m *HLSManager) extendGrowingCopy(ctx context.Context, session *HLSSession, force bool) {
	session.copyMu.RLock()
	x := session.copyIndex
	session.copyMu.RUnlock()
	if x == nil {
		return
	}
	if force {
		x.mu.Lock()
	} else if !x.mu.TryLock() {
		// Another fetch is scanning (possibly a long catch-up after a
		// pause): serve the timeline known now rather than wait on it.
		return
	}
	defer x.mu.Unlock()
	if x.finished || (!force && time.Since(x.checked) < growingCopyRescanInterval) {
		return
	}
	x.checked = time.Now()
	growing, known, gone := m.sourceGrowingState(ctx, session.Path)
	if gone {
		// Deleted while playing: nothing more will be written or found.
		m.finishGrowingCopy(session, x, nil, 0, false)
		return
	}

	ctx, cancel := context.WithTimeout(ctx, stableCopyIndexTimeout)
	defer cancel()
	src, err := m.openRangeSource(ctx, x.path, x.originalPath)
	if err != nil {
		log.Printf("[hls] session %s: growing copy index: %v", session.ID, err)
		return
	}
	defer src.Close()
	added, err := x.scan(ctx, src)
	if err != nil {
		log.Printf("[hls] session %s: growing copy index: %v", session.ID, err)
	}
	// The timeline is finished only on a sure answer that the recording
	// stopped and a scan that reached the end of the file; a failed status
	// check or a scan cut short (a long pause, then gigabytes to read) keeps
	// it open, and the next fetch carries on.
	if !known || err != nil {
		growing = true
	}
	end, endOK := 0.0, false
	if !growing {
		frame := 0.04
		if session.ProbeData != nil {
			if fps, ok := parseVideoFrameRate(session.ProbeData.AvgFrameRate); ok && fps > 0 {
				frame = 1 / fps
			}
		}
		end, endOK = x.endTime(ctx, src, frame)
	}
	if !growing {
		m.finishGrowingCopy(session, x, added, end, endOK)
		return
	}
	if len(added) == 0 {
		return
	}
	session.copyMu.Lock()
	previous := len(session.CopySegmentStarts)
	session.CopySegmentStarts = append(slices.Clone(session.CopySegmentStarts), added...)
	total := len(session.CopySegmentStarts)
	session.copyMu.Unlock()
	session.mu.Lock()
	// The segment that was last has an end now; whatever a run wrote for it
	// was cut before that end was known.
	delete(session.copyCompleted, previous-1)
	session.mu.Unlock()
	log.Printf("[hls] session %s: growing copy timeline +%d segments (%d, up to %.1fs)", session.ID, total-previous, total, added[len(added)-1])
}

// finishGrowingCopy closes a growing timeline: the last segments are added,
// the session gets its duration (end, else a target segment past the last
// start) and the playlist becomes VOD. The duration is set before the
// timeline is marked finished, so a playlist never ends without it.
func (m *HLSManager) finishGrowingCopy(session *HLSSession, x *growingCopyIndex, added []float64, end float64, endOK bool) {
	session.copyMu.RLock()
	starts := session.CopySegmentStarts
	session.copyMu.RUnlock()
	last := starts[len(starts)-1]
	if len(added) > 0 {
		last = added[len(added)-1]
	}
	if !endOK || end <= last {
		end = last + stableCopyTargetSegment
	}
	session.mu.Lock()
	session.Duration = end
	if len(added) > 0 {
		delete(session.copyCompleted, len(starts)-1)
	}
	session.mu.Unlock()

	session.copyMu.Lock()
	if len(added) > 0 {
		session.CopySegmentStarts = append(slices.Clone(session.CopySegmentStarts), added...)
	}
	total := len(session.CopySegmentStarts)
	x.finished = true
	session.copyMu.Unlock()
	log.Printf("[hls] session %s: recording finished; copy timeline has %d segments over %.1fs", session.ID, total, end)
}

// growingRestartOffset returns where a run of a growing copy timeline that
// starts at the session's current segment begins reading, and the file's
// start time (the timeline's zero).
func (m *HLSManager) growingRestartOffset(ctx context.Context, session *HLSSession) (int64, float64, bool) {
	session.copyMu.RLock()
	x := session.copyIndex
	session.copyMu.RUnlock()
	if x == nil {
		return 0, 0, false
	}
	session.mu.RLock()
	n := session.SegmentStartNumber
	session.mu.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, stableCopyIndexTimeout)
	defer cancel()
	src, err := m.openRangeSource(ctx, x.path, x.originalPath)
	if err != nil {
		return 0, 0, false
	}
	defer src.Close()
	at, ok := x.restartOffset(ctx, src, n)
	return at, x.startTime, ok
}
