package user_settings

import (
	"slices"

	"novastream/config"
	"novastream/models"
)

func stripPlayback(p *models.PlaybackSettings, g config.PlaybackSettings) bool {
	changed := false
	if p.PreferredPlayer != "" && p.PreferredPlayer == g.PreferredPlayer {
		p.PreferredPlayer = ""
		changed = true
	}
	if p.PreferredAudioLanguage != "" && p.PreferredAudioLanguage == g.PreferredAudioLanguage {
		p.PreferredAudioLanguage = ""
		changed = true
	}
	if p.PreferredSubtitleLanguage != "" && p.PreferredSubtitleLanguage == g.PreferredSubtitleLanguage {
		p.PreferredSubtitleLanguage = ""
		changed = true
	}
	if p.AllowedTrackLanguages != nil && slices.Equal(*p.AllowedTrackLanguages, g.AllowedTrackLanguages) {
		p.AllowedTrackLanguages = nil
		changed = true
	}
	if p.PreferredSubtitleMode != "" && p.PreferredSubtitleMode == g.PreferredSubtitleMode {
		p.PreferredSubtitleMode = ""
		changed = true
	}
	if p.PauseWhenAppInactive != nil && *p.PauseWhenAppInactive == g.PauseWhenAppInactive {
		p.PauseWhenAppInactive = nil
		changed = true
	}
	if p.SubtitleSize != 0 && p.SubtitleSize == g.SubtitleSize {
		p.SubtitleSize = 0
		changed = true
	}
	if p.SubtitleUseCropDetectPosition != nil && *p.SubtitleUseCropDetectPosition == g.SubtitleUseCropDetectPosition {
		p.SubtitleUseCropDetectPosition = nil
		changed = true
	}
	if p.SubtitleColor != "" && p.SubtitleColor == g.SubtitleColor {
		p.SubtitleColor = ""
		changed = true
	}
	if p.SubtitleOpacity != nil && *p.SubtitleOpacity == g.SubtitleOpacity {
		p.SubtitleOpacity = nil
		changed = true
	}
	if p.SubtitleFont != nil && *p.SubtitleFont == g.SubtitleFont {
		p.SubtitleFont = nil
		changed = true
	}
	if p.SubtitleBold != nil && *p.SubtitleBold == g.SubtitleBold {
		p.SubtitleBold = nil
		changed = true
	}
	if p.SubtitleOutlineEnabled != nil && *p.SubtitleOutlineEnabled == g.SubtitleOutlineEnabled {
		p.SubtitleOutlineEnabled = nil
		changed = true
	}
	if p.SubtitleOutlineColor != "" && p.SubtitleOutlineColor == g.SubtitleOutlineColor {
		p.SubtitleOutlineColor = ""
		changed = true
	}
	if p.SubtitleOutlineWeight != nil && *p.SubtitleOutlineWeight == g.SubtitleOutlineWeight {
		p.SubtitleOutlineWeight = nil
		changed = true
	}
	if p.SubtitleBackgroundEnabled != nil && *p.SubtitleBackgroundEnabled == g.SubtitleBackgroundEnabled {
		p.SubtitleBackgroundEnabled = nil
		changed = true
	}
	if p.SubtitleBackgroundColor != "" && p.SubtitleBackgroundColor == g.SubtitleBackgroundColor {
		p.SubtitleBackgroundColor = ""
		changed = true
	}
	if p.SubtitleBackgroundOpacity != nil && *p.SubtitleBackgroundOpacity == g.SubtitleBackgroundOpacity {
		p.SubtitleBackgroundOpacity = nil
		changed = true
	}
	if p.SeekForwardSeconds != 0 && p.SeekForwardSeconds == g.SeekForwardSeconds {
		p.SeekForwardSeconds = 0
		changed = true
	}
	if p.SeekBackwardSeconds != 0 && p.SeekBackwardSeconds == g.SeekBackwardSeconds {
		p.SeekBackwardSeconds = 0
		changed = true
	}
	if p.ForceAACTranscoding != nil && *p.ForceAACTranscoding == g.ForceAACTranscoding {
		p.ForceAACTranscoding = nil
		changed = true
	}
	if p.AutoPlayTrailersTV != nil && *p.AutoPlayTrailersTV == g.AutoPlayTrailersTV {
		p.AutoPlayTrailersTV = nil
		changed = true
	}
	if p.UseLoadingScreen != nil && *p.UseLoadingScreen == g.UseLoadingScreen {
		p.UseLoadingScreen = nil
		changed = true
	}
	if p.RewindOnResumeFromPause != nil && *p.RewindOnResumeFromPause == g.RewindOnResumeFromPause {
		p.RewindOnResumeFromPause = nil
		changed = true
	}
	if p.RewindOnPlaybackStart != nil && *p.RewindOnPlaybackStart == g.RewindOnPlaybackStart {
		p.RewindOnPlaybackStart = nil
		changed = true
	}
	globalCreditsAutoSkip := g.CreditsAutoSkip || g.CreditsDetection
	if p.CreditsAutoSkip != nil && *p.CreditsAutoSkip == globalCreditsAutoSkip {
		p.CreditsAutoSkip = nil
		changed = true
	}
	if p.CreditsDetectionEnabled != nil && *p.CreditsDetectionEnabled == g.CreditsDetectionEnabled {
		p.CreditsDetectionEnabled = nil
		changed = true
	}
	if p.ScrobbleStartDelaySeconds != nil && *p.ScrobbleStartDelaySeconds == g.ScrobbleStartDelaySeconds {
		p.ScrobbleStartDelaySeconds = nil
		changed = true
	}
	if p.StreamMigrationEnabled != nil && *p.StreamMigrationEnabled == g.StreamMigrationEnabled {
		p.StreamMigrationEnabled = nil
		changed = true
	}
	if p.MatchFrameRate != nil && *p.MatchFrameRate == g.MatchFrameRate {
		p.MatchFrameRate = nil
		changed = true
	}
	if p.LiveClosedCaptionExtraction != nil && *p.LiveClosedCaptionExtraction == g.LiveClosedCaptionExtraction {
		p.LiveClosedCaptionExtraction = nil
		changed = true
	}
	if p.DisablePrequeue != nil && *p.DisablePrequeue == g.DisablePrequeue {
		p.DisablePrequeue = nil
		changed = true
	}
	if p.PrerollMode != "" && p.PrerollMode == g.PrerollMode && p.PrerollAssetID == g.PrerollAssetID {
		p.PrerollMode = ""
		p.PrerollAssetID = ""
		changed = true
	}
	if p.PrerollMediaScope != "" && p.PrerollMediaScope == g.PrerollMediaScope {
		p.PrerollMediaScope = ""
		changed = true
	}
	if p.WatchlistAutoRemoveMovies != "" && p.WatchlistAutoRemoveMovies == g.WatchlistAutoRemoveMovies {
		p.WatchlistAutoRemoveMovies = ""
		changed = true
	}
	if p.WatchlistAutoRemoveShows != "" && p.WatchlistAutoRemoveShows == g.WatchlistAutoRemoveShows {
		p.WatchlistAutoRemoveShows = ""
		changed = true
	}
	if p.PrerollSkipIfPrequeueReady != nil && *p.PrerollSkipIfPrequeueReady == g.PrerollSkipIfPrequeueReady {
		p.PrerollSkipIfPrequeueReady = nil
		changed = true
	}
	if p.IgnoreDVCompatibilityCheck != nil && *p.IgnoreDVCompatibilityCheck == g.IgnoreDVCompatibilityCheck {
		p.IgnoreDVCompatibilityCheck = nil
		changed = true
	}
	if p.MaxResultsPerResolution != nil && *p.MaxResultsPerResolution == g.MaxResultsPerResolution {
		p.MaxResultsPerResolution = nil
		changed = true
	}
	return changed
}

