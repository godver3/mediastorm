package handlers

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"novastream/services/castcaps"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/credits"
	"novastream/services/libraryaccess"
	"novastream/services/playback"
	"novastream/services/streaming"
)

var transmuxableExtensions = map[string]struct{}{
	".mkv":  {},
	".ts":   {},
	".m2ts": {},
	".mts":  {},
	".avi":  {},
	".mpg":  {},
	".mpeg": {},
}

var googleVideoURLPattern = regexp.MustCompile(`https?://[^\s\]\)]+googlevideo\.com/[^\s\]\)]+`)

var debridFilePathPattern = regexp.MustCompile(`(?i)^/?debrid/[^/]+/[^/]+/file/[^/]+/(.+)$`)
var bluRayStreamPathPattern = regexp.MustCompile(`(?i)^(.*BDMV/)STREAM/([0-9]{5})\.m2ts$`)

var copyableAudioCodecs = map[string]struct{}{
	"aac":  {},
	"ac3":  {},
	"eac3": {},
	"mp3":  {},
}

var browserFriendlyMp4VideoCodecs = map[string]struct{}{
	"h264":  {},
	"avc":   {},
	"avc1":  {},
	"avc2":  {},
	"avc3":  {},
	"avc4":  {},
	"mpeg4": {},
}

const ffprobeTimeout = 15 * time.Second
const providerProbeSampleBytes int64 = 16 * 1024 * 1024

var debugVideoTraceLogs = envFlag("STRMR_VIDEO_TRACE_LOGS")

func envFlag(name string) bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv(name)))
	return value == "1" || value == "true" || value == "yes" || value == "on"
}

func resolveScopedPlaybackPath(r *http.Request, path string) string {
	path = strings.TrimSpace(path)
	if path != models.SessionScopeResourcePlaceholder {
		return path
	}
	session, ok := auth.GetSession(r)
	if !ok || session.Scope != models.SessionScopeStream {
		return path
	}
	return strings.TrimSpace(session.ScopeResource)
}

func videoTracef(format string, args ...any) {
	if debugVideoTraceLogs {
		log.Printf(format, args...)
	}
}

// VideoHandler handles video streaming requests using the local stream provider.
type VideoHandler struct {
	transmux      bool
	ffmpegPath    string
	ffprobePath   string
	streamer      streaming.Provider
	hlsManager    *HLSManager
	failures      *streamFailureRegistry
	prequeueStore *playback.PrequeueStore
	prewarmSvc    PrewarmService
	libraryAccess *libraryaccess.Service

	// castCaps answers "what can this receiver actually decode" from cache.
	// Never probes on this path: a cast start must not wait on a device.
	castCaps *castcaps.Store

	// External playback URLs commonly redirect through an addon before reaching
	// the debrid CDN. Keep one hardened client alive for connection reuse and
	// remember short-lived final redirects so FFmpeg range requests do not pay
	// the addon/redirect latency repeatedly.
	externalProxyHTTPClient *http.Client
	externalRedirectMu      sync.Mutex
	externalRedirects       map[string]cachedExternalRedirect
	externalProxyRequestSeq uint64
	externalPrefixSpool     externalPrefixSpool

	// Stalker tune-in URLs contain short-lived portal credentials and must never
	// be returned to a player. Native clients receive an opaque relay ticket;
	// the resolved URL and MAG request headers stay here on the backend.
	liveDirectMu      sync.Mutex
	liveDirectTargets map[string]*liveDirectTarget

	// Subtitle extraction for non-HLS streams
	subtitleExtractManager *SubtitleExtractManager

	// Local WebDAV access for ffprobe seeking (usenet paths)
	webdavMu      sync.RWMutex
	webdavBaseURL string
	webdavPrefix  string
	localBaseURL  string

	// User settings for policy checks (e.g., HDR/DV policy)
	userSettingsSvc   UserSettingsProvider
	clientSettingsSvc ClientSettingsProvider
	configManager     ConfigProvider
	liveChannels      LiveChannelProvider

	// Metadata response cache for /video/metadata endpoint
	// Prevents repeated ffprobe calls during playback
	metadataCacheMu sync.RWMutex
	metadataCache   map[string]*cachedMetadataEntry

	// In-flight probe deduplication: prevents parallel ffprobe calls for the same path
	// Key: path, Value: channel that closes when probe completes
	probeInFlight sync.Map

	// Read-ahead range cache — prevents seek storms from hammering the debrid CDN.
	// When ExoPlayer seeks rapidly through DV files with interleaved tracks, it generates
	// hundreds of tiny (2-byte) range requests. The cache fetches a larger chunk on the first
	// miss and serves subsequent nearby requests from memory.
	rangeCache rangeBlockCache

	// Concurrent stream pool — maintains persistent CDN connections that survive
	// client disconnects. Prevents seek storms when players alternate between audio
	// and video track positions in non-interleaved MP4 files.
	streamPool *streamPool

	// Credits detection
	creditsDetector *credits.Detector

	// Preview thumbnail generation/cache for seek scrubbing
	thumbnailManager *ThumbnailManager

	// User/account services for stream limit enforcement
	usersSvc    UsersProvider
	accountsSvc AccountsProvider

	// Hardware encode capabilities for the legacy DLNA MPEG-TS output. The HLS
	// manager owns the cached detection, so these are only used when transmux is
	// disabled globally (no manager exists) and a DLNA renderer forces the path.
	dlnaCapsOnce sync.Once
	dlnaCaps     HWAccelCaps

	// recordingSegments returns a recording's commercial breaks for
	// /video/segments (see SetRecordingSegments).
	recordingSegments recordingSegmentsFunc
}

