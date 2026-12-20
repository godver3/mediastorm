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

	"novastream/internal/requestsecurity"
	"novastream/internal/transcodepolicy"
)

func (h *LiveHandler) StreamChannel(w http.ResponseWriter, r *http.Request) {
	requestID := atomic.AddUint64(&liveStreamRequestSequence, 1)
	requestStartedAt := time.Now()
	requestTarget := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("target")))
	requestSourceID := strings.TrimSpace(r.URL.Query().Get("liveSourceId"))
	log.Printf("[live-request] id=%d start method=%s target=%q source=%q range=%q", requestID, r.Method, requestTarget, requestSourceID, r.Header.Get("Range"))

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "none")
		w.WriteHeader(http.StatusOK)
		log.Printf("[live-request] id=%d end mode=head status=200 elapsed=%s", requestID, time.Since(requestStartedAt).Round(time.Millisecond))
		return
	}

	if !h.transmuxEnabled {
		http.Error(w, "live transmuxing disabled", http.StatusNotImplemented)
		return
	}
	if h.ffmpegPath == "" {
		http.Error(w, "ffmpeg is not configured", http.StatusServiceUnavailable)
		return
	}

	if !requireLiveStreamProfile(w, r, h.usersSvc) {
		return
	}
	if GetStreamTracker().PlaybackBlocked(r) {
		log.Printf("[live-request] id=%d reject reason=stopped-from-dashboard", requestID)
		writeLivePlaybackStopped(w)
		return
	}
	hdHomeRunInput, err := authorizeLiveStreamURL(r, r.URL.Query().Get("url"), h.cfgManager, h)
	if err != nil {
		log.Printf("[live-request] id=%d reject reason=invalid-url elapsed=%s", requestID, time.Since(requestStartedAt).Round(time.Millisecond))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	targetURL, _ := url.Parse(strings.TrimSpace(r.URL.Query().Get("url")))
	log.Printf("[live-request] id=%d resolved upstream=%s", requestID, requestsecurity.URLForLog(targetURL.String()))

	// No overall deadline: a live stream lasts as long as the client watches, and the request
	// context ends it when the client goes. A fixed cap ended every direct stream at that mark.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// The guide's preview already streams this channel: the native player rides its provider
	// connection. Matched by the channel as asked for too, since a Stremio resource resolves to
	// a fresh URL on every tune (and joining skips that resolve).
	if !hdHomeRunInput && isNativeLiveStreamRequest(r) && !isWebLiveStreamRequest(r) {
		query := r.URL.Query()
		key := liveUpstreamShareKey(targetURL.String(), LiveTuningSettings{ProxyURL: h.resolveProxyURLForStream(r, targetURL)})
		alias := liveShareAlias(query.Get("sourceId"), query.Get("url"), query.Get("stremioStreamIndex"))
		if sub, joinedKey := sharedLiveUpstreams.JoinChannel(key, alias); sub != nil {
			defer sub.Close()
			limitTarget := h.liveTargetForStreamRequest(r, targetURL.String())
			slotID, _, _ := admitLiveConnection(h.hlsManager, h.liveRecordingResolver(), limitTarget,
				h.liveSlotEntry(r, limitTarget, joinedKey), "", true)
			defer liveDirectStreams.remove(slotID)
			log.Printf("[live-request] id=%d joined shared upstream (%d viewer(s))", requestID, sharedLiveUpstreams.Subscribers(joinedKey))
			h.relayLiveBody(w, r, joinedLiveBody(ctx, sub), "video/mp2t", targetURL, requestID, requestStartedAt)
			return
		}
	}

	var stremioRequestHeaders map[string]string
	stremioHLS := false

	// Stremio sources hand us a stream *resource* URL (.../stream/{type}/{id}.json)
	// rather than a playable URL. Resolve it to a concrete (often expiring) stream
	// URL at tune-in time before handing it to the proxy/transmux paths below.
	if isStremioStreamResourceURL(targetURL) {
		selectedIndex := parseOptionalStremioStreamIndex(r.URL.Query().Get("stremioStreamIndex"))
		resolved, err := h.resolveStremioStream(ctx, targetURL.String(), h.resolveProxyURLForStream(r, targetURL), selectedIndex)
		if err != nil {
			log.Printf("[live] failed to resolve stremio stream %q: %v", targetURL.String(), err)
			http.Error(w, "live stream unavailable", http.StatusBadGateway)
			return
		}
		stremioRequestHeaders = resolved.RequestHeaders
		stremioHLS = resolved.IsHLS
		targetURL, err = h.parseRemoteURL(ctx, resolved.URL)
		if err != nil {
			log.Printf("[live] resolved stremio stream is invalid %q: %v", resolved.URL, err)
			http.Error(w, "live stream unavailable", http.StatusBadGateway)
			return
		}
	}

	// Every direct connection holds a provider slot while it is open. A tune from
	// /api/live/hls/start arrives with the slot it reserved (liveSlot); a request
	// that comes here on its own is checked against the limit.
	{
		limitTarget := h.liveTargetForStreamRequest(r, targetURL.String())
		key := liveUpstreamShareKey(targetURL.String(), LiveTuningSettings{ProxyURL: h.resolveProxyURLForStream(r, targetURL)})
		slotID, usage, admitted := admitLiveConnection(h.hlsManager, h.liveRecordingResolver(), limitTarget,
			h.liveSlotEntry(r, limitTarget, key), r.URL.Query().Get("liveSlot"), false)
		if !admitted {
			log.Printf("[live-request] id=%d reject reason=stream-limit bucket=%s %d/%d", requestID, limitTarget.BucketKey, usage.CurrentStreams, usage.MaxStreams)
			writeLiveStreamLimitReached(w, limitTarget, usage)
			return
		}
		defer liveDirectStreams.remove(slotID)
	}

	// The native clients' engine demuxes the provider's transport stream itself, so it gets the
	// original bytes: transmuxing for it re-encoded the audio to stereo AAC (no surround, no
	// Atmos) and, on a bursty 4K channel, held the first usable bytes past the client's deadline.
	if proxyURL := h.resolveProxyURLForStream(r, targetURL); (proxyURL != "" || hdHomeRunInput || isNativeLiveStreamRequest(r)) && !isWebLiveStreamRequest(r) && !stremioHLS {
		h.proxyStreamWithHTTPClient(w, r, ctx, targetURL, proxyURL, stremioRequestHeaders, requestID, requestStartedAt, hdHomeRunInput)
		return
	}

	// When a proxy is configured we cannot let ffmpeg reach the provider
	// directly: providers commonly reject non-proxy source IPs (401) and
	// redirect .ts requests to CDN nodes that require a User-Agent. Fetch the
	// stream through the proxied Go client (which sets the User-Agent and
	// follows redirects) and pipe it into ffmpeg's stdin instead.
	//
	// Note: native requests, and non-web requests with a proxy, are already
	// handled above by proxyStreamWithHTTPClient and return early, so this only
	// applies to the transmux path.
	var proxyBody io.ReadCloser
	inputArg := targetURL.String()
	if stremioHLS {
		relay, err := startLiveHLSInputRelay(ctx, inputArg, h.resolveProxyURLForStream(r, targetURL), stremioRequestHeaders)
		if err != nil {
			http.Error(w, "failed to prepare live HLS input", http.StatusBadGateway)
			return
		}
		defer relay.Close()
		inputArg = relay.URL
		stremioRequestHeaders = nil
	}
	if hdHomeRunInput {
		proxyBody, err = openHDHomeRunStream(ctx, targetURL.String(), h.resolveProxyURLForStream(r, targetURL))
		if err != nil {
			http.Error(w, "failed to open live stream", http.StatusBadGateway)
			return
		}
		defer proxyBody.Close()
		inputArg = "pipe:0"
	} else if proxyURL := h.resolveProxyURLForStream(r, targetURL); proxyURL != "" && !stremioHLS {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
		if err != nil {
			http.Error(w, "failed to prepare live stream", http.StatusInternalServerError)
			return
		}
		req.Header.Set("User-Agent", liveStreamUserAgent)
		applyRequestHeaders(req.Header, stremioRequestHeaders)
		resp, err := h.liveStreamHTTPClient(proxyURL).Do(req)
		if err != nil {
			log.Printf("[live] proxied stream request failed for %q via %q: %v", targetURL.String(), proxyURL, err)
			http.Error(w, "failed to open proxied live stream", http.StatusBadGateway)
			return
		}
		if resp.StatusCode >= http.StatusBadRequest {
			log.Printf("[live] proxied stream returned status %d for %q via %q", resp.StatusCode, targetURL.String(), proxyURL)
			resp.Body.Close()
			http.Error(w, fmt.Sprintf("live stream returned status %d", resp.StatusCode), http.StatusBadGateway)
			return
		}
		proxyBody = resp.Body
		defer proxyBody.Close()
		inputArg = "pipe:0"
	}

	// Build FFmpeg args with optional buffering settings
	protocols := "file,http,https,pipe,tcp,tls,crypto,udp,rtp,rtmp"
	if hdHomeRunInput {
		protocols = "pipe"
	}
	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-protocol_whitelist", protocols,
	}

	// Add probesize if configured (value in MB, convert to bytes)
	if h.probeSizeMB > 0 {
		args = append(args, "-probesize", fmt.Sprintf("%d", h.probeSizeMB*1024*1024))
	}

	// Add analyzeduration if configured (value in seconds, convert to microseconds)
	if h.analyzeDurationSec > 0 {
		args = append(args, "-analyzeduration", fmt.Sprintf("%d", h.analyzeDurationSec*1000000))
	}

	// Low latency mode: reduce buffering
	if h.lowLatency {
		args = append(args, "-fflags", "+genpts+nobuffer+discardcorrupt", "-flags", "+low_delay")
	} else {
		args = append(args, "-fflags", "+genpts")
	}

	// HTTP-specific input options (User-Agent, reconnection) only apply when
	// ffmpeg reads the provider URL directly. On the proxied path the input is
	// pipe:0, and these options are rejected ("Option reconnect not found",
	// exit status 8) — the Go client already handles the User-Agent, redirects,
	// and reconnection there.
	if proxyBody == nil {
		if !hasRequestHeader(stremioRequestHeaders, "User-Agent") {
			args = append(args, "-user_agent", liveStreamUserAgent)
		}
		args = append(args,
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "3",
		)
		if headerArg := ffmpegHeadersArg(stremioRequestHeaders); headerArg != "" {
			args = append(args, "-headers", headerArg)
		}
		if stremioHLS {
			args = append(args, "-allowed_extensions", "ALL", "-allowed_segment_extensions", "ALL", "-extension_picky", "0")
			args = append(args, "-seg_max_retry", liveHLSSegmentMaxRetry)
		}
	}

	if hdHomeRunInput {
		args = append(args, "-f", "mpegts")
	}
	outputArgs, outputContentType := liveTransmuxOutput(r)
	if h.audioTranscodingDisabled() && !transcodepolicy.From(r.Context()).Audio {
		// Audio transcoding is disabled server-wide (and the Jellyfin bridge does not allow it
		// for its apps): the channel's audio is copied as it is.
		outputArgs = liveCopyAudio(outputArgs)
	}
	args = append(args, "-i", inputArg)
	args = append(args, outputArgs...)

	cmd := exec.CommandContext(ctx, h.ffmpegPath, args...)
	if proxyBody != nil {
		cmd.Stdin = proxyBody
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "failed to prepare live stream", http.StatusInternalServerError)
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		http.Error(w, "failed to prepare live stream", http.StatusInternalServerError)
		return
	}

	if err := cmd.Start(); err != nil {
		log.Printf("[live-request] id=%d ffmpeg-start-failed error=%v elapsed=%s", requestID, err, time.Since(requestStartedAt).Round(time.Millisecond))
		http.Error(w, "failed to start transmuxer", http.StatusBadGateway)
		return
	}
	log.Printf("[live-request] id=%d ffmpeg-start pid=%d mode=transmux", requestID, cmd.Process.Pid)

	// Capture the first chunk of ffmpeg stderr so failures are diagnosable; at
	// loglevel warning this stays small. Drain the rest to avoid blocking.
	var ffmpegStderr []byte
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		ffmpegStderr, _ = io.ReadAll(io.LimitReader(stderr, 8192))
		_, _ = io.Copy(io.Discard, stderr)
	}()

	// The status waits for FFmpeg's first output (see liveDirectFirstByteTimeout).
	buf := make([]byte, 256*1024)
	abortTransmux := func() {
		_ = cmd.Process.Kill()
		// Wait also waits for exec's copy into FFmpeg's stdin, which a silent provider body
		// holds open until it is closed.
		if proxyBody != nil {
			_ = proxyBody.Close()
		}
	}
	firstN, firstErr := readFirstLiveChunk(stdout, buf, liveDirectFirstByteDeadline(h.analyzeDurationSec), abortTransmux)
	if firstN == 0 {
		abortTransmux()
		<-stderrDone
		_ = cmd.Wait()
		detail := strings.TrimSpace(string(ffmpegStderr))
		status := http.StatusBadGateway
		if errors.Is(firstErr, errLiveFirstByteTimeout) {
			status = http.StatusGatewayTimeout
		}
		log.Printf("[live-request] id=%d end mode=transmux reason=no-first-byte status=%d error=%v stderr=%q elapsed=%s", requestID, status, firstErr, detail, time.Since(requestStartedAt).Round(time.Millisecond))
		http.Error(w, "live stream sent no data", status)
		return
	}

	w.Header().Set("Content-Type", outputContentType)
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.Header().Set("Accept-Ranges", "none")
	w.WriteHeader(http.StatusOK)

	tracker := GetStreamTracker()
	streamID, bytesCounter, activityCounter := tracker.StartStream(r, targetURL.String(), 0, 0, 0)
	tracker.MarkStreamLive(streamID)
	defer tracker.EndStream(streamID)

	flusher, _ := w.(http.Flusher)
	var total int64
	endReason := "ffmpeg-eof"
	defer func() {
		log.Printf("[live-request] id=%d end mode=transmux reason=%s bytes=%d elapsed=%s", requestID, endReason, total, time.Since(requestStartedAt).Round(time.Millisecond))
	}()

	for {
		select {
		case <-ctx.Done():
			endReason = "request-context-done"
			_ = cmd.Process.Kill()
			return
		default:
		}

		n, readErr := firstN, firstErr
		if firstN > 0 {
			firstN, firstErr = 0, nil
		} else {
			n, readErr = stdout.Read(buf)
		}
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				endReason = "client-write-error"
				_ = cmd.Process.Kill()
				if !errors.Is(writeErr, context.Canceled) && !errors.Is(writeErr, io.EOF) && !isConnectionError(writeErr) {
					log.Printf("[live] writer error for %q: %v", targetURL.String(), writeErr)
				}
				return
			}
			total += int64(n)
			atomic.StoreInt64(bytesCounter, total)
			atomic.StoreInt64(activityCounter, time.Now().UnixNano())
			if flusher != nil {
				flusher.Flush()
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			endReason = "ffmpeg-read-error"
			_ = cmd.Process.Kill()
			log.Printf("[live] ffmpeg read error for %q: %v", targetURL.String(), readErr)
			return
		}
	}

	if err := cmd.Wait(); err != nil {
		endReason = "ffmpeg-exit-error"
		if !errors.Is(err, context.Canceled) && !strings.Contains(strings.ToLower(err.Error()), "broken pipe") {
			<-stderrDone
			detail := strings.TrimSpace(string(ffmpegStderr))
			if detail != "" {
				log.Printf("[live] ffmpeg exited with error for %q: %v; stderr: %s", targetURL.String(), err, detail)
			} else {
				log.Printf("[live] ffmpeg exited with error for %q: %v", targetURL.String(), err)
			}
		}
	}
}

