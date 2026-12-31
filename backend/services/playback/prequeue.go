package playback

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

// PrequeueStatus represents the current state of a prequeue request
type PrequeueStatus string

const (
	PrequeueStatusQueued    PrequeueStatus = "queued"
	PrequeueStatusSearching PrequeueStatus = "searching"
	PrequeueStatusResolving PrequeueStatus = "resolving"
	PrequeueStatusProbing   PrequeueStatus = "probing"
	PrequeueStatusReady     PrequeueStatus = "ready"
	PrequeueStatusFailed    PrequeueStatus = "failed"
	PrequeueStatusExpired   PrequeueStatus = "expired"
)

const readyStreamValidationTTL = 5 * time.Minute

// readyStreamPlaybackRevalidateAfter is how long a successful probe of a
// prepared (non-URL) source covers reuse for playback. Clients reuse entries
// through POST /prequeue both when a details page opens and when Play is
// pressed, so a short window avoids probing twice for one open-then-play
// while still catching a registration that disappeared minutes ago.
const readyStreamPlaybackRevalidateAfter = 30 * time.Second

const persistedPrequeueOperationTimeout = 30 * time.Second

const ManualPrequeueReason = "manual"

var manualPrequeueExpiry = time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC)

// WarmRef is a lightweight reference to a pre-warmed prequeue entry
type WarmRef struct {
	PrequeueID string
}

// PrequeueWorkerFunc is the function signature for the prequeue worker callable by the prewarm service
type PrequeueWorkerFunc func(ctx context.Context, titleID, titleName, imdbID, mediaType string, year int, userID string, targetEpisode *models.EpisodeReference) (string, error)

// ScopedPrequeueWorkerFunc is used by scheduled prewarm when a profile/client
// requires a distinct effective settings scope.
type ScopedPrequeueWorkerFunc func(ctx context.Context, titleID, titleName, imdbID, mediaType string, year int, userID, clientID, settingsScopeKey string, targetEpisode *models.EpisodeReference) (string, error)

// PrequeueRequest represents an incoming prequeue request
type PrequeueRequest struct {
	Numbering *models.EpisodeNumbering `json:"numbering,omitempty"`
	TitleID   string                   `json:"titleId"`
	TitleName string                   `json:"titleName"` // The actual title name for search queries
	MediaType string                   `json:"mediaType"` // "movie" or "series"
	UserID    string                   `json:"userId"`
	ClientID  string                   `json:"clientId,omitempty"` // Client device ID for per-client filtering
	ImdbID    string                   `json:"imdbId,omitempty"`
	TmdbID    string                   `json:"tmdbId,omitempty"` // External IDs used to canonicalize TitleID for prequeue reuse
	TvdbID    string                   `json:"tvdbId,omitempty"`
	Year      int                      `json:"year,omitempty"`
	// For series: episode info (determined by backend based on watch history)
	SeasonNumber          int     `json:"seasonNumber,omitempty"`
	EpisodeNumber         int     `json:"episodeNumber,omitempty"`
	AbsoluteEpisodeNumber int     `json:"absoluteEpisodeNumber,omitempty"` // Release absolute number; excludes season-zero specials.
	StartOffset           float64 `json:"startOffset,omitempty"`           // Resume position in seconds for subtitle extraction
	// Prequeue reason: "details", "next_episode", or "manual" (kept until explicitly removed)
	// Defaults to "details" if not specified
	Reason  string `json:"reason,omitempty"`
	SkipHLS bool   `json:"skipHLS,omitempty"` // Native clients set this to skip HLS session creation
	// CopyVideoCodecs are the video codecs the client plays without
	// transcoding (the browser web player: h264, hevc, av1). With video
	// transcoding disabled, candidates with other video are skipped; with
	// Avoid Video Transcoding, they play only when no other candidate does.
	CopyVideoCodecs []string `json:"copyVideoCodecs,omitempty"`
	// CopyVideoHDR: the client shows HDR10 (with CopyVideoCodecs).
	CopyVideoHDR bool `json:"copyVideoHdr,omitempty"`
	// QualityPreset ranks this prequeue's search with a quality preset (an ID
	// or "simple") instead of the profile's, when the server allows it.
	QualityPreset string `json:"qualityPreset,omitempty"`
	// NoLibraryCopy streams even when a local library has the title (the
	// user chose "Stream instead"); nothing is remembered.
	NoLibraryCopy bool `json:"noLibraryCopy,omitempty"`
}

