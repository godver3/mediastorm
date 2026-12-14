package handlers

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"novastream/services/streaming"
)

// serve attempts to serve a range request from the pool. It finds or creates
// a pool slot, then streams data from the slot's buffer to the client.
// Returns (true, err) if handled, (false, nil) if unable to serve.
func (p *streamPool) serve(
	w http.ResponseWriter,
	r *http.Request,
	path string,
	reqStart int64,
	streamer streaming.Provider,
	writeHeaders func(w http.ResponseWriter),
	displayName string,
	accountID string,
) (bool, error) {
	slot, readerID, err := p.acquire(r.Context(), path, reqStart, streamer)
	if err != nil {
		return false, nil
	}

	defer slot.unregisterReader(readerID)

	ctx := r.Context()
	requestStartedAt := time.Now()
	rangeHeader := r.Header.Get("Range")
	reqEnd := int64(-1)
	if start, end, ok := parseByteRange(rangeHeader); ok && start == reqStart {
		reqEnd = end
	}

	// Wait for initial data to be available at the requested position
	slot.mu.Lock()
	slot.lastAccess = time.Now()
	endPos := slot.startByte + int64(len(slot.data))
	totalSize := slot.totalSize
	filename := slot.filename
	contentType := slot.contentType
	status := slot.respStatus
	slotTotalRead := slot.totalRead
	slotLastReadAt := slot.lastReadAt
	slotReadStartedAt := slot.readStartedAt
	slotStart := slot.startByte
	ch := slot.signal
	slot.mu.Unlock()

	// If requested position is before the slot's buffer start, can't serve
	if reqStart < slotStart {
		videoTracef("[stream-pool] MISS: data trimmed past reqStart=%d slotStart=%d", reqStart, slotStart)
		return false, nil
	}

	// If data not yet available at requested position, wait for CDN reader.
	// Also wait for minimum pre-buffer to accumulate before serving, so the
	// client has enough data to start playing without immediately stalling
	// (especially important for high-bitrate 4K content over slower connections).
	buffered := endPos - reqStart
	preBufferTarget := initialPreBufferTarget(reqStart, reqEnd, totalSize)
	needsWait := reqStart >= endPos || buffered < preBufferTarget
	if needsWait {
		gap := reqStart - endPos
		if gap < 0 {
			gap = 0
		}
		waitStart := time.Now()
		videoTracef("[stream-pool] WAIT-START: path=%q range=%q reqStart=%d endPos=%d gap=%d slotStart=%d cdnDone=%v preBuffer=%d/%d slotTotalRead=%d slotAge=%v sinceLastRead=%v readers=%d",
			path, rangeHeader, reqStart, endPos, gap, slotStart, false, buffered, preBufferTarget,
			slotTotalRead, time.Since(slotReadStartedAt).Round(time.Millisecond), time.Since(slotLastReadAt).Round(time.Millisecond), atomic.LoadInt32(&slot.readers))
		waitDeadline := time.After(poolWaitTimeout)
		for {
			select {
			case <-ch:
				slot.mu.Lock()
				endPos = slot.startByte + int64(len(slot.data))
				done := slot.cdnDone
				slotTotalRead = slot.totalRead
				slotLastReadAt = slot.lastReadAt
				ch = slot.signal
				slot.mu.Unlock()
				buffered = endPos - reqStart
				if reqStart < endPos && (buffered >= preBufferTarget || done) {
					videoTracef("[stream-pool] WAIT-OK: path=%q waited=%v gap=%d newEndPos=%d preBuffer=%d slotTotalRead=%d sinceLastRead=%v readers=%d",
						path, time.Since(waitStart).Round(time.Millisecond), gap, endPos, buffered, slotTotalRead, time.Since(slotLastReadAt).Round(time.Millisecond), atomic.LoadInt32(&slot.readers))
					goto dataReady
				}
				if done && reqStart >= endPos {
					videoTracef("[stream-pool] CDN finished before reaching reqStart=%d endPos=%d", reqStart, endPos)
					return false, nil
				}
			case <-waitDeadline:
				slot.mu.Lock()
				currentEnd := slot.startByte + int64(len(slot.data))
				remaining := reqStart - currentEnd
				cdnDone := slot.cdnDone
				slotTotalRead = slot.totalRead
				slotLastReadAt = slot.lastReadAt
				slot.mu.Unlock()
				buffered = currentEnd - reqStart
				if buffered > 0 {
					// Timeout but we have some data — serve what we have rather than failing
					videoTracef("[stream-pool] WAIT-PARTIAL: path=%q waited=%v preBuffer=%d/%d slotTotalRead=%d sinceLastRead=%v readers=%d (serving with partial buffer)",
						path, time.Since(waitStart).Round(time.Millisecond), buffered, preBufferTarget, slotTotalRead, time.Since(slotLastReadAt).Round(time.Millisecond), atomic.LoadInt32(&slot.readers))
					endPos = currentEnd
					goto dataReady
				}
				videoTracef("[stream-pool] TIMEOUT waiting for data: path=%q reqStart=%d endPos=%d remaining=%d cdnDone=%v elapsed=%v slotTotalRead=%d sinceLastRead=%v readers=%d",
					path, reqStart, currentEnd, remaining, cdnDone, time.Since(waitStart).Round(time.Millisecond), slotTotalRead, time.Since(slotLastReadAt).Round(time.Millisecond), atomic.LoadInt32(&slot.readers))
				return false, nil
			case <-ctx.Done():
				return true, nil
			}
		}
	}

dataReady:
	// Write response headers
	writeHeaders(w)
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Accept-Ranges", "bytes")

	responseEnd := totalSize - 1
	if reqEnd >= reqStart && (responseEnd < 0 || reqEnd < responseEnd) {
		responseEnd = reqEnd
	}
	if totalSize > 0 && reqStart < totalSize {
		if responseEnd >= totalSize {
			responseEnd = totalSize - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", reqStart, responseEnd, totalSize))
		w.Header().Set("Content-Length", strconv.FormatInt(responseEnd-reqStart+1, 10))
	}

	// Set filename headers for external players
	fn := displayName
	if fn == "" {
		fn = filename
	}
	if fn == "" {
		fn = inferFilenameFromPath(path)
	}
	if fn != "" {
		w.Header().Set("X-Filename", fn)
		w.Header().Set("Content-Disposition", buildInlineContentDisposition(fn))
	}
	normalizeMediaContentType(w, fn, path)

	if status == 0 {
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)

	if r.Method == http.MethodHead {
		return true, nil
	}

	// Flush headers to the network IMMEDIATELY so the client sees the response
	// start before we do any more setup work. This is critical for fast responses.
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	// Start stream tracking (after header flush to minimize time-to-first-byte)
	tracker := GetStreamTracker()
	expectedLen := int64(0)
	if totalSize > 0 {
		expectedLen = totalSize - reqStart
	}
	streamID, bytesCounter, activityCounter := tracker.StartStreamWithAccount(r, path, expectedLen, reqStart, 0, accountID)
	defer tracker.EndStream(streamID)
	var upstreamWaitWatch pipelineBlockWatch
	stopUpstreamWaitWatch := monitorPipelineStarvation(
		ctx,
		&upstreamWaitWatch,
		pipelineStarvationTimeout,
		pipelineStarvationCheckInterval,
		func(blockedFor time.Duration) bool {
			marked := tracker.MarkPlaybackMigration(streamID, "backend-starvation")
			if marked {
				log.Printf("[stream-migration] stream-pool reader starved waiting for upstream data: path=%q blockedFor=%v streamID=%s",
					path, blockedFor.Round(time.Millisecond), streamID)
			}
			// Metadata-less probes cannot receive a playback signal, but should
			// still be reported at most once for this individual wait.
			return true
		},
	)
	defer stopUpstreamWaitWatch()

	// Stream data from slot buffer to client.
	// IMPORTANT: Write data immediately without checking ctx.Done() first.
	// The player sends rapid-fire requests and cancels old ones within milliseconds.
	// If we check ctx.Done() before writing, we lose the race and deliver 0 bytes.
	// Instead, we attempt the write directly — if the client is gone, Write() will
	// return an error, which is the only reliable signal.
	flusher, _ := w.(http.Flusher)
	pos := reqStart
	var totalWritten int64
	maxWritten := int64(-1)
	if reqEnd >= reqStart {
		maxWritten = reqEnd - reqStart + 1
	}

	videoTracef("[stream-pool] serving: path=%q range=%q reqStart=%d slotStart=%d buffered=%d slotTotalRead=%d readers=%d",
		path, rangeHeader, reqStart, slotStart, endPos-slotStart, slotTotalRead, atomic.LoadInt32(&slot.readers))

	const clientLogInterval = 5 * time.Second
	clientLogAt := time.Now()
	var clientWindowBytes int64
	var clientWindowWrite time.Duration

	for {
		if maxWritten >= 0 && totalWritten >= maxWritten {
			break
		}

		slot.mu.Lock()
		// Check if the buffer has been trimmed past our read position
		if pos < slot.startByte {
			trimmedStart := slot.startByte
			slot.mu.Unlock()
			videoTracef("[stream-pool] buffer trimmed past reader: path=%q pos=%d slotStart=%d", path, pos, trimmedStart)
			return true, fmt.Errorf("buffer trimmed past reader position")
		}

		offset := pos - slot.startByte
		available := int64(len(slot.data)) - offset

		if available <= 0 {
			if slot.cdnDone {
				slot.mu.Unlock()
				break
			}
			// Wait for more data from CDN reader — this is the ONLY place
			// we check ctx.Done(), because we'd otherwise block forever.
			ch = slot.signal
			slot.lastAccess = time.Now()
			slot.mu.Unlock()
			waitForDataStart := time.Now()
			upstreamWaitWatch.begin()

			select {
			case <-ch:
				upstreamWaitWatch.end()
				if waited := time.Since(waitForDataStart); waited >= 200*time.Millisecond {
					slot.mu.Lock()
					currentEnd := slot.startByte + int64(len(slot.data))
					slotTotalRead = slot.totalRead
					slotLastReadAt = slot.lastReadAt
					slot.mu.Unlock()
					videoTracef("[stream-pool] READER-WAIT: path=%q pos=%d waited=%v currentEnd=%d slotTotalRead=%d sinceLastRead=%v readers=%d",
						path, pos, waited.Round(time.Millisecond), currentEnd, slotTotalRead, time.Since(slotLastReadAt).Round(time.Millisecond), atomic.LoadInt32(&slot.readers))
				}
				continue
			case <-ctx.Done():
				upstreamWaitWatch.end()
				return true, nil
			}
		}

		// Copy ALL available data from buffer in one shot (up to 4MB).
		// Larger writes deliver more data per HTTP response cycle, which is
		// critical when the player cancels connections after each chunk.
		const maxWriteSize = 4 * 1024 * 1024
		n := int(available)
		if n > maxWriteSize {
			n = maxWriteSize
		}
		if maxWritten >= 0 {
			remaining := maxWritten - totalWritten
			if remaining <= 0 {
				slot.mu.Unlock()
				break
			}
			if int64(n) > remaining {
				n = int(remaining)
			}
		}
		chunk := make([]byte, n)
		copy(chunk, slot.data[offset:offset+int64(n)])
		slot.lastAccess = time.Now()
		slot.mu.Unlock()

		// Write directly — don't check ctx.Done() beforehand.
		// The write itself is the fastest path to getting data to the client.
		// A blocked ResponseWriter write is client backpressure, not evidence that
		// the upstream stream is starved. Native players intentionally stop reading
		// while their local buffer is full, and a low-bitrate stream can take longer
		// than the generic starvation timeout to consume this 4 MiB chunk. Only an
		// upstream read stall combined with player-reported buffer pressure can arm
		// a migration.
		writeStart := time.Now()
		written, writeErr := w.Write(chunk)
		clientWindowWrite += time.Since(writeStart)
		if writeErr != nil {
			if isClientGone(writeErr) && totalWritten > 0 {
				// Only log if we actually sent some data (reduce noise)
				videoTracef("[stream-pool] client gone: path=%q pos=%d written=%d", path, pos, totalWritten)
			}
			return true, nil
		}

		pos += int64(written)
		totalWritten += int64(written)
		clientWindowBytes += int64(written)

		// Update this reader independently so a fast parallel range request
		// cannot move the trim boundary past a slower reader.
		slot.updateReaderPosition(readerID, pos)

		if bytesCounter != nil {
			atomic.StoreInt64(bytesCounter, totalWritten)
		}
		if activityCounter != nil {
			atomic.StoreInt64(activityCounter, time.Now().UnixNano())
		}

		if flusher != nil {
			flusher.Flush()
		}

		// Periodically log the client-write (delivery) leg throughput. Compared
		// against the CDN-read leg, this isolates whether a stall is the source
		// (debrid/CDN) or the client transport (e.g. a remote iroh tunnel).
		if now := time.Now(); now.Sub(clientLogAt) >= clientLogInterval && clientWindowBytes > 0 {
			logStreamThroughput("client-write", path, clientWindowBytes, clientWindowWrite, now.Sub(clientLogAt))
			clientLogAt = now
			clientWindowBytes = 0
			clientWindowWrite = 0
		}
	}

	elapsed := time.Since(requestStartedAt)
	rateMBps := 0.0
	if elapsed > 0 {
		rateMBps = (float64(totalWritten) / 1024.0 / 1024.0) / elapsed.Seconds()
	}
	videoTracef("[stream-pool] stream complete: path=%q written=%d elapsed=%v avgRate=%.2fMBps", path, totalWritten, elapsed.Round(time.Millisecond), rateMBps)
	return true, nil
}

// logStreamThroughput logs throughput for one leg of the stream-pool pipeline.
// activeDur is the time actually spent inside the I/O call (CDN read or client
// write); comparing it against the wall-clock window isolates each leg's true
// rate from time spent blocked on the other leg — a CDN reader backpressured by
// a slow client, or a client reader starved waiting on a slow CDN. Pairing the
// "CDN-read" and "client-write" lines for a file pinpoints the bottleneck:
//   - source slow  -> CDN-read wall rate low, high busy%; client-write starved (low busy%)
//   - client slow  -> client-write wall rate low, high busy%; CDN-read backpressured (low busy%)
func logStreamThroughput(leg, path string, bytes int64, activeDur, wallDur time.Duration) {
	name := path
	if idx := strings.LastIndexByte(name, '/'); idx >= 0 && idx+1 < len(name) {
		name = name[idx+1:]
	}
	mb := float64(bytes) / 1e6
	wallSecs := wallDur.Seconds()
	activeSecs := activeDur.Seconds()
	var wallRate, activeRate, busy float64
	if wallSecs > 0 {
		wallRate = mb / wallSecs
		busy = 100 * activeSecs / wallSecs
	}
	if activeSecs > 0 {
		activeRate = mb / activeSecs
	}
	log.Printf("[stream-pool] %s throughput: file=%q wall=%.1fMbps (%.2fMB/s) active=%.1fMbps (%.2fMB/s) busy=%.0f%% bytes=%d window=%.1fs",
		leg, name, wallRate*8, wallRate, activeRate*8, activeRate, busy, bytes, wallSecs)
}

// findSlotLocked returns an existing slot and optionally registers a reader
// before the caller releases p.mu. The caller must hold p.mu for reading or
// writing; pool membership then cannot change during acquisition.
func (p *streamPool) findSlotLocked(path string, reqPos int64, acquire bool) (*poolSlot, uint64) {
	slots := p.files[path]
	var best *poolSlot
	var bestDist int64 = int64(^uint64(0) >> 1) // MaxInt64

	for _, s := range slots {
		s.mu.Lock()
		// Skip slots with terminal CDN errors
		if s.cdnDone && s.cdnErr != nil {
			s.mu.Unlock()
			continue
		}

		endPos := s.startByte + int64(len(s.data))

		if reqPos >= s.startByte && reqPos < endPos {
			// Data already available in buffer — perfect match
			var readerID uint64
			if acquire {
				readerID = s.registerReaderLocked(reqPos)
			}
			s.mu.Unlock()
			return s, readerID
		}

		if reqPos >= s.startByte && !s.cdnDone {
			// CDN reader hasn't reached reqPos yet but might catch up
			dist := reqPos - endPos
			if dist >= 0 && dist < poolMaxWaitAhead && dist < bestDist {
				bestDist = dist
				best = s
			}
		}
		s.mu.Unlock()
	}

	if best == nil {
		return nil, 0
	}

	// The background reader can advance or trim while candidates are scanned.
	// Revalidate the selected slot under its lock before pinning it.
	best.mu.Lock()
	endPos := best.startByte + int64(len(best.data))
	dist := reqPos - endPos
	eligible := !(best.cdnDone && best.cdnErr != nil) && reqPos >= best.startByte &&
		(reqPos < endPos || (!best.cdnDone && dist >= 0 && dist < poolMaxWaitAhead))
	if !eligible {
		best.mu.Unlock()
		return nil, 0
	}
	var readerID uint64
	if acquire {
		readerID = best.registerReaderLocked(reqPos)
	}
	best.mu.Unlock()
	return best, readerID
}

// findSlot returns an unpinned slot for diagnostics and tests. Serving code must
// use acquire so the returned slot cannot be evicted before registration.
func (p *streamPool) findSlot(path string, reqPos int64) *poolSlot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	slot, _ := p.findSlotLocked(path, reqPos, false)
	return slot
}
