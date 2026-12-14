package models

import (
	"encoding/json"
	"novastream/config"
	"strings"
)

// Helper functions for creating pointers (exported for use by other packages)
func FloatPtr(v float64) *float64 { return &v }
func BoolPtr(v bool) *bool        { return &v }
func StringPtr(v string) *string  { return &v }
func IntPtr(v int) *int           { return &v }
func StringSlicePtr(v []string) *[]string {
	copy := append([]string(nil), v...)
	if copy == nil {
		copy = []string{}
	}
	return &copy
}
func Int64Ptr(v int64) *int64 { return &v }

// Helper functions for safely dereferencing pointers with defaults
func FloatVal(p *float64, def float64) float64 {
	if p == nil {
		return def
	}
	return *p
}

func BoolVal(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func IntVal(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func StringVal(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

// UserSettings contains per-user customizable settings.
// These override global defaults when set.
type UserSettings struct {
	// Server-owned opaque snapshot: only the dedicated sports endpoint may update it.
	SportsPreferences json.RawMessage        `json:"sportsPreferences,omitempty"`
	Playback          PlaybackSettings       `json:"playback"`
	Metadata          MetadataSettings       `json:"metadata"`
	HomeShelves       HomeShelvesSettings    `json:"homeShelves"`
	Filtering         FilterSettings         `json:"filtering"`
	AnimeFiltering    AnimeFilteringSettings `json:"animeFiltering"`
	LiveTV            LiveTVSettings         `json:"liveTV"`
	Display           DisplaySettings        `json:"display"`
	Network           NetworkSettings        `json:"network"`
	Ranking           *UserRankingSettings   `json:"ranking,omitempty"`
	Calendar          CalendarSettings       `json:"calendar"`
	Recordings        RecordingSettings      `json:"recordings,omitempty"`
	// QualityPresets overrides the global quality preset per media type.
	QualityPresets *QualityPresetSelection `json:"qualityPresets,omitempty"`
	// ClientUI holds native-client UI defaults (nil fields inherit from the
	// operator defaults; clients layer device-local overrides on top).
	ClientUI *ClientUISettings `json:"clientUI,omitempty"`
}

// ClientUISettings is the synced native-client UI preference block.
type ClientUISettings = config.ClientUISettings

// QualityPresetSelection picks quality presets per media type. nil inherits,
// "simple" selects the simple ranking settings, anything else is a preset ID.
type QualityPresetSelection struct {
	MoviePreset  *string `json:"moviePreset,omitempty"`
	SeriesPreset *string `json:"seriesPreset,omitempty"`
	// AnimeMoviePreset and AnimeSeriesPreset apply to anime titles before
	// the normal slots.
	AnimeMoviePreset  *string `json:"animeMoviePreset,omitempty"`
	AnimeSeriesPreset *string `json:"animeSeriesPreset,omitempty"`
	// PickerPresets limits the presets this profile is offered in version
	// pickers (and may pick as its defaults) to a subset of the server's
	// offered presets; nil offers all of them.
	PickerPresets *[]string `json:"pickerPresets,omitempty"`
	// HiddenPresets are offered presets the profile hides from its own
	// version pickers (it narrows, never widens, what the administrator
	// offers); nil hides none.
	HiddenPresets *[]string `json:"hiddenPresets,omitempty"`
	// ShownPresets are presets the administrator hides by default that the
	// profile shows in its own pickers; nil shows none of them. A preset on
	// neither list follows the administrator's default.
	ShownPresets *[]string `json:"shownPresets,omitempty"`
}

// IsEmpty reports whether nothing is selected.
func (q *QualityPresetSelection) IsEmpty() bool {
	return q == nil || (q.MoviePreset == nil && q.SeriesPreset == nil && q.AnimeMoviePreset == nil && q.AnimeSeriesPreset == nil && q.PickerPresets == nil && q.HiddenPresets == nil && q.ShownPresets == nil)
}

// AllowsPickerDefault is AllowsPicker with the presets the administrator
// hides by default: such a preset counts as hidden unless the profile shows
// it itself.
func (q *QualityPresetSelection) AllowsPickerDefault(hiddenByDefault []string, id string) bool {
	if !q.AllowsPicker(id) {
		return false
	}
	if !containsPresetID(hiddenByDefault, id) {
		return true
	}
	return q != nil && q.ShownPresets != nil && containsPresetID(*q.ShownPresets, id)
}

func containsPresetID(list []string, id string) bool {
	for _, v := range list {
		if strings.EqualFold(strings.TrimSpace(v), strings.TrimSpace(id)) {
			return true
		}
	}
	return false
}

// AllowsPicker reports whether the profile may pick preset id (a preset ID
// or "simple"): it is on the administrator's list for the profile (no list
// allows every offered preset) and the profile does not hide it.
func (q *QualityPresetSelection) AllowsPicker(id string) bool {
	if q == nil {
		return true
	}
	same := func(a string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(id)) }
	if q.HiddenPresets != nil {
		for _, hidden := range *q.HiddenPresets {
			if same(hidden) {
				return false
			}
		}
	}
	if q.PickerPresets == nil {
		return true
	}
	for _, allowed := range *q.PickerPresets {
		if same(allowed) {
			return true
		}
	}
	return false
}

// MetadataSettings contains per-profile metadata presentation preferences.
type MetadataSettings struct {
	PrimaryLanguage string `json:"primaryLanguage,omitempty"`
}

// CalendarSettings controls which content sources populate the calendar.
// All sources are enabled by default.
type CalendarSettings = config.CalendarSourceSettings

// NetworkSettings configures network-aware backend URL switching.
// When the device is connected to the home WiFi network (matching HomeWifiSSID),
// the frontend will use HomeBackendUrl. Otherwise, it uses RemoteBackendUrl.
type NetworkSettings struct {
	HomeWifiSSID     string `json:"homeWifiSSID"`     // WiFi SSID to detect for home network
	HomeBackendUrl   string `json:"homeBackendUrl"`   // Backend URL when on home WiFi
	RemoteBackendUrl string `json:"remoteBackendUrl"` // Backend URL when on mobile/other networks
}

// DisplaySettings controls UI display preferences.
type DisplaySettings struct {
	// BadgeVisibility controls which badges appear on media cards.
	// Valid values: "watchProgress", "releaseStatus", "watchState", "unwatchedCount"
	BadgeVisibility []string `json:"badgeVisibility"`
	// NavigationTabVisibility controls which navigation tabs are shown in the client UI.
	// Valid values: "home", "watchlist", "search", "lists", "live", "sports", "profiles", "downloads", "settings", "admin"
	NavigationTabVisibility []string `json:"navigationTabVisibility,omitempty"`
	// NavigationTabVisibilityIncludesSystemTabs marks the one-time migration that added settings/admin to existing visibility lists.
	NavigationTabVisibilityIncludesSystemTabs bool `json:"navigationTabVisibilityIncludesSystemTabs,omitempty"`
	// NavigationTabVisibilityIncludesWatchlist marks the one-time migration that added Watchlist to existing visibility lists.
	NavigationTabVisibilityIncludesWatchlist bool `json:"navigationTabVisibilityIncludesWatchlist,omitempty"`
	NavigationTabVisibilityIncludesSports    bool `json:"navigationTabVisibilityIncludesSports,omitempty"`
	// WatchStateIconStyle controls the color of watch state icons.
	// "colored" (default) = green/yellow circles, "white" = all white circles
	WatchStateIconStyle string `json:"watchStateIconStyle,omitempty"`
	// IncludeUnreleasedMoviesInLists keeps unreleased/upcoming movies in list-style shelves and list APIs.
	IncludeUnreleasedMoviesInLists *bool `json:"includeUnreleasedMoviesInLists,omitempty"`
	// IncludeUnreleasedShowsInLists keeps unreleased/upcoming shows in list-style shelves and list APIs.
	IncludeUnreleasedShowsInLists *bool `json:"includeUnreleasedShowsInLists,omitempty"`
	// IncludeUnreleasedMoviesInSearch keeps unreleased/upcoming movies in metadata search results.
	IncludeUnreleasedMoviesInSearch *bool `json:"includeUnreleasedMoviesInSearch,omitempty"`
	// IncludeUnreleasedShowsInSearch keeps unreleased/upcoming shows in metadata search results.
	IncludeUnreleasedShowsInSearch *bool `json:"includeUnreleasedShowsInSearch,omitempty"`
	// BypassFilteringForAIOStreamsOnly skips mediastorm filtering/ranking when AIOStreams is the only enabled scraper.
	BypassFilteringForAIOStreamsOnly *bool `json:"bypassFilteringForAioStreamsOnly,omitempty"`
	// ShowStreamSourceInfo displays stream service and debrid provider information in selection and playback UI.
	ShowStreamSourceInfo *bool `json:"showStreamSourceInfo,omitempty"`
	// DisableMobileTopCarousel hides the top hero carousel on mobile home.
	DisableMobileTopCarousel *bool `json:"disableMobileTopCarousel,omitempty"`
	// HideContinueWatchingHeroMetadata hides year and overview text from the TV home hero for Continue Watching.
	HideContinueWatchingHeroMetadata *bool `json:"hideContinueWatchingHeroMetadata,omitempty"`
	// MoveDetailsRatingsToMetadata moves TV Details ratings from beneath the poster to the title metadata area.
	MoveDetailsRatingsToMetadata *bool `json:"moveDetailsRatingsToMetadata,omitempty"`
	// HideDetailsPoster hides the poster on the TV Details page.
	HideDetailsPoster *bool `json:"hideDetailsPoster,omitempty"`
	// ShowDetailsPrequeueFilename shows the prequeued release filename beneath the native TV Details button row.
	ShowDetailsPrequeueFilename *bool `json:"showDetailsPrequeueFilename,omitempty"`
	// ShowDetailsSelectedTracks shows the audio and subtitle tracks playback will use beneath the native TV Details button row.
	ShowDetailsSelectedTracks *bool `json:"showDetailsSelectedTracks,omitempty"`
	// HideTVDrawerRail fully hides the collapsed TV navigation drawer instead of leaving its icon rail visible.
	HideTVDrawerRail *bool `json:"hideTvDrawerRail,omitempty"`
	// SimpleMode reduces the frontend to essential browsing and playback choices.
	SimpleMode *bool `json:"simpleMode,omitempty"`
	// SimpleModeHomeShelves is the ordered list of configured home shelf IDs shown in M.O.M. Mode™.
	SimpleModeHomeShelves *[]string `json:"simpleModeHomeShelves,omitempty"`
	// DisableTVHomeCardDimming keeps trailing home shelf cards fully visible on TV platforms.
	DisableTVHomeCardDimming *bool `json:"disableTvHomeCardDimming,omitempty"`
	// EnableAnimations controls application UI motion such as animated scrolling and transitions.
	EnableAnimations *bool `json:"enableAnimations,omitempty"`
	// EnableHeroArtPanning animates TV hero artwork with a slow pan/zoom effect.
	EnableHeroArtPanning *bool `json:"enableHeroArtPanning,omitempty"`
	// EnableHeroArtRotation cycles through alternate TV hero artwork.
	EnableHeroArtRotation *bool `json:"enableHeroArtRotation,omitempty"`
	// ShowSeriesBackdropForMissingEpisodeArt uses show landscape art when an episode thumbnail is unavailable.
	ShowSeriesBackdropForMissingEpisodeArt *bool `json:"showSeriesBackdropForMissingEpisodeArt,omitempty"`
	// BlurUnwatchedEpisodeThumbnails blurs Details-page thumbnails for unwatched episodes.
	BlurUnwatchedEpisodeThumbnails *bool `json:"blurUnwatchedEpisodeThumbnails,omitempty"`
	// BlurUnwatchedEpisodeThumbnailsIncludeCurrent applies thumbnail blurring to the selected/current episode too.
	BlurUnwatchedEpisodeThumbnailsIncludeCurrent *bool `json:"blurUnwatchedEpisodeThumbnailsIncludeCurrent,omitempty"`
	// BlurUnwatchedEpisodeOverviews blurs Details-page overview text for unwatched episodes.
	BlurUnwatchedEpisodeOverviews *bool `json:"blurUnwatchedEpisodeOverviews,omitempty"`
	// BlurUnwatchedEpisodeOverviewsIncludeCurrent applies overview blurring to the selected/current episode too.
	BlurUnwatchedEpisodeOverviewsIncludeCurrent *bool `json:"blurUnwatchedEpisodeOverviewsIncludeCurrent,omitempty"`
	// AppLanguage overrides the app UI language (ISO 639-1 code, e.g. "en", "fr"). Empty = use device locale.
	AppLanguage string `json:"appLanguage,omitempty"`
	// Appearance controls app-wide visual accessibility and theming preferences.
	Appearance AppearanceSettings `json:"appearance,omitempty"`
}

// AddMissingSystemNavigationTabs appends tabs that became configurable after
// the original navigation visibility setting shipped. It only changes non-empty
// lists; empty lists keep their existing "use defaults" behavior.
func AddMissingSystemNavigationTabs(tabs []string) ([]string, bool) {
	if len(tabs) == 0 {
		return tabs, false
	}

	existing := make(map[string]struct{}, len(tabs))
	for _, tab := range tabs {
		existing[tab] = struct{}{}
	}

	changed := false
	for _, tab := range []string{"settings", "admin"} {
		if _, ok := existing[tab]; !ok {
			tabs = append(tabs, tab)
			changed = true
		}
	}

	return tabs, changed
}

// AddMissingWatchlistNavigationTab enables the newly introduced Watchlist item
// once for existing explicit visibility lists; its migration marker preserves
// later user choices to hide it.
func AddMissingWatchlistNavigationTab(tabs []string) ([]string, bool) {
	if len(tabs) == 0 {
		return tabs, false
	}
	for _, tab := range tabs {
		if tab == "watchlist" {
			return tabs, false
		}
	}
	return append(tabs, "watchlist"), true
}

// AddMissingSportsNavigationTab enables Sports once without overriding later visibility choices.
func AddMissingSportsNavigationTab(tabs []string) ([]string, bool) {
	if len(tabs) == 0 {
		return tabs, false
	}
	for _, tab := range tabs {
		if tab == "sports" {
			return tabs, false
		}
	}
	return append(tabs, "sports"), true
}

// AppearanceSettings controls app-wide visual accessibility and theming preferences.
type AppearanceSettings = config.AppearanceSettings

// LiveTVSettings contains per-user Live TV preferences.
type LiveTVSettings struct {
	HiddenChannels     []string `json:"hiddenChannels"`     // Channel IDs that are hidden
	FavoriteChannels   []string `json:"favoriteChannels"`   // Channel IDs that are favorited
	SelectedCategories []string `json:"selectedCategories"` // Selected category filters
	// Per-profile IPTV source override (nil = use global)
	Mode                    *string              `json:"mode,omitempty"`
	PlaylistURL             *string              `json:"playlistUrl,omitempty"`
	HDHomeRunHost           *string              `json:"hdhomerunHost,omitempty"`
	HDHomeRunGuideEmail     *string              `json:"hdhomerunGuideEmail,omitempty"`
	HDHomeRunGuideDeviceIDs *string              `json:"hdhomerunGuideDeviceIds,omitempty"`
	ManifestURL             *string              `json:"manifestUrl,omitempty"`
	ProxyURL                *string              `json:"proxyUrl,omitempty"`
	Sources                 []LivePlaylistSource `json:"sources,omitempty"`
	PlaylistSources         []LivePlaylistSource `json:"playlistSources,omitempty"`
	SourcesOverride         *bool                `json:"sourcesOverride,omitempty"`
	XtreamHost              *string              `json:"xtreamHost,omitempty"`
	XtreamUsername          *string              `json:"xtreamUsername,omitempty"`
	XtreamPassword          *string              `json:"xtreamPassword,omitempty"`
	StalkerPortalURL        *string              `json:"stalkerPortalUrl,omitempty"`
	StalkerMAC              *string              `json:"stalkerMac,omitempty"`
	StalkerSerialNumber     *string              `json:"stalkerSerialNumber,omitempty"`
	StalkerDeviceID         *string              `json:"stalkerDeviceId,omitempty"`
	StalkerDeviceID2        *string              `json:"stalkerDeviceId2,omitempty"`
	StalkerSignature        *string              `json:"stalkerSignature,omitempty"`
	StalkerModel            *string              `json:"stalkerModel,omitempty"`
	MaxStreams              *int                 `json:"maxStreams,omitempty"`
	// Per-profile tuning overrides (nil = use global)
	PlaylistCacheTTLHours *int    `json:"playlistCacheTtlHours,omitempty"`
	ProbeSizeMB           *int    `json:"probeSizeMb,omitempty"`
	AnalyzeDurationSec    *int    `json:"analyzeDurationSec,omitempty"`
	LowLatency            *bool   `json:"lowLatency,omitempty"`
	StreamFormat          *string `json:"streamFormat,omitempty"`
	// Per-profile filtering overrides (nil = use global)
	Filtering *LiveTVFilterOverrides `json:"filtering,omitempty"`
	// Per-profile EPG overrides (nil = use global)
	EPG *EPGOverrides `json:"epg,omitempty"`
}

// LivePlaylistSource represents a named M3U playlist source.
type LivePlaylistSource struct {
	ID                      string                 `json:"id"`
	Name                    string                 `json:"name"`
	Mode                    string                 `json:"mode,omitempty"`
	PlaylistURL             string                 `json:"playlistUrl"`
	HDHomeRunHost           string                 `json:"hdhomerunHost,omitempty"`
	HDHomeRunGuideEmail     string                 `json:"hdhomerunGuideEmail,omitempty"`
	HDHomeRunGuideDeviceIDs string                 `json:"hdhomerunGuideDeviceIds,omitempty"`
	ManifestURL             string                 `json:"manifestUrl,omitempty"` // Stremio addon manifest URL (used when mode is "stremio")
	ProxyURL                string                 `json:"proxyUrl,omitempty"`
	XtreamHost              string                 `json:"xtreamHost,omitempty"`
	XtreamUsername          string                 `json:"xtreamUsername,omitempty"`
	XtreamPassword          string                 `json:"xtreamPassword,omitempty"`
	StalkerPortalURL        string                 `json:"stalkerPortalUrl,omitempty"`
	StalkerMAC              string                 `json:"stalkerMac,omitempty"`
	StalkerSerialNumber     string                 `json:"stalkerSerialNumber,omitempty"`
	StalkerDeviceID         string                 `json:"stalkerDeviceId,omitempty"`
	StalkerDeviceID2        string                 `json:"stalkerDeviceId2,omitempty"`
	StalkerSignature        string                 `json:"stalkerSignature,omitempty"`
	StalkerModel            string                 `json:"stalkerModel,omitempty"`
	MaxStreams              int                    `json:"maxStreams,omitempty"`
	PlaylistCacheTTLHours   int                    `json:"playlistCacheTtlHours,omitempty"`
	ProbeSizeMB             int                    `json:"probeSizeMb,omitempty"`
	AnalyzeDurationSec      int                    `json:"analyzeDurationSec,omitempty"`
	LowLatency              *bool                  `json:"lowLatency,omitempty"`
	StreamFormat            string                 `json:"streamFormat,omitempty"`
	Filtering               *LiveTVFilterOverrides `json:"filtering,omitempty"`
	EnabledCategories       []string               `json:"enabledCategories,omitempty"`
	MaxChannels             *int                   `json:"maxChannels,omitempty"`
	EPG                     *LivePlaylistEPGSource `json:"epg,omitempty"`
	Enabled                 *bool                  `json:"enabled,omitempty"`
}

// LivePlaylistEPGSource contains per-source EPG overrides.
type LivePlaylistEPGSource struct {
	Enabled              *bool   `json:"enabled,omitempty"`
	XmltvUrl             *string `json:"xmltvUrl,omitempty"`
	RefreshIntervalHours *int    `json:"refreshIntervalHours,omitempty"`
	RetentionDays        *int    `json:"retentionDays,omitempty"`
	TimeOffsetMinutes    *int    `json:"timeOffsetMinutes,omitempty"`
}

// LiveTVFilterOverrides contains per-profile channel filtering overrides.
type LiveTVFilterOverrides struct {
	EnabledCategories []string `json:"enabledCategories,omitempty"`
	MaxChannels       *int     `json:"maxChannels,omitempty"`
}

// EPGOverrides contains per-profile EPG overrides.
type EPGOverrides struct {
	Enabled              *bool   `json:"enabled,omitempty"`
	XmltvUrl             *string `json:"xmltvUrl,omitempty"`
	RefreshIntervalHours *int    `json:"refreshIntervalHours,omitempty"`
	RetentionDays        *int    `json:"retentionDays,omitempty"`
	TimeOffsetMinutes    *int    `json:"timeOffsetMinutes,omitempty"`
}

// ResolvedLiveSource holds the resolved IPTV source and tuning configuration
// after merging per-profile overrides with global settings.
type ResolvedLiveSource struct {
	Mode                    string
	PlaylistURL             string
	HDHomeRunHost           string
	ManifestURL             string
	ProxyURL                string
	Sources                 []LivePlaylistSource
	PlaylistSources         []LivePlaylistSource
	XtreamHost              string
	XtreamUsername          string
	XtreamPassword          string
	StalkerPortalURL        string
	StalkerMAC              string
	StalkerSerialNumber     string
	StalkerDeviceID         string
	StalkerDeviceID2        string
	StalkerSignature        string
	StalkerModel            string
	MaxStreams              int
	PlaylistCacheTTLHours   int
	ProbeSizeMB             int
	AnalyzeDurationSec      int
	LowLatency              bool
	StreamFormat            string
	EnabledCategories       []string
	MaxChannels             int
	EPGEnabled              bool
	EPGXmltvUrl             string
	EPGRefreshIntervalHours int
	EPGRetentionDays        int
	EPGTimeOffsetMinutes    int
}
