package handlers

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"novastream/services/streaming"
)

const (
	poolMaxSlotsPerFile = 4                 // max concurrent CDN connections per file
	poolSlotBufferMax   = 32 * 1024 * 1024  // 32MB sliding window buffer per slot
	poolSlotBufferTrim  = 24 * 1024 * 1024  // trim to 24MB when buffer exceeds max
	poolSlotIdleTimeout = 30 * time.Second  // evict slots with no readers for this long
	poolReaperInterval  = 10 * time.Second  // how often to check for idle slots
	poolSlotReadChunk   = 256 * 1024        // 256KB CDN read chunks
	poolSlotBufferHard  = 128 * 1024 * 1024 // 128MB hard limit per slot (when readers prevent trim)
	poolMaxWaitAhead    = 8 * 1024 * 1024   // reuse slot if CDN reader is within 8MB of target
	poolWaitTimeout     = 10 * time.Second  // max time to wait for CDN reader to reach target
	poolMinPreBuffer    = 4 * 1024 * 1024   // 4MB minimum buffer before serving starts (prevents stalls on 4K)
	poolUpstreamStall   = 6 * time.Second   // reopen a body that stops yielding bytes while playback is active
	poolMaxReconnects   = 2                 // consecutive no-progress reconnects before failing the slot
)

func initialPreBufferTarget(reqStart, reqEnd, totalSize int64) int64 {
	target := int64(poolMinPreBuffer)
	if reqEnd >= reqStart {
		if requested := reqEnd - reqStart + 1; requested > 0 && requested < target {
			target = requested
		}
	}
	if totalSize > 0 && reqStart < totalSize {
		if remaining := totalSize - reqStart; remaining > 0 && remaining < target {
			target = remaining
		}
	}
	return target
}

// streamPool maintains persistent CDN connections that survive client disconnects.
// This prevents seek storms when players (e.g., KSPlayer) alternate between audio
// and video track positions in non-interleaved MP4 files. Instead of creating a
// new CDN connection for each seek request, the pool keeps reading ahead from the
// CDN in the background, so subsequent requests at nearby positions are served
// instantly from the buffer.
type streamPool struct {
	mu            sync.RWMutex
	creationMu    sync.Mutex // protects creationGates; never held during provider I/O
	creationGates map[string]*poolCreationGate
	files         map[string][]*poolSlot
	done          chan struct{}
	failures      *streamFailureRegistry
}

type poolCreationGate struct {
	semaphore chan struct{}
	refs      int
}

type poolSlot struct {
	mu sync.Mutex

	// File position and buffer
	path      string
	startByte int64  // file offset corresponding to data[0]
	data      []byte // sliding window buffer (grows, trimmed at poolSlotBufferMax)

	// CDN connection state
	cdnDone  bool  // background reader finished (EOF or error)
	cdnErr   error // terminal error from CDN
	ctx      context.Context
	cancel   context.CancelFunc
	failures *streamFailureRegistry
	streamer streaming.Provider

	// Tests can shorten the watchdog without weakening the production timeout.
	readStallTimeout time.Duration

	// Metadata from CDN response
	totalSize   int64  // total file size (from Content-Range header)
	filename    string // filename for display headers
	respStatus  int    // HTTP status from CDN (usually 206)
	contentType string // Content-Type from CDN

	// Usage tracking
	lastAccess      time.Time
	readers         int32 // atomic: active reader count
	minReaderPos    int64 // lowest active reader position (updated from readerPositions under mu)
	nextReaderID    uint64
	readerPositions map[uint64]int64
	totalRead       int64 // cumulative bytes read from CDN into this slot
	lastReadAt      time.Time
	readStartedAt   time.Time

	// Notification: closed when new data is written, then replaced with a fresh channel
	signal chan struct{}

	// Notification: closed and replaced while holding mu whenever the active
	// reader count changes. The background reader uses this separate channel to
	// pause the upstream connection while nobody is consuming the slot without
	// missing a reconnect that races with entering the wait.
	readerChanged chan struct{}
}

func (s *poolSlot) updateMinReaderPosLocked() {
	if len(s.readerPositions) == 0 {
		s.minReaderPos = s.startByte + int64(len(s.data))
		return
	}
	first := true
	for _, pos := range s.readerPositions {
		if first || pos < s.minReaderPos {
			s.minReaderPos = pos
			first = false
		}
	}
}

// trimConsumedBufferLocked shrinks the sliding window toward targetBytes without
// discarding a byte that any active reader has not consumed. s.mu must be held.
func (s *poolSlot) trimConsumedBufferLocked(targetBytes int) int {
	if targetBytes < 0 || len(s.data) <= targetBytes {
		return 0
	}
	safeTrimTo := s.minReaderPos
	if atomic.LoadInt32(&s.readers) == 0 {
		safeTrimTo = s.startByte + int64(len(s.data))
	}
	maxTrim := int(safeTrimTo - s.startByte)
	if maxTrim <= 0 {
		return 0
	}
	trimAmount := len(s.data) - targetBytes
	if trimAmount > maxTrim {
		trimAmount = maxTrim
	}
	if trimAmount <= 0 {
		return 0
	}
	remaining := len(s.data) - trimAmount
	// Compact in place. Allocating and copying a fresh 24-32 MiB window on
	// every trim creates exactly the kind of transient memory/CPU pressure that
	// can feed back into player delivery while a migration is already active.
	copy(s.data[:remaining], s.data[trimAmount:])
	s.data = s.data[:remaining]
	s.startByte += int64(trimAmount)
	return trimAmount
}

