package config

import (
	"encoding/json"
	"fmt"
	"strings"
)

func (s TranscodingSwitch) normalized() TranscodingSwitch {
	switch s {
	case TranscodingOn, TranscodingOff:
		return s
	}
	return TranscodingInherit
}

// Disabled tells whether transcoding is disabled, given the server-wide setting.
func (s TranscodingSwitch) Disabled(server bool) bool {
	switch s.normalized() {
	case TranscodingOn:
		return true
	case TranscodingOff:
		return false
	}
	return server
}

// VideoCopyOnly and AudioCopyOnly tell whether Jellyfin apps get their video
// or audio copied only: the bridge's own switch, or the server-wide one it
// inherits.
func (s JellyfinBridgeSettings) VideoCopyOnly() bool {
	return s.DisableVideoTranscoding.Disabled(s.ServerVideoCopy)
}

func (s JellyfinBridgeSettings) AudioCopyOnly() bool {
	return s.DisableAudioTranscoding.Disabled(s.ServerAudioCopy)
}

// AvoidsVideoTranscoding tells whether the automatic version avoids video
// transcoding for Jellyfin apps: the bridge's own switch, or the
// server-wide setting it inherits.
func (s JellyfinBridgeSettings) AvoidsVideoTranscoding() bool {
	return s.AvoidVideoTranscoding.Enabled(s.ServerAvoidVideoTranscoding)
}

// PreferenceSwitch is a client-specific setting that inherits the
// server-wide one, or is turned on or off. Stored as its name; a boolean
// (an older setting) reads as on or off.
type PreferenceSwitch string

const (
	PreferenceInherit PreferenceSwitch = "inherit"
	PreferenceOn      PreferenceSwitch = "on"
	PreferenceOff     PreferenceSwitch = "off"
)

func (s PreferenceSwitch) normalized() PreferenceSwitch {
	switch s {
	case PreferenceOn, PreferenceOff:
		return s
	}
	return PreferenceInherit
}

// Enabled tells whether the setting is on, given the server-wide one.
func (s PreferenceSwitch) Enabled(server bool) bool {
	switch s.normalized() {
	case PreferenceOn:
		return true
	case PreferenceOff:
		return false
	}
	return server
}

func (s *PreferenceSwitch) UnmarshalJSON(data []byte) error {
	var old bool
	if json.Unmarshal(data, &old) == nil {
		*s = PreferenceOff
		if old {
			*s = PreferenceOn
		}
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*s = PreferenceSwitch(strings.ToLower(strings.TrimSpace(value))).normalized()
	return nil
}

func (s PreferenceSwitch) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(s.normalized()))
}

// TransmuxSettings describes optional container conversion for browser playback
type TransmuxSettings struct {
	Enabled          bool   `json:"enabled"`
	FFmpegPath       string `json:"ffmpegPath"`
	FFprobePath      string `json:"ffprobePath"`
	HLSTempDirectory string `json:"hlsTempDirectory"` // Directory for HLS segment storage (default: /tmp/novastream-hls)
	// HardwareAcceleration controls GPU-accelerated H.264 encoding (and HDR/DV
	// tone mapping) for web transcodes. One of: "auto" (probe and pick the best
	// working encoder), "none" (force CPU libx264), or an explicit backend
	// ("nvenc", "qsv", "vaapi", "videotoolbox"). Empty is treated as "auto".
	// For Docker deployments the relevant device must be passed through
	// (e.g. --device /dev/dri for VAAPI/QSV, or the NVIDIA container runtime).
	HardwareAcceleration string `json:"hardwareAcceleration,omitempty"`
	// DisableVideoTranscoding never re-encodes video for playback, for any
	// client: it is copied whatever the client can decode, and a session that
	// needs an encode (Cast, a DLNA H.264 profile) does not play. Live TV keeps
	// the channel's video (browsers still get AAC audio). The Jellyfin bridge's
	// own switch of the same name applies on top for its apps.
	DisableVideoTranscoding bool `json:"disableVideoTranscoding"`
	// DisableAudioTranscoding never converts audio for playback: every track is
	// copied as it is, whatever the client can decode. Exceptions: Cast keeps
	// its AAC, Blu-ray/DVD PCM is converted in HLS (no segment format holds it),
	// and Live TV with a timeshift window keeps its uniform stereo AAC (a
	// channel's audio changes between programmes, and one playlist must not
	// change codec). The Jellyfin bridge's own switch of the same name applies
	// on top for its apps.
	DisableAudioTranscoding bool `json:"disableAudioTranscoding"`
	// AvoidVideoTranscoding prefers, for every player, the best-ranked release
	// whose video the client plays as it is over one that would need its video
	// transcoded; when none fits, the best one is transcoded. (With video
	// transcoding disabled, releases the client cannot play are always
	// skipped.) The Jellyfin bridge inherits it unless set there.
	AvoidVideoTranscoding bool `json:"avoidVideoTranscoding"`
}

