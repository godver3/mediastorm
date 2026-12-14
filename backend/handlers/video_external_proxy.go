package handlers

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/internal/streamheaders"
	"novastream/services/debrid"

	"github.com/gorilla/mux"
)

// proxyExternalURL proxies a pre-resolved external URL (e.g., from AIOStreams) to the client.
// It supports range requests for seeking and passes through the response from the remote server.
func (h *VideoHandler) proxyExternalURL(w http.ResponseWriter, r *http.Request, externalURL string) (bool, error) {
	videoTracef("[video] proxying external URL")
	streamPath := externalURL // the client's path: the key for release/prequeue lookups
	externalURL, requestHeaders := streamheaders.Extract(externalURL)

	// Handle URLs with unencoded query parameters (e.g., "?name=The Devil's Plan")
	// Split URL into base and query, properly encode the query parameters
	cleanURL := externalURL
	if qIdx := strings.Index(externalURL, "?"); qIdx >= 0 {
		baseURL := externalURL[:qIdx]
		queryStr := externalURL[qIdx+1:]

		// Parse query params - this handles unencoded values
		params, err := url.ParseQuery(queryStr)
		if err != nil {
			log.Printf("[video] query parse failed, using raw URL: %v", err)
		} else {
			// Some providers (e.g., Comet) return URLs with "torrent_name" but
			// their playback endpoint expects "name". Add the alias if missing.
			if params.Has("torrent_name") && !params.Has("name") {
				params.Set("name", params.Get("torrent_name"))
			}
			// Re-encode query string properly
			cleanURL = baseURL + "?" + params.Encode()
			videoTracef("[video] external proxy: re-encoded query")
		}
	}

	// Parse the cleaned URL
	parsedURL, err := url.Parse(cleanURL)
	if err != nil {
		log.Printf("[video] URL parse failed: %v", err)
		http.Error(w, "invalid external URL", http.StatusBadRequest)
		return true, fmt.Errorf("parse external URL: %w", err)
	}
	legacyUsername := ""
	legacyPassword := ""
	legacyHasAuth := false
	if parsedURL.User != nil {
		legacyUsername = parsedURL.User.Username()
		legacyPassword, _ = parsedURL.User.Password()
		legacyHasAuth = legacyUsername != "" || legacyPassword != ""
		parsedURL.User = nil
		cleanURL = parsedURL.String()
	}

	videoTracef("[video] external proxy: final URL host=%s", parsedURL.Host)
	allowRestricted := h.configuredExternalHostPolicy()
	requestStartedAt := time.Now()
	startupExperiment := strings.TrimSpace(r.URL.Query().Get("_startupExperiment")) == "1"
	requestID := atomic.AddUint64(&h.externalProxyRequestSeq, 1)
	if err := requestsecurity.ValidateOutboundURL(r.Context(), cleanURL, allowRestricted); err != nil {
		http.Error(w, "external URL is not allowed", http.StatusBadRequest)
		return true, fmt.Errorf("validate external URL: %w", err)
	}
	validatedAt := time.Now()

	// http.Client.Timeout covers the response body as well as connection setup,
	// so a fixed timeout here would terminate healthy long-running playback.
	// Dialing remains bounded by the safe client's transport and this request
	// context cancels the upstream request when the viewer disconnects.
	ctx := r.Context()

	rangeHeader := r.Header.Get("Range")
	if startupExperiment && r.Method == http.MethodGet {
		if hit, ok := h.externalPrefixSpool.get(cleanURL, rangeHeader); ok {
			h.writeCommonHeaders(w)
			if hit.contentType != "" {
				w.Header().Set("Content-Type", hit.contentType)
			}
			if hit.etag != "" {
				w.Header().Set("ETag", hit.etag)
			}
			if hit.lastModified != "" {
				w.Header().Set("Last-Modified", hit.lastModified)
			}
			if hit.contentDisposition != "" {
				w.Header().Set("Content-Disposition", hit.contentDisposition)
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(hit.data)))
			total := "*"
			if hit.totalSize > 0 {
				total = strconv.FormatInt(hit.totalSize, 10)
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", hit.start, hit.end, total))
			w.Header().Set("X-Strmr-Startup-Spool", "hit")
			w.WriteHeader(http.StatusPartialContent)
			_, writeErr := w.Write(hit.data)
			log.Printf(
				"[video-startup] request=%d range=%q stage=prefix-spool-hit bytes=%d cachedEnd=%d total=%s elapsed=%s",
				requestID,
				rangeHeader,
				len(hit.data),
				hit.end,
				total,
				time.Since(requestStartedAt).Round(time.Millisecond),
			)
			if writeErr != nil && !isClientGone(writeErr) {
				return true, writeErr
			}
			return true, nil
		}
	}
	// Snapshot for startup diagnostics only; live opens re-check the cache.
	_, usedRedirectCache := h.cachedExternalRedirectURL(cleanURL)

	var traceMu sync.Mutex
	var dnsStartedAt time.Time
	var dnsDuration time.Duration
	var connectStartedAt time.Time
	var connectDuration time.Duration
	var tlsStartedAt time.Time
	var tlsDuration time.Duration
	var gotConnAt time.Time
	var connectionReused bool
	var firstResponseByteAt time.Time
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			traceMu.Lock()
			dnsStartedAt = time.Now()
			traceMu.Unlock()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			traceMu.Lock()
			if !dnsStartedAt.IsZero() {
				dnsDuration = time.Since(dnsStartedAt)
			}
			traceMu.Unlock()
		},
		ConnectStart: func(_, _ string) {
			traceMu.Lock()
			connectStartedAt = time.Now()
			traceMu.Unlock()
		},
		ConnectDone: func(_, _ string, _ error) {
			traceMu.Lock()
			if !connectStartedAt.IsZero() {
				connectDuration = time.Since(connectStartedAt)
			}
			traceMu.Unlock()
		},
		TLSHandshakeStart: func() {
			traceMu.Lock()
			tlsStartedAt = time.Now()
			traceMu.Unlock()
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			traceMu.Lock()
			if !tlsStartedAt.IsZero() {
				tlsDuration = time.Since(tlsStartedAt)
			}
			traceMu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			traceMu.Lock()
			gotConnAt = time.Now()
			connectionReused = info.Reused
			traceMu.Unlock()
		},
		GotFirstResponseByte: func() {
			traceMu.Lock()
			firstResponseByteAt = time.Now()
			traceMu.Unlock()
		},
	}

	buildProxyRequest := func(target string, rangeValue string) (*http.Request, error) {
		proxyReq, requestErr := http.NewRequestWithContext(
			httptrace.WithClientTrace(ctx, trace),
			r.Method,
			target,
			nil,
		)
		if requestErr != nil {
			return nil, requestErr
		}
		if rangeValue != "" {
			proxyReq.Header.Set("Range", rangeValue)
		}
		proxyReq.Header.Set("User-Agent", "VLC/3.0.18 LibVLC/3.0.18")
		proxyReq.Header.Set("Accept", "*/*")
		proxyReq.Header.Set("Accept-Encoding", "identity")
		streamheaders.Apply(proxyReq.Header, requestHeaders)
		if legacyHasAuth {
			proxyReq.SetBasicAuth(legacyUsername, legacyPassword)
		} else {
			h.applyExternalUsenetWebDAVAuth(proxyReq)
		}
		return proxyReq, nil
	}

	// doExternalProxyOpen issues one upstream request, refreshing a stale cached
	// redirect once when needed. Caller owns the response body.
	doExternalProxyOpen := func(rangeValue string) (*http.Response, error) {
		target, fromCache := h.cachedExternalRedirectURL(cleanURL)
		if err := requestsecurity.ValidateOutboundURL(ctx, target, allowRestricted); err != nil {
			h.forgetExternalRedirect(cleanURL)
			target = cleanURL
			fromCache = false
		}
		proxyReq, reqErr := buildProxyRequest(target, rangeValue)
		if reqErr != nil {
			return nil, reqErr
		}
		videoTracef("[video] external proxy request: method=%s host=%s path=%s range=%q redirectCache=%t",
			proxyReq.Method, proxyReq.URL.Host, proxyReq.URL.Path, rangeValue, fromCache)

		resp, doErr := h.externalProxyHTTPClient.Do(proxyReq)
		if doErr != nil && fromCache {
			// A cached signed CDN URL may expire. Retry through the stable addon URL
			// once and refresh the redirect without surfacing a playback error.
			h.forgetExternalRedirect(cleanURL)
			fromCache = false
			proxyReq, doErr = buildProxyRequest(cleanURL, rangeValue)
			if doErr == nil {
				resp, doErr = h.externalProxyHTTPClient.Do(proxyReq)
			}
		}
		if doErr != nil {
			return nil, doErr
		}
		if fromCache && shouldForceReresolveForStatus(resp.StatusCode) {
			_ = resp.Body.Close()
			h.forgetExternalRedirect(cleanURL)
			proxyReq, doErr = buildProxyRequest(cleanURL, rangeValue)
			if doErr != nil {
				return nil, doErr
			}
			resp, doErr = h.externalProxyHTTPClient.Do(proxyReq)
			if doErr != nil {
				return nil, doErr
			}
		}
		return resp, nil
	}

	resp, err := doExternalProxyOpen(rangeHeader)
	if err != nil {
		if startupExperiment {
			log.Printf("[video-startup] request=%d range=%q failed after=%s redirectCache=%t err=%v",
				requestID, rangeHeader, time.Since(requestStartedAt).Round(time.Millisecond), usedRedirectCache, err)
		}
		log.Printf("[video] external proxy request failed: %v", err)
		http.Error(w, "failed to fetch external stream", http.StatusBadGateway)
		return true, fmt.Errorf("external request: %w", err)
	}
	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()
	headersAt := time.Now()
	finalURL := resp.Request.URL.String()
	if debrid.IsKnownPlaceholderURL(finalURL) {
		h.forgetExternalRedirect(cleanURL)
		h.invalidatePrequeuesForFailedPath(externalURL)
		if cleanURL != externalURL {
			h.invalidatePrequeuesForFailedPath(cleanURL)
		}
		http.Error(w, "external stream expired — please re-resolve", http.StatusGone)
		return true, fmt.Errorf("%w: %s", errExternalStreamPlaceholder, requestsecurity.URLForLog(finalURL))
	}
	if finalURL != cleanURL {
		h.rememberExternalRedirect(cleanURL, finalURL)
	}
	startupTimingLogged := false
	logStartupTiming := func(stage string) {
		if !startupExperiment || startupTimingLogged {
			return
		}
		startupTimingLogged = true
		traceMu.Lock()
		traceDNSDuration := dnsDuration
		traceConnectDuration := connectDuration
		traceTLSDuration := tlsDuration
		traceGotConnAt := gotConnAt
		traceConnectionReused := connectionReused
		traceFirstResponseByteAt := firstResponseByteAt
		traceMu.Unlock()
		gotConnElapsed := time.Duration(0)
		if !traceGotConnAt.IsZero() {
			gotConnElapsed = traceGotConnAt.Sub(requestStartedAt)
		}
		firstResponseByteElapsed := time.Duration(0)
		if !traceFirstResponseByteAt.IsZero() {
			firstResponseByteElapsed = traceFirstResponseByteAt.Sub(requestStartedAt)
		}
		log.Printf(
			"[video-startup] request=%d range=%q stage=%s status=%d redirectCache=%t origin=%q final=%q validate=%s gotConn=%s reused=%t dns=%s connect=%s tls=%s headers=%s firstResponseByte=%s total=%s",
			requestID,
			rangeHeader,
			stage,
			resp.StatusCode,
			usedRedirectCache,
			parsedURL.Host,
			resp.Request.URL.Host,
			validatedAt.Sub(requestStartedAt).Round(time.Millisecond),
			gotConnElapsed.Round(time.Millisecond),
			traceConnectionReused,
			traceDNSDuration.Round(time.Millisecond),
			traceConnectDuration.Round(time.Millisecond),
			traceTLSDuration.Round(time.Millisecond),
			headersAt.Sub(requestStartedAt).Round(time.Millisecond),
			firstResponseByteElapsed.Round(time.Millisecond),
			time.Since(requestStartedAt).Round(time.Millisecond),
		)
	}

	// Log response details
	contentLength := resp.Header.Get("Content-Length")
	contentRange := resp.Header.Get("Content-Range")
	acceptRanges := resp.Header.Get("Accept-Ranges")
	location := resp.Header.Get("Location")
	responseTotalSize := externalResponseTotalSize(contentRange, contentLength)
	rangeStart, rangeEnd, rangeHasEnd, rangeOK := parseSingleByteRange(rangeHeader)
	// Absolute file positions for mid-stream reconnect range requests. When the
	// client did not send a Range header, treat the body as starting at offset 0.
	clientRangeStart := int64(0)
	clientRangeEnd := int64(0)
	clientHasEnd := false
	if rangeOK {
		clientRangeStart = rangeStart
		clientRangeEnd = rangeEnd
		clientHasEnd = rangeHasEnd
	}
	spoolPrefix := startupExperiment &&
		r.Method == http.MethodGet &&
		rangeOK &&
		rangeStart == 0 &&
		(resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent)
	var spoolReadOffset int64
	videoTracef("[video] external proxy response: status=%d content-length=%s content-range=%q accept-ranges=%q location=%q",
		resp.StatusCode, contentLength, contentRange, acceptRanges, location)

	// Check for error status codes
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		log.Printf("[video] external proxy error response: %d - %s", resp.StatusCode, string(body))
		// Log all response headers for debugging
		for key, values := range resp.Header {
			log.Printf("[video] external proxy error header: %s=%v", key, values)
		}
		// A 404/410 from a pre-resolved external URL (e.g. AIOStreams "404 - Link
		// expired") means the addon refreshed and the link is dead. Drop the ready
		// prequeue/prewarm entry so the next resolve re-searches for a fresh stream
		// instead of repeatedly serving the expired link.
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			h.invalidatePrequeuesForFailedPath(cleanURL)
		}
		http.Error(w, fmt.Sprintf("external stream error: %d", resp.StatusCode), resp.StatusCode)
		return true, fmt.Errorf("external stream returned %d", resp.StatusCode)
	}

	// Set CORS and common headers
	h.writeCommonHeaders(w)

	// Forward important headers from the external response
	forwardHeaders := []string{
		"Content-Type",
		"Content-Length",
		"Content-Range",
		"Accept-Ranges",
		"Content-Disposition",
		"Last-Modified",
		"ETag",
	}
	for _, header := range forwardHeaders {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}

	displayName := sanitizeExternalDisplayName(r.URL.Query().Get("displayName"))
	if displayName == "" {
		displayName = sanitizeExternalDisplayName(mux.Vars(r)["displayName"])
	}
	filename := displayName
	if filename == "" {
		filename = sanitizeExternalDisplayName(resp.Header.Get("X-Filename"))
	}
	if filename == "" {
		filename = inferFilenameFromPath(externalURL)
	}
	if filename != "" {
		w.Header().Set("X-Filename", filename)
		if displayName != "" || w.Header().Get("Content-Disposition") == "" {
			w.Header().Set("Content-Disposition", buildInlineContentDisposition(filename))
		}
	}

	// Set content type if not provided
	if w.Header().Get("Content-Type") == "" {
		// Try to detect from URL extension
		ext := detectContainerExt(externalURL)
		switch ext {
		case ".mkv":
			w.Header().Set("Content-Type", "video/x-matroska")
		case ".mp4", ".m4v":
			w.Header().Set("Content-Type", "video/mp4")
		case ".avi":
			w.Header().Set("Content-Type", "video/x-msvideo")
		case ".webm":
			w.Header().Set("Content-Type", "video/webm")
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
		}
	}

	// Write status code
	w.WriteHeader(resp.StatusCode)

	// For HEAD requests, we're done
	if r.Method == http.MethodHead {
		logStartupTiming("headers")
		return true, nil
	}

	// Track this stream for admin monitoring
	tracker := GetStreamTracker()
	var expectedLength int64
	if contentLength != "" {
		if parsed, parseErr := strconv.ParseInt(contentLength, 10, 64); parseErr == nil {
			expectedLength = parsed
		}
	}
	accountID := h.resolveAccountID(r)
	streamID, bytesCounter, actCounter := tracker.StartStreamWithAccount(r, cleanURL, expectedLength, 0, 0, accountID)
	if streamPath != cleanURL {
		tracker.SetStreamClientPath(streamID, streamPath)
	}
	defer tracker.EndStream(streamID)
	var upstreamWatch pipelineBlockWatch
	stopUpstreamStarvationWatch := monitorPipelineStarvation(
		ctx,
		&upstreamWatch,
		pipelineStarvationTimeout,
		pipelineStarvationCheckInterval,
		func(blockedFor time.Duration) bool {
			marked := tracker.MarkPlaybackMigration(streamID, "backend-starvation")
			if marked {
				log.Printf("[stream-migration] upstream starvation detected in external proxy: host=%q path=%q blockedFor=%v streamID=%s",
					parsedURL.Host, parsedURL.Path, blockedFor.Round(time.Millisecond), streamID)
			} else {
				log.Printf("[stream-health] upstream read blocked in external proxy without playback metadata: host=%q path=%q blockedFor=%v streamID=%s",
					parsedURL.Host, parsedURL.Path, blockedFor.Round(time.Millisecond), streamID)
			}
			return true
		},
	)
	defer stopUpstreamStarvationWatch()

	// Stream the response body to the client
	buf := make([]byte, 512*1024) // 512KB buffer
	var total int64
	flusher, _ := w.(http.Flusher)
	flushCounter := 0
	const flushInterval = 1

	lastLogBytes := int64(0)
	const logInterval = 10 * 1024 * 1024 // Log every 10MB
	const throughputLogInterval = 5 * time.Second
	throughputLogAt := time.Now()
	var upstreamWindowBytes int64
	var upstreamWindowRead time.Duration
	var clientWindowBytes int64
	var clientWindowWrite time.Duration
	throughputPath := parsedURL.Path
	if throughputPath == "" {
		throughputPath = parsedURL.Host
	}

	videoTracef("[video] starting external proxy stream: host=%q streamID=%s", parsedURL.Host, streamID)

	// External Usenet engines pad missing articles with zeros instead of
	// failing; spot that padding so the damaged release is not picked again.
	zeroFill := h.newExternalUsenetZeroRunDetector(parsedURL)

	reconnects := 0
	for {
		// Check if context is cancelled (client disconnected)
		select {
		case <-ctx.Done():
			videoTracef("[video] external proxy cancelled: host=%q total=%d reason=%v", parsedURL.Host, total, ctx.Err())
			return true, ctx.Err()
		default:
		}

		// Already delivered everything the original response promised (or the
		// finite client range requested) — treat further upstream errors as done.
		if expectedLength > 0 && total >= expectedLength {
			if flusher != nil {
				flusher.Flush()
			}
			videoTracef("[video] external proxy complete (expected length reached): host=%q total=%d", parsedURL.Host, total)
			logStartupTiming("eof")
			break
		}
		if responseTotalSize > 0 && clientRangeStart+total >= responseTotalSize {
			if flusher != nil {
				flusher.Flush()
			}
			videoTracef("[video] external proxy complete (file end): host=%q total=%d", parsedURL.Host, total)
			logStartupTiming("eof")
			break
		}

		upstreamWatch.begin()
		readStart := time.Now()
		n, readErr := resp.Body.Read(buf)
		upstreamWatch.end()
		upstreamWindowRead += time.Since(readStart)
		if n > 0 {
			upstreamWindowBytes += int64(n)
			if zeroFill.observe(buf[:n]) {
				go h.reportZeroFilledExternalStream(streamPath, clientRangeStart+total)
			}
			if spoolPrefix {
				h.externalPrefixSpool.append(cleanURL, spoolReadOffset, buf[:n], responseTotalSize, resp.Header)
				spoolReadOffset += int64(n)
			}
			// Slow client writes are normal backpressure when the player has buffered
			// ahead. Do not turn them into migration signals; player buffer telemetry
			// determines whether a transient upstream stall is actually harmful.
			writeStart := time.Now()
			written, writeErr := w.Write(buf[:n])
			clientWindowWrite += time.Since(writeStart)
			if writeErr != nil {
				if isClientGone(writeErr) || ctx.Err() == context.Canceled {
					videoTracef("[video] external proxy: client disconnected host=%q total=%d", parsedURL.Host, total)
					return true, nil
				}
				log.Printf("[video] external proxy write error: host=%q total=%d err=%v", parsedURL.Host, total, writeErr)
				return true, writeErr
			}

			total += int64(written)
			if total > 0 {
				logStartupTiming("first-client-byte")
			}
			clientWindowBytes += int64(written)
			// Update stream tracking bytes and activity counters
			if bytesCounter != nil {
				atomic.StoreInt64(bytesCounter, total)
			}
			if actCounter != nil {
				atomic.StoreInt64(actCounter, time.Now().UnixNano())
			}
			flushCounter++

			// Periodic progress logging
			if total-lastLogBytes >= logInterval {
				videoTracef("[video] external proxy progress: host=%q total=%d", parsedURL.Host, total)
				lastLogBytes = total
			}

			if now := time.Now(); now.Sub(throughputLogAt) >= throughputLogInterval {
				window := now.Sub(throughputLogAt)
				if upstreamWindowBytes > 0 {
					logStreamThroughput("external-read", throughputPath, upstreamWindowBytes, upstreamWindowRead, window)
					tracker.ObserveUpstreamThroughput(streamID, upstreamWindowBytes, upstreamWindowRead)
				}
				if clientWindowBytes > 0 {
					logStreamThroughput("client-write", throughputPath, clientWindowBytes, clientWindowWrite, window)
				}
				throughputLogAt = now
				upstreamWindowBytes = 0
				upstreamWindowRead = 0
				clientWindowBytes = 0
				clientWindowWrite = 0
			}

			// Flush periodically
			if flusher != nil && flushCounter >= flushInterval {
				flusher.Flush()
				flushCounter = 0
			}
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			// Final flush on clean EOF
			if flusher != nil {
				flusher.Flush()
			}
			videoTracef("[video] external proxy complete: host=%q total=%d", parsedURL.Host, total)
			logStartupTiming("eof")
			break
		}

		// Headers are already committed. Transport failures mid-body (idle CDN
		// kill after pause, reset) are recovered by a fresh ranged GET at the
		// next absolute file offset so external players keep the same response.
		if !isRecoverableExternalProxyReadError(readErr) || reconnects >= externalProxyMaxReconnects {
			logStartupTiming("upstream-read-error")
			log.Printf("[video] external proxy read error: host=%q total=%d reconnects=%d err=%v",
				parsedURL.Host, total, reconnects, readErr)
			return true, readErr
		}

		nextRange := externalProxyResumeRangeHeader(clientRangeStart, clientRangeEnd, clientHasEnd, total)
		if nextRange == "" {
			if flusher != nil {
				flusher.Flush()
			}
			videoTracef("[video] external proxy complete (finite range exhausted after error): host=%q total=%d err=%v",
				parsedURL.Host, total, readErr)
			logStartupTiming("eof")
			break
		}

		_ = resp.Body.Close()
		resp.Body = nil

		wantStart := clientRangeStart + total
		var reopened *http.Response
		var reopenErr error
		for {
			if reconnects >= externalProxyMaxReconnects {
				logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect budget exhausted: host=%q total=%d err=%v",
					parsedURL.Host, total, readErr)
				if reopenErr != nil {
					return true, reopenErr
				}
				return true, readErr
			}
			reconnects++
			log.Printf("[video] external proxy reconnecting after upstream read error: host=%q delivered=%d wantStart=%d reconnect=%d/%d range=%q err=%v",
				parsedURL.Host, total, wantStart, reconnects, externalProxyMaxReconnects, nextRange, readErr)

			backoff := time.Duration(reconnects) * 250 * time.Millisecond
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
			select {
			case <-ctx.Done():
				videoTracef("[video] external proxy cancelled during reconnect: host=%q total=%d", parsedURL.Host, total)
				return true, ctx.Err()
			case <-time.After(backoff):
			}

			reopened, reopenErr = doExternalProxyOpen(nextRange)
			if reopenErr != nil {
				if isRecoverableExternalProxyReadError(reopenErr) {
					log.Printf("[video] external proxy reconnect open failed (will retry): host=%q range=%q err=%v",
						parsedURL.Host, nextRange, reopenErr)
					continue
				}
				logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect open failed: host=%q total=%d range=%q err=%v",
					parsedURL.Host, total, nextRange, reopenErr)
				return true, reopenErr
			}
			if reopened.StatusCode >= 400 {
				body, _ := io.ReadAll(io.LimitReader(reopened.Body, 512))
				_ = reopened.Body.Close()
				reopenErr = fmt.Errorf("external stream reconnect returned %d", reopened.StatusCode)
				// Retry transient 5xx; permanent 4xx ends the stream.
				if reopened.StatusCode >= 500 && reopened.StatusCode <= 599 {
					log.Printf("[video] external proxy reconnect status error (will retry): host=%q status=%d body=%q",
						parsedURL.Host, reopened.StatusCode, string(body))
					continue
				}
				logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect status error: host=%q total=%d status=%d body=%q",
					parsedURL.Host, total, reopened.StatusCode, string(body))
				return true, reopenErr
			}
			finalReconnectURL := ""
			if reopened.Request != nil && reopened.Request.URL != nil {
				finalReconnectURL = reopened.Request.URL.String()
			}
			if debrid.IsKnownPlaceholderURL(finalReconnectURL) {
				_ = reopened.Body.Close()
				h.forgetExternalRedirect(cleanURL)
				h.invalidatePrequeuesForFailedPath(externalURL)
				if cleanURL != externalURL {
					h.invalidatePrequeuesForFailedPath(cleanURL)
				}
				return true, fmt.Errorf("%w: %s", errExternalStreamPlaceholder, requestsecurity.URLForLog(finalReconnectURL))
			}
			if finalReconnectURL != "" && finalReconnectURL != cleanURL {
				h.rememberExternalRedirect(cleanURL, finalReconnectURL)
			}
			// Prefer Content-Range start; if missing, assume the server honoured Range.
			servedStart, hasServedStart := parseContentRangeStart(reopened.Header.Get("Content-Range"))
			if !hasServedStart {
				servedStart = wantStart
			}
			if servedStart > wantStart {
				_ = reopened.Body.Close()
				logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect offset ahead: host=%q wantStart=%d servedStart=%d",
					parsedURL.Host, wantStart, servedStart)
				return true, fmt.Errorf("external reconnect served offset %d ahead of %d", servedStart, wantStart)
			}
			if skipErr := externalProxySkipToOffset(reopened.Body, servedStart, wantStart); skipErr != nil {
				_ = reopened.Body.Close()
				reopenErr = skipErr
				if isRecoverableExternalProxyReadError(skipErr) || errors.Is(skipErr, io.EOF) {
					log.Printf("[video] external proxy reconnect skip failed (will retry): host=%q wantStart=%d err=%v",
						parsedURL.Host, wantStart, skipErr)
					continue
				}
				logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect skip failed: host=%q wantStart=%d err=%v",
					parsedURL.Host, wantStart, skipErr)
				return true, skipErr
			}
			if newSize := externalResponseTotalSize(reopened.Header.Get("Content-Range"), reopened.Header.Get("Content-Length")); newSize > 0 {
				responseTotalSize = newSize
			}
			resp = reopened
			reopenErr = nil
			break
		}
	}

	return true, nil
}