func (s *poolSlot) registerReader(pos int64) uint64 {
	s.mu.Lock()
	readerID := s.registerReaderLocked(pos)
	s.mu.Unlock()
	return readerID
}

// registerReaderLocked pins a slot before the pool membership lock is released,
// preventing the reaper or capacity eviction from cancelling a slot between
// lookup and reader registration. s.mu must be held by the caller.
func (s *poolSlot) registerReaderLocked(pos int64) uint64 {
	s.nextReaderID++
	readerID := s.nextReaderID
	if s.readerPositions == nil {
		s.readerPositions = make(map[uint64]int64)
	}
	s.readerPositions[readerID] = pos
	s.updateMinReaderPosLocked()
	atomic.AddInt32(&s.readers, 1)
	s.notifyReaderChangedLocked()
	return readerID
}

func (s *poolSlot) updateReaderPosition(readerID uint64, pos int64) {
	s.mu.Lock()
	if _, ok := s.readerPositions[readerID]; ok {
		s.readerPositions[readerID] = pos
		s.updateMinReaderPosLocked()
	}
	s.mu.Unlock()
}

func (s *poolSlot) unregisterReader(readerID uint64) {
	s.mu.Lock()
	if _, ok := s.readerPositions[readerID]; !ok {
		s.mu.Unlock()
		return
	}
	delete(s.readerPositions, readerID)
	s.updateMinReaderPosLocked()
	atomic.AddInt32(&s.readers, -1)
	s.notifyReaderChangedLocked()
	s.mu.Unlock()
}

// notifyReaderChangedLocked wakes waiters without a gap between publishing the
// replacement channel and closing the old one. s.mu must be held by the caller.
func (s *poolSlot) notifyReaderChangedLocked() {
	if s.readerChanged == nil {
		s.readerChanged = make(chan struct{})
		return
	}
	old := s.readerChanged
	s.readerChanged = make(chan struct{})
	close(old)
}

// waitForActiveReader pauses upstream read-ahead while the slot is orphaned.
// Checking the count and capturing readerChanged under the same lock as
// registerReader prevents a reconnect from being lost between those actions.
func (s *poolSlot) waitForActiveReader() bool {
	for {
		s.mu.Lock()
		if atomic.LoadInt32(&s.readers) > 0 {
			s.mu.Unlock()
			return true
		}
		if s.readerChanged == nil {
			s.readerChanged = make(chan struct{})
		}
		changed := s.readerChanged
		s.mu.Unlock()

		select {
		case <-s.ctx.Done():
			return false
		case <-changed:
		}
	}
}

func (s *poolSlot) upstreamStallTimeout() time.Duration {
	if s.readStallTimeout > 0 {
		return s.readStallTimeout
	}
	return poolUpstreamStall
}

func newStreamPool(failures *streamFailureRegistry) *streamPool {
	p := &streamPool{
		creationGates: make(map[string]*poolCreationGate),
		files:         make(map[string][]*poolSlot),
		done:          make(chan struct{}),
		failures:      failures,
	}
	go p.reaper()
	return p
}

// lockCreation serializes misses only for the same media path. Waiting is
// request-cancellable, and a slow provider open for one file never blocks an
// unrelated playback from opening its own slot.
func (p *streamPool) lockCreation(ctx context.Context, path string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.creationMu.Lock()
	gate := p.creationGates[path]
	if gate == nil {
		gate = &poolCreationGate{semaphore: make(chan struct{}, 1)}
		p.creationGates[path] = gate
	}
	gate.refs++
	p.creationMu.Unlock()

	releaseRef := func() {
		p.creationMu.Lock()
		gate.refs--
		if gate.refs == 0 {
			delete(p.creationGates, path)
		}
		p.creationMu.Unlock()
	}

	select {
	case gate.semaphore <- struct{}{}:
		return func() {
			<-gate.semaphore
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

func (p *streamPool) close() {
	close(p.done)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, slots := range p.files {
		for _, s := range slots {
			s.cancel()
		}
	}
	p.files = nil
}

func (p *streamPool) reaper() {
	ticker := time.NewTicker(poolReaperInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.evictIdle()
		}
	}
}

func (p *streamPool) evictIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for path, slots := range p.files {
		live := slots[:0]
		for _, s := range slots {
			s.mu.Lock()
			idle := now.Sub(s.lastAccess) > poolSlotIdleTimeout && atomic.LoadInt32(&s.readers) == 0
			startByte := s.startByte
			buffered := len(s.data)
			s.mu.Unlock()
			if idle {
				videoTracef("[stream-pool] evicting idle slot: path=%q startByte=%d buffered=%d",
					path, startByte, buffered)
				s.cancel()
			} else {
				live = append(live, s)
			}
		}
		if len(live) == 0 {
			delete(p.files, path)
		} else {
			p.files[path] = live
		}
	}
}
