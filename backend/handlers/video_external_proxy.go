package handlers

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// proxyExternalURL proxies a pre-resolved external URL (e.g., from AIOStreams) to the client.
// It supports range requests for seeking and passes through the response from the remote server.
func (h *VideoHandler) proxyExternalURL(w http.ResponseWriter, r *http.Request, externalURL string) (bool, error) {
	px := &externalProxyRun{h: h, w: w, r: r, externalURL: externalURL}
	if px.prepareExternalRequest() {
		return px.ret0, px.ret1
	}

	defer func() {
		if px.resp != nil && px.resp.Body != nil {
			_ = px.resp.Body.Close()
		}
	}()
	if px.writeExternalResponseHeaders() {
		return px.ret0, px.ret1
	}

	defer px.tracker.EndStream(px.streamID)

	stopUpstreamStarvationWatch := monitorPipelineStarvation(
		px.ctx,
		&px.upstreamWatch,
		pipelineStarvationTimeout,
		pipelineStarvationCheckInterval,
		func(blockedFor time.Duration) bool {
			marked := px.tracker.MarkPlaybackMigration(px.streamID, "backend-starvation")
			if marked {
				log.Printf("[stream-migration] upstream starvation detected in external proxy: host=%q path=%q blockedFor=%v streamID=%s",
					px.parsedURL.Host, px.parsedURL.Path, blockedFor.Round(time.Millisecond), px.streamID)
			} else {
				log.Printf("[stream-health] upstream read blocked in external proxy without playback metadata: host=%q path=%q blockedFor=%v streamID=%s",
					px.parsedURL.Host, px.parsedURL.Path, blockedFor.Round(time.Millisecond), px.streamID)
			}
			return true
		},
	)

	defer stopUpstreamStarvationWatch()
	if px.streamExternalBody() {
		return px.ret0, px.ret1
	}
	return px.ret0, px.ret1
}

// externalProxyRun carries what the phases of proxyExternalURL share.
type externalProxyRun struct {
	h                   *VideoHandler
	w                   http.ResponseWriter
	r                   *http.Request
	externalURL         string
	streamPath          string
	cleanURL            string
	parsedURL           *url.URL
	requestStartedAt    time.Time
	startupExperiment   bool
	requestID           uint64
	validatedAt         time.Time
	ctx                 context.Context
	rangeHeader         string
	usedRedirectCache   bool
	traceMu             sync.Mutex
	dnsDuration         time.Duration
	connectDuration     time.Duration
	tlsDuration         time.Duration
	gotConnAt           time.Time
	connectionReused    bool
	firstResponseByteAt time.Time
	doExternalProxyOpen func(rangeValue string) (*http.Response, error)
	resp                *http.Response
	logStartupTiming    func(stage string)
	responseTotalSize   int64
	clientRangeStart    int64
	clientRangeEnd      int64
	clientHasEnd        bool
	spoolPrefix         bool
	spoolReadOffset     int64
	tracker             *StreamTracker
	expectedLength      int64
	streamID            string
	bytesCounter        *int64
	actCounter          *int64
	upstreamWatch       pipelineBlockWatch
	ret0                bool
	ret1                error
}
