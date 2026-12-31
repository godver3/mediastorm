package usenet

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acomagu/bufpipe"
	"github.com/mnightingale/rapidyenc"
)

// skipReader wraps an io.Reader and skips the first N bytes
type skipReader struct {
	reader    io.Reader
	skipBytes int64
	skipped   bool
}

func (sr *skipReader) Read(p []byte) (n int, err error) {
	if !sr.skipped {
		// Skip the required bytes first
		skipped, err := io.CopyN(io.Discard, sr.reader, sr.skipBytes)
		if err != nil && err != io.EOF {
			slog.Default().Warn("skipReader: skip operation failed",
				"requested_skip", sr.skipBytes,
				"actual_skipped", skipped,
				"error", err,
			)
			return 0, fmt.Errorf("skip failed after %d/%d bytes: %w", skipped, sr.skipBytes, err)
		}
		if skipped < sr.skipBytes {
			slog.Default().Warn("skipReader: insufficient data to skip",
				"requested_skip", sr.skipBytes,
				"actual_skipped", skipped,
			)
			// If we hit EOF before skipping enough, there's no more data to read
			return 0, io.EOF
		}
		sr.skipped = true
	}

	// Now read normally
	return sr.reader.Read(p)
}

type Segment struct {
	Id    string
	Start int64
	Size  int64 // Size of the segment in bytes
}

const nntpBufferLimitBytes int64 = 2 * 1024 * 1024

var (
	ErrSegmentLimit = errors.New("segment limit reached")
)

type segmentRange struct {
	start    int64
	end      int64
	segments []*segment
	current  int
}

func (r segmentRange) Get() (*segment, error) {
	if r.current >= len(r.segments) {
		return nil, ErrSegmentLimit
	}

	return r.segments[r.current], nil
}

func (r *segmentRange) Next() (*segment, error) {
	if r.current >= len(r.segments) {
		return nil, ErrSegmentLimit
	}

	// Ignore close errors
	_ = r.segments[r.current].Close()

	r.current++

	return r.Get()
}

func (r segmentRange) Segments() []*segment {
	return r.segments
}

func (r *segmentRange) Clear() error {
	segmentCount := len(r.segments)
	var totalFreedMemory int64

	for _, s := range r.segments {
		totalFreedMemory += s.SegmentSize
		if err := s.Close(); err != nil {
			slog.Warn("usenet.segment.cleanup_error",
				"segment_id", s.Id,
				"error", err,
			)
			return err
		}
	}

	slog.Debug("usenet.segment_range.cleared",
		"segments_freed", segmentCount,
	)

	r.segments = nil

	return nil
}

// yencDecodeBufferSize is the minimum scratch buffer handed to the yEnc
// decoder; it must exceed the longest yEnc header line.
const yencDecodeBufferSize = 32 * 1024

type segment struct {
	Id            string
	Start         int64
	End           int64
	SegmentSize   int64
	groups        []string
	reader        *bufpipe.PipeReader
	writer        *bufpipe.PipeWriter
	once          sync.Once
	mx            sync.Mutex
	bytesRead     int64
	fetchLogged   int32
	limited       io.Reader
	boundBytes    int64
	decoder       *rapidyenc.Decoder
	maxReadWindow int64
	consumedAt    int64
	requiredSince int64
	closed        int32
	refetches     int // used by the reader's goroutine only
}

// Required state covers one consumer read, including decoder initialization.
// Time spent prefetched or between reads is not playback starvation.
func (s *segment) markRequired() {
	atomic.StoreInt64(&s.requiredSince, time.Now().UnixNano())
}

func (s *segment) clearRequired() {
	atomic.StoreInt64(&s.requiredSince, 0)
}

func (s *segment) isRequired() bool {
	return atomic.LoadInt32(&s.closed) == 0 && atomic.LoadInt64(&s.requiredSince) != 0
}

