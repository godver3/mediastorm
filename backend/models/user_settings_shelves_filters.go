package models

import (
	"novastream/config"
)

// ResolveLiveSource merges per-profile IPTV overrides with global settings.
// Profile-level pointer fields take precedence when non-nil; otherwise global values are used.
func ResolveLiveSource(profile *LiveTVSettings, global *ResolvedLiveSource) ResolvedLiveSource {
	r := *global
	if profile == nil {
		return r
	}
	if profile.Mode != nil {
		r.Mode = *profile.Mode
	}
	if profile.PlaylistURL != nil {
		r.PlaylistURL = *profile.PlaylistURL
	}
	if profile.HDHomeRunHost != nil {
		r.HDHomeRunHost = *profile.HDHomeRunHost
	}
	if profile.ManifestURL != nil {
		r.ManifestURL = *profile.ManifestURL
	}
	if profile.ProxyURL != nil {
		r.ProxyURL = *profile.ProxyURL
	}
	if profile.SourcesOverride != nil && *profile.SourcesOverride {
		r.Sources = append([]LivePlaylistSource(nil), profile.Sources...)
		r.PlaylistSources = append([]LivePlaylistSource(nil), profile.PlaylistSources...)
	} else if len(profile.Sources) > 0 {
		r.Sources = append([]LivePlaylistSource(nil), profile.Sources...)
	} else if len(profile.PlaylistSources) > 0 {
		r.PlaylistSources = append([]LivePlaylistSource(nil), profile.PlaylistSources...)
	}
	if profile.XtreamHost != nil {
		r.XtreamHost = *profile.XtreamHost
	}
	if profile.XtreamUsername != nil {
		r.XtreamUsername = *profile.XtreamUsername
	}
	if profile.XtreamPassword != nil {
		r.XtreamPassword = *profile.XtreamPassword
	}
	if profile.StalkerPortalURL != nil {
		r.StalkerPortalURL = *profile.StalkerPortalURL
	}
	if profile.StalkerMAC != nil {
		r.StalkerMAC = *profile.StalkerMAC
	}
	if profile.StalkerSerialNumber != nil {
		r.StalkerSerialNumber = *profile.StalkerSerialNumber
	}
	if profile.StalkerDeviceID != nil {
		r.StalkerDeviceID = *profile.StalkerDeviceID
	}
	if profile.StalkerDeviceID2 != nil {
		r.StalkerDeviceID2 = *profile.StalkerDeviceID2
	}
	if profile.StalkerSignature != nil {
		r.StalkerSignature = *profile.StalkerSignature
	}
	if profile.StalkerModel != nil {
		r.StalkerModel = *profile.StalkerModel
	}
	if profile.MaxStreams != nil {
		r.MaxStreams = *profile.MaxStreams
	}
	if profile.PlaylistCacheTTLHours != nil {
		r.PlaylistCacheTTLHours = *profile.PlaylistCacheTTLHours
	}
	if profile.ProbeSizeMB != nil {
		r.ProbeSizeMB = *profile.ProbeSizeMB
	}
	if profile.AnalyzeDurationSec != nil {
		r.AnalyzeDurationSec = *profile.AnalyzeDurationSec
	}
	if profile.LowLatency != nil {
		r.LowLatency = *profile.LowLatency
	}
	if profile.StreamFormat != nil {
		r.StreamFormat = *profile.StreamFormat
	}
	if profile.Filtering != nil {
		if profile.Filtering.EnabledCategories != nil {
			r.EnabledCategories = profile.Filtering.EnabledCategories
		}
		if profile.Filtering.MaxChannels != nil {
			r.MaxChannels = *profile.Filtering.MaxChannels
		}
	}
	if profile.EPG != nil {
		if profile.EPG.Enabled != nil {
			r.EPGEnabled = *profile.EPG.Enabled
		}
		if profile.EPG.XmltvUrl != nil {
			r.EPGXmltvUrl = *profile.EPG.XmltvUrl
		}
		if profile.EPG.RefreshIntervalHours != nil {
			r.EPGRefreshIntervalHours = *profile.EPG.RefreshIntervalHours
		}
		if profile.EPG.RetentionDays != nil {
			r.EPGRetentionDays = *profile.EPG.RetentionDays
		}
		if profile.EPG.TimeOffsetMinutes != nil {
			r.EPGTimeOffsetMinutes = *profile.EPG.TimeOffsetMinutes
		}
	}
	return r
}

