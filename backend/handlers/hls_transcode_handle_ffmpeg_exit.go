package handlers

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

func (tr *transcodeRun) handleFFmpegExit() (done bool) {

	if tr.hdrMetadataErrorDetected && tr.hdrMetadataWasDisabled {
		log.Printf("[hls] session %s: FFmpeg was killed due to hevc_metadata errors after %v, restarting without HDR signaling filter", tr.session.ID, tr.completionTime)

		// Clean up the output directory for fresh start
		tr.m.resetOutputForFilterRestart(tr.session)

		// Reset session state for restart
		tr.session.mu.Lock()
		tr.session.FFmpegCmd = nil
		tr.session.FFmpegPID = 0
		tr.session.Completed = false
		tr.session.FinalSegmentCount = -1 // Reset since we're restarting transcoding
		tr.session.SegmentsCreated = 0
		tr.session.BytesStreamed = 0
		tr.session.SegmentRequestCount = 0
		tr.session.CreatedAt = time.Now() // Reset so startup timeout doesn't immediately fire
		tr.session.LastSegmentRequest = time.Now()
		tr.session.mu.Unlock()

		// Restart transcoding - HDRMetadataDisabled is already set to true
		log.Printf("[hls] session %s: restarting transcoding without hevc_metadata filter (stream will still play, but may lack proper HDR color signaling)", tr.session.ID)
		tr.ret0 = tr.m.startTranscoding(tr.ctx, tr.session, tr.forceAAC)
		return true
	}

	// Check if we killed FFmpeg due to input stream errors (usenet disconnect) - attempt recovery
	tr.session.mu.RLock()
	inputWasErrored := tr.session.InputErrorDetected
	recoveryAttempts := tr.session.RecoveryAttempts
	cachedForceAAC := tr.session.forceAAC
	tr.session.mu.RUnlock()

	// A piped source that is gone was tried often enough already.
	if tr.inputErrorDetected && inputWasErrored && !tr.sourceGone() && recoveryAttempts < hlsMaxRecoveryAttempts {
		// Find the highest segment number to calculate where to resume
		highestSegment := tr.m.findHighestSegmentNumber(tr.session)
		if highestSegment < 0 {
			highestSegment = 0
		}

		// Calculate new transcoding offset based on segments already created
		// Each segment is hlsSegmentDuration seconds
		// Use TranscodingOffset as base (not StartOffset) - StartOffset is the original user position
		newTranscodingOffset, resumeSegment := tr.m.recoveryResumePoint(tr.session, highestSegment)

		// Don't exceed the total duration
		if tr.session.Duration > 0 && newTranscodingOffset >= tr.session.Duration {
			log.Printf("[hls] session %s: input error recovery would exceed duration (offset %.2f >= duration %.2f), marking complete",
				tr.session.ID, newTranscodingOffset, tr.session.Duration)
			tr.session.mu.Lock()
			tr.session.Completed = true
			tr.session.mu.Unlock()
			tr.ret0 = nil
			return true
		}

		log.Printf("[hls] session %s: input error recovery - highest segment=%d, new transcoding offset=%.2fs (was %.2fs), attempt %d/%d",
			tr.session.ID, highestSegment, newTranscodingOffset, tr.session.TranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)

		// DON'T clean up existing segments - we want to keep them for seamless playback
		// Only remove the potentially incomplete last segment and playlist (will be regenerated)
		// Actually, let's keep everything and let FFmpeg overwrite the playlist
		// The existing segments are still valid and can be served

		// Reset session state for restart, but keep track of progress
		// NOTE: We update TranscodingOffset, NOT StartOffset - StartOffset is the original user position
		tr.session.mu.Lock()
		tr.session.FFmpegCmd = nil
		tr.session.FFmpegPID = 0
		tr.session.Completed = false
		tr.session.InputErrorDetected = false // Reset so we can detect new errors
		tr.session.RecoveryAttempts++
		tr.session.TranscodingOffset = newTranscodingOffset // Update transcoding offset to resume position
		if resumeSegment >= 0 {
			tr.session.SegmentStartNumber = resumeSegment
		}
		tr.session.CreatedAt = time.Now() // Reset so startup timeout doesn't immediately fire
		tr.session.LastSegmentRequest = time.Now()
		// Keep SegmentsCreated, BytesStreamed, SegmentRequestCount as-is for tracking
		tr.session.mu.Unlock()

		// Create a new background context for the restart (old context may be cancelled)
		newCtx, newCancel := context.WithCancel(context.Background())
		tr.session.mu.Lock()
		tr.session.Cancel = newCancel
		tr.session.mu.Unlock()

		// Brief delay before reconnecting to allow usenet connection to stabilize
		log.Printf("[hls] session %s: waiting 2 seconds before recovery restart", tr.session.ID)
		time.Sleep(2 * time.Second)

		// Restart transcoding from the new offset
		// Subtitles will be re-extracted from TranscodingOffset (same as seek behavior)
		log.Printf("[hls] session %s: restarting transcoding from %.2fs after input error (recovery attempt %d/%d)",
			tr.session.ID, newTranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)
		tr.ret0 = tr.m.startTranscoding(newCtx, tr.session, cachedForceAAC)
		return true
	}

	// Calculate expected vs actual segments for debugging
	// Use TranscodingOffset since that's where FFmpeg started from
	highestSegment := tr.m.findHighestSegmentNumber(tr.session)
	expectedDuration := tr.session.Duration - tr.session.TranscodingOffset
	expectedSegments := 0
	if expectedDuration > 0 {
		expectedSegments = int(expectedDuration / hlsSegmentDuration)
	}
	if tr.stableCopyMode {
		expectedSegments = len(tr.session.copyStarts())
	}
	actualSegments := highestSegment + 1
	completionPercent := 0.0
	if expectedSegments > 0 {
		completionPercent = float64(actualSegments) / float64(expectedSegments) * 100
	}

	tr.session.mu.RLock()
	idleTriggered := tr.session.IdleTimeoutTriggered
	hardwareFallbackAttempted := tr.session.HardwareFallbackAttempted
	tr.session.mu.RUnlock()

	// A tiny probe can succeed while the real graph fails because of source
	// dimensions/pixel format, device loss, or exhausted driver sessions. If
	// hardware fails before producing any media, retry this session once with a
	// fully software encode/tone-map plan and temporarily quarantine the
	// hardware choice for subsequent sessions.
	if tr.useWebEncodePlan && shouldFallbackHardwareEncode(
		tr.err, tr.ctx.Err(), idleTriggered, inputWasErrored || tr.sourceGone(), tr.webEncodePlan, actualSegments, hardwareFallbackAttempted,
	) {
		log.Printf("[hls] session %s: hardware encoder %s failed before producing a segment; retrying with software encoding",
			tr.session.ID, tr.webEncodePlan.Kind)
		tr.m.markHWAccelFailed(tr.webEncodePlan.Kind)
		files, _ := filepath.Glob(filepath.Join(tr.session.OutputDir, "*"))
		for _, file := range files {
			_ = os.Remove(file)
		}
		tr.session.mu.Lock()
		tr.session.FFmpegCmd = nil
		tr.session.FFmpegPID = 0
		tr.session.Completed = false
		tr.session.FinalSegmentCount = -1
		tr.session.SegmentsCreated = 0
		tr.session.TonemappedToSDR = false
		tr.session.HardwareFallbackAttempted = true
		tr.session.forceSoftwareEncode = true
		tr.session.CreatedAt = time.Now()
		tr.session.LastSegmentRequest = time.Now()
		tr.session.mu.Unlock()
		tr.ret0 = tr.m.startTranscoding(tr.ctx, tr.session, cachedForceAAC)
		return true
	}

	tr.session.mu.Lock()
	tr.session.Completed = true
	tr.session.FinalSegmentCount = highestSegment // Track actual highest segment created
	tr.session.mu.Unlock()

	if tr.followInput && tr.stableCopyMode {
		// The copy timeline settles from its own index, not from what this
		// run segmented.
		tr.m.extendGrowingCopy(context.Background(), tr.session, true)
	} else if tr.followInput {
		tr.m.settleGrowingRun(tr.session)
	}

	if tr.err != nil && tr.ctx.Err() == nil && !idleTriggered {
		log.Printf("[hls] session %s: FFmpeg failed after %v: %v", tr.session.ID, tr.completionTime, tr.err)
		tr.ret0 = fmt.Errorf("ffmpeg wait: %w", tr.err)
		return true
	}

	// Detailed completion logging
	log.Printf("[hls] session %s: TRANSCODING_COMPLETE - duration=%.2fs transcodingOffset=%.2fs expectedDuration=%.2fs",
		tr.session.ID, tr.session.Duration, tr.session.TranscodingOffset, expectedDuration)
	log.Printf("[hls] session %s: TRANSCODING_COMPLETE - expectedSegments=%d actualSegments=%d (highest=%d) completion=%.1f%%",
		tr.session.ID, expectedSegments, actualSegments, highestSegment, completionPercent)

	// Check if this completion was due to a user-initiated seek (skip recovery)
	tr.session.mu.RLock()
	seekInProgress := tr.session.SeekInProgress
	tr.session.mu.RUnlock()

	if seekInProgress {
		log.Printf("[hls] session %s: transcoding cancelled for user seek, skipping recovery",
			tr.session.ID)
		tr.ret0 = nil
		return true
	}

	if idleTriggered {
		log.Printf("[hls] session %s: transcoding stopped due to IDLE_TIMEOUT after %v (bytes streamed: %d, segments: %d)",
			tr.session.ID, tr.completionTime, tr.session.BytesStreamed, tr.session.SegmentsCreated)
	} else if completionPercent < 95 && expectedSegments > 0 && (tr.err != nil || tr.inputErrorDetected) {
		// Only trigger premature completion recovery if there was actual evidence of failure:
		// - FFmpeg exited with non-zero code (err != nil), OR
		// - Input errors were detected (connection issues, etc.)
		// If FFmpeg exited cleanly (code 0) with no errors, the metadata duration was likely wrong
		// and we should trust that FFmpeg processed the complete file.
		log.Printf("[hls] session %s: PREMATURE_COMPLETION at %.1f%% (expected %d segments, got %d)",
			tr.session.ID, completionPercent, expectedSegments, actualSegments)

		// Attempt recovery if we haven't exhausted retries
		if recoveryAttempts < hlsMaxRecoveryAttempts {
			// Calculate new transcoding offset based on segments already created
			// Use TranscodingOffset (not StartOffset) as base - StartOffset is the original user position
			newTranscodingOffset, resumeSegment := tr.m.recoveryResumePoint(tr.session, highestSegment)

			// Don't exceed the total duration
			if tr.session.Duration > 0 && newTranscodingOffset >= tr.session.Duration {
				log.Printf("[hls] session %s: premature completion recovery would exceed duration (offset %.2f >= duration %.2f), marking complete",
					tr.session.ID, newTranscodingOffset, tr.session.Duration)
				tr.ret0 = nil
				return true
			}

			log.Printf("[hls] session %s: premature completion recovery - highest segment=%d, new transcoding offset=%.2fs (was %.2fs), attempt %d/%d",
				tr.session.ID, highestSegment, newTranscodingOffset, tr.session.TranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)

			// Reset session state for restart
			// NOTE: We update TranscodingOffset, NOT StartOffset - StartOffset is the original user position
			// and must remain unchanged so the frontend displays correct times
			tr.session.mu.Lock()
			tr.session.FFmpegCmd = nil
			tr.session.FFmpegPID = 0
			tr.session.Completed = false
			tr.session.RecoveryAttempts++
			tr.session.TranscodingOffset = newTranscodingOffset
			if resumeSegment >= 0 {
				tr.session.SegmentStartNumber = resumeSegment
			}
			tr.session.CreatedAt = time.Now()
			tr.session.LastSegmentRequest = time.Now()
			tr.session.mu.Unlock()

			// Create a new background context for the restart
			newCtx, newCancel := context.WithCancel(context.Background())
			tr.session.mu.Lock()
			tr.session.Cancel = newCancel
			tr.session.mu.Unlock()

			// Brief delay before reconnecting
			log.Printf("[hls] session %s: waiting 2 seconds before recovery restart", tr.session.ID)
			time.Sleep(2 * time.Second)

			// Restart transcoding from the new offset
			// Subtitles will be re-extracted from TranscodingOffset (same as seek behavior)
			log.Printf("[hls] session %s: restarting transcoding from %.2fs after premature completion (recovery attempt %d/%d)",
				tr.session.ID, newTranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)
			tr.ret0 = tr.m.startTranscoding(newCtx, tr.session, cachedForceAAC)
			return true
		}
		log.Printf("[hls] session %s: premature completion recovery exhausted (%d/%d attempts)",
			tr.session.ID, recoveryAttempts, hlsMaxRecoveryAttempts)
		tr.session.noteRecoveryExhausted()
	} else if completionPercent < 95 && expectedSegments > 0 {
		// Segment count mismatch but FFmpeg exited cleanly - likely incorrect metadata duration
		log.Printf("[hls] session %s: transcoding completed in %v with segment mismatch (%.1f%% - expected %d segments, got %d) - FFmpeg exited cleanly so metadata duration was likely incorrect",
			tr.session.ID, tr.completionTime, completionPercent, expectedSegments, actualSegments)
	} else {
		log.Printf("[hls] session %s: transcoding completed successfully in %v (bytes streamed: %d, segments: %d)",
			tr.session.ID, tr.completionTime, tr.session.BytesStreamed, tr.session.SegmentsCreated)
	}
	tr.ret0 = nil
	return true
}
