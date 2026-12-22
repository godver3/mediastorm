package usenet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/internal/usenetpool"
)

// Global usenet memory tracking for diagnostics
var (
	activeReaders   int64 // number of active usenet readers
	activeSegments  int64 // total segments across all active readers
	estimatedMemory int64 // estimated total bytes in usenet pipelines
	readerIDCounter int64
	debugReaderLogs = strings.EqualFold(strings.TrimSpace(os.Getenv("STRMR_USENET_READER_LOGS")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("STRMR_USENET_READER_LOGS")), "true")
)

const defaultDownloadWorkers = 15
const segmentFetchAttempts = 3

// Once an ordered segment is required by the reader, a fetch that yields no
// bytes for this long is retried. Look-ahead downloads are not timed out: only
// the segment currently capable of blocking playback is watched.
const requiredSegmentNoProgressTimeout = 3 * time.Second

// Allow protocol/integrity finalization after delivery, but retire abandoned work.
const consumedSegmentFinalizationTimeout = 30 * time.Second

var errSegmentFinalizationTimeout = errors.New("consumed segment finalization timed out")

var errRequiredSegmentNoProgress = errors.New("required usenet segment made no progress")

type progressWriter struct {
	writer         io.Writer
	lastProgressAt atomic.Int64
	written        atomic.Int64
}

func newProgressWriter(writer io.Writer) *progressWriter {
	w := &progressWriter{writer: writer}
	w.lastProgressAt.Store(time.Now().UnixNano())
	return w
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if n > 0 {
		w.written.Add(int64(n))
		w.lastProgressAt.Store(time.Now().UnixNano())
	}
	return n, err
}

func (w *progressWriter) bytesWritten() int64 {
	return w.written.Load()
}

// ActiveReaders returns the current number of active usenet readers.
func ActiveReaders() int64 {
	return atomic.LoadInt64(&activeReaders)
}

var (
	_ io.ReadCloser = &usenetReader{}
)

type ArticleNotFoundError struct {
	UnderlyingErr error
	BytesRead     int64
}

func (e *ArticleNotFoundError) Error() string {
	return e.UnderlyingErr.Error()
}

func (e *ArticleNotFoundError) Unwrap() error {
	return e.UnderlyingErr
}

type usenetReader struct {
	id                 int64
	log                *slog.Logger
	wg                 sync.WaitGroup
	cancel             context.CancelFunc
	rg                 segmentRange
	maxDownloadWorkers int
	init               chan any
	initDownload       sync.Once
	totalBytesRead     int64
	readStartedAt      time.Time
	lastReadLogAt      time.Time
	lastReadLogBytes   int64
	mu                 sync.Mutex
	closeOnce          sync.Once
	// Sliding window state for memory-efficient streaming
	windowStart int
	windowSize  int
	windowMu    sync.Mutex
	// gaps decides which articles without data are filled instead of ending
	// the read; nil fills none.
	gaps *GapFiller
}

func NewUsenetReaderWithActivity(
	ctx context.Context,
	cp usenetpool.Pool,
	rg segmentRange,
	maxDownloadWorkers int,
	activityLabel string,
	maxCacheSizeMB ...int, // Optional parameter for compatibility
) (io.ReadCloser, error) {
	return NewPlaybackReader(ctx, cp, rg, maxDownloadWorkers, activityLabel, nil)
}

// NewPlaybackReader is NewUsenetReaderWithActivity for a file that is being
// played: articles without data are filled as far as gaps allows, so the file
// keeps its length and the player gets past them. Whoever needs the exact bytes
// (the importer) uses NewUsenetReaderWithActivity, which reports them as
// missing.
func NewPlaybackReader(
	ctx context.Context,
	cp usenetpool.Pool,
	rg segmentRange,
	maxDownloadWorkers int,
	activityLabel string,
	gaps *GapFiller,
) (io.ReadCloser, error) {
	log := slog.Default()
	readerID := atomic.AddInt64(&readerIDCounter, 1)

	// Calculate memory usage estimate
	var totalSegmentSize int64
	for _, seg := range rg.segments {
		totalSegmentSize += seg.SegmentSize
	}

	readers := atomic.AddInt64(&activeReaders, 1)
	segs := atomic.AddInt64(&activeSegments, int64(len(rg.segments)))
	estMem := atomic.AddInt64(&estimatedMemory, totalSegmentSize)
	registerActivity(ActivityUsage{
		ID:             readerID,
		Label:          activityLabel,
		StartedAt:      time.Now().UTC(),
		Segments:       len(rg.segments),
		EstimatedBytes: totalSegmentSize,
		MaxWorkers:     maxDownloadWorkers,
	})

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	if debugReaderLogs {
		log.InfoContext(ctx, "usenet.reader.init",
			"reader_id", readerID,
			"segments", len(rg.segments),
			"range_start", rg.start,
			"range_end", rg.end,
			"range_bytes", rg.end-rg.start+1,
			"max_download_workers", maxDownloadWorkers,
			"est_segment_bytes_mb", totalSegmentSize/1024/1024,
			"global_active_readers", readers,
			"global_active_segments", segs,
			"global_est_memory_mb", estMem/1024/1024,
			"heap_alloc_mb", m.HeapAlloc/1024/1024,
			"pool", summarizePoolSnapshot(cp),
		)
	}
	ctx, cancel := context.WithCancel(ctx)

	// Calculate optimal window size based on workers and total segments
	windowSize := maxDownloadWorkers * 2
	if windowSize > 20 {
		windowSize = 20
	}
	if windowSize < 5 {
		windowSize = 5
	}

	ur := &usenetReader{
		id:                 readerID,
		log:                log,
		cancel:             cancel,
		rg:                 rg,
		init:               make(chan any, 1),
		maxDownloadWorkers: maxDownloadWorkers,
		windowStart:        0,
		windowSize:         windowSize,
		gaps:               gaps,
	}

	// Will start go routine pool with max download workers that will fill the cache

	ur.wg.Add(1)
	go func() {
		defer ur.wg.Done()
		ur.downloadManager(ctx, cp)
	}()

	return ur, nil
}

