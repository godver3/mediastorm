package user_settings

import (
	"encoding/json"
	"strings"

	"novastream/config"
	"novastream/models"
)

// GetWithDefaults returns the user's settings merged with defaults.
// If the user has no custom settings, returns the defaults.
// If the user has settings but is missing fields, those are filled from defaults.
func (s *Service) GetWithDefaults(userID string, defaults models.UserSettings) (models.UserSettings, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.UserSettings{}, ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if settings, ok := s.settings[userID]; ok {
		// Sanitize language codes (strip stray quotes/whitespace)
		settings.SportsPreferences = append(json.RawMessage(nil), settings.SportsPreferences...)
		settings.Playback.PreferredAudioLanguage = sanitizeLanguageCode(settings.Playback.PreferredAudioLanguage)
		settings.Playback.PreferredSubtitleLanguage = sanitizeLanguageCode(settings.Playback.PreferredSubtitleLanguage)
		settings.Playback.AllowedTrackLanguages = sanitizeOptionalLanguageCodes(settings.Playback.AllowedTrackLanguages)
		settings.Playback.PreferredSubtitleMode = strings.TrimSpace(strings.Trim(settings.Playback.PreferredSubtitleMode, "'\""))
		settings.Metadata.PrimaryLanguage = sanitizeLanguageCode(settings.Metadata.PrimaryLanguage)

		// Fill in missing Playback fields from defaults
		// Empty strings indicate "not set" and should inherit from defaults
		if settings.Playback.PreferredPlayer == "" {
			settings.Playback.PreferredPlayer = defaults.Playback.PreferredPlayer
		}
		if settings.Playback.PreferredAudioLanguage == "" {
			settings.Playback.PreferredAudioLanguage = defaultPreferredAudioLanguage(defaults.Playback.PreferredAudioLanguage)
		}
		if settings.Playback.PreferredSubtitleLanguage == "" {
			settings.Playback.PreferredSubtitleLanguage = sanitizeLanguageCode(defaults.Playback.PreferredSubtitleLanguage)
		}
		if settings.Playback.AllowedTrackLanguages == nil {
			settings.Playback.AllowedTrackLanguages = sanitizeOptionalLanguageCodes(defaults.Playback.AllowedTrackLanguages)
		}
		if settings.Playback.PreferredSubtitleMode == "" {
			settings.Playback.PreferredSubtitleMode = defaults.Playback.PreferredSubtitleMode
		}
		settings.Playback.PreferredSubtitleMode = normalizeSubtitleMode(settings.Playback.PreferredSubtitleMode)
		// SubtitleSize of 0 means "use default"
		if settings.Playback.SubtitleSize == 0 {
			settings.Playback.SubtitleSize = defaults.Playback.SubtitleSize
		}
		if settings.Playback.SubtitleUseCropDetectPosition == nil {
			settings.Playback.SubtitleUseCropDetectPosition = defaults.Playback.SubtitleUseCropDetectPosition
		}
		if settings.Playback.SubtitleColor == "" {
			settings.Playback.SubtitleColor = defaults.Playback.SubtitleColor
		}
		if settings.Playback.SubtitleOpacity == nil {
			settings.Playback.SubtitleOpacity = defaults.Playback.SubtitleOpacity
		}
		if settings.Playback.SubtitleFont == nil {
			settings.Playback.SubtitleFont = defaults.Playback.SubtitleFont
		}
		if settings.Playback.SubtitleBold == nil {
			settings.Playback.SubtitleBold = defaults.Playback.SubtitleBold
		}
		if settings.Playback.SubtitleOutlineEnabled == nil {
			settings.Playback.SubtitleOutlineEnabled = defaults.Playback.SubtitleOutlineEnabled
		}
		if settings.Playback.SubtitleOutlineColor == "" {
			settings.Playback.SubtitleOutlineColor = defaults.Playback.SubtitleOutlineColor
		}
		if settings.Playback.SubtitleOutlineWeight == nil {
			settings.Playback.SubtitleOutlineWeight = defaults.Playback.SubtitleOutlineWeight
		}
		if settings.Playback.SubtitleBackgroundEnabled == nil {
			settings.Playback.SubtitleBackgroundEnabled = defaults.Playback.SubtitleBackgroundEnabled
		}
		if settings.Playback.SubtitleBackgroundColor == "" {
			settings.Playback.SubtitleBackgroundColor = defaults.Playback.SubtitleBackgroundColor
		}
		if settings.Playback.SubtitleBackgroundOpacity == nil {
			settings.Playback.SubtitleBackgroundOpacity = defaults.Playback.SubtitleBackgroundOpacity
		}
		if settings.Playback.SeekForwardSeconds == 0 {
			settings.Playback.SeekForwardSeconds = defaults.Playback.SeekForwardSeconds
		}
		if settings.Playback.SeekBackwardSeconds == 0 {
			settings.Playback.SeekBackwardSeconds = defaults.Playback.SeekBackwardSeconds
		}
		if settings.Playback.ForceAACTranscoding == nil {
			settings.Playback.ForceAACTranscoding = defaults.Playback.ForceAACTranscoding
		}
		if settings.Playback.AutoPlayTrailersTV == nil {
			settings.Playback.AutoPlayTrailersTV = defaults.Playback.AutoPlayTrailersTV
		}
		if settings.Playback.PauseWhenAppInactive == nil {
			settings.Playback.PauseWhenAppInactive = defaults.Playback.PauseWhenAppInactive
		}
		if settings.Playback.UseLoadingScreen == nil {
			settings.Playback.UseLoadingScreen = defaults.Playback.UseLoadingScreen
		}
		if settings.Playback.RewindOnResumeFromPause == nil {
			settings.Playback.RewindOnResumeFromPause = defaults.Playback.RewindOnResumeFromPause
		}
		if settings.Playback.RewindOnPlaybackStart == nil {
			settings.Playback.RewindOnPlaybackStart = defaults.Playback.RewindOnPlaybackStart
		}
		if settings.Playback.IntroAutoSkip == nil {
			settings.Playback.IntroAutoSkip = defaults.Playback.IntroAutoSkip
		}
		if settings.Playback.RecapAutoSkip == nil {
			settings.Playback.RecapAutoSkip = defaults.Playback.RecapAutoSkip
		}
		if settings.Playback.CommercialAutoSkip == nil {
			settings.Playback.CommercialAutoSkip = defaults.Playback.CommercialAutoSkip
		}
		if settings.Playback.CreditsAutoSkip == nil {
			settings.Playback.CreditsAutoSkip = defaults.Playback.CreditsAutoSkip
		}
		if settings.Playback.ScrobbleStartDelaySeconds == nil {
			settings.Playback.ScrobbleStartDelaySeconds = defaults.Playback.ScrobbleStartDelaySeconds
		}
		if settings.Playback.DisablePrequeue == nil {
			settings.Playback.DisablePrequeue = defaults.Playback.DisablePrequeue
		}
		if settings.Playback.PrerollMode == "" {
			settings.Playback.PrerollMode = defaults.Playback.PrerollMode
			settings.Playback.PrerollAssetID = defaults.Playback.PrerollAssetID
		}
		if settings.Playback.PrerollMediaScope == "" {
			settings.Playback.PrerollMediaScope = defaults.Playback.PrerollMediaScope
		}
		if settings.Playback.PrerollSkipIfPrequeueReady == nil {
			settings.Playback.PrerollSkipIfPrequeueReady = defaults.Playback.PrerollSkipIfPrequeueReady
		}
		if settings.Playback.StreamMigrationEnabled == nil {
			settings.Playback.StreamMigrationEnabled = defaults.Playback.StreamMigrationEnabled
		}
		if settings.Playback.CreditsDetectionEnabled == nil {
			settings.Playback.CreditsDetectionEnabled = defaults.Playback.CreditsDetectionEnabled
		}
		if settings.Playback.MatchFrameRate == nil {
			settings.Playback.MatchFrameRate = defaults.Playback.MatchFrameRate
		}
		if settings.Playback.LiveClosedCaptionExtraction == nil {
			settings.Playback.LiveClosedCaptionExtraction = defaults.Playback.LiveClosedCaptionExtraction
		}
		if settings.Metadata.PrimaryLanguage == "" {
			settings.Metadata.PrimaryLanguage = defaults.Metadata.PrimaryLanguage
		}
		if settings.Filtering.PreferredScraper == nil {
			settings.Filtering.PreferredScraper = defaults.Filtering.PreferredScraper
		}
		if settings.Filtering.ServicePriority == nil {
			settings.Filtering.ServicePriority = defaults.Filtering.ServicePriority
		}
		if settings.Filtering.AdaptivePlaybackEnabled == nil {
			settings.Filtering.AdaptivePlaybackEnabled = defaults.Filtering.AdaptivePlaybackEnabled
		}
		if settings.Filtering.AdaptiveTargetBufferFactor == nil {
			settings.Filtering.AdaptiveTargetBufferFactor = defaults.Filtering.AdaptiveTargetBufferFactor
		}

		// Fill in missing Display fields from defaults without overwriting explicit user overrides.
		if settings.Display.BadgeVisibility == nil {
			settings.Display.BadgeVisibility = defaults.Display.BadgeVisibility
		}
		if settings.Display.NavigationTabVisibility == nil {
			settings.Display.NavigationTabVisibility = defaults.Display.NavigationTabVisibility
		}
		if settings.Display.WatchStateIconStyle == "" {
			settings.Display.WatchStateIconStyle = defaults.Display.WatchStateIconStyle
		}
		if settings.Display.IncludeUnreleasedMoviesInLists == nil {
			settings.Display.IncludeUnreleasedMoviesInLists = defaults.Display.IncludeUnreleasedMoviesInLists
		}
		if settings.Display.IncludeUnreleasedShowsInLists == nil {
			settings.Display.IncludeUnreleasedShowsInLists = defaults.Display.IncludeUnreleasedShowsInLists
		}
		if settings.Display.IncludeUnreleasedMoviesInSearch == nil {
			settings.Display.IncludeUnreleasedMoviesInSearch = defaults.Display.IncludeUnreleasedMoviesInSearch
		}
		if settings.Display.IncludeUnreleasedShowsInSearch == nil {
			settings.Display.IncludeUnreleasedShowsInSearch = defaults.Display.IncludeUnreleasedShowsInSearch
		}
		if settings.Display.BypassFilteringForAIOStreamsOnly == nil {
			settings.Display.BypassFilteringForAIOStreamsOnly = defaults.Display.BypassFilteringForAIOStreamsOnly
		}
		if settings.Display.ShowStreamSourceInfo == nil {
			settings.Display.ShowStreamSourceInfo = defaults.Display.ShowStreamSourceInfo
		}
		if settings.Display.DisableMobileTopCarousel == nil {
			settings.Display.DisableMobileTopCarousel = defaults.Display.DisableMobileTopCarousel
		}
		if settings.Display.HideContinueWatchingHeroMetadata == nil {
			settings.Display.HideContinueWatchingHeroMetadata = defaults.Display.HideContinueWatchingHeroMetadata
		}
		if settings.Display.MoveDetailsRatingsToMetadata == nil {
			settings.Display.MoveDetailsRatingsToMetadata = defaults.Display.MoveDetailsRatingsToMetadata
		}
		if settings.Display.HideDetailsPoster == nil {
			settings.Display.HideDetailsPoster = defaults.Display.HideDetailsPoster
		}
		if settings.Display.ShowDetailsPrequeueFilename == nil {
			settings.Display.ShowDetailsPrequeueFilename = defaults.Display.ShowDetailsPrequeueFilename
		}
		if settings.Display.ShowDetailsSelectedTracks == nil {
			settings.Display.ShowDetailsSelectedTracks = defaults.Display.ShowDetailsSelectedTracks
		}
		if settings.Display.HideTVDrawerRail == nil {
			settings.Display.HideTVDrawerRail = defaults.Display.HideTVDrawerRail
		}
		if settings.Display.SimpleMode == nil {
			settings.Display.SimpleMode = defaults.Display.SimpleMode
		}
		if settings.Display.SimpleModeHomeShelves == nil {
			settings.Display.SimpleModeHomeShelves = defaults.Display.SimpleModeHomeShelves
		}
		if settings.Display.DisableTVHomeCardDimming == nil {
			settings.Display.DisableTVHomeCardDimming = defaults.Display.DisableTVHomeCardDimming
		}
		if settings.Display.EnableAnimations == nil {
			settings.Display.EnableAnimations = defaults.Display.EnableAnimations
		}
		if settings.Display.EnableHeroArtPanning == nil {
			settings.Display.EnableHeroArtPanning = defaults.Display.EnableHeroArtPanning
		}
		if settings.Display.EnableHeroArtRotation == nil {
			settings.Display.EnableHeroArtRotation = defaults.Display.EnableHeroArtRotation
		}
		if settings.Display.ShowSeriesBackdropForMissingEpisodeArt == nil {
			settings.Display.ShowSeriesBackdropForMissingEpisodeArt = defaults.Display.ShowSeriesBackdropForMissingEpisodeArt
		}
		if settings.Display.AppLanguage == "" {
			settings.Display.AppLanguage = defaults.Display.AppLanguage
		}
		if settings.Display.Appearance.FontScale == nil {
			settings.Display.Appearance.FontScale = defaults.Display.Appearance.FontScale
		}
		if settings.Display.Appearance.AccentColor == "" {
			settings.Display.Appearance.AccentColor = defaults.Display.Appearance.AccentColor
		}
		if settings.Display.Appearance.TextColor == "" {
			settings.Display.Appearance.TextColor = defaults.Display.Appearance.TextColor
		}
		if settings.Display.Appearance.SecondaryTextColor == "" {
			settings.Display.Appearance.SecondaryTextColor = defaults.Display.Appearance.SecondaryTextColor
		}
		if settings.Display.Appearance.BackgroundColor == "" {
			settings.Display.Appearance.BackgroundColor = defaults.Display.Appearance.BackgroundColor
		}
		if settings.Display.Appearance.ModalBackgroundColor == "" {
			settings.Display.Appearance.ModalBackgroundColor = defaults.Display.Appearance.ModalBackgroundColor
		}
		if settings.Display.Appearance.ButtonStyle == "" {
			settings.Display.Appearance.ButtonStyle = defaults.Display.Appearance.ButtonStyle
		}
		if settings.Display.Appearance.ButtonRadius == "" {
			settings.Display.Appearance.ButtonRadius = defaults.Display.Appearance.ButtonRadius
		}
		if settings.Display.Appearance.HighContrast == nil {
			settings.Display.Appearance.HighContrast = defaults.Display.Appearance.HighContrast
		}
		if settings.Display.Appearance.ReduceOverlays == nil {
			settings.Display.Appearance.ReduceOverlays = defaults.Display.Appearance.ReduceOverlays
		}
		settings.HomeShelves.Views = config.MergeHomeViews(defaults.HomeShelves.Views, settings.HomeShelves.Views)
		settings.HomeShelves.Shelves = mergeShelvesWithDefaults(settings.HomeShelves.Shelves, defaults.HomeShelves.Shelves)
		if settings.HomeShelves.ExploreCardPosition == "" {
			settings.HomeShelves.ExploreCardPosition = string(defaults.HomeShelves.ExploreCardPosition)
		}
		if settings.HomeShelves.ItemCap <= 0 {
			settings.HomeShelves.ItemCap = defaults.HomeShelves.ItemCap
			if settings.HomeShelves.ItemCap <= 0 {
				settings.HomeShelves.ItemCap = 20
			}
		}
		if settings.HomeShelves.HomeShelfFocusModel == "" {
			settings.HomeShelves.HomeShelfFocusModel = defaults.HomeShelves.HomeShelfFocusModel
		}
		if settings.HomeShelves.HomeShelfFocusModel != "center" && settings.HomeShelves.HomeShelfFocusModel != "right" {
			settings.HomeShelves.HomeShelfFocusModel = "left"
		}
		if settings.HomeShelves.MobileTopShelfMode == "" {
			settings.HomeShelves.MobileTopShelfMode = defaults.HomeShelves.MobileTopShelfMode
		}
		if settings.HomeShelves.MobileTopShelfSourceID == "" {
			settings.HomeShelves.MobileTopShelfSourceID = defaults.HomeShelves.MobileTopShelfSourceID
		}
		if settings.HomeShelves.TVTopShelfMode == "" {
			settings.HomeShelves.TVTopShelfMode = defaults.HomeShelves.TVTopShelfMode
		}
		if settings.HomeShelves.TVTopShelfSourceID == "" {
			settings.HomeShelves.TVTopShelfSourceID = defaults.HomeShelves.TVTopShelfSourceID
		}
		if settings.HomeShelves.DisableTvLandscapeCardExpansion == nil {
			settings.HomeShelves.DisableTvLandscapeCardExpansion = defaults.HomeShelves.DisableTvLandscapeCardExpansion
			if settings.HomeShelves.DisableTvLandscapeCardExpansion == nil {
				settings.HomeShelves.DisableTvLandscapeCardExpansion = models.BoolPtr(false)
			}
		}
		if settings.HomeShelves.HomeShelfScale == nil || *settings.HomeShelves.HomeShelfScale <= 0 {
			settings.HomeShelves.HomeShelfScale = defaults.HomeShelves.HomeShelfScale
			if settings.HomeShelves.HomeShelfScale == nil || *settings.HomeShelves.HomeShelfScale <= 0 {
				settings.HomeShelves.HomeShelfScale = models.FloatPtr(1.0)
			}
		}
		if *settings.HomeShelves.HomeShelfScale < 0.5 {
			settings.HomeShelves.HomeShelfScale = models.FloatPtr(0.5)
		} else if *settings.HomeShelves.HomeShelfScale > 1.0 {
			settings.HomeShelves.HomeShelfScale = models.FloatPtr(1.0)
		}
		if settings.HomeShelves.HomeHeroScale == nil || *settings.HomeShelves.HomeHeroScale <= 0 {
			settings.HomeShelves.HomeHeroScale = defaults.HomeShelves.HomeHeroScale
			if settings.HomeShelves.HomeHeroScale == nil || *settings.HomeShelves.HomeHeroScale <= 0 {
				settings.HomeShelves.HomeHeroScale = models.FloatPtr(1.0)
			}
		}
		if *settings.HomeShelves.HomeHeroScale < 0.5 {
			settings.HomeShelves.HomeHeroScale = models.FloatPtr(0.5)
		} else if *settings.HomeShelves.HomeHeroScale > 1.0 {
			settings.HomeShelves.HomeHeroScale = models.FloatPtr(1.0)
		}
		settings.ClientUI = settings.ClientUI.WithDefaults(defaults.ClientUI)
		return settings, nil
	}

	// Sanitize defaults too
	defaults.Playback.PreferredAudioLanguage = defaultPreferredAudioLanguage(defaults.Playback.PreferredAudioLanguage)
	defaults.Playback.PreferredSubtitleLanguage = sanitizeLanguageCode(defaults.Playback.PreferredSubtitleLanguage)
	return defaults, nil
}

