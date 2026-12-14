package user_settings

import (
	"novastream/config"
	"novastream/models"
)

// mergeWithGlobal returns effective user settings: profile overrides filled in with global defaults.
func mergeWithGlobal(us models.UserSettings, g config.Settings) models.UserSettings {
	eff := us

	if eff.Metadata.PrimaryLanguage == "" {
		eff.Metadata.PrimaryLanguage = g.Metadata.EffectivePrimaryLanguage()
	}

	// Playback: empty strings inherit global
	if eff.Playback.PreferredPlayer == "" {
		eff.Playback.PreferredPlayer = g.Playback.PreferredPlayer
	}
	if eff.Playback.PreferredAudioLanguage == "" {
		eff.Playback.PreferredAudioLanguage = g.Playback.PreferredAudioLanguage
	}
	if eff.Playback.PreferredSubtitleLanguage == "" {
		eff.Playback.PreferredSubtitleLanguage = g.Playback.PreferredSubtitleLanguage
	}
	if eff.Playback.AllowedTrackLanguages == nil {
		eff.Playback.AllowedTrackLanguages = models.StringSlicePtr(g.Playback.AllowedTrackLanguages)
	}
	if eff.Playback.PreferredSubtitleMode == "" {
		eff.Playback.PreferredSubtitleMode = g.Playback.PreferredSubtitleMode
	}
	if eff.Playback.PauseWhenAppInactive == nil {
		eff.Playback.PauseWhenAppInactive = models.BoolPtr(g.Playback.PauseWhenAppInactive)
	}
	if eff.Playback.SubtitleSize == 0 {
		eff.Playback.SubtitleSize = g.Playback.SubtitleSize
	}
	if eff.Playback.SubtitleUseCropDetectPosition == nil {
		eff.Playback.SubtitleUseCropDetectPosition = models.BoolPtr(g.Playback.SubtitleUseCropDetectPosition)
	}
	if eff.Playback.SubtitleColor == "" {
		eff.Playback.SubtitleColor = g.Playback.SubtitleColor
	}
	if eff.Playback.SubtitleOpacity == nil {
		eff.Playback.SubtitleOpacity = models.FloatPtr(g.Playback.SubtitleOpacity)
	}
	if eff.Playback.SubtitleFont == nil {
		eff.Playback.SubtitleFont = models.StringPtr(g.Playback.SubtitleFont)
	}
	if eff.Playback.SubtitleBold == nil {
		eff.Playback.SubtitleBold = models.BoolPtr(g.Playback.SubtitleBold)
	}
	if eff.Playback.SubtitleOutlineEnabled == nil {
		eff.Playback.SubtitleOutlineEnabled = models.BoolPtr(g.Playback.SubtitleOutlineEnabled)
	}
	if eff.Playback.SubtitleOutlineColor == "" {
		eff.Playback.SubtitleOutlineColor = g.Playback.SubtitleOutlineColor
	}
	if eff.Playback.SubtitleOutlineWeight == nil {
		eff.Playback.SubtitleOutlineWeight = models.FloatPtr(g.Playback.SubtitleOutlineWeight)
	}
	if eff.Playback.SubtitleBackgroundEnabled == nil {
		eff.Playback.SubtitleBackgroundEnabled = models.BoolPtr(g.Playback.SubtitleBackgroundEnabled)
	}
	if eff.Playback.SubtitleBackgroundColor == "" {
		eff.Playback.SubtitleBackgroundColor = g.Playback.SubtitleBackgroundColor
	}
	if eff.Playback.SubtitleBackgroundOpacity == nil {
		eff.Playback.SubtitleBackgroundOpacity = models.FloatPtr(g.Playback.SubtitleBackgroundOpacity)
	}
	if eff.Playback.SeekForwardSeconds == 0 {
		eff.Playback.SeekForwardSeconds = g.Playback.SeekForwardSeconds
	}
	if eff.Playback.SeekBackwardSeconds == 0 {
		eff.Playback.SeekBackwardSeconds = g.Playback.SeekBackwardSeconds
	}
	if eff.Playback.ForceAACTranscoding == nil {
		eff.Playback.ForceAACTranscoding = models.BoolPtr(g.Playback.ForceAACTranscoding)
	}
	if eff.Playback.AutoPlayTrailersTV == nil {
		eff.Playback.AutoPlayTrailersTV = models.BoolPtr(g.Playback.AutoPlayTrailersTV)
	}
	if eff.Playback.UseLoadingScreen == nil {
		eff.Playback.UseLoadingScreen = models.BoolPtr(g.Playback.UseLoadingScreen)
	}
	if eff.Playback.RewindOnResumeFromPause == nil {
		eff.Playback.RewindOnResumeFromPause = models.IntPtr(g.Playback.RewindOnResumeFromPause)
	}
	if eff.Playback.RewindOnPlaybackStart == nil {
		eff.Playback.RewindOnPlaybackStart = models.IntPtr(g.Playback.RewindOnPlaybackStart)
	}
	if eff.Playback.CreditsAutoSkip == nil {
		eff.Playback.CreditsAutoSkip = models.BoolPtr(g.Playback.CreditsAutoSkip || g.Playback.CreditsDetection)
	}
	if eff.Playback.ScrobbleStartDelaySeconds == nil {
		eff.Playback.ScrobbleStartDelaySeconds = models.IntPtr(g.Playback.ScrobbleStartDelaySeconds)
	}
	if eff.Playback.DisablePrequeue == nil {
		eff.Playback.DisablePrequeue = models.BoolPtr(g.Playback.DisablePrequeue)
	}
	if eff.Playback.PrerollMode == "" {
		eff.Playback.PrerollMode = g.Playback.PrerollMode
		eff.Playback.PrerollAssetID = g.Playback.PrerollAssetID
	}
	if eff.Playback.PrerollMediaScope == "" {
		eff.Playback.PrerollMediaScope = g.Playback.PrerollMediaScope
	}
	if eff.Playback.WatchlistAutoRemoveMovies == "" {
		eff.Playback.WatchlistAutoRemoveMovies = g.Playback.WatchlistAutoRemoveMovies
	}
	if eff.Playback.WatchlistAutoRemoveShows == "" {
		eff.Playback.WatchlistAutoRemoveShows = g.Playback.WatchlistAutoRemoveShows
	}
	if eff.Playback.PrerollSkipIfPrequeueReady == nil {
		eff.Playback.PrerollSkipIfPrequeueReady = models.BoolPtr(g.Playback.PrerollSkipIfPrequeueReady)
	}
	if eff.Playback.StreamMigrationEnabled == nil {
		eff.Playback.StreamMigrationEnabled = models.BoolPtr(g.Playback.StreamMigrationEnabled)
	}
	if eff.Playback.IgnoreDVCompatibilityCheck == nil {
		eff.Playback.IgnoreDVCompatibilityCheck = models.BoolPtr(g.Playback.IgnoreDVCompatibilityCheck)
	}
	if eff.Playback.CreditsDetectionEnabled == nil {
		eff.Playback.CreditsDetectionEnabled = models.BoolPtr(g.Playback.CreditsDetectionEnabled)
	}
	if eff.Playback.MatchFrameRate == nil {
		eff.Playback.MatchFrameRate = models.BoolPtr(g.Playback.MatchFrameRate)
	}
	if eff.Playback.LiveClosedCaptionExtraction == nil {
		eff.Playback.LiveClosedCaptionExtraction = models.BoolPtr(g.Playback.LiveClosedCaptionExtraction)
	}
	if eff.Playback.MaxResultsPerResolution == nil {
		eff.Playback.MaxResultsPerResolution = models.IntPtr(g.Playback.MaxResultsPerResolution)
	}

	// Filtering: nil pointers inherit global
	if eff.Filtering.MaxSizeMovieGB == nil {
		eff.Filtering.MaxSizeMovieGB = models.FloatPtr(g.Filtering.MaxSizeMovieGB)
	}
	if eff.Filtering.MaxSizeEpisodeGB == nil {
		eff.Filtering.MaxSizeEpisodeGB = models.FloatPtr(g.Filtering.MaxSizeEpisodeGB)
	}
	if eff.Filtering.MaxResolution == nil {
		eff.Filtering.MaxResolution = models.StringPtr(g.Filtering.MaxResolution)
	}
	if eff.Filtering.HDRDVPolicy == "" {
		eff.Filtering.HDRDVPolicy = models.HDRDVPolicy(g.Filtering.HDRDVPolicy)
	}
	if eff.Filtering.RequiredTerms == nil {
		eff.Filtering.RequiredTerms = g.Filtering.RequiredTerms
	}
	if eff.Filtering.FilterOutTerms == nil {
		eff.Filtering.FilterOutTerms = g.Filtering.FilterOutTerms
	}
	if eff.Filtering.PreferredTerms == nil {
		eff.Filtering.PreferredTerms = g.Filtering.PreferredTerms
	}
	if eff.Filtering.NonPreferredTerms == nil {
		eff.Filtering.NonPreferredTerms = g.Filtering.NonPreferredTerms
	}
	if eff.Filtering.DownloadPreferredTerms == nil {
		eff.Filtering.DownloadPreferredTerms = g.Filtering.DownloadPreferredTerms
	}
	if eff.Filtering.PreferredScraper == nil {
		eff.Filtering.PreferredScraper = models.StringPtr(g.Filtering.PreferredScraper)
	}
	if eff.Filtering.ServicePriority == nil {
		eff.Filtering.ServicePriority = models.StringPtr(string(g.Filtering.ServicePriority))
	}
	if eff.Filtering.UnknownTrackPolicy == "" {
		eff.Filtering.UnknownTrackPolicy = string(g.Filtering.UnknownTrackPolicy)
	}
	if eff.Filtering.AdaptivePlaybackEnabled == nil {
		eff.Filtering.AdaptivePlaybackEnabled = models.BoolPtr(g.Filtering.AdaptivePlaybackEnabled)
	}
	if eff.Filtering.AdaptiveTargetBufferFactor == nil {
		eff.Filtering.AdaptiveTargetBufferFactor = models.FloatPtr(g.Filtering.AdaptiveTargetBufferFactor)
	}
	if eff.Filtering.RealDebridRestrictedTermsFilterEnabled == nil {
		eff.Filtering.RealDebridRestrictedTermsFilterEnabled = models.BoolPtr(g.Filtering.RealDebridRestrictedTermsFilterEnabled)
	}
	if eff.Display.BypassFilteringForAIOStreamsOnly == nil {
		eff.Display.BypassFilteringForAIOStreamsOnly = models.BoolPtr(g.Display.BypassFilteringForAIOStreamsOnly)
	}
	if eff.Display.ShowStreamSourceInfo == nil {
		eff.Display.ShowStreamSourceInfo = models.BoolPtr(g.Display.ShowStreamSourceInfo)
	}
	if eff.Display.DisableMobileTopCarousel == nil {
		eff.Display.DisableMobileTopCarousel = models.BoolPtr(g.Display.DisableMobileTopCarousel)
	}
	if eff.Display.HideContinueWatchingHeroMetadata == nil {
		eff.Display.HideContinueWatchingHeroMetadata = models.BoolPtr(g.Display.HideContinueWatchingHeroMetadata)
	}
	if eff.Display.MoveDetailsRatingsToMetadata == nil {
		eff.Display.MoveDetailsRatingsToMetadata = models.BoolPtr(g.Display.MoveDetailsRatingsToMetadata)
	}
	if eff.Display.HideDetailsPoster == nil {
		eff.Display.HideDetailsPoster = models.BoolPtr(g.Display.HideDetailsPoster)
	}
	if eff.Display.ShowDetailsPrequeueFilename == nil {
		eff.Display.ShowDetailsPrequeueFilename = models.BoolPtr(g.Display.ShowDetailsPrequeueFilename)
	}
	if eff.Display.ShowDetailsSelectedTracks == nil {
		eff.Display.ShowDetailsSelectedTracks = models.BoolPtr(g.Display.ShowDetailsSelectedTracks)
	}
	if eff.Display.HideTVDrawerRail == nil {
		eff.Display.HideTVDrawerRail = models.BoolPtr(g.Display.HideTVDrawerRail)
	}
	if eff.Display.SimpleMode == nil {
		eff.Display.SimpleMode = models.BoolPtr(g.Display.SimpleMode)
	}
	if eff.Display.SimpleModeHomeShelves == nil {
		eff.Display.SimpleModeHomeShelves = models.StringSlicePtr(g.Display.SimpleModeHomeShelves)
	}
	if eff.Display.DisableTVHomeCardDimming == nil {
		eff.Display.DisableTVHomeCardDimming = models.BoolPtr(g.Display.DisableTVHomeCardDimming)
	}
	if eff.Display.EnableAnimations == nil {
		eff.Display.EnableAnimations = models.BoolPtr(g.Display.EnableAnimations)
	}
	if eff.Display.EnableHeroArtPanning == nil {
		eff.Display.EnableHeroArtPanning = models.BoolPtr(g.Display.EnableHeroArtPanning)
	}
	if eff.Display.EnableHeroArtRotation == nil {
		eff.Display.EnableHeroArtRotation = models.BoolPtr(g.Display.EnableHeroArtRotation)
	}
	if eff.Display.ShowSeriesBackdropForMissingEpisodeArt == nil {
		eff.Display.ShowSeriesBackdropForMissingEpisodeArt = models.BoolPtr(g.Display.ShowSeriesBackdropForMissingEpisodeArt)
	}

	// AnimeFiltering
	if eff.AnimeFiltering.AnimeLanguageEnabled == nil {
		eff.AnimeFiltering.AnimeLanguageEnabled = models.BoolPtr(g.AnimeFiltering.AnimeLanguageEnabled)
	}
	if eff.AnimeFiltering.AnimePreferredLanguage == nil {
		eff.AnimeFiltering.AnimePreferredLanguage = models.StringPtr(g.AnimeFiltering.AnimePreferredLanguage)
	}

	// Display
	if eff.Display.BadgeVisibility == nil {
		eff.Display.BadgeVisibility = g.Display.BadgeVisibility
	}
	if eff.Display.NavigationTabVisibility == nil {
		eff.Display.NavigationTabVisibility = g.Display.NavigationTabVisibility
	}
	if eff.Display.WatchStateIconStyle == "" {
		eff.Display.WatchStateIconStyle = g.Display.WatchStateIconStyle
	}
	if eff.Display.IncludeUnreleasedMoviesInLists == nil {
		eff.Display.IncludeUnreleasedMoviesInLists = models.BoolPtr(g.Display.IncludeUnreleasedMoviesInLists)
	}
	if eff.Display.IncludeUnreleasedShowsInLists == nil {
		eff.Display.IncludeUnreleasedShowsInLists = models.BoolPtr(g.Display.IncludeUnreleasedShowsInLists)
	}
	if eff.Display.IncludeUnreleasedMoviesInSearch == nil {
		eff.Display.IncludeUnreleasedMoviesInSearch = models.BoolPtr(g.Display.IncludeUnreleasedMoviesInSearch)
	}
	if eff.Display.IncludeUnreleasedShowsInSearch == nil {
		eff.Display.IncludeUnreleasedShowsInSearch = models.BoolPtr(g.Display.IncludeUnreleasedShowsInSearch)
	}
	if eff.Display.AppLanguage == "" {
		eff.Display.AppLanguage = g.Display.AppLanguage
	}
	if eff.Display.Appearance.FontScale == nil {
		eff.Display.Appearance.FontScale = g.Display.Appearance.FontScale
	}
	if eff.Display.Appearance.AccentColor == "" {
		eff.Display.Appearance.AccentColor = g.Display.Appearance.AccentColor
	}
	if eff.Display.Appearance.TextColor == "" {
		eff.Display.Appearance.TextColor = g.Display.Appearance.TextColor
	}
	if eff.Display.Appearance.SecondaryTextColor == "" {
		eff.Display.Appearance.SecondaryTextColor = g.Display.Appearance.SecondaryTextColor
	}
	if eff.Display.Appearance.ModalBackgroundColor == "" {
		eff.Display.Appearance.ModalBackgroundColor = g.Display.Appearance.ModalBackgroundColor
	}
	if eff.Display.Appearance.ButtonStyle == "" {
		eff.Display.Appearance.ButtonStyle = g.Display.Appearance.ButtonStyle
	}
	if eff.Display.Appearance.ButtonRadius == "" {
		eff.Display.Appearance.ButtonRadius = g.Display.Appearance.ButtonRadius
	}
	if eff.Display.Appearance.HighContrast == nil {
		eff.Display.Appearance.HighContrast = g.Display.Appearance.HighContrast
	}
	if eff.Display.Appearance.ReduceOverlays == nil {
		eff.Display.Appearance.ReduceOverlays = g.Display.Appearance.ReduceOverlays
	}

	// HomeShelves
	eff.HomeShelves.Views = config.MergeHomeViews(g.HomeShelves.Views, eff.HomeShelves.Views)
	if len(eff.HomeShelves.Shelves) == 0 {
		eff.HomeShelves.Shelves = config.CloneShelfConfigs(g.HomeShelves.Shelves)
	} else {
		eff.HomeShelves.Shelves = mergeShelvesWithGlobal(eff.HomeShelves.Shelves, g.HomeShelves.Shelves)
	}
	if eff.HomeShelves.ExploreCardPosition == "" {
		eff.HomeShelves.ExploreCardPosition = string(g.HomeShelves.ExploreCardPosition)
	}
	if eff.HomeShelves.ItemCap <= 0 {
		eff.HomeShelves.ItemCap = g.HomeShelves.ItemCap
	}
	if eff.HomeShelves.HomeShelfFocusModel == "" {
		eff.HomeShelves.HomeShelfFocusModel = g.HomeShelves.HomeShelfFocusModel
	}
	if eff.HomeShelves.HomeShelfFocusModel != "center" && eff.HomeShelves.HomeShelfFocusModel != "right" {
		eff.HomeShelves.HomeShelfFocusModel = "left"
	}
	if eff.HomeShelves.MobileTopShelfMode == "" {
		eff.HomeShelves.MobileTopShelfMode = g.HomeShelves.MobileTopShelfMode
	}
	if eff.HomeShelves.MobileTopShelfSourceID == "" {
		eff.HomeShelves.MobileTopShelfSourceID = g.HomeShelves.MobileTopShelfSourceID
	}
	if eff.HomeShelves.TVTopShelfMode == "" {
		eff.HomeShelves.TVTopShelfMode = g.HomeShelves.TVTopShelfMode
	}
	if eff.HomeShelves.TVTopShelfSourceID == "" {
		eff.HomeShelves.TVTopShelfSourceID = g.HomeShelves.TVTopShelfSourceID
	}
	if eff.HomeShelves.DisableTvLandscapeCardExpansion == nil {
		eff.HomeShelves.DisableTvLandscapeCardExpansion = models.BoolPtr(g.HomeShelves.DisableTvLandscapeCardExpansion)
	}
	if eff.HomeShelves.HomeShelfScale == nil || *eff.HomeShelves.HomeShelfScale <= 0 {
		eff.HomeShelves.HomeShelfScale = models.FloatPtr(g.HomeShelves.HomeShelfScale)
	}
	if eff.HomeShelves.HomeShelfScale != nil {
		if *eff.HomeShelves.HomeShelfScale < 0.5 {
			eff.HomeShelves.HomeShelfScale = models.FloatPtr(0.5)
		} else if *eff.HomeShelves.HomeShelfScale > 1.0 {
			eff.HomeShelves.HomeShelfScale = models.FloatPtr(1.0)
		}
	}
	if eff.HomeShelves.HomeHeroScale == nil || *eff.HomeShelves.HomeHeroScale <= 0 {
		eff.HomeShelves.HomeHeroScale = models.FloatPtr(g.HomeShelves.HomeHeroScale)
	}
	if eff.HomeShelves.HomeHeroScale != nil {
		if *eff.HomeShelves.HomeHeroScale < 0.5 {
			eff.HomeShelves.HomeHeroScale = models.FloatPtr(0.5)
		} else if *eff.HomeShelves.HomeHeroScale > 1.0 {
			eff.HomeShelves.HomeHeroScale = models.FloatPtr(1.0)
		}
	}

	// Network
	if eff.Network.HomeWifiSSID == "" {
		eff.Network.HomeWifiSSID = g.Network.HomeWifiSSID
	}
	if eff.Network.HomeBackendUrl == "" {
		eff.Network.HomeBackendUrl = g.Network.HomeBackendUrl
	}
	if eff.Network.RemoteBackendUrl == "" {
		eff.Network.RemoteBackendUrl = g.Network.RemoteBackendUrl
	}

	return eff
}

