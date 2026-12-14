package handlers

import (
	"context"
	"os/exec"
	"sync"
	"time"
)

// HLSSession represents an active HLS transcoding session
type HLSSession struct {
	ID           string
	Path         string
	OriginalPath string
	// RequestedSource is the source the client asked for when provider
	// resolution (Stalker portals, Stremio streams) rewrote Path and
	// OriginalPath. Share-link access is checked against it; empty means
	// OriginalPath is the requested source.
	RequestedSource     string
	OutputDir           string
	CreatedAt           time.Time
	LastAccess          time.Time
	FFmpegCmd           *exec.Cmd
	liveDamage          *liveUpstreamDamage // live sessions only; FFmpeg-reported upstream losses
	liveLayout          liveLayoutRestarts  // live sessions only; restarts for a changed input stream layout
	webVideoCopy        bool                // web live sessions: copy the video (hls_live_web_copy.go)
	webVideoCopyDecided bool                // decided on the first run and kept across restarts
	webEncodePending    bool                // switched to the encode; the next encoding run sets liveEncodedFrom
	liveEncodedFrom     int                 // the first media sequence encoded after a switch; earlier ones leave
	liveRunCopiedWeb    bool                // the latest FFmpeg run copies a web session's video
	liveSupervisorDone  bool                // the live supervisor has ended: nothing rebuilds the session
	Cancel              context.CancelFunc
	mu                  sync.RWMutex
	Completed           bool
	Stopped             bool // Explicit cleanup was requested; no recovery restart is allowed.
	HasDV               bool
	DVProfile           string
	DVDisabled          bool    // Set to true if DV metadata parsing fails and we fallback to non-DV
	HasHDR              bool    // HDR10 content (needs fMP4 segments for iOS compatibility)
	HDRMetadataDisabled bool    // Set to true if hevc_metadata filter fails (malformed SEI data)
	Duration            float64 // Total duration in seconds from ffprobe
	StartOffset         float64 // Requested start offset in seconds for session warm starts (never changes, for frontend)
	TranscodingOffset   float64 // Current transcoding position (updated on recovery restarts)
	ActualStartOffset   float64 // Actual start time from fMP4 tfdt box (keyframe-aligned, for subtitle sync)

	// Profile tracking
	ProfileID      string
	ProfileName    string
	ClientIP       string
	ClientID       string
	ViaShareLink   bool // session authenticated by a one-time share link
	MediaMetadata  StreamMediaMetadata
	SharePosition  float64
	ShareDuration  float64
	SharePercent   float64
	ShareUpdatedAt time.Time
	SharePaused    bool
	ShareBuffering bool

	// Live player state reported by HLS keepalives. This is the authoritative
	// source shared by Active Streams and playback notifications.
	PlaybackPosition  float64
	PlaybackUpdatedAt time.Time
	PlaybackPaused    bool
	PlaybackBuffering bool
	PlaybackEnded     bool
	// lastKeepAlive is when the player's last keepalive arrived (liveIdleTimeout).
	lastKeepAlive time.Time

	// Track selection (-1 means use default)
	AudioTrackIndex    int // Selected audio stream index (ffprobe index), -1 = all/default
	SubtitleTrackIndex int // Selected subtitle track index, -1 = none

	// UsesSubtitleRendition is set when the transcode writes the selected subtitle as a
	// same-pass WebVTT sidecar in the same timeline as the web player video output.
	UsesSubtitleRendition bool

	// Performance tracking
	StreamStartTime    time.Time
	FirstSegmentTime   time.Time
	FirstSegmentSentAt time.Time // t4: first playback segment response began streaming
	BytesStreamed      int64
	SegmentsCreated    int
	FFmpegCPUStart     float64

	// Latency correlation back to the prequeue request that spawned this session.
	PrequeueID      string // prequeueId ("" when the session is ad-hoc / live)
	ServiceType     string // "usenet" | "debrid" when known
	ServiceProvider string // indexer / debrid provider when known
	// Rolling throughput sample state (bits/sec), updated atomically.
	throughputLastBytes  int64
	throughputLastNanos  int64
	throughputBps        int64
	FFmpegPID            int
	LastSegmentRequest   time.Time
	SegmentRequestCount  int
	IdleTimeoutTriggered bool

	// Segment tracking for cleanup and rate limiting
	MinSegmentRequested     int  // Minimum segment number that has been requested (-1 = none yet)
	MaxSegmentRequested     int  // Maximum segment number that has been requested (-1 = none yet)
	MinSegmentAvailable     int  // Minimum segment number still available on disk (for playlist filtering)
	LastPlaybackSegment     int  // Player's actual playback position from keepalive time reports (-1 = unknown)
	LastSegmentServed       int  // Last segment number successfully served to client (-1 = none yet)
	EarliestBufferedSegment int  // Earliest segment still in player's buffer from keepalive (-1 = unknown)
	Paused                  bool // True if FFmpeg is paused (SIGSTOP) waiting for player to catch up
	FinalSegmentCount       int  // Highest segment number created when transcoding completed (-1 = still running or unknown)
	// SegmentExt is the extension the transcode plan actually chose (".ts" or ".m4s"), recorded
	// so nothing has to reconstruct it from flags. Empty until the plan runs.
	SegmentExt string
	// ClientCaps is what the client plays inside HLS (Jellyfin bridge);
	// CopyPlan how a stable copy session copies its video for it.
	ClientCaps *HLSClientCaps
	CopyPlan   stableCopyPlan
	// NoVideoEncode: video transcoding is disabled server-wide (Transmux setting), so every run
	// copies the video, whatever the target would otherwise encode. NoAudioEncode does the same
	// for the audio.
	NoVideoEncode bool
	NoAudioEncode bool
	// copyInit is the fMP4 init segment of a stable copy session (see
	// serveStableCopyFMP4).
	copyInit         []byte
	copyInitMismatch bool
	// outputPlan is what the current FFmpeg run copies or encodes (nil until planned).
	outputPlan *HLSOutputPlan
	// runStartedAt is when the current FFmpeg run started (encode speed).
	runStartedAt time.Time

	// SubtitleTimestampBaseSeconds is where this session's MPEG-TS timeline starts, which is not
	// where its sidecar WebVTT starts. FFmpeg's TS muxer preloads by 1.4s unless told otherwise,
	// while an extracted VTT is always 0-based, so a player that maps WebVTT 0 onto TS 0 shows
	// every cue 1.4s early. The web path avoids it by pinning the video to a zero origin
	// (`-muxpreload 0`); a cast cannot, because a stable receiver timeline needs
	// `-output_ts_offset`. Recorded here so the subtitle response can state the offset
	// explicitly, rather than have anything reconstruct it from ffmpeg flags.
	SubtitleTimestampBaseSeconds float64

	// Input error recovery (for usenet disconnections)
	InputErrorDetected bool // Set to true when FFmpeg input stream fails (usenet disconnect)
	RecoveryAttempts   int  // Number of times we've attempted to recover this session
	forceAAC           bool // Cached forceAAC setting for recovery restarts
	SeekInProgress     bool // Set to true during user-initiated seek to prevent recovery logic
	SeekGeneration     int  // Increments on each seek so regenerated segment URLs are cache-distinct
	SegmentStartNumber int  // Logical HLS sequence number used by the current FFmpeg run

	// Fatal error tracking (unplayable streams)
	FatalError string // Set when stream is determined to be unplayable (persistent bitstream errors)

	// Source health (hls_source_health.go): failures found reading the
	// source, and how long the current source read has been waiting.
	sourceHealth hlsSourceHealth
	sourceRead   sourceReadWatch

	// Cached probe data from unified probe (avoids multiple ffprobe calls)
	ProbeData *UnifiedProbeResult

	// Per-track extraction tracking (prevents duplicate extractions without blocking session)
	subtitleExtractionMu      sync.Mutex                 // Protects subtitle extraction maps
	subtitleExtracting        map[int]bool               // Tracks which subtitle tracks are currently being extracted
	subtitleExtractCancelFunc map[int]context.CancelFunc // Cancels subtitle extractions when seeking
	subtitleExtractIDs        map[int]int64              // Identifies active extraction jobs for cleanup
	subtitleExtractSeq        int64
	subtitleExtractOffsets    map[int]float64 // Actual -ss offset used for each extracted VTT
	FatalErrorTime            time.Time
	BitstreamErrors           int // Count of bitstream filter errors (to detect persistent issues)

	// Live TV session fields
	IsLive                          bool               // True for live TV streams (no duration, no seeking)
	LiveProvider                    string             // Live TV provider identifier
	LiveBucket                      string             // Shared stream bucket identifier for limit accounting
	LiveTuning                      LiveTuningSettings // FFmpeg tuning settings for live sessions
	LiveUpstreamKey                 string             // Provider connection shared with same-channel sessions ("" = private)
	livePlaylistWindow              []livePlaylistEntry
	liveBacklog                     *liveBacklog // timeshift backlog from the source's window (hls_live_backlog.go)
	livePlaylistTargetDuration      int
	liveDiscontinuitySequence       int
	livePlaylistIndependentSegments bool

	// Closed caption support (live TV EIA-608)
	LiveCCExtractionEnabled bool         // Resolved playback.liveClosedCaptionExtraction setting
	HasClosedCaptions       bool         // True if EIA-608 CC detected in stream
	CCDetectionDone         bool         // True once CC detection has completed (regardless of result)
	ccExtractor             *ccExtractor // Running extractor for this session (nil until first captions request)

	// Prequeue tracking
	PrequeueType   string // "", "details" (details page), or "next_episode" (auto-play next)
	CastMode       bool   // True when the session is being prepared for Chromecast-style HLS playback
	DirectCastMode bool   // True when Cast should prefer direct/remux output over legacy compatibility transcode
	PlaybackTarget string // Optional client target hint, e.g. "web"

	// Stable copy timeline (see hls_keyframes.go): a full-length playlist cut
	// at the source's own keyframes, so browsers can seek anywhere while the
	// video is copied instead of re-encoded. CopySegmentStarts holds each
	// segment's media start time; copyCompleted remembers closed segments.
	// A running recording grows its timeline (hls_growing_copy.go):
	// CopySegmentStarts is then replaced (never changed in place) under
	// copyMu, copyIndex follows the file and copyRunSegments is the length
	// of the cut list the current FFmpeg run was given.
	StableCopy        bool
	CopySegmentStarts []float64
	copyCompleted     map[int]bool
	copyMu            sync.RWMutex
	copyIndex         *growingCopyIndex
	copyRunSegments   int
	// restartMu serialises deciding on and performing an FFmpeg restart:
	// two requests for a growing timeline's open segment must not both
	// restart (the second run would replace the first's cancel func and
	// leave the first running).
	restartMu sync.Mutex

	// Compatibility Cast output ladder. Sessions start at 1080p; sustained slow
	// segment delivery to the receiver drops the transcode to 720p for the rest
	// of the session (castSlowServes counts the consecutive slow serves that
	// trigger it).
	CastMaxHeight  int
	castSlowServes int

	// The IP address of the Cast receiver, used to consult cached capabilities
	// when deciding whether to copy/remux or fall back to safe transcode limits.
	CastReceiverHost string

	// Cast capability observation. castVariants is the fingerprint of what this
	// session actually asks the receiver to decode, derived once the ffmpeg arg
	// plan is final. The rest is the receiver's own fetch timeline, which the
	// grader reads to turn assumptions into verdicts. castVariantsGraded caps
	// the whole session at one recorded verdict and frees the fetch set.
	castVariants        castVariantFingerprint
	castPlaylistFetched bool
	castFirstFetch      time.Time
	castLastFetch       time.Time
	castLastKeepalive   time.Time
	castFetchedSegments map[int]struct{}
	castVariantsGraded  bool

	// TonemappedToSDR is set when an HDR/DV source was tone mapped down to SDR
	// H.264 during transcode. The HLS playlist must then advertise SDR rather
	// than PQ video range.
	TonemappedToSDR           bool
	VideoEncoder              string
	ToneMapper                string
	HardwareEncode            bool
	HardwareFallbackAttempted bool
	forceSoftwareEncode       bool

	// Watch-while-recording (see hls_growing.go). GrowingSource is set when the
	// session was created on a source still being written (a running
	// recording) and never cleared: every segment stays on disk so the whole
	// recording remains seekable. SourceGrowing is true while the current
	// FFmpeg run follows the file; the playlist then stays EVENT with no
	// ENDLIST.
	GrowingSource bool
	SourceGrowing bool

	// YouTube HLS sessions are assembled from separate direct video/audio URLs.
	YouTubeVideoURL string
	YouTubeAudioURL string
	YouTubeProxyURL string
}

