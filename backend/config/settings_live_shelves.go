package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// LivePlaylistSource represents a named M3U playlist source.
type LivePlaylistSource struct {
	AllowedAccounts         *[]string            `json:"allowedAccounts,omitempty"` // Nil retains legacy visibility unless account assignment is required
	ID                      string               `json:"id"`
	Name                    string               `json:"name"`
	Mode                    string               `json:"mode,omitempty"`
	PlaylistURL             string               `json:"playlistUrl"`
	HDHomeRunHost           string               `json:"hdhomerunHost,omitempty"`
	HDHomeRunGuideEmail     string               `json:"hdhomerunGuideEmail,omitempty"`
	HDHomeRunGuideDeviceIDs string               `json:"hdhomerunGuideDeviceIds,omitempty"`
	ManifestURL             string               `json:"manifestUrl,omitempty"` // Stremio addon manifest URL (used when mode is "stremio")
	ProxyURL                string               `json:"proxyUrl"`
	XtreamHost              string               `json:"xtreamHost,omitempty"`
	XtreamUsername          string               `json:"xtreamUsername,omitempty"`
	XtreamPassword          string               `json:"xtreamPassword,omitempty"`
	StalkerPortalURL        string               `json:"stalkerPortalUrl,omitempty"`
	StalkerMAC              string               `json:"stalkerMac,omitempty"`
	StalkerSerialNumber     string               `json:"stalkerSerialNumber,omitempty"`
	StalkerDeviceID         string               `json:"stalkerDeviceId,omitempty"`
	StalkerDeviceID2        string               `json:"stalkerDeviceId2,omitempty"`
	StalkerSignature        string               `json:"stalkerSignature,omitempty"`
	StalkerModel            string               `json:"stalkerModel,omitempty"`
	MaxStreams              int                  `json:"maxStreams,omitempty"`
	PlaylistCacheTTLHours   int                  `json:"playlistCacheTtlHours,omitempty"`
	ProbeSizeMB             int                  `json:"probeSizeMb,omitempty"`
	AnalyzeDurationSec      int                  `json:"analyzeDurationSec,omitempty"`
	LowLatency              bool                 `json:"lowLatency,omitempty"`
	StreamFormat            string               `json:"streamFormat,omitempty"`
	Filtering               LiveTVFilterSettings `json:"filtering,omitempty"`
	EPG                     EPGSettings          `json:"epg,omitempty"`
	Enabled                 *bool                `json:"enabled,omitempty"`
	AllowedProfiles         []string             `json:"allowedProfiles,omitempty"`
}

// EPGSource represents a single EPG data source.
type EPGSource struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // "xmltv"
	URL      string `json:"url"`
	Priority int    `json:"priority"` // Lower = higher priority
	Enabled  bool   `json:"enabled"`
}

// EPGSettings controls Electronic Program Guide configuration.
type EPGSettings struct {
	Enabled              bool        `json:"enabled"`
	XmltvUrl             string      `json:"xmltvUrl,omitempty"` // Simple XMLTV URL (alternative to Sources array)
	Sources              []EPGSource `json:"sources,omitempty"`
	RefreshIntervalHours int         `json:"refreshIntervalHours"` // Default: 12
	RetentionDays        int         `json:"retentionDays"`        // Default: 7
	TimeOffsetMinutes    int         `json:"timeOffsetMinutes"`    // Shift EPG program times by this many minutes (positive = forward, negative = backward)
}

