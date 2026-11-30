package handlers

import (
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// FFmpeg maps its input streams once, when it starts. A source that later moves its audio or video
// onto another MPEG-TS PID (a new PMT) shows up as a stream FFmpeg announces and then ignores:
//
//	[in#0/hls @ 0x...] New video stream with index 2 at pos:3734056 and DTS:1.4s   (FFmpeg 7+)
//	New video stream 0:2 at pos:3734056 and DTS:1.4s                              (FFmpeg <= 6)
//
// Pluto TV's stitcher does exactly that at every ad break: the programme muxes video on PID 0x102
// under a PMT on 0x100, the ad slate on PID 0x100 under a PMT on 0x1000. The output keeps the
// audio and loses the picture, and with no video keyframes the segmenter stops cutting segments, so
// the player freezes until the starvation watchdog restarts FFmpeg 45 s later (spending the
// session's restart budget, which a multi-ad break can exhaust). Restarting FFmpeg as soon as the
// layout changes lets the new run probe and map the streams that are actually flowing; the
// supervisor resumes the playlist with a discontinuity, so players reinitialise at the seam.
var liveNewInputStreamPattern = regexp.MustCompile(`New (?:video|audio) stream (?:with index \d+|\d+:\d+) at pos:`)

// A Pluto ad break can also surface as a late *data* stream (FFmpeg: "New data stream with index 12
// at pos:… and DTS:0s") with the timestamps reset, after which the output stops cutting segments.
// Data streams also come and go harmlessly (ID3 timed metadata), so one alone does not restart
// FFmpeg; one followed by liveLayoutStallTimeout without a new segment does, as a layout restart,
// long before the 45 s starvation watchdog and before players give up on the stream (a web player
// was seen leaving for the guide after 37 s).
var liveNewDataStreamPattern = regexp.MustCompile(`New data stream (?:with index \d+|\d+:\d+) at pos:`)

// liveLayoutStallTimeout is how long the output may go without a new segment after a late data
// stream before FFmpeg is restarted: six of our 2 s segments.
const liveLayoutStallTimeout = 12 * time.Second

// liveLayoutStallLookback lets the announcement come slightly before the last segment the watchdog
// saw: FFmpeg logs it while still flushing the segment that was in progress.
const liveLayoutStallLookback = 5 * time.Second

// liveLayoutStallRestartDue reports whether the output has stalled after a late data stream:
// announced at dataStreamAt (zero: never), last segment progress at lastProgress.
func liveLayoutStallRestartDue(dataStreamAt, lastProgress, now time.Time) bool {
	if dataStreamAt.IsZero() || dataStreamAt.Before(lastProgress.Add(-liveLayoutStallLookback)) {
		return false
	}
	return now.Sub(lastProgress) >= liveLayoutStallTimeout
}

// liveMasterStallTimeout replaces the 45 s starvation floor while FFmpeg reads a master playlist
// (the single-variant pick declined): there, FFmpeg's cross-variant interleaving freezes at Pluto
// ad breaks for good, often without announcing any new stream (reproduced: 11 minutes without a
// segment from the first ad on). Players give up long before 45 s. The restart re-runs the variant
// pick, so a pick that failed transiently gets another go.
const liveMasterStallTimeout = 15 * time.Second

// liveStallTimeout is the starvation budget for a run: liveStallTimeoutForOutputDir, or for a
// master-playlist input the shorter liveMasterStallTimeout, still at least three output target
// durations so a source with long keyframe gaps is not restarted between segments.
func liveStallTimeout(outputDir string, masterInput bool) time.Duration {
	if !masterInput {
		return liveStallTimeoutForOutputDir(outputDir)
	}
	derived := time.Duration(readLivePlaylistTargetDuration(filepath.Join(outputDir, "stream.m3u8"))*liveStallTargetDurations) * time.Second
	if derived > liveMasterStallTimeout {
		return derived
	}
	return liveMasterStallTimeout
}

// liveLayoutRestartLimit caps layout-change restarts inside liveRestartWindow. They are not failures
// and do not use liveMaxRestarts, but a source that announces a new stream on every run must not
// cycle FFmpeg forever: past the cap the session is left running as it would have been before.
const liveLayoutRestartLimit = 12

// liveLayoutWatch scans one FFmpeg run's stderr for a late audio/video stream. stderr arrives in
// arbitrary chunks, so the tail of the previous chunk is kept to match a line split across reads.
type liveLayoutWatch struct {
	tail  string
	fired bool
	data  bool
}

const liveLayoutWatchTail = 160

// observe reports true once, for the first chunk that announces a new audio or video stream. A
// new data stream is only noted (takeDataStream): see liveLayoutStallRestartDue.
func (w *liveLayoutWatch) observe(chunk string) bool {
	if w == nil {
		return false
	}
	text := w.tail + chunk
	if liveNewDataStreamPattern.MatchString(text) {
		w.data = true
	}
	if !w.fired && liveNewInputStreamPattern.MatchString(text) {
		w.fired = true
		w.tail = ""
		return true
	}
	if len(text) > liveLayoutWatchTail {
		text = text[len(text)-liveLayoutWatchTail:]
	}
	// Only an unfinished line can complete into a match with the next chunk.
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		text = text[i+1:]
	}
	w.tail = text
	return false
}

// takeDataStream reports whether a new data stream was announced since the last call.
func (w *liveLayoutWatch) takeDataStream() bool {
	if w == nil || !w.data {
		return false
	}
	w.data = false
	return true
}

// liveLayoutRestarts is a session's record of layout-change restarts: the request the stderr
// watcher raises before it kills FFmpeg, and the recent restarts that count toward the cap.
type liveLayoutRestarts struct {
	mu           sync.Mutex
	requested    bool
	recent       []time.Time
	dataStreamAt time.Time
}

// noteDataStream records that FFmpeg announced a late data stream at now.
func (r *liveLayoutRestarts) noteDataStream(now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.dataStreamAt = now
	r.mu.Unlock()
}

// lastDataStream is when the latest late data stream was announced (zero: never).
func (r *liveLayoutRestarts) lastDataStream() time.Time {
	if r == nil {
		return time.Time{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dataStreamAt
}

// claim records a layout-change restart at now and reports whether it is allowed under
// liveLayoutRestartLimit within liveRestartWindow.
func (r *liveLayoutRestarts) claim(now time.Time) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.recent[:0]
	for _, at := range r.recent {
		if now.Sub(at) < liveRestartWindow {
			kept = append(kept, at)
		}
	}
	r.recent = kept
	if len(r.recent) >= liveLayoutRestartLimit {
		return false
	}
	r.recent = append(r.recent, now)
	r.requested = true
	return true
}

// take reports whether the run that just ended was stopped for a layout change, and clears it.
func (r *liveLayoutRestarts) take() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	requested := r.requested
	r.requested = false
	return requested
}
