package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// DefaultRankingCriteria returns the default ranking criteria in their default order.
func DefaultRankingCriteria() []RankingCriterion {
	return []RankingCriterion{
		{ID: RankingServicePriority, Name: "Service Priority", Enabled: true, Order: 0},
		{ID: RankingPreferredTerms, Name: "Preferred Terms", Enabled: true, Order: 1},
		{ID: RankingNonPreferredTerms, Name: "Non-Preferred Terms", Enabled: true, Order: 2},
		{ID: RankingResolution, Name: "Resolution", Enabled: true, Order: 3},
		{ID: RankingLanguage, Name: "Language", Enabled: true, Order: 4},
		{ID: RankingSize, Name: "File Size", Enabled: true, Order: 5},
		{ID: RankingPreferredScraper, Name: "Preferred Scraper", Enabled: false, Order: 6},
	}
}

// DefaultSettings returns sane defaults for a fresh install.
func DefaultSettings() Settings {
	sabnzbdEnabled := false
	return Settings{
		Server:        ServerSettings{Host: "0.0.0.0", Port: 7777, LANDiscoveryEnabled: true},
		Security:      SecuritySettings{EnforceProfilePins: false, ProfileUnlockTTLHours: DefaultProfileUnlockTTLHours},
		Usenet:        []UsenetSettings{},
		UsenetEngines: DefaultUsenetEngineSettings(),
		UsenetPool:    UsenetPoolSettings{LoadMode: UsenetLoadModeFill},
		Indexers:      []IndexerConfig{},
		TorrentScrapers: []TorrentScraperConfig{
			{Name: "Torrentio", Type: "torrentio", Enabled: true, Options: "sort=qualitysize|qualityfilter=480p,scr,cam"},
		},
		Metadata:  MetadataSettings{TVDBAPIKey: "", TMDBAPIKey: "", Language: []string{"eng"}, PrimaryLanguage: "eng", AllowAdultSearch: false},
		Cache:     CacheSettings{Directory: "cache", MetadataTTLHours: 24},
		WebDAV:    WebDAVSettings{Enabled: true, Prefix: "/webdav", Username: "novastream", Password: ""},
		Database:  DatabaseSettings{Path: "cache/queue.db"},
		Streaming: StreamingSettings{MaxDownloadWorkers: 15, MaxCacheSizeMB: 100, ServiceMode: StreamingServiceModeHybrid, ResolveFirstReadySource: true, SearchMode: SearchModeAccurate, DebridProviders: []DebridProviderSettings{}, UsenetResolutionTimeoutSec: 0, UsenetPreflightProbeSec: 5, IndexerTimeoutSec: 5, HealthCheckTimeoutSec: 15, MaxAlternateTitleSearches: 1, MaxDailyUsenetQueries: 5, ResolutionSettleWindowMs: 250, ResolutionEndRaceEarly: true},
		Import:    ImportSettings{QueueProcessingIntervalSeconds: 1, RarMaxWorkers: 40, RarMaxCacheSizeMB: 128, RarEnableMemoryPreload: false, RarMaxMemoryGB: 8, UsenetMaxConcurrentFileParsers: 16, UsenetParserShareDivisor: 4},
		SABnzbd:   SABnzbdSettings{Enabled: &sabnzbdEnabled, FallbackHost: "", FallbackAPIKey: ""},
		AltMount:  nil,
		Transmux:  TransmuxSettings{Enabled: true, FFmpegPath: "ffmpeg", FFprobePath: "ffprobe", HLSTempDirectory: "/tmp/novastream-hls", HardwareAcceleration: "auto", AvoidVideoTranscoding: true},
		Playback:  PlaybackSettings{PreferredPlayer: "native", PreferredAudioLanguage: "eng", PauseWhenAppInactive: false, UseLoadingScreen: false, SubtitleSize: 1.0, SubtitleUseCropDetectPosition: false, SubtitleColor: "#FFFFFF", SubtitleOpacity: 1.0, SubtitleBold: false, SubtitleOutlineEnabled: false, SubtitleOutlineColor: "#000000", SubtitleOutlineWeight: 0.35, SubtitleBackgroundEnabled: true, SubtitleBackgroundColor: "#000000", SubtitleBackgroundOpacity: 0.6, SeekForwardSeconds: 30, SeekBackwardSeconds: 10, DisablePrequeue: true, PrerollMode: "artwork", PrerollMediaScope: "all", StreamMigrationEnabled: true, CreditsDetectionEnabled: false, MatchFrameRate: false, LiveClosedCaptionExtraction: true, Thumbnails: PlaybackThumbnailSettings{Enabled: false, Workers: 1}},
		Live:      LiveSettings{Mode: "m3u", PlaylistURL: "", MaxStreams: 0, PlaylistCacheTTLHours: 24, EPG: EPGSettings{RefreshIntervalHours: 12, RetentionDays: 7}, RecordingStorage: RecordingStorageSettings{DefaultKeep: RecordingKeepSetting{Mode: "all"}}},
		Sports:    SportsSettings{EnabledLeagues: append([]string(nil), defaultEnabledLeagueIDs...)},
		HomeShelves: HomeShelvesSettings{
			Shelves:                      DefaultHomeShelfConfigs(),
			ExploreCardPosition:          ExploreCardPositionEnd,
			ItemCap:                      20,
			HomeShelfFocusModel:          "left",
			PopularOnServerWindowDays:    90,
			RecentlyWatchedCapPerProfile: 3,
			HomeShelfScale:               1.0,
			HomeHeroScale:                1.0,
		},
		Filtering: FilterSettings{
			MaxSizeMovieGB:                         0,                       // 0 means no limit
			MaxSizeEpisodeGB:                       0,                       // 0 means no limit
			HDRDVPolicy:                            HDRDVPolicyIncludeHDRDV, // "hdr_dv" = allow all content (no HDR/DV filtering)
			ServicePriority:                        StreamingServicePriorityNone,
			UnknownTrackPolicy:                     UnknownTrackPolicyNone,
			AdaptivePlaybackEnabled:                true,
			AdaptiveTargetBufferFactor:             0.7,
			RealDebridRestrictedTermsFilterEnabled: true,
		},
		AnimeFiltering: AnimeFilteringSettings{},
		JellyfinBridge: JellyfinBridgeSettings{
			Port:                    8096,
			ServerName:              "mediastorm",
			PlaybackInfoWaitSeconds: 20,
			UDPDiscovery:            true,
			QuickConnect:            true,
			CopyHEVC:                true,
			CopyHDR:                 true,
			CopyDolbyVision:         true,
			AvoidVideoTranscoding:   PreferenceInherit,
			ReleaseVersions:         15,
			DisableVideoTranscoding: TranscodingInherit,
			DisableAudioTranscoding: TranscodingInherit,
		},
		UI: UISettings{
			LoadingAnimationEnabled:                   true,
			NavigationTabVisibilityIncludesSystemTabs: true,
			NavigationTabVisibilityIncludesWatchlist:  true,
			NavigationTabVisibilityIncludesSports:     true,
		},
		Display: DisplaySettings{
			BadgeVisibility:                        []string{"watchProgress"},
			NavigationTabVisibility:                []string{"home", "watchlist", "search", "lists", "profiles", "settings"},
			WatchStateIconStyle:                    "colored",
			IncludeUnreleasedMoviesInLists:         true,
			IncludeUnreleasedShowsInLists:          true,
			IncludeUnreleasedMoviesInSearch:        true,
			IncludeUnreleasedShowsInSearch:         true,
			CleanPosters:                           true,
			AlwaysShowProfileSelector:              true,
			ShowStreamSourceInfo:                   true,
			EnableAnimations:                       true,
			EnableHeroArtPanning:                   true,
			EnableHeroArtRotation:                  true,
			DisableTVHomeCardDimming:               true,
			SimpleModeHomeShelves:                  DefaultSimpleModeHomeShelfIDs(),
			ShowSeriesBackdropForMissingEpisodeArt: true,
			BlurUnwatchedEpisodeThumbnails:         true,
			BlurUnwatchedEpisodeOverviews:          true,
			Appearance: AppearanceSettings{
				FontScale:    floatPtr(1.0),
				ButtonStyle:  "soft",
				ButtonRadius: "rounded",
			},
		},
		Subtitles: SubtitleSettings{
			OpenSubtitlesUsername: "",
			OpenSubtitlesPassword: "",
			SubDLAPIKey:           "",
			SubSourceAPIKey:       "",
			EnableTranslatedSubs:  true,
		},
		MDBList: MDBListSettings{
			APIKey:         "",
			Enabled:        false,
			EnabledRatings: []string{"imdb", "tomatoes", "audience"}, // Default to IMDB and Rotten Tomatoes
		},
		Trakt: TraktSettings{},
		Simkl: SimklSettings{},
		Scrob: ScrobSettings{},
		Plex:  PlexSettings{},
		Log: LogConfig{
			File:       "cache/logs/backend.log",
			Level:      "info",
			MaxSize:    50,   // 50 MB per file
			MaxBackups: 3,    // keep 3 old files
			MaxAge:     7,    // 7 days
			Compress:   true, // compress old files
		},
		ScheduledTasks: ScheduledTasksSettings{
			Tasks:                []ScheduledTask{},
			CheckIntervalSeconds: 60, // Check every 60 seconds
		},
		Network: NetworkSettings{
			HomeWifiSSID:     "",
			HomeBackendUrl:   "",
			RemoteBackendUrl: "",
		},
		QualityPresets: QualityPresetsSettings{AllowRequestOverride: true},
		Ranking: RankingSettings{
			Criteria: DefaultRankingCriteria(),
		},
		BackupRetention: BackupRetentionSettings{
			RetentionDays:  30, // Delete backups older than 30 days
			RetentionCount: 10, // Keep at most 10 backups
		},
	}
}