var validHardwareAccelerationValues = map[string]struct{}{
	"auto":         {},
	"none":         {},
	"nvenc":        {},
	"qsv":          {},
	"vaapi":        {},
	"videotoolbox": {},
}

// NormalizeHardwareAcceleration validates and normalizes the server-wide web
// transcode encoder preference. An empty value preserves backwards
// compatibility and is persisted as "auto" once settings are next saved.
func (s *TransmuxSettings) NormalizeHardwareAcceleration() error {
	value := strings.ToLower(strings.TrimSpace(s.HardwareAcceleration))
	if value == "" {
		value = "auto"
	}
	if _, ok := validHardwareAccelerationValues[value]; !ok {
		return fmt.Errorf("hardware acceleration must be one of auto, none, nvenc, qsv, vaapi, or videotoolbox")
	}
	s.HardwareAcceleration = value
	return nil
}

// WebDAVSettings defines WebDAV server configuration
type WebDAVSettings struct {
	Enabled  bool   `json:"enabled"`
	Prefix   string `json:"prefix"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// DatabaseSettings defines database configuration for queue management
type DatabaseSettings struct {
	Path                   string `json:"path"`                             // SQLite queue.db path (legacy, will be retired)
	URL                    string `json:"url,omitempty"`                    // PostgreSQL connection URL (e.g. postgres://user:pass@host:5432/db?sslmode=disable)
	MaxOpenConns           int    `json:"maxOpenConns,omitempty"`           // Max open connections in pool (default 25)
	MaxIdleConns           int    `json:"maxIdleConns,omitempty"`           // Min idle connections in pool (default 5)
	ConnMaxLifetimeMinutes int    `json:"connMaxLifetimeMinutes,omitempty"` // Max connection lifetime in minutes (default 30)
}

// StreamingSettings defines streaming and download configuration
type StreamingSettings struct {
	MaxDownloadWorkers         int                      `json:"maxDownloadWorkers"`
	MaxCacheSizeMB             int                      `json:"maxCacheSizeMB"`
	ServiceMode                StreamingServiceMode     `json:"serviceMode"`
	ResolveFirstReadySource    bool                     `json:"resolveFirstReadySource"` // Resolve candidates from the first completed search source before all sources finish
	SearchMode                 SearchMode               `json:"searchMode"`              // Reserved search aggregation policy; currently not consumed by search execution
	DebridProviders            []DebridProviderSettings `json:"debridProviders,omitempty"`
	UsenetResolutionTimeoutSec int                      `json:"usenetResolutionTimeoutSec"` // Timeout for usenet content resolution in seconds (0 = no limit)
	UsenetPreflightProbeSec    int                      `json:"usenetPreflightProbeSec"`    // Per-candidate pre-download availability probe budget in seconds (default: 5, 0 = default)
	// ResolutionSettleWindowMs gives already-running, better-ranked candidates a
	// bounded grace period after another candidate validates. Zero disables the
	// grace period, so the first valid candidate wins immediately when
	// ResolutionEndRaceEarly is enabled. Positive values wait up to this many
	// milliseconds for a better-ranked in-flight candidate. The setting is
	// ignored when ResolutionEndRaceEarly is disabled because that mode always
	// waits for every concurrent candidate to finish.
	ResolutionSettleWindowMs int `json:"resolutionSettleWindowMs"`
	// ResolutionEndRaceEarly, when true, adopts the first valid candidate unless
	// ResolutionSettleWindowMs gives an already-running, better-ranked candidate
	// a bounded grace period. When false, the race waits for every
	// concurrent candidate, ignores the settle window, and selects the
	// best-ranked valid result. This setting only applies when
	// ResolveFirstReadySource is enabled.
	ResolutionEndRaceEarly    bool    `json:"resolutionEndRaceEarly"`
	IndexerTimeoutSec         float64 `json:"indexerTimeoutSec"`         // Timeout for indexer/scraper searches in seconds (default: 5)
	HealthCheckTimeoutSec     int     `json:"healthCheckTimeoutSec"`     // Timeout for manual debrid/usenet health checks in seconds (default: 15)
	MaxAlternateTitleSearches int     `json:"maxAlternateTitleSearches"` // Max alternate/international titles to search per item (capped at 3; 0 means the cap)
	MaxDailyUsenetQueries     int     `json:"maxDailyUsenetQueries"`     // Max query attempts per indexer for daily episodes (default: 5)
	// NZBDownloadBudget limits NZB downloads per catalog title across all
	// indexers and profiles (see internal/nzbfetch). Global, off by default.
	NZBDownloadBudget bool `json:"nzbDownloadBudget"`
}

// SearchMode determines how scraper/indexer results are aggregated
type SearchMode string

const (
	// SearchModeAccurate is the legacy label for complete aggregation.
	// Search execution does not currently branch on SearchMode.
	SearchModeAccurate SearchMode = "accurate"
)

type StreamingServicePriority string

const (
	StreamingServicePriorityNone   StreamingServicePriority = "none"
	StreamingServicePriorityUsenet StreamingServicePriority = "usenet"
	StreamingServicePriorityDebrid StreamingServicePriority = "debrid"
)

type StreamingServiceMode string

const (
	StreamingServiceModeUsenet StreamingServiceMode = "usenet"
	StreamingServiceModeDebrid StreamingServiceMode = "debrid"
	StreamingServiceModeHybrid StreamingServiceMode = "hybrid"
)

type DebridProviderSettings struct {
	Name            string            `json:"name"`
	Provider        string            `json:"provider"`
	APIKey          string            `json:"apiKey"`
	Enabled         bool              `json:"enabled"`
	Config          map[string]string `json:"config,omitempty"` // Provider-specific settings (e.g., "autoClearQueue": "true" for Torbox)
	AllowedProfiles []string          `json:"allowedProfiles,omitempty"`
	// ProxyEnabled routes every request for this provider (API calls, link
	// unrestricts, stream downloads, probes) through ProxyURL. It is all or
	// nothing: there is no split between API and download traffic.
	ProxyEnabled bool `json:"proxyEnabled,omitempty"`
	// ProxyURL is an http://, https://, socks5:// or socks5h:// proxy URL,
	// optionally with user:pass credentials.
	ProxyURL string `json:"proxyUrl,omitempty"`
}

// EffectiveProxyURL returns the proxy this provider must use, or "" when the
// proxy is off. An enabled proxy with no URL is an error rather than a silent
// direct connection, so callers fail closed instead of leaking the server IP.
func (p DebridProviderSettings) EffectiveProxyURL() (string, error) {
	if !p.ProxyEnabled {
		return "", nil
	}
	proxyURL := strings.TrimSpace(p.ProxyURL)
	if proxyURL == "" {
		return "", fmt.Errorf("debrid provider %q has its proxy enabled but no proxy URL set", p.Name)
	}
	return proxyURL, nil
}

// ImportSettings defines import/queue processing configuration
type ImportSettings struct {
	QueueProcessingIntervalSeconds int  `json:"queueProcessingIntervalSeconds"`
	RarMaxWorkers                  int  `json:"rarMaxWorkers"`
	RarMaxCacheSizeMB              int  `json:"rarMaxCacheSizeMb"`
	RarEnableMemoryPreload         bool `json:"rarEnableMemoryPreload"`
	RarMaxMemoryGB                 int  `json:"rarMaxMemoryGB"`
	VerifyPar2Completeness         bool `json:"verifyPar2Completeness"` // Reject structurally-incomplete releases via the PAR2 recovery-set manifest before RAR indexing
	// UsenetMaxConcurrentFileParsers is the hard cap on how many NZB file
	// parsers may fetch yEnc headers in parallel for a single title. It bounds
	// the number of NNTP header round-trips a single resolve can issue, even
	// when the pool has many free connections.
	UsenetMaxConcurrentFileParsers int `json:"usenetMaxConcurrentFileParsers"`
	// UsenetParserShareDivisor spreads the resolve's header fetches across a
	// fraction of the pool's currently-free connections (1/N) so that several
	// concurrent requests can each parallelize without one starving them. 0 or 1
	// disables the sharing heuristic and uses the hard cap directly.
	UsenetParserShareDivisor int `json:"usenetParserShareDivisor"`
}

// SABnzbdSettings defines SABnzbd fallback configuration
type SABnzbdSettings struct {
	Enabled        *bool  `json:"enabled"`
	FallbackHost   string `json:"fallbackHost"`
	FallbackAPIKey string `json:"fallbackApiKey"`
}

// AltMountSettings captures legacy AltMount configuration and is ignored by the
// current server. The struct is retained to gracefully load older configs.
type AltMountSettings struct {
	BaseURL string `json:"baseUrl"`
	APIKey  string `json:"apiKey"`
}

// PlaybackSettings controls how the client should launch resolved streams.
type PlaybackSettings struct {
	PreferredPlayer               string                    `json:"preferredPlayer"`
	PreferredAudioLanguage        string                    `json:"preferredAudioLanguage,omitempty"`
	PreferredSubtitleLanguage     string                    `json:"preferredSubtitleLanguage,omitempty"`
	AllowedTrackLanguages         []string                  `json:"allowedTrackLanguages,omitempty"`
	PreferredSubtitleMode         string                    `json:"preferredSubtitleMode,omitempty"`
	PauseWhenAppInactive          bool                      `json:"pauseWhenAppInactive"` // Pause playback when the app becomes inactive or backgrounded
	UseLoadingScreen              bool                      `json:"useLoadingScreen,omitempty"`
	SubtitleSize                  float64                   `json:"subtitleSize,omitempty"`              // Scaling factor for subtitle size (1.0 = default)
	SubtitleUseCropDetectPosition bool                      `json:"subtitleUseCropDetectPosition"`       // Use detected video letterbox bars for subtitle placement
	SubtitleColor                 string                    `json:"subtitleColor,omitempty"`             // Text color as #RRGGBB
	SubtitleOpacity               float64                   `json:"subtitleOpacity,omitempty"`           // Text opacity (0.0-1.0)
	SubtitleFont                  string                    `json:"subtitleFont,omitempty"`              // SRT/VTT subtitle font family
	SubtitleBold                  bool                      `json:"subtitleBold,omitempty"`              // Render SRT/VTT subtitle text in bold
	SubtitleOutlineEnabled        bool                      `json:"subtitleOutlineEnabled"`              // Show text outline around subtitles
	SubtitleOutlineColor          string                    `json:"subtitleOutlineColor"`                // Outline color as #RRGGBB
	SubtitleOutlineWeight         float64                   `json:"subtitleOutlineWeight"`               // Outline weight (0.0-1.0)
	SubtitleBackgroundEnabled     bool                      `json:"subtitleBackgroundEnabled"`           // Show subtitle background box
	SubtitleBackgroundColor       string                    `json:"subtitleBackgroundColor"`             // Background color as #RRGGBB
	SubtitleBackgroundOpacity     float64                   `json:"subtitleBackgroundOpacity"`           // Background opacity (0.0-1.0)
	SeekForwardSeconds            int                       `json:"seekForwardSeconds"`                  // Seconds to skip forward (default 30)
	SeekBackwardSeconds           int                       `json:"seekBackwardSeconds"`                 // Seconds to skip backward (default 10)
	ForceAACTranscoding           bool                      `json:"forceAacTranscoding"`                 // Force transcoding of AC3/EAC3/DTS audio to AAC for Bluetooth compatibility
	AutoPlayTrailersTV            bool                      `json:"autoPlayTrailersTV,omitempty"`        // Auto-play trailers in backdrop on TV details pages
	RewindOnResumeFromPause       int                       `json:"rewindOnResumeFromPause"`             // Seconds to rewind when unpausing (default 0)
	RewindOnPlaybackStart         int                       `json:"rewindOnPlaybackStart"`               // Seconds to rewind when resuming from saved progress (default 0)
	DisablePrequeue               bool                      `json:"disablePrequeue"`                     // Disable automatic prequeue on page load (streams only resolve when Play is pressed)
	PrerollMode                   string                    `json:"prerollMode,omitempty"`               // disabled, artwork, default, or custom
	PrerollAssetID                string                    `json:"prerollAssetId,omitempty"`            // Content hash used when prerollMode is custom
	PrerollMediaScope             string                    `json:"prerollMediaScope,omitempty"`         // all, movies, or tv
	PrerollSkipIfPrequeueReady    bool                      `json:"prerollSkipIfPrequeueReady"`          // Skip pre-roll when a prepared stream is already ready
	StreamMigrationEnabled        bool                      `json:"streamMigrationEnabled"`              // Switch to the next ranked stream when native playback cannot sustain the current stream
	IgnoreDVCompatibilityCheck    bool                      `json:"ignoreDolbyVisionCompatibilityCheck"` // Skip Android display DV capability check before playback
	CreditsDetectionEnabled       bool                      `json:"creditsDetectionEnabled"`             // Enable on-device credits detection/OCR during playback
	CreditsAutoSkip               bool                      `json:"creditsAutoSkip"`                     // Automatically play the next episode after credits are detected
	CreditsDetection              bool                      `json:"creditsDetection"`                    // Legacy name for creditsAutoSkip
	MatchFrameRate                bool                      `json:"matchFrameRate"`                      // Request TV display refresh rate matching during playback
	LiveClosedCaptionExtraction   bool                      `json:"liveClosedCaptionExtraction"`         // Extract EIA-608 closed captions from live TV (server-side, default on)
	ScrobbleStartDelaySeconds     int                       `json:"scrobbleStartDelaySeconds"`           // Active playback time before real-time scrobble events begin (0 = immediately)
	WatchlistAutoRemoveMovies     string                    `json:"watchlistAutoRemoveMovies,omitempty"` // off (default), watched, or started: drop movies from the watchlist automatically
	WatchlistAutoRemoveShows      string                    `json:"watchlistAutoRemoveShows,omitempty"`  // off (default), watched (all aired non-special episodes), or started
	MaxConcurrentStreams          int                       `json:"maxConcurrentStreams"`                // Global max concurrent VOD streams across all accounts (0 = unlimited)
	MaxResultsPerResolution       int                       `json:"maxResultsPerResolution"`             // Maximum number of results per resolution tier (0 = no limit)
	YouTubeProxyURL               string                    `json:"youtubeProxyUrl,omitempty"`           // Optional proxy URL passed to yt-dlp for YouTube extraction/downloads
	Thumbnails                    PlaybackThumbnailSettings `json:"thumbnails"`                          // Seek-preview thumbnail generation settings
}

type PlaybackThumbnailSettings struct {
	SeekrEnabled bool   `json:"seekrEnabled"`
	SeekrAPIKey  string `json:"seekrApiKey,omitempty"`
	Enabled      bool   `json:"enabled"`
	Workers      int    `json:"workers"`
}

func (p *PlaybackSettings) NormalizeAllowedTrackLanguages() {
	seen := make(map[string]struct{}, len(p.AllowedTrackLanguages))
	cleaned := make([]string, 0, len(p.AllowedTrackLanguages))
	for _, raw := range p.AllowedTrackLanguages {
		code := strings.ToLower(strings.TrimSpace(strings.Trim(raw, "'\"")))
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		cleaned = append(cleaned, code)
	}
	if len(cleaned) == 0 {
		p.AllowedTrackLanguages = nil
		return
	}
	p.AllowedTrackLanguages = cleaned
}

func (p *PlaybackSettings) NormalizePreroll() {
	p.PrerollMode = strings.ToLower(strings.TrimSpace(p.PrerollMode))
	switch p.PrerollMode {
	case "artwork", "default":
		p.PrerollAssetID = ""
	case "custom":
		p.PrerollAssetID = strings.ToLower(strings.TrimSpace(p.PrerollAssetID))
	default:
		p.PrerollMode = "disabled"
		p.PrerollAssetID = ""
	}
	p.PrerollMediaScope = strings.ToLower(strings.TrimSpace(p.PrerollMediaScope))
	switch p.PrerollMediaScope {
	case "movies", "tv":
	default:
		p.PrerollMediaScope = "all"
	}
}

// LiveTVFilterSettings controls backend-side filtering for Live TV channels.
type LiveTVFilterSettings struct {
	EnabledCategories []string `json:"enabledCategories"` // Only show channels in these categories (empty = show all)
	MaxChannels       int      `json:"maxChannels"`       // Overall channel limit (0 = no limit)
}

func (f *LiveTVFilterSettings) UnmarshalJSON(data []byte) error {
	type alias LiveTVFilterSettings
	var raw struct {
		EnabledCategories interface{} `json:"enabledCategories"`
		MaxChannels       int         `json:"maxChannels"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	f.MaxChannels = raw.MaxChannels
	switch v := raw.EnabledCategories.(type) {
	case nil:
		f.EnabledCategories = nil
	case []interface{}:
		f.EnabledCategories = make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				f.EnabledCategories = append(f.EnabledCategories, s)
			}
		}
	case string:
		if strings.TrimSpace(v) == "" {
			f.EnabledCategories = nil
		} else {
			f.EnabledCategories = []string{v}
		}
	default:
		var decoded alias
		if err := json.Unmarshal(data, &decoded); err != nil {
			return err
		}
		*f = LiveTVFilterSettings(decoded)
	}
	return nil
}