// PlaybackSettings controls how the client should launch resolved streams.
type PlaybackSettings struct {
	PreferredPlayer               string    `json:"preferredPlayer"`
	PreferredAudioLanguage        string    `json:"preferredAudioLanguage,omitempty"`
	PreferredSubtitleLanguage     string    `json:"preferredSubtitleLanguage,omitempty"`
	AllowedTrackLanguages         *[]string `json:"allowedTrackLanguages,omitempty"`
	PreferredSubtitleMode         string    `json:"preferredSubtitleMode,omitempty"`
	PauseWhenAppInactive          *bool     `json:"pauseWhenAppInactive,omitempty"`
	UseLoadingScreen              *bool     `json:"useLoadingScreen,omitempty"`
	SubtitleSize                  float64   `json:"subtitleSize,omitempty"`                        // Scaling factor for subtitle size (1.0 = default)
	SubtitleUseCropDetectPosition *bool     `json:"subtitleUseCropDetectPosition,omitempty"`       // Use detected video letterbox bars for subtitle placement
	SubtitleColor                 string    `json:"subtitleColor,omitempty"`                       // Text color as #RRGGBB
	SubtitleOpacity               *float64  `json:"subtitleOpacity,omitempty"`                     // Text opacity (0.0-1.0)
	SubtitleFont                  *string   `json:"subtitleFont,omitempty"`                        // SRT/VTT subtitle font family
	SubtitleBold                  *bool     `json:"subtitleBold,omitempty"`                        // Render SRT/VTT subtitle text in bold
	SubtitleOutlineEnabled        *bool     `json:"subtitleOutlineEnabled,omitempty"`              // Show text outline around subtitles
	SubtitleOutlineColor          string    `json:"subtitleOutlineColor,omitempty"`                // Outline color as #RRGGBB
	SubtitleOutlineWeight         *float64  `json:"subtitleOutlineWeight,omitempty"`               // Outline weight (0.0-1.0)
	SubtitleBackgroundEnabled     *bool     `json:"subtitleBackgroundEnabled,omitempty"`           // Show subtitle background box
	SubtitleBackgroundColor       string    `json:"subtitleBackgroundColor,omitempty"`             // Background color as #RRGGBB
	SubtitleBackgroundOpacity     *float64  `json:"subtitleBackgroundOpacity,omitempty"`           // Background opacity (0.0-1.0)
	SeekForwardSeconds            int       `json:"seekForwardSeconds,omitempty"`                  // Seconds to skip forward (default 30)
	SeekBackwardSeconds           int       `json:"seekBackwardSeconds,omitempty"`                 // Seconds to skip backward (default 10)
	ForceAACTranscoding           *bool     `json:"forceAacTranscoding,omitempty"`                 // Force AC3/EAC3/DTS audio to AAC
	AutoPlayTrailersTV            *bool     `json:"autoPlayTrailersTV,omitempty"`                  // Auto-play trailers on TV details pages
	RewindOnResumeFromPause       *int      `json:"rewindOnResumeFromPause,omitempty"`             // Seconds to rewind when unpausing (default 0)
	RewindOnPlaybackStart         *int      `json:"rewindOnPlaybackStart,omitempty"`               // Seconds to rewind when resuming from saved progress (default 0)
	DisablePrequeue               *bool     `json:"disablePrequeue,omitempty"`                     // Disable automatic stream pre-loading
	PrerollMode                   string    `json:"prerollMode,omitempty"`                         // Empty inherits; disabled, artwork, default, or custom override
	PrerollAssetID                string    `json:"prerollAssetId,omitempty"`                      // Content hash used when prerollMode is custom
	PrerollMediaScope             string    `json:"prerollMediaScope,omitempty"`                   // Empty inherits; all, movies, or tv
	PrerollSkipIfPrequeueReady    *bool     `json:"prerollSkipIfPrequeueReady,omitempty"`          // Skip pre-roll when a prepared stream is already ready
	StreamMigrationEnabled        *bool     `json:"streamMigrationEnabled,omitempty"`              // Switch to the next ranked stream when native playback cannot sustain the current stream
	IgnoreDVCompatibilityCheck    *bool     `json:"ignoreDolbyVisionCompatibilityCheck,omitempty"` // Skip Android display DV capability check before playback
	CreditsDetectionEnabled       *bool     `json:"creditsDetectionEnabled,omitempty"`             // Enable on-device credits detection/OCR during playback
	IntroAutoSkip                 *bool     `json:"introAutoSkip,omitempty"`                       // Automatically skip known intro segments
	RecapAutoSkip                 *bool     `json:"recapAutoSkip,omitempty"`                       // Automatically skip known recap segments
	CreditsAutoSkip               *bool     `json:"creditsAutoSkip,omitempty"`                     // Automatically play the next episode after credits are detected
	CommercialAutoSkip            *bool     `json:"commercialAutoSkip,omitempty"`                  // Automatically skip a recording's commercial breaks (comskip)
	ScrobbleStartDelaySeconds     *int      `json:"scrobbleStartDelaySeconds,omitempty"`           // Active playback time before real-time scrobble events begin
	WatchlistAutoRemoveMovies     string    `json:"watchlistAutoRemoveMovies,omitempty"`           // Empty inherits; off, watched, or started
	WatchlistAutoRemoveShows      string    `json:"watchlistAutoRemoveShows,omitempty"`            // Empty inherits; off, watched, or started
	CreditsDetection              bool      `json:"creditsDetection,omitempty"`                    // Legacy name for creditsAutoSkip
	MatchFrameRate                *bool     `json:"matchFrameRate,omitempty"`                      // Request TV display refresh rate matching during playback
	LiveClosedCaptionExtraction   *bool     `json:"liveClosedCaptionExtraction,omitempty"`         // Extract EIA-608 closed captions from live TV (server-side)
	MaxConcurrentStreams          *int      `json:"maxConcurrentStreams,omitempty"`                // Per-profile concurrent stream limit (nil = use account limit)
	MaxResultsPerResolution       *int      `json:"maxResultsPerResolution,omitempty"`             // Maximum number of results per resolution tier (0 = no limit)
}