func DefaultUsenetEngineSettings() []UsenetEngineSettings {
	return []UsenetEngineSettings{
		{Name: "AltMount", Type: "altmount", Enabled: false, APIPath: "/sabnzbd/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
		{Name: "NZBDav", Type: "nzbdav", Enabled: false, APIPath: "/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
		{Name: "NZBDavEx", Type: "nzbdavex", Enabled: false, APIPath: "/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
		{Name: "Decypharr", Type: "decypharr", Enabled: false, APIPath: "/sabnzbd/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
	}
}

func backfillUsenetEngineDefaults(existing []UsenetEngineSettings) []UsenetEngineSettings {
	defaults := DefaultUsenetEngineSettings()
	if len(existing) == 0 {
		return defaults
	}
	seen := make(map[string]bool, len(existing))
	for i := range existing {
		key := strings.ToLower(strings.TrimSpace(existing[i].Type))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(existing[i].Name))
		}
		if key != "" {
			seen[key] = true
		}
		if strings.TrimSpace(existing[i].APIPath) == "" {
			if existing[i].Type == "" {
				existing[i].APIPath = "/api"
			} else if strings.EqualFold(strings.TrimSpace(existing[i].Type), "altmount") || strings.EqualFold(strings.TrimSpace(existing[i].Type), "decypharr") {
				existing[i].APIPath = "/sabnzbd/api"
			} else if strings.EqualFold(strings.TrimSpace(existing[i].Type), "mediastorm") {
				existing[i].APIPath = "/internal/usenet-engine/api"
			} else {
				existing[i].APIPath = "/api"
			}
		}
	}
	for _, def := range defaults {
		key := strings.ToLower(strings.TrimSpace(def.Type))
		if !seen[key] {
			existing = append(existing, def)
		}
	}
	return existing
}

// Manager loads and persists settings to a JSON file.
type Manager struct {
	path   string
	cache  settingsCache
	saveMu sync.Mutex // serialises Save/Update so writers never interleave
	// stealthLastGood is the last successfully loaded settings, used only to
	// keep stealth routing fail-closed when a later Load fails (see
	// StealthProxyForIndexer).
	stealthMu       sync.Mutex
	stealthLastGood *Settings
}

func NewManager(configPath string) *Manager {
	return &Manager{path: configPath}
}

// ConfigPath returns the settings file used by this manager.
func (m *Manager) ConfigPath() string {
	return m.path
}

// GetConfig returns the current configuration (for compatibility with altmount packages)
func (m *Manager) GetConfig() (*AltMountConfig, error) {
	settings, err := m.Load()
	if err != nil {
		return nil, err
	}

	return &AltMountConfig{
		RClone: RCloneConfig{
			Password: "",
			Salt:     "",
		},
		Streaming: StreamingConfig{
			MaxDownloadWorkers: settings.Streaming.MaxDownloadWorkers,
			MaxCacheSizeMB:     settings.Streaming.MaxCacheSizeMB,
		},
		Import: ImportConfig{
			QueueProcessingIntervalSeconds: settings.Import.QueueProcessingIntervalSeconds,
			RarMaxWorkers:                  settings.Import.RarMaxWorkers,
			RarMaxCacheSizeMB:              settings.Import.RarMaxCacheSizeMB,
			UsenetMaxConcurrentFileParsers: settings.Import.UsenetMaxConcurrentFileParsers,
			UsenetParserShareDivisor:       settings.Import.UsenetParserShareDivisor,
		},
		SABnzbd: SABnzbdConfig{
			Enabled:        settings.SABnzbd.Enabled,
			FallbackHost:   settings.SABnzbd.FallbackHost,
			FallbackAPIKey: settings.SABnzbd.FallbackAPIKey,
		},
		WebDAV: WebDAVConfig{
			Prefix:   settings.WebDAV.Prefix,
			User:     settings.WebDAV.Username,
			Password: settings.WebDAV.Password,
		},
	}, nil
}

// EnsureDir ensures parent directory exists.
func (m *Manager) EnsureDir() error {
	dir := filepath.Dir(m.path)
	if dir == "." || dir == "" {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}
