package debrid

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	realDebridRateLimitBaseDelay = 2 * time.Second
	realDebridRateLimitMaxDelay  = 2 * time.Minute
)

// RealDebridClient handles API interactions with Real-Debrid service.
// It implements the Provider interface.
type RealDebridClient struct {
	apiKey      string
	httpClient  *http.Client
	baseURL     string
	rateLimiter *realDebridRateLimiter
}

type realDebridRateLimiter struct {
	mu         sync.Mutex
	nextAt     time.Time
	delay      time.Duration
	lastUpdate time.Time
}

var realDebridRateLimiters sync.Map

// Ensure RealDebridClient implements Provider interface.
var _ Provider = (*RealDebridClient)(nil)

// NewRealDebridClient creates a new Real-Debrid API client.
func NewRealDebridClient(apiKey string) *RealDebridClient {
	trimmedKey := strings.TrimSpace(apiKey)
	return &RealDebridClient{
		apiKey:      trimmedKey,
		httpClient:  newProviderAPIClient(nil, "Real-Debrid"),
		baseURL:     "https://api.real-debrid.com/rest/1.0",
		rateLimiter: realDebridRateLimiterForKey(trimmedKey),
	}
}

// Name returns the provider identifier.
func (c *RealDebridClient) Name() string {
	return "realdebrid"
}

func init() {
	RegisterProvider("realdebrid", func(apiKey string) Provider {
		return NewRealDebridClient(apiKey)
	})
}

func realDebridRateLimiterForKey(apiKey string) *realDebridRateLimiter {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		key = "default"
	}
	limiter, _ := realDebridRateLimiters.LoadOrStore(key, &realDebridRateLimiter{})
	return limiter.(*realDebridRateLimiter)
}

func (l *realDebridRateLimiter) delayUntil(now time.Time) time.Duration {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nextAt.IsZero() || !now.Before(l.nextAt) {
		return 0
	}
	return l.nextAt.Sub(now)
}

func (l *realDebridRateLimiter) recordRateLimit(now time.Time, retryAfter time.Duration) time.Duration {
	if l == nil {
		return retryAfter
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	delay := realDebridRateLimitBaseDelay
	if l.delay > 0 {
		delay = l.delay * 2
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > realDebridRateLimitMaxDelay {
		delay = realDebridRateLimitMaxDelay
	}

	l.delay = delay
	l.nextAt = now.Add(delay)
	l.lastUpdate = now
	return delay
}

func (l *realDebridRateLimiter) recordSuccess(now time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.nextAt.IsZero() && now.Before(l.nextAt) {
		return
	}

	if l.delay <= realDebridRateLimitBaseDelay {
		l.delay = 0
		l.nextAt = time.Time{}
	} else {
		l.delay /= 2
	}
	l.lastUpdate = now
}

// WaitForRateLimit blocks until an active rate-limit slowdown has passed.
// The resolution circuit calls it before starting the per-call API timeout,
// so time spent pacing never counts as a slow provider.
func (c *RealDebridClient) WaitForRateLimit(ctx context.Context) error {
	return c.waitForRateLimit(ctx)
}

// rateLimitWaitFits reports whether waiting delay still leaves time before
// ctx's deadline; when it doesn't, the caller fails with ErrProviderRateLimited
// instead of running into a deadline that looks like a provider outage.
func rateLimitWaitFits(ctx context.Context, delay time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) > delay
}

func (c *RealDebridClient) waitForRateLimit(ctx context.Context) error {
	delay := c.rateLimiter.delayUntil(time.Now())
	if delay <= 0 {
		return nil
	}
	if !rateLimitWaitFits(ctx, delay) {
		return fmt.Errorf("%w: real-debrid slowdown active for %v", ErrProviderRateLimited, delay.Round(time.Millisecond))
	}
	log.Printf("[realdebrid] rate limit slowdown active, waiting %v before next request", delay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ErrorResponse represents a Real-Debrid API error response.
type ErrorResponse struct {
	Error     string `json:"error"`
	ErrorCode int    `json:"error_code"`
}

// ensureReplayableBody buffers the request body so it can be replayed between retries.
func ensureReplayableBody(req *http.Request) error {
	if req == nil {
		return fmt.Errorf("request is nil")
	}

	if req.Body == nil || req.Body == http.NoBody || req.GetBody != nil {
		return nil
	}

	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		return fmt.Errorf("buffer request body: %w", err)
	}
	_ = req.Body.Close()

	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyBytes)), nil
	}

	bodyCopy, err := req.GetBody()
	if err != nil {
		return fmt.Errorf("rewind request body: %w", err)
	}

	req.Body = bodyCopy
	req.ContentLength = int64(len(bodyBytes))

	return nil
}

// resetRequestBody rewinds the request body for the next retry attempt.
func resetRequestBody(req *http.Request) error {
	if req == nil || req.GetBody == nil {
		return nil
	}

	bodyCopy, err := req.GetBody()
	if err != nil {
		return err
	}

	req.Body = bodyCopy
	return nil
}

// doWithRetry performs an HTTP request with exponential backoff for 429 and transient 503 errors.
// Request bodies are buffered as needed so POST requests can be replayed between retries.
func (c *RealDebridClient) doWithRetry(req *http.Request, maxRetries int) (*http.Response, error) {
	var resp *http.Response
	var err error

	if err := ensureReplayableBody(req); err != nil {
		return nil, err
	}

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := c.waitForRateLimit(req.Context()); err != nil {
			return nil, err
		}

		if attempt > 0 {
			if err := resetRequestBody(req); err != nil {
				return nil, fmt.Errorf("reset request body: %w", err)
			}
		}

		resp, err = c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}

		// Check if we should retry this error
		shouldRetry, retryReason := c.shouldRetryError(resp)
		if !shouldRetry {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				c.rateLimiter.recordSuccess(time.Now())
			}
			return resp, nil
		}

		// Read the error body for logging
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()

		delay := c.calculateRetryDelay(resp, attempt)
		if resp.StatusCode == http.StatusTooManyRequests {
			delay = c.rateLimiter.recordRateLimit(time.Now(), delay)
		}

		// Don't retry on last attempt
		if attempt == maxRetries {
			log.Printf("[realdebrid] %s after %d retries: %s", retryReason, maxRetries, string(body))
			// Return a new error response with the original status
			return &http.Response{
				StatusCode: resp.StatusCode,
				Status:     resp.Status,
				Body:       io.NopCloser(strings.NewReader(string(body))),
				Header:     resp.Header,
			}, nil
		}

		log.Printf("[realdebrid] %s, retrying in %v (attempt %d/%d): %s",
			retryReason, delay, attempt+1, maxRetries, string(body))

		if resp.StatusCode == http.StatusTooManyRequests && !rateLimitWaitFits(req.Context(), delay) {
			return nil, fmt.Errorf("%w: real-debrid asked to retry in %v", ErrProviderRateLimited, delay)
		}

		select {
		case <-time.After(delay):
			// Continue to next attempt
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}

	return resp, nil
}

// replayBody reads from a replay reader but closes the original body.
type replayBody struct {
	io.Reader
	closer io.Closer
}

func (b *replayBody) Close() error { return b.closer.Close() }
