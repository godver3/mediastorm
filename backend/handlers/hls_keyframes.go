package handlers

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/streamheaders"
	"novastream/utils"
)

// Stable copy timelines.
//
// A browser needs a full-length, seekable HLS playlist. The Cast-style stable
// timeline gets one by re-encoding with a keyframe every hlsSegmentDuration, so
// segment N always starts at N*2s. When the source video is already
// browser-playable H.264, re-encoding is wasted work: the same guarantee holds
// if segments are cut exactly at the source's own keyframes. Those positions
// are read up front from the container index (Matroska Cues, MP4 sync-sample
// table) with a handful of range requests (MPEG-TS has no index and is
// sampled, see hls_keyframes_mpegts.go), grouped into ~4s segments, and the
// playlist then carries each segment's real duration. FFmpeg copies the video
// and cuts with the segment muxer at exactly those times; a far seek restarts
// it at the requested segment's keyframe.

const (
	// stableCopyTargetSegment is the minimum segment length when grouping
	// keyframes. Segments run from one chosen keyframe to the next, so they
	// are at least this long unless the GOP itself is shorter at the end.
	stableCopyTargetSegment = 4.0
	// stableCopyMaxSegment rejects indexes too sparse to seek with.
	stableCopyMaxSegment = 20.0
	// stableCopyMaxLongSegment bounds every segment when long segments are
	// allowed (video transcoding disabled).
	stableCopyMaxLongSegment = 120.0
	// stableCopyMaxFinalSegment bounds the last segment instead: from the
	// last keyframe to the end of the file it is often longer (a closing
	// still, or audio that runs past the video), and nobody seeks into it.
	stableCopyMaxFinalSegment = 60.0
	// stableCopyCutTolerance lets the segment muxer cut on a keyframe whose
	// timestamp differs slightly from the indexed one (container rounding).
	stableCopyCutTolerance = 0.05
	// stableCopySeekLead is added to a keyframe time when seeking so FFmpeg's
	// backward keyframe search lands on that keyframe rather than the one before.
	stableCopySeekLead = 0.25
	// stableCopyTSSeekBack: an MPEG-TS seek lands on the first keyframe at or
	// after the target, so a TS run seeks to just before its keyframe instead
	// (past the keyframe it would start one GOP late).
	stableCopyTSSeekBack = 0.1
	// stableCopyIndexTimeout bounds how long playback start may wait on the index.
	stableCopyIndexTimeout = 15 * time.Second
)

// errTSNotSampled: a remote transport stream is transcoded rather than sampled.
var errTSNotSampled = fmt.Errorf("%w: remote MPEG-TS is not sampled while it can be transcoded", errNoKeyframeIndex)

const (
	// stableCopyMaxIndexBytes caps a Cues element or moov box download.
	stableCopyMaxIndexBytes = 64 << 20
)

var errNoKeyframeIndex = errors.New("no usable keyframe index")

// rangeSource reads byte ranges of the media file.
type rangeSource interface {
	ReadRange(ctx context.Context, offset, length int64) ([]byte, error)
	Size() int64
	Close() error
}

