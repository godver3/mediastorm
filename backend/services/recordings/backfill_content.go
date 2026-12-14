package recordings

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (c *recordedContent) total() time.Duration {
	return time.Duration(c.done.Load()+c.current.Load()) * time.Microsecond
}

// RecordedContent is how much content a running recording that looked back in its source's
// window holds so far: it fills faster than the clock runs while it catches up (0 before FFmpeg's
// first report). followed is false for other recordings: their content keeps pace with the clock.
func (s *Service) RecordedContent(id string) (content time.Duration, followed bool) {
	v, found := s.contents.Load(id)
	if !found {
		return 0, false
	}
	c := v.(*recordedContent)
	content = c.total()
	if waited := time.Since(c.since); content <= 0 && waited >= recordingContentReportWait {
		// No report (a mapped stream without packets): the clock's pace, which the file outgrows
		// while catching up, so a size estimated from it comes out larger, not smaller.
		content = waited
	}
	return content, true
}

// followAttempt reads a started FFmpeg's progress reports (-progress pipe:3) into content. Once a
// backfilled attempt's content reached the stop time, FFmpeg has recordingBackfillReachGrace to
// stop by itself (-t) before it is interrupted: a mapped stream without packets past the limit
// (subtitles, data) would keep it running. The returned func, called after Wait, tells what the
// attempt recorded and whether it reached the stop time.
func followAttempt(cmd *exec.Cmd, read, write *os.File, content *recordedContent, backfill recordingBackfill, stopAt time.Time) func() (time.Duration, bool) {
	if read == nil {
		return func() (time.Duration, bool) { return 0, false }
	}
	write.Close()
	content.current.Store(0)
	var limit time.Duration
	if backfill.active() {
		limit = backfill.contentLimit(stopAt) - recordingBackfillReachSlack
	}
	var mu sync.Mutex
	var stop *time.Timer
	stalled := false
	began := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer read.Close()
		// Without a content report (out_time stays N/A while a mapped stream has no packets), an
		// output that stopped growing after the stop time has reached it (-t).
		var size int64
		grew := time.Now()
		reported := false
		scanner := bufio.NewScanner(read)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if value, ok := strings.CutPrefix(line, "total_size="); ok {
				if n, err := strconv.ParseInt(value, 10, 64); err == nil && n > size {
					size, grew = n, time.Now()
				}
				mu.Lock()
				if limit > 0 && !reported && stop == nil && time.Now().After(stopAt) && time.Since(grew) >= recordingBackfillStallAfter {
					// Stood still with no content report: counted as reaching the stop time only if
					// it ran at least as long as the content it should hold; otherwise it ended
					// early (what it caught up cannot be told without reports).
					stalled = time.Since(began) >= limit
					stop = time.AfterFunc(0, func() { _ = cmd.Process.Signal(os.Interrupt) })
				}
				mu.Unlock()
				continue
			}
			value, ok := strings.CutPrefix(line, "out_time_us=")
			if !ok {
				continue
			}
			us, err := strconv.ParseInt(value, 10, 64)
			if err != nil || us < 0 {
				continue // N/A before every mapped stream has a packet
			}
			reported = true
			content.current.Store(us)
			mu.Lock()
			if limit > 0 && stop == nil && time.Duration(us)*time.Microsecond >= limit {
				stop = time.AfterFunc(recordingBackfillReachGrace, func() { _ = cmd.Process.Signal(os.Interrupt) })
			}
			mu.Unlock()
		}
		_, _ = io.Copy(io.Discard, read)
	}()
	return func() (time.Duration, bool) {
		<-done
		mu.Lock()
		if stop != nil {
			stop.Stop()
		}
		mu.Unlock()
		us := content.current.Load()
		content.done.Add(us) // briefly counted twice rather than not at all
		content.current.Store(0)
		got := time.Duration(us) * time.Microsecond
		mu.Lock()
		defer mu.Unlock()
		return got, limit > 0 && (got >= limit || stalled)
	}
}

// recordingBackfillStallAfter: how long a backfilled attempt's output may stand still after the
// stop time, without content reports, before it counts as done (a variable for tests).
var recordingBackfillStallAfter = 20 * time.Second