// LiveChannelProvider resolves the profile-filtered channels that the backend
// has issued to clients. Quality probes must be bound to one of these channels
// instead of accepting an arbitrary authenticated URL.
type LiveChannelProvider interface {
	FetchFilteredChannelsForRequest(r *http.Request) ([]LiveChannel, error)
}

const (
	externalRedirectCacheTTL    = 15 * time.Minute
	externalPrefixSpoolTTL      = 60 * time.Second
	externalPrefixSpoolMaxBytes = 4 * 1024 * 1024
)

type cachedExternalRedirect struct {
	url    string
	expiry time.Time
}

// externalPrefixSpool mirrors the beginning of an external stream while it is
// sent to FFmpeg. Startup demuxing often reopens overlapping ranges near the
// beginning of a Matroska file; those reads can be answered from this bounded
// snapshot instead of paying for another CDN connection.
type externalPrefixSpoolEntry struct {
	data               []byte
	totalSize          int64
	contentType        string
	etag               string
	lastModified       string
	contentDisposition string
	expiry             time.Time
}

type externalPrefixSpool struct {
	mu      sync.Mutex
	entries map[string]*externalPrefixSpoolEntry
}

type externalPrefixSpoolHit struct {
	data               []byte
	start              int64
	end                int64
	totalSize          int64
	contentType        string
	etag               string
	lastModified       string
	contentDisposition string
}

func (s *externalPrefixSpool) append(
	key string,
	offset int64,
	data []byte,
	totalSize int64,
	header http.Header,
) {
	if key == "" || len(data) == 0 || offset < 0 || offset >= externalPrefixSpoolMaxBytes {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]*externalPrefixSpoolEntry)
	}
	now := time.Now()
	entry := s.entries[key]
	if entry == nil || now.After(entry.expiry) {
		if offset != 0 {
			return
		}
		entry = &externalPrefixSpoolEntry{}
		s.entries[key] = entry
	}
	if offset != int64(len(entry.data)) {
		return
	}
	remaining := externalPrefixSpoolMaxBytes - offset
	if int64(len(data)) > remaining {
		data = data[:remaining]
	}
	entry.data = append(entry.data, data...)
	entry.totalSize = totalSize
	entry.contentType = header.Get("Content-Type")
	entry.etag = header.Get("ETag")
	entry.lastModified = header.Get("Last-Modified")
	entry.contentDisposition = header.Get("Content-Disposition")
	entry.expiry = now.Add(externalPrefixSpoolTTL)
}