// ShelfConfig represents a configurable home screen shelf.
type ShelfConfig = config.ShelfConfig

// CollectionHubLink represents a configurable card in a collection hub shelf.
type CollectionHubLink = config.CollectionHubLink

// StreamingServiceLink represents a configurable streaming service card on the home screen.
type StreamingServiceLink = config.StreamingServiceLink

// StreamingServiceListLink represents a source list behind a streaming service card.
type StreamingServiceListLink = config.StreamingServiceListLink

// HomeShelvesSettings controls which shelves appear on the home screen and their order.
type HomeShelvesSettings struct {
	Views                           map[string]config.HomeViewSettings `json:"views,omitempty"`
	Shelves                         []ShelfConfig                      `json:"shelves"`
	ExploreCardPosition             string                             `json:"exploreCardPosition,omitempty"`             // "front" or "end" (default)
	ItemCap                         int                                `json:"itemCap,omitempty"`                         // Max items shown per home shelf before Explore card (default 20)
	ExcludeUpcomingFromContinue     *bool                              `json:"excludeUpcomingFromContinue,omitempty"`     // Move unreleased next-up episodes out of Continue Watching
	HomeShelfFocusModel             string                             `json:"homeShelfFocusModel,omitempty"`             // "left" (default), "center", or "right"
	MobileTopShelfMode              string                             `json:"mobileTopShelfMode,omitempty"`              // "default", "disabled", or "shelf"
	MobileTopShelfSourceID          string                             `json:"mobileTopShelfSourceId,omitempty"`          // Shelf ID used when mobileTopShelfMode is "shelf"
	TVTopShelfMode                  string                             `json:"tvTopShelfMode,omitempty"`                  // "default", "disabled", or "shelf"
	TVTopShelfSourceID              string                             `json:"tvTopShelfSourceId,omitempty"`              // Shelf ID used when tvTopShelfMode is "shelf"
	DisableTvLandscapeCardExpansion *bool                              `json:"disableTvLandscapeCardExpansion,omitempty"` // Keep TV shelf cards in portrait when focused
	HomeShelfScale                  *float64                           `json:"homeShelfScale,omitempty"`                  // TV home shelf/card scale, 0.5-1.0 (default 1.0)
	HomeHeroScale                   *float64                           `json:"homeHeroScale,omitempty"`                   // TV upper hero/art scale, 0.5-1.0 (default 1.0)
}