// LiveSettings controls Live TV playlist caching behavior.
type LiveSettings struct {
	RequireAccountAssignment bool                 `json:"requireAccountAssignment"`
	AllowedAccounts          *[]string            `json:"allowedAccounts,omitempty"` // Access to a legacy single-source connection
	Mode                     string               `json:"mode"`                      // "m3u", "hdhomerun", "xtream", "stremio", or "stalker"
	PlaylistURL              string               `json:"playlistUrl"`               // M3U playlist URL (used when mode is "m3u")
	HDHomeRunHost            string               `json:"hdhomerunHost,omitempty"`
	HDHomeRunGuideEmail      string               `json:"hdhomerunGuideEmail,omitempty"`
	HDHomeRunGuideDeviceIDs  string               `json:"hdhomerunGuideDeviceIds,omitempty"`
	ManifestURL              string               `json:"manifestUrl,omitempty"`
	ProxyURL                 string               `json:"proxyUrl,omitempty"`
	Sources                  []LivePlaylistSource `json:"sources,omitempty"`
	PlaylistSources          []LivePlaylistSource `json:"playlistSources,omitempty"`
	XtreamHost               string               `json:"xtreamHost"`     // Xtream Codes server URL (e.g., "http://example.com:8080")
	XtreamUsername           string               `json:"xtreamUsername"` // Xtream Codes username
	XtreamPassword           string               `json:"xtreamPassword"` // Xtream Codes password
	StalkerPortalURL         string               `json:"stalkerPortalUrl,omitempty"`
	StalkerMAC               string               `json:"stalkerMac,omitempty"`
	StalkerSerialNumber      string               `json:"stalkerSerialNumber,omitempty"`
	StalkerDeviceID          string               `json:"stalkerDeviceId,omitempty"`
	StalkerDeviceID2         string               `json:"stalkerDeviceId2,omitempty"`
	StalkerSignature         string               `json:"stalkerSignature,omitempty"`
	StalkerModel             string               `json:"stalkerModel,omitempty"`
	MaxStreams               int                  `json:"maxStreams"` // Maximum concurrent Live TV streams per provider (0 = unlimited)
	PlaylistCacheTTLHours    int                  `json:"playlistCacheTtlHours"`
	ProbeSizeMB              int                  `json:"probeSizeMb"`        // FFmpeg probesize in MB (0 = default ~5MB)
	AnalyzeDurationSec       int                  `json:"analyzeDurationSec"` // FFmpeg analyzeduration in seconds (0 = default ~5s)
	LowLatency               bool                 `json:"lowLatency"`         // Enable low-latency mode (nobuffer + low_delay flags)
	StreamFormat             string               `json:"streamFormat"`       // "hls" (default) or "direct" - how to deliver live streams to clients
	// TimeshiftMinutes is how far back an Android TV client can pause or rewind a live channel,
	// kept as HLS segments on this server (0 = off, the default). See LiveSettings.TimeshiftWindow.
	TimeshiftMinutes int                  `json:"timeshiftMinutes"`
	Filtering        LiveTVFilterSettings `json:"filtering"` // Backend-side channel filtering
	EPG              EPGSettings          `json:"epg"`       // Electronic Program Guide settings
	// Comskip finds commercial breaks in finished recordings (off by default).
	Comskip ComskipSettings `json:"comskip"`
	// RecordingStorage bounds the disk space recordings take (off by default).
	RecordingStorage RecordingStorageSettings `json:"recordingStorage"`
}

// RecordingStorageSettings are server-wide limits for recordings, in GB
// (0 = off). When recordings exceed MaxSizeGB, or the disk they are written
// to has less than MinFreeGB free, the recordings their rules let go when
// space is needed are deleted, watched ones first, then the oldest. Other
// recordings are never deleted for space.
type RecordingStorageSettings struct {
	MaxSizeGB int `json:"maxSizeGb"`
	MinFreeGB int `json:"minFreeGb"`
	// DefaultKeep is the keep of recording rules (and their recordings) set
	// to "default": changing it applies to them at once.
	DefaultKeep RecordingKeepSetting `json:"defaultKeep"`
}

// RecordingKeepSetting is a recording keep (models.RecordingKeep): Mode all
// (the default), latest, days, watched or space; N for latest and days.
type RecordingKeepSetting struct {
	Mode string `json:"mode"`
	N    int    `json:"n"`
}

// ComskipSettings runs comskip (https://github.com/erikkaashoek/Comskip) on
// finished recordings and keeps its commercial breaks as an EDL file next to
// the recording, which the Jellyfin bridge offers as skippable segments.
// Off by default; switching it off also stops offering the breaks.
type ComskipSettings struct {
	Enabled bool   `json:"enabled"`
	Path    string `json:"path,omitempty"`    // comskip binary (default "comskip" on PATH)
	IniPath string `json:"iniPath,omitempty"` // comskip.ini to use (default: EDL output only)
}

// MaxLiveTimeshiftMinutes bounds the window: the server keeps every segment inside it on disk.
const MaxLiveTimeshiftMinutes = 240

