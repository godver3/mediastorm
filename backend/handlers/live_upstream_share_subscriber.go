package handlers

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/internal/netproxy"
	"novastream/internal/requestsecurity"
)

func (u *liveUpstream) newSubscriber() *liveUpstreamSubscriber {
	sub := &liveUpstreamSubscriber{
		upstream: u,
		chunks:   make(chan []byte, liveUpstreamSubscriberSlots),
		done:     make(chan struct{}),
	}
	u.mu.Lock()
	u.subscribers[sub] = struct{}{}
	u.mu.Unlock()
	return sub
}

// attach adds a late subscriber, seeding it with recent bytes so its FFmpeg can probe and cut a
// first segment without waiting for realtime input.
func (u *liveUpstream) attach() *liveUpstreamSubscriber {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ended {
		return nil
	}
	sub := &liveUpstreamSubscriber{
		upstream: u,
		chunks:   make(chan []byte, liveUpstreamSubscriberSlots+len(u.prime)),
		done:     make(chan struct{}),
	}
	for i, chunk := range u.prime {
		if i == 0 {
			chunk = alignToTransportStream(chunk)
		}
		if len(chunk) > 0 {
			sub.queued.Add(int64(len(chunk)))
			sub.chunks <- chunk
		}
	}
	u.subscribers[sub] = struct{}{}
	return sub
}

func (u *liveUpstream) waitRemoved() {
	for {
		u.hub.mu.Lock()
		current := u.hub.streams[u.key]
		u.hub.mu.Unlock()
		if current != u {
			return
		}
		select {
		case <-u.ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (u *liveUpstream) run(body io.ReadCloser) {
	reconnects := 0
	var openErr error
	for {
		started := time.Now()
		received, err := u.pump(body)
		if u.ctx.Err() != nil {
			return
		}
		if openErr != nil {
			err, openErr = openErr, nil
		}
		if !u.source.reconnect {
			u.finish(err)
			return
		}
		// Only a connection that actually held up earns a fresh budget; one that drops right
		// after connecting (account limit, dead channel) must not be reopened forever.
		if received && time.Since(started) >= liveUpstreamHealthyAfter {
			reconnects = 0
		}
		if reconnects >= liveUpstreamMaxReconnects {
			log.Printf("[live-upstream] %s: giving up after %d reconnects: %v", u.label, reconnects, err)
			u.finish(err)
			return
		}
		reconnects++
		delay := time.Duration(reconnects) * 500 * time.Millisecond
		log.Printf("[live-upstream] %s: upstream ended (%v), reconnecting in %v (attempt %d, %d viewer(s))",
			u.label, err, delay, reconnects, u.subscriberCount())
		select {
		case <-u.ctx.Done():
			return
		case <-time.After(delay):
		}
		next, nextErr := u.source.open(u.ctx)
		if nextErr != nil {
			if u.ctx.Err() != nil {
				return
			}
			// An empty body lets the loop count this as one more failed attempt.
			openErr = nextErr
			body = io.NopCloser(bytes.NewReader(nil))
			continue
		}
		u.mu.Lock()
		if u.ended {
			u.mu.Unlock()
			_ = next.Close()
			return
		}
		u.body = next
		u.mu.Unlock()
		body = next
	}
}

// pump copies one upstream connection to every subscriber until it fails or goes silent.
func (u *liveUpstream) pump(body io.ReadCloser) (received bool, err error) {
	defer body.Close()
	watchdog := time.AfterFunc(liveUpstreamReadTimeout, func() { _ = body.Close() })
	defer watchdog.Stop()
	for {
		chunk := make([]byte, liveUpstreamReadChunk)
		n, readErr := body.Read(chunk)
		if n > 0 {
			watchdog.Reset(liveUpstreamReadTimeout)
			received = true
			u.broadcast(chunk[:n])
		}
		if readErr != nil {
			return received, readErr
		}
	}
}

func (u *liveUpstream) broadcast(chunk []byte) {
	u.mu.Lock()
	u.prime = append(u.prime, chunk)
	u.primeBytes += len(chunk)
	for u.primeBytes-len(u.prime[0]) >= liveUpstreamPrimeBytes {
		u.primeBytes -= len(u.prime[0])
		u.prime = u.prime[1:]
	}
	lagged := false
	for sub := range u.subscribers {
		if sub.queued.Load()+int64(len(chunk)) <= liveUpstreamSubscriberLag {
			sub.queued.Add(int64(len(chunk)))
			select {
			case sub.chunks <- chunk:
				continue
			default:
				sub.queued.Add(-int64(len(chunk)))
			}
		}
		{
			lagged = true
			// A reader that cannot keep up with realtime would otherwise stall everyone else.
			// Dropping it ends that FFmpeg; its supervisor restarts and re-subscribes.
			delete(u.subscribers, sub)
			sub.fail(errLiveUpstreamLag)
		}
	}
	// Same "last viewer left" path as release(): a dropped laggard that was the final
	// subscriber must not leave the provider connection open with nobody watching.
	last := len(u.subscribers) == 0 && !u.ended && lagged
	if last {
		u.ended = true
	}
	u.mu.Unlock()
	if last {
		log.Printf("[live-upstream] %s: last viewer dropped (lag), closing upstream", u.label)
		u.finish(io.EOF)
	}
}

func (u *liveUpstream) subscriberCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.subscribers)
}

// finish ends the upstream for every subscriber and removes it from the hub.
func (u *liveUpstream) finish(err error) {
	u.hub.mu.Lock()
	if u.hub.streams[u.key] == u {
		delete(u.hub.streams, u.key)
	}
	u.hub.mu.Unlock()

	u.mu.Lock()
	u.ended = true
	subscribers := u.subscribers
	u.subscribers = make(map[*liveUpstreamSubscriber]struct{})
	body := u.body
	u.prime = nil
	u.primeBytes = 0
	u.mu.Unlock()

	u.cancel()
	if body != nil {
		_ = body.Close()
	}
	for sub := range subscribers {
		sub.fail(err)
	}
}

// release drops one subscriber. The last one closes the provider connection before returning, so
// a supervisor restart or channel switch never overlaps it with the next connection.
func (u *liveUpstream) release(sub *liveUpstreamSubscriber) {
	u.mu.Lock()
	if _, ok := u.subscribers[sub]; !ok {
		u.mu.Unlock()
		return
	}
	delete(u.subscribers, sub)
	last := len(u.subscribers) == 0 && !u.ended
	if last {
		// Claimed under the lock so a session attaching right now opens a fresh upstream
		// instead of joining one that is about to close.
		u.ended = true
	}
	u.mu.Unlock()
	if last {
		log.Printf("[live-upstream] %s: last viewer left, closing upstream", u.label)
		u.finish(io.EOF)
	}
}

func (s *liveUpstreamSubscriber) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	s.closeOnce.Do(func() { close(s.done) })
}

