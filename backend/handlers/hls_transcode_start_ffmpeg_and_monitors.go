package handlers

import (
	"log"
	"os"
	"runtime"
	"strings"
	"time"
)

func (tr *transcodeRun) startFFmpegAndMonitors() {

	// Channel to signal input stream errors (usenet disconnections, broken pipe, etc.)
	inputErrorCh := make(chan struct{}, 1)
	tr.inputErrorDetected = false

	// Log FFmpeg errors with timing
	go func() {
		buf := make([]byte, 4096)
		lastLog := time.Now()
		dvErrorCount := 0
		hdrMetadataErrorCount := 0
		inputErrorCount := 0
		for {
			n, err := tr.stderr.Read(buf)
			if n > 0 {
				msg := string(buf[:n])
				log.Printf("[hls] session %s ffmpeg stderr (t+%.1fs): %s",
					tr.session.ID, time.Since(tr.startTime).Seconds(), msg)

				// Detect Dolby Vision RPU parsing errors
				// These indicate malformed DV metadata that we should fall back from
				if tr.session.HasDV && !tr.session.DVDisabled {
					if strings.Contains(msg, "dovi_rpu") && strings.Contains(msg, "Failed") {
						dvErrorCount++
						// Signal after seeing multiple errors to avoid false positives
						if dvErrorCount >= 3 {
							select {
							case tr.dvErrorCh <- struct{}{}:
								log.Printf("[hls] session %s: detected persistent DV metadata parsing errors, will restart without DV", tr.session.ID)
							default:
								// Already signaled
							}
						}
					}
				}

				// Detect hevc_metadata bitstream filter errors
				// These occur when streams have malformed SEI data (missing SPS, corrupt NAL units)
				tr.session.mu.RLock()
				hdrMetadataAlreadyDisabled := tr.session.HDRMetadataDisabled
				tr.session.mu.RUnlock()
				if !hdrMetadataAlreadyDisabled {
					if strings.Contains(msg, "hevc_metadata") && strings.Contains(msg, "Failed") {
						hdrMetadataErrorCount++
						// Signal after seeing multiple errors to avoid false positives
						if hdrMetadataErrorCount >= 3 {
							select {
							case tr.hdrMetadataErrorCh <- struct{}{}:
								log.Printf("[hls] session %s: detected persistent hevc_metadata errors (malformed SEI data), will restart without HDR signaling filter", tr.session.ID)
							default:
								// Already signaled
							}
						}
					}
				}

				// Detect output directory missing errors (unexplained directory deletion)
				// This helps debug the mysterious directory deletion issue
				if strings.Contains(msg, "No such file or directory") && strings.Contains(msg, tr.session.OutputDir) {
					log.Printf("[hls] CRITICAL: session %s output directory appears to be missing! dir=%s", tr.session.ID, tr.session.OutputDir)
					// Check if directory actually exists
					if _, statErr := os.Stat(tr.session.OutputDir); os.IsNotExist(statErr) {
						log.Printf("[hls] CONFIRMED: session %s output directory was deleted by external process! dir=%s", tr.session.ID, tr.session.OutputDir)
					}
				}

				// Detect bitstream filter errors (vost/copy errors)
				// These indicate the source stream has malformed data that can't be processed
				// This is a FATAL error - the stream is fundamentally broken and recovery won't help
				isBitstreamError := strings.Contains(msg, "Error applying bitstream filters")
				if isBitstreamError {
					tr.session.mu.Lock()
					tr.session.BitstreamErrors++
					bitstreamCount := tr.session.BitstreamErrors
					alreadyFatal := tr.session.FatalError != ""
					tr.session.mu.Unlock()

					// Mark as fatal after seeing just 3 bitstream errors - this indicates
					// the stream data itself is corrupted, not a transient issue
					if !alreadyFatal && bitstreamCount >= 3 {
						tr.session.mu.Lock()
						tr.session.FatalError = "Stream contains malformed video data that cannot be processed"
						tr.session.FatalErrorTime = time.Now()
						tr.session.mu.Unlock()
						log.Printf("[hls] session %s: FATAL_ERROR - bitstream filter errors indicate corrupted stream data (count: %d)",
							tr.session.ID, bitstreamCount)

						// Kill FFmpeg - no point continuing with a broken stream
						if tr.cmd.Process != nil {
							log.Printf("[hls] session %s: killing FFmpeg due to fatal bitstream error", tr.session.ID)
							_ = tr.cmd.Process.Kill()
						}
					}
				}

				// Detect input stream errors (usenet disconnections, HTTP failures, etc.)
				// These indicate the source stream was interrupted and we should try to recover
				// IMPORTANT: Do NOT treat bitstream filter errors as input errors - they are fatal
				tr.session.mu.RLock()
				inputErrorAlreadyDetected := tr.session.InputErrorDetected
				recoveryAttempts := tr.session.RecoveryAttempts
				tr.session.mu.RUnlock()
				// A follow run reads a local file; its only "input error" is the
				// deliberate stall timeout, which must end the run cleanly rather
				// than kill it for a usenet-style recovery restart.
				if !tr.followInput && !inputErrorAlreadyDetected && recoveryAttempts < hlsMaxRecoveryAttempts && !isBitstreamError {
					// Check for various input error patterns (both pipe/usenet and HTTP/debrid)
					// Note: "Invalid data found when processing input" alone could be bitstream errors,
					// so we only match it when NOT preceded by "Error applying bitstream filters"
					isInputError := strings.Contains(msg, "pipe:") && (strings.Contains(msg, "Invalid") || strings.Contains(msg, "Error") || strings.Contains(msg, "end of file")) ||
						(strings.Contains(msg, "Invalid data found when processing input") && !strings.Contains(msg, "bitstream")) ||
						strings.Contains(msg, "Error while decoding stream") ||
						strings.Contains(msg, "av_read_frame") ||
						strings.Contains(msg, "I/O error") ||
						strings.Contains(msg, "Input/output error") ||
						strings.Contains(msg, "Connection reset") ||
						strings.Contains(msg, "Broken pipe") ||
						(strings.Contains(msg, "end of file") && !strings.Contains(msg, "Discarding")) ||
						// HTTP-specific errors (for debrid direct URLs)
						strings.Contains(msg, "HTTP error") ||
						strings.Contains(msg, "Server returned") ||
						strings.Contains(msg, "Connection refused") ||
						strings.Contains(msg, "Connection timed out") ||
						strings.Contains(msg, "Operation timed out") ||
						strings.Contains(msg, "Failed to connect")

					if isInputError {
						inputErrorCount++
						// Signal after seeing the error (no need for multiple, input errors are definitive)
						if inputErrorCount >= 1 {
							select {
							case inputErrorCh <- struct{}{}:
								log.Printf("[hls] session %s: detected input stream error, will attempt recovery (attempt %d/%d)", tr.session.ID, recoveryAttempts+1, hlsMaxRecoveryAttempts)
							default:
								// Already signaled
							}
						}
					}
				}

				// Track if this is progress info (frame=, fps=, etc.)
				if strings.Contains(msg, "frame=") || strings.Contains(msg, "fps=") {
					if time.Since(lastLog) > 5*time.Second {
						log.Printf("[hls] session %s: FFmpeg still processing (PID=%d, elapsed=%v)",
							tr.session.ID, tr.cmd.Process.Pid, time.Since(tr.startTime))
						lastLog = time.Now()
					}
				}
			}
			if err != nil {
				break
			}
		}
	}()

	// Monitor for DV errors and kill FFmpeg if detected
	go func() {
		select {
		case <-tr.dvErrorCh:
			tr.dvErrorDetected = true
			tr.session.mu.Lock()
			tr.session.DVDisabled = true
			tr.session.mu.Unlock()
			log.Printf("[hls] session %s: killing FFmpeg due to DV metadata errors", tr.session.ID)
			if tr.cmd.Process != nil {
				_ = tr.cmd.Process.Kill()
			}
		case <-tr.ctx.Done():
			// Context cancelled, no action needed
		}
	}()

	// Monitor for hevc_metadata errors and kill FFmpeg if detected
	go func() {
		select {
		case <-tr.hdrMetadataErrorCh:
			tr.hdrMetadataErrorDetected = true
			tr.session.mu.Lock()
			tr.session.HDRMetadataDisabled = true
			tr.session.mu.Unlock()
			log.Printf("[hls] session %s: killing FFmpeg due to hevc_metadata errors (malformed SEI)", tr.session.ID)
			if tr.cmd.Process != nil {
				_ = tr.cmd.Process.Kill()
			}
		case <-tr.ctx.Done():
			// Context cancelled, no action needed
		}
	}()

	// Monitor for input stream errors and kill FFmpeg for recovery
	go func() {
		select {
		case <-inputErrorCh:
			tr.inputErrorDetected = true
			tr.session.mu.Lock()
			tr.session.InputErrorDetected = true
			tr.session.mu.Unlock()
			log.Printf("[hls] session %s: killing FFmpeg due to input stream error (will attempt recovery)", tr.session.ID)
			if tr.cmd.Process != nil {
				_ = tr.cmd.Process.Kill()
			}
		case <-tr.ctx.Done():
			// Context cancelled, no action needed
		}
	}()

	// Start a goroutine to periodically log performance metrics
	tr.perfDone = make(chan struct{})
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				tr.session.mu.RLock()
				pid := tr.session.FFmpegPID
				bytesStreamed := tr.session.BytesStreamed
				segmentsCreated := tr.session.SegmentsCreated
				tr.session.mu.RUnlock()

				elapsed := time.Since(tr.startTime)
				var memStats runtime.MemStats
				runtime.ReadMemStats(&memStats)

				log.Printf("[hls] session %s: PERF_CHECK elapsed=%v goroutines=%d memory_alloc=%d MB segments=%d bytes=%d pid=%d",
					tr.session.ID, elapsed, runtime.NumGoroutine(), memStats.Alloc/1024/1024,
					segmentsCreated, bytesStreamed, pid)

				// Try to read /proc/{pid}/stat for CPU usage if available
				if pid > 0 {
					tr.m.logProcessCPU(tr.session.ID, pid)
				}

			case <-tr.perfDone:
				return
			}
		}
	}()

	// Start idle timeout monitoring goroutine
	tr.idleTimeout = hlsIdleTimeout
	if tr.followInput {
		tr.idleTimeout = hlsGrowingIdleTimeout
	}
	tr.idleDone = make(chan struct{})
}