// TimeshiftWindow is the server-side live pause / rewind window, 0 when timeshift is off.
func (ls *LiveSettings) TimeshiftWindow() time.Duration {
	if ls.TimeshiftMinutes <= 0 {
		return 0
	}
	return time.Duration(min(ls.TimeshiftMinutes, MaxLiveTimeshiftMinutes)) * time.Minute
}

// GetEffectivePlaylistURL returns the playlist URL based on the configured mode.
// For Xtream Codes mode, it constructs the M3U URL from the credentials.
func (ls *LiveSettings) GetEffectivePlaylistURL() string {
	if strings.EqualFold(strings.TrimSpace(ls.Mode), "hdhomerun") {
		lineup, _ := HDHomeRunURL(ls.HDHomeRunHost, "/lineup.m3u")
		return lineup
	}
	if ls.Mode == "xtream" && ls.XtreamHost != "" && ls.XtreamUsername != "" && ls.XtreamPassword != "" {
		host := strings.TrimRight(ls.XtreamHost, "/")
		return fmt.Sprintf("%s/get.php?username=%s&password=%s&type=m3u&output=ts",
			host, url.QueryEscape(ls.XtreamUsername), url.QueryEscape(ls.XtreamPassword))
	}
	return ls.PlaylistURL
}

// ShelfConfig represents a configurable home screen shelf.
type ShelfConfig struct {
	ID                     string                 `json:"id"`                          // Unique identifier (e.g., "continue-watching", "watchlist", "trending-movies")
	Name                   string                 `json:"name"`                        // Display name
	Enabled                bool                   `json:"enabled"`                     // Whether the shelf is visible
	Order                  int                    `json:"order"`                       // Sort order (lower numbers appear first)
	Type                   string                 `json:"type,omitempty"`              // "builtin" (default), "mdblist", "stremio", "tmdb", "trakt", "simkl", "letterboxd", "genre", "decade", "collection-hub", or "library"
	LibraryID              string                 `json:"libraryId,omitempty"`         // Configured media library selected by a "library" shelf
	ListURL                string                 `json:"listUrl,omitempty"`           // MDBList URL for custom lists (e.g., https://mdblist.com/lists/username/list-name/json)
	AddonManifestURL       string                 `json:"addonManifestUrl,omitempty"`  // Stremio add-on manifest URL selected by a "stremio" shelf
	AddonCatalogType       string                 `json:"addonCatalogType,omitempty"`  // Stremio catalog media type ("movie" or "series")
	AddonCatalogID         string                 `json:"addonCatalogId,omitempty"`    // Stremio catalog ID from the add-on manifest
	AddonName              string                 `json:"addonName,omitempty"`         // Stremio add-on name captured during manifest ingestion
	TMDBSourceType         string                 `json:"tmdbSourceType,omitempty"`    // TMDB source builder type (public-list, production-company, network, movie-collection, person-credits, director-credits, custom-discover)
	TMDBSourceID           string                 `json:"tmdbSourceId,omitempty"`      // Numeric TMDB list/company/network/collection/person ID
	TMDBSourceName         string                 `json:"tmdbSourceName,omitempty"`    // Resolved source name shown by the shelf editor
	TMDBMediaType          string                 `json:"tmdbMediaType,omitempty"`     // "movie", "tv", or "all"
	TMDBDiscoverQuery      string                 `json:"tmdbDiscoverQuery,omitempty"` // URL-encoded custom filters shared by every TMDB source type
	StreamingServices      []StreamingServiceLink `json:"streamingServices,omitempty"` // Service cards for the built-in Streaming Services shelf
	CollectionItems        []CollectionHubLink    `json:"collectionItems,omitempty"`   // Shelf cards for collection hub shelves
	TraktAccountID         string                 `json:"traktAccountId,omitempty"`    // Trakt account ID, or "__all__" for master-account global watchlists
	TraktListType          string                 `json:"traktListType,omitempty"`     // "watchlist" or "custom"
	TraktListID            string                 `json:"traktListId,omitempty"`       // Trakt custom list slug/ID when traktListType == "custom"
	PublicMetaDBAccountID  string                 `json:"publicMetaDBAccountId,omitempty"`
	PublicMetaDBListID     string                 `json:"publicMetaDBListId,omitempty"`
	SimklAccountID         string                 `json:"simklAccountId,omitempty"`         // Simkl account ID
	SimklListType          string                 `json:"simklListType,omitempty"`          // Simkl status bucket: "plantowatch", "watching", "completed", "hold", or "dropped"
	SimklMediaType         string                 `json:"simklMediaType,omitempty"`         // Simkl media bucket: "movies", "shows", or "anime"
	LetterboxdListID       string                 `json:"letterboxdListId,omitempty"`       // MDBList external-list ID for an imported Letterboxd list
	LetterboxdListURL      string                 `json:"letterboxdListUrl,omitempty"`      // Public Letterboxd list URL
	Limit                  int                    `json:"limit,omitempty"`                  // Optional limit on number of items returned (0 = no limit)
	ActivityWindowDays     int                    `json:"activityWindowDays,omitempty"`     // Shared-activity lookback window for backend activity shelves
	MinimumProfiles        int                    `json:"minimumProfiles,omitempty"`        // Minimum completed media-item views required by Popular on This Server
	MaxItemsPerProfile     int                    `json:"maxItemsPerProfile,omitempty"`     // Per-profile contribution cap for Recently Watched
	HideUnreleased         bool                   `json:"hideUnreleased,omitempty"`         // Filter out unreleased/in-theaters content
	Sort                   string                 `json:"sort,omitempty"`                   // Optional shelf-specific sort mode
	CalendarSources        CalendarSourceSettings `json:"calendarSources,omitempty"`        // Optional source filter for calendar-backed shelves
	AnimateLogoOnlyOnFocus bool                   `json:"animateLogoOnlyOnFocus,omitempty"` // For collection hubs, animate GIF logos only when focused on TV
	ShowCollectionTitles   bool                   `json:"showCollectionTitles,omitempty"`   // For collection hubs, show collection card titles
	ShowCollectionCounts   bool                   `json:"showCollectionCounts,omitempty"`   // For collection hubs, show collection item counts
	// Top 10 content controls. Empty lists mean "all"; modes are "include" (default) or "exclude".
	OriginCountries      []string `json:"originCountries,omitempty"`      // ISO 3166-1 alpha-2 codes
	OriginCountryMode    string   `json:"originCountryMode,omitempty"`    // "include" or "exclude"
	OriginalLanguages    []string `json:"originalLanguages,omitempty"`    // ISO 639-1 codes
	OriginalLanguageMode string   `json:"originalLanguageMode,omitempty"` // "include" or "exclude"
	MovieReleaseFilter   string   `json:"movieReleaseFilter,omitempty"`   // "" / "home" (default), "theatrical", or "any"
}

