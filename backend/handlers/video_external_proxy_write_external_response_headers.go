package handlers

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/debrid"

	"github.com/gorilla/mux"
)

func (px *externalProxyRun) writeExternalResponseHeaders() (done bool) {
	headersAt := time.Now()
	finalURL := px.resp.Request.URL.String()
	if debrid.IsKnownPlaceholderURL(finalURL) {
		px.h.forgetExternalRedirect(px.cleanURL)
		px.h.invalidatePrequeuesForFailedPath(px.externalURL)
		if px.cleanURL != px.externalURL {
			px.h.invalidatePrequeuesForFailedPath(px.cleanURL)
		}
		http.Error(px.w, "external stream expired — please re-resolve", http.StatusGone)
		px.ret0, px.ret1 = true, fmt.Errorf("%w: %s", errExternalStreamPlaceholder, requestsecurity.URLForLog(finalURL))
		return true
	}
	if finalURL != px.cleanURL {
		px.h.rememberExternalRedirect(px.cleanURL, finalURL)
	}
	startupTimingLogged := false
	px.logStartupTiming = func(stage string) {
		if !px.startupExperiment || startupTimingLogged {
			return
		}
		startupTimingLogged = true
		px.traceMu.Lock()
		traceDNSDuration := px.dnsDuration
		traceConnectDuration := px.connectDuration
		traceTLSDuration := px.tlsDuration
		traceGotConnAt := px.gotConnAt
		traceConnectionReused := px.connectionReused
		traceFirstResponseByteAt := px.firstResponseByteAt
		px.traceMu.Unlock()
		gotConnElapsed := time.Duration(0)
		if !traceGotConnAt.IsZero() {
			gotConnElapsed = traceGotConnAt.Sub(px.requestStartedAt)
		}
		firstResponseByteElapsed := time.Duration(0)
		if !traceFirstResponseByteAt.IsZero() {
			firstResponseByteElapsed = traceFirstResponseByteAt.Sub(px.requestStartedAt)
		}
		log.Printf(
			"[video-startup] request=%d range=%q stage=%s status=%d redirectCache=%t origin=%q final=%q validate=%s gotConn=%s reused=%t dns=%s connect=%s tls=%s headers=%s firstResponseByte=%s total=%s",
			px.requestID,
			px.rangeHeader,
			stage,
			px.resp.StatusCode,
			px.usedRedirectCache,
			px.parsedURL.Host,
			px.resp.Request.URL.Host,
			px.validatedAt.Sub(px.requestStartedAt).Round(time.Millisecond),
			gotConnElapsed.Round(time.Millisecond),
			traceConnectionReused,
			traceDNSDuration.Round(time.Millisecond),
			traceConnectDuration.Round(time.Millisecond),
			traceTLSDuration.Round(time.Millisecond),
			headersAt.Sub(px.requestStartedAt).Round(time.Millisecond),
			firstResponseByteElapsed.Round(time.Millisecond),
			time.Since(px.requestStartedAt).Round(time.Millisecond),
		)
	}

	// Log response details
	contentLength := px.resp.Header.Get("Content-Length")
	contentRange := px.resp.Header.Get("Content-Range")
	acceptRanges := px.resp.Header.Get("Accept-Ranges")
	location := px.resp.Header.Get("Location")
	px.responseTotalSize = externalResponseTotalSize(contentRange, contentLength)
	rangeStart, rangeEnd, rangeHasEnd, rangeOK := parseSingleByteRange(px.rangeHeader)
	// Absolute file positions for mid-stream reconnect range requests. When the
	// client did not send a Range header, treat the body as starting at offset 0.
	px.clientRangeStart = int64(0)
	px.clientRangeEnd = int64(0)
	px.clientHasEnd = false
	if rangeOK {
		px.clientRangeStart = rangeStart
		px.clientRangeEnd = rangeEnd
		px.clientHasEnd = rangeHasEnd
	}
	px.spoolPrefix = px.startupExperiment &&
		px.r.Method == http.MethodGet &&
		rangeOK &&
		rangeStart == 0 &&
		(px.resp.StatusCode == http.StatusOK || px.resp.StatusCode == http.StatusPartialContent)

	videoTracef("[video] external proxy response: status=%d content-length=%s content-range=%q accept-ranges=%q location=%q",
		px.resp.StatusCode, contentLength, contentRange, acceptRanges, location)

	// Check for error status codes
	if px.resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(px.resp.Body, 1024))
		log.Printf("[video] external proxy error response: %d - %s", px.resp.StatusCode, string(body))
		// Log all response headers for debugging
		for key, values := range px.resp.Header {
			log.Printf("[video] external proxy error header: %s=%v", key, values)
		}
		// A 404/410 from a pre-resolved external URL (e.g. AIOStreams "404 - Link
		// expired") means the addon refreshed and the link is dead. Drop the ready
		// prequeue/prewarm entry so the next resolve re-searches for a fresh stream
		// instead of repeatedly serving the expired link.
		if px.resp.StatusCode == http.StatusNotFound || px.resp.StatusCode == http.StatusGone {
			px.h.invalidatePrequeuesForFailedPath(px.cleanURL)
		}
		http.Error(px.w, fmt.Sprintf("external stream error: %d", px.resp.StatusCode), px.resp.StatusCode)
		px.ret0, px.ret1 = true, fmt.Errorf("external stream returned %d", px.resp.StatusCode)
		return true
	}

	// Set CORS and common headers
	px.h.writeCommonHeaders(px.w)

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
		if value := px.resp.Header.Get(header); value != "" {
			px.w.Header().Set(header, value)
		}
	}

	displayName := sanitizeExternalDisplayName(px.r.URL.Query().Get("displayName"))
	if displayName == "" {
		displayName = sanitizeExternalDisplayName(mux.Vars(px.r)["displayName"])
	}
	filename := displayName
	if filename == "" {
		filename = sanitizeExternalDisplayName(px.resp.Header.Get("X-Filename"))
	}
	if filename == "" {
		filename = inferFilenameFromPath(px.externalURL)
	}
	if filename != "" {
		px.w.Header().Set("X-Filename", filename)
		if displayName != "" || px.w.Header().Get("Content-Disposition") == "" {
			px.w.Header().Set("Content-Disposition", buildInlineContentDisposition(filename))
		}
	}

	// Set content type if not provided
	if px.w.Header().Get("Content-Type") == "" {
		// Try to detect from URL extension
		ext := detectContainerExt(px.externalURL)
		switch ext {
		case ".mkv":
			px.w.Header().Set("Content-Type", "video/x-matroska")
		case ".mp4", ".m4v":
			px.w.Header().Set("Content-Type", "video/mp4")
		case ".avi":
			px.w.Header().Set("Content-Type", "video/x-msvideo")
		case ".webm":
			px.w.Header().Set("Content-Type", "video/webm")
		default:
			px.w.Header().Set("Content-Type", "application/octet-stream")
		}
	}

	// Write status code
	px.w.WriteHeader(px.resp.StatusCode)

	// For HEAD requests, we're done
	if px.r.Method == http.MethodHead {
		px.logStartupTiming("headers")
		px.ret0, px.ret1 = true, nil
		return true
	}

	// Track this stream for admin monitoring
	px.tracker = GetStreamTracker()

	if contentLength != "" {
		if parsed, parseErr := strconv.ParseInt(contentLength, 10, 64); parseErr == nil {
			px.expectedLength = parsed
		}
	}
	accountID := px.h.resolveAccountID(px.r)
	px.streamID, px.bytesCounter, px.actCounter = px.tracker.StartStreamWithAccount(px.r, px.cleanURL, px.expectedLength, 0, 0, accountID)
	if px.streamPath != px.cleanURL {
		px.tracker.SetStreamClientPath(px.streamID, px.streamPath)
	}
	return false
}
