package handlers

import (
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"time"
)

func (tr *transcodeRun) superviseFFmpeg() (done bool) {
	go func() {
		ticker := time.NewTicker(5 * time.Second) // Check every 5 seconds
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				tr.session.mu.RLock()
				lastRequest := tr.session.LastSegmentRequest
				segmentCount := tr.session.SegmentRequestCount
				completed := tr.session.Completed
				tr.session.mu.RUnlock()

				// Don't check idle timeout if already completed
				if completed {
					return
				}

				// Don't trigger timeout if we've detected bitstream filter errors (will restart)
				tr.session.mu.RLock()
				hdrMetadataDisabled := tr.session.HDRMetadataDisabled
				dvDisabledForRestart := tr.session.DVDisabled && tr.session.HasDV
				tr.session.mu.RUnlock()
				if hdrMetadataDisabled || dvDisabledForRestart {
					// Skip timeout - error recovery will handle restart
					return
				}

				idleTime := time.Since(lastRequest)
				sessionAge := time.Since(tr.session.CreatedAt)

				// Check for startup timeout when no segments have been requested yet
				if segmentCount == 0 {
					var shouldKill bool
					var reason string

					// Check if FFmpeg has generated any segments
					highestGenerated := tr.m.findHighestSegmentNumber(tr.session)

					if highestGenerated < 0 && sessionAge > hlsStartupTimeout {
						// No segments generated after 30s - FFmpeg is truly stuck
						shouldKill = true
						reason = fmt.Sprintf("no segments generated after %v", sessionAge.Round(time.Second))
					} else if tr.session.PrequeueType == "details" && sessionAge > hlsDetailsPrequeueTimeout {
						// Details page prequeue - user opened details but didn't play within 2 min
						shouldKill = true
						reason = fmt.Sprintf("details prequeue not started after %v", sessionAge.Round(time.Second))
					}
					// Next episode prequeue: no timeout - throttle limits buffering, cleanup handles abandonment

					if shouldKill {
						log.Printf("[hls] session %s: STARTUP_TIMEOUT - %s", tr.session.ID, reason)

						tr.session.mu.Lock()
						tr.session.IdleTimeoutTriggered = true
						tr.session.mu.Unlock()

						if tr.session.Cancel != nil {
							tr.session.Cancel()
						}

						if tr.cmd != nil && tr.cmd.Process != nil {
							log.Printf("[hls] session %s: killing startup-timeout FFmpeg process (PID=%d)",
								tr.session.ID, tr.cmd.Process.Pid)
							_ = tr.cmd.Process.Kill()
						}
						return
					}
				}

				// Enforce idle timeout if we've had at least one segment request
				if segmentCount > 0 && idleTime > tr.idleTimeout {
					log.Printf("[hls] session %s: IDLE_TIMEOUT triggered after %v (last request %v ago, %d segments served)",
						tr.session.ID, tr.idleTimeout, idleTime, segmentCount)

					tr.session.mu.Lock()
					tr.session.IdleTimeoutTriggered = true
					tr.session.mu.Unlock()

					// Cancel the context to stop FFmpeg
					if tr.session.Cancel != nil {
						tr.session.Cancel()
					}

					// Kill the FFmpeg process if it's still running
					if tr.cmd != nil && tr.cmd.Process != nil {
						log.Printf("[hls] session %s: killing idle FFmpeg process (PID=%d)",
							tr.session.ID, tr.cmd.Process.Pid)
						_ = tr.cmd.Process.Kill()
					}
					return
				}

			case <-tr.idleDone:
				return
			}
		}
	}()

	// Start rate limiting goroutine to pause FFmpeg when too far ahead of player
	rateLimitDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(2 * time.Second) // Check every 2 seconds
		defer ticker.Stop()
		var lastSkipLog time.Time

		for {
			select {
			case <-ticker.C:
				tr.session.mu.RLock()
				maxRequested := tr.session.MaxSegmentRequested
				completed := tr.session.Completed
				pid := tr.session.FFmpegPID
				outputDir := tr.session.OutputDir
				// TESTING: hasDV/hasHDR unused since we always use .m4s
				_ = tr.session.HasDV
				_ = tr.session.HasHDR
				tr.session.mu.RUnlock()

				// Don't rate limit if completed or player hasn't requested any segments yet
				if completed || maxRequested < 0 || pid == 0 {
					// Log why we're skipping (every 30 seconds to avoid spam)
					if maxRequested < 0 && time.Since(lastSkipLog) > 30*time.Second {
						log.Printf("[hls] session %s: RATE_LIMIT skipped - no playback position reported (maxRequested=%d). Frontend should send ?time=<seconds> with keepalive.",
							tr.session.ID, maxRequested)
						lastSkipLog = time.Now()
					}
					continue
				}

				// Find segment files on disk (check both .m4s and .ts)
				segmentFiles, _ := filepath.Glob(filepath.Join(outputDir, "segment*.m4s"))
				if len(segmentFiles) == 0 {
					segmentFiles, _ = filepath.Glob(filepath.Join(outputDir, "segment*.ts"))
				}
				if len(segmentFiles) == 0 {
					segmentFiles, _ = filepath.Glob(filepath.Join(outputDir, "segment*.mp4"))
				}

				// Find highest segment number from filenames (not just count, since cleanup removes old ones)
				highestSegment := -1
				for _, f := range segmentFiles {
					base := filepath.Base(f)
					var segNum int
					if _, err := fmt.Sscanf(base, "segment%d", &segNum); err == nil {
						if segNum > highestSegment {
							highestSegment = segNum
						}
					}
				}

				// Segment cleanup now happens in ServeSegment after each segment is served.
				// The playlist is filtered to exclude deleted segments.

				// Skip rate limiting if no segments found yet
				if highestSegment < 0 {
					continue
				}

				// SIGSTOP/SIGCONT disabled - using throttledReader for rate limiting instead
				// The throttledReader applies backpressure on the input pipe, which is
				// smoother than pausing/resuming the ffmpeg process
				_ = highestSegment

			case <-rateLimitDone:
				// Ensure FFmpeg is resumed before exiting
				tr.session.mu.RLock()
				paused := tr.session.Paused
				pid := tr.session.FFmpegPID
				tr.session.mu.RUnlock()
				if paused && pid > 0 {
					_ = resumeProcess(pid)
					tr.session.mu.Lock()
					tr.session.Paused = false
					tr.session.mu.Unlock()
					log.Printf("[hls] session %s: resumed FFmpeg on rate limit shutdown", tr.session.ID)
				}
				return
			}
		}
	}()

	// Wait for FFmpeg to complete
	log.Printf("[hls] session %s: waiting for FFmpeg to complete", tr.session.ID)
	waitStart := time.Now()
	tr.err = tr.cmd.Wait()
	if tr.usingPipe {
		tr.err = tr.pipe.finish(tr.err)
	}
	waitDuration := time.Since(waitStart)

	// Clean up throttling proxy if we used one
	if tr.proxy != nil {
		log.Printf("[hls] session %s: closing throttling proxy", tr.session.ID)
		tr.proxy.Close()
	}

	// Log FFmpeg exit details
	exitCode := 0
	if tr.err != nil {
		if exitErr, ok := tr.err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	thisPid := tr.cmd.Process.Pid
	log.Printf("[hls] session %s: FFMPEG_EXIT - exitCode=%d waitDuration=%v err=%v ctxErr=%v pid=%d",
		tr.session.ID, exitCode, waitDuration, tr.err, tr.ctx.Err(), thisPid)

	// Signal monitoring goroutines to stop
	close(tr.perfDone)
	close(tr.idleDone)
	close(rateLimitDone)

	// Check if this FFmpeg instance is still the current one for this session
	// If not, a seek has replaced this FFmpeg with a new one - just exit quietly
	tr.session.mu.RLock()
	currentPid := tr.session.FFmpegPID
	tr.session.mu.RUnlock()
	if currentPid != thisPid {
		// Either superseded by a new FFmpeg (currentPid != 0) or reset during seek (currentPid == 0)
		log.Printf("[hls] session %s: FFmpeg (pid=%d) superseded (current pid=%d), skipping completion handling",
			tr.session.ID, thisPid, currentPid)
		tr.ret0 = nil
		return true
	}

	tr.session.mu.RLock()
	stopped := tr.session.Stopped
	tr.session.mu.RUnlock()
	if stopped {
		log.Printf("[hls] session %s: FFmpeg stopped by explicit cleanup, skipping recovery", tr.session.ID)
		tr.ret0 = nil
		return true
	}

	tr.completionTime = time.Since(tr.startTime)

	// Check if we have a fatal error (e.g., bitstream filter errors) - if so, skip ALL recovery
	tr.session.mu.RLock()
	fatalError := tr.session.FatalError
	tr.session.mu.RUnlock()

	if fatalError != "" {
		log.Printf("[hls] session %s: FFmpeg terminated with FATAL ERROR after %v: %s (no recovery possible)",
			tr.session.ID, tr.completionTime, fatalError)
		tr.session.mu.Lock()
		tr.session.Completed = true
		tr.session.mu.Unlock()
		tr.ret0 = fmt.Errorf("fatal stream error: %s", fatalError)
		return true
	}

	// Check if we killed FFmpeg due to DV errors - if so, restart without DV
	// Use session.DVDisabled (set under lock) to avoid race with the error detection goroutine
	tr.session.mu.RLock()
	dvWasDisabled := tr.session.DVDisabled
	tr.session.mu.RUnlock()

	if tr.dvErrorDetected && dvWasDisabled {
		log.Printf("[hls] session %s: FFmpeg was killed due to DV metadata errors after %v, restarting without DV processing", tr.session.ID, tr.completionTime)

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

		// Restart transcoding - DVDisabled is already set to true
		log.Printf("[hls] session %s: restarting transcoding with DV disabled (will use HDR10 base layer)", tr.session.ID)
		tr.ret0 = tr.m.startTranscoding(tr.ctx, tr.session, tr.forceAAC)
		return true
	}

	// Check if we killed FFmpeg due to hevc_metadata errors - restart without the filter
	tr.session.mu.RLock()
	tr.hdrMetadataWasDisabled = tr.session.HDRMetadataDisabled
	tr.session.mu.RUnlock()
	return false
}