// CollectionHubLink represents a configurable card in a collection hub shelf.
type CollectionHubLink struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Enabled       bool    `json:"enabled"`
	Order         int     `json:"order"`
	SourceShelfID string  `json:"sourceShelfId"`
	LogoURL       string  `json:"logoUrl,omitempty"`
	HeroArtURL    string  `json:"heroArtUrl,omitempty"`
	LogoScale     float64 `json:"logoScale,omitempty"`
	TintColor     string  `json:"tintColor,omitempty"`
}

// StreamingServiceLink represents a configurable streaming service card on the home screen.
type StreamingServiceLink struct {
	ID        string                     `json:"id"`
	Name      string                     `json:"name"`
	Enabled   bool                       `json:"enabled"`
	Order     int                        `json:"order"`
	LogoURL   string                     `json:"logoUrl"`
	LogoScale float64                    `json:"logoScale,omitempty"`
	TintColor string                     `json:"tintColor,omitempty"`
	Lists     []StreamingServiceListLink `json:"lists"`
}

// StreamingServiceListLink represents a source list behind a streaming service card.
type StreamingServiceListLink struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// CalendarSourceSettings controls source filters for calendar-backed shelf configs.
type CalendarSourceSettings struct {
	Watchlist      *bool           `json:"watchlist,omitempty"`
	History        *bool           `json:"history,omitempty"`
	Trending       *bool           `json:"trending,omitempty"`
	TopTrending    *bool           `json:"topTrending,omitempty"`
	MDBLists       *bool           `json:"mdblists,omitempty"`
	MDBListShelves map[string]bool `json:"mdblistShelves,omitempty"`
}

