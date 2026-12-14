package user_settings

import (
	"slices"

	"novastream/config"
	"novastream/models"
)

func stripRanking(r **models.UserRankingSettings, g config.RankingSettings) bool {
	if *r == nil {
		return false
	}

	changed := false
	if len((*r).Criteria) > 0 && userRankingCriteriaMatch((*r).Criteria, g.Criteria) {
		(*r).Criteria = nil
		changed = true
	}
	if (*r).SplitByService != nil && *(*r).SplitByService == g.SplitByService {
		(*r).SplitByService = nil
		changed = true
	}
	if (*r).NewestReleaseFirst != nil && *(*r).NewestReleaseFirst == g.NewestReleaseFirst {
		(*r).NewestReleaseFirst = nil
		changed = true
	}
	if (*r).PreferSameRelease != nil && *(*r).PreferSameRelease == g.PreferSameRelease {
		(*r).PreferSameRelease = nil
		changed = true
	}

	debridGlobal := g
	if g.SplitByService && g.Debrid != nil {
		debridGlobal = *g.Debrid
	}
	if stripRanking(&(*r).Debrid, debridGlobal) {
		changed = true
	}

	usenetGlobal := g
	if g.SplitByService && g.Usenet != nil {
		usenetGlobal = *g.Usenet
	}
	if stripRanking(&(*r).Usenet, usenetGlobal) {
		changed = true
	}

	if userRankingSettingsEmpty(*r) {
		*r = nil
		changed = true
	}
	return changed
}

func userRankingCriteriaMatch(criteria []models.UserRankingCriterion, global []config.RankingCriterion) bool {
	// Each profile criterion is an override, so it is redundant when every value
	// it specifies already matches the inherited criterion with the same ID.
	globalByID := make(map[config.RankingCriterionID]config.RankingCriterion)
	for _, gc := range global {
		globalByID[gc.ID] = gc
	}
	for _, uc := range criteria {
		gc, ok := globalByID[uc.ID]
		if !ok {
			return false
		}
		if uc.Enabled != nil && *uc.Enabled != gc.Enabled {
			return false
		}
		if uc.Order != nil && *uc.Order != gc.Order {
			return false
		}
	}
	return true
}

func userRankingSettingsEmpty(r *models.UserRankingSettings) bool {
	return r == nil || (len(r.Criteria) == 0 && r.NewestReleaseFirst == nil && r.PreferSameRelease == nil && r.SplitByService == nil && r.Debrid == nil && r.Usenet == nil)
}

