package config

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
)

// Load reads settings.json from disk or creates defaults if missing.
func (m *Manager) loadUncached() (Settings, error) {
	if m.path == "" {
		return Settings{}, errors.New("config path not set")
	}
	if _, err := os.Stat(m.path); errors.Is(err, fs.ErrNotExist) {
		// create with defaults
		defaults := DefaultSettings()
		if err := m.Save(defaults); err != nil {
			return Settings{}, err
		}
		return defaults, nil
	}
	f, err := os.Open(m.path)
	if err != nil {
		return Settings{}, err
	}
	defer f.Close()

	// First, try to decode into a raw map to check for old format
	var raw map[string]interface{}
	dec := json.NewDecoder(f)
	if err := dec.Decode(&raw); err != nil {
		return Settings{}, err
	}
	m.migrateDryRunDetailsRaw(raw)

	// Check if usenet is an object (old format) instead of array
	if usenetRaw, ok := raw["usenet"].(map[string]interface{}); ok {
		// Migrate old single usenet config to array format
		if host, _ := usenetRaw["host"].(string); strings.TrimSpace(host) != "" {
			// Convert to array format
			raw["usenet"] = []interface{}{usenetRaw}
			// Add Name field if not present
			if _, hasName := usenetRaw["name"]; !hasName {
				if arr, ok := raw["usenet"].([]interface{}); ok && len(arr) > 0 {
					if obj, ok := arr[0].(map[string]interface{}); ok {
						obj["name"] = "Primary"
					}
				}
			}
			// Add Enabled field if not present
			if _, hasEnabled := usenetRaw["enabled"]; !hasEnabled {
				if arr, ok := raw["usenet"].([]interface{}); ok && len(arr) > 0 {
					if obj, ok := arr[0].(map[string]interface{}); ok {
						obj["enabled"] = true
					}
				}
			}
		} else {
			// Empty config, convert to empty array
			raw["usenet"] = []interface{}{}
		}
	}

	// Ensure UI settings exist with sensible defaults
	if uiRaw, ok := raw["ui"]; ok {
		if uiMap, ok := uiRaw.(map[string]interface{}); ok {
			if _, has := uiMap["loadingAnimationEnabled"]; !has {
				uiMap["loadingAnimationEnabled"] = true
			}
		} else {
			raw["ui"] = map[string]interface{}{"loadingAnimationEnabled": true}
		}
	} else {
		raw["ui"] = map[string]interface{}{"loadingAnimationEnabled": true}
	}

	migrateLiveSourcesRaw(raw)
	migrateNavigationTabVisibilitySystemTabs(raw)
	migrateNavigationTabVisibilityWatchlist(raw)
	migrateNavigationTabVisibilitySports(raw)

	if metadataRaw, ok := raw["metadata"].(map[string]interface{}); ok {
		var migratedPrimary string
		switch lang := metadataRaw["language"].(type) {
		case string:
			trimmed := strings.TrimSpace(lang)
			if trimmed == "" {
				trimmed = "eng"
			}
			metadataRaw["language"] = []interface{}{trimmed}
			migratedPrimary = trimmed
		case []interface{}:
			normalized := make([]interface{}, 0, len(lang))
			seen := map[string]bool{}
			for _, item := range lang {
				value, ok := item.(string)
				if !ok {
					continue
				}
				value = strings.TrimSpace(value)
				if value == "" {
					continue
				}
				key := strings.ToLower(value)
				if seen[key] {
					continue
				}
				seen[key] = true
				normalized = append(normalized, value)
			}
			if len(normalized) == 0 {
				normalized = []interface{}{"eng"}
			}
			metadataRaw["language"] = normalized
			if first, ok := normalized[0].(string); ok {
				migratedPrimary = first
			}
		case nil:
			metadataRaw["language"] = []interface{}{"eng"}
			migratedPrimary = "eng"
		}
		if strings.TrimSpace(migratedPrimary) == "" {
			migratedPrimary = "eng"
		}
		if primary, ok := metadataRaw["primaryLanguage"].(string); !ok || strings.TrimSpace(primary) == "" {
			metadataRaw["primaryLanguage"] = migratedPrimary
		}
	} else {
		raw["metadata"] = map[string]interface{}{"language": []interface{}{"eng"}, "primaryLanguage": "eng"}
	}

	// Apply versioned migrations (settings field relocations)
	MigrateRawSettings(raw)

	// Migrate servicePriority from streaming to filtering (moved to Ranking & Filtering section)
	if streamingRaw, ok := raw["streaming"].(map[string]interface{}); ok {
		if servicePriority, hasPriority := streamingRaw["servicePriority"]; hasPriority {
			// Move it to filtering section
			if filteringRaw, ok := raw["filtering"].(map[string]interface{}); ok {
				if _, alreadySet := filteringRaw["servicePriority"]; !alreadySet {
					filteringRaw["servicePriority"] = servicePriority
				}
			} else {
				raw["filtering"] = map[string]interface{}{"servicePriority": servicePriority}
			}
			// Remove from streaming
			delete(streamingRaw, "servicePriority")
		}
	}

	// Backfill LAN discovery (default on) and security defaults for installs
	// that predate these fields. Explicitly stored values are preserved.
	if serverRaw, ok := raw["server"].(map[string]interface{}); ok {
		if _, has := serverRaw["lanDiscoveryEnabled"]; !has {
			serverRaw["lanDiscoveryEnabled"] = true
		}
	}
	if securityRaw, ok := raw["security"].(map[string]interface{}); ok {
		if _, has := securityRaw["profileUnlockTtlHours"]; !has {
			securityRaw["profileUnlockTtlHours"] = DefaultProfileUnlockTTLHours
		}
	} else {
		raw["security"] = map[string]interface{}{
			"enforceProfilePins":    false,
			"profileUnlockTtlHours": DefaultProfileUnlockTTLHours,
		}
	}

	// The bridge's autoAvoidVideoTranscoding boolean became the
	// avoidVideoTranscoding switch: on inherits the server-wide setting (on by
	// default, as the boolean was), off stays off.
	if bridgeRaw, ok := raw["jellyfinBridge"].(map[string]interface{}); ok {
		if _, has := bridgeRaw["avoidVideoTranscoding"]; !has {
			if old, ok := bridgeRaw["autoAvoidVideoTranscoding"].(bool); ok {
				bridgeRaw["avoidVideoTranscoding"] = string(PreferenceInherit)
				if !old {
					bridgeRaw["avoidVideoTranscoding"] = string(PreferenceOff)
				}
			}
		}
	}
	// Transmux.avoidVideoTranscoding defaults to on; settings saved before it
	// existed would otherwise read it as off.
	if transmuxRaw, ok := raw["transmux"].(map[string]interface{}); ok {
		if _, has := transmuxRaw["avoidVideoTranscoding"]; !has {
			transmuxRaw["avoidVideoTranscoding"] = true
		}
	} else if _, has := raw["transmux"]; !has {
		raw["transmux"] = map[string]interface{}{"avoidVideoTranscoding": true}
	}

	// Backfill Jellyfin bridge defaults for installs that predate the section;
	// toggles that default to on would otherwise read as off.
	bridgeDefaults := map[string]interface{}{
		"port":                    8096,
		"serverName":              "mediastorm",
		"playbackInfoWaitSeconds": 20,
		"udpDiscovery":            true,
		"quickConnect":            true,
		"copyHevc":                true,
		"copyHdr":                 true,
		"copyDolbyVision":         true,
		"avoidVideoTranscoding":   string(PreferenceInherit),
		"releaseVersions":         15,
	}
	if bridgeRaw, ok := raw["jellyfinBridge"].(map[string]interface{}); ok {
		for key, value := range bridgeDefaults {
			if _, has := bridgeRaw[key]; !has {
				bridgeRaw[key] = value
			}
		}
	} else {
		raw["jellyfinBridge"] = bridgeDefaults
	}

	// Backfill the search and resolution race policy defaults for installs that
	// predate these fields. Preserve any explicitly stored values.
	if streamingRaw, ok := raw["streaming"].(map[string]interface{}); ok {
		if _, has := streamingRaw["resolveFirstReadySource"]; !has {
			streamingRaw["resolveFirstReadySource"] = true
		}
		if _, has := streamingRaw["maxAlternateTitleSearches"]; !has {
			streamingRaw["maxAlternateTitleSearches"] = 1
		}
		if _, has := streamingRaw["resolutionSettleWindowMs"]; !has {
			streamingRaw["resolutionSettleWindowMs"] = 250
		}
		if _, has := streamingRaw["resolutionEndRaceEarly"]; !has {
			streamingRaw["resolutionEndRaceEarly"] = true
		}
	} else {
		raw["streaming"] = map[string]interface{}{
			"resolveFirstReadySource":   true,
			"searchMode":                string(SearchModeAccurate),
			"maxAlternateTitleSearches": 1,
			"resolutionSettleWindowMs":  250,
			"resolutionEndRaceEarly":    true,
		}
	}

	// Migrate excludeHdr (bool) to hdrDvPolicy (string enum)
	if filteringRaw, ok := raw["filtering"].(map[string]interface{}); ok {
		if _, exists := filteringRaw["realDebridRestrictedTermsFilterEnabled"]; !exists {
			filteringRaw["realDebridRestrictedTermsFilterEnabled"] = true
		}
		// Only migrate if hdrDvPolicy is not already set
		if _, hasPolicy := filteringRaw["hdrDvPolicy"]; !hasPolicy {
			if excludeHdr, hasExclude := filteringRaw["excludeHdr"]; hasExclude {
				if exclude, ok := excludeHdr.(bool); ok && exclude {
					// excludeHdr: true means exclude all HDR/DV content
					// This maps to NOT having any inclusion policy, but since we now
					// have inclusion policies, we'll need to handle this in the filtering logic
					// For backwards compatibility, we don't have a "exclude all HDR" option,
					// so we'll set it to "none" (no exclusion) and let the user reconfigure
					filteringRaw["hdrDvPolicy"] = "none"
				} else {
					// excludeHdr: false means include HDR content, map to "none" (no exclusion)
					filteringRaw["hdrDvPolicy"] = "none"
				}
				delete(filteringRaw, "excludeHdr")
			}
		}
	} else {
		raw["filtering"] = map[string]interface{}{
			"adaptivePlaybackEnabled":                true,
			"adaptiveTargetBufferFactor":             0.7,
			"realDebridRestrictedTermsFilterEnabled": true,
		}
	}

	// Migrate anime settings from filtering to animeFiltering
	if filteringRaw, ok := raw["filtering"].(map[string]interface{}); ok {
		if _, hasNew := raw["animeFiltering"]; !hasNew {
			animeFiltering := map[string]interface{}{}
			if v, ok := filteringRaw["animeLanguageEnabled"]; ok {
				animeFiltering["animeLanguageEnabled"] = v
				delete(filteringRaw, "animeLanguageEnabled")
			}
			if v, ok := filteringRaw["animePreferredLanguage"]; ok {
				animeFiltering["animePreferredLanguage"] = v
				delete(filteringRaw, "animePreferredLanguage")
			}
			if len(animeFiltering) > 0 {
				raw["animeFiltering"] = animeFiltering
			}
		}
	}

	// Backfill Display defaults that are true for existing configs.
	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if _, exists := displayMap["alwaysShowProfileSelector"]; !exists {
			displayMap["alwaysShowProfileSelector"] = true
		}
		if _, exists := displayMap["includeUnreleasedMoviesInLists"]; !exists {
			displayMap["includeUnreleasedMoviesInLists"] = true
		}
		if _, exists := displayMap["includeUnreleasedShowsInLists"]; !exists {
			displayMap["includeUnreleasedShowsInLists"] = true
		}
		if _, exists := displayMap["includeUnreleasedMoviesInSearch"]; !exists {
			displayMap["includeUnreleasedMoviesInSearch"] = true
		}
		if _, exists := displayMap["includeUnreleasedShowsInSearch"]; !exists {
			displayMap["includeUnreleasedShowsInSearch"] = true
		}
		if _, exists := displayMap["enableHeroArtPanning"]; !exists {
			displayMap["enableHeroArtPanning"] = true
		}
		if _, exists := displayMap["enableAnimations"]; !exists {
			displayMap["enableAnimations"] = true
		}
		if _, exists := displayMap["enableHeroArtRotation"]; !exists {
			displayMap["enableHeroArtRotation"] = true
		}
		if _, exists := displayMap["showStreamSourceInfo"]; !exists {
			displayMap["showStreamSourceInfo"] = true
		}
	} else {
		raw["display"] = map[string]interface{}{
			"alwaysShowProfileSelector":                    true,
			"includeUnreleasedMoviesInLists":               true,
			"includeUnreleasedShowsInLists":                true,
			"includeUnreleasedMoviesInSearch":              true,
			"includeUnreleasedShowsInSearch":               true,
			"enableAnimations":                             true,
			"enableHeroArtPanning":                         true,
			"enableHeroArtRotation":                        true,
			"showStreamSourceInfo":                         true,
			"disableTvHomeCardDimming":                     true,
			"showSeriesBackdropForMissingEpisodeArt":       true,
			"blurUnwatchedEpisodeThumbnails":               true,
			"blurUnwatchedEpisodeThumbnailsIncludeCurrent": false,
			"blurUnwatchedEpisodeOverviews":                true,
			"blurUnwatchedEpisodeOverviewsIncludeCurrent":  false,
		}
	}

	// Backfill subtitles.enableTranslatedSubs default (true) for existing configs.
	if subtitlesRaw, ok := raw["subtitles"]; ok {
		if subtitlesMap, ok := subtitlesRaw.(map[string]interface{}); ok {
			if _, exists := subtitlesMap["enableTranslatedSubs"]; !exists {
				subtitlesMap["enableTranslatedSubs"] = true
			}
		} else {
			raw["subtitles"] = map[string]interface{}{"enableTranslatedSubs": true}
		}
	} else {
		raw["subtitles"] = map[string]interface{}{"enableTranslatedSubs": true}
	}

	// Rename playback.creditsDetection to playback.creditsAutoSkip. The client now
	// uses credits detection only for automatic next-episode playback.
	if _, ok := raw["playback"].(map[string]interface{}); !ok {
		raw["playback"] = map[string]interface{}{}
	}
	if playbackRaw, ok := raw["playback"].(map[string]interface{}); ok {
		if _, exists := playbackRaw["prerollMode"]; !exists {
			playbackRaw["prerollMode"] = "artwork"
		}
		if metadataRaw, ok := raw["metadata"].(map[string]interface{}); ok {
			if _, alreadySet := playbackRaw["youtubeProxyUrl"]; !alreadySet {
				if proxyURL, hasLegacy := metadataRaw["youtubeProxyUrl"]; hasLegacy {
					playbackRaw["youtubeProxyUrl"] = proxyURL
				}
			}
			delete(metadataRaw, "youtubeProxyUrl")
		}
		if _, hasAutoSkip := playbackRaw["creditsAutoSkip"]; !hasAutoSkip {
			if legacyCreditsDetection, hasLegacy := playbackRaw["creditsDetection"]; hasLegacy {
				playbackRaw["creditsAutoSkip"] = legacyCreditsDetection
			}
		}
		if _, exists := playbackRaw["creditsDetectionEnabled"]; !exists {
			playbackRaw["creditsDetectionEnabled"] = false
		}
		if _, exists := playbackRaw["matchFrameRate"]; !exists {
			playbackRaw["matchFrameRate"] = false
		}
		if _, exists := playbackRaw["streamMigrationEnabled"]; !exists {
			playbackRaw["streamMigrationEnabled"] = true
		}
		if _, exists := playbackRaw["liveClosedCaptionExtraction"]; !exists {
			playbackRaw["liveClosedCaptionExtraction"] = true
		}
		if _, exists := playbackRaw["subtitleColor"]; !exists {
			playbackRaw["subtitleColor"] = "#FFFFFF"
		}
		if _, exists := playbackRaw["subtitleOpacity"]; !exists {
			playbackRaw["subtitleOpacity"] = 1.0
		}
		if _, exists := playbackRaw["subtitleOutlineEnabled"]; !exists {
			playbackRaw["subtitleOutlineEnabled"] = false
		}
		if _, exists := playbackRaw["subtitleOutlineColor"]; !exists {
			playbackRaw["subtitleOutlineColor"] = "#000000"
		}
		if _, exists := playbackRaw["subtitleOutlineWeight"]; !exists {
			playbackRaw["subtitleOutlineWeight"] = 0.35
		}
		if _, exists := playbackRaw["subtitleBackgroundEnabled"]; !exists {
			playbackRaw["subtitleBackgroundEnabled"] = true
		}
		if _, exists := playbackRaw["subtitleBackgroundColor"]; !exists {
			playbackRaw["subtitleBackgroundColor"] = "#000000"
		}
		if _, exists := playbackRaw["subtitleBackgroundOpacity"]; !exists {
			playbackRaw["subtitleBackgroundOpacity"] = 0.6
		}
		if _, exists := playbackRaw["subtitleUseCropDetectPosition"]; !exists {
			playbackRaw["subtitleUseCropDetectPosition"] = false
		}
		thumbnailsRaw, _ := playbackRaw["thumbnails"].(map[string]interface{})
		if thumbnailsRaw == nil {
			thumbnailsRaw = map[string]interface{}{}
			playbackRaw["thumbnails"] = thumbnailsRaw
		}
		if _, exists := thumbnailsRaw["enabled"]; !exists {
			thumbnailsRaw["enabled"] = false
		}
		if _, exists := thumbnailsRaw["workers"]; !exists {
			thumbnailsRaw["workers"] = 1
		}
		delete(playbackRaw, "creditsDetection")
	}

	// Re-encode and decode into Settings struct
	rawJSON, err := json.Marshal(raw)
	if err != nil {
		return Settings{}, err
	}

	var s Settings
	if err := json.Unmarshal(rawJSON, &s); err != nil {
		return Settings{}, err
	}

	// Backfill defaults for newly introduced settings when config predates them
	s.Metadata.NormalizeAISettings()
	s.Metadata.NormalizeLanguages()
	s.Playback.NormalizeAllowedTrackLanguages()
	s.Playback.NormalizePreroll()
	s.Sports.Normalize()

	if !s.Transmux.Enabled && strings.TrimSpace(s.Transmux.FFmpegPath) == "" && strings.TrimSpace(s.Transmux.FFprobePath) == "" {
		s.Transmux = TransmuxSettings{Enabled: true, FFmpegPath: "ffmpeg", FFprobePath: "ffprobe", HLSTempDirectory: "/tmp/novastream-hls", AvoidVideoTranscoding: s.Transmux.AvoidVideoTranscoding}
	} else {
		if strings.TrimSpace(s.Transmux.FFmpegPath) == "" {
			s.Transmux.FFmpegPath = "ffmpeg"
		}
		if strings.TrimSpace(s.Transmux.FFprobePath) == "" {
			s.Transmux.FFprobePath = "ffprobe"
		}
		if strings.TrimSpace(s.Transmux.HLSTempDirectory) == "" {
			s.Transmux.HLSTempDirectory = "/tmp/novastream-hls"
		}
	}

	if strings.TrimSpace(s.Playback.PreferredPlayer) == "" {
		s.Playback.PreferredPlayer = "native"
	}

	// Backfill SubtitleSize if not set (0 means unset since it's omitempty)
	if s.Playback.SubtitleSize == 0 {
		s.Playback.SubtitleSize = 1.0
	}
	if strings.TrimSpace(s.Playback.SubtitleColor) == "" {
		s.Playback.SubtitleColor = "#FFFFFF"
	}
	if strings.TrimSpace(s.Playback.SubtitleOutlineColor) == "" {
		s.Playback.SubtitleOutlineColor = "#000000"
	}
	if strings.TrimSpace(s.Playback.SubtitleBackgroundColor) == "" {
		s.Playback.SubtitleBackgroundColor = "#000000"
	}

	// Backfill seek times if not set (0 means unset)
	if s.Playback.SeekForwardSeconds == 0 {
		s.Playback.SeekForwardSeconds = 30
	}
	if s.Playback.SeekBackwardSeconds == 0 {
		s.Playback.SeekBackwardSeconds = 10
	}
	if s.Playback.Thumbnails.Workers < 1 {
		s.Playback.Thumbnails.Workers = 1
	}

	// Backfill WebDAV settings
	if strings.TrimSpace(s.WebDAV.Prefix) == "" {
		s.WebDAV.Prefix = "/webdav"
	}
	if strings.TrimSpace(s.WebDAV.Username) == "" {
		s.WebDAV.Username = "novastream"
	}

	// Backfill Database settings
	if strings.TrimSpace(s.Database.Path) == "" {
		s.Database.Path = "cache/queue.db"
	}

	// Backfill Streaming settings
	if s.Streaming.MaxDownloadWorkers == 0 {
		s.Streaming.MaxDownloadWorkers = 15
	}
	if s.Streaming.MaxCacheSizeMB == 0 {
		s.Streaming.MaxCacheSizeMB = 100
	}
	if s.Streaming.ServiceMode == "" {
		s.Streaming.ServiceMode = StreamingServiceModeHybrid
	}
	// Backfill ServicePriority if not set
	if s.Filtering.ServicePriority == "" {
		s.Filtering.ServicePriority = StreamingServicePriorityNone
	}
	// Backfill SearchMode if not set. The field is currently persisted for
	// compatibility but is not consumed by the search implementation.
	if s.Streaming.SearchMode == "" {
		s.Streaming.SearchMode = SearchModeAccurate
	}
	if len(s.Streaming.DebridProviders) == 0 {
		s.Streaming.DebridProviders = []DebridProviderSettings{
			{Name: "Real Debrid", Provider: "realdebrid"},
			{Name: "Torbox", Provider: "torbox"},
			{Name: "AllDebrid", Provider: "alldebrid"},
			{Name: "Debrid-Link", Provider: "debridlink"},
			{Name: "Premiumize", Provider: "premiumize"},
		}
	}
	// Backfill IndexerTimeoutSec if not set (0 means use default of 5 seconds)
	if s.Streaming.IndexerTimeoutSec <= 0 {
		s.Streaming.IndexerTimeoutSec = 5
	}
	// Backfill HealthCheckTimeoutSec if not set (0 means use the existing 15 second client default)
	if s.Streaming.HealthCheckTimeoutSec <= 0 {
		s.Streaming.HealthCheckTimeoutSec = 15
	}
	// Backfill UsenetPreflightProbeSec if not set (0 means use the 5 second default)
	if s.Streaming.UsenetPreflightProbeSec <= 0 {
		s.Streaming.UsenetPreflightProbeSec = 5
	}
	// Normalize the legacy -1 sentinel to the single supported "no grace"
	// representation. Missing child defaults are injected at the raw-map layer;
	// explicit zero/false values remain unchanged.
	if s.Streaming.ResolutionSettleWindowMs < 0 {
		s.Streaming.ResolutionSettleWindowMs = 0
	}

	// Backfill Import settings
	if s.Import.QueueProcessingIntervalSeconds == 0 {
		s.Import.QueueProcessingIntervalSeconds = 1
	}
	if s.Import.RarMaxWorkers == 0 {
		s.Import.RarMaxWorkers = 40
	}
	if s.Import.RarMaxCacheSizeMB == 0 {
		s.Import.RarMaxCacheSizeMB = 128
	}
	if s.Import.RarMaxMemoryGB == 0 {
		s.Import.RarMaxMemoryGB = 8
	}
	if s.Import.UsenetMaxConcurrentFileParsers == 0 {
		s.Import.UsenetMaxConcurrentFileParsers = 16
	}
	if s.Import.UsenetParserShareDivisor == 0 {
		s.Import.UsenetParserShareDivisor = 4
	}

	// Backfill SABnzbd settings
	if s.SABnzbd.Enabled == nil {
		sabnzbdEnabled := false
		s.SABnzbd.Enabled = &sabnzbdEnabled
	}
	s.UsenetEngines = normalizeEnabledUsenetEngines(backfillUsenetEngineDefaults(s.UsenetEngines))
	if strings.EqualFold(strings.TrimSpace(s.UsenetPool.LoadMode), UsenetLoadModeBalanced) {
		s.UsenetPool.LoadMode = UsenetLoadModeBalanced
	} else {
		s.UsenetPool.LoadMode = UsenetLoadModeFill
	}

	// Backfill Live settings
	if s.Live.PlaylistCacheTTLHours == 0 {
		s.Live.PlaylistCacheTTLHours = 24
	}
	if s.Live.MaxStreams < 0 {
		s.Live.MaxStreams = 0
	}
	// Backfill Mode to "m3u" for backward compatibility
	if s.Live.Mode == "" {
		s.Live.Mode = "m3u"
	}
	// Backfill EPG settings
	if s.Live.EPG.RefreshIntervalHours == 0 {
		s.Live.EPG.RefreshIntervalHours = 12
	}
	if s.Live.EPG.RetentionDays == 0 {
		s.Live.EPG.RetentionDays = 7
	}

	// Backfill Indexers: migrate torznab to newznab (usenet indexers use newznab)
	for i := range s.Indexers {
		if strings.ToLower(s.Indexers[i].Type) == "torznab" {
			s.Indexers[i].Type = "newznab"
		}
	}

	// Backfill TorrentScrapers if empty
	if len(s.TorrentScrapers) == 0 {
		s.TorrentScrapers = []TorrentScraperConfig{
			{Name: "Torrentio", Type: "torrentio", Enabled: true, Options: "sort=qualitysize|qualityfilter=480p,scr,cam"},
		}
	}

	// Backfill HomeShelves and add newly introduced built-in shelves.
	if shelves, changed := EnsureDefaultHomeShelves(s.HomeShelves.Shelves); changed {
		s.HomeShelves.Shelves = shelves
	}
	MigrateLibraryShelfConfigs(s.HomeShelves.Shelves)

	// Backfill shelf type for mdblist shelves missing the type field (legacy data)
	for i := range s.HomeShelves.Shelves {
		if s.HomeShelves.Shelves[i].Type == "" && strings.HasPrefix(s.HomeShelves.Shelves[i].ID, "mdblist-") {
			s.HomeShelves.Shelves[i].Type = "mdblist"
		}
	}

	// Migrate trending shelves to hideUnreleased=false (curated lists handle this now)
	for i := range s.HomeShelves.Shelves {
		id := s.HomeShelves.Shelves[i].ID
		if id == "trending-movies" || id == "trending-tv" {
			s.HomeShelves.Shelves[i].HideUnreleased = false
		}
	}

	// Preserve the legacy default for existing settings files that predate this field.
	if s.HomeShelves.ExploreCardPosition == "" {
		s.HomeShelves.ExploreCardPosition = ExploreCardPositionFront
	}

	// Backfill ItemCap if empty or invalid (default to 20)
	if s.HomeShelves.ItemCap <= 0 {
		s.HomeShelves.ItemCap = 20
	}
	if s.HomeShelves.HomeShelfFocusModel != "center" && s.HomeShelves.HomeShelfFocusModel != "right" {
		s.HomeShelves.HomeShelfFocusModel = "left"
	}
	if s.HomeShelves.PopularOnServerWindowDays < 7 || s.HomeShelves.PopularOnServerWindowDays > 365 {
		s.HomeShelves.PopularOnServerWindowDays = 90
	}
	if s.HomeShelves.RecentlyWatchedCapPerProfile < 1 || s.HomeShelves.RecentlyWatchedCapPerProfile > 20 {
		s.HomeShelves.RecentlyWatchedCapPerProfile = 3
	}
	if s.HomeShelves.HomeShelfScale <= 0 {
		s.HomeShelves.HomeShelfScale = 1.0
	} else if s.HomeShelves.HomeShelfScale < 0.5 {
		s.HomeShelves.HomeShelfScale = 0.5
	} else if s.HomeShelves.HomeShelfScale > 1.0 {
		s.HomeShelves.HomeShelfScale = 1.0
	}
	if s.HomeShelves.HomeHeroScale <= 0 {
		s.HomeShelves.HomeHeroScale = 1.0
	} else if s.HomeShelves.HomeHeroScale < 0.5 {
		s.HomeShelves.HomeHeroScale = 0.5
	} else if s.HomeShelves.HomeHeroScale > 1.0 {
		s.HomeShelves.HomeHeroScale = 1.0
	}

	// Backfill Filtering settings
	if !isValidUnknownTrackPolicy(s.Filtering.UnknownTrackPolicy) {
		s.Filtering.UnknownTrackPolicy = UnknownTrackPolicyNone
	}

	// Backfill Ranking criteria: add any new criteria that were introduced after the user saved settings
	if len(s.Ranking.Criteria) > 0 {
		existing := make(map[RankingCriterionID]struct{}, len(s.Ranking.Criteria))
		for _, c := range s.Ranking.Criteria {
			existing[c.ID] = struct{}{}
		}
		for _, def := range DefaultRankingCriteria() {
			if _, ok := existing[def.ID]; !ok {
				// Insert at default order, shifting existing criteria down if needed
				for i := range s.Ranking.Criteria {
					if s.Ranking.Criteria[i].Order >= def.Order {
						s.Ranking.Criteria[i].Order++
					}
				}
				s.Ranking.Criteria = append(s.Ranking.Criteria, def)
			}
		}
	}

	// Backfill Display settings
	if len(s.Display.BadgeVisibility) == 0 {
		s.Display.BadgeVisibility = []string{"watchProgress"}
	}
	if len(s.Display.NavigationTabVisibility) == 0 {
		s.Display.NavigationTabVisibility = []string{"home", "watchlist", "search", "lists", "profiles", "settings"}
	}
	if s.Display.WatchStateIconStyle == "" {
		s.Display.WatchStateIconStyle = "colored"
	}
	if len(s.Display.SimpleModeHomeShelves) == 0 {
		s.Display.SimpleModeHomeShelves = DefaultSimpleModeHomeShelfIDs()
	}
	s.Display.CleanPosters = true

	// Backfill Log settings
	if strings.TrimSpace(s.Log.File) == "" {
		s.Log.File = "cache/logs/backend.log"
	}
	if s.Log.MaxSize == 0 {
		s.Log.MaxSize = 50
	}
	if s.Log.MaxBackups == 0 {
		s.Log.MaxBackups = 3
	}
	if s.Log.MaxAge == 0 {
		s.Log.MaxAge = 7
	}

	// Backfill ScheduledTasks settings
	if s.ScheduledTasks.CheckIntervalSeconds == 0 {
		s.ScheduledTasks.CheckIntervalSeconds = 60
	}
	if s.ScheduledTasks.Tasks == nil {
		s.ScheduledTasks.Tasks = []ScheduledTask{}
	}
	// Note: Auto-creation of EPG and playlist refresh tasks is handled in
	// handlers/settings.go PutSettings() when features are enabled, not here.
	// This prevents tasks from being recreated after user manually deletes them.

	// Backfill Ranking settings
	if len(s.Ranking.Criteria) == 0 {
		s.Ranking.Criteria = DefaultRankingCriteria()
	}

	// Legacy AltMount configuration is ignored going forward.
	s.AltMount = nil

	// Migrate legacy Trakt settings to new Accounts array
	if s.Trakt.ClientID != "" && len(s.Trakt.Accounts) == 0 {
		// Generate a deterministic ID for the migrated account
		migratedAccount := TraktAccount{
			ID:                "migrated-default",
			Name:              s.Trakt.Username,
			ClientID:          s.Trakt.ClientID,
			ClientSecret:      s.Trakt.ClientSecret,
			AccessToken:       s.Trakt.AccessToken,
			RefreshToken:      s.Trakt.RefreshToken,
			ExpiresAt:         s.Trakt.ExpiresAt,
			Username:          s.Trakt.Username,
			ScrobblingEnabled: s.Trakt.ScrobblingEnabled,
		}
		if migratedAccount.Name == "" {
			migratedAccount.Name = "Default Trakt Account"
		}
		s.Trakt.Accounts = []TraktAccount{migratedAccount}
		// Clear legacy fields after migration
		s.Trakt.ClientID = ""
		s.Trakt.ClientSecret = ""
		s.Trakt.AccessToken = ""
		s.Trakt.RefreshToken = ""
		s.Trakt.ExpiresAt = 0
		s.Trakt.Username = ""
		s.Trakt.ScrobblingEnabled = false
	}

	// Ensure the global MDBList API key (used for ratings) is available as an account
	// so it can be linked to profiles for scrobbling without re-entering it.
	if s.MDBList.APIKey != "" {
		keyExists := false
		for _, acc := range s.MDBList.Accounts {
			if acc.APIKey == s.MDBList.APIKey {
				keyExists = true
				break
			}
		}
		if !keyExists {
			s.MDBList.Accounts = append(s.MDBList.Accounts, MDBListAccount{
				ID:     "ratings-key",
				Name:   "MDBList (Ratings Key)",
				APIKey: s.MDBList.APIKey,
			})
		}
	}

	return s, nil
}