// LiveTuningSettings contains FFmpeg tuning parameters for live TV sessions.
type LiveTuningSettings struct {
	// AllowVideoEncode and AllowAudioEncode: the Jellyfin bridge's own switches allow the encodes
	// the server-wide "Disable … Transcoding" settings refuse (transcodepolicy).
	AllowVideoEncode   bool
	AllowAudioEncode   bool
	ProbeSizeMB        int
	AnalyzeDurationSec int
	LowLatency         bool
	RequestHeaders     map[string]string
	// ForceHLSInput applies HLS-demuxer options when a provider identifies an
	// extensionless URL as HLS. URL-only detection cannot recognize every signed
	// Stremio sports playlist.
	ForceHLSInput bool
	// HDHomeRunInput is set only after catalog authorization. The tuner stream
	// is fetched in Go with redirects denied and decoded as MPEG-TS from stdin.
	HDHomeRunInput bool
	// EncodeMPEG2Video, on a tuner session the client asked to be HLS, encodes
	// MPEG-2 video to H.264 instead of copying it (hls_live_mpeg2.go).
	EncodeMPEG2Video bool
	// ProxyURL, when set, routes the upstream live fetch through this proxy.
	// SOCKS5 proxies (which ffmpeg cannot use natively) are honored by fetching
	// the stream with the Go HTTP client and piping it into ffmpeg's stdin.
	ProxyURL string
	// ShareAlias is the channel as the client asked for it (liveShareAlias); not part of the
	// connection key. A Stalker link or Stremio resource resolves to a fresh URL per tune, so a
	// second session on the channel finds the first one's provider connection through it.
	ShareAlias string
	// TimeshiftWindow, when set, keeps that much of the channel listed and on disk so the
	// player can pause and seek back (hls_live_timeshift.go). Zero for an ordinary live session.
	TimeshiftWindow time.Duration
	// WebVideoCopy, asked for by the web player (videoCopy=1), lets a web session copy
	// browser-safe H.264 (hls_live_web_copy.go); the player falls back to the encode itself when
	// its browser cannot decode the copy. Other web callers (the Jellyfin bridge) keep the encode.
	WebVideoCopy bool
	// NoTimeshiftBacklog (timeshiftBacklog=0) keeps a timeshift session's window to what it plays
	// from the tune-in on: no backlog from the source's DVR window (hls_live_backlog.go). For
	// players whose timeline takes media time 0 as the moment playback started (jellyfin-web
	// places its live seek bar by wall-clock time from there).
	NoTimeshiftBacklog bool
}