// stripClientSettings removes client overrides that match their parent profile's effective value.
func stripClientSettings(cs *models.ClientFilterSettings, eff models.UserSettings) bool {
	changed := false

	// Home screen
	if cs.HomeShelfFocusModel != nil && *cs.HomeShelfFocusModel == eff.HomeShelves.HomeShelfFocusModel {
		cs.HomeShelfFocusModel = nil
		changed = true
	}

	// Playback
	if cs.PreferredPlayer != nil && *cs.PreferredPlayer == eff.Playback.PreferredPlayer {
		cs.PreferredPlayer = nil
		changed = true
	}
	if cs.PreferredAudioLanguage != nil && *cs.PreferredAudioLanguage == eff.Playback.PreferredAudioLanguage {
		cs.PreferredAudioLanguage = nil
		changed = true
	}
	if cs.PreferredSubtitleLanguage != nil && *cs.PreferredSubtitleLanguage == eff.Playback.PreferredSubtitleLanguage {
		cs.PreferredSubtitleLanguage = nil
		changed = true
	}
	if cs.AllowedTrackLanguages != nil && eff.Playback.AllowedTrackLanguages != nil && slices.Equal(*cs.AllowedTrackLanguages, *eff.Playback.AllowedTrackLanguages) {
		cs.AllowedTrackLanguages = nil
		changed = true
	}
	if cs.PreferredSubtitleMode != nil && *cs.PreferredSubtitleMode == eff.Playback.PreferredSubtitleMode {
		cs.PreferredSubtitleMode = nil
		changed = true
	}
	if cs.PauseWhenAppInactive != nil && eff.Playback.PauseWhenAppInactive != nil && *cs.PauseWhenAppInactive == *eff.Playback.PauseWhenAppInactive {
		cs.PauseWhenAppInactive = nil
		changed = true
	}
	if cs.UseLoadingScreen != nil && eff.Playback.UseLoadingScreen != nil && *cs.UseLoadingScreen == *eff.Playback.UseLoadingScreen {
		cs.UseLoadingScreen = nil
		changed = true
	}
	if cs.SubtitleSize != nil && *cs.SubtitleSize == eff.Playback.SubtitleSize {
		cs.SubtitleSize = nil
		changed = true
	}
	if cs.SubtitleUseCropDetectPosition != nil && eff.Playback.SubtitleUseCropDetectPosition != nil && *cs.SubtitleUseCropDetectPosition == *eff.Playback.SubtitleUseCropDetectPosition {
		cs.SubtitleUseCropDetectPosition = nil
		changed = true
	}
	if cs.SubtitleColor != nil && *cs.SubtitleColor == eff.Playback.SubtitleColor {
		cs.SubtitleColor = nil
		changed = true
	}
	if cs.SubtitleOpacity != nil && eff.Playback.SubtitleOpacity != nil && *cs.SubtitleOpacity == *eff.Playback.SubtitleOpacity {
		cs.SubtitleOpacity = nil
		changed = true
	}
	if cs.SubtitleFont != nil && eff.Playback.SubtitleFont != nil && *cs.SubtitleFont == *eff.Playback.SubtitleFont {
		cs.SubtitleFont = nil
		changed = true
	}
	if cs.SubtitleBold != nil && eff.Playback.SubtitleBold != nil && *cs.SubtitleBold == *eff.Playback.SubtitleBold {
		cs.SubtitleBold = nil
		changed = true
	}
	if cs.SubtitleOutlineEnabled != nil && eff.Playback.SubtitleOutlineEnabled != nil && *cs.SubtitleOutlineEnabled == *eff.Playback.SubtitleOutlineEnabled {
		cs.SubtitleOutlineEnabled = nil
		changed = true
	}
	if cs.SubtitleOutlineColor != nil && *cs.SubtitleOutlineColor == eff.Playback.SubtitleOutlineColor {
		cs.SubtitleOutlineColor = nil
		changed = true
	}
	if cs.SubtitleOutlineWeight != nil && eff.Playback.SubtitleOutlineWeight != nil && *cs.SubtitleOutlineWeight == *eff.Playback.SubtitleOutlineWeight {
		cs.SubtitleOutlineWeight = nil
		changed = true
	}
	if cs.SubtitleBackgroundEnabled != nil && eff.Playback.SubtitleBackgroundEnabled != nil && *cs.SubtitleBackgroundEnabled == *eff.Playback.SubtitleBackgroundEnabled {
		cs.SubtitleBackgroundEnabled = nil
		changed = true
	}
	if cs.SubtitleBackgroundColor != nil && *cs.SubtitleBackgroundColor == eff.Playback.SubtitleBackgroundColor {
		cs.SubtitleBackgroundColor = nil
		changed = true
	}
	if cs.SubtitleBackgroundOpacity != nil && eff.Playback.SubtitleBackgroundOpacity != nil && *cs.SubtitleBackgroundOpacity == *eff.Playback.SubtitleBackgroundOpacity {
		cs.SubtitleBackgroundOpacity = nil
		changed = true
	}
	if cs.SeekForwardSeconds != nil && *cs.SeekForwardSeconds == eff.Playback.SeekForwardSeconds {
		cs.SeekForwardSeconds = nil
		changed = true
	}
	if cs.SeekBackwardSeconds != nil && *cs.SeekBackwardSeconds == eff.Playback.SeekBackwardSeconds {
		cs.SeekBackwardSeconds = nil
		changed = true
	}
	if cs.ForceAACTranscoding != nil && eff.Playback.ForceAACTranscoding != nil && *cs.ForceAACTranscoding == *eff.Playback.ForceAACTranscoding {
		cs.ForceAACTranscoding = nil
		changed = true
	}
	if cs.AutoPlayTrailersTV != nil && eff.Playback.AutoPlayTrailersTV != nil && *cs.AutoPlayTrailersTV == *eff.Playback.AutoPlayTrailersTV {
		cs.AutoPlayTrailersTV = nil
		changed = true
	}
	if cs.RewindOnResumeFromPause != nil && eff.Playback.RewindOnResumeFromPause != nil && *cs.RewindOnResumeFromPause == *eff.Playback.RewindOnResumeFromPause {
		cs.RewindOnResumeFromPause = nil
		changed = true
	}
	if cs.RewindOnPlaybackStart != nil && eff.Playback.RewindOnPlaybackStart != nil && *cs.RewindOnPlaybackStart == *eff.Playback.RewindOnPlaybackStart {
		cs.RewindOnPlaybackStart = nil
		changed = true
	}
	if cs.IgnoreDVCompatibilityCheck != nil && eff.Playback.IgnoreDVCompatibilityCheck != nil && *cs.IgnoreDVCompatibilityCheck == *eff.Playback.IgnoreDVCompatibilityCheck {
		cs.IgnoreDVCompatibilityCheck = nil
		changed = true
	}
	if cs.CreditsDetectionEnabled != nil && eff.Playback.CreditsDetectionEnabled != nil && *cs.CreditsDetectionEnabled == *eff.Playback.CreditsDetectionEnabled {
		cs.CreditsDetectionEnabled = nil
		changed = true
	}
	if cs.CreditsAutoSkip != nil && eff.Playback.CreditsAutoSkip != nil && *cs.CreditsAutoSkip == *eff.Playback.CreditsAutoSkip {
		cs.CreditsAutoSkip = nil
		changed = true
	}
	if cs.ScrobbleStartDelaySeconds != nil && eff.Playback.ScrobbleStartDelaySeconds != nil && *cs.ScrobbleStartDelaySeconds == *eff.Playback.ScrobbleStartDelaySeconds {
		cs.ScrobbleStartDelaySeconds = nil
		changed = true
	}
	if cs.StreamMigrationEnabled != nil && eff.Playback.StreamMigrationEnabled != nil && *cs.StreamMigrationEnabled == *eff.Playback.StreamMigrationEnabled {
		cs.StreamMigrationEnabled = nil
		changed = true
	}
	if cs.MatchFrameRate != nil && eff.Playback.MatchFrameRate != nil && *cs.MatchFrameRate == *eff.Playback.MatchFrameRate {
		cs.MatchFrameRate = nil
		changed = true
	}
	if cs.LiveClosedCaptionExtraction != nil && eff.Playback.LiveClosedCaptionExtraction != nil && *cs.LiveClosedCaptionExtraction == *eff.Playback.LiveClosedCaptionExtraction {
		cs.LiveClosedCaptionExtraction = nil
		changed = true
	}
	if cs.DisablePrequeue != nil && eff.Playback.DisablePrequeue != nil && *cs.DisablePrequeue == *eff.Playback.DisablePrequeue {
		cs.DisablePrequeue = nil
		changed = true
	}
	if cs.PrerollMode != nil && *cs.PrerollMode == eff.Playback.PrerollMode {
		assetMatches := cs.PrerollAssetID == nil || *cs.PrerollAssetID == eff.Playback.PrerollAssetID
		if assetMatches {
			cs.PrerollMode = nil
			cs.PrerollAssetID = nil
			changed = true
		}
	}
	if cs.PrerollMediaScope != nil && *cs.PrerollMediaScope == eff.Playback.PrerollMediaScope {
		cs.PrerollMediaScope = nil
		changed = true
	}
	if cs.PrerollSkipIfPrequeueReady != nil && eff.Playback.PrerollSkipIfPrequeueReady != nil &&
		*cs.PrerollSkipIfPrequeueReady == *eff.Playback.PrerollSkipIfPrequeueReady {
		cs.PrerollSkipIfPrequeueReady = nil
		changed = true
	}
	if cs.MaxResultsPerResolution != nil && eff.Playback.MaxResultsPerResolution != nil && *cs.MaxResultsPerResolution == *eff.Playback.MaxResultsPerResolution {
		cs.MaxResultsPerResolution = nil
		changed = true
	}

	// Filtering
	if cs.MaxSizeMovieGB != nil && eff.Filtering.MaxSizeMovieGB != nil && *cs.MaxSizeMovieGB == *eff.Filtering.MaxSizeMovieGB {
		cs.MaxSizeMovieGB = nil
		changed = true
	}
	if cs.MaxSizeEpisodeGB != nil && eff.Filtering.MaxSizeEpisodeGB != nil && *cs.MaxSizeEpisodeGB == *eff.Filtering.MaxSizeEpisodeGB {
		cs.MaxSizeEpisodeGB = nil
		changed = true
	}
	if cs.MaxResolution != nil && eff.Filtering.MaxResolution != nil && *cs.MaxResolution == *eff.Filtering.MaxResolution {
		cs.MaxResolution = nil
		changed = true
	}
	if cs.HDRDVPolicy != nil && string(*cs.HDRDVPolicy) == string(eff.Filtering.HDRDVPolicy) {
		cs.HDRDVPolicy = nil
		changed = true
	}
	if cs.RequiredTerms != nil && stringSliceEqualUnordered(*cs.RequiredTerms, eff.Filtering.RequiredTerms) {
		cs.RequiredTerms = nil
		changed = true
	}
	if cs.FilterOutTerms != nil && stringSliceEqualUnordered(*cs.FilterOutTerms, eff.Filtering.FilterOutTerms) {
		cs.FilterOutTerms = nil
		changed = true
	}
	if cs.PreferredTerms != nil && stringSliceEqualUnordered(*cs.PreferredTerms, eff.Filtering.PreferredTerms) {
		cs.PreferredTerms = nil
		changed = true
	}
	if cs.NonPreferredTerms != nil && stringSliceEqualUnordered(*cs.NonPreferredTerms, eff.Filtering.NonPreferredTerms) {
		cs.NonPreferredTerms = nil
		changed = true
	}
	if cs.DownloadPreferredTerms != nil && stringSliceEqualUnordered(*cs.DownloadPreferredTerms, eff.Filtering.DownloadPreferredTerms) {
		cs.DownloadPreferredTerms = nil
		changed = true
	}
	if cs.UnknownTrackPolicy != nil && *cs.UnknownTrackPolicy == eff.Filtering.UnknownTrackPolicy {
		cs.UnknownTrackPolicy = nil
		changed = true
	}
	if cs.RealDebridRestrictedTermsFilterEnabled != nil && eff.Filtering.RealDebridRestrictedTermsFilterEnabled != nil && *cs.RealDebridRestrictedTermsFilterEnabled == *eff.Filtering.RealDebridRestrictedTermsFilterEnabled {
		cs.RealDebridRestrictedTermsFilterEnabled = nil
		changed = true
	}
	if cs.BypassFilteringForAIOStreamsOnly != nil && eff.Display.BypassFilteringForAIOStreamsOnly != nil && *cs.BypassFilteringForAIOStreamsOnly == *eff.Display.BypassFilteringForAIOStreamsOnly {
		cs.BypassFilteringForAIOStreamsOnly = nil
		changed = true
	}
	if cs.ShowStreamSourceInfo != nil && eff.Display.ShowStreamSourceInfo != nil && *cs.ShowStreamSourceInfo == *eff.Display.ShowStreamSourceInfo {
		cs.ShowStreamSourceInfo = nil
		changed = true
	}
	if cs.IncludeUnreleasedMoviesInLists != nil && eff.Display.IncludeUnreleasedMoviesInLists != nil && *cs.IncludeUnreleasedMoviesInLists == *eff.Display.IncludeUnreleasedMoviesInLists {
		cs.IncludeUnreleasedMoviesInLists = nil
		changed = true
	}
	if cs.IncludeUnreleasedShowsInLists != nil && eff.Display.IncludeUnreleasedShowsInLists != nil && *cs.IncludeUnreleasedShowsInLists == *eff.Display.IncludeUnreleasedShowsInLists {
		cs.IncludeUnreleasedShowsInLists = nil
		changed = true
	}
	if cs.IncludeUnreleasedMoviesInSearch != nil && eff.Display.IncludeUnreleasedMoviesInSearch != nil && *cs.IncludeUnreleasedMoviesInSearch == *eff.Display.IncludeUnreleasedMoviesInSearch {
		cs.IncludeUnreleasedMoviesInSearch = nil
		changed = true
	}
	if cs.IncludeUnreleasedShowsInSearch != nil && eff.Display.IncludeUnreleasedShowsInSearch != nil && *cs.IncludeUnreleasedShowsInSearch == *eff.Display.IncludeUnreleasedShowsInSearch {
		cs.IncludeUnreleasedShowsInSearch = nil
		changed = true
	}
	if cs.DisableMobileTopCarousel != nil && eff.Display.DisableMobileTopCarousel != nil && *cs.DisableMobileTopCarousel == *eff.Display.DisableMobileTopCarousel {
		cs.DisableMobileTopCarousel = nil
		changed = true
	}
	if cs.HideContinueWatchingHeroMetadata != nil && eff.Display.HideContinueWatchingHeroMetadata != nil && *cs.HideContinueWatchingHeroMetadata == *eff.Display.HideContinueWatchingHeroMetadata {
		cs.HideContinueWatchingHeroMetadata = nil
		changed = true
	}
	if cs.MoveDetailsRatingsToMetadata != nil && eff.Display.MoveDetailsRatingsToMetadata != nil && *cs.MoveDetailsRatingsToMetadata == *eff.Display.MoveDetailsRatingsToMetadata {
		cs.MoveDetailsRatingsToMetadata = nil
		changed = true
	}
	if cs.HideDetailsPoster != nil && eff.Display.HideDetailsPoster != nil && *cs.HideDetailsPoster == *eff.Display.HideDetailsPoster {
		cs.HideDetailsPoster = nil
		changed = true
	}
	if cs.ShowDetailsPrequeueFilename != nil && eff.Display.ShowDetailsPrequeueFilename != nil && *cs.ShowDetailsPrequeueFilename == *eff.Display.ShowDetailsPrequeueFilename {
		cs.ShowDetailsPrequeueFilename = nil
		changed = true
	}
	if cs.ShowDetailsSelectedTracks != nil && eff.Display.ShowDetailsSelectedTracks != nil && *cs.ShowDetailsSelectedTracks == *eff.Display.ShowDetailsSelectedTracks {
		cs.ShowDetailsSelectedTracks = nil
		changed = true
	}
	if cs.HideTVDrawerRail != nil && eff.Display.HideTVDrawerRail != nil && *cs.HideTVDrawerRail == *eff.Display.HideTVDrawerRail {
		cs.HideTVDrawerRail = nil
		changed = true
	}
	if cs.SimpleMode != nil && eff.Display.SimpleMode != nil && *cs.SimpleMode == *eff.Display.SimpleMode {
		cs.SimpleMode = nil
		changed = true
	}
	if cs.SimpleModeHomeShelves != nil && eff.Display.SimpleModeHomeShelves != nil && stringSliceEqualOrdered(*cs.SimpleModeHomeShelves, *eff.Display.SimpleModeHomeShelves) {
		cs.SimpleModeHomeShelves = nil
		changed = true
	}
	if cs.DisableTVHomeCardDimming != nil && eff.Display.DisableTVHomeCardDimming != nil && *cs.DisableTVHomeCardDimming == *eff.Display.DisableTVHomeCardDimming {
		cs.DisableTVHomeCardDimming = nil
		changed = true
	}
	if cs.EnableAnimations != nil && eff.Display.EnableAnimations != nil && *cs.EnableAnimations == *eff.Display.EnableAnimations {
		cs.EnableAnimations = nil
		changed = true
	}
	if cs.EnableHeroArtPanning != nil && eff.Display.EnableHeroArtPanning != nil && *cs.EnableHeroArtPanning == *eff.Display.EnableHeroArtPanning {
		cs.EnableHeroArtPanning = nil
		changed = true
	}
	if cs.EnableHeroArtRotation != nil && eff.Display.EnableHeroArtRotation != nil && *cs.EnableHeroArtRotation == *eff.Display.EnableHeroArtRotation {
		cs.EnableHeroArtRotation = nil
		changed = true
	}
	if cs.ShowSeriesBackdropForMissingEpisodeArt != nil && eff.Display.ShowSeriesBackdropForMissingEpisodeArt != nil && *cs.ShowSeriesBackdropForMissingEpisodeArt == *eff.Display.ShowSeriesBackdropForMissingEpisodeArt {
		cs.ShowSeriesBackdropForMissingEpisodeArt = nil
		changed = true
	}
	if cs.NavigationTabVisibility != nil && stringSliceEqualUnordered(*cs.NavigationTabVisibility, eff.Display.NavigationTabVisibility) {
		cs.NavigationTabVisibility = nil
		changed = true
	}
	if cs.Appearance != nil && appearanceEqual(*cs.Appearance, eff.Display.Appearance) {
		cs.Appearance = nil
		changed = true
	}

	// AnimeFiltering
	if cs.AnimeLanguageEnabled != nil && eff.AnimeFiltering.AnimeLanguageEnabled != nil && *cs.AnimeLanguageEnabled == *eff.AnimeFiltering.AnimeLanguageEnabled {
		cs.AnimeLanguageEnabled = nil
		changed = true
	}
	if cs.AnimePreferredLanguage != nil && eff.AnimeFiltering.AnimePreferredLanguage != nil && *cs.AnimePreferredLanguage == *eff.AnimeFiltering.AnimePreferredLanguage {
		cs.AnimePreferredLanguage = nil
		changed = true
	}

	// Network: inherently per-device — skip

	// Ranking
	if cs.RankingCriteria != nil {
		if clientRankingMatchesProfile(*cs.RankingCriteria, eff.Ranking) {
			cs.RankingCriteria = nil
			changed = true
		}
	}
	if cs.NewestReleaseFirst != nil {
		profileValue := false
		if eff.Ranking != nil && eff.Ranking.NewestReleaseFirst != nil {
			profileValue = *eff.Ranking.NewestReleaseFirst
		}
		if *cs.NewestReleaseFirst == profileValue {
			cs.NewestReleaseFirst = nil
			changed = true
		}
	}
	if cs.PreferSameRelease != nil {
		profileValue := false
		if eff.Ranking != nil && eff.Ranking.PreferSameRelease != nil {
			profileValue = *eff.Ranking.PreferSameRelease
		}
		if *cs.PreferSameRelease == profileValue {
			cs.PreferSameRelease = nil
			changed = true
		}
	}

	return changed
}

func clientRankingMatchesProfile(clientCriteria []models.ClientRankingCriterion, profileRanking *models.UserRankingSettings) bool {
	if profileRanking == nil {
		// Client has ranking overrides but profile has none — can't determine match
		return false
	}
	profileByID := make(map[config.RankingCriterionID]models.UserRankingCriterion)
	for _, pc := range profileRanking.Criteria {
		profileByID[pc.ID] = pc
	}
	for _, cc := range clientCriteria {
		pc, ok := profileByID[cc.ID]
		if !ok {
			return false
		}
		if cc.Enabled != nil && pc.Enabled != nil && *cc.Enabled != *pc.Enabled {
			return false
		}
		if cc.Order != nil && pc.Order != nil && *cc.Order != *pc.Order {
			return false
		}
	}
	return true
}