// MDBListShelfEnabled returns whether a specific MDBList shelf is enabled for the calendar.
// If MDBListShelves is nil (unset), all shelves are enabled by default.
func (c CalendarSourceSettings) MDBListShelfEnabled(shelfID string) bool {
	if c.MDBListShelves == nil {
		return true
	}
	enabled, ok := c.MDBListShelves[shelfID]
	if !ok {
		return true // shelves not in the map default to enabled
	}
	return enabled
}

// CloneShelfConfigs copies a shelf list so the copy can be edited without
// touching the original's shelves, streaming service cards or collection cards.
func CloneShelfConfigs(shelves []ShelfConfig) []ShelfConfig {
	out := make([]ShelfConfig, len(shelves))
	for i, s := range shelves {
		s.StreamingServices = CloneStreamingServices(s.StreamingServices)
		s.CollectionItems = CloneCollectionHubItems(s.CollectionItems)
		s.OriginCountries = append([]string(nil), s.OriginCountries...)
		s.OriginalLanguages = append([]string(nil), s.OriginalLanguages...)
		out[i] = s
	}
	return out
}

// CloneCollectionHubItems copies a collection hub's cards; empty becomes nil.
func CloneCollectionHubItems(items []CollectionHubLink) []CollectionHubLink {
	if len(items) == 0 {
		return nil
	}
	return append([]CollectionHubLink(nil), items...)
}

// CloneStreamingServices copies streaming service cards and their lists; empty becomes nil.
func CloneStreamingServices(services []StreamingServiceLink) []StreamingServiceLink {
	if len(services) == 0 {
		return nil
	}
	out := make([]StreamingServiceLink, len(services))
	for i, service := range services {
		service.Lists = append(make([]StreamingServiceListLink, 0, len(service.Lists)), service.Lists...)
		out[i] = service
	}
	return out
}

// ExploreCardPosition determines where the explore card is placed on shelves.
type ExploreCardPosition string

const (
	ExploreCardPositionFront ExploreCardPosition = "front" // Explore card at the beginning of the shelf
	ExploreCardPositionEnd   ExploreCardPosition = "end"   // Explore card at the end of the shelf
)

// HomeShelvesSettings controls which shelves appear on the home screen and their order.
type HomeShelvesSettings struct {
	Views                       map[string]HomeViewSettings `json:"views,omitempty"`
	Shelves                     []ShelfConfig               `json:"shelves"`
	ExploreCardPosition         ExploreCardPosition         `json:"exploreCardPosition,omitempty"`         // "front" or "end" (default)
	ItemCap                     int                         `json:"itemCap,omitempty"`                     // Max items shown per home shelf before Explore card (default 20)
	ExcludeUpcomingFromContinue bool                        `json:"excludeUpcomingFromContinue,omitempty"` // Move unreleased next-up episodes out of Continue Watching
	HomeShelfFocusModel         string                      `json:"homeShelfFocusModel,omitempty"`         // "left" (default), "center", or "right"
	// PopularOnServerWindowDays is the lookback window in days for the
	// "Popular on This Server" shelf.
	// Valid range: 7-365. Default 90.
	PopularOnServerWindowDays int `json:"popularOnServerWindowDays,omitempty"`
	// RecentlyWatchedCapPerProfile limits how many recent watch entries each
	// profile contributes to the "Recently Watched" feed. Default 3.
	RecentlyWatchedCapPerProfile int `json:"recentlyWatchedCapPerProfile,omitempty"`
	// DiscoveryRows adds per-profile discovery shelves after My Recommended:
	// "Because You Watched …", "Hidden Gems: …", "More from <director>" and
	// "More with <actor>". Generated per profile, never stored.
	DiscoveryRows                   bool    `json:"discoveryRows,omitempty"`
	MobileTopShelfMode              string  `json:"mobileTopShelfMode,omitempty"`              // "default", "disabled", or "shelf"
	MobileTopShelfSourceID          string  `json:"mobileTopShelfSourceId,omitempty"`          // Shelf ID used when mobileTopShelfMode is "shelf"
	TVTopShelfMode                  string  `json:"tvTopShelfMode,omitempty"`                  // "default", "disabled", or "shelf"
	TVTopShelfSourceID              string  `json:"tvTopShelfSourceId,omitempty"`              // Shelf ID used when tvTopShelfMode is "shelf"
	DisableTvLandscapeCardExpansion bool    `json:"disableTvLandscapeCardExpansion,omitempty"` // Keep TV shelf cards in portrait when focused
	HomeShelfScale                  float64 `json:"homeShelfScale,omitempty"`                  // TV home shelf/card scale, 0.5-1.0 (default 1.0)
	HomeHeroScale                   float64 `json:"homeHeroScale,omitempty"`                   // TV upper hero/art scale, 0.5-1.0 (default 1.0)
}