func mergeShelvesWithDefaults(shelves []models.ShelfConfig, defaults []models.ShelfConfig) []models.ShelfConfig {
	if len(shelves) == 0 {
		if len(defaults) > 0 {
			return append([]models.ShelfConfig(nil), defaults...)
		}
		merged, _ := models.EnsureDefaultHomeShelves(nil)
		return merged
	}
	if len(defaults) == 0 {
		merged, _ := models.EnsureDefaultHomeShelves(shelves)
		return merged
	}
	merged := append([]models.ShelfConfig(nil), shelves...)
	existing := make(map[string]bool, len(merged))
	for _, sh := range merged {
		existing[sh.ID] = true
	}
	for _, sh := range defaults {
		if !existing[sh.ID] {
			merged = append(merged, sh)
			existing[sh.ID] = true
		}
	}
	return merged
}

// reconcileProfileHomeShelves repairs a profile's stored home-shelf override during load.
//
// An empty shelf list means "inherit the global shelf list", so the built-in defaults
// must never be materialized into it. Doing so turns an inheriting profile into one that
// permanently appears to deviate from a customized global (e.g. once the admin disables
// the calendar shelf globally, every profile still carrying the materialized default set
// is flagged as an override forever). A stored list that exactly matches the built-in
// defaults was written by that earlier buggy migration; revert it to the inherit state.
// Genuinely customized profiles keep their shelves, with any missing built-ins backfilled.
//
// Returns true if the stored shelves were modified.
func reconcileProfileHomeShelves(us *models.UserSettings) bool {
	shelves := us.HomeShelves.Shelves
	if len(shelves) == 0 {
		// No stored override → fully inherits global. Never materialize defaults here.
		return false
	}
	changed := models.MigrateLibraryShelfConfigs(shelves)
	if deduped, duplicatesRemoved := dedupeShelfConfigsByID(shelves); duplicatesRemoved {
		shelves = deduped
		us.HomeShelves.Shelves = shelves
		changed = true
	}
	if shelvesArePristineDefaults(shelves) {
		// Auto-materialized default set → restore the inherit state.
		us.HomeShelves.Shelves = nil
		return true
	}
	if merged, defaultsChanged := models.EnsureDefaultHomeShelves(shelves); defaultsChanged {
		us.HomeShelves.Shelves = merged
		return true
	}
	return changed
}