// stripProfileSettings removes fields from a profile that match the global settings.
// Returns true if anything was stripped.
func (s *Service) stripProfileSettings(us *models.UserSettings, g config.Settings) bool {
	changed := false
	changed = stripPlayback(&us.Playback, g.Playback) || changed
	changed = stripFiltering(&us.Filtering, g.Filtering) || changed
	changed = stripHomeShelves(&us.HomeShelves, g.HomeShelves) || changed
	changed = stripDisplay(&us.Display, g.Display) || changed
	changed = stripAnimeFiltering(&us.AnimeFiltering, g.AnimeFiltering) || changed
	changed = stripNetwork(&us.Network, g.Network) || changed
	changed = stripMetadata(&us.Metadata, g.Metadata) || changed
	changed = stripRanking(&us.Ranking, g.Ranking) || changed
	// LiveTV channel lists (HiddenChannels, FavoriteChannels, SelectedCategories) are inherently per-user — never strip.
	// Calendar has no global equivalent — never strip.
	return changed
}

func stripMetadata(m *models.MetadataSettings, g config.MetadataSettings) bool {
	if m.PrimaryLanguage != "" && m.PrimaryLanguage == g.EffectivePrimaryLanguage() {
		m.PrimaryLanguage = ""
		return true
	}
	return false
}
