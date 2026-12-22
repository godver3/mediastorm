package recordings

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/internal/liveusage"
	"novastream/models"
)

func (s *Service) runDueRecordings() {
	now := time.Now().UTC()
	due, err := s.repo.List(context.Background(), models.RecordingListFilter{
		Statuses:        []models.RecordingStatus{models.RecordingStatusPending},
		IncludeAll:      true,
		OnlyStartBefore: &now,
		Limit:           20,
	})
	if err != nil {
		log.Printf("[recordings] list due recordings failed: %v", err)
		return
	}
	for _, recording := range due {
		s.mu.Lock()
		_, active := s.active[recording.ID]
		s.mu.Unlock()
		if active {
			continue
		}
		rec := recording
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.startRecording(rec)
		}()
	}
}

func (s *Service) startRecording(recording models.Recording) {
	now := time.Now().UTC()
	stopAt := recording.EndAt.Add(time.Duration(recording.PaddingAfterSeconds) * time.Second)
	unlock := s.lockRecording(recording.ID)
	if latest, err := s.Get(recording.ID); err != nil || latest.Status != models.RecordingStatusPending {
		// Cancelled, deleted or already started since it was listed.
		unlock()
		return
	} else {
		// Its padding may have changed since it was listed.
		recording = *latest
		stopAt = recording.EndAt.Add(time.Duration(recording.PaddingAfterSeconds) * time.Second)
	}
	if !stopAt.After(now) {
		recording.Status = models.RecordingStatusFailed
		recording.Error = "recording window expired before start"
		recording.ActualEndAt = &now
		recording.UpdatedAt = now
		if err := s.repo.Update(context.Background(), &recording); err != nil {
			log.Printf("[recordings] mark expired recording failed: %v", err)
		}
		unlock()
		return
	}
	if err := s.authorizeSource(&recording); err != nil {
		s.finalizeFailure(recording, now, err.Error())
		unlock()
		return
	}
	recording.Status = models.RecordingStatusStarting
	recording.OutputPath = s.buildOutputPath(recording)
	recording.UpdatedAt = now
	err := s.repo.Update(context.Background(), &recording)
	unlock()
	if err != nil {
		log.Printf("[recordings] update starting status failed: %v", err)
		return
	}
	failStarting := func(msg string) {
		defer s.lockRecording(recording.ID)()
		if s.statusIs(recording.ID, models.RecordingStatusStarting) {
			s.finalizeFailure(recording, now, msg)
		}
	}
	if strings.TrimSpace(s.ffmpegPath) == "" {
		failStarting("ffmpeg is not configured")
		return
	}
	if err := os.MkdirAll(filepath.Dir(recording.OutputPath), 0o755); err != nil {
		failStarting(fmt.Sprintf("create output directory: %v", err))
		return
	}

	ctx, cancel := context.WithCancel(s.ctx)
	recording.Status = models.RecordingStatusRunning
	recording.ActualStartAt = &now
	recording.UpdatedAt = now
	unlock = s.lockRecording(recording.ID)
	if !s.statusIs(recording.ID, models.RecordingStatusStarting) {
		// Cancelled (or deleted) while starting.
		unlock()
		cancel()
		return
	}
	if err := s.repo.Update(context.Background(), &recording); err != nil {
		unlock()
		cancel()
		log.Printf("[recordings] update running status failed: %v", err)
		return
	}
	s.mu.Lock()
	s.active[recording.ID] = cancel
	s.mu.Unlock()
	s.wakeRetention()
	// A padding change moves the stop time while it records (padding.go).
	stop := s.registerStop(recording.ID, stopAt)
	defer s.forgetStop(recording.ID)
	unlock()
	liveusage.GetTracker().StartRecordingFrom(recording.ID, recording.UserID, recording.ChannelID, recording.SourceURL)
	defer func() {
		s.mu.Lock()
		delete(s.active, recording.ID)
		s.mu.Unlock()
		liveusage.GetTracker().EndRecording(recording.ID)
		cancel()
	}()

	log.Printf("[recordings] recording start id=%s title=%q channel=%q source=%s window=%s..%s stopAt=%s",
		recording.ID, recording.Title, recording.ChannelName, redactSourceURL(recording.SourceURL),
		recording.StartAt.Format(time.RFC3339), recording.EndAt.Format(time.RFC3339), stopAt.Format(time.RFC3339))

	attempt := 0
	lastErrMsg := ""
	// The streams to record (variant.go). Attempts append to one file, whose stream layout must
	// not change: once something is recorded, a retry keeps the chosen variant.
	var streams recordingStreamChoice
	var recorded int64
	// Where the recording should begin; a late one looks back in the source's window (backfill.go).
	// Its content is then followed (-progress): a backfilled attempt that ends before its content
	// reaches the stop time is continued from there while the window still has it, until deadline.
	wantStart := recording.StartAt.Add(-time.Duration(recording.PaddingBeforeSeconds) * time.Second)
	// Only a recording whose first attempt starts late looks back: an on-time one whose first
	// attempts fail must not turn "late" after recordingBackfillMinLate and fetch the window.
	lateAtStart := time.Since(wantStart) >= recordingBackfillMinLate
	deadline := stopAt
	lookedBack, backfillPlanned := false, false
	var contentStart, resumeAt, lastResume time.Time
	var content *recordedContent
	resumeFailures := 0
	defer s.forgetContent(recording.ID)
	// endOf is where the recording's content ends by ts: for one followed, its content start plus
	// what it holds, which its backdated start counts from.
	endOf := func(ts time.Time) time.Time {
		if content != nil && !contentStart.IsZero() {
			if total := content.total(); total > 0 {
				return contentStart.Add(total)
			}
		}
		return ts
	}
	// refreshStop takes a moved stop time, and moves the deadline with it.
	refreshStop := func() {
		if at, _ := stop.get(); !at.Equal(stopAt) {
			log.Printf("[recordings] recording id=%s stop time moved %s -> %s", recording.ID,
				stopAt.Format(time.RFC3339), at.Format(time.RFC3339))
			deadline = deadline.Add(at.Sub(stopAt))
			stopAt = at
		}
	}
	for {
		refreshStop()
		resuming := !resumeAt.IsZero()
		if time.Until(stopAt) <= 0 && (!resuming || time.Until(deadline) <= 0) {
			break
		}
		attempt++

		lookupCtx, cancelLookup := context.WithDeadline(ctx, deadline)
		streams = chooseRecordingStreams(lookupCtx, recording.SourceURL, streams, recorded > 0)
		var backfill recordingBackfill
		var planErr error
		switch {
		case resuming:
			// No lead on a resume: starting earlier than where the content ended would append
			// those segments a second time.
			backfill, planErr = planRecordingBackfillLead(lookupCtx, recording.SourceURL, streams, resumeAt, 0)
		case recorded == 0 && !backfillPlanned && lateAtStart:
			// Once: a backfilled start that records nothing is not tried again (a window that did
			// not load is asked again on the next attempt).
			backfill, planErr = planRecordingBackfill(lookupCtx, recording.SourceURL, streams, wantStart)
			backfillPlanned = planErr == nil && time.Since(wantStart) >= recordingBackfillMinLate
			planErr = nil
		}
		cancelLookup()
		if resuming && planErr != nil && ctx.Err() == nil && resumeFailures < recordingBackfillResumeTries {
			// The source's playlist did not load: ask again (the window keeps the content for
			// hours) rather than going live and leaving the rest out, a few times.
			resumeFailures++
			log.Printf("[recordings] recording id=%s: the source's window did not load (%v), asking again", recording.ID, planErr)
			if !s.waitBeforeRetry(ctx) {
				s.handleInterruptedRecording(recording.ID, endOf(time.Now().UTC()))
				return
			}
			continue
		}
		if backfill.active() {
			resumeFailures = 0
		}
		resumeAt = time.Time{}
		if time.Until(stopAt) <= 0 && !backfill.active() {
			break
		}
		attemptStreams := streams
		if backfill.active() {
			if content == nil {
				content = s.followContent(recording.ID)
				deadline = backfill.deadline(stopAt)
			} else if d := backfill.deadline(stopAt); d.After(deadline) {
				// A resume planned from a later point is further behind: allow it the time it needs.
				deadline = d
			}
			if streams.variant == "" && !streams.pictureAndSound {
				// Everything (-map 0) may hold a stream without packets (subtitles, data), which
				// holds FFmpeg's progress back: a recording that looks back takes picture and sound.
				attemptStreams = pictureAndSoundStreams()
			}
			if resuming {
				log.Printf("[recordings] recording id=%s continues from %s in the source's window",
					recording.ID, backfill.from.UTC().Format(time.RFC3339))
			}
		}
		if !resuming && recorded == 0 && (backfill.active() || lookedBack) {
			// The recording's content begins where it starts in the source, which its duration
			// and stills count from.
			contentStart = time.Now().UTC()
			if backfill.active() {
				contentStart = backfill.from.UTC()
				log.Printf("[recordings] recording id=%s starts %s late: taking it from %s in the source's window",
					recording.ID, time.Since(wantStart).Round(time.Second), contentStart.Format(time.RFC3339))
			}
			if lookedBack && !backfill.active() {
				// The backfilled start recorded nothing: live from here, as before.
				content, deadline = nil, stopAt
				s.forgetContent(recording.ID)
			}
			lookedBack = backfill.active()
			s.setContentStart(recording.ID, contentStart)
		}
		attemptDeadline := stopAt
		if backfill.active() {
			attemptDeadline = deadline
		}
		attemptStop := stop
		if backfill.active() {
			// Its end is in FFmpeg's -t: a later stop carries on from there afterwards.
			attemptStop = nil
		}
		result := s.runRecordingAttempt(ctx, recording, stopAt, attemptDeadline, attempt, attemptStreams, backfill, content, attemptStop)
		recorded += result.written
		if result.written > 0 {
			// The file has this layout now.
			streams = attemptStreams
		}
		if backfill.active() && !result.stoppedAtSchedule && !result.jumped && result.written > 0 && result.content > 0 {
			// Ended before its content reached the stop time: the next attempt carries on there,
			// unless this one got no further than the last (then it carries on live).
			if next := backfill.from.Add(result.content); next.After(lastResume) {
				resumeAt, lastResume = next, next
			}
		}
		streams = afterEmptyVariant(streams, result.mapsMatchedNothing, recorded)
		finishedAt := time.Now().UTC()
		if ctx.Err() != nil {
			s.handleInterruptedRecording(recording.ID, endOf(finishedAt))
			return
		}
		if result.stoppedAtSchedule && result.errMsg == "" {
			// The padding after grew while it recorded: carry on (a backfilled attempt from where
			// its content ended, in the source's window).
			oldStop := stopAt
			refreshStop()
			if stopAt.After(oldStop) && time.Until(stopAt) > recordingBackfillClockSlack {
				if backfill.active() && result.reachedContent && result.content > 0 {
					resumeAt = backfill.from.Add(result.content)
					lastResume = resumeAt
				}
				continue
			}
		}
		if result.stoppedAtSchedule {
			// Wall-clock stop reached: this attempt finished the recording,
			// unless it was a last-second retry that captured nothing.
			// A late attempt cut off by its deadline before its content reached the stop time
			// carries an error: the recording is missing its end.
			if result.written > 0 {
				lastErrMsg = result.errMsg
			}
			break
		}
		if result.errMsg != "" {
			lastErrMsg = result.errMsg
		} else {
			lastErrMsg = "source stream ended before scheduled stop time"
		}
		if time.Until(stopAt) <= 0 && (resumeAt.IsZero() || time.Until(deadline) <= 0) {
			break
		}

		if !s.waitBeforeRetry(ctx) {
			s.handleInterruptedRecording(recording.ID, endOf(time.Now().UTC()))
			return
		}
	}

	defer s.lockRecording(recording.ID)()
	latest, err := s.Get(recording.ID)
	if err != nil {
		log.Printf("[recordings] reload recording after ffmpeg exit failed: %v", err)
		return
	}
	finishedAt := time.Now().UTC()
	if latest.Status == models.RecordingStatusCancelled {
		keepContentEnd(latest, endOf(finishedAt))
		s.finalizeCancelledRecording(latest)
		return
	}
	// Retry outputs reset timestamps even when the final attempt failed.
	if attempt > 1 {
		lastErrMsg = s.repairRecordingOutput(latest, lastErrMsg)
	}

	if info, err := os.Stat(latest.OutputPath); err == nil {
		latest.OutputSizeBytes = info.Size()
	}
	// A followed recording holds this much from its content start (FFmpeg got to the stop time
	// later, and a gap holds nothing): durations count from ActualStartAt.
	finishedAt = endOf(finishedAt)
	latest.ActualEndAt = &finishedAt
	latest.UpdatedAt = finishedAt
	if latest.OutputSizeBytes > 0 && lastErrMsg == "" {
		latest.Status = models.RecordingStatusCompleted
		latest.Error = ""
	} else {
		if lastErrMsg == "" {
			lastErrMsg = "recording ended without writing media data"
		}
		latest.Status = models.RecordingStatusFailed
		latest.Error = truncateRecordingError(lastErrMsg)
	}
	log.Printf("[recordings] recording finished id=%s status=%s attempts=%d bytes=%d error=%q",
		latest.ID, latest.Status, attempt, latest.OutputSizeBytes, latest.Error)
	if err := s.repo.Update(context.Background(), latest); err != nil {
		log.Printf("[recordings] finalize recording update failed: %v", err)
	} else {
		if latest.Status == models.RecordingStatusCompleted {
			s.queueComskip(latest.ID)
		}
		s.wakeRetention()
	}
}