// PrequeueResponse is returned when a prequeue request is initiated
type PrequeueResponse struct {
	PrequeueID    string                   `json:"prequeueId"`
	TargetEpisode *models.EpisodeReference `json:"targetEpisode,omitempty"`
	Status        PrequeueStatus           `json:"status"`
}

// AudioTrackInfo represents an audio track with metadata
type AudioTrackInfo struct {
	Index    int    `json:"index"`             // Track index (ffprobe stream index)
	Language string `json:"language"`          // Language code (e.g., "eng", "spa")
	Codec    string `json:"codec"`             // Codec name (e.g., "aac", "ac3", "truehd")
	Profile  string `json:"profile,omitempty"` // FFmpeg/ffprobe codec profile (for example E-AC-3+Atmos)
	Title    string `json:"title"`             // Track title/name
}

// SubtitleTrackInfo represents a subtitle track with metadata
type SubtitleTrackInfo struct {
	Index         int    `json:"index"`         // Track index (0-based, for selection in UI)
	AbsoluteIndex int    `json:"absoluteIndex"` // Absolute ffprobe stream index (for ffmpeg -map)
	Language      string `json:"language"`      // Language code (e.g., "eng", "spa")
	Title         string `json:"title"`         // Track title/name
	Codec         string `json:"codec"`         // Codec name
	Forced        bool   `json:"forced"`        // Whether this is a forced subtitle track
	IsBitmap      bool   `json:"isBitmap"`      // Whether this is a bitmap subtitle (PGS, VOBSUB)
}

// PrequeueStatusResponse is the full status of a prequeue entry
type PrequeueStatusResponse struct {
	PrequeueID         string                   `json:"prequeueId"`
	Status             PrequeueStatus           `json:"status"`
	UserID             string                   `json:"userId,omitempty"` // The user who created this prequeue
	TargetEpisode      *models.EpisodeReference `json:"targetEpisode,omitempty"`
	ProgressStage      string                   `json:"progressStage,omitempty"`
	ProgressDetail     string                   `json:"progressDetail,omitempty"`
	ProgressCurrent    int                      `json:"progressCurrent,omitempty"`
	ProgressCurrentMin int                      `json:"progressCurrentMin,omitempty"` // Lowest candidate (1-based) in flight during concurrent resolution
	ProgressCurrentMax int                      `json:"progressCurrentMax,omitempty"` // Highest candidate (1-based) in flight during concurrent resolution
	ProgressTotal      int                      `json:"progressTotal,omitempty"`

	// When ready:
	StreamPath     string `json:"streamPath,omitempty"`
	LibraryCopy    bool   `json:"libraryCopy,omitempty"` // the title's copy in a local library (a file, or the release of an NZB file)
	DisplayName    string `json:"displayName,omitempty"` // For display instead of extracting from path
	ServiceType    string `json:"serviceType,omitempty"`
	DebridProvider string `json:"debridProvider,omitempty"`
	FileSize       int64  `json:"fileSize,omitempty"`
	HealthStatus   string `json:"healthStatus,omitempty"`

	// HDR detection results
	HasDolbyVision           bool                             `json:"hasDolbyVision,omitempty"`
	HasHDR10                 bool                             `json:"hasHdr10,omitempty"`
	DolbyVisionProfile       string                           `json:"dolbyVisionProfile,omitempty"`
	DolbyVisionConfiguration *models.DolbyVisionConfiguration `json:"dolbyVisionConfiguration,omitempty"`

	// Audio transcoding detection (TrueHD, DTS, etc.)
	NeedsAudioTranscode bool `json:"needsAudioTranscode,omitempty"`

	// For HLS (HDR content or audio transcoding):
	HLSSessionID   string  `json:"hlsSessionId,omitempty"`
	HLSPlaylistURL string  `json:"hlsPlaylistUrl,omitempty"`
	Duration       float64 `json:"duration,omitempty"`  // Total duration in seconds (from HLS session probe)
	FrameRate      string  `json:"frameRate,omitempty"` // Primary video avg_frame_rate from ffprobe

	// Selected tracks (based on user preferences). These are container
	// (ffprobe) stream numbers, NOT positions in AudioTracks/SubtitleTracks or
	// in a player's track list; they match AudioTrackInfo.Index /
	// SubtitleTrackInfo.Index and the HLS audioTrack/subtitleTrack params.
	// Kept for older clients; prefer TrackSelection.
	SelectedAudioTrack    int `json:"selectedAudioTrack"`    // container stream index, -1 = player default
	SelectedSubtitleTrack int `json:"selectedSubtitleTrack"` // container stream index, -1 = none

	// TrackSelection describes the chosen audio/subtitle renditions explicitly
	// (stream index, type position, language + same-language position, codec,
	// title, forced) so clients can map them onto their player's track list.
	TrackSelection *models.TrackSelection `json:"trackSelection,omitempty"`

	// Available tracks (for display in UI)
	AudioTracks    []AudioTrackInfo    `json:"audioTracks,omitempty"`
	SubtitleTracks []SubtitleTrackInfo `json:"subtitleTracks,omitempty"`

	// Pre-extracted subtitle sessions (for direct streaming/VLC path)
	SubtitleSessions map[int]*models.SubtitleSessionInfo `json:"subtitleSessions,omitempty"`

	// AIOStreams passthrough format
	PassthroughName        string `json:"passthroughName,omitempty"`        // Raw display name from AIOStreams
	PassthroughDescription string `json:"passthroughDescription,omitempty"` // Raw description from AIOStreams

	// Parsed metadata attributes from the selected result (for badge display)
	ResultAttributes    map[string]string  `json:"resultAttributes,omitempty"`
	SelectedResult      *models.NZBResult  `json:"selectedResult,omitempty"`
	SelectedResultIndex int                `json:"selectedResultIndex,omitempty"`
	MigrationCandidates []models.NZBResult `json:"migrationCandidates,omitempty"`

	// On failure:
	Error string `json:"error,omitempty"`
}

