package usenetpool

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// drainTime estimates how long v5 needs to drain the rest of a cancelled
// body: nothing when the rest is over v5's 1 MiB drain limit (it closes the
// connection instead), otherwise the rest at the provider's recent speed.
func (pr *provider) drainTime(got, partSize int64) time.Duration {
	if partSize <= 0 {
		partSize = assumedPartSize
	}
	rest := partSize - got
	if rest <= 0 || rest > 1<<20 {
		return 0
	}
	msPerMB, _, _ := pr.speed.stats(nowFunc())
	if msPerMB <= 0 {
		msPerMB = 1000 // unmeasured: assume 1 MB/s
	}
	d := time.Duration(float64(rest) / (1 << 20) * msPerMB * float64(time.Millisecond))
	return min(d, maxDrainHold)
}

// safeWriter passes bytes on to the caller's writer and counts them. A write
// error is kept and the request cancelled, but never returned to v5: v5 would
// stop reading mid-article and leave the rest on the connection for the next
// request. Once finish is called, late writes are dropped.
type safeWriter struct {
	mu      sync.Mutex
	w       io.Writer
	n       int64
	err     error
	done    bool
	cancel  context.CancelFunc
	started *atomic.Bool
}

func (s *safeWriter) Write(b []byte) (int, error) {
	if s.started != nil {
		s.started.Store(true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || s.err != nil {
		return len(b), nil
	}
	n, err := s.w.Write(b)
	s.n += int64(n)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.err = err
		s.cancel()
	}
	return len(b), nil
}

func (s *safeWriter) finish() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	return s.n, s.err
}

// Quit implements Pool.
func (p *pool) Quit() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, pr := range p.providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = pr.client.Close()
		}()
	}
	wg.Wait()
}

// mustDial reports whether pr has no open connection to spare for a request
// that already holds one of its slots: v5 then dials before sending BODY.
func (p *pool) mustDial(pr *provider) bool {
	if pr.client == nil {
		return false
	}
	p.mu.Lock()
	others := pr.inUse - 1
	p.mu.Unlock()
	open := 0
	for _, ps := range pr.client.Stats().Providers {
		open += ps.ActiveConnections
	}
	return open <= others
}
