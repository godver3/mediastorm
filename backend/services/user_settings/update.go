package user_settings

import (
	"log"
	"reflect"
	"strings"

	"novastream/models"
)

// calendarSettingsValueEqual compares calendar source toggles by value, treating an
// unset (nil) toggle as off so a stored "{}" matches a zero-value default.
func calendarSettingsValueEqual(a, b models.CalendarSettings) bool {
	if calBoolValue(a.Watchlist) != calBoolValue(b.Watchlist) ||
		calBoolValue(a.History) != calBoolValue(b.History) ||
		calBoolValue(a.Trending) != calBoolValue(b.Trending) ||
		calBoolValue(a.TopTrending) != calBoolValue(b.TopTrending) ||
		calBoolValue(a.MDBLists) != calBoolValue(b.MDBLists) {
		return false
	}
	// Per-shelf MDBList calendar toggles are a genuine customization, never a default.
	return len(a.MDBListShelves) == 0 && len(b.MDBListShelves) == 0
}

func calBoolValue(b *bool) bool {
	return b != nil && *b
}

// Update saves the user's settings.
// If the settings are empty (no actual overrides), the user entry is deleted instead.
func (s *Service) Update(userID string, settings models.UserSettings) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ErrUserIDRequired
	}

	// Sanitize language codes on save to prevent stray quotes from persisting
	settings.Playback.PreferredAudioLanguage = sanitizeLanguageCode(settings.Playback.PreferredAudioLanguage)
	settings.Playback.PreferredSubtitleLanguage = sanitizeLanguageCode(settings.Playback.PreferredSubtitleLanguage)
	settings.Playback.AllowedTrackLanguages = sanitizeOptionalLanguageCodes(settings.Playback.AllowedTrackLanguages)
	settings.Playback.PreferredSubtitleMode = strings.TrimSpace(strings.Trim(settings.Playback.PreferredSubtitleMode, "'\""))
	settings.Metadata.PrimaryLanguage = sanitizeLanguageCode(settings.Metadata.PrimaryLanguage)
	settings.ClientUI = settings.ClientUI.Clone()
	settings.ClientUI.Normalize()
	if settings.ClientUI.IsEmpty() {
		settings.ClientUI = nil
	}
	if len(settings.Display.NavigationTabVisibility) > 0 {
		settings.Display.NavigationTabVisibilityIncludesSystemTabs = true
		settings.Display.NavigationTabVisibilityIncludesWatchlist = true
		settings.Display.NavigationTabVisibilityIncludesSports = true
	}

	log.Printf("[user-settings] Update(%q): subMode=%q, audioLang=%q, subLang=%q",
		userID, settings.Playback.PreferredSubtitleMode, settings.Playback.PreferredAudioLanguage, settings.Playback.PreferredSubtitleLanguage)

	s.mu.Lock()
	defer s.mu.Unlock()

	// If settings are empty, delete the entry instead of saving
	// General settings PUTs (including older clients) cannot replace sports data.
	settings.SportsPreferences = s.settings[userID].SportsPreferences
	// Intro, recap and commercial auto-skip change only through UpdateSkipping (PATCH
	// /settings/skipping). Clients send back the whole document they last
	// read, often from a cache older than the latest toggle, so a full PUT
	// must not overwrite these values, whether it omits them or not.
	settings.Playback.IntroAutoSkip = s.settings[userID].Playback.IntroAutoSkip
	settings.Playback.RecapAutoSkip = s.settings[userID].Playback.RecapAutoSkip
	settings.Playback.CommercialAutoSkip = s.settings[userID].Playback.CommercialAutoSkip
	// Default recording padding changes only through UpdateRecordings, for the same reason.
	settings.Recordings = s.settings[userID].Recordings
	if isSettingsEmpty(settings) {
		log.Printf("[user-settings] Update(%q): settings empty, deleting entry", userID)
		delete(s.settings, userID)
	} else {
		log.Printf("[user-settings] Update(%q): storing in cache", userID)
		s.settings[userID] = settings
	}

	return s.saveLocked()
}