func stripFiltering(f *models.FilterSettings, g config.FilterSettings) bool {
	changed := false
	if f.MaxSizeMovieGB != nil && *f.MaxSizeMovieGB == g.MaxSizeMovieGB {
		f.MaxSizeMovieGB = nil
		changed = true
	}
	if f.MaxSizeEpisodeGB != nil && *f.MaxSizeEpisodeGB == g.MaxSizeEpisodeGB {
		f.MaxSizeEpisodeGB = nil
		changed = true
	}
	if f.MaxResolution != nil && *f.MaxResolution == g.MaxResolution {
		f.MaxResolution = nil
		changed = true
	}
	if f.HDRDVPolicy != "" && string(f.HDRDVPolicy) == string(g.HDRDVPolicy) {
		f.HDRDVPolicy = ""
		changed = true
	}
	if f.RequiredTerms != nil && stringSliceEqualUnordered(f.RequiredTerms, g.RequiredTerms) {
		f.RequiredTerms = nil
		changed = true
	}
	if f.FilterOutTerms != nil && stringSliceEqualUnordered(f.FilterOutTerms, g.FilterOutTerms) {
		f.FilterOutTerms = nil
		changed = true
	}
	if f.PreferredTerms != nil && stringSliceEqualUnordered(f.PreferredTerms, g.PreferredTerms) {
		f.PreferredTerms = nil
		changed = true
	}
	if f.NonPreferredTerms != nil && stringSliceEqualUnordered(f.NonPreferredTerms, g.NonPreferredTerms) {
		f.NonPreferredTerms = nil
		changed = true
	}
	if f.DownloadPreferredTerms != nil && stringSliceEqualUnordered(f.DownloadPreferredTerms, g.DownloadPreferredTerms) {
		f.DownloadPreferredTerms = nil
		changed = true
	}
	if f.PreferredScraper != nil && *f.PreferredScraper == g.PreferredScraper {
		f.PreferredScraper = nil
		changed = true
	}
	if f.ServicePriority != nil && *f.ServicePriority == string(g.ServicePriority) {
		f.ServicePriority = nil
		changed = true
	}
	if f.UnknownTrackPolicy != "" && f.UnknownTrackPolicy == string(g.UnknownTrackPolicy) {
		f.UnknownTrackPolicy = ""
		changed = true
	}
	if f.AdaptivePlaybackEnabled != nil && *f.AdaptivePlaybackEnabled == g.AdaptivePlaybackEnabled {
		f.AdaptivePlaybackEnabled = nil
		changed = true
	}
	if f.AdaptiveTargetBufferFactor != nil && *f.AdaptiveTargetBufferFactor == g.AdaptiveTargetBufferFactor {
		f.AdaptiveTargetBufferFactor = nil
		changed = true
	}
	if f.RealDebridRestrictedTermsFilterEnabled != nil && *f.RealDebridRestrictedTermsFilterEnabled == g.RealDebridRestrictedTermsFilterEnabled {
		f.RealDebridRestrictedTermsFilterEnabled = nil
		changed = true
	}
	return changed
}