func (s *externalPrefixSpool) get(key, rangeHeader string) (externalPrefixSpoolHit, bool) {
	start, requestedEnd, hasEnd, ok := parseSingleByteRange(rangeHeader)
	if !ok {
		return externalPrefixSpoolHit{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[key]
	if entry == nil || time.Now().After(entry.expiry) || start >= int64(len(entry.data)) {
		return externalPrefixSpoolHit{}, false
	}
	// A cached prefix is not the end of the resource. Returning it for a
	// larger range makes AVPlayer reject the response as a range mismatch.
	// Open-ended requests require a known EOF; finite requests may be clamped
	// to that EOF, but must otherwise be completely covered by the cache.
	end := requestedEnd
	if !hasEnd {
		if entry.totalSize <= 0 {
			return externalPrefixSpoolHit{}, false
		}
		end = entry.totalSize - 1
	} else if entry.totalSize > 0 && end >= entry.totalSize {
		end = entry.totalSize - 1
	}
	if end < start || end >= int64(len(entry.data)) {
		return externalPrefixSpoolHit{}, false
	}
	data := append([]byte(nil), entry.data[start:end+1]...)
	return externalPrefixSpoolHit{
		data:               data,
		start:              start,
		end:                end,
		totalSize:          entry.totalSize,
		contentType:        entry.contentType,
		etag:               entry.etag,
		lastModified:       entry.lastModified,
		contentDisposition: entry.contentDisposition,
	}, true
}

func parseSingleByteRange(header string) (start, end int64, hasEnd, ok bool) {
	if !strings.HasPrefix(header, "bytes=") || strings.Contains(header, ",") {
		return 0, 0, false, false
	}
	parts := strings.SplitN(strings.TrimPrefix(header, "bytes="), "-", 2)
	if len(parts) != 2 || parts[0] == "" {
		return 0, 0, false, false
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false, false
	}
	if parts[1] == "" {
		return start, 0, false, true
	}
	end, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil || end < start {
		return 0, 0, false, false
	}
	return start, end, true, true
}

func externalResponseTotalSize(contentRange, contentLength string) int64 {
	if slash := strings.LastIndex(contentRange, "/"); slash >= 0 {
		if total, err := strconv.ParseInt(contentRange[slash+1:], 10, 64); err == nil && total > 0 {
			return total
		}
	}
	if total, err := strconv.ParseInt(contentLength, 10, 64); err == nil && total > 0 {
		return total
	}
	return 0
}

// externalProxyMaxReconnects is how many times a single client response may
// reopen its upstream body after a transport failure (idle CDN kill, reset).
const externalProxyMaxReconnects = 8

// isRecoverableExternalProxyReadError reports transport failures that are safe
// to recover from by issuing a fresh ranged GET at the next absolute offset.
// Normal io.EOF (upstream finished cleanly) is not recoverable — it is success.
func isRecoverableExternalProxyReadError(err error) bool {
	if err == nil || errors.Is(err, io.EOF) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unexpected eof"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "broken pipe"),
		strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "i/o timeout"),
		strings.Contains(msg, "use of closed network connection"),
		strings.Contains(msg, "server closed idle connection"),
		strings.Contains(msg, "http2: stream closed"),
		strings.Contains(msg, "stream error"):
		return true
	default:
		return false
	}
}

// externalProxyResumeRangeHeader builds the Range value for a mid-stream
// reconnect after `bytesDelivered` have already been written to the client.
// Returns "" when nothing remains to fetch for a finite client range.
func externalProxyResumeRangeHeader(clientStart, clientEnd int64, hasEnd bool, bytesDelivered int64) string {
	if bytesDelivered < 0 {
		bytesDelivered = 0
	}
	next := clientStart + bytesDelivered
	if hasEnd {
		if next > clientEnd {
			return ""
		}
		return fmt.Sprintf("bytes=%d-%d", next, clientEnd)
	}
	return fmt.Sprintf("bytes=%d-", next)
}

// externalProxySkipToOffset discards body bytes so the next Read starts at
// wantStart when the upstream served an earlier Content-Range start.
func externalProxySkipToOffset(body io.Reader, servedStart, wantStart int64) error {
	if wantStart <= servedStart {
		return nil
	}
	skip := wantStart - servedStart
	_, err := io.CopyN(io.Discard, body, skip)
	return err
}

// UsersProvider interface for resolving profile → account
type UsersProvider interface {
	Get(id string) (models.User, bool)
}

// AccountsProvider interface for looking up account stream limits
type AccountsProvider interface {
	Get(id string) (models.Account, bool)
}

// rangeBlockCache stores recently-fetched byte ranges to serve tiny range requests
// from memory instead of making round trips to the debrid CDN.
const (
	rangeCacheMinFetchSize = 2 * 1024 * 1024 // Fetch at least 2MB from CDN (4K DV needs larger prefetch)
	rangeCacheTTL          = 60 * time.Second
	rangeCacheMaxBlocks    = 16 // Max cached blocks per path
)

type rangeCacheBlock struct {
	offset int64
	data   []byte
	expiry time.Time
}

type rangeBlockCache struct {
	mu     sync.Mutex
	blocks map[string][]rangeCacheBlock // keyed by file path

	// Total instance length per path, learned from upstream Content-Range or a
	// HEAD Content-Length. DLNA renderers refuse to seek (and LG webOS aborts
	// playback outright) when a 206 reports "/*" instead of the real size, so
	// every partial response must be able to name the full file length.
	totalMu sync.RWMutex
	totals  map[string]int64

	// In-flight fetch coalescing: when multiple requests land in the same
	// fetch window, only one CDN request is made; others wait on the channel.
	flightMu sync.Mutex
	inFlight map[string]chan struct{} // key: "path:fetchStart"
}

var (
	youtubeVTTInlineTimestampPattern = regexp.MustCompile(`<\d{1,2}:\d{2}(?::\d{2})?\.\d{3}>`)
	youtubeVTTInlineTagPattern       = regexp.MustCompile(`</?[^>\n]+>`)
	youtubeVTTWhitespacePattern      = regexp.MustCompile(`[ \t]{2,}`)
	youtubeVTTCueTimingPattern       = regexp.MustCompile(`^(\d{1,2}:\d{2}(?::\d{2})?\.\d{3})\s+-->\s+(\d{1,2}:\d{2}(?::\d{2})?\.\d{3})(.*)$`)
)

var cropdetectRegex = regexp.MustCompile(`crop=(\d+):(\d+):(\d+):(\d+)`)
