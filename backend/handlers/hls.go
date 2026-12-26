package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"novastream/internal/dnscache"
	"novastream/internal/requestsecurity"
	"novastream/internal/streamheaders"
	"novastream/utils"
)

// cdnClient is a shared HTTP client optimized for CDN connections.
// Uses connection pooling with longer idle timeout to reuse connections across seeks.
var cdnClient = newCDNClient()

func newCDNClient() *http.Client {
	transport := &http.Transport{
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 5,
		IdleConnTimeout:     120 * time.Second, // Keep connections alive longer
		DisableCompression:  true,              // Video is already compressed
	}
	dnscache.ConfigureTransport(transport, dnscache.DefaultTTL)

	return &http.Client{
		Timeout:   0, // No timeout - we handle this per-request
		Transport: transport,
	}
}

var hlsRedirectHTTPClient = &http.Client{
	Timeout:   30 * time.Second,
	Transport: cdnClient.Transport,
}

var errExternalStreamPlaceholder = errors.New("external stream resolved to unavailable-content placeholder")

func isHTTPDirectURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// debugReader wraps an io.Reader to log bytes read and detect EOF
type debugReader struct {
	r           io.Reader
	sessionID   string
	bytesRead   int64
	startTime   time.Time
	lastLogTime time.Time
	logInterval time.Duration
	closed      atomic.Bool
}

func newDebugReader(r io.Reader, sessionID string) *debugReader {
	return &debugReader{
		r:           r,
		sessionID:   sessionID,
		startTime:   time.Now(),
		lastLogTime: time.Now(),
		logInterval: 30 * time.Second, // Log progress every 30 seconds
	}
}

func (d *debugReader) Read(p []byte) (n int, err error) {
	n, err = d.r.Read(p)
	if n > 0 {
		d.bytesRead += int64(n)
		// Log progress periodically
		if time.Since(d.lastLogTime) >= d.logInterval {
			elapsed := time.Since(d.startTime)
			mbRead := float64(d.bytesRead) / 1024 / 1024
			mbPerSec := mbRead / elapsed.Seconds()
			log.Printf("[hls] session %s: SOURCE_STREAM progress - %.2f MB read in %v (%.2f MB/s)",
				d.sessionID, mbRead, elapsed.Round(time.Second), mbPerSec)
			d.lastLogTime = time.Now()
		}
	}
	if err != nil {
		elapsed := time.Since(d.startTime)
		mbRead := float64(d.bytesRead) / 1024 / 1024
		if err == io.EOF {
			log.Printf("[hls] session %s: SOURCE_STREAM EOF - total %.2f MB read in %v",
				d.sessionID, mbRead, elapsed.Round(time.Second))
		} else {
			log.Printf("[hls] session %s: SOURCE_STREAM ERROR after %.2f MB in %v: %v",
				d.sessionID, mbRead, elapsed.Round(time.Second), err)
		}
		d.closed.Store(true)
	}
	return n, err
}

// throttledReader wraps an io.Reader and slows down reads when ffmpeg is
// generating segments faster than the player is consuming them.
// This prevents excessive disk usage from buffered segments.
type throttledReader struct {
	r             io.Reader
	session       *HLSSession
	lastThrottle  time.Time
	throttleCount int64
}

// throttlingProxy is an HTTP server that proxies requests to a remote URL
// with throttling support. It allows FFmpeg to use HTTP Range requests for
// seeking while we control the download speed.
type throttlingProxy struct {
	targetURL      string
	requestHeaders map[string]string
	session        *HLSSession
	applyAuth      func(*http.Request)
	server         *http.Server
	port           int
	// monitor records source failures and blocked reads (nil: not watched).
	monitor *hlsSourceMonitor
}

// newThrottlingProxy creates a new throttling proxy for the given URL.
// Returns the proxy and the local URL that FFmpeg should use. monitor (nil:
// none) watches the source reads.
func newThrottlingProxy(targetURL string, session *HLSSession, applyAuth func(*http.Request), monitor *hlsSourceMonitor) (*throttlingProxy, string, error) {
	targetURL, requestHeaders := streamheaders.Extract(targetURL)
	proxy := &throttlingProxy{
		targetURL:      targetURL,
		requestHeaders: requestHeaders,
		session:        session,
		applyAuth:      applyAuth,
		monitor:        monitor,
	}

	// Find a free port
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", fmt.Errorf("failed to find free port: %w", err)
	}
	proxy.port = listener.Addr().(*net.TCPAddr).Port

	mux := http.NewServeMux()
	mux.HandleFunc("/stream", proxy.handleStream)

	proxy.server = &http.Server{
		Handler: mux,
	}

	go func() {
		if err := proxy.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("[hls] session %s: proxy server error: %v", session.ID, err)
		}
	}()

	localURL := fmt.Sprintf("http://127.0.0.1:%d/stream", proxy.port)
	log.Printf("[hls] session %s: started throttling proxy on port %d for upstream: %s", session.ID, proxy.port, requestsecurity.URLForLog(targetURL))

	// Pre-warm the CDN connection by making a HEAD request
	// This establishes TCP + TLS before FFmpeg needs it, reducing seek latency
	// Uses cdnClient for connection pooling - the connection will be reused by handleStream
	go func() {
		warmCtx, warmCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer warmCancel()
		req, err := http.NewRequestWithContext(warmCtx, http.MethodHead, targetURL, nil)
		if err != nil {
			return
		}
		proxy.applyRequestAuth(req)
		resp, err := cdnClient.Do(req)
		if err != nil {
			log.Printf("[hls] session %s: CDN warm-up failed (non-fatal): %v", session.ID, err)
			return
		}
		resp.Body.Close()
		log.Printf("[hls] session %s: CDN connection pre-warmed", session.ID)
	}()

	return proxy, localURL, nil
}

