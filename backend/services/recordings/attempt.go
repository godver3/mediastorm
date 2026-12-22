package recordings

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"novastream/models"
)

// runRecordingAttempt captures the source until stopAt (wall clock) or until
// ffmpeg exits on its own. The stop time is enforced by the recorder rather
// than ffmpeg's -t, which counts stream timestamps: live sources with forward
// timestamp jumps made -t end captures minutes early.
//
// A backfilled attempt (backfill.go) starts behind live and ends when its content reaches stopAt
// (-t), or at the latest at deadline. With content set, FFmpeg reports what it recorded
// (-progress) into it.
func (s *Service) runRecordingAttempt(ctx context.Context, recording models.Recording, stopAt, deadline time.Time, attempt int, streams recordingStreamChoice, backfill recordingBackfill, content *recordedContent, stop *recordingStop) recordingAttemptResult {
	startedAt := time.Now()
	flags := os.O_CREATE | os.O_WRONLY
	if attempt == 1 {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	outputFile, err := os.OpenFile(recording.OutputPath, flags, 0o644)
	if err != nil {
		msg := fmt.Sprintf("open output file: %v", err)
		log.Printf("[recordings] attempt failed id=%s attempt=%d error=%q", recording.ID, attempt, msg)
		return recordingAttemptResult{err: err, errMsg: msg}
	}
	defer outputFile.Close()
	var startSize int64
	if info, err := outputFile.Stat(); err == nil {
		startSize = info.Size()
	}

	args := []string{"-nostdin"}
	var progressRead, progressWrite *os.File
	if content != nil {
		if progressRead, progressWrite, err = os.Pipe(); err == nil {
			args = append(args, "-progress", "pipe:3", "-stats_period", "1")
		}
	}
	args = append(args, "-loglevel", "warning")
	// An adaptive HLS channel: the chosen variant's media playlist and its audio renditions as
	// inputs (variant.go), so a master that changed since cannot swap the variant. Input options
	// apply to the next input only: every input gets them.
	inputOptions := []string{
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto,udp,rtp,rtmp",
		"-rw_timeout", fmt.Sprintf("%d", recordingReadTimeout.Microseconds()),
		"-reconnect", "1",
		"-reconnect_streamed", "1",
		"-reconnect_delay_max", "3",
	}
	if backfill.active() {
		inputOptions = append(inputOptions, "-live_start_index", strconv.Itoa(backfill.liveStartIndex))
	}
	args = append(args, streams.inputArgs(recording.SourceURL, inputOptions)...)
	args = append(args, streams.args()...)
	if backfill.active() {
		args = append(args, "-t", strconv.FormatFloat(backfill.contentLimit(stopAt).Seconds(), 'f', 3, 64))
	}
	args = append(args,
		"-c", "copy",
		"-mpegts_flags", "+resend_headers",
		"-f", "mpegts",
		"pipe:1",
	)
	attemptCtx, cancelAttempt := attemptContext(ctx, deadline, stop)
	defer cancelAttempt()
	cmd := execCommandContext(attemptCtx, s.ffmpegPath, args...)
	// Stop gracefully so ffmpeg flushes buffered packets, then kill if it hangs.
	// stopped: it had not ended by itself before. An ended one, already collected when the stop
	// time passes (Wait still reads its output), was not stopped at the schedule.
	var stopped atomic.Bool
	cmd.Cancel = func() error {
		err := cmd.Process.Signal(os.Interrupt)
		stopped.Store(!errors.Is(err, os.ErrProcessDone))
		return err
	}
	cmd.WaitDelay = recordingStopGrace
	cmd.Stdout = outputFile
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if progressWrite != nil {
		cmd.ExtraFiles = []*os.File{progressWrite}
	}

	log.Printf("[recordings] attempt start id=%s attempt=%d remaining=%s",
		recording.ID, attempt, time.Until(stopAt).Round(time.Second))
	if err := cmd.Start(); err != nil {
		if progressWrite != nil {
			progressWrite.Close()
			progressRead.Close()
		}
		if ctx.Err() == nil && errors.Is(err, attemptCtx.Err()) && errors.Is(context.Cause(attemptCtx), context.DeadlineExceeded) {
			// The stop time passed before FFmpeg started: nothing captured, and no failure of its own.
			log.Printf("[recordings] attempt not started id=%s attempt=%d: stop time reached", recording.ID, attempt)
			return recordingAttemptResult{stoppedAtSchedule: true}
		}
		msg := fmt.Sprintf("start ffmpeg: %v", err)
		log.Printf("[recordings] attempt failed id=%s attempt=%d error=%q", recording.ID, attempt, msg)
		return recordingAttemptResult{err: err, errMsg: msg}
	}
	followed := followAttempt(cmd, progressRead, progressWrite, content, backfill, stopAt)
	waitErr := cmd.Wait()
	got, reached := followed()
	jumped := false
	var limit time.Duration
	if backfill.active() {
		limit = backfill.contentLimit(stopAt) - recordingBackfillReachSlack
	}
	if reached && time.Until(stopAt) > 2*recordingBackfillClockSlack {
		// Content cannot run that far ahead of the clock: its timestamps jumped. Not done; the
		// next attempt carries on live.
		log.Printf("[recordings] attempt id=%s attempt=%d: content reached the stop time %s early (timestamps jumped)",
			recording.ID, attempt, time.Until(stopAt).Round(time.Second))
		reached = false
		ran := time.Since(startedAt)
		if content != nil {
			// It holds about as much as it ran, not what the jumped timestamps say.
			content.done.Add(int64((ran - got) / time.Microsecond))
		}
		got, jumped = ran, true
	}

	written := int64(0)
	if info, err := outputFile.Stat(); err == nil {
		written = info.Size() - startSize
	}
	elapsed := time.Since(startedAt).Round(time.Second)
	errMsg := truncateRecordingError(stderr.String())
	mapsMatchedNothing := strings.Contains(stderr.String(), "matches no streams")

	if ctx.Err() == nil && written > 0 && (reached || (backfill.active() && got == 0 && waitErr == nil && !time.Now().Before(stopAt))) {
		// A backfilled attempt whose content reached the stop time (-t): it ran to completion,
		// however late by the wall clock. (Without progress reports: ending by itself after the
		// wall clock reached the stop time.)
		log.Printf("[recordings] attempt reached stop time in its content id=%s attempt=%d elapsed=%s bytes=%d content=%s",
			recording.ID, attempt, elapsed, written, got.Round(time.Second))
		return recordingAttemptResult{stoppedAtSchedule: true, written: written, content: got, reachedContent: true}
	}
	if ctx.Err() == nil && stopped.Load() && errors.Is(context.Cause(attemptCtx), context.DeadlineExceeded) {
		if backfill.active() && got < limit {
			// A late attempt out of time before its content reached the stop time: the end is
			// missing, and the recording says so.
			msg := fmt.Sprintf("recording ran out of time %s before its content reached the stop time", (limit - got).Round(time.Second))
			log.Printf("[recordings] attempt timed out id=%s attempt=%d elapsed=%s bytes=%d content=%s: %s",
				recording.ID, attempt, elapsed, written, got.Round(time.Second), msg)
			return recordingAttemptResult{stoppedAtSchedule: true, written: written, content: got, errMsg: msg}
		}
		log.Printf("[recordings] attempt reached stop time id=%s attempt=%d elapsed=%s bytes=%d",
			recording.ID, attempt, elapsed, written)
		return recordingAttemptResult{stoppedAtSchedule: true, written: written, content: got}
	}
	if waitErr != nil && errMsg == "" {
		errMsg = waitErr.Error()
	}
	if ctx.Err() != nil {
		// Cancelled, deleted or shutting down: FFmpeg was interrupted, and its
		// last warning (often a harmless one about the source) is not why.
		log.Printf("[recordings] attempt stopped id=%s attempt=%d elapsed=%s bytes=%d: recording cancelled or service stopping",
			recording.ID, attempt, elapsed, written)
		return recordingAttemptResult{err: waitErr, errMsg: errMsg, written: written, mapsMatchedNothing: mapsMatchedNothing, content: got, jumped: jumped}
	}
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	log.Printf("[recordings] attempt ended early id=%s attempt=%d exit=%d elapsed=%s bytes=%d remaining=%s stderr=%q",
		recording.ID, attempt, exitCode, elapsed, written, time.Until(stopAt).Round(time.Second), errMsg)
	return recordingAttemptResult{err: waitErr, errMsg: errMsg, written: written, mapsMatchedNothing: mapsMatchedNothing, content: got, jumped: jumped}
}

// redactSourceURL keeps only scheme and host: IPTV source URLs often carry
// credentials in the path or query.
func redactSourceURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "<unparsed>"
	}
	return u.Scheme + "://" + u.Host
}