// Appending a new MPEG-TS muxer output after a reconnect resets its PTS/DTS.
// Remux the completed file so players see one continuous seekable timeline.
func remuxRecordingTimestamps(ffmpegPath, path string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".recording-remux-*.ts")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	defer os.Remove(tmpPath)

	cmd := execCommandContext(context.Background(), ffmpegPath,
		"-nostdin", "-loglevel", "error", "-y",
		"-i", path, "-map", "0", "-c", "copy",
		"-mpegts_flags", "+resend_headers", "-f", "mpegts", tmpPath,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, truncateRecordingError(stderr.String()))
	}
	info, err := os.Stat(tmpPath)
	if err != nil || info.Size() == 0 {
		return fmt.Errorf("remux produced no media data")
	}
	return os.Rename(tmpPath, path)
}

// recordingAttemptResult describes how one ffmpeg capture attempt ended.
type recordingAttemptResult struct {
	// stoppedAtSchedule is true when the recorder itself stopped ffmpeg at the
	// scheduled wall-clock stop time, i.e. the attempt ran to completion, or when
	// that time passed before ffmpeg started (nothing written then).
	stoppedAtSchedule bool
	written           int64
	err               error
	errMsg            string
	// mapsMatchedNothing: FFmpeg found no stream for the -map arguments.
	mapsMatchedNothing bool
	// content: what the attempt recorded (FFmpeg's -progress), for recordings that follow it.
	content time.Duration
	// reachedContent: a backfilled attempt whose content reached the stop time.
	reachedContent bool
	jumped         bool // content timestamps jumped: content is what it ran, and it carries on live
}
