package hlsrelay

import (
	"context"
	"io"
	"net/http"
	"time"
)

// upstreamRetryDelays are the pauses before each retry of a transiently failed upstream fetch.
// Some live providers (e.g. Kaizu via nuviosports) answer an occasional segment or playlist with
// 502/503 under load; players such as ExoPlayer/AVPlayer retry, but FFmpeg's HLS demuxer skips
// a failed segment at once, and at startup that leaves no first byte before the deadline.
var upstreamRetryDelays = []time.Duration{400 * time.Millisecond, 800 * time.Millisecond, 1500 * time.Millisecond}

func transientUpstreamStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// doWithRetry sends req, retrying network errors and transient statuses while ctx allows.
// The last response (successful or not) is returned to the caller, who closes its body.
func doWithRetry(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := client.Do(req.Clone(ctx))
		retryable := err != nil || transientUpstreamStatus(resp.StatusCode)
		if !retryable || attempt >= len(upstreamRetryDelays) || ctx.Err() != nil {
			return resp, err
		}
		if resp != nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
			resp.Body.Close()
		}
		timer := time.NewTimer(upstreamRetryDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