// DefaultSimpleModeHomeShelfIDs is the built-in M.O.M. Mode™ home shelf order.
func DefaultSimpleModeHomeShelfIDs() []string {
	return []string{"top-ten", "continue-watching", "watch-something", "trending-movies", "trending-tv"}
}

// HDRDVPolicy determines what HDR/DV content to exclude from search results.
type HDRDVPolicy string

const (
	// HDRDVPolicyNoExclusion excludes all HDR/DV content - only SDR allowed
	HDRDVPolicyNoExclusion HDRDVPolicy = "none"
	// HDRDVPolicyIncludeHDR allows HDR and DV profile 7/8 (DV profile 5 rejected at probe time)
	HDRDVPolicyIncludeHDR HDRDVPolicy = "hdr"
	// HDRDVPolicyIncludeHDRDV allows all content including all DV profiles - no filtering
	HDRDVPolicyIncludeHDRDV HDRDVPolicy = "hdr_dv"
)

// FilterSettings controls content filtering preferences.
// Pointer types with omitempty allow distinguishing between "not set" (nil) and "set to zero/false".
type FilterSettings struct {
	MaxSizeMovieGB                         *float64        `json:"maxSizeMovieGb,omitempty"`
	MaxSizeEpisodeGB                       *float64        `json:"maxSizeEpisodeGb,omitempty"`
	MaxResolution                          *string         `json:"maxResolution,omitempty"` // Maximum resolution (e.g., "720p", "1080p", "2160p", empty = no limit)
	HDRDVPolicy                            HDRDVPolicy     `json:"hdrDvPolicy,omitempty"`   // HDR/DV inclusion policy: "none" (no exclusion), "hdr" (include HDR + DV 7/8), "hdr_dv" (include all HDR/DV)
	RequiredTerms                          []string        `json:"requiredTerms"`           // Terms where at least one must match for a result to be kept. Non-nil empty slice explicitly clears the inherited value.
	FilterOutTerms                         []string        `json:"filterOutTerms"`          // Terms to filter out from results (case-insensitive match in title). Non-nil empty slice explicitly clears the inherited value.
	PreferredTerms                         []string        `json:"preferredTerms"`          // Terms to prioritize in results (case-insensitive match in title). Non-nil empty slice explicitly clears the inherited value.
	NonPreferredTerms                      []string        `json:"nonPreferredTerms"`       // Terms to derank in results (case-insensitive match in title, ranked lower but not removed). Non-nil empty slice explicitly clears the inherited value.
	DownloadPreferredTerms                 []string        `json:"downloadPreferredTerms"`  // Terms to strongly prioritize only for download/prequeue selection. Non-nil empty slice explicitly clears the inherited value.
	PreferredScraper                       *string         `json:"preferredScraper,omitempty"`
	ServicePriority                        *string         `json:"servicePriority,omitempty"`
	UnknownTrackPolicy                     string          `json:"unknownTrackPolicy,omitempty"`
	AdaptivePlaybackEnabled                *bool           `json:"adaptivePlaybackEnabled,omitempty"`
	AdaptiveTargetBufferFactor             *float64        `json:"adaptiveTargetBufferFactor,omitempty"`
	RealDebridRestrictedTermsFilterEnabled *bool           `json:"realDebridRestrictedTermsFilterEnabled,omitempty"`
	SplitByService                         *bool           `json:"splitByService,omitempty"`
	Debrid                                 *FilterSettings `json:"debrid,omitempty"`
	Usenet                                 *FilterSettings `json:"usenet,omitempty"`
}

