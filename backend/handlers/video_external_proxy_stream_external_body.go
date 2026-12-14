package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/debrid"
)

func (px *externalProxyRun) streamExternalBody() (done bool) {

	// Stream the response body to the client
	buf := make([]byte, 512*1024) // 512KB buffer
	var total int64
	flusher, _ := px.w.(http.Flusher)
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
	throughputPath := px.parsedURL.Path
	if throughputPath == "" {
		throughputPath = px.parsedURL.Host
	}

	videoTracef("[video] starting external proxy stream: host=%q streamID=%s", px.parsedURL.Host, px.streamID)

	// External Usenet engines pad missing articles with zeros instead of
	// failing; spot that padding so the damaged release is not picked again.
	zeroFill := px.h.newExternalUsenetZeroRunDetector(px.parsedURL)

	reconnects := 0
	for {
		// Check if context is cancelled (client disconnected)
		select {
		case <-px.ctx.Done():
			videoTracef("[video] external proxy cancelled: host=%q total=%d reason=%v", px.parsedURL.Host, total, px.ctx.Err())
			px.ret0, px.ret1 = true, px.ctx.Err()
			return true
		default:
		}

		// Already delivered everything the original response promised (or the
		// finite client range requested) — treat further upstream errors as done.
		if px.expectedLength > 0 && total >= px.expectedLength {
			if flusher != nil {
				flusher.Flush()
			}
			videoTracef("[video] external proxy complete (expected length reached): host=%q total=%d", px.parsedURL.Host, total)
			px.logStartupTiming("eof")
			break
		}
		if px.responseTotalSize > 0 && px.clientRangeStart+total >= px.responseTotalSize {
			if flusher != nil {
				flusher.Flush()
			}
			videoTracef("[video] external proxy complete (file end): host=%q total=%d", px.parsedURL.Host, total)
			px.logStartupTiming("eof")
			break
		}

		px.upstreamWatch.begin()
		readStart := time.Now()
		n, readErr := px.resp.Body.Read(buf)
		px.upstreamWatch.end()
		upstreamWindowRead += time.Since(readStart)
		if n > 0 {
			upstreamWindowBytes += int64(n)
			if zeroFill.observe(buf[:n]) {
				go px.h.reportZeroFilledExternalStream(px.streamPath, px.clientRangeStart+total)
			}
			if px.spoolPrefix {
				px.h.externalPrefixSpool.append(px.cleanURL, px.spoolReadOffset, buf[:n], px.responseTotalSize, px.resp.Header)
				px.spoolReadOffset += int64(n)
			}
			// Slow client writes are normal backpressure when the player has buffered
			// ahead. Do not turn them into migration signals; player buffer telemetry
			// determines whether a transient upstream stall is actually harmful.
			writeStart := time.Now()
			written, writeErr := px.w.Write(buf[:n])
			clientWindowWrite += time.Since(writeStart)
			if writeErr != nil {
				if isClientGone(writeErr) || px.ctx.Err() == context.Canceled {
					videoTracef("[video] external proxy: client disconnected host=%q total=%d", px.parsedURL.Host, total)
					px.ret0, px.ret1 = true, nil
					return true
				}
				log.Printf("[video] external proxy write error: host=%q total=%d err=%v", px.parsedURL.Host, total, writeErr)
				px.ret0, px.ret1 = true, writeErr
				return true
			}

			total += int64(written)
			if total > 0 {
				px.logStartupTiming("first-client-byte")
			}
			clientWindowBytes += int64(written)
			// Update stream tracking bytes and activity counters
			if px.bytesCounter != nil {
				atomic.StoreInt64(px.bytesCounter, total)
			}
			if px.actCounter != nil {
				atomic.StoreInt64(px.actCounter, time.Now().UnixNano())
			}
			flushCounter++

			// Periodic progress logging
			if total-lastLogBytes >= logInterval {
				videoTracef("[video] external proxy progress: host=%q total=%d", px.parsedURL.Host, total)
				lastLogBytes = total
			}

			if now := time.Now(); now.Sub(throughputLogAt) >= throughputLogInterval {
				window := now.Sub(throughputLogAt)
				if upstreamWindowBytes > 0 {
					logStreamThroughput("external-read", throughputPath, upstreamWindowBytes, upstreamWindowRead, window)
					px.tracker.ObserveUpstreamThroughput(px.streamID, upstreamWindowBytes, upstreamWindowRead)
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
			videoTracef("[video] external proxy complete: host=%q total=%d", px.parsedURL.Host, total)
			px.logStartupTiming("eof")
			break
		}

		// Headers are already committed. Transport failures mid-body (idle CDN
		// kill after pause, reset) are recovered by a fresh ranged GET at the
		// next absolute file offset so external players keep the same response.
		if !isRecoverableExternalProxyReadError(readErr) || reconnects >= externalProxyMaxReconnects {
			px.logStartupTiming("upstream-read-error")
			log.Printf("[video] external proxy read error: host=%q total=%d reconnects=%d err=%v",
				px.parsedURL.Host, total, reconnects, readErr)
			px.ret0, px.ret1 = true, readErr
			return true
		}

		nextRange := externalProxyResumeRangeHeader(px.clientRangeStart, px.clientRangeEnd, px.clientHasEnd, total)
		if nextRange == "" {
			if flusher != nil {
				flusher.Flush()
			}
			videoTracef("[video] external proxy complete (finite range exhausted after error): host=%q total=%d err=%v",
				px.parsedURL.Host, total, readErr)
			px.logStartupTiming("eof")
			break
		}

		_ = px.resp.Body.Close()
		px.resp.Body = nil

		wantStart := px.clientRangeStart + total
		var reopened *http.Response
		var reopenErr error
		for {
			if reconnects >= externalProxyMaxReconnects {
				px.logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect budget exhausted: host=%q total=%d err=%v",
					px.parsedURL.Host, total, readErr)
				if reopenErr != nil {
					px.ret0, px.ret1 = true, reopenErr
					return true
				}
				px.ret0, px.ret1 = true, readErr
				return true
			}
			reconnects++
			log.Printf("[video] external proxy reconnecting after upstream read error: host=%q delivered=%d wantStart=%d reconnect=%d/%d range=%q err=%v",
				px.parsedURL.Host, total, wantStart, reconnects, externalProxyMaxReconnects, nextRange, readErr)

			backoff := time.Duration(reconnects) * 250 * time.Millisecond
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
			select {
			case <-px.ctx.Done():
				videoTracef("[video] external proxy cancelled during reconnect: host=%q total=%d", px.parsedURL.Host, total)
				px.ret0, px.ret1 = true, px.ctx.Err()
				return true
			case <-time.After(backoff):
			}

			reopened, reopenErr = px.doExternalProxyOpen(nextRange)
			if reopenErr != nil {
				if isRecoverableExternalProxyReadError(reopenErr) {
					log.Printf("[video] external proxy reconnect open failed (will retry): host=%q range=%q err=%v",
						px.parsedURL.Host, nextRange, reopenErr)
					continue
				}
				px.logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect open failed: host=%q total=%d range=%q err=%v",
					px.parsedURL.Host, total, nextRange, reopenErr)
				px.ret0, px.ret1 = true, reopenErr
				return true
			}
			if reopened.StatusCode >= 400 {
				body, _ := io.ReadAll(io.LimitReader(reopened.Body, 512))
				_ = reopened.Body.Close()
				reopenErr = fmt.Errorf("external stream reconnect returned %d", reopened.StatusCode)
				// Retry transient 5xx; permanent 4xx ends the stream.
				if reopened.StatusCode >= 500 && reopened.StatusCode <= 599 {
					log.Printf("[video] external proxy reconnect status error (will retry): host=%q status=%d body=%q",
						px.parsedURL.Host, reopened.StatusCode, string(body))
					continue
				}
				px.logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect status error: host=%q total=%d status=%d body=%q",
					px.parsedURL.Host, total, reopened.StatusCode, string(body))
				px.ret0, px.ret1 = true, reopenErr
				return true
			}
			finalReconnectURL := ""
			if reopened.Request != nil && reopened.Request.URL != nil {
				finalReconnectURL = reopened.Request.URL.String()
			}
			if debrid.IsKnownPlaceholderURL(finalReconnectURL) {
				_ = reopened.Body.Close()
				px.h.forgetExternalRedirect(px.cleanURL)
				px.h.invalidatePrequeuesForFailedPath(px.externalURL)
				if px.cleanURL != px.externalURL {
					px.h.invalidatePrequeuesForFailedPath(px.cleanURL)
				}
				px.ret0, px.ret1 = true, fmt.Errorf("%w: %s", errExternalStreamPlaceholder, requestsecurity.URLForLog(finalReconnectURL))
				return true
			}
			if finalReconnectURL != "" && finalReconnectURL != px.cleanURL {
				px.h.rememberExternalRedirect(px.cleanURL, finalReconnectURL)
			}
			// Prefer Content-Range start; if missing, assume the server honoured Range.
			servedStart, hasServedStart := parseContentRangeStart(reopened.Header.Get("Content-Range"))
			if !hasServedStart {
				servedStart = wantStart
			}
			if servedStart > wantStart {
				_ = reopened.Body.Close()
				px.logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect offset ahead: host=%q wantStart=%d servedStart=%d",
					px.parsedURL.Host, wantStart, servedStart)
				px.ret0, px.ret1 = true, fmt.Errorf("external reconnect served offset %d ahead of %d", servedStart, wantStart)
				return true
			}
			if skipErr := externalProxySkipToOffset(reopened.Body, servedStart, wantStart); skipErr != nil {
				_ = reopened.Body.Close()
				reopenErr = skipErr
				if isRecoverableExternalProxyReadError(skipErr) || errors.Is(skipErr, io.EOF) {
					log.Printf("[video] external proxy reconnect skip failed (will retry): host=%q wantStart=%d err=%v",
						px.parsedURL.Host, wantStart, skipErr)
					continue
				}
				px.logStartupTiming("upstream-read-error")
				log.Printf("[video] external proxy reconnect skip failed: host=%q wantStart=%d err=%v",
					px.parsedURL.Host, wantStart, skipErr)
				px.ret0, px.ret1 = true, skipErr
				return true
			}
			if newSize := externalResponseTotalSize(reopened.Header.Get("Content-Range"), reopened.Header.Get("Content-Length")); newSize > 0 {
				px.responseTotalSize = newSize
			}
			px.resp = reopened
			reopenErr = nil
			break
		}
	}

	px.ret0, px.ret1 = true, nil
	return true
}
