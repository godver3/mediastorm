package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"novastream/services/streaming"
)

func (h *VideoHandler) streamWithTransmuxProvider(w http.ResponseWriter, r *http.Request, cleanPath string, forceAAC bool, override bool, container transmuxContainer) (bool, error) {
	if !h.transmux && !override {
		return false, errors.New("transmux disabled")
	}

	if h.streamer == nil {
		return false, fmt.Errorf("stream provider not configured")
	}

	if h.ffmpegPath == "" {
		return false, errors.New("ffmpeg path is not configured")
	}

	// Keep the transmux alive for the full playback session. CommandContext and
	// the provider both stop when the downstream request is cancelled.
	ctx := r.Context()

	if r.Method == http.MethodHead {
		h.writeCommonHeaders(w)
		w.Header().Set("Content-Type", container.contentType())
		w.Header().Set("Accept-Ranges", "none")
		if container == outputMpegTs {
			// DLNA renderers abort when the server never confirms the transfer
			// mode they asked for. Accept-Ranges stays "none": the transcode is
			// progressive and cannot answer a byte-seek.
			writeDlnaMpegTsHeaders(w, r)
		}

		if h.ffprobePath != "" {
			if meta, err := h.runFFProbeFromProvider(ctx, cleanPath); err == nil && meta != nil {
				if duration := parseFloat(meta.Format.Duration); duration > 0 {
					dur := fmt.Sprintf("%.3f", duration)
					w.Header().Set("X-Content-Duration", dur)
					w.Header().Set("Content-Duration", dur)
				}
			} else if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("[video] provider ffprobe duration lookup failed for %q: %v", cleanPath, err)
			}
		}

		w.WriteHeader(http.StatusOK)
		return true, nil
	}

	var (
		meta           *ffprobeOutput
		fallbackReason = "ffprobe unavailable; using legacy audio mapping"
	)

	if h.ffprobePath != "" {
		probe, err := h.runFFProbeFromProvider(ctx, cleanPath)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("[video] provider ffprobe failed for %q: %v", cleanPath, err)
			}
			fallbackReason = fmt.Sprintf("ffprobe failed: %v", err)
		} else {
			meta = probe
			fallbackReason = ""
		}

		if meta != nil && parseFloat(meta.Format.Duration) > 0 {
			fallbackReason = ""
		}
	}

	var plan transmuxPlan
	if container == outputMpegTs {
		plan = h.buildMpegTsPlan(meta, "pipe:0", fallbackReason)
		log.Printf("[video] DLNA avc-ts output path=%q duration=%.3f ffmpeg=%s", cleanPath, plan.duration, strings.Join(plan.args, " "))
	} else {
		plan = h.buildTransmuxPlan(meta, "pipe:0", forceAAC, fallbackReason)
	}

	resp, err := h.streamer.Stream(ctx, streaming.Request{Path: cleanPath, Method: http.MethodGet})
	if err != nil {
		return false, fmt.Errorf("provider stream: %w", err)
	}
	if resp.Body == nil {
		resp.Close()
		return false, fmt.Errorf("provider stream returned empty body")
	}

	pr, pw := io.Pipe()
	copyErrCh := make(chan error, 1)
	go func() {
		defer resp.Close()
		buf := make([]byte, 128*1024)
		_, copyErr := io.CopyBuffer(pw, resp.Body, buf)
		if copyErr != nil && !errors.Is(copyErr, io.EOF) && !errors.Is(copyErr, io.ErrClosedPipe) {
			copyErrCh <- copyErr
		} else {
			copyErrCh <- nil
		}
		_ = pw.Close()
	}()

	cmd := exec.CommandContext(ctx, h.ffmpegPath, plan.args...)
	cmd.Stdin = pr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = pw.CloseWithError(err)
		return false, fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = pw.CloseWithError(err)
		return false, fmt.Errorf("ffmpeg stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = pw.CloseWithError(err)
		return false, fmt.Errorf("ffmpeg start: %w", err)
	}

	var stderrTail atomic.Value
	stderrDone := make(chan struct{})
	go func() {
		if plan.container != outputMpegTs {
			// -loglevel error keeps this small; the tail explains a failed exit.
			data, _ := io.ReadAll(io.LimitReader(stderr, 64<<10))
			_, _ = io.Copy(io.Discard, stderr)
			stderrTail.Store(strings.TrimSpace(string(data)))
			close(stderrDone)
			return
		}
		defer close(stderrDone)
		// The DLNA arm is the only one that re-encodes video, so surface encoder
		// failures instead of silently serving a stream the renderer drops.
		buf := make([]byte, 4096)
		for {
			n, readErr := stderr.Read(buf)
			if n > 0 {
				if msg := strings.TrimSpace(string(buf[:n])); msg != "" {
					log.Printf("[video] DLNA avc-ts ffmpeg: %s", msg)
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	h.writeCommonHeaders(w)
	w.Header().Set("Content-Type", plan.container.contentType())
	w.Header().Set("Accept-Ranges", "none")
	if plan.container == outputMpegTs {
		writeDlnaMpegTsHeaders(w, r)
	}
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Transfer-Encoding", "chunked")
	if plan.duration > 0 {
		durationHeader := fmt.Sprintf("%.3f", plan.duration)
		w.Header().Set("X-Content-Duration", durationHeader)
		w.Header().Set("Content-Duration", durationHeader)
	}
	w.WriteHeader(http.StatusOK)
	started := true

	// Track this transmuxed stream
	accountID := h.resolveAccountID(r)
	tracker := GetStreamTracker()
	streamID, bytesCounter, activityCounter := tracker.StartStreamWithAccount(r, cleanPath, 0, 0, 0, accountID)
	defer tracker.EndStream(streamID)

	flusher, _ := w.(http.Flusher)
	var totalWritten int64
	buf := make([]byte, 256*1024) // Larger buffer for provider transmux
	flushCounter := 0
	const flushInterval = 2 // Flush every 2 writes (512KB chunks)

	for {
		// Check if context is cancelled (client disconnected)
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			_ = pw.CloseWithError(ctx.Err())
			log.Printf("[video] provider transmux cancelled path=%q total=%d reason=%v", cleanPath, totalWritten, ctx.Err())
			return started, ctx.Err()
		default:
		}

		n, readErr := stdout.Read(buf)
		if n > 0 {
			written, writeErr := w.Write(buf[:n])
			if writeErr != nil {
				_ = cmd.Process.Kill()
				_ = pw.CloseWithError(writeErr)
				if isConnectionError(writeErr) {
					log.Printf("[video] provider transmux connection lost path=%q bytes=%d total=%d err=%v", cleanPath, n, totalWritten, writeErr)
					return started, writeErr
				}
				return started, fmt.Errorf("write response: %w", writeErr)
			}
			totalWritten += int64(written)
			atomic.StoreInt64(bytesCounter, totalWritten)
			atomic.StoreInt64(activityCounter, time.Now().UnixNano())
			flushCounter++

			// Flush less frequently to improve performance
			if flusher != nil && flushCounter >= flushInterval {
				flusher.Flush()
				flushCounter = 0
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				// Final flush on EOF
				if flusher != nil {
					flusher.Flush()
				}
				break
			}
			_ = cmd.Process.Kill()
			_ = pw.CloseWithError(readErr)
			return started, fmt.Errorf("ffmpeg read: %w", readErr)
		}
	}

	if err := cmd.Wait(); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "signal") && !strings.Contains(strings.ToLower(err.Error()), "broken pipe") {
			<-stderrDone
			if tail, _ := stderrTail.Load().(string); tail != "" {
				if len(tail) > 600 {
					tail = tail[len(tail)-600:]
				}
				return started, fmt.Errorf("ffmpeg wait: %w: %s", err, tail)
			}
			return started, fmt.Errorf("ffmpeg wait: %w", err)
		}
	}

	if copyErr := <-copyErrCh; copyErr != nil && !errors.Is(copyErr, context.Canceled) && !errors.Is(copyErr, io.EOF) && !errors.Is(copyErr, io.ErrClosedPipe) {
		log.Printf("[video] provider stream copy error for %q: %v", cleanPath, copyErr)
		// FFmpeg took the break for the end of the input. Ending the response in
		// good order would make it the end of the film for the player as well.
		panic(http.ErrAbortHandler)
	}

	log.Printf("[video] provider transmux complete path=%q bytes=%d", cleanPath, totalWritten)
	return started, nil
}