// hasExplicitPointerOverride makes pointer-backed settings automatically count
// as overrides, including explicit false, zero, and empty values. Pointers to
// empty nested setting structs do not count until one of their fields is set.
func hasExplicitPointerOverride(value reflect.Value) bool {
	for value.IsValid() && value.Kind() == reflect.Interface {
		if value.IsNil() {
			return false
		}
		value = value.Elem()
	}
	if !value.IsValid() {
		return false
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return false
		}
		if value.Elem().Kind() != reflect.Struct {
			return true
		}
		return hasExplicitPointerOverride(value.Elem())
	}
	if value.Kind() != reflect.Struct {
		return false
	}
	for i := 0; i < value.NumField(); i++ {
		if hasExplicitPointerOverride(value.Field(i)) {
			return true
		}
	}
	return false
}

// isSettingsEmpty checks if user settings have no actual values set.
func isSettingsEmpty(s models.UserSettings) bool {
	if len(s.SportsPreferences) != 0 {
		return false
	}
	if hasExplicitPointerOverride(reflect.ValueOf(s)) {
		return false
	}
	// Check Playback - if any field is non-default, not empty
	if s.Playback.PreferredPlayer != "" ||
		s.Playback.PreferredAudioLanguage != "" ||
		s.Playback.PreferredSubtitleLanguage != "" ||
		s.Playback.AllowedTrackLanguages != nil ||
		s.Playback.PreferredSubtitleMode != "" ||
		s.Playback.PauseWhenAppInactive != nil ||
		s.Playback.UseLoadingScreen != nil ||
		s.Playback.SubtitleSize != 0 ||
		s.Playback.SubtitleUseCropDetectPosition != nil ||
		s.Playback.SubtitleColor != "" ||
		s.Playback.SubtitleOpacity != nil ||
		s.Playback.SubtitleFont != nil ||
		s.Playback.SubtitleBold != nil ||
		s.Playback.SubtitleOutlineEnabled != nil ||
		s.Playback.SubtitleOutlineColor != "" ||
		s.Playback.SubtitleOutlineWeight != nil ||
		s.Playback.SubtitleBackgroundEnabled != nil ||
		s.Playback.SubtitleBackgroundColor != "" ||
		s.Playback.SubtitleBackgroundOpacity != nil ||
		s.Playback.SeekForwardSeconds != 0 ||
		s.Playback.SeekBackwardSeconds != 0 ||
		s.Playback.ForceAACTranscoding != nil ||
		s.Playback.AutoPlayTrailersTV != nil ||
		s.Playback.RewindOnResumeFromPause != nil ||
		s.Playback.RewindOnPlaybackStart != nil ||
		s.Playback.StreamMigrationEnabled != nil ||
		s.Playback.MatchFrameRate != nil ||
		s.Playback.LiveClosedCaptionExtraction != nil ||
		s.Playback.DisablePrequeue != nil ||
		s.Playback.CreditsAutoSkip != nil ||
		s.Playback.IgnoreDVCompatibilityCheck != nil ||
		s.Playback.CreditsDetectionEnabled != nil ||
		s.Playback.MaxConcurrentStreams != nil {
		return false
	}
	if s.Playback.PrerollMode != "" || s.Playback.PrerollAssetID != "" ||
		s.Playback.PrerollMediaScope != "" || s.Playback.PrerollSkipIfPrequeueReady != nil ||
		s.Playback.WatchlistAutoRemoveMovies != "" || s.Playback.WatchlistAutoRemoveShows != "" {
		return false
	}

	// Check HomeShelves
	if len(s.HomeShelves.Shelves) > 0 ||
		s.HomeShelves.ExploreCardPosition != "" ||
		s.HomeShelves.ItemCap != 0 ||
		s.HomeShelves.HomeShelfFocusModel != "" ||
		s.HomeShelves.MobileTopShelfMode != "" ||
		s.HomeShelves.MobileTopShelfSourceID != "" ||
		s.HomeShelves.TVTopShelfMode != "" ||
		s.HomeShelves.TVTopShelfSourceID != "" ||
		s.HomeShelves.DisableTvLandscapeCardExpansion != nil ||
		s.HomeShelves.HomeShelfScale != nil ||
		s.HomeShelves.HomeHeroScale != nil ||
		len(s.HomeShelves.Views) > 0 ||
		s.HomeShelves.ExcludeUpcomingFromContinue != nil {
		return false
	}

	// Check Filtering - pointer fields
	if s.Filtering.MaxSizeMovieGB != nil ||
		s.Filtering.MaxSizeEpisodeGB != nil ||
		s.Filtering.MaxResolution != nil ||
		s.Filtering.HDRDVPolicy != "" ||
		s.Filtering.RequiredTerms != nil ||
		s.Filtering.FilterOutTerms != nil ||
		s.Filtering.PreferredTerms != nil ||
		s.Filtering.NonPreferredTerms != nil ||
		s.Filtering.DownloadPreferredTerms != nil ||
		s.Filtering.PreferredScraper != nil ||
		s.Filtering.ServicePriority != nil ||
		s.Filtering.UnknownTrackPolicy != "" ||
		s.Filtering.AdaptivePlaybackEnabled != nil ||
		s.Filtering.AdaptiveTargetBufferFactor != nil ||
		s.Filtering.RealDebridRestrictedTermsFilterEnabled != nil ||
		s.Filtering.SplitByService != nil ||
		s.Filtering.Debrid != nil ||
		s.Filtering.Usenet != nil {
		return false
	}

	// Check LiveTV
	if len(s.LiveTV.HiddenChannels) > 0 ||
		len(s.LiveTV.FavoriteChannels) > 0 ||
		len(s.LiveTV.SelectedCategories) > 0 ||
		s.LiveTV.Mode != nil ||
		s.LiveTV.PlaylistURL != nil ||
		s.LiveTV.ManifestURL != nil ||
		s.LiveTV.ProxyURL != nil ||
		len(s.LiveTV.Sources) > 0 ||
		len(s.LiveTV.PlaylistSources) > 0 ||
		s.LiveTV.SourcesOverride != nil ||
		s.LiveTV.XtreamHost != nil ||
		s.LiveTV.XtreamUsername != nil ||
		s.LiveTV.XtreamPassword != nil ||
		s.LiveTV.StalkerPortalURL != nil ||
		s.LiveTV.StalkerMAC != nil ||
		s.LiveTV.StalkerSerialNumber != nil ||
		s.LiveTV.StalkerDeviceID != nil ||
		s.LiveTV.StalkerDeviceID2 != nil ||
		s.LiveTV.StalkerSignature != nil ||
		s.LiveTV.StalkerModel != nil ||
		s.LiveTV.MaxStreams != nil ||
		s.LiveTV.PlaylistCacheTTLHours != nil ||
		s.LiveTV.ProbeSizeMB != nil ||
		s.LiveTV.AnalyzeDurationSec != nil ||
		s.LiveTV.LowLatency != nil ||
		s.LiveTV.StreamFormat != nil ||
		s.LiveTV.Filtering != nil ||
		s.LiveTV.EPG != nil {
		return false
	}

	// Check Display
	if s.Display.BadgeVisibility != nil ||
		s.Display.NavigationTabVisibility != nil ||
		s.Display.WatchStateIconStyle != "" ||
		s.Display.IncludeUnreleasedMoviesInLists != nil ||
		s.Display.IncludeUnreleasedShowsInLists != nil ||
		s.Display.IncludeUnreleasedMoviesInSearch != nil ||
		s.Display.IncludeUnreleasedShowsInSearch != nil ||
		s.Display.BypassFilteringForAIOStreamsOnly != nil ||
		s.Display.ShowStreamSourceInfo != nil ||
		s.Display.DisableMobileTopCarousel != nil ||
		s.Display.HideContinueWatchingHeroMetadata != nil ||
		s.Display.MoveDetailsRatingsToMetadata != nil ||
		s.Display.HideDetailsPoster != nil ||
		s.Display.ShowDetailsPrequeueFilename != nil ||
		s.Display.ShowDetailsSelectedTracks != nil ||
		s.Display.HideTVDrawerRail != nil ||
		s.Display.SimpleMode != nil ||
		s.Display.SimpleModeHomeShelves != nil ||
		s.Display.DisableTVHomeCardDimming != nil ||
		s.Display.EnableAnimations != nil ||
		s.Display.EnableHeroArtPanning != nil ||
		s.Display.EnableHeroArtRotation != nil ||
		s.Display.ShowSeriesBackdropForMissingEpisodeArt != nil ||
		s.Display.BlurUnwatchedEpisodeThumbnails != nil ||
		s.Display.BlurUnwatchedEpisodeThumbnailsIncludeCurrent != nil ||
		s.Display.BlurUnwatchedEpisodeOverviews != nil ||
		s.Display.BlurUnwatchedEpisodeOverviewsIncludeCurrent != nil ||
		s.Display.AppLanguage != "" ||
		s.Display.Appearance.FontScale != nil ||
		s.Display.Appearance.AccentColor != "" ||
		s.Display.Appearance.TextColor != "" ||
		s.Display.Appearance.SecondaryTextColor != "" ||
		s.Display.Appearance.BackgroundColor != "" ||
		s.Display.Appearance.ModalBackgroundColor != "" ||
		s.Display.Appearance.ButtonStyle != "" ||
		s.Display.Appearance.ButtonRadius != "" ||
		s.Display.Appearance.HighContrast != nil ||
		s.Display.Appearance.ReduceOverlays != nil {
		return false
	}

	// Check Playback - MaxResultsPerResolution
	if s.Playback.MaxResultsPerResolution != nil {
		return false
	}

	// Check Metadata
	if s.Metadata.PrimaryLanguage != "" {
		return false
	}

	// Check Network
	if s.Network.HomeWifiSSID != "" ||
		s.Network.HomeBackendUrl != "" ||
		s.Network.RemoteBackendUrl != "" {
		return false
	}

	// Check AnimeFiltering
	if s.AnimeFiltering.AnimeLanguageEnabled != nil ||
		s.AnimeFiltering.AnimePreferredLanguage != nil {
		return false
	}

	// Check Ranking
	if s.Ranking != nil && (len(s.Ranking.Criteria) > 0 ||
		s.Ranking.NewestReleaseFirst != nil ||
		s.Ranking.PreferSameRelease != nil ||
		s.Ranking.SplitByService != nil ||
		s.Ranking.Debrid != nil ||
		s.Ranking.Usenet != nil) {
		return false
	}

	// Check Calendar
	if s.Calendar.Watchlist != nil ||
		s.Calendar.History != nil ||
		s.Calendar.Trending != nil ||
		s.Calendar.TopTrending != nil ||
		s.Calendar.MDBLists != nil ||
		len(s.Calendar.MDBListShelves) > 0 {
		return false
	}

	return true
}