func (b *usenetReader) Close() error {
	b.closeOnce.Do(func() {
		// Decrement global counters
		var totalSegSize int64
		for _, seg := range b.rg.segments {
			totalSegSize += seg.SegmentSize
		}
		readers := atomic.AddInt64(&activeReaders, -1)
		segs := atomic.AddInt64(&activeSegments, -int64(len(b.rg.segments)))
		estMem := atomic.AddInt64(&estimatedMemory, -totalSegSize)
		unregisterActivity(b.id)

		b.mu.Lock()
		totalBytesRead := b.totalBytesRead
		readStartedAt := b.readStartedAt
		b.mu.Unlock()
		var avgDeliveryMBps float64
		if !readStartedAt.IsZero() {
			avgDeliveryMBps = mbps(totalBytesRead, time.Since(readStartedAt))
		}

		var m runtime.MemStats
		runtime.ReadMemStats(&m)

		if debugReaderLogs {
			b.log.Info("usenet.reader.closing",
				"reader_id", b.id,
				"total_bytes_read", totalBytesRead,
				"avg_delivery_mbps", avgDeliveryMBps,
				"segments_count", len(b.rg.segments),
				"freed_est_mb", totalSegSize/1024/1024,
				"global_active_readers", readers,
				"global_active_segments", segs,
				"global_est_memory_mb", estMem/1024/1024,
				"heap_alloc_mb", m.HeapAlloc/1024/1024,
			)
		}

		b.cancel()
		close(b.init)

		go func() {
			// Use a timeout to prevent cleanup from blocking indefinitely
			// if download workers are stuck on network I/O
			done := make(chan struct{})
			go func() {
				b.wg.Wait()
				close(done)
			}()

			select {
			case <-done:
				// Normal cleanup path
			case <-time.After(30 * time.Second):
				b.log.Warn("usenet.reader.cleanup_timeout",
					"reader_id", b.id,
					"total_bytes_read", b.totalBytesRead,
					"segments_count", len(b.rg.segments),
				)
				// Continue with cleanup anyway to free memory
			}

			_ = b.rg.Clear()
			b.rg = segmentRange{}

			b.log.Debug("usenet.reader.cleanup_complete")
		}()
	})

	return nil
}

