package usenet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sourcegraph/conc/pool"
	"novastream/internal/usenetpool"
)

func (b *usenetReader) maybeLogReadThroughput(totalRead int64) {
	if !debugReaderLogs {
		return
	}
	now := time.Now()

	b.mu.Lock()
	startedAt := b.readStartedAt
	lastAt := b.lastReadLogAt
	lastBytes := b.lastReadLogBytes
	if startedAt.IsZero() {
		b.mu.Unlock()
		return
	}
	if now.Sub(lastAt) < 15*time.Second && totalRead-lastBytes < 64*1024*1024 {
		b.mu.Unlock()
		return
	}
	b.lastReadLogAt = now
	b.lastReadLogBytes = totalRead
	currentSegment := b.rg.current
	segmentCount := len(b.rg.segments)
	b.mu.Unlock()

	b.log.Info("usenet.reader.throughput",
		"reader_id", b.id,
		"delivered_bytes", totalRead,
		"delivered_mb", totalRead/1024/1024,
		"avg_delivery_mbps", mbps(totalRead, now.Sub(startedAt)),
		"recent_delivery_mbps", mbps(totalRead-lastBytes, now.Sub(lastAt)),
		"segment_index", currentSegment,
		"segments", segmentCount,
		"elapsed", now.Sub(startedAt).String(),
	)
}

func (b *usenetReader) downloadManager(
	ctx context.Context,
	cp usenetpool.Pool,
) {
	select {
	case _, ok := <-b.init:
		if !ok {
			return
		}

		downloadWorkers := b.maxDownloadWorkers
		if downloadWorkers == 0 {
			downloadWorkers = defaultDownloadWorkers
		}

		pool := pool.New().
			WithMaxGoroutines(downloadWorkers).
			WithContext(ctx)

		var activeDownloads int64
		var completedDownloads int64
		var failedDownloads int64
		var downloadedBytes int64

		if debugReaderLogs {
			b.log.InfoContext(ctx, "usenet.download_manager.starting",
				"reader_id", b.id,
				"total_segments", len(b.rg.segments),
				"max_workers", downloadWorkers,
				"pool", summarizePoolSnapshot(cp),
			)
		}

		progressDone := make(chan struct{})
		if debugReaderLogs {
			go b.logDownloadProgress(ctx, cp, progressDone, &activeDownloads, &completedDownloads, &failedDownloads, &downloadedBytes)
		}

		// Download all segments in the range (now limited at segment range level)
		for _, seg := range b.rg.segments {
			if ctx.Err() != nil {
				break
			}

			s := seg
			segmentID := s.Id
			pool.Go(func(c context.Context) error {
				// Keep one synchronized writer snapshot for the entire fetch. A reader
				// can close the segment while an NNTP request is between retry attempts;
				// re-reading s.writer after Close clears it would pass a typed nil writer
				// into nntppool and panic instead of returning the closed-pipe error.
				w := s.Writer()
				if w == nil {
					return nil
				}
				startedAt := time.Now()
				active := atomic.AddInt64(&activeDownloads, 1)
				b.log.DebugContext(c, "usenet.segment.download_starting",
					"reader_id", b.id,
					"segment_id", segmentID,
					"segment_size", s.SegmentSize,
					"active_downloads", active,
				)
				defer atomic.AddInt64(&activeDownloads, -1)

				bytesFetched, err := b.fetchRequiredSegmentBody(c, cp, segmentID, w, s.groups, s)
				duration := time.Since(startedAt)
				if bytesFetched > 0 {
					atomic.AddInt64(&downloadedBytes, bytesFetched)
				}
				if !errors.Is(err, context.Canceled) {
					cErr := w.CloseWithError(err)
					if cErr != nil {
						b.log.ErrorContext(c, "Error closing segment buffer:",
							"reader_id", b.id,
							"segment_id", segmentID,
							"error", cErr,
						)
					}

					if err != nil && !errors.Is(err, context.Canceled) {
						atomic.AddInt64(&failedDownloads, 1)
						b.log.WarnContext(c, "usenet.segment.fetch_error",
							"reader_id", b.id,
							"segment_id", segmentID,
							"segment_size", s.SegmentSize,
							"bytes_fetched", bytesFetched,
							"duration", duration.String(),
							"download_mbps", mbps(bytesFetched, duration),
							"active_downloads", atomic.LoadInt64(&activeDownloads),
							"error", err,
							"pool", summarizePoolSnapshot(cp),
						)
						return err
					}

					completed := atomic.AddInt64(&completedDownloads, 1)
					b.log.DebugContext(c, "usenet.segment.fetch_complete",
						"reader_id", b.id,
						"segment_id", segmentID,
						"segment_size", s.SegmentSize,
						"bytes_fetched", bytesFetched,
						"duration", duration.String(),
						"download_mbps", mbps(bytesFetched, duration),
						"completed_segments", completed,
						"total_segments", len(b.rg.segments),
						"active_downloads", atomic.LoadInt64(&activeDownloads),
					)
					return nil
				}

				// Cancellation is not EOF. Preserve it through the pipe so the
				// ordered reader stops immediately instead of walking every empty
				// look-ahead segment and reporting false boundary mismatches.
				err = w.CloseWithError(context.Canceled)
				if err != nil {
					b.log.ErrorContext(c, "Error closing segment writer:",
						"reader_id", b.id,
						"segment_id", segmentID,
						"error", err,
					)
				}

				return nil
			})
		}

		if err := pool.Wait(); err != nil {
			if debugReaderLogs {
				close(progressDone)
			}
			b.log.DebugContext(ctx, "Error downloading segments:",
				"reader_id", b.id,
				"error", err,
				"pool", summarizePoolSnapshot(cp),
			)
			return
		}
		if debugReaderLogs {
			close(progressDone)
			b.log.InfoContext(ctx, "usenet.download_manager.complete",
				"reader_id", b.id,
				"total_segments", len(b.rg.segments),
				"completed_segments", atomic.LoadInt64(&completedDownloads),
				"failed_segments", atomic.LoadInt64(&failedDownloads),
				"downloaded_mb", atomic.LoadInt64(&downloadedBytes)/1024/1024,
				"pool", summarizePoolSnapshot(cp),
			)
		}
	case <-ctx.Done():
		return
	}
}