func (s *segment) requiredStalled(now time.Time, lastProgress int64, timeout time.Duration) bool {
	since := atomic.LoadInt64(&s.requiredSince)
	if since == 0 || atomic.LoadInt32(&s.closed) != 0 {
		return false
	}
	if since > lastProgress {
		lastProgress = since
	}
	return now.Sub(time.Unix(0, lastProgress)) >= timeout
}

func (s *segment) GetReader() io.Reader {
	s.once.Do(func() {
		// Create a bounded reader that enforces segment boundaries
		// This ensures we only read the exact bytes needed for this segment
		initialWindow := s.End - s.Start + 1
		if initialWindow < 0 {
			initialWindow = 0
		}
		if s.maxReadWindow == 0 {
			s.maxReadWindow = initialWindow
		}
		s.boundBytes = initialWindow

		var baseReader io.Reader = s.reader
		if s.reader != nil {
			bufReader := bufio.NewReader(baseReader)
			if isYEncStream(bufReader) {
				decoder := rapidyenc.NewDecoder(bufReader)
				s.decoder = decoder
				// rapidyenc decodes in the caller's buffer and spins returning
				// (0, nil) when it is shorter than a yEnc header line, which the
				// window limiter below produces for small ranges. Buffering here
				// guarantees the decoder a full scratch buffer.
				baseReader = bufio.NewReaderSize(decoder, yencDecodeBufferSize)
			} else {
				baseReader = bufReader
			}
		}

		if s.decoder != nil {
			if partSize := s.decoder.Meta.PartSize; partSize > 0 {
				if s.SegmentSize > 0 && s.SegmentSize != partSize {
					slog.Default().Debug("usenet.segment.part_size_detected",
						"segment_id", s.Id,
						"metadata_size", s.SegmentSize,
						"yenc_part_size", partSize,
					)
				}
				s.SegmentSize = partSize
				maxReadable := partSize - s.Start
				if maxReadable < 0 {
					maxReadable = 0
				}
				if maxReadable > 0 && maxReadable < s.boundBytes {
					oldEnd := s.End
					s.boundBytes = maxReadable
					s.End = s.Start + maxReadable - 1
					slog.Default().Debug("usenet.segment.window_adjusted",
						"segment_id", s.Id,
						"start", s.Start,
						"old_end", oldEnd,
						"new_end", s.End,
						"metadata_window", initialWindow,
						"adjusted_window", s.boundBytes,
						"part_size", partSize,
					)
				}
			} else if s.SegmentSize > 0 && s.Start == 0 && s.SegmentSize != s.boundBytes {
				// Only adjust boundBytes to SegmentSize if we're reading the entire segment (Start=0)
				// Otherwise, respect the explicitly requested Start/End range
				s.boundBytes = s.SegmentSize
				oldEnd := s.End
				s.End = s.Start + s.boundBytes - 1
				slog.Default().Debug("usenet.segment.window_adjusted",
					"segment_id", s.Id,
					"start", s.Start,
					"old_end", oldEnd,
					"new_end", s.End,
					"metadata_window", initialWindow,
					"adjusted_window", s.boundBytes,
				)
			}
		}

		// After refetch, what was read before the connection was lost is skipped too.
		delivered := s.BytesRead()
		if skip := s.Start + delivered; skip > 0 {
			baseReader = &skipReader{reader: baseReader, skipBytes: skip}
		}

		if s.boundBytes < 0 {
			s.boundBytes = 0
		}

		// Limit reads to the decoded byte window for this segment.
		s.limited = io.LimitReader(baseReader, max(s.boundBytes-delivered, 0))

		slog.Default().Debug("usenet.segment.reader_initialized",
			"segment_id", s.Id,
			"start", s.Start,
			"end", s.End,
			"bound_bytes", s.boundBytes,
			"has_decoder", s.decoder != nil,
			"segment_size", s.SegmentSize,
			"initial_window", initialWindow,
		)
	})

	return s.limited
}