func appearanceSettingsSet(a models.AppearanceSettings) bool {
	return a.FontScale != nil ||
		a.AccentColor != "" ||
		a.TextColor != "" ||
		a.SecondaryTextColor != "" ||
		a.BackgroundColor != "" ||
		a.ModalBackgroundColor != "" ||
		a.ButtonStyle != "" ||
		a.ButtonRadius != "" ||
		a.HighContrast != nil ||
		a.ReduceOverlays != nil
}

// Delete removes a user's settings.
func (s *Service) Delete(userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.settings[userID]; !exists {
		return nil
	}

	delete(s.settings, userID)

	return s.saveLocked()
}

// ClearAppearanceOverrides removes profile-level display appearance overrides.
// It is intended for one-time cleanup of appearance values previously saved by
// the removed mobile settings UI.
func (s *Service) ClearAppearanceOverrides() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := 0
	for userID, settings := range s.settings {
		if !appearanceSettingsSet(settings.Display.Appearance) {
			continue
		}
		settings.Display.Appearance = models.AppearanceSettings{}
		if isSettingsEmpty(settings) {
			delete(s.settings, userID)
		} else {
			s.settings[userID] = settings
		}
		changed++
	}

	if changed == 0 {
		return 0, nil
	}
	return changed, s.saveLocked()
}
