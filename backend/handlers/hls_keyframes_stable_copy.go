package handlers

import (
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
)

func buildStableCopyPlaylist(session *HLSSession) string {
	// One snapshot: an extension that finishes the timeline sets the
	// duration first, then the starts and finished flag together.
	starts, growing := session.copyTimeline()
	session.mu.RLock()
	duration := session.Duration
	session.mu.RUnlock()
	if growing {
		starts = session.holdGrowingCopyTail(starts)
		// The last segment has no known end yet: it is listed once the next
		// keyframe has been written (see hls_growing_copy.go).
		duration = starts[len(starts)-1]
	}

	durations := make([]float64, len(starts))
	maxDuration := 0.0
	for i := range starts {
		end := duration
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		durations[i] = end - starts[i]
		if durations[i] > maxDuration {
			maxDuration = durations[i]
		}
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	fmp4 := session.CopyPlan.FMP4
	if fmp4 {
		b.WriteString("#EXT-X-VERSION:7\n")
	} else {
		b.WriteString("#EXT-X-VERSION:3\n")
	}
	target := int(math.Ceil(maxDuration))
	playlistType := "VOD"
	if growing {
		// An EVENT playlist keeps its target duration while it grows.
		target = max(target, int(stableCopyMaxSegment))
		playlistType = "EVENT"
	}
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", target))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:" + playlistType + "\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	ext := ".ts"
	if fmp4 {
		b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
		ext = ".m4s"
	}
	for i, d := range durations {
		if d < 0.01 {
			continue
		}
		b.WriteString(fmt.Sprintf("#EXTINF:%.6f,\nsegment%d%s\n", d, i, ext))
	}
	if !growing {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}

// stableCopySegmentComplete reports whether segment n has been fully written.
// The segment muxer writes files in place, so existence alone is not enough;
// it lists a segment in stream.m3u8 only once the segment is closed. Listed
// segments are remembered because a restarted run rewrites that list.
func (m *HLSManager) stableCopySegmentComplete(session *HLSSession, n int) bool {
	session.mu.RLock()
	done := session.copyCompleted[n]
	session.mu.RUnlock()
	if done {
		return true
	}
	content, err := os.ReadFile(session.OutputDir + string(os.PathSeparator) + "stream.m3u8")
	if err != nil {
		return false
	}
	// A run on a growing timeline closes its last segment wherever it stopped
	// reading, which is not that segment's end once the index knows more.
	tail, tailOpen := session.growingCopyTail()
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.copyCompleted == nil {
		session.copyCompleted = map[int]bool{}
	}
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		var num int
		if _, scanErr := fmt.Sscanf(line, "segment%d.", &num); scanErr == nil && (!tailOpen || num < tail) {
			session.copyCompleted[num] = true
		}
	}
	return session.copyCompleted[n]
}

func logStableCopyPlan(sessionID string, starts []float64, duration float64) {
	longest := 0.0
	for i := range starts {
		end := duration
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		longest = math.Max(longest, end-starts[i])
	}
	log.Printf("[hls] session %s: stable copy timeline with %d keyframe-aligned segments (longest %.2fs) over %.1fs",
		sessionID, len(starts), longest, duration)
}

// recoveryResumePoint returns where FFmpeg restarts after an input failure.
// Stable copy resumes at the first segment of the failed run that was not
// closed (the highest file on disk may be half-written, or belong to another
// run further ahead) and keeps its numbering (resumeSegment >= 0). Other
// sessions resume after what the failed run, which began with firstSegment at
// TranscodingOffset, has made. On the stable Cast timeline the next run has to
// know the number of its first segment.
func (m *HLSManager) recoveryResumePoint(session *HLSSession, firstSegment int, made runOutput) (offset float64, resumeSegment int) {
	if session.usesStableCopyTimeline() {
		session.mu.RLock()
		next := session.SegmentStartNumber
		session.mu.RUnlock()
		for next < len(session.copyStarts()) && m.stableCopySegmentComplete(session, next) {
			next++
		}
		start, ok := session.stableCopySegmentStart(next)
		if !ok {
			return session.Duration, -1
		}
		m.resetStableCopyFrom(session, next)
		return start, next
	}
	offset = session.TranscodingOffset + made.resume

	if session.usesStableCastTimeline() {
		return offset, firstSegment + made.segments
	}
	return offset, -1
}

// resumesCopiedVideo reports whether this run goes on after a recovery and
// copies the video, on an input FFmpeg can seek in.
func (tr *transcodeRun) resumesCopiedVideo(videoWillTranscode bool) bool {
	s := tr.session
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.RecoveryAttempts == 0 || tr.usingPipe || tr.stableCopyMode || tr.stableCastMode || tr.growingSkip >= 0 {
		return false
	}
	copied := !videoWillTranscode && !isWebBrowserPlaybackTarget(s.PlaybackTarget) && (s.ProbeData == nil || !IsIncompatibleVideoCodec(s.ProbeData.VideoCodec)) &&
		(s.ClientCaps == nil || s.ClientCaps.BurnSubtitle <= 0)
	return copied || s.NoVideoEncode
}

// isMPEGTS reports whether the source is a transport stream.
func (s *HLSSession) isMPEGTS() bool {
	if s.ProbeData != nil {
		return s.ProbeData.MPEGTS
	}
	return isMPEGTSPath(s.Path) || isMPEGTSPath(s.OriginalPath)
}

// runOutput is what one FFmpeg run of a session has made.
type runOutput struct {
	segments int
	seconds  float64
	resume   float64 // how far behind the run's offset the next one goes on
}

// output returns what this run has made so far. Only encoded video has segments
// of a fixed length, copied video is cut at its keyframes. So the length comes
// from the run's playlist, except on the stable Cast timeline.
func (tr *transcodeRun) output() (made runOutput) {
	made.segments = max(tr.m.highestSegmentSince(tr.session, tr.startTime)+1-tr.firstSegment, 0)
	made.seconds = float64(made.segments) * hlsSegmentDuration
	made.resume = made.seconds
	if made.segments == 0 || tr.stableCastMode {
		return made
	}
	if info, err := os.Stat(tr.playlistPath); err != nil || info.ModTime().Before(tr.startTime) {
		return made // still that of the run before
	}
	content, err := os.ReadFile(tr.playlistPath)
	if err != nil {
		return made
	}
	list := string(content)
	seconds := playlistMediaDuration(list)
	if seconds <= 0 {
		return made
	}
	made.seconds, made.resume = seconds, seconds
	if tr.needsVideoTranscode || tr.stableCopyMode {
		return made
	}
	// The next run has to begin with a keyframe. The last segment of a run that
	// came to an end does not stop at one, so it is made again.
	if last := strings.LastIndex(list, "#EXTINF:"); strings.Contains(list, "#EXT-X-ENDLIST") {
		made.resume = playlistMediaDuration(list[:last])
	}
	tr.session.mu.RLock()
	start := tr.session.TranscodingOffset
	tr.session.mu.RUnlock()
	if start > 0 {
		// The run began with a keyframe at or before its offset, it is not known
		// which: even after a run from the start, the picture may begin later than
		// the file. The offset lies within the first segment, so without that one
		// the next run may repeat something but leaves nothing out.
		first := strings.SplitAfterN(list, "#EXTINF:", 3)
		made.resume = max(made.resume-playlistMediaDuration(strings.TrimSuffix(strings.Join(first[:2], ""), "#EXTINF:")), 0)
	}
	return made
}

// mp4Run is one (sample count, value) entry of stts or ctts.
type mp4Run struct {
	count int64
	value int64
}

func mp4Runs(box []byte, signedValues bool) []mp4Run {
	if len(box) < 8 {
		return nil
	}
	signed := signedValues && box[0] == 1
	n := int(binary.BigEndian.Uint32(box[4:]))
	if available := (len(box) - 8) / 8; n > available {
		n = available
	}
	runs := make([]mp4Run, 0, n)
	for i := 0; i < n; i++ {
		raw := binary.BigEndian.Uint32(box[12+i*8:])
		value := int64(raw)
		if signed {
			value = int64(int32(raw))
		}
		runs = append(runs, mp4Run{count: int64(binary.BigEndian.Uint32(box[8+i*8:])), value: value})
	}
	return runs
}

// mp4RunCursor walks run-length tables for ascending sample numbers.
type mp4RunCursor struct {
	runs      []mp4Run
	run       int
	runStart  int64 // first sample number of runs[run]
	timeStart int64 // decode time of runStart (stts only)
}

// decodeTime returns the stts decode time of sample (0-based).
func (c *mp4RunCursor) decodeTime(sample int64) (int64, bool) {
	for c.run < len(c.runs) && sample >= c.runStart+c.runs[c.run].count {
		c.timeStart += c.runs[c.run].count * c.runs[c.run].value
		c.runStart += c.runs[c.run].count
		c.run++
	}
	if c.run >= len(c.runs) {
		return 0, false
	}
	return c.timeStart + (sample-c.runStart)*c.runs[c.run].value, true
}

// value returns the ctts offset of sample (0 when the table is absent).
func (c *mp4RunCursor) value(sample int64) (int64, bool) {
	for c.run < len(c.runs) && sample >= c.runStart+c.runs[c.run].count {
		c.runStart += c.runs[c.run].count
		c.run++
	}
	if c.run >= len(c.runs) {
		return 0, false
	}
	return c.runs[c.run].value, true
}

// resetStableCopyFrom hands segments n and later to a run starting at n: it
// forgets their completion state, deletes their files (leftovers from other
// runs would otherwise look like progress the new run has made, and trigger
// further restarts), and drops the old run's segment list so stale entries
// cannot be re-read as complete. Earlier segments are kept.
func (m *HLSManager) resetStableCopyFrom(session *HLSSession, n int) {
	session.mu.Lock()
	for k := range session.copyCompleted {
		if k >= n {
			delete(session.copyCompleted, k)
		}
	}
	session.mu.Unlock()
	dir := session.OutputDir + string(os.PathSeparator)
	_ = os.Remove(dir + "stream.m3u8")
	files, _ := filepath.Glob(dir + "segment*")
	for _, file := range files {
		var num int
		if _, err := fmt.Sscanf(filepath.Base(file), "segment%d.", &num); err == nil && num >= n {
			_ = os.Remove(file)
		}
	}
}