// Read reads len(p) byte from the Buffer starting at the current offset.
// It returns the number of bytes read and an error if any.
// Returns io.EOF error if pointer is at the end of the Buffer.
func (b *usenetReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	b.initDownload.Do(func() {
		b.mu.Lock()
		b.readStartedAt = time.Now()
		b.lastReadLogAt = b.readStartedAt
		b.mu.Unlock()
		if debugReaderLogs {
			b.log.Info("usenet.reader.start_download",
				"reader_id", b.id,
				"segments", len(b.rg.segments),
				"range_start", b.rg.start,
				"range_end", b.rg.end,
				"range_bytes", b.rg.end-b.rg.start+1,
				"max_download_workers", b.maxDownloadWorkers,
			)
		}
		b.init <- struct{}{}
	})

	s, err := b.rg.Get()
	if err != nil {
		// Check if this is an article not found error
		b.mu.Lock()
		totalRead := b.totalBytesRead
		b.mu.Unlock()

		if b.isArticleNotFoundError(err) {
			if totalRead > 0 {
				// We read some data before failing - this is partial content
				return 0, &ArticleNotFoundError{
					UnderlyingErr: err,
					BytesRead:     totalRead,
				}
			}
			// No data read at all - this is corrupted/missing
			return 0, &ArticleNotFoundError{
				UnderlyingErr: err,
				BytesRead:     0,
			}
		}
		return 0, io.EOF
	}

	n := 0
	for n < len(p) {
		s.markRequired()
		reader := s.GetReader()
		nn, err := reader.Read(p[n:])
		s.clearRequired()
		n += nn
		s.addBytesRead(nn)
		if s.IsComplete() {
			atomic.CompareAndSwapInt64(&s.consumedAt, 0, time.Now().UnixNano())
		}

		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
			b.log.Warn("usenet segment read error",
				"segment_id", s.Id,
				"bytes", nn,
				"total_read", n,
				"error", err,
			)
		}

		// Track total bytes read
		b.mu.Lock()
		b.totalBytesRead += int64(nn)
		totalRead := b.totalBytesRead
		b.mu.Unlock()

		if nn > 0 {
			updateActivity(b.id, func(usage *ActivityUsage) {
				usage.BytesRead = totalRead
				usage.CurrentSegment = b.rg.current + 1
			})
			b.log.Debug("usenet.reader.bytes_read",
				"reader_id", b.id,
				"segment_id", s.Id,
				"chunk_bytes", nn,
				"segment_bytes_read", s.BytesRead(),
				"segment_expected", s.Length(),
				"reader_total_bytes", totalRead,
				"buffer_size", len(p),
			)
			b.maybeLogReadThroughput(totalRead)
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				segmentTotal := s.BytesRead()
				expected := s.Length()

				if segmentTotal > 0 && segmentTotal < expected && !s.HitNNTPBufferLimit() {
					s.adjustToBytesRead(segmentTotal)
					expected = s.Length()
				}

				b.log.Debug("usenet.segment.eof",
					"segment_id", s.Id,
					"segment_bytes_read", segmentTotal,
					"expected", expected,
					"hit_buffer_limit", s.HitNNTPBufferLimit(),
					"is_complete", s.IsComplete(),
				)

				// Validate segment boundary - bytesRead should match expected
				if !s.IsComplete() {
					if s.HitNNTPBufferLimit() {
						b.log.Warn(
							"usenet segment truncated by NNTP buffer limit",
							"segment_id", s.Id,
							"bytes_read", segmentTotal,
							"expected", expected,
						)
					} else if s.IsIncomplete() {
						b.log.Error(
							"usenet segment incomplete",
							"segment_id", s.Id,
							"bytes_read", segmentTotal,
							"expected", expected,
							"missing", expected-segmentTotal,
						)
					} else {
						b.log.Warn(
							"usenet segment boundary mismatch",
							"segment_id", s.Id,
							"bytes_read", segmentTotal,
							"expected", expected,
						)
					}
				}

				// Segment is fully read, remove it from the cache
				s, err = b.rg.Next()
				if err != nil {
					if n > 0 {
						return n, nil
					}

					// Check if this is an article not found error for next segment
					if b.isArticleNotFoundError(err) {
						if totalRead > 0 {
							// Return what we have read so far and the article error
							return n, &ArticleNotFoundError{
								UnderlyingErr: err,
								BytesRead:     totalRead,
							}
						}
					}
					return n, io.EOF
				}
			} else {
				// Check if this is an article not found error
				if b.isArticleNotFoundError(err) {
					if b.fillGap(s, totalRead, err) {
						continue
					}
					b.log.Warn(
						"usenet segment missing from providers",
						"segment_id", s.Id,
						"bytes_read", s.BytesRead(),
						"total_bytes", totalRead,
						"error", err,
					)
					return n, &ArticleNotFoundError{
						UnderlyingErr: err,
						BytesRead:     totalRead,
					}
				}
				return n, err
			}
		}
	}

	return n, nil
}

// fillGap makes s read as filler when its article has no data and gaps allows
// it. totalRead is what the reader delivered so far, which places s in the file.
func (b *usenetReader) fillGap(s *segment, totalRead int64, err error) bool {
	if s.BytesRead() > 0 {
		return false
	}
	// The whole article, also when the read starts in the middle of it.
	start := b.rg.start + totalRead - s.Start
	if !b.gaps.allow(s.Id, start, start+s.SegmentSize, err) {
		return false
	}
	s.fill()
	b.log.Warn("usenet segment has no data, filling the gap",
		"segment_id", s.Id,
		"offset", start,
		"bytes", s.Length(),
		"error", err,
	)
	return true
}

// isArticleNotFoundError checks if the error indicates articles were not found in providers
func (b *usenetReader) isArticleNotFoundError(err error) bool {
	return errors.Is(err, usenetpool.ErrArticleNotFoundInProviders)
}