func (h *LiveHandler) proxyStreamWithHTTPClient(w http.ResponseWriter, r *http.Request, ctx context.Context, targetURL *url.URL, proxyURL string, requestHeaders map[string]string, requestID uint64, requestStartedAt time.Time, hdHomeRunInput bool) {
	// Another session (the guide's preview) already holds this channel's provider connection:
	// ride it instead of opening a second one (see liveUpstreamHub.Join).
	if !hdHomeRunInput {
		key := liveUpstreamShareKey(targetURL.String(), LiveTuningSettings{ProxyURL: proxyURL, RequestHeaders: requestHeaders})
		if sub := sharedLiveUpstreams.Join(key); sub != nil {
			defer sub.Close()
			log.Printf("[live-request] id=%d joined shared upstream (%d viewer(s))", requestID, sharedLiveUpstreams.Subscribers(key))
			h.relayLiveBody(w, r, joinedLiveBody(ctx, sub), "video/mp2t", targetURL, requestID, requestStartedAt)
			return
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		http.Error(w, "failed to prepare live stream", http.StatusInternalServerError)
		return
	}
	req.Header.Set("User-Agent", liveStreamUserAgent)
	applyRequestHeaders(req.Header, requestHeaders)

	var client *http.Client
	if hdHomeRunInput {
		client, err = newHDHomeRunStreamClient(targetURL.String(), proxyURL)
		if err != nil {
			http.Error(w, "failed to prepare live stream", http.StatusInternalServerError)
			return
		}
		defer client.CloseIdleConnections()
	} else {
		client = h.liveStreamHTTPClient(proxyURL)
	}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[live-request] id=%d proxy-open-failed error=%v elapsed=%s", requestID, err, time.Since(requestStartedAt).Round(time.Millisecond))
		log.Printf("[live] proxied stream request failed for %q via %q: %v", targetURL.String(), proxyURL, err)
		http.Error(w, "failed to open proxied live stream", http.StatusBadGateway)
		return
	}
	if hdHomeRunInput {
		resp.Body = newInspectedTSBody(resp.Body, fmt.Sprintf("request=%d %s", requestID, hdHomeRunStreamLogLabel(targetURL.String())))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		log.Printf("[live-request] id=%d proxy-upstream-status status=%d elapsed=%s", requestID, resp.StatusCode, time.Since(requestStartedAt).Round(time.Millisecond))
		log.Printf("[live] proxied stream returned status %d for %q via %q", resp.StatusCode, targetURL.String(), proxyURL)
		http.Error(w, fmt.Sprintf("live stream returned status %d", resp.StatusCode), http.StatusBadGateway)
		return
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "video/mp2t"
	}
	h.relayLiveBody(w, r, resp.Body, contentType, targetURL, requestID, requestStartedAt)
}