func (s *liveUpstreamSubscriber) Read(p []byte) (int, error) {
	if len(s.pending) == 0 {
		select {
		case chunk := <-s.chunks:
			s.queued.Add(-int64(len(chunk)))
			s.pending = chunk
		case <-s.done:
			// Deliver what was queued before the end, then the reason.
			select {
			case chunk := <-s.chunks:
				s.pending = chunk
			default:
				s.mu.Lock()
				err := s.err
				s.mu.Unlock()
				if err == nil {
					err = io.EOF
				}
				return 0, err
			}
		}
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *liveUpstreamSubscriber) Close() error {
	s.upstream.release(s)
	s.fail(io.EOF)
	return nil
}

// alignToTransportStream drops a partial leading packet so a late joiner starts on a TS packet
// boundary. FFmpeg would resync anyway; aligning just keeps the first probe clean.
func alignToTransportStream(chunk []byte) []byte {
	for i := 0; i < len(chunk) && i < mpegTSPacketSize; i++ {
		if chunk[i] != mpegTSSyncByte {
			continue
		}
		if next := i + mpegTSPacketSize; next >= len(chunk) || chunk[next] == mpegTSSyncByte {
			return chunk[i:]
		}
	}
	return chunk
}

// openLiveUpstream describes the provider connection for a session's channel.
func openLiveUpstream(session *HLSSession) liveUpstreamSource {
	path := session.Path
	tuning := session.LiveTuning
	if tuning.HDHomeRunInput {
		return liveUpstreamSource{open: func(ctx context.Context) (io.ReadCloser, error) {
			return openHDHomeRunStream(ctx, path, tuning.ProxyURL)
		}}
	}
	return liveUpstreamSource{reconnect: true, open: func(ctx context.Context) (io.ReadCloser, error) {
		client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{ResponseHeaderTimeout: 15 * time.Second}, tuning.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("create live client: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, fmt.Errorf("prepare live request: %w", err)
		}
		req.Header.Set("User-Agent", liveStreamUserAgent)
		applyRequestHeaders(req.Header, tuning.RequestHeaders)
		resp, err := client.Do(req)
		if err != nil {
			client.CloseIdleConnections()
			return nil, fmt.Errorf("open live stream %s: %w", requestsecurity.URLForLog(path), err)
		}
		if resp.StatusCode >= http.StatusBadRequest {
			resp.Body.Close()
			client.CloseIdleConnections()
			return nil, fmt.Errorf("live stream returned status %d", resp.StatusCode)
		}
		contentType := strings.ToLower(resp.Header.Get("Content-Type"))
		reader := bufio.NewReaderSize(resp.Body, liveUpstreamReadChunk)
		head, _ := reader.Peek(7)
		if strings.Contains(contentType, "mpegurl") || bytes.HasPrefix(head, []byte("#EXTM3U")) {
			resp.Body.Close()
			client.CloseIdleConnections()
			return nil, errLiveUpstreamNotTS
		}
		return liveUpstreamBody{Reader: reader, body: resp.Body, client: client}, nil
	}}
}

type liveUpstreamBody struct {
	io.Reader
	body   io.Closer
	client *http.Client
}

func (b liveUpstreamBody) Close() error {
	err := b.body.Close()
	b.client.CloseIdleConnections()
	return err
}