// DefaultSimpleModeHomeShelfIDs is the built-in M.O.M. Mode™ home shelf order.
func DefaultSimpleModeHomeShelfIDs() []string {
	return []string{"top-ten", "continue-watching", "watch-something", "trending-movies", "trending-tv"}
}

// DefaultHomeShelfConfigs returns the built-in home shelves in their default order.
func DefaultHomeShelfConfigs() []ShelfConfig { return defaultHomeShelfConfigs(false) }

// DefaultProfileHomeShelfConfigs is the built-in list for a profile, which
// also has the Dashboard shelf.
func DefaultProfileHomeShelfConfigs() []ShelfConfig { return defaultHomeShelfConfigs(true) }

func defaultHomeShelfConfigs(profile bool) []ShelfConfig {
	shelves := []ShelfConfig{
		{ID: "top-ten", Name: "Top 10 Today", Enabled: true, Order: 0},
		{ID: "continue-watching", Name: "Continue Watching", Enabled: true, Order: 1},
		{ID: "watch-something", Name: "Watch Something", Enabled: true, Order: 2},
		{ID: "tonight", Name: "Tonight", Enabled: false, Order: 3},
		{ID: "my-recommended", Name: "My Recommended", Enabled: true, Order: 4},
		{ID: "my-upcoming", Name: "My Upcoming", Enabled: true, Order: 5, Sort: "air-date-asc"},
		{ID: "calendar", Name: "Coming Up", Enabled: true, Order: 6},
		{ID: "my-recently-aired", Name: "My Recently Aired", Enabled: true, Order: 7, CalendarSources: CalendarSourceSettings{Watchlist: boolPtr(true), History: boolPtr(false), Trending: boolPtr(false), TopTrending: boolPtr(false), MDBLists: boolPtr(false)}},
		{ID: "watchlist", Name: "Your Watchlist", Enabled: true, Order: 8},
		{ID: "trending-movies", Name: "Trending Movies", Enabled: true, Order: 9},
		{ID: "trending-tv", Name: "Trending TV Shows", Enabled: true, Order: 10},
		{ID: "streaming-services", Name: "Streaming Services", Enabled: true, Order: 11},
		{ID: "live-favorites", Name: "Favorite Channels", Enabled: false, Order: 12},
		{ID: "recordings", Name: "Recordings", Enabled: false, Order: 13},
		{ID: "popular-on-server", Name: "Popular on This Server", Enabled: false, Order: 14, Limit: 20, ActivityWindowDays: 90, MinimumProfiles: 2},
		{ID: "recently-watched", Name: "Recently Watched", Enabled: false, Order: 15, Limit: 20, ActivityWindowDays: 14, MaxItemsPerProfile: 3},
	}
	next := len(shelves)
	if profile {
		shelves = append(shelves, ShelfConfig{ID: "dashboard", Name: "Dashboard", Enabled: false, Order: next})
		next++
	}
	return append(shelves,
		ShelfConfig{ID: "permanent-prequeue", Name: "Permanent Prequeue", Enabled: false, Order: next},
		ShelfConfig{ID: "set-aside", Name: "Set Aside", Enabled: false, Order: next + 1},
	)
}

// EnsureDefaultHomeShelves adds any missing built-in shelves while preserving existing custom shelves and ordering.
func EnsureDefaultHomeShelves(shelves []ShelfConfig) ([]ShelfConfig, bool) {
	return ensureDefaultHomeShelves(shelves, false)
}

// EnsureProfileHomeShelves is EnsureDefaultHomeShelves for a profile's own
// shelf list: it also carries the per-profile Dashboard shelf, and leaves
// legacy generated TMDB shelf names alone.
func EnsureProfileHomeShelves(shelves []ShelfConfig) ([]ShelfConfig, bool) {
	return ensureDefaultHomeShelves(shelves, true)
}