func dedupeShelfConfigsByID(shelves []models.ShelfConfig) ([]models.ShelfConfig, bool) {
	seen := make(map[string]struct{}, len(shelves))
	deduped := make([]models.ShelfConfig, 0, len(shelves))
	for _, shelf := range shelves {
		if _, exists := seen[shelf.ID]; exists {
			continue
		}
		seen[shelf.ID] = struct{}{}
		deduped = append(deduped, shelf)
	}
	return deduped, len(deduped) != len(shelves)
}

// shelvesArePristineDefaults reports whether shelves is exactly the built-in default
// set, in default order and with default field values. Such a list provides no override
// beyond what inheriting from global would (missing global shelves are merged back in on
// read), so it is safe to drop in favor of inheritance.
func shelvesArePristineDefaults(shelves []models.ShelfConfig) bool {
	defaults := models.DefaultHomeShelfConfigs()
	if len(shelves) != len(defaults) {
		return false
	}
	for i := range defaults {
		if !shelfConfigEqualsDefault(shelves[i], defaults[i]) {
			return false
		}
	}
	return true
}

func shelfConfigEqualsDefault(stored, def models.ShelfConfig) bool {
	return stored.ID == def.ID &&
		stored.Name == def.Name &&
		stored.Enabled == def.Enabled &&
		stored.Order == def.Order &&
		stored.Type == def.Type &&
		stored.LibraryID == def.LibraryID &&
		stored.ListURL == def.ListURL &&
		stored.AddonManifestURL == def.AddonManifestURL &&
		stored.AddonCatalogType == def.AddonCatalogType &&
		stored.AddonCatalogID == def.AddonCatalogID &&
		stored.AddonName == def.AddonName &&
		stored.TMDBSourceType == def.TMDBSourceType &&
		stored.TMDBSourceID == def.TMDBSourceID &&
		stored.TMDBSourceName == def.TMDBSourceName &&
		stored.TMDBMediaType == def.TMDBMediaType &&
		stored.TMDBDiscoverQuery == def.TMDBDiscoverQuery &&
		stored.TraktAccountID == def.TraktAccountID &&
		stored.TraktListType == def.TraktListType &&
		stored.TraktListID == def.TraktListID &&
		stored.SimklAccountID == def.SimklAccountID &&
		stored.SimklListType == def.SimklListType &&
		stored.SimklMediaType == def.SimklMediaType &&
		stored.LetterboxdListID == def.LetterboxdListID &&
		stored.LetterboxdListURL == def.LetterboxdListURL &&
		stored.Limit == def.Limit &&
		stored.HideUnreleased == def.HideUnreleased &&
		stored.Sort == def.Sort &&
		calendarSettingsValueEqual(stored.CalendarSources, def.CalendarSources)
}