// LiveProviderUsageEntry summarizes active usage for a single live provider.
type LiveProviderUsageEntry struct {
	Provider  string `json:"provider"`
	Current   int    `json:"current"`
	Max       int    `json:"max"`
	Available int    `json:"available"`
	AtLimit   bool   `json:"atLimit"`
}

// LiveUsageSummary summarizes current live stream usage and limits.
type LiveUsageSummary struct {
	Provider         string                   `json:"provider"`
	CurrentStreams   int                      `json:"currentStreams"`
	MaxStreams       int                      `json:"maxStreams"`
	AvailableStreams int                      `json:"availableStreams"`
	AtLimit          bool                     `json:"atLimit"`
	Providers        []LiveProviderUsageEntry `json:"providers"`
}

const (
	// How long to wait with no segment requests before killing FFmpeg
	// Set to 60s to be more forgiving during pause/screensaver scenarios
	// Frontend sends keepalives every 10s, so this allows for missed keepalives
	hlsIdleTimeout = 60 * time.Second

	// liveIdleTimeoutPaused replaces hlsIdleTimeout for a paused timeshift session: a browser
	// throttles a hidden tab's timers to about one a minute, so its keepalives and playlist reloads
	// can be more than hlsIdleTimeout apart while the viewer means to come back. The window's
	// pruning bounds what the session keeps on disk meanwhile.
	liveIdleTimeoutPaused = 5 * time.Minute
	// liveKeepAliveFresh: the paused timeout applies only while keepalives keep arriving this
	// often; a tab closed while paused stops sending them and gets hlsIdleTimeout.
	liveKeepAliveFresh = 2 * time.Minute

	// How long to wait before checking if FFmpeg is stuck (not generating segments)
	// If FFmpeg IS generating segments, we let it run - throttle limits buffering
	// and the 30-minute cleanup handles abandoned sessions
	hlsStartupTimeout = 30 * time.Second

	// YouTube trailer startup should wait for actual media readiness, not a fixed
	// wall-clock window. The timeout keeps expired CDN URLs from blocking fallback.
	youtubeStartupReadyTimeout      = 12 * time.Second
	youtubeStartupReadyPollInterval = 25 * time.Millisecond

	// Timeout for details page prequeue - user opened details but might not play
	// Kill after 2 minutes if they don't start watching
	hlsDetailsPrequeueTimeout = 2 * time.Minute

	// Matroska-specific tuning for pipe-based seeks
	matroskaHeaderPrefixBytes int64 = 2 * 1024 * 1024 // copy 2MB of header metadata
	// mpegtsDefaultPreloadSeconds is where FFmpeg's MPEG-TS muxer starts its clock when nothing
	// overrides it: 1.4s, i.e. a first PTS of 126000 at 90kHz. Verified against a produced
	// segment (`audio start_pts=126000`), not assumed.
	mpegtsDefaultPreloadSeconds       = 1.4
	matroskaSeekBackoffBytes    int64 = 8 * 1024 * 1024 // request a little earlier to land on cluster boundary
	matroskaMaxClusterScan      int64 = 32 * 1024 * 1024

	// Maximum number of input error recovery attempts before giving up
	// This prevents infinite restart loops for persistently broken streams
	hlsMaxRecoveryAttempts = 3

	// HLS segment duration in seconds (must match -hls_time value)
	hlsSegmentDuration = 2.0

	// Keep enough already-served VOD segments for receivers that re-read startup
	// fragments after fetching the master playlist. Default Media Receiver can
	// request segment0 twice during cast startup; deleting it after segment5 turns
	// a healthy stream into "media failed to load".
	hlsSegmentCleanupRetainBehind = 30

	// Requests close to the current Cast transcode head can wait for sequential
	// generation. Larger jumps restart FFmpeg at the requested logical segment.
	castOnDemandLeadSegments = 3
)

type castSegmentRestart struct {
	SegmentStartNumber    int
	TranscodingOffset     float64
	OutputTimestampOffset float64
}
