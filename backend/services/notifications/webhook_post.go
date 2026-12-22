package notifications

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"time"
)

const (
	// Creating a message is not idempotent, and Discord only reveals the message
	// ID in its reply, so wait much longer for it than for edits and deletes.
	defaultPostTimeout       = 30 * time.Second
	idempotentRequestTimeout = 10 * time.Second
	// deliveryTimeout covers all attempts of one queued delivery.
	deliveryTimeout = 45 * time.Second
)

// errPostMayHaveLanded marks a failed POST that the destination may still have
// processed. Sending it again could create a duplicate message.
var errPostMayHaveLanded = errors.New("message may already have been posted")

// postWebhook creates a message and returns the response body. Errors wrap
// errPostMayHaveLanded unless the request certainly had no effect.
func (s *Service) postWebhook(ctx context.Context, rawURL string, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s.postTimeout)
	defer cancel()
	// Until a connection is obtained, nothing can have reached the destination.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mediastorm-notifications/1.0")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		err = withoutRequestURL(err)
		if connected.Load() {
			return nil, fmt.Errorf("%w: %w", errPostMayHaveLanded, err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := fmt.Errorf("destination returned HTTP %d", resp.StatusCode)
		if resp.StatusCode == http.StatusGatewayTimeout {
			return nil, fmt.Errorf("%w: %w", errPostMayHaveLanded, err)
		}
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: read response: %w", errPostMayHaveLanded, err)
	}
	return body, nil
}

// withoutRequestURL drops the URL that net/http puts in its errors: webhook
// URLs contain the token, and these errors are logged.
func withoutRequestURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}
