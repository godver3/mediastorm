package handlers

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"novastream/services/streaming"
)

func logReusedPoolSlot(path string, reqPos int64, slot *poolSlot) {
	if slot == nil {
		return
	}
	slot.mu.Lock()
	buffered := int64(len(slot.data))
	endPos := slot.startByte + buffered
	startByte := slot.startByte
	cdnDone := slot.cdnDone
	slot.mu.Unlock()
	gap := reqPos - endPos
	if gap < 0 {
		gap = 0
	}
	videoTracef("[stream-pool] REUSE slot: path=%q reqPos=%d slotStart=%d buffered=%d endPos=%d gap=%d cdnDone=%v",
		path, reqPos, startByte, buffered, endPos, gap, cdnDone)
}

// getOrCreateInternal finds or creates a slot. When acquire is true, it pins a
// reader while p.mu still protects pool membership and returns its reader ID.
func (p *streamPool) getOrCreateInternal(waitCtx context.Context, path string, reqPos int64, streamer streaming.Provider, acquire bool) (*poolSlot, uint64, error) {
	p.mu.RLock()
	slot, readerID := p.findSlotLocked(path, reqPos, acquire)
	p.mu.RUnlock()
	if slot != nil {
		logReusedPoolSlot(path, reqPos, slot)
		return slot, readerID, nil
	}

	// Only one miss for this media path opens an upstream connection at a time.
	// Recheck after taking the keyed gate so identical concurrent seeks coalesce
	// before any network work, while unrelated playbacks remain independent.
	unlockCreation, err := p.lockCreation(waitCtx, path)
	if err != nil {
		return nil, 0, err
	}
	defer unlockCreation()
	p.mu.RLock()
	slot, readerID = p.findSlotLocked(path, reqPos, acquire)
	if slot == nil && len(p.files[path]) >= poolMaxSlotsPerFile {
		allActive := true
		for _, existing := range p.files[path] {
			existing.mu.Lock()
			active := atomic.LoadInt32(&existing.readers) > 0
			existing.mu.Unlock()
			if !active {
				allActive = false
				break
			}
		}
		if allActive {
			p.mu.RUnlock()
			return nil, 0, fmt.Errorf("stream pool at capacity for %q: all %d slots have active readers", path, poolMaxSlotsPerFile)
		}
	}
	p.mu.RUnlock()
	if slot != nil {
		logReusedPoolSlot(path, reqPos, slot)
		return slot, readerID, nil
	}
	if err := waitCtx.Err(); err != nil {
		return nil, 0, err
	}

	// Create a new slot — start a fresh CDN connection at reqPos.
	// The provider is opened outside p.mu; membership is rechecked after the open
	// so a concurrent acquisition can win without creating a duplicate slot.
	ctx, cancel := context.WithCancel(context.Background())
	rangeHeader := fmt.Sprintf("bytes=%d-", reqPos)

	resp, err := streamer.Stream(ctx, streaming.Request{
		Path:        path,
		RangeHeader: rangeHeader,
		Method:      http.MethodGet,
	})
	if err != nil {
		cancel()
		return nil, 0, err
	}

	// Parse total file size from Content-Range header
	var totalSize int64
	contentRange := resp.Headers.Get("Content-Range")
	if contentRange != "" {
		totalSize = parseTotalSizeFromContentRange(contentRange)
	}

	// Trust the offset the upstream actually served, never the one we asked for.
	// The debrid layer can legitimately shift a window (RAR offset rewriting,
	// parallel-fetch realignment) and a provider may ignore Range entirely. Filing
	// the body under reqPos regardless leaves every reader of this slot reading
	// shifted data while the response advertises the requested range — the client
	// sees a corrupt container, which is exactly how this surfaced on a renderer.
	servedStart := reqPos
	if contentRange != "" {
		if parsed, ok := parseContentRangeStart(contentRange); ok {
			servedStart = parsed
		}
	} else if resp.Status == http.StatusOK {
		// A 200 for "bytes=N-" means the range was ignored: the body starts at 0.
		servedStart = 0
	}
	if servedStart > reqPos {
		// The buffer would begin past what this reader needs, so it can never be
		// satisfied from this slot. Refuse to pool and let the caller fall back to
		// a direct stream rather than serve bytes from the wrong place.
		log.Printf("[stream-pool] refusing slot: upstream served bytes from %d but %d was requested path=%q range=%q",
			servedStart, reqPos, path, contentRange)
		cancel()
		_ = resp.Close()
		return nil, 0, fmt.Errorf("upstream served offset %d for requested %d", servedStart, reqPos)
	}

	contentType := resp.Headers.Get("Content-Type")
	if contentType == "" {
		contentType = "video/mp4"
	}

	slot = &poolSlot{
		path:          path,
		startByte:     servedStart,
		data:          make([]byte, 0, 1024*1024), // start 1MB, grows as needed
		ctx:           ctx,
		cancel:        cancel,
		failures:      p.failures,
		streamer:      streamer,
		totalSize:     totalSize,
		filename:      resp.Filename,
		respStatus:    resp.Status,
		contentType:   contentType,
		lastAccess:    time.Now(),
		lastReadAt:    time.Now(),
		readStartedAt: time.Now(),
		signal:        make(chan struct{}),
		readerChanged: make(chan struct{}),
	}

	// Register slot, evicting the least recently used idle slot if at capacity.
	p.mu.Lock()
	if p.files == nil {
		// Pool was closed while the upstream connection was being opened.
		p.mu.Unlock()
		cancel()
		_ = resp.Close()
		return nil, 0, fmt.Errorf("stream pool closed")
	}
	if existing, existingReaderID := p.findSlotLocked(path, reqPos, acquire); existing != nil {
		p.mu.Unlock()
		cancel()
		_ = resp.Close()
		logReusedPoolSlot(path, reqPos, existing)
		return existing, existingReaderID, nil
	}
	slots := p.files[path]
	if len(slots) >= poolMaxSlotsPerFile {
		lruIdx := -1
		lruTime := time.Now()
		for i, existing := range slots {
			existing.mu.Lock()
			la := existing.lastAccess
			readers := atomic.LoadInt32(&existing.readers)
			existing.mu.Unlock()
			if readers == 0 && la.Before(lruTime) {
				lruTime = la
				lruIdx = i
			}
		}
		if lruIdx < 0 {
			p.mu.Unlock()
			cancel()
			_ = resp.Close()
			return nil, 0, fmt.Errorf("stream pool at capacity for %q: all %d slots have active readers", path, poolMaxSlotsPerFile)
		}
		evicted := slots[lruIdx]
		evicted.mu.Lock()
		evictedStart := evicted.startByte
		evicted.mu.Unlock()
		videoTracef("[stream-pool] evicting LRU slot: startByte=%d newPos=%d", evictedStart, reqPos)
		evicted.cancel()
		slots = append(slots[:lruIdx], slots[lruIdx+1:]...)
	}
	if acquire {
		slot.mu.Lock()
		readerID = slot.registerReaderLocked(reqPos)
		slot.mu.Unlock()
	}
	p.files[path] = append(slots, slot)
	p.mu.Unlock()

	go slot.backgroundReader(resp)

	videoTracef("[stream-pool] NEW slot: path=%q startByte=%d totalSize=%d contentType=%q status=%d", path, reqPos, totalSize, contentType, resp.Status)
	return slot, readerID, nil
}