// planStableCopySegments reads the source's keyframe index and returns the
// start time of every playlist segment (the first is always 0), on the same
// clock FFmpeg's output uses with -copyts -start_at_zero. allowLongSegments
// accepts sparse indexes (see groupKeyframeSegments).
func (m *HLSManager) planStableCopySegments(ctx context.Context, path, originalPath string, probe *UnifiedProbeResult, duration float64, allowLongSegments bool) (starts []float64, err error) {
	// The index comes from untrusted files; a parser bug must cost a
	// transcode fallback, never the request.
	defer func() {
		if r := recover(); r != nil {
			starts, err = nil, fmt.Errorf("%w: index parser panic: %v", errNoKeyframeIndex, r)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, stableCopyIndexTimeout)
	defer cancel()
	src, err := m.openRangeSource(ctx, path, originalPath)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	var keyframes []float64
	// Sampling a transport stream reads a good part of it: a local file is
	// quick, but over HTTP it is only worth the wait when the stream cannot be
	// transcoded instead.
	_, local := src.(*fileRangeSource)
	sampleTS := local || allowLongSegments
	videoPID := 0
	if probe != nil && probe.VideoMap != "" {
		// The primary video is not the first stream: only an MPEG-TS index
		// can be read for a chosen stream (by its PID).
		if probe.VideoStreamPID <= 0 {
			return nil, fmt.Errorf("%w: keyframe index of video stream %s not supported", errNoKeyframeIndex, probe.VideoMap)
		}
		videoPID = probe.VideoStreamPID
		if !sampleTS {
			return nil, errTSNotSampled
		}
		keyframes, err = mpegtsKeyframesForPID(ctx, src, duration, videoPID)
		if err != nil {
			return nil, err
		}
		startTime := 0.0
		if probe.StartTime > 0 {
			startTime = probe.StartTime
		}
		return groupKeyframeSegments(keyframes, startTime, duration, allowLongSegments)
	}
	switch {
	case isMatroskaPath(path) || isMatroskaPath(originalPath):
		keyframes, err = matroskaKeyframes(ctx, src)
	case isMP4LikePath(path) || isMP4LikePath(originalPath):
		keyframes, err = mp4Keyframes(ctx, src)
	case isMPEGTSPath(path) || isMPEGTSPath(originalPath):
		if !sampleTS {
			return nil, errTSNotSampled
		}
		keyframes, err = mpegtsKeyframes(ctx, src, duration)
	default:
		// Extension unknown (e.g. debrid URLs): sniff the container.
		keyframes, err = sniffKeyframes(ctx, src, duration, sampleTS)
	}
	if err != nil {
		return nil, err
	}
	startTime := 0.0
	if probe != nil && probe.StartTime > 0 {
		startTime = probe.StartTime
	}
	return groupKeyframeSegments(keyframes, startTime, duration, allowLongSegments)
}

func isMP4LikePath(path string) bool {
	lower := strings.ToLower(path)
	if i := strings.IndexAny(lower, "?#"); i >= 0 {
		lower = lower[:i]
	}
	for _, ext := range []string{".mp4", ".m4v", ".mov"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func sniffKeyframes(ctx context.Context, src rangeSource, duration float64, sampleTS bool) ([]float64, error) {
	head, err := src.ReadRange(ctx, 0, 1024)
	if err != nil {
		return nil, err
	}
	if len(head) >= 4 && binary.BigEndian.Uint32(head) == 0x1A45DFA3 {
		return matroskaKeyframes(ctx, src)
	}
	if len(head) >= 8 && (string(head[4:8]) == "ftyp" || string(head[4:8]) == "moov") {
		return mp4Keyframes(ctx, src)
	}
	if looksLikeMPEGTS(head) {
		if !sampleTS {
			return nil, errTSNotSampled
		}
		return mpegtsKeyframes(ctx, src, duration)
	}
	return nil, fmt.Errorf("%w: unrecognised container", errNoKeyframeIndex)
}

// groupKeyframeSegments turns keyframe times into segment start times.
// allowLongSegments drops the segment length limits: with transcoding
// disabled, a long segment (a seek inside it lands on its start) beats not
// playing at all. The index must still hold keyframes.
func groupKeyframeSegments(keyframes []float64, startTime, duration float64, allowLongSegments bool) ([]float64, error) {
	if duration <= 0 {
		return nil, fmt.Errorf("%w: unknown duration", errNoKeyframeIndex)
	}
	normalized := make([]float64, 0, len(keyframes))
	for _, t := range keyframes {
		t -= startTime
		if t > 0 && t < duration && !math.IsNaN(t) {
			normalized = append(normalized, t)
		}
	}
	sort.Float64s(normalized)
	starts := []float64{0}
	last := 0.0
	for _, t := range normalized {
		if t-last >= stableCopyTargetSegment {
			starts = append(starts, t)
			last = t
		}
	}
	if len(starts) < 2 && duration > stableCopyMaxSegment {
		return nil, fmt.Errorf("%w: index has no usable keyframes", errNoKeyframeIndex)
	}
	for i := range starts {
		end := duration
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		limit := stableCopyMaxSegment
		if i == len(starts)-1 {
			limit = stableCopyMaxFinalSegment
		}
		if allowLongSegments {
			// Still bounded: FFmpeg writes a segment whole before it is
			// served, and an index cut short (a scan that stopped early)
			// would leave one segment for the rest of the file.
			limit = max(limit, stableCopyMaxLongSegment)
		}
		if end-starts[i] > limit {
			return nil, fmt.Errorf("%w: %.1fs between indexed keyframes at %.1fs", errNoKeyframeIndex, end-starts[i], starts[i])
		}
	}
	return starts, nil
}

// --- sources -----------------------------------------------------------------

func (m *HLSManager) openRangeSource(ctx context.Context, path, originalPath string) (rangeSource, error) {
	probeSession := &HLSSession{ID: "keyframe-index", Path: path, OriginalPath: originalPath}
	direct, ok := m.getDirectURL(ctx, probeSession)
	if !ok {
		return nil, fmt.Errorf("%w: no direct URL for range reads", errNoKeyframeIndex)
	}
	if !isHTTPDirectURL(direct) {
		f, err := os.Open(strings.TrimSpace(direct))
		if err != nil {
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		return &fileRangeSource{f: f, size: st.Size()}, nil
	}
	target, headers := streamheaders.Extract(direct)
	src := &httpRangeSource{target: target, headers: headers, applyAuth: m.applyExternalUsenetWebDAVAuth}
	if _, err := src.ReadRange(ctx, 0, 1); err != nil {
		return nil, err
	}
	return src, nil
}

type fileRangeSource struct {
	f    *os.File
	size int64
}

func (s *fileRangeSource) Size() int64 { return s.size }

func (s *fileRangeSource) Close() error { return s.f.Close() }

func (s *fileRangeSource) ReadRange(_ context.Context, offset, length int64) ([]byte, error) {
	if offset >= s.size {
		return nil, io.EOF
	}
	if offset+length > s.size {
		length = s.size - offset
	}
	buf := make([]byte, length)
	n, err := s.f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

type httpRangeSource struct {
	target    string
	headers   map[string]string
	applyAuth func(*http.Request)
	size      int64
}

func (s *httpRangeSource) Size() int64 { return s.size }

func (s *httpRangeSource) Close() error { return nil }

func (s *httpRangeSource) ReadRange(ctx context.Context, offset, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	encoded, err := utils.EncodeURLWithSpaces(s.target)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, encoded, nil)
	if err != nil {
		return nil, err
	}
	streamheaders.Apply(req.Header, s.headers)
	if parsed, perr := url.Parse(s.target); perr == nil && parsed.User != nil {
		password, _ := parsed.User.Password()
		req.SetBasicAuth(parsed.User.Username(), password)
	} else if s.applyAuth != nil {
		s.applyAuth(req)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp, err := cdnClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("range read returned %s (server must support byte ranges)", resp.Status)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if slash := strings.LastIndex(cr, "/"); slash >= 0 {
			if total, perr := strconv.ParseInt(strings.TrimSpace(cr[slash+1:]), 10, 64); perr == nil {
				s.size = total
			}
		}
	}
	return io.ReadAll(io.LimitReader(resp.Body, length))
}

// --- Matroska -----------------------------------------------------------------

const (
	ebmlIDHeader       = 0x1A45DFA3
	mkvIDSegment       = 0x18538067
	mkvIDSeekHead      = 0x114D9B74
	mkvIDSeek          = 0x4DBB
	mkvIDSeekID        = 0x53AB
	mkvIDSeekPosition  = 0x53AC
	mkvIDInfo          = 0x1549A966
	mkvIDTimecodeScale = 0x2AD7B1
	mkvIDTracks        = 0x1654AE6B
	mkvIDTrackEntry    = 0xAE
	mkvIDTrackNumber   = 0xD7
	mkvIDTrackType     = 0x83
	mkvIDCues          = 0x1C53BB6B
	mkvIDCuePoint      = 0xBB
	mkvIDCueTime       = 0xB3
	mkvIDCueTrackPos   = 0xB7
	mkvIDCueTrack      = 0xF7
	mkvIDCluster       = 0x1F43B675
)

// ebmlElement is one parsed element header.
type ebmlElement struct {
	ID         uint64
	DataOffset int   // offset of the payload within the buffer
	Size       int64 // payload size, -1 when unknown
}

// readEBMLID reads an element ID (marker bits retained).
func readEBMLID(b []byte) (uint64, int, bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false
	}
	n := 1
	for mask := byte(0x80); n <= 4 && b[0]&mask == 0; mask >>= 1 {
		n++
	}
	if n > 4 || len(b) < n {
		return 0, 0, false
	}
	var id uint64
	for i := 0; i < n; i++ {
		id = id<<8 | uint64(b[i])
	}
	return id, n, true
}

// readEBMLSize reads an element size; -1 means unknown size.
func readEBMLSize(b []byte) (int64, int, bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false
	}
	n := 1
	for mask := byte(0x80); n <= 8 && b[0]&mask == 0; mask >>= 1 {
		n++
	}
	if n > 8 || len(b) < n {
		return 0, 0, false
	}
	value := uint64(b[0] & (0xFF >> n))
	allOnes := value == uint64(0xFF>>n)
	for i := 1; i < n; i++ {
		value = value<<8 | uint64(b[i])
		allOnes = allOnes && b[i] == 0xFF
	}
	if allOnes {
		return -1, n, true
	}
	return int64(value), n, true
}

func readEBMLElement(b []byte, offset int) (ebmlElement, bool) {
	if offset < 0 || offset >= len(b) {
		return ebmlElement{}, false
	}
	id, idLen, ok := readEBMLID(b[offset:])
	if !ok {
		return ebmlElement{}, false
	}
	// Sizes stay int64: the Segment of a file over 2 GiB is that large. Callers
	// bound a size by their buffer before slicing with it.
	size, sizeLen, ok := readEBMLSize(b[offset+idLen:])
	if !ok {
		return ebmlElement{}, false
	}
	return ebmlElement{ID: id, DataOffset: offset + idLen + sizeLen, Size: size}, true
}

// ebmlChildren iterates the complete child elements of payload.
func ebmlChildren(payload []byte, fn func(el ebmlElement, data []byte)) {
	for off := 0; off < len(payload); {
		el, ok := readEBMLElement(payload, off)
		if !ok || el.Size < 0 || el.Size > int64(len(payload)-el.DataOffset) {
			return
		}
		fn(el, payload[el.DataOffset:el.DataOffset+int(el.Size)])
		off = el.DataOffset + int(el.Size)
	}
}

func ebmlUint(b []byte) uint64 {
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v
}