// refetch gives the segment a new pipe for downloading its article once more, and
// returns the end to write to. Reading goes on after the bytes read so far. It
// returns nil when the segment is closed. Only for the reader's goroutine.
func (s *segment) refetch() *bufpipe.PipeWriter {
	s.mx.Lock()
	defer s.mx.Unlock()
	if atomic.LoadInt32(&s.closed) != 0 || s.reader == nil {
		return nil
	}
	_ = s.reader.Close()
	s.reader, s.writer = bufpipe.New(nil)
	s.decoder = nil
	s.once = sync.Once{}
	return s.writer
}

func (s *segment) Length() int64 {
	return s.End - s.Start + 1
}

func (s *segment) adjustToBytesRead(total int64) {
	if total < 0 {
		total = 0
	}

	s.mx.Lock()
	defer s.mx.Unlock()

	s.boundBytes = total
	s.maxReadWindow = total

	if total == 0 {
		s.End = s.Start - 1
	} else {
		s.End = s.Start + total - 1
	}

	if s.decoder != nil && s.decoder.Meta.PartSize > 0 {
		s.SegmentSize = s.decoder.Meta.PartSize
	} else {
		s.SegmentSize = total
	}

	s.boundBytes = total

	slog.Default().Debug("usenet.segment.adjusted_to_bytes",
		"segment_id", s.Id,
		"total_bytes", total,
		"start", s.Start,
		"end", s.End,
	)
}

func (s *segment) addBytesRead(n int) {
	if n <= 0 {
		return
	}
	atomic.AddInt64(&s.bytesRead, int64(n))

	slog.Default().Debug("usenet.segment.bytes_read_accumulate",
		"segment_id", s.Id,
		"delta", n,
		"total", atomic.LoadInt64(&s.bytesRead),
		"expected", s.Length(),
	)
}

func (s *segment) BytesRead() int64 {
	return atomic.LoadInt64(&s.bytesRead)
}

// IsComplete returns true if the segment has been read completely
func (s *segment) IsComplete() bool {
	bytesRead := atomic.LoadInt64(&s.bytesRead)
	expected := s.Length()
	return bytesRead >= expected
}

// IsIncomplete returns true if the segment is partially read and could cause corruption
func (s *segment) IsIncomplete() bool {
	bytesRead := atomic.LoadInt64(&s.bytesRead)
	expected := s.Length()
	if expected <= 0 || bytesRead <= 0 {
		return false
	}

	return bytesRead < expected
}

func (s *segment) HitNNTPBufferLimit() bool {
	return s.hitNNTPBufferLimit(atomic.LoadInt64(&s.bytesRead))
}

func (s *segment) hitNNTPBufferLimit(bytesRead int64) bool {
	if bytesRead <= 0 {
		return false
	}

	expected := s.Length()
	if bytesRead >= expected {
		return false
	}

	totalRead := bytesRead + s.Start

	if totalRead < nntpBufferLimitBytes {
		return false
	}

	return s.Start+expected > nntpBufferLimitBytes
}

func (s *segment) Close() error {
	atomic.StoreInt32(&s.closed, 1)
	s.clearRequired()
	s.mx.Lock()
	defer s.mx.Unlock()

	var e1, e2 error

	if s.decoder != nil {
		s.decoder = nil
	}

	if s.reader != nil {
		e1 = s.reader.Close()
		s.reader = nil
	}

	if s.writer != nil {
		e2 = s.writer.Close()
		s.writer = nil
	}

	return errors.Join(e1, e2)
}

func (s *segment) Writer() *bufpipe.PipeWriter {
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.writer
}

func (s *segment) ID() string {
	return s.Id
}

func (s *segment) Groups() []string {
	return s.groups
}

func isYEncStream(r *bufio.Reader) bool {
	const yEncPrefix = "=ybegin"

	peek, err := r.Peek(len(yEncPrefix))
	if err != nil {
		return false
	}

	return bytes.Equal(peek[:len(yEncPrefix)], []byte(yEncPrefix))
}