// acquire returns a slot already pinned by a reader. Reaper/capacity eviction
// cannot invalidate it between lookup and the first byte served.
func (p *streamPool) acquire(ctx context.Context, path string, reqPos int64, streamer streaming.Provider) (*poolSlot, uint64, error) {
	return p.getOrCreateInternal(ctx, path, reqPos, streamer, true)
}

// getOrCreate is retained for pool lifecycle tests and diagnostics.
func (p *streamPool) getOrCreate(path string, reqPos int64, streamer streaming.Provider) (*poolSlot, error) {
	slot, _, err := p.getOrCreateInternal(context.Background(), path, reqPos, streamer, false)
	return slot, err
}

// backgroundReader reads from the CDN response body into the slot's buffer.
// The connection survives client disconnects, but upstream read-ahead pauses
// until another reader registers so orphaned migration candidates do not keep
// consuming bandwidth.
func (s *poolSlot) backgroundReader(resp *streaming.Response) {
	currentResp := resp
	defer func() {
		if currentResp != nil {
			_ = currentResp.Close()
		}
		s.mu.Lock()
		s.cdnDone = true
		s.mu.Unlock()
		s.broadcast()
	}()

	buf := make([]byte, poolSlotReadChunk)
	var upstreamWatch pipelineBlockWatch
	stopStarvationWatch := monitorPipelineStarvation(
		s.ctx,
		&upstreamWatch,
		pipelineStarvationTimeout,
		pipelineStarvationCheckInterval,
		func(blockedFor time.Duration) bool {
			if atomic.LoadInt32(&s.readers) == 0 {
				return false
			}
			// Keep this shared slot watch as transport diagnostics only. A single
			// range can stall while another is healthy, so the request-level watch
			// in serve owns the source-scoped migration signal only when that exact
			// player reader has caught up and is waiting for upstream data.
			log.Printf("[stream-health] upstream read blocked in stream pool: path=%q blockedFor=%v readers=%d",
				s.path, blockedFor.Round(time.Millisecond), atomic.LoadInt32(&s.readers))
			return true
		},
	)
	defer stopStarvationWatch()
	const cdnLogInterval = 5 * time.Second
	cdnLogAt := time.Now()
	var cdnWindowBytes int64
	var cdnWindowRead time.Duration
	consecutiveNoProgressReconnects := 0
	for {
		// A disconnect can race with an in-flight Body.Read, so at most that
		// single chunk is retained before the next iteration parks here. The
		// dedicated readerChanged channel wakes this connection on reconnect.
		if !s.waitForActiveReader() {
			return
		}

		// Backpressure: if buffer is at the hard limit, trim data that
		// readers have already consumed. If readers are active, only trim
		// up to minReaderPos to avoid invalidating their read position.
		// If no room can be freed, sleep briefly to apply backpressure
		// to the CDN download (TCP window will close naturally).
		s.mu.Lock()
		if len(s.data) >= poolSlotBufferHard {
			oldStart := s.startByte
			if trimmed := s.trimConsumedBufferLocked(poolSlotBufferTrim); trimmed > 0 {
				videoTracef("[stream-pool] backpressure trim: path=%q oldStart=%d newStart=%d trimmed=%d readers=%d minReaderPos=%d",
					s.path, oldStart, s.startByte, trimmed, atomic.LoadInt32(&s.readers), s.minReaderPos)
			}
			if len(s.data) >= poolSlotBufferHard {
				// Still at hard limit — can't trim more without passing readers.
				// Sleep briefly to let readers catch up (backpressure on CDN).
				s.mu.Unlock()
				time.Sleep(50 * time.Millisecond)
				continue
			}
		}
		s.mu.Unlock()

		activeResp := currentResp
		if activeResp == nil || activeResp.Body == nil {
			s.mu.Lock()
			s.cdnErr = fmt.Errorf("stream pool upstream response body unavailable")
			s.mu.Unlock()
			return
		}

		// A successful HTTP response can still become half-open while its body is
		// being consumed. net/http's ResponseHeaderTimeout no longer applies at
		// this point, and the streaming client deliberately has no whole-request
		// timeout. Close only this response body after a sustained read stall; the
		// reader below then reopens the same source at the exact next byte.
		var reconnectTriggered atomic.Bool
		stallTimer := time.AfterFunc(s.upstreamStallTimeout(), func() {
			reconnectTriggered.Store(true)
			log.Printf("[stream-pool] upstream body read timed out; closing for same-source reconnect: path=%q timeout=%v readers=%d",
				s.path, s.upstreamStallTimeout(), atomic.LoadInt32(&s.readers))
			_ = activeResp.Close()
		})

		upstreamWatch.begin()
		readStart := time.Now()
		n, err := activeResp.Body.Read(buf)
		upstreamWatch.end()
		stallTimer.Stop()
		cdnWindowRead += time.Since(readStart)
		if n > 0 {
			cdnWindowBytes += int64(n)
			s.mu.Lock()
			s.data = append(s.data, buf[:n]...)
			s.totalRead += int64(n)
			s.lastReadAt = time.Now()
			// Keep the normal window near 32 MiB even with active readers, now
			// that their positions are tracked independently. If a slow reader
			// pins old data, the hard limit still applies backpressure above.
			if len(s.data) > poolSlotBufferMax {
				s.trimConsumedBufferLocked(poolSlotBufferTrim)
			}
			s.mu.Unlock()
			s.broadcast()
		}
		// Periodically log the CDN-read (source) leg throughput so a slow
		// debrid/CDN source can be told apart from a slow client at a glance.
		if now := time.Now(); now.Sub(cdnLogAt) >= cdnLogInterval && cdnWindowBytes > 0 {
			logStreamThroughput("CDN-read", s.path, cdnWindowBytes, cdnWindowRead, now.Sub(cdnLogAt))
			cdnLogAt = now
			cdnWindowBytes = 0
			cdnWindowRead = 0
		}

		if reconnectTriggered.Load() {
			_ = activeResp.Close()
			currentResp = nil
			if n == 0 {
				consecutiveNoProgressReconnects++
			} else {
				consecutiveNoProgressReconnects = 0
			}
			if consecutiveNoProgressReconnects > poolMaxReconnects {
				err = fmt.Errorf("upstream body stalled after %d same-source reconnects", poolMaxReconnects)
				s.mu.Lock()
				s.cdnErr = err
				s.mu.Unlock()
				log.Printf("[stream-pool] same-source reconnect exhausted: path=%q err=%v", s.path, err)
				if s.failures != nil {
					if record, confirmed := s.failures.recordRecognizedFailure(s.path, err); confirmed {
						reportConfirmedStreamFailure(s.path, record)
					}
				}
				return
			}

			if !s.waitForActiveReader() {
				return
			}
			s.mu.Lock()
			resumeAt := s.startByte + int64(len(s.data))
			s.mu.Unlock()
			if s.streamer == nil {
				err = fmt.Errorf("same-source reconnect unavailable at byte %d", resumeAt)
				s.mu.Lock()
				s.cdnErr = err
				s.mu.Unlock()
				return
			}

			replacement, openErr := s.streamer.Stream(s.ctx, streaming.Request{
				Path:        s.path,
				RangeHeader: fmt.Sprintf("bytes=%d-", resumeAt),
				Method:      http.MethodGet,
			})
			if openErr != nil {
				err = fmt.Errorf("same-source reconnect at byte %d: %w", resumeAt, openErr)
				s.mu.Lock()
				s.cdnErr = err
				s.mu.Unlock()
				log.Printf("[stream-pool] same-source reconnect failed: path=%q resumeAt=%d err=%v", s.path, resumeAt, openErr)
				if s.failures != nil {
					if record, confirmed := s.failures.recordRecognizedFailure(s.path, err); confirmed {
						reportConfirmedStreamFailure(s.path, record)
					}
				}
				return
			}

			servedStart := resumeAt
			if contentRange := replacement.Headers.Get("Content-Range"); contentRange != "" {
				if parsed, ok := parseContentRangeStart(contentRange); ok {
					servedStart = parsed
				}
			} else if replacement.Status == http.StatusOK {
				servedStart = 0
			}
			if servedStart != resumeAt {
				_ = replacement.Close()
				err = fmt.Errorf("same-source reconnect requested byte %d but upstream served %d", resumeAt, servedStart)
				s.mu.Lock()
				s.cdnErr = err
				s.mu.Unlock()
				log.Printf("[stream-pool] same-source reconnect rejected: path=%q err=%v", s.path, err)
				return
			}

			currentResp = replacement
			log.Printf("[stream-pool] same-source reconnect opened: path=%q resumeAt=%d status=%d",
				s.path, resumeAt, replacement.Status)
			continue
		}

		if err != nil {
			if err != io.EOF {
				s.mu.Lock()
				s.cdnErr = err
				s.mu.Unlock()
				log.Printf("[stream-pool] CDN read error: path=%q err=%v", s.path, err)
				if s.failures != nil {
					if record, confirmed := s.failures.recordRecognizedFailure(s.path, err); confirmed {
						log.Printf("[stream-migration] confirmed recoverable stream failure in stream pool path=%q err=%v", s.path, err)
						reportConfirmedStreamFailure(s.path, record)
					}
				}
			}
			return
		}
	}
}

// broadcast wakes all goroutines waiting for new data from this slot.
func (s *poolSlot) broadcast() {
	s.mu.Lock()
	old := s.signal
	s.signal = make(chan struct{})
	s.mu.Unlock()
	close(old)
}