// PrequeueEntry is the internal state of a prequeue item
type PrequeueEntry struct {
	ID               string                   `json:"id"`
	TitleID          string                   `json:"titleId"`
	TitleName        string                   `json:"titleName"`
	Year             int                      `json:"year,omitempty"`
	UserID           string                   `json:"userId"`
	SettingsScopeKey string                   `json:"settingsScopeKey,omitempty"`
	MediaType        string                   `json:"mediaType"`
	TargetEpisode    *models.EpisodeReference `json:"targetEpisode,omitempty"`
	Reason           string                   `json:"reason"`
	Persistent       bool                     `json:"persistent,omitempty"`

	Status             PrequeueStatus `json:"status"`
	ProgressStage      string         `json:"progressStage,omitempty"`
	ProgressDetail     string         `json:"progressDetail,omitempty"`
	ProgressCurrent    int            `json:"progressCurrent,omitempty"`
	ProgressCurrentMin int            `json:"progressCurrentMin,omitempty"` // Lowest candidate (1-based) in flight during concurrent resolution
	ProgressCurrentMax int            `json:"progressCurrentMax,omitempty"` // Highest candidate (1-based) in flight during concurrent resolution
	ProgressTotal      int            `json:"progressTotal,omitempty"`
	StreamPath         string         `json:"streamPath,omitempty"`
	LibraryItem        string         `json:"libraryItem,omitempty"` // the local library's copy this entry was made for (LibraryCopy.Version)
	LibraryCopy        bool           `json:"libraryCopy,omitempty"` // it plays that copy, not a stream searched in its place
	MagnetLink         string         `json:"magnetLink,omitempty"`  // Original magnet link for re-adding expired torrents
	ServiceType        string         `json:"serviceType,omitempty"`
	DebridProvider     string         `json:"debridProvider,omitempty"`
	FileSize           int64          `json:"fileSize,omitempty"`
	HealthStatus       string         `json:"healthStatus,omitempty"`

	// HDR detection
	HasDolbyVision           bool                             `json:"hasDolbyVision,omitempty"`
	HasHDR10                 bool                             `json:"hasHdr10,omitempty"`
	DolbyVisionProfile       string                           `json:"dolbyVisionProfile,omitempty"`
	DolbyVisionConfiguration *models.DolbyVisionConfiguration `json:"dolbyVisionConfiguration,omitempty"`
	// Video of the stream picked (Avoid Video Transcoding reuses a stream
	// only for a client that plays it as it is).
	VideoCodec   string `json:"videoCodec,omitempty"`
	VideoPixFmt  string `json:"videoPixFmt,omitempty"`
	VideoProfile string `json:"videoProfile,omitempty"`
	HasHLG       bool   `json:"hasHlg,omitempty"`

	// Audio transcoding detection (TrueHD, DTS, etc.)
	NeedsAudioTranscode bool `json:"needsAudioTranscode,omitempty"`

	// HLS session (for HDR or audio transcoding)
	HLSSessionID   string  `json:"hlsSessionId,omitempty"`
	HLSPlaylistURL string  `json:"hlsPlaylistUrl,omitempty"`
	Duration       float64 `json:"duration,omitempty"`
	FrameRate      string  `json:"frameRate,omitempty"`

	// Selected tracks (based on user preferences); container stream indexes.
	SelectedAudioTrack    int                    `json:"selectedAudioTrack"`
	SelectedSubtitleTrack int                    `json:"selectedSubtitleTrack"`
	TrackSelection        *models.TrackSelection `json:"trackSelection,omitempty"`

	// Pre-extracted subtitle sessions (for direct streaming/VLC path)
	SubtitleSessions map[int]*models.SubtitleSessionInfo `json:"-"`

	// Track info for display in UI
	AudioTracks    []AudioTrackInfo    `json:"audioTracks,omitempty"`
	SubtitleTracks []SubtitleTrackInfo `json:"subtitleTracks,omitempty"`

	// AIOStreams passthrough format
	PassthroughName        string `json:"passthroughName,omitempty"`
	PassthroughDescription string `json:"passthroughDescription,omitempty"`

	// Parsed metadata attributes from selected result
	ResultAttributes    map[string]string  `json:"resultAttributes,omitempty"`
	SelectedResult      *models.NZBResult  `json:"selectedResult,omitempty"`
	SelectedResultIndex int                `json:"selectedResultIndex,omitempty"`
	MigrationCandidates []models.NZBResult `json:"migrationCandidates,omitempty"`
	MigrationAdopted    bool               `json:"migrationAdopted,omitempty"`

	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`

	// For cancellation
	cancelFunc context.CancelFunc `json:"-"`
}

// StreamPathValidator checks whether a ready prequeue stream path is still usable.
type StreamPathValidator func(ctx context.Context, streamPath string) error

type readyValidationSnapshot struct {
	ID                string
	TitleID           string
	UserID            string
	Status            PrequeueStatus
	StreamPath        string
	RecentlyValidated bool
}

// copyPrequeueEntryForRead captures one coherent entry version while the store
// lock is held. Store updates replace fields under the write lock, so callers
// must not retain the live pointer after releasing the lock.
func copyPrequeueEntryForRead(entry *PrequeueEntry) *PrequeueEntry {
	if entry == nil {
		return nil
	}

	copy := *entry
	if entry.TargetEpisode != nil {
		targetEpisode := *entry.TargetEpisode
		if entry.TargetEpisode.Image != nil {
			image := *entry.TargetEpisode.Image
			targetEpisode.Image = &image
		}
		copy.TargetEpisode = &targetEpisode
	}
	if entry.DolbyVisionConfiguration != nil {
		configuration := *entry.DolbyVisionConfiguration
		copy.DolbyVisionConfiguration = &configuration
	}
	copy.AudioTracks = append([]AudioTrackInfo(nil), entry.AudioTracks...)
	copy.SubtitleTracks = append([]SubtitleTrackInfo(nil), entry.SubtitleTracks...)
	if entry.SubtitleSessions != nil {
		copy.SubtitleSessions = make(map[int]*models.SubtitleSessionInfo, len(entry.SubtitleSessions))
		for trackIndex, session := range entry.SubtitleSessions {
			if session == nil {
				copy.SubtitleSessions[trackIndex] = nil
				continue
			}
			sessionCopy := *session
			copy.SubtitleSessions[trackIndex] = &sessionCopy
		}
	}
	if entry.ResultAttributes != nil {
		copy.ResultAttributes = make(map[string]string, len(entry.ResultAttributes))
		for key, value := range entry.ResultAttributes {
			copy.ResultAttributes[key] = value
		}
	}
	if entry.SelectedResult != nil {
		selectedResult := copyNZBResult(*entry.SelectedResult)
		copy.SelectedResult = &selectedResult
	}
	if entry.MigrationCandidates != nil {
		copy.MigrationCandidates = make([]models.NZBResult, len(entry.MigrationCandidates))
		for index, candidate := range entry.MigrationCandidates {
			copy.MigrationCandidates[index] = copyNZBResult(candidate)
		}
	}
	return &copy
}

func copyNZBResult(result models.NZBResult) models.NZBResult {
	result.Categories = append([]string(nil), result.Categories...)
	if result.Attributes != nil {
		attributes := make(map[string]string, len(result.Attributes))
		for key, value := range result.Attributes {
			attributes[key] = value
		}
		result.Attributes = attributes
	}
	return result
}

// PrequeueStore manages prequeue entries with TTL
type PrequeueStore struct {
	mu      sync.RWMutex
	entries map[string]*PrequeueEntry
	// Secondary index: titleId+userId+settingsScopeKey -> prequeueId (to find/replace existing prequeue)
	byTitleUser map[string]string
	defaultTTL  time.Duration
	storagePath string // If set, ready entries are persisted to this file
	repo        datastore.PrequeueRepository

	streamPathValidator StreamPathValidator
	streamPathValidated map[string]time.Time

	// generation counts DeleteAll and DeleteByUser calls. Everything that
	// changes how releases rank (globally or for one profile) clears the
	// store, so callers that keep resolved streams of their own (the
	// Jellyfin bridge) compare it to notice.
	generation atomic.Uint64
}

// DeletedPrequeueEntry describes an entry removed from the prequeue store.
type DeletedPrequeueEntry struct {
	ID         string
	TitleID    string
	TitleName  string
	UserID     string
	StreamPath string
}

// useDB returns true when the store is backed by PostgreSQL.
func (s *PrequeueStore) useDB() bool { return s.repo != nil }

// SetDataStore sets the PostgreSQL datastore for persistence.
// When set, entries are persisted to the database instead of disk.
func (s *PrequeueStore) SetDataStore(store *datastore.DataStore) {
	if store == nil {
		s.repo = nil
		return
	}
	s.repo = store.Prequeue()
}

// SetStreamPathValidator enables lazy validation for restored ready entries.
func (s *PrequeueStore) SetStreamPathValidator(validator StreamPathValidator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streamPathValidator = validator
}

// NewPrequeueStore creates a new prequeue store with the specified default TTL
func NewPrequeueStore(ttl time.Duration) *PrequeueStore {
	store := &PrequeueStore{
		entries:             make(map[string]*PrequeueEntry),
		byTitleUser:         make(map[string]string),
		defaultTTL:          ttl,
		streamPathValidated: make(map[string]time.Time),
	}

	// Start cleanup goroutine
	go store.cleanupLoop()

	return store
}

// MagnetInfo contains the magnet link and debrid path info for a restored prequeue entry.
type MagnetInfo struct {
	Provider   string
	TorrentID  string
	MagnetLink string
}

// SetStoragePath configures persistence of ready entries in the given directory.
// RestorePersisted performs the potentially expensive initial load separately so
// callers can start serving HTTP before persisted entries are decoded.
func (s *PrequeueStore) SetStoragePath(dir string) {
	if dir == "" {
		return
	}
	s.storagePath = filepath.Join(dir, "prequeue.json")
}

// RestorePersisted loads ready entries from PostgreSQL or disk. Database work is
// bounded so a slow or blocked persistence layer cannot hang background startup.
func (s *PrequeueStore) RestorePersisted(ctx context.Context) error {
	if s.storagePath == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.useDB() {
		return s.loadFromDB(ctx)
	}
	return s.loadFromDisk(ctx)
}

// RestoredMagnets returns magnet link info from restored prequeue entries.
// Called after SetStoragePath to re-populate the magnet registry on restart.
func (s *PrequeueStore) RestoredMagnets() []MagnetInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var magnets []MagnetInfo
	for _, e := range s.entries {
		if e.MagnetLink == "" || e.StreamPath == "" {
			continue
		}
		provider, torrentID := parseDebridStreamPath(e.StreamPath)
		if provider == "" || torrentID == "" {
			continue
		}
		magnets = append(magnets, MagnetInfo{
			Provider:   provider,
			TorrentID:  torrentID,
			MagnetLink: e.MagnetLink,
		})
	}
	return magnets
}

// ErrPrequeueInProgress is returned by CreateScopedUnlessInProgress when an
// entry for the same title, user and settings scope is still being resolved.
var ErrPrequeueInProgress = errors.New("prequeue already in progress")

// ErrPrequeueLibraryCopy: a scheduled pre-warm was skipped because a local
// library has the title (playing it opens the file; there is nothing to
// search for).
var ErrPrequeueLibraryCopy = errors.New("a local library has it")