func (b *usenetReader) fetchSegmentBody(
	ctx context.Context,
	cp usenetpool.Pool,
	segmentID string,
	w io.Writer,
	groups []string,
) (int64, error) {
	return b.fetchSegmentBodyWithWatchdog(ctx, cp, segmentID, w, groups, nil, 0)
}

func (b *usenetReader) fetchRequiredSegmentBody(
	ctx context.Context,
	cp usenetpool.Pool,
	segmentID string,
	w io.Writer,
	groups []string,
	segment *segment,
) (int64, error) {
	return b.fetchSegmentBodyWithWatchdog(
		ctx, cp, segmentID, w, groups, segment, requiredSegmentNoProgressTimeout,
	)
}

func (b *usenetReader) fetchSegmentBodyWithWatchdog(
	ctx context.Context,
	cp usenetpool.Pool,
	segmentID string,
	w io.Writer,
	groups []string,
	segment *segment,
	noProgressTimeout time.Duration,
) (int64, error) {
	var lastErr error
	for attempt := 1; attempt <= segmentFetchAttempts; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}

		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		var trackedWriter *progressWriter
		bodyWriter := w
		if segment != nil && noProgressTimeout > 0 {
			trackedWriter = newProgressWriter(w)
			bodyWriter = trackedWriter
		}
		watchDone := make(chan struct{})
		watchExited := make(chan struct{})
		// Only one of BODY completion or watchdog cancellation may win.
		var attemptFinished atomic.Bool
		var stalled atomic.Bool
		var finalizationExpired atomic.Bool
		if trackedWriter != nil {
			go func() {
				defer close(watchExited)
				interval := noProgressTimeout / 4
				if interval > 250*time.Millisecond {
					interval = 250 * time.Millisecond
				}
				if interval <= 0 {
					interval = time.Millisecond
				}
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-watchDone:
						return
					case <-attemptCtx.Done():
						return
					case now := <-ticker.C:
						if ctx.Err() != nil {
							return
						}
						// A retired segment is cleanup, not starvation. Cancel its
						// remaining BODY work without reporting a playback failure.
						if atomic.LoadInt32(&segment.closed) != 0 {
							if !attemptFinished.CompareAndSwap(false, true) {
								return
							}
							cancelAttempt()
							return
						}
						if consumedAt := atomic.LoadInt64(&segment.consumedAt); consumedAt != 0 && now.Sub(time.Unix(0, consumedAt)) >= consumedSegmentFinalizationTimeout {
							if !attemptFinished.CompareAndSwap(false, true) {
								return
							}
							finalizationExpired.Store(true)
							cancelAttempt()
							return
						}
						if segment.requiredStalled(now, trackedWriter.lastProgressAt.Load(), noProgressTimeout) {
							if !attemptFinished.CompareAndSwap(false, true) {
								return
							}
							stalled.Store(true)
							cancelAttempt()
							return
						}
					}
				}
			}()
		}

		bytesFetched, err := cp.Body(attemptCtx, segmentID, bodyWriter, groups)
		attemptFinished.CompareAndSwap(false, true)
		close(watchDone)
		if trackedWriter != nil {
			<-watchExited
		}
		cancelAttempt()
		if trackedWriter != nil {
			if written := trackedWriter.bytesWritten(); written > bytesFetched {
				bytesFetched = written
			}
		}
		if finalizationExpired.Load() {
			return bytesFetched, fmt.Errorf("%w: %s", errSegmentFinalizationTimeout, segmentID)
		}
		// A provider may race the watchdog and report a nil error after its
		// context was cancelled. Do not turn that zero-progress timeout into a
		// successful empty segment.
		if stalled.Load() && err == nil {
			err = context.Canceled
		}
		if err == nil {
			if attempt > 1 {
				b.log.InfoContext(ctx, "usenet.segment.fetch_retry_success",
					"reader_id", b.id,
					"segment_id", segmentID,
					"attempt", attempt,
					"bytes_fetched", bytesFetched,
				)
			}
			return bytesFetched, nil
		}

		if errors.Is(err, usenetpool.ErrArticleEmpty) && !errors.Is(err, usenetpool.ErrProviderUnavailable) {
			// Every provider has answered; asking again gives the same.
			return 0, err
		}
		if stalled.Load() {
			lastErr = fmt.Errorf(
				"%w for %s after %s: %v",
				errRequiredSegmentNoProgress,
				segmentID,
				noProgressTimeout,
				err,
			)
			b.log.WarnContext(ctx, "usenet.required_segment.no_progress",
				"reader_id", b.id,
				"segment_id", segmentID,
				"attempt", attempt,
				"bytes_fetched", bytesFetched,
				"timeout", noProgressTimeout.String(),
				"pool", summarizePoolSnapshot(cp),
			)
			// Retrying after partial output would duplicate bytes in the segment
			// pipe. Surface the failure so playback can recover or migrate.
			if bytesFetched > 0 {
				return bytesFetched, fmt.Errorf("%w: %w", errSegmentStoppedArriving, lastErr)
			}
			if attempt == segmentFetchAttempts {
				return bytesFetched, lastErr
			}
		} else {
			lastErr = err
		}

		if bytesFetched > 0 || (!stalled.Load() && errors.Is(err, context.Canceled)) {
			return bytesFetched, err
		}
		if attempt == segmentFetchAttempts {
			return 0, err
		}

		delay := time.Duration(attempt*attempt) * 250 * time.Millisecond
		b.log.WarnContext(ctx, "usenet.segment.fetch_retry",
			"reader_id", b.id,
			"segment_id", segmentID,
			"attempt", attempt,
			"next_attempt", attempt+1,
			"delay", delay.String(),
			"error", err,
			"pool", summarizePoolSnapshot(cp),
		)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
	return 0, lastErr
}

