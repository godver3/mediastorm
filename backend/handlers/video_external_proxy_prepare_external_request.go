package handlers

import (
	"crypto/tls"
	"fmt"
	"log"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/internal/streamheaders"
)

func (px *externalProxyRun) prepareExternalRequest() (done bool) {
	videoTracef("[video] proxying external URL")
	px.streamPath = px.externalURL // the client's path: the key for release/prequeue lookups
	var requestHeaders map[string]string
	px.externalURL, requestHeaders = streamheaders.Extract(px.externalURL)

	// Handle URLs with unencoded query parameters (e.g., "?name=The Devil's Plan")
	// Split URL into base and query, properly encode the query parameters
	px.cleanURL = px.externalURL
	if qIdx := strings.Index(px.externalURL, "?"); qIdx >= 0 {
		baseURL := px.externalURL[:qIdx]
		queryStr := px.externalURL[qIdx+1:]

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
			px.cleanURL = baseURL + "?" + params.Encode()
			videoTracef("[video] external proxy: re-encoded query")
		}
	}

	// Parse the cleaned URL
	var err error
	px.parsedURL, err = url.Parse(px.cleanURL)
	if err != nil {
		log.Printf("[video] URL parse failed: %v", err)
		http.Error(px.w, "invalid external URL", http.StatusBadRequest)
		px.ret0, px.ret1 = true, fmt.Errorf("parse external URL: %w", err)
		return true
	}
	legacyUsername := ""
	legacyPassword := ""
	legacyHasAuth := false
	if px.parsedURL.User != nil {
		legacyUsername = px.parsedURL.User.Username()
		legacyPassword, _ = px.parsedURL.User.Password()
		legacyHasAuth = legacyUsername != "" || legacyPassword != ""
		px.parsedURL.User = nil
		px.cleanURL = px.parsedURL.String()
	}

	videoTracef("[video] external proxy: final URL host=%s", px.parsedURL.Host)
	allowRestricted := px.h.configuredExternalHostPolicy()
	px.requestStartedAt = time.Now()
	px.startupExperiment = strings.TrimSpace(px.r.URL.Query().Get("_startupExperiment")) == "1"
	px.requestID = atomic.AddUint64(&px.h.externalProxyRequestSeq, 1)
	if err := requestsecurity.ValidateOutboundURL(px.r.Context(), px.cleanURL, allowRestricted); err != nil {
		http.Error(px.w, "external URL is not allowed", http.StatusBadRequest)
		px.ret0, px.ret1 = true, fmt.Errorf("validate external URL: %w", err)
		return true
	}
	px.validatedAt = time.Now()

	// http.Client.Timeout covers the response body as well as connection setup,
	// so a fixed timeout here would terminate healthy long-running playback.
	// Dialing remains bounded by the safe client's transport and this request
	// context cancels the upstream request when the viewer disconnects.
	px.ctx = px.r.Context()

	px.rangeHeader = px.r.Header.Get("Range")
	if px.startupExperiment && px.r.Method == http.MethodGet {
		if hit, ok := px.h.externalPrefixSpool.get(px.cleanURL, px.rangeHeader); ok {
			px.h.writeCommonHeaders(px.w)
			if hit.contentType != "" {
				px.w.Header().Set("Content-Type", hit.contentType)
			}
			if hit.etag != "" {
				px.w.Header().Set("ETag", hit.etag)
			}
			if hit.lastModified != "" {
				px.w.Header().Set("Last-Modified", hit.lastModified)
			}
			if hit.contentDisposition != "" {
				px.w.Header().Set("Content-Disposition", hit.contentDisposition)
			}
			px.w.Header().Set("Accept-Ranges", "bytes")
			px.w.Header().Set("Content-Length", strconv.Itoa(len(hit.data)))
			total := "*"
			if hit.totalSize > 0 {
				total = strconv.FormatInt(hit.totalSize, 10)
			}
			px.w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", hit.start, hit.end, total))
			px.w.Header().Set("X-Strmr-Startup-Spool", "hit")
			px.w.WriteHeader(http.StatusPartialContent)
			_, writeErr := px.w.Write(hit.data)
			log.Printf(
				"[video-startup] request=%d range=%q stage=prefix-spool-hit bytes=%d cachedEnd=%d total=%s elapsed=%s",
				px.requestID,
				px.rangeHeader,
				len(hit.data),
				hit.end,
				total,
				time.Since(px.requestStartedAt).Round(time.Millisecond),
			)
			if writeErr != nil && !isClientGone(writeErr) {
				px.ret0, px.ret1 = true, writeErr
				return true
			}
			px.ret0, px.ret1 = true, nil
			return true
		}
	}
	// Snapshot for startup diagnostics only; live opens re-check the cache.
	_, px.usedRedirectCache = px.h.cachedExternalRedirectURL(px.cleanURL)

	var dnsStartedAt time.Time

	var connectStartedAt time.Time

	var tlsStartedAt time.Time

	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			px.traceMu.Lock()
			dnsStartedAt = time.Now()
			px.traceMu.Unlock()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			px.traceMu.Lock()
			if !dnsStartedAt.IsZero() {
				px.dnsDuration = time.Since(dnsStartedAt)
			}
			px.traceMu.Unlock()
		},
		ConnectStart: func(_, _ string) {
			px.traceMu.Lock()
			connectStartedAt = time.Now()
			px.traceMu.Unlock()
		},
		ConnectDone: func(_, _ string, _ error) {
			px.traceMu.Lock()
			if !connectStartedAt.IsZero() {
				px.connectDuration = time.Since(connectStartedAt)
			}
			px.traceMu.Unlock()
		},
		TLSHandshakeStart: func() {
			px.traceMu.Lock()
			tlsStartedAt = time.Now()
			px.traceMu.Unlock()
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			px.traceMu.Lock()
			if !tlsStartedAt.IsZero() {
				px.tlsDuration = time.Since(tlsStartedAt)
			}
			px.traceMu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			px.traceMu.Lock()
			px.gotConnAt = time.Now()
			px.connectionReused = info.Reused
			px.traceMu.Unlock()
		},
		GotFirstResponseByte: func() {
			px.traceMu.Lock()
			px.firstResponseByteAt = time.Now()
			px.traceMu.Unlock()
		},
	}

	buildProxyRequest := func(target string, rangeValue string) (*http.Request, error) {
		proxyReq, requestErr := http.NewRequestWithContext(
			httptrace.WithClientTrace(px.ctx, trace),
			px.r.Method,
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
			px.h.applyExternalUsenetWebDAVAuth(proxyReq)
		}
		return proxyReq, nil
	}

	// doExternalProxyOpen issues one upstream request, refreshing a stale cached
	// redirect once when needed. Caller owns the response body.
	px.doExternalProxyOpen = func(rangeValue string) (*http.Response, error) {
		target, fromCache := px.h.cachedExternalRedirectURL(px.cleanURL)
		if err := requestsecurity.ValidateOutboundURL(px.ctx, target, allowRestricted); err != nil {
			px.h.forgetExternalRedirect(px.cleanURL)
			target = px.cleanURL
			fromCache = false
		}
		proxyReq, reqErr := buildProxyRequest(target, rangeValue)
		if reqErr != nil {
			return nil, reqErr
		}
		videoTracef("[video] external proxy request: method=%s host=%s path=%s range=%q redirectCache=%t",
			proxyReq.Method, proxyReq.URL.Host, proxyReq.URL.Path, rangeValue, fromCache)

		resp, doErr := px.h.externalProxyHTTPClient.Do(proxyReq)
		if doErr != nil && fromCache {
			// A cached signed CDN URL may expire. Retry through the stable addon URL
			// once and refresh the redirect without surfacing a playback error.
			px.h.forgetExternalRedirect(px.cleanURL)
			fromCache = false
			proxyReq, doErr = buildProxyRequest(px.cleanURL, rangeValue)
			if doErr == nil {
				resp, doErr = px.h.externalProxyHTTPClient.Do(proxyReq)
			}
		}
		if doErr != nil {
			return nil, doErr
		}
		if fromCache && shouldForceReresolveForStatus(resp.StatusCode) {
			_ = resp.Body.Close()
			px.h.forgetExternalRedirect(px.cleanURL)
			proxyReq, doErr = buildProxyRequest(px.cleanURL, rangeValue)
			if doErr != nil {
				return nil, doErr
			}
			resp, doErr = px.h.externalProxyHTTPClient.Do(proxyReq)
			if doErr != nil {
				return nil, doErr
			}
		}
		return resp, nil
	}

	px.resp, err = px.doExternalProxyOpen(px.rangeHeader)
	if err != nil {
		if px.startupExperiment {
			log.Printf("[video-startup] request=%d range=%q failed after=%s redirectCache=%t err=%v",
				px.requestID, px.rangeHeader, time.Since(px.requestStartedAt).Round(time.Millisecond), px.usedRedirectCache, err)
		}
		log.Printf("[video] external proxy request failed: %v", err)
		http.Error(px.w, "failed to fetch external stream", http.StatusBadGateway)
		px.ret0, px.ret1 = true, fmt.Errorf("external request: %w", err)
		return true
	}
	return false
}