func stripHomeShelves(h *models.HomeShelvesSettings, g config.HomeShelvesSettings) bool {
	changed := false
	if len(h.Shelves) == 0 {
		// continue checking scalar home shelf options
	} else if shelfConfigsEqual(h.Shelves, g.Shelves) {
		h.Shelves = nil
		changed = true
	}
	if h.ExploreCardPosition != "" && h.ExploreCardPosition == string(g.ExploreCardPosition) {
		h.ExploreCardPosition = ""
		changed = true
	}
	if h.ItemCap != 0 && h.ItemCap == g.ItemCap {
		h.ItemCap = 0
		changed = true
	}
	if h.HomeShelfFocusModel != "" && h.HomeShelfFocusModel == g.HomeShelfFocusModel {
		h.HomeShelfFocusModel = ""
		changed = true
	}
	if h.MobileTopShelfMode != "" && normalizeHomeTopShelfMode(h.MobileTopShelfMode) == normalizeHomeTopShelfMode(g.MobileTopShelfMode) {
		h.MobileTopShelfMode = ""
		changed = true
	}
	if h.MobileTopShelfSourceID != "" && h.MobileTopShelfSourceID == g.MobileTopShelfSourceID {
		h.MobileTopShelfSourceID = ""
		changed = true
	}
	if h.TVTopShelfMode != "" && normalizeHomeTopShelfMode(h.TVTopShelfMode) == normalizeHomeTopShelfMode(g.TVTopShelfMode) {
		h.TVTopShelfMode = ""
		changed = true
	}
	if h.TVTopShelfSourceID != "" && h.TVTopShelfSourceID == g.TVTopShelfSourceID {
		h.TVTopShelfSourceID = ""
		changed = true
	}
	if h.DisableTvLandscapeCardExpansion != nil && *h.DisableTvLandscapeCardExpansion == g.DisableTvLandscapeCardExpansion {
		h.DisableTvLandscapeCardExpansion = nil
		changed = true
	}
	if h.HomeShelfScale != nil && *h.HomeShelfScale == g.HomeShelfScale {
		h.HomeShelfScale = nil
		changed = true
	}
	if h.HomeHeroScale != nil && *h.HomeHeroScale == g.HomeHeroScale {
		h.HomeHeroScale = nil
		changed = true
	}
	return changed
}