func (b *usenetReader) logDownloadProgress(
	ctx context.Context,
	cp usenetpool.Pool,
	done <-chan struct{},
	activeDownloads, completedDownloads, failedDownloads, downloadedBytes *int64,
) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	startedAt := time.Now()
	var lastBytes int64
	var lastAt = startedAt

	for {
		select {
		case <-ticker.C:
			now := time.Now()
			currentBytes := atomic.LoadInt64(downloadedBytes)
			b.mu.Lock()
			deliveredBytes := b.totalBytesRead
			currentSegment := b.rg.current
			b.mu.Unlock()
			b.log.InfoContext(ctx, "usenet.download_manager.progress",
				"reader_id", b.id,
				"active_downloads", atomic.LoadInt64(activeDownloads),
				"completed_segments", atomic.LoadInt64(completedDownloads),
				"failed_segments", atomic.LoadInt64(failedDownloads),
				"total_segments", len(b.rg.segments),
				"downloaded_mb", currentBytes/1024/1024,
				"delivered_mb", deliveredBytes/1024/1024,
				"avg_download_mbps", mbps(currentBytes, now.Sub(startedAt)),
				"recent_download_mbps", mbps(currentBytes-lastBytes, now.Sub(lastAt)),
				"avg_delivery_mbps", mbps(deliveredBytes, now.Sub(startedAt)),
				"segment_index", currentSegment,
				"pool", summarizePoolSnapshot(cp),
			)
			lastBytes = currentBytes
			lastAt = now
		case <-done:
			return
		case <-ctx.Done():
			return
		}
	}
}

// GlobalReaderStats returns current global usenet reader memory diagnostics.
func GlobalReaderStats() (readers, segments, estMemoryMB int64) {
	return atomic.LoadInt64(&activeReaders),
		atomic.LoadInt64(&activeSegments),
		atomic.LoadInt64(&estimatedMemory) / 1024 / 1024
}

func mbps(bytes int64, duration time.Duration) float64 {
	if bytes <= 0 || duration <= 0 {
		return 0
	}
	return float64(bytes) / 1024 / 1024 / duration.Seconds()
}

func summarizePoolSnapshot(cp usenetpool.Pool) string {
	if cp == nil {
		return "unavailable"
	}

	snapshot := cp.GetMetricsSnapshot()
	providers := make([]string, 0, len(snapshot.ProviderMetrics))
	active := 0
	for _, p := range snapshot.ProviderMetrics {
		active += p.ActiveConnections
		providers = append(providers, fmt.Sprintf(
			"%s state=%v conn=%d/%d bytes_down_mb=%d articles=%d errors=%d",
			p.Host,
			p.State,
			p.ActiveConnections,
			p.MaxConnections,
			p.BytesDownloaded/1024/1024,
			p.ArticlesDownloaded,
			p.TotalErrors,
		))
	}

	return fmt.Sprintf(
		"active=%d errors=%d providers=[%s]",
		active,
		snapshot.TotalErrors,
		strings.Join(providers, "; "),
	)
}