func (p *throttlingProxy) handleStream(w http.ResponseWriter, r *http.Request) {
	// Encode URL properly (handles spaces and special characters)
	encodedURL, err := utils.EncodeURLWithSpaces(p.targetURL)
	if err != nil {
		log.Printf("[hls] session %s: failed to encode URL: %v", p.session.ID, err)
		http.Error(w, "failed to encode URL", http.StatusInternalServerError)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, encodedURL, nil)
	if err != nil {
		log.Printf("[hls] session %s: failed to create request: %v", p.session.ID, err)
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return
	}

	// Extract userinfo from URL and set Basic Auth header
	// Go's http.Client doesn't automatically use URL-embedded credentials
	p.applyRequestAuth(req)

	// Forward Range header for seeking support
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
		log.Printf("[hls] session %s: proxy forwarding Range: %s", p.session.ID, rangeHeader)
	}

	// Make request to target using cdnClient for connection pooling
	resp, err := cdnClient.Do(req)
	if err != nil {
		log.Printf("[hls] session %s: proxy request failed: %v", p.session.ID, err)
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Log upstream response status for debugging
	if resp.StatusCode >= 400 {
		log.Printf("[hls] session %s: proxy upstream returned %d %s for target: %s (requestPath=%q fromClient=%q)", p.session.ID, resp.StatusCode, resp.Status, requestsecurity.URLForLog(encodedURL), req.URL.Path, r.URL.Path)
		p.monitor.upstreamStatus(resp.StatusCode)
	} else if resp.StatusCode < 300 {
		p.monitor.upstreamStatus(resp.StatusCode) // the source answers again
	}

	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// Wrap with throttled reader and copy to response. The monitor sits
	// below the throttle: only time spent waiting on the upstream counts as
	// a blocked source read.
	var body io.Reader = resp.Body
	if resp.StatusCode < 300 {
		offset, _ := parseRangeStart(r.Header.Get("Range"))
		body = p.monitor.wrap(resp.Body, req.URL, offset)
	}
	throttled := newThrottledReader(body, p.session)
	_, err = io.Copy(w, throttled)
	if err != nil && err != context.Canceled {
		log.Printf("[hls] session %s: proxy copy error: %v", p.session.ID, err)
	}
}

func (p *throttlingProxy) applyRequestAuth(req *http.Request) {
	if req == nil {
		return
	}
	streamheaders.Apply(req.Header, p.requestHeaders)
	if parsedURL, parseErr := url.Parse(p.targetURL); parseErr == nil && parsedURL.User != nil {
		password, _ := parsedURL.User.Password()
		req.SetBasicAuth(parsedURL.User.Username(), password)
		return
	}
	if p.applyAuth != nil {
		p.applyAuth(req)
	}
}

func (p *throttlingProxy) Close() {
	if p.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		p.server.Shutdown(ctx)
		log.Printf("[hls] session %s: stopped throttling proxy on port %d", p.session.ID, p.port)
	}
}

func newThrottledReader(r io.Reader, session *HLSSession) *throttledReader {
	return &throttledReader{
		r:       r,
		session: session,
	}
}

func (t *throttledReader) Read(p []byte) (n int, err error) {
	// Check how far ahead ffmpeg is compared to player requests
	t.session.mu.RLock()
	maxRequested := t.session.MaxSegmentRequested
	sessionID := t.session.ID
	outputDir := t.session.OutputDir
	startSegment := t.session.SegmentStartNumber
	// TESTING: hasDV/hasHDR unused since we always use .m4s
	_ = t.session.HasDV
	_ = t.session.HasHDR
	t.session.mu.RUnlock()

	// Check actual segment files on disk (more accurate than SegmentsCreated counter)
	// Glob for both .m4s (fMP4) and .ts (MPEG-TS) segments
	segmentFiles, _ := filepath.Glob(filepath.Join(outputDir, "segment*.m4s"))
	if len(segmentFiles) == 0 {
		segmentFiles, _ = filepath.Glob(filepath.Join(outputDir, "segment*.ts"))
	}
	if len(segmentFiles) == 0 { // stable copy fMP4 writes segmentN.mp4
		segmentFiles, _ = filepath.Glob(filepath.Join(outputDir, "segment*.mp4"))
	}

	// Find highest segment number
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

	if highestSegment >= 0 {
		// Until the player requests a segment, it counts as being at the one FFmpeg
		// started from (0, or a resume point's segment on a whole-title timeline).
		// This ensures throttling applies uniformly to all sessions including prequeue
		effectiveMaxRequested := max(maxRequested, startSegment, 0)

		bufferAhead := highestSegment - effectiveMaxRequested

		// Throttle when 15+ segments ahead (~30 seconds at 2s/segment)
		const throttleStartThreshold = 15
		if bufferAhead > throttleStartThreshold {
			excessSegments := bufferAhead - throttleStartThreshold
			delayMs := 500 + (excessSegments * 100) // 500ms base + 100ms per excess segment

			// Cap at 15 seconds to avoid HTTP connection timeouts from the source
			if delayMs > 15000 {
				delayMs = 15000
			}

			time.Sleep(time.Duration(delayMs) * time.Millisecond)
			t.throttleCount++

			// Log throttling periodically (every 10 seconds)
			if time.Since(t.lastThrottle) > 10*time.Second {
				log.Printf("[hls] session %s: THROTTLE - %d segments ahead (highest=%d, requested=%d), delay=%dms, total throttles=%d",
					sessionID, bufferAhead, highestSegment, maxRequested, delayMs, t.throttleCount)
				t.lastThrottle = time.Now()
			}
		}
	}

	return t.r.Read(p)
}