func normalizeHomeTopShelfMode(mode string) string {
	if mode == "" {
		return "default"
	}
	return mode
}

func stripDisplay(d *models.DisplaySettings, g config.DisplaySettings) bool {
	changed := false
	if d.BadgeVisibility != nil && stringSliceEqualOrdered(d.BadgeVisibility, g.BadgeVisibility) {
		d.BadgeVisibility = nil
		changed = true
	}
	if d.NavigationTabVisibility != nil && stringSliceEqualUnordered(d.NavigationTabVisibility, g.NavigationTabVisibility) {
		d.NavigationTabVisibility = nil
		changed = true
	}
	if d.WatchStateIconStyle != "" && d.WatchStateIconStyle == g.WatchStateIconStyle {
		d.WatchStateIconStyle = ""
		changed = true
	}
	if d.IncludeUnreleasedMoviesInLists != nil && *d.IncludeUnreleasedMoviesInLists == g.IncludeUnreleasedMoviesInLists {
		d.IncludeUnreleasedMoviesInLists = nil
		changed = true
	}
	if d.IncludeUnreleasedShowsInLists != nil && *d.IncludeUnreleasedShowsInLists == g.IncludeUnreleasedShowsInLists {
		d.IncludeUnreleasedShowsInLists = nil
		changed = true
	}
	if d.IncludeUnreleasedMoviesInSearch != nil && *d.IncludeUnreleasedMoviesInSearch == g.IncludeUnreleasedMoviesInSearch {
		d.IncludeUnreleasedMoviesInSearch = nil
		changed = true
	}
	if d.IncludeUnreleasedShowsInSearch != nil && *d.IncludeUnreleasedShowsInSearch == g.IncludeUnreleasedShowsInSearch {
		d.IncludeUnreleasedShowsInSearch = nil
		changed = true
	}
	if d.BypassFilteringForAIOStreamsOnly != nil && *d.BypassFilteringForAIOStreamsOnly == g.BypassFilteringForAIOStreamsOnly {
		d.BypassFilteringForAIOStreamsOnly = nil
		changed = true
	}
	if d.ShowStreamSourceInfo != nil && *d.ShowStreamSourceInfo == g.ShowStreamSourceInfo {
		d.ShowStreamSourceInfo = nil
		changed = true
	}
	if d.DisableMobileTopCarousel != nil && *d.DisableMobileTopCarousel == g.DisableMobileTopCarousel {
		d.DisableMobileTopCarousel = nil
		changed = true
	}
	if d.HideContinueWatchingHeroMetadata != nil && *d.HideContinueWatchingHeroMetadata == g.HideContinueWatchingHeroMetadata {
		d.HideContinueWatchingHeroMetadata = nil
		changed = true
	}
	if d.MoveDetailsRatingsToMetadata != nil && *d.MoveDetailsRatingsToMetadata == g.MoveDetailsRatingsToMetadata {
		d.MoveDetailsRatingsToMetadata = nil
		changed = true
	}
	if d.HideDetailsPoster != nil && *d.HideDetailsPoster == g.HideDetailsPoster {
		d.HideDetailsPoster = nil
		changed = true
	}
	if d.ShowDetailsPrequeueFilename != nil && *d.ShowDetailsPrequeueFilename == g.ShowDetailsPrequeueFilename {
		d.ShowDetailsPrequeueFilename = nil
		changed = true
	}
	if d.ShowDetailsSelectedTracks != nil && *d.ShowDetailsSelectedTracks == g.ShowDetailsSelectedTracks {
		d.ShowDetailsSelectedTracks = nil
		changed = true
	}
	if d.HideTVDrawerRail != nil && *d.HideTVDrawerRail == g.HideTVDrawerRail {
		d.HideTVDrawerRail = nil
		changed = true
	}
	if d.SimpleMode != nil && *d.SimpleMode == g.SimpleMode {
		d.SimpleMode = nil
		changed = true
	}
	if d.SimpleModeHomeShelves != nil && stringSliceEqualOrdered(*d.SimpleModeHomeShelves, g.SimpleModeHomeShelves) {
		d.SimpleModeHomeShelves = nil
		changed = true
	}
	if d.DisableTVHomeCardDimming != nil && *d.DisableTVHomeCardDimming == g.DisableTVHomeCardDimming {
		d.DisableTVHomeCardDimming = nil
		changed = true
	}
	if d.EnableAnimations != nil && *d.EnableAnimations == g.EnableAnimations {
		d.EnableAnimations = nil
		changed = true
	}
	if d.EnableHeroArtPanning != nil && *d.EnableHeroArtPanning == g.EnableHeroArtPanning {
		d.EnableHeroArtPanning = nil
		changed = true
	}
	if d.EnableHeroArtRotation != nil && *d.EnableHeroArtRotation == g.EnableHeroArtRotation {
		d.EnableHeroArtRotation = nil
		changed = true
	}
	if d.ShowSeriesBackdropForMissingEpisodeArt != nil && *d.ShowSeriesBackdropForMissingEpisodeArt == g.ShowSeriesBackdropForMissingEpisodeArt {
		d.ShowSeriesBackdropForMissingEpisodeArt = nil
		changed = true
	}
	if d.AppLanguage != "" && d.AppLanguage == g.AppLanguage {
		d.AppLanguage = ""
		changed = true
	}
	if d.Appearance.FontScale != nil && g.Appearance.FontScale != nil && *d.Appearance.FontScale == *g.Appearance.FontScale {
		d.Appearance.FontScale = nil
		changed = true
	}
	if d.Appearance.AccentColor != "" && d.Appearance.AccentColor == g.Appearance.AccentColor {
		d.Appearance.AccentColor = ""
		changed = true
	}
	if d.Appearance.TextColor != "" && d.Appearance.TextColor == g.Appearance.TextColor {
		d.Appearance.TextColor = ""
		changed = true
	}
	if d.Appearance.SecondaryTextColor != "" && d.Appearance.SecondaryTextColor == g.Appearance.SecondaryTextColor {
		d.Appearance.SecondaryTextColor = ""
		changed = true
	}
	if d.Appearance.BackgroundColor != "" && d.Appearance.BackgroundColor == g.Appearance.BackgroundColor {
		d.Appearance.BackgroundColor = ""
		changed = true
	}
	if d.Appearance.ModalBackgroundColor != "" && d.Appearance.ModalBackgroundColor == g.Appearance.ModalBackgroundColor {
		d.Appearance.ModalBackgroundColor = ""
		changed = true
	}
	if d.Appearance.ButtonStyle != "" && d.Appearance.ButtonStyle == g.Appearance.ButtonStyle {
		d.Appearance.ButtonStyle = ""
		changed = true
	}
	if d.Appearance.ButtonRadius != "" && d.Appearance.ButtonRadius == g.Appearance.ButtonRadius {
		d.Appearance.ButtonRadius = ""
		changed = true
	}
	if d.Appearance.HighContrast != nil && g.Appearance.HighContrast != nil && *d.Appearance.HighContrast == *g.Appearance.HighContrast {
		d.Appearance.HighContrast = nil
		changed = true
	}
	if d.Appearance.ReduceOverlays != nil && g.Appearance.ReduceOverlays != nil && *d.Appearance.ReduceOverlays == *g.Appearance.ReduceOverlays {
		d.Appearance.ReduceOverlays = nil
		changed = true
	}
	return changed
}

func stripAnimeFiltering(a *models.AnimeFilteringSettings, g config.AnimeFilteringSettings) bool {
	changed := false
	if a.AnimeLanguageEnabled != nil && *a.AnimeLanguageEnabled == g.AnimeLanguageEnabled {
		a.AnimeLanguageEnabled = nil
		changed = true
	}
	if a.AnimePreferredLanguage != nil && *a.AnimePreferredLanguage == g.AnimePreferredLanguage {
		a.AnimePreferredLanguage = nil
		changed = true
	}
	return changed
}

func stripNetwork(n *models.NetworkSettings, g config.NetworkSettings) bool {
	// Network settings are inherently per-device — skip stripping
	return false
}
