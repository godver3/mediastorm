package handlers

import (
	"fmt"
	"log"
	"time"
)

func (run *liveTranscodeRun) runLiveFFmpeg() (done bool) {

	// Capture stderr for logging
	stderr, err := run.cmd.StderrPipe()
	if err != nil {
		run.ret0 = fmt.Errorf("create stderr pipe: %w", err)
		return true
	}

	run.session.mu.Lock()
	if run.session.Stopped {
		// Cleaned up while this run was prepared: CleanupSession found no process to kill.
		run.session.mu.Unlock()
		log.Printf("[hls] live session %s: FFmpeg start skipped because the session was stopped", run.session.ID)
		run.ret0 = nil
		return true
	}
	run.session.FFmpegCmd = run.cmd
	startErr := run.cmd.Start()
	pid := 0
	if startErr == nil {
		pid = run.cmd.Process.Pid
		run.session.FFmpegPID = pid
	}
	// A switch to the encode (ForceLiveVideoEncode) that came after this run read its decision
	// found no process to stop: stop this one. An encoding run after a switch is where the
	// playlist starts again (the copied segments before it leave).
	switchedMeanwhile := startErr == nil && run.webCopyTarget && run.copyVideo && !run.noVideoEncode && run.session.webVideoCopyDecided && !run.session.webVideoCopy
	run.session.liveRunCopiedWeb = startErr == nil && run.webCopyTarget && run.copyVideo
	if startErr == nil && run.webCopyTarget && !run.copyVideo && run.session.webEncodePending {
		run.session.liveEncodedFrom, run.session.webEncodePending = run.startNumber, false
	}
	run.session.mu.Unlock()

	if startErr != nil {
		run.ret0 = fmt.Errorf("start ffmpeg: %w", startErr)
		return true
	}
	if switchedMeanwhile {
		log.Printf("[hls] live session %s: switched to the encode while starting; rebuilding", run.session.ID)
		run.session.withdrawLiveBacklog()
		_ = run.cmd.Process.Kill()
	}

	log.Printf("[hls] live session %s: FFmpeg started (PID=%d)", run.session.ID, pid)

	run.session.mu.Lock()
	if run.session.liveDamage == nil {
		run.session.liveDamage = newLiveUpstreamDamage()
	}
	damage := run.session.liveDamage
	run.session.mu.Unlock()

	// Log stderr in background
	go func() {
		buf := make([]byte, 4096)
		var layout liveLayoutWatch
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				log.Printf("[hls] live session %s: FFmpeg: %s", run.session.ID, text)
				damage.observe(run.session.ID, text, time.Now())
				// See hls_live_layout.go: a late audio/video stream is one FFmpeg will never map.
				// Only stitched HLS sources splice in differently muxed segments; a plain MPEG-TS
				// channel that adds a track late is left alone rather than cycled.
				layoutChanged := run.hlsInput && layout.observe(text)
				if run.hlsInput && layout.takeDataStream() {
					// Restarts only if the output then stalls (liveLayoutStallRestartDue).
					run.session.liveLayout.noteDataStream(time.Now())
				}
				if layoutChanged {
					if run.session.liveLayout.claim(time.Now()) {
						log.Printf("[hls] live session %s: input stream layout changed; restarting FFmpeg to map the new streams", run.session.ID)
						if run.cmd.Process != nil {
							_ = run.cmd.Process.Kill()
						}
					} else {
						log.Printf("[hls] live session %s: input stream layout changed again; restart cap (%d in %v) reached, continuing",
							run.session.ID, liveLayoutRestartLimit, liveRestartWindow)
					}
				}
			}
			if err != nil {
				break
			}
		}
	}()

	// Closed when this FFmpeg run ends, so every watcher below dies with the process it was started
	// for. Without it a restart leaves the previous run's goroutines polling: they hold a dead `cmd`,
	// and the idle one would still set IdleTimeoutTriggered — a flag the supervisor reads to decide
	// the session was stopped deliberately, which would strand a channel the viewer is watching.
	processDone := make(chan struct{})

	// Start idle timeout goroutine - kills FFmpeg if no segments requested for hlsIdleTimeout
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-run.ctx.Done():
				return
			case <-processDone:
				return
			case <-ticker.C:
				// A paused timeshift player fetches nothing, so its window is pruned here too.
				run.m.pruneTimeshiftSegments(run.session)
				run.session.mu.RLock()
				lastRequest := run.session.LastSegmentRequest
				segmentCount := run.session.SegmentRequestCount
				idleLimit := liveIdleTimeout(run.session)
				run.session.mu.RUnlock()

				idleTime := time.Since(lastRequest)

				// Startup timeout: if no segment requests after 30s, kill FFmpeg
				// (Live sessions don't use prequeue, so always apply startup timeout)
				if segmentCount == 0 && idleTime > hlsStartupTimeout {
					log.Printf("[hls] live session %s: STARTUP_TIMEOUT - no segment requests after %v",
						run.session.ID, idleTime)
					run.session.mu.Lock()
					run.session.IdleTimeoutTriggered = true
					run.session.mu.Unlock()
					if run.cmd.Process != nil {
						_ = run.cmd.Process.Kill()
					}
					return
				}

				// Idle timeout: if no segment requests for hlsIdleTimeout after playback started
				if segmentCount > 0 && idleTime > idleLimit {
					log.Printf("[hls] live session %s: IDLE_TIMEOUT - no requests for %v (%d segments served)",
						run.session.ID, idleTime, segmentCount)
					run.session.mu.Lock()
					run.session.IdleTimeoutTriggered = true
					run.session.mu.Unlock()
					if run.cmd.Process != nil {
						_ = run.cmd.Process.Kill()
					}
					return
				}
			}
		}
	}()

	// Starvation watchdog. A provider that closes its connection leaves FFmpeg alive and reconnecting
	// while its output falls behind realtime: segments arrive every 7-16s instead of every 2, and a
	// player at the live edge drains its buffer and freezes. FFmpeg never exits, so nothing else here
	// notices. Killing it hands the session to the supervisor, which rebuilds it in place.
	//
	// Only while somebody is actually watching: a session nobody has requested a segment from yet is
	// the startup timeout's business, and one nobody is reading any more is the idle timeout's.
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		lastSeen := nextLiveSegmentNumber(run.session.OutputDir)
		lastProgress := time.Now()
		for {
			select {
			case <-run.ctx.Done():
				return
			case <-idleDone:
				return
			case <-processDone:
				return
			case <-ticker.C:
				run.session.mu.RLock()
				consumed := run.session.SegmentRequestCount > 0
				run.session.mu.RUnlock()
				if !consumed {
					lastProgress = time.Now()
					continue
				}
				if current := nextLiveSegmentNumber(run.session.OutputDir); current != lastSeen {
					lastSeen = current
					lastProgress = time.Now()
					continue
				}
				// A late data stream followed by silence is an ad break FFmpeg cannot follow
				// (hls_live_layout.go): restart now, as a layout change, not after the full budget.
				if run.hlsInput && liveLayoutStallRestartDue(run.session.liveLayout.lastDataStream(), lastProgress, time.Now()) {
					if run.session.liveLayout.claim(time.Now()) {
						log.Printf("[hls] live session %s: no new segment for %v after a new input data stream; restarting FFmpeg to map the new streams",
							run.session.ID, time.Since(lastProgress).Round(time.Second))
						if run.cmd.Process != nil {
							_ = run.cmd.Process.Kill()
						}
						return
					}
				}
				stallTimeout := liveStallTimeout(run.session.OutputDir, run.masterInput)
				if time.Since(lastProgress) < stallTimeout {
					continue
				}
				// A master-playlist stall is the ad-break freeze, not a failing provider: restart as a
				// layout change so a multi-ad break does not spend the failure budget.
				if run.masterInput && run.session.liveLayout.claim(time.Now()) {
					log.Printf("[hls] live session %s: STARVED reading the master playlist - no new segment for %v (budget=%v), restarting FFmpeg",
						run.session.ID, time.Since(lastProgress).Round(time.Second), stallTimeout)
					if run.cmd.Process != nil {
						_ = run.cmd.Process.Kill()
					}
					return
				}
				log.Printf("[hls] live session %s: STARVED - no new segment for %v (budget=%v), restarting FFmpeg",
					run.session.ID, time.Since(lastProgress), stallTimeout)
				if run.cmd.Process != nil {
					_ = run.cmd.Process.Kill()
				}
				return
			}
		}
	}()

	// Wait for FFmpeg to complete
	err = run.cmd.Wait()
	// Retires this run's watchers before anything returns, including the error paths below: a
	// restart starts its own, and two generations polling one session is how a stale one ends up
	// killing a healthy process or flagging a deliberate stop that never happened.
	close(processDone)
	if err != nil {
		if run.ctx.Err() != nil {
			log.Printf("[hls] live session %s: FFmpeg stopped (context cancelled)", run.session.ID)
			run.ret0 = nil
			return true
		}
		run.ret0 = fmt.Errorf("ffmpeg exited with error: %w", err)
		return true
	}

	log.Printf("[hls] live session %s: FFmpeg completed normally", run.session.ID)
	run.ret0 = nil
	return true
}