// buildWebDAVURL constructs a WebDAV URL for ffprobe seekable access (usenet paths)
func (h *VideoHandler) buildWebDAVURL(cleanPath string) string {
	if isRemoteMediaProviderPath(cleanPath) {
		return ""
	}

	h.webdavMu.RLock()
	base := h.webdavBaseURL
	prefix := h.webdavPrefix
	h.webdavMu.RUnlock()

	if base == "" || prefix == "" {
		return ""
	}

	// Path should start with the webdav prefix (e.g., /webdav or /streams)
	pathToUse := cleanPath
	if !strings.HasPrefix(pathToUse, "/") {
		pathToUse = "/" + pathToUse
	}

	// If path doesn't start with prefix, prepend it
	if !strings.HasPrefix(pathToUse, prefix) {
		pathToUse = prefix + pathToUse
	}

	return base + (&url.URL{Path: pathToUse}).EscapedPath()
}

// providerOrCachedDuration returns a known duration without blocking on ffprobe
// when possible: catalog DurationProvider first, then in-memory metadata cache.
func (h *VideoHandler) providerOrCachedDuration(ctx context.Context, cleanPath string) float64 {
	if h.streamer != nil {
		if dp, ok := h.streamer.(streaming.DurationProvider); ok {
			if d, err := dp.GetDuration(ctx, cleanPath); err == nil && d > 0 {
				return d
			}
		}
	}
	if cached := h.getCachedMetadata(cleanPath); cached != nil && cached.DurationSeconds > 0 {
		return cached.DurationSeconds
	}
	return 0
}