// AnimeFilteringSettings controls anime-specific language preferences (per-user overrides).
type AnimeFilteringSettings struct {
	AnimeLanguageEnabled   *bool   `json:"animeLanguageEnabled,omitempty"`   // When enabled, boost preferred language and derank others for anime content
	AnimePreferredLanguage *string `json:"animePreferredLanguage,omitempty"` // ISO 639-2/B code for preferred anime language
}

// DefaultUserSettings returns the default settings for a new user.
func DefaultUserSettings() UserSettings {
	return UserSettings{
		Playback: PlaybackSettings{
			PreferredPlayer:               "native",
			PreferredAudioLanguage:        "eng",
			PauseWhenAppInactive:          BoolPtr(false),
			UseLoadingScreen:              BoolPtr(false),
			SubtitleSize:                  1.0,
			SubtitleUseCropDetectPosition: BoolPtr(false),
			SubtitleColor:                 "#FFFFFF",
			SubtitleOpacity:               FloatPtr(1.0),
			SubtitleBold:                  BoolPtr(false),
			SubtitleOutlineEnabled:        BoolPtr(false),
			SubtitleOutlineColor:          "#000000",
			SubtitleOutlineWeight:         FloatPtr(0.35),
			SubtitleBackgroundEnabled:     BoolPtr(true),
			SubtitleBackgroundColor:       "#000000",
			SubtitleBackgroundOpacity:     FloatPtr(0.6),
			SeekForwardSeconds:            30,
			SeekBackwardSeconds:           10,
			SubtitleFont:                  StringPtr(""),
			ForceAACTranscoding:           BoolPtr(false),
			AutoPlayTrailersTV:            BoolPtr(false),
			RewindOnResumeFromPause:       IntPtr(0),
			RewindOnPlaybackStart:         IntPtr(0),
			DisablePrequeue:               BoolPtr(true),
			PrerollMode:                   "artwork",
			PrerollMediaScope:             "all",
			IntroAutoSkip:                 BoolPtr(false),
			RecapAutoSkip:                 BoolPtr(false),
			CreditsAutoSkip:               BoolPtr(false),
			CommercialAutoSkip:            BoolPtr(false),
			StreamMigrationEnabled:        BoolPtr(true),
			IgnoreDVCompatibilityCheck:    BoolPtr(false),
			CreditsDetectionEnabled:       BoolPtr(false),
			MatchFrameRate:                BoolPtr(false),
			LiveClosedCaptionExtraction:   BoolPtr(true),
		},
		HomeShelves: HomeShelvesSettings{
			Shelves:                         DefaultHomeShelfConfigs(),
			ExploreCardPosition:             "end",
			ItemCap:                         20,
			ExcludeUpcomingFromContinue:     BoolPtr(false),
			HomeShelfFocusModel:             "left",
			DisableTvLandscapeCardExpansion: BoolPtr(false),
			HomeShelfScale:                  FloatPtr(1.0),
			HomeHeroScale:                   FloatPtr(1.0),
		},
		Filtering: FilterSettings{
			MaxSizeMovieGB:             FloatPtr(0),
			MaxSizeEpisodeGB:           FloatPtr(0),
			HDRDVPolicy:                HDRDVPolicyNoExclusion,
			AdaptivePlaybackEnabled:    BoolPtr(true),
			AdaptiveTargetBufferFactor: FloatPtr(0.7),
		},
		LiveTV: LiveTVSettings{
			HiddenChannels:     []string{},
			FavoriteChannels:   []string{},
			SelectedCategories: []string{},
		},
		Recordings: RecordingSettings{
			PaddingBeforeSeconds: IntPtr(300),
			PaddingAfterSeconds:  IntPtr(300),
		},
		Display: DisplaySettings{
			BadgeVisibility:                              []string{"watchProgress"},
			NavigationTabVisibility:                      []string{"home", "watchlist", "search", "lists", "profiles", "settings"},
			NavigationTabVisibilityIncludesSystemTabs:    true,
			NavigationTabVisibilityIncludesWatchlist:     true,
			NavigationTabVisibilityIncludesSports:        true,
			WatchStateIconStyle:                          "colored",
			IncludeUnreleasedMoviesInLists:               BoolPtr(true),
			IncludeUnreleasedShowsInLists:                BoolPtr(true),
			IncludeUnreleasedMoviesInSearch:              BoolPtr(true),
			IncludeUnreleasedShowsInSearch:               BoolPtr(true),
			DisableMobileTopCarousel:                     BoolPtr(false),
			ShowStreamSourceInfo:                         BoolPtr(true),
			HideContinueWatchingHeroMetadata:             BoolPtr(false),
			MoveDetailsRatingsToMetadata:                 BoolPtr(false),
			HideDetailsPoster:                            BoolPtr(false),
			ShowDetailsPrequeueFilename:                  BoolPtr(false),
			ShowDetailsSelectedTracks:                    BoolPtr(false),
			HideTVDrawerRail:                             BoolPtr(false),
			SimpleMode:                                   BoolPtr(false),
			SimpleModeHomeShelves:                        StringSlicePtr(DefaultSimpleModeHomeShelfIDs()),
			DisableTVHomeCardDimming:                     BoolPtr(true),
			EnableAnimations:                             BoolPtr(true),
			EnableHeroArtPanning:                         BoolPtr(true),
			EnableHeroArtRotation:                        BoolPtr(true),
			ShowSeriesBackdropForMissingEpisodeArt:       BoolPtr(true),
			BlurUnwatchedEpisodeThumbnails:               BoolPtr(true),
			BlurUnwatchedEpisodeThumbnailsIncludeCurrent: BoolPtr(false),
			BlurUnwatchedEpisodeOverviews:                BoolPtr(true),
			BlurUnwatchedEpisodeOverviewsIncludeCurrent:  BoolPtr(false),
			Appearance: AppearanceSettings{
				FontScale:    FloatPtr(1.0),
				ButtonStyle:  "soft",
				ButtonRadius: "rounded",
			},
		},
		Network: NetworkSettings{
			HomeWifiSSID:     "",
			HomeBackendUrl:   "",
			RemoteBackendUrl: "",
		},
		Calendar: CalendarSettings{
			Watchlist:   BoolPtr(true),
			History:     BoolPtr(true),
			Trending:    BoolPtr(true),
			TopTrending: BoolPtr(true),
			MDBLists:    BoolPtr(true),
		},
	}
}

// DefaultHomeShelfConfigs returns the built-in home shelves of a profile in their default order.
func DefaultHomeShelfConfigs() []ShelfConfig { return config.DefaultProfileHomeShelfConfigs() }

// EnsureDefaultHomeShelves adds any missing built-in shelves while preserving existing custom shelves and ordering.
func EnsureDefaultHomeShelves(shelves []ShelfConfig) ([]ShelfConfig, bool) {
	return config.EnsureProfileHomeShelves(shelves)
}

// MigrateLibraryShelfConfigs converts the legacy local-library shelf shape; see config.MigrateLibraryShelfConfigs.
func MigrateLibraryShelfConfigs(shelves []ShelfConfig) bool {
	return config.MigrateLibraryShelfConfigs(shelves)
}
