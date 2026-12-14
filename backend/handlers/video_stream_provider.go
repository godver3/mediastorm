package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"novastream/services/streaming"

	"github.com/gorilla/mux"
)

func (h *VideoHandler) streamViaProvider(w http.ResponseWriter, r *http.Request, cleanPath string) (bool, error) {
	// Check if this is a pre-resolved external URL (e.g., from AIOStreams)
	// These URLs should be proxied directly rather than going through the provider
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		return h.proxyExternalURL(w, r, cleanPath)
	}

	isLocalMediaPath := strings.HasPrefix(cleanPath, "localmedia:")
	isDebridPath := isDebridStreamPath(cleanPath)

	// A playback request may legitimately remain open for hours. The request
	// context still cancels provider work as soon as the client disconnects.
	ctx := r.Context()

	rangeHeader := r.Header.Get("Range")
	isPlaybackProbe := strings.TrimSpace(r.URL.Query().Get("_probe")) != ""

	// Read-ahead range cache: serve tiny range requests from memory to prevent
	// seek storms from hammering the debrid CDN. ExoPlayer on Android TV generates
	// hundreds of 2-byte range requests when seeking through DV files with
	// interleaved tracks. Each CDN round trip takes ~1s, causing multi-second stalls.
	if rangeHeader != "" && r.Method == http.MethodGet && isDebridPath && !isLocalMediaPath {
		if rangeStart, rangeEnd, ok := parseByteRange(rangeHeader); ok {
			rangeLen := rangeEnd - rangeStart + 1
			if rangeLen > 0 && rangeLen <= rangeCacheMinFetchSize {
				// Check cache first
				if cached, hit := h.rangeCache.get(cleanPath, rangeStart, rangeEnd+1); hit {
					videoTracef("[video] range cache HIT: path=%q range=%q (%d bytes)", cleanPath, rangeHeader, rangeLen)
					h.writeCommonHeaders(w)
					normalizeMediaContentType(w, "", cleanPath)
					writeDlnaHeaders(w, r)
					w.Header().Set("Content-Length", strconv.FormatInt(int64(len(cached)), 10))
					w.Header().Set("Content-Range", h.rangeCache.contentRangeValue(cleanPath, rangeStart, rangeStart+int64(len(cached))-1))
					w.WriteHeader(http.StatusPartialContent)
					w.Write(cached)
					return true, nil
				}

				// Cache miss for a small request — expand to fetch a larger chunk from CDN,
				// then cache it so subsequent nearby requests are instant.
				// Align fetch window to rangeCacheMinFetchSize boundaries so that
				// concurrent requests for nearby offsets coalesce into one CDN fetch.
				fetchStart := (rangeStart / rangeCacheMinFetchSize) * rangeCacheMinFetchSize
				fetchEnd := fetchStart + rangeCacheMinFetchSize - 1
				expandedRange := fmt.Sprintf("bytes=%d-%d", fetchStart, fetchEnd)

				// Coalesce: if another goroutine is already fetching this window, wait for it
				// then serve from cache instead of making a duplicate CDN request.
				isOwner, flightCh := h.rangeCache.tryStartFetch(cleanPath, fetchStart)
				if !isOwner {
					videoTracef("[video] range cache COALESCE: waiting for in-flight fetch path=%q window=%d", cleanPath, fetchStart)
					select {
					case <-flightCh:
						// Fetch completed — check cache
					case <-r.Context().Done():
						// Client disconnected while waiting
						return true, r.Context().Err()
					}
					if cached, hit := h.rangeCache.get(cleanPath, rangeStart, rangeEnd+1); hit {
						videoTracef("[video] range cache HIT (after coalesce): path=%q range=%q (%d bytes)", cleanPath, rangeHeader, rangeLen)
						h.writeCommonHeaders(w)
						normalizeMediaContentType(w, "", cleanPath)
						writeDlnaHeaders(w, r)
						w.Header().Set("Content-Length", strconv.FormatInt(int64(len(cached)), 10))
						w.Header().Set("Content-Range", h.rangeCache.contentRangeValue(cleanPath, rangeStart, rangeStart+int64(len(cached))-1))
						w.WriteHeader(http.StatusPartialContent)
						w.Write(cached)
						return true, nil
					}
					// Coalesced fetch didn't cover our range — fall through to normal streaming
				} else {
					videoTracef("[video] range cache MISS: expanding %q to %q for path=%q", rangeHeader, expandedRange, cleanPath)

					fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 15*time.Second)
					// Clear the in-flight marker even if the fetch panics.
					fetchSettled := false
					defer func() {
						if !fetchSettled {
							fetchCancel()
							h.rangeCache.finishFetch(cleanPath, fetchStart)
						}
					}()
					fetchResp, fetchErr := h.streamer.Stream(fetchCtx, streaming.Request{
						Path:        cleanPath,
						RangeHeader: expandedRange,
						Method:      r.Method,
					})
					if fetchErr == nil {
						// The upstream 206 names the real file length; record it so
						// every spool response can report a true instance length.
						h.rangeCache.setTotal(cleanPath, parseContentRangeTotal(fetchResp.Headers.Get("Content-Range")))

						// Only cache a body the upstream actually served at the window
						// we asked for. Debrid CDNs sometimes ignore Range and answer
						// 200 from byte 0; filing those bytes under fetchStart poisons
						// the block and every later read of it returns data from the
						// wrong offset. The parallel fetcher already rejects non-206
						// for the same reason — this path has to agree.
						servedStart, haveStart := parseContentRangeStart(fetchResp.Headers.Get("Content-Range"))
						honoured := fetchResp.Status == http.StatusPartialContent && haveStart && servedStart == fetchStart

						fetchBuf := make([]byte, rangeCacheMinFetchSize+4096)
						n, _ := io.ReadFull(fetchResp.Body, fetchBuf)
						fetchResp.Close()
						fetchCancel()
						fetchSettled = true
						h.rangeCache.finishFetch(cleanPath, fetchStart)
						if !honoured {
							log.Printf("[video] range cache SKIP: upstream ignored window path=%q want=%d status=%d got=%q — falling back to direct stream",
								cleanPath, fetchStart, fetchResp.Status, fetchResp.Headers.Get("Content-Range"))
							n = 0
						}
						if n > 0 {
							fetchBuf = fetchBuf[:n]
							h.rangeCache.put(cleanPath, fetchStart, fetchBuf)
							videoTracef("[video] range cache FILL: path=%q offset=%d size=%d", cleanPath, fetchStart, n)

							// Serve the originally requested bytes from the fetched data
							reqOffset := rangeStart - fetchStart
							reqEnd := reqOffset + rangeLen
							if reqEnd <= int64(n) {
								h.writeCommonHeaders(w)
								normalizeMediaContentType(w, "", cleanPath)
								writeDlnaHeaders(w, r)
								w.Header().Set("Content-Length", strconv.FormatInt(rangeLen, 10))
								w.Header().Set("Content-Range", h.rangeCache.contentRangeValue(cleanPath, reqOffset+fetchStart, reqOffset+fetchStart+rangeLen-1))
								w.WriteHeader(http.StatusPartialContent)
								w.Write(fetchBuf[reqOffset:reqEnd])
								return true, nil
							}
						}
					} else {
						fetchCancel()
						fetchSettled = true
						h.rangeCache.finishFetch(cleanPath, fetchStart)
						log.Printf("[video] range cache fetch failed: path=%q err=%v", cleanPath, fetchErr)
					}
				}
				// Fall through to normal streaming if cache fill failed
			}
		}
	}

	// Concurrent stream pool: maintains persistent CDN connections to prevent
	// seek storms when players alternate between audio/video track positions
	// in non-interleaved MP4 files. The pool keeps CDN connections alive after
	// client disconnects, so the next request at a nearby position is served
	// from the buffer instead of making a new CDN round-trip.
	if rangeHeader != "" && r.Method == http.MethodGet && h.streamPool != nil && isDebridPath && !isLocalMediaPath && !isPlaybackProbe {
		if reqStart, ok := parseRangeStart(rangeHeader); ok {
			displayName := sanitizeExternalDisplayName(r.URL.Query().Get("displayName"))
			if displayName == "" {
				displayName = sanitizeExternalDisplayName(mux.Vars(r)["displayName"])
			}
			poolAccountID := h.resolveAccountID(r)
			if served, err := h.streamPool.serve(w, r, cleanPath, reqStart, h.streamer, h.writeCommonHeaders, displayName, poolAccountID); served {
				return true, err
			}
			videoTracef("[stream-pool] falling back to direct streaming: path=%q range=%q", cleanPath, rangeHeader)
		}
	}
	if isPlaybackProbe {
		videoTracef("[stream-pool] bypassing persistent pool for playback probe: path=%q range=%q", cleanPath, rangeHeader)
	}

	// Track this stream for admin monitoring
	tracker := GetStreamTracker()
	var streamID string
	var bytesCounter *int64
	var activityCounter *int64

	// Log the provider request details
	videoTracef(
		"[video] provider request: path=%q range=%q method=%s rawQuery=%q",
		cleanPath,
		rangeHeader,
		r.Method,
		r.URL.RawQuery,
	)

	resp, err := h.streamer.Stream(ctx, streaming.Request{
		Path:        cleanPath,
		RangeHeader: rangeHeader,
		IfRange:     r.Header.Get("If-Range"),
		Method:      r.Method,
	})
	if err != nil {
		log.Printf("[video] provider stream failed path=%q range=%q err=%v", cleanPath, rangeHeader, err)
		if record, confirmed := h.failures.recordRecognizedFailure(cleanPath, err); confirmed {
			log.Printf("[stream-migration] confirmed recoverable stream failure during open path=%q range=%q err=%v", cleanPath, rangeHeader, err)
			reportConfirmedStreamFailure(cleanPath, record)
			h.invalidatePrequeuesForFailedPath(cleanPath)
		}
		if errors.Is(err, streaming.ErrNotFound) {
			return false, nil
		}
		if errors.Is(err, streaming.ErrStaleTorrent) {
			log.Printf("[video] stale torrent detected for path=%q — returning 410 Gone", cleanPath)
			http.Error(w, "debrid torrent expired or deleted — please re-resolve", http.StatusGone)
			return true, err
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return true, err
	}
	defer resp.Close()

	// Log detailed response information
	contentRange := resp.Headers.Get("Content-Range")
	contentLength := resp.Headers.Get("Content-Length")
	acceptRanges := resp.Headers.Get("Accept-Ranges")
	if total := parseContentRangeTotal(contentRange); total > 0 {
		h.rangeCache.setTotal(cleanPath, total)
	} else if resp.Status == http.StatusOK && resp.ContentLength > 0 {
		// A full-body 200 (including the HEAD probe) names the whole file.
		h.rangeCache.setTotal(cleanPath, resp.ContentLength)
	}
	expectedLength := resp.ContentLength
	if expectedLength <= 0 && contentLength != "" {
		if parsed, parseErr := strconv.ParseInt(contentLength, 10, 64); parseErr == nil && parsed >= 0 {
			expectedLength = parsed
		} else if parseErr != nil {
			log.Printf("[video] warning: could not parse provider content length %q for %q: %v", contentLength, cleanPath, parseErr)
		}
	}
	if expectedLength <= 0 && contentRange != "" {
		rangeSpec := strings.TrimSpace(contentRange)
		if strings.HasPrefix(strings.ToLower(rangeSpec), "bytes ") {
			rangeSpec = strings.TrimSpace(rangeSpec[6:])
			if slash := strings.Index(rangeSpec, "/"); slash >= 0 {
				rangeSpec = rangeSpec[:slash]
			}
			if dash := strings.Index(rangeSpec, "-"); dash >= 0 {
				startStr := strings.TrimSpace(rangeSpec[:dash])
				endStr := strings.TrimSpace(rangeSpec[dash+1:])
				if start, err := strconv.ParseInt(startStr, 10, 64); err == nil {
					if end, err := strconv.ParseInt(endStr, 10, 64); err == nil && end >= start {
						expectedLength = end - start + 1
					}
				}
			}
		}
	}
	videoTracef("[video] provider response: path=%q status=%d content-length=%s content-range=%q accept-ranges=%q range-request=%q expected-bytes=%d",
		cleanPath, resp.Status, contentLength, contentRange, acceptRanges, rangeHeader, expectedLength)

	h.writeCommonHeaders(w)
	for key, values := range resp.Headers {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	displayName := sanitizeExternalDisplayName(r.URL.Query().Get("displayName"))
	if displayName == "" {
		displayName = sanitizeExternalDisplayName(mux.Vars(r)["displayName"])
	}
	filename := displayName
	if filename == "" {
		filename = sanitizeExternalDisplayName(resp.Filename)
	}
	if filename == "" {
		filename = inferFilenameFromPath(cleanPath)
	}

	// Add filename headers for external players (Infuse uses this for friendly naming).
	if filename != "" {
		w.Header().Set("X-Filename", filename)
		if displayName != "" || w.Header().Get("Content-Disposition") == "" {
			w.Header().Set("Content-Disposition", buildInlineContentDisposition(filename))
		}
		videoTracef("[video] setting filename headers: %s", filename)
	}
	if expectedLength > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(expectedLength, 10))
	}
	// Advertise duration on the direct range proxy so native players (and
	// reverse proxies) can size the stream without waiting for moov.
	if w.Header().Get("Content-Duration") == "" {
		if dur := h.providerOrCachedDuration(ctx, cleanPath); dur > 0 {
			durStr := fmt.Sprintf("%.3f", dur)
			w.Header().Set("X-Content-Duration", durStr)
			w.Header().Set("Content-Duration", durStr)
		}
	}
	normalizeMediaContentType(w, filename, cleanPath)
	writeDlnaHeaders(w, r)

	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}

	// Log the status being written back to client
	videoTracef("[video] writing response to client: path=%q status=%d range=%q", cleanPath, status, rangeHeader)
	w.WriteHeader(status)

	if r.Method == http.MethodHead {
		return true, nil
	}

	if resp.Body != nil {
		// Start tracking this stream
		var rangeStart, rangeEnd int64
		// Parse range if present (simplified)
		accountID := h.resolveAccountID(r)
		streamID, bytesCounter, activityCounter = tracker.StartStreamWithAccount(r, cleanPath, expectedLength, rangeStart, rangeEnd, accountID)
		defer tracker.EndStream(streamID)

		reader := io.Reader(resp.Body)
		if expectedLength > 0 {
			reader = io.LimitReader(resp.Body, expectedLength)
		}

		buf := make([]byte, 512*1024) // 512KB buffer
		var total int64
		flusher, _ := w.(http.Flusher)
		flushCounter := 0
		const flushInterval = 1

		lastLogBytes := int64(0)
		const logInterval = 10 * 1024 * 1024 // Log every 10MB
		const throughputLogInterval = 5 * time.Second
		throughputLogAt := time.Now()
		var providerWindowBytes int64
		var providerWindowRead time.Duration
		var clientWindowBytes int64
		var clientWindowWrite time.Duration
		var upstreamWatch pipelineBlockWatch
		stopUpstreamStarvationWatch := monitorPipelineStarvation(
			ctx,
			&upstreamWatch,
			pipelineStarvationTimeout,
			pipelineStarvationCheckInterval,
			func(blockedFor time.Duration) bool {
				marked := tracker.MarkPlaybackMigration(streamID, "backend-starvation")
				if marked {
					log.Printf("[stream-migration] upstream starvation detected in provider stream: path=%q blockedFor=%v streamID=%s",
						cleanPath, blockedFor.Round(time.Millisecond), streamID)
				} else {
					log.Printf("[stream-health] upstream read blocked in provider stream without playback metadata: path=%q blockedFor=%v streamID=%s",
						cleanPath, blockedFor.Round(time.Millisecond), streamID)
				}
				return true
			},
		)
		defer stopUpstreamStarvationWatch()

		videoTracef("[video] starting stream copy: path=%q range=%q streamID=%s", cleanPath, rangeHeader, streamID)

		for {
			// Check if context is cancelled (client disconnected)
			select {
			case <-ctx.Done():
				log.Printf("[video] SEEK ABORT: provider stream cancelled path=%q total=%d range=%q reason=%v", cleanPath, total, rangeHeader, ctx.Err())
				return true, ctx.Err()
			default:
			}

			upstreamWatch.begin()
			readStart := time.Now()
			n, readErr := reader.Read(buf)
			upstreamWatch.end()
			providerWindowRead += time.Since(readStart)
			if n > 0 {
				providerWindowBytes += int64(n)
				if expectedLength > 0 {
					remaining := expectedLength - total
					if remaining <= 0 {
						if flusher != nil {
							flusher.Flush()
						}
						videoTracef("[video] provider stream complete path=%q total=%d range=%q (expected-bytes=%d)", cleanPath, total, rangeHeader, expectedLength)
						break
					}
					if int64(n) > remaining {
						n = int(remaining)
					}
				}

				writeStart := time.Now()
				written, writeErr := w.Write(buf[:n])
				clientWindowWrite += time.Since(writeStart)
				if writeErr != nil {
					if isClientGone(writeErr) || ctx.Err() == context.Canceled {
						log.Printf("[video] SEEK ABORT: client disconnected path=%q bytes=%d total=%d range=%q", cleanPath, n, total, rangeHeader)
						return true, nil
					}
					log.Printf("[video] SEEK ERROR: provider write error path=%q bytes=%d total=%d range=%q err=%v", cleanPath, n, total, rangeHeader, writeErr)
					return true, writeErr
				}

				total += int64(written)
				clientWindowBytes += int64(written)
				// Update stream tracking bytes and activity counters
				if bytesCounter != nil {
					atomic.StoreInt64(bytesCounter, total)
				}
				if activityCounter != nil {
					atomic.StoreInt64(activityCounter, time.Now().UnixNano())
				}
				flushCounter++

				// Periodic progress logging
				if total-lastLogBytes >= logInterval {
					videoTracef("[video] streaming progress: path=%q total=%d range=%q", cleanPath, total, rangeHeader)
					lastLogBytes = total
				}

				if now := time.Now(); now.Sub(throughputLogAt) >= throughputLogInterval {
					window := now.Sub(throughputLogAt)
					if providerWindowBytes > 0 {
						logStreamThroughput("provider-read", cleanPath, providerWindowBytes, providerWindowRead, window)
						tracker.ObserveUpstreamThroughput(streamID, providerWindowBytes, providerWindowRead)
					}
					if clientWindowBytes > 0 {
						logStreamThroughput("client-write", cleanPath, clientWindowBytes, clientWindowWrite, window)
					}
					throughputLogAt = now
					providerWindowBytes = 0
					providerWindowRead = 0
					clientWindowBytes = 0
					clientWindowWrite = 0
				}

				// Flush less frequently to improve performance
				if flusher != nil && flushCounter >= flushInterval {
					flusher.Flush()
					flushCounter = 0
				}

				if expectedLength > 0 && total >= expectedLength {
					if flusher != nil {
						flusher.Flush()
					}
					videoTracef("[video] provider stream complete path=%q total=%d range=%q (expected-bytes=%d)", cleanPath, total, rangeHeader, expectedLength)
					break
				}
			}
			if readErr != nil {
				if readErr != io.EOF {
					log.Printf("[video] SEEK ERROR: provider read error path=%q total=%d range=%q err=%v", cleanPath, total, rangeHeader, readErr)
					if record, confirmed := h.failures.recordRecognizedFailure(cleanPath, readErr); confirmed {
						log.Printf("[stream-migration] confirmed missing-article stream failure during read path=%q range=%q total=%d err=%v", cleanPath, rangeHeader, total, readErr)
						reportConfirmedStreamFailure(cleanPath, record)
						h.invalidatePrequeuesForFailedPath(cleanPath)
					}
					return true, readErr
				}
				// Final flush on EOF
				if flusher != nil {
					flusher.Flush()
				}
				videoTracef("[video] provider stream complete path=%q total=%d range=%q", cleanPath, total, rangeHeader)
				break
			}
		}
	}

	return true, nil
}
