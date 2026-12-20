package config

import (
	"encoding/json"
	"strings"
)

func (ld *settingsLoad) backfillDisplayAndPlayback() (done bool) {

	// Backfill Display defaults that are true for existing configs.
	if displayMap, ok := ld.raw["display"].(map[string]interface{}); ok {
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
		ld.raw["display"] = map[string]interface{}{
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
	if subtitlesRaw, ok := ld.raw["subtitles"]; ok {
		if subtitlesMap, ok := subtitlesRaw.(map[string]interface{}); ok {
			if _, exists := subtitlesMap["enableTranslatedSubs"]; !exists {
				subtitlesMap["enableTranslatedSubs"] = true
			}
		} else {
			ld.raw["subtitles"] = map[string]interface{}{"enableTranslatedSubs": true}
		}
	} else {
		ld.raw["subtitles"] = map[string]interface{}{"enableTranslatedSubs": true}
	}

	// Rename playback.creditsDetection to playback.creditsAutoSkip. The client now
	// uses credits detection only for automatic next-episode playback.
	if _, ok := ld.raw["playback"].(map[string]interface{}); !ok {
		ld.raw["playback"] = map[string]interface{}{}
	}
	if playbackRaw, ok := ld.raw["playback"].(map[string]interface{}); ok {
		if _, exists := playbackRaw["prerollMode"]; !exists {
			playbackRaw["prerollMode"] = "artwork"
		}
		if metadataRaw, ok := ld.raw["metadata"].(map[string]interface{}); ok {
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
	var rawJSON []byte
	rawJSON, ld.err = json.Marshal(ld.raw)
	if ld.err != nil {
		ld.ret0, ld.ret1 = Settings{}, ld.err
		return true
	}

	if err := json.Unmarshal(rawJSON, &ld.s); err != nil {
		ld.ret0, ld.ret1 = Settings{}, err
		return true
	}

	// Backfill defaults for newly introduced settings when config predates them
	ld.s.Metadata.NormalizeAISettings()
	ld.s.Metadata.NormalizeLanguages()
	ld.s.Playback.NormalizeAllowedTrackLanguages()
	ld.s.Playback.NormalizePreroll()
	ld.s.Sports.Normalize()
	if strings.TrimSpace(ld.s.Live.RecordingStorage.DefaultKeep.Mode) == "" {
		// Settings from before the default keep: keep all.
		ld.s.Live.RecordingStorage.DefaultKeep = RecordingKeepSetting{Mode: "all"}
	}

	if !ld.s.Transmux.Enabled && strings.TrimSpace(ld.s.Transmux.FFmpegPath) == "" && strings.TrimSpace(ld.s.Transmux.FFprobePath) == "" {
		ld.s.Transmux = TransmuxSettings{Enabled: true, FFmpegPath: "ffmpeg", FFprobePath: "ffprobe", HLSTempDirectory: "/tmp/novastream-hls", AvoidVideoTranscoding: ld.s.Transmux.AvoidVideoTranscoding}
	} else {
		if strings.TrimSpace(ld.s.Transmux.FFmpegPath) == "" {
			ld.s.Transmux.FFmpegPath = "ffmpeg"
		}
		if strings.TrimSpace(ld.s.Transmux.FFprobePath) == "" {
			ld.s.Transmux.FFprobePath = "ffprobe"
		}
		if strings.TrimSpace(ld.s.Transmux.HLSTempDirectory) == "" {
			ld.s.Transmux.HLSTempDirectory = "/tmp/novastream-hls"
		}
	}

	if strings.TrimSpace(ld.s.Playback.PreferredPlayer) == "" {
		ld.s.Playback.PreferredPlayer = "native"
	}

	// Backfill SubtitleSize if not set (0 means unset since it's omitempty)
	if ld.s.Playback.SubtitleSize == 0 {
		ld.s.Playback.SubtitleSize = 1.0
	}
	if strings.TrimSpace(ld.s.Playback.SubtitleColor) == "" {
		ld.s.Playback.SubtitleColor = "#FFFFFF"
	}
	if strings.TrimSpace(ld.s.Playback.SubtitleOutlineColor) == "" {
		ld.s.Playback.SubtitleOutlineColor = "#000000"
	}
	if strings.TrimSpace(ld.s.Playback.SubtitleBackgroundColor) == "" {
		ld.s.Playback.SubtitleBackgroundColor = "#000000"
	}

	// Backfill seek times if not set (0 means unset)
	if ld.s.Playback.SeekForwardSeconds == 0 {
		ld.s.Playback.SeekForwardSeconds = 30
	}
	if ld.s.Playback.SeekBackwardSeconds == 0 {
		ld.s.Playback.SeekBackwardSeconds = 10
	}
	if ld.s.Playback.Thumbnails.Workers < 1 {
		ld.s.Playback.Thumbnails.Workers = 1
	}

	// Backfill WebDAV settings
	if strings.TrimSpace(ld.s.WebDAV.Prefix) == "" {
		ld.s.WebDAV.Prefix = "/webdav"
	}
	if strings.TrimSpace(ld.s.WebDAV.Username) == "" {
		ld.s.WebDAV.Username = "novastream"
	}

	// Backfill Database settings
	if strings.TrimSpace(ld.s.Database.Path) == "" {
		ld.s.Database.Path = "cache/queue.db"
	}

	// Backfill Streaming settings
	if ld.s.Streaming.MaxDownloadWorkers == 0 {
		ld.s.Streaming.MaxDownloadWorkers = 15
	}
	if ld.s.Streaming.MaxCacheSizeMB == 0 {
		ld.s.Streaming.MaxCacheSizeMB = 100
	}
	if ld.s.Streaming.ServiceMode == "" {
		ld.s.Streaming.ServiceMode = StreamingServiceModeHybrid
	}
	// Backfill ServicePriority if not set
	if ld.s.Filtering.ServicePriority == "" {
		ld.s.Filtering.ServicePriority = StreamingServicePriorityNone
	}
	// Backfill SearchMode if not set. The field is currently persisted for
	// compatibility but is not consumed by the search implementation.
	if ld.s.Streaming.SearchMode == "" {
		ld.s.Streaming.SearchMode = SearchModeAccurate
	}
	if len(ld.s.Streaming.DebridProviders) == 0 {
		ld.s.Streaming.DebridProviders = []DebridProviderSettings{
			{Name: "Real Debrid", Provider: "realdebrid"},
			{Name: "Torbox", Provider: "torbox"},
			{Name: "AllDebrid", Provider: "alldebrid"},
			{Name: "Debrid-Link", Provider: "debridlink"},
			{Name: "Premiumize", Provider: "premiumize"},
		}
	}
	// Backfill IndexerTimeoutSec if not set (0 means use default of 5 seconds)
	if ld.s.Streaming.IndexerTimeoutSec <= 0 {
		ld.s.Streaming.IndexerTimeoutSec = 5
	}
	// Backfill HealthCheckTimeoutSec if not set (0 means use the existing 15 second client default)
	if ld.s.Streaming.HealthCheckTimeoutSec <= 0 {
		ld.s.Streaming.HealthCheckTimeoutSec = 15
	}
	// Backfill UsenetPreflightProbeSec if not set (0 means use the 5 second default)
	if ld.s.Streaming.UsenetPreflightProbeSec <= 0 {
		ld.s.Streaming.UsenetPreflightProbeSec = 5
	}
	// Normalize the legacy -1 sentinel to the single supported "no grace"
	// representation. Missing child defaults are injected at the raw-map layer;
	// explicit zero/false values remain unchanged.
	if ld.s.Streaming.ResolutionSettleWindowMs < 0 {
		ld.s.Streaming.ResolutionSettleWindowMs = 0
	}

	// Backfill Import settings
	if ld.s.Import.QueueProcessingIntervalSeconds == 0 {
		ld.s.Import.QueueProcessingIntervalSeconds = 1
	}
	return false
}