func (s *Service) handleInterruptedRecording(id string, ts time.Time) {
	defer s.lockRecording(id)()
	latest, err := s.Get(id)
	if err != nil {
		log.Printf("[recordings] reload interrupted recording failed: %v", err)
		return
	}
	if latest.Status == models.RecordingStatusCancelled {
		keepContentEnd(latest, ts)
		s.finalizeCancelledRecording(latest)
		return
	}
	msg := s.repairRecordingOutput(latest, "recording interrupted before scheduled stop time")
	s.finalizeFailure(*latest, ts, msg)
}

// keepContentEnd moves a cancelled recording's end back to where its content ends (a recording
// that looked back in its source's window holds less than the clock says).
func keepContentEnd(recording *models.Recording, contentEnd time.Time) {
	if recording.ActualEndAt == nil || contentEnd.Before(*recording.ActualEndAt) {
		recording.ActualEndAt = &contentEnd
	}
}

// recordingBackfillResumeTries: how often a backfilled recording asks again for a window that did
// not load before it carries on live.
const recordingBackfillResumeTries = 5

// waitBeforeRetry waits recordingRetryDelay; false when the recording was stopped meanwhile.
func (s *Service) waitBeforeRetry(ctx context.Context) bool {
	timer := time.NewTimer(recordingRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// setContentStart records where a running recording's content begins (ActualStartAt): earlier
// than the recorder started when it looked back in the source's window.
func (s *Service) setContentStart(id string, at time.Time) {
	defer s.lockRecording(id)()
	latest, err := s.Get(id)
	if err != nil || latest.Status != models.RecordingStatusRunning {
		return
	}
	latest.ActualStartAt = &at
	latest.UpdatedAt = time.Now().UTC()
	if err := s.repo.Update(context.Background(), latest); err != nil {
		log.Printf("[recordings] update content start failed: %v", err)
	}
}

func (s *Service) finalizeCancelledRecording(recording *models.Recording) {
	if recording == nil {
		return
	}
	recording.Error = s.repairRecordingOutput(recording, recording.Error)
	recording.UpdatedAt = time.Now().UTC()
	if err := s.repo.Update(context.Background(), recording); err != nil {
		log.Printf("[recordings] update cancelled recording %s failed: %v", recording.ID, err)
		return
	}
	s.wakeRetention()
}

func (s *Service) finalizeFailure(recording models.Recording, ts time.Time, msg string) {
	recording.Status = models.RecordingStatusFailed
	recording.Error = truncateRecordingError(msg)
	recording.ActualEndAt = &ts
	recording.UpdatedAt = ts
	if err := s.repo.Update(context.Background(), &recording); err != nil {
		log.Printf("[recordings] finalize failure update failed: %v", err)
		return
	}
	if recording.OutputPath != "" {
		s.wakeRetention()
	}
}

func truncateRecordingError(msg string) string {
	msg = strings.TrimSpace(msg)
	if len(msg) > 500 {
		msg = msg[:500]
	}
	return msg
}

func (s *Service) buildOutputPath(recording models.Recording) string {
	datePart := recording.StartAt.In(time.Local).Format("2006-01-02 1504")
	titlePart := sanitizeFilename(recording.Title)
	channelPart := truncateBytes(sanitizeFilename(recording.ChannelName), 60)
	if titlePart == "" {
		titlePart = channelPart
	}
	// A short ID suffix keeps two recordings of the same channel/minute/title from sharing
	// (and truncating) one file.
	suffix := recording.ID
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	if suffix != "" {
		suffix = " [" + suffix + "]"
	}
	var head, tail string
	if recording.Type == models.RecordingTypeTimeBlock {
		head = fmt.Sprintf("%s - %s-%s", channelPart, datePart, recording.EndAt.In(time.Local).Format("1504"))
	} else {
		head = fmt.Sprintf("%s - %s", channelPart, datePart)
	}
	if titlePart != "" && (recording.Type != models.RecordingTypeTimeBlock || titlePart != channelPart) {
		budget := maxOutputFilenameBytes - len(head) - len(" - ") - len(suffix) - len(".ts")
		if budget > 0 {
			tail = " - " + truncateBytes(titlePart, budget)
		}
	}
	filename := head + tail + suffix + ".ts"
	return filepath.Join(s.outputDir, recording.UserID, filename)
}

// truncateBytes shortens value to at most n bytes without splitting a UTF-8 character.
func truncateBytes(value string, n int) string {
	if len(value) <= n {
		return value
	}
	for n > 0 && !utf8.RuneStart(value[n]) {
		n--
	}
	return strings.TrimRight(value[:n], ". ")
}

func sanitizeFilename(value string) string {
	value = invalidFilenameChars.ReplaceAllString(strings.TrimSpace(value), " ")
	value = strings.Join(strings.Fields(value), " ")
	value = strings.Trim(value, ". ")
	if value == "" {
		return "Recording"
	}
	return value
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// afterEmptyVariant is the choice after an attempt in which FFmpeg found nothing in the chosen
// variant. Before anything is recorded: everything, as before. Once something is recorded the file
// has the variant's layout and attempts append to it, so the previous maps are kept (looked up
// again on the next attempt): falling back to -map 0 would append a different stream layout.
func afterEmptyVariant(streams recordingStreamChoice, mapsMatchedNothing bool, recorded int64) recordingStreamChoice {
	if mapsMatchedNothing && streams.variant != "" && recorded == 0 {
		return recordingStreamChoice{maps: recordingAllStreams, final: true}
	}
	return streams
}
