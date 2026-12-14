package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"novastream/config"

	"novastream/models"
)

// GetUserSettings returns user-specific settings as JSON
func (h *AdminUIHandler) GetUserSettings(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	if userID == "" {
		http.Error(w, "userId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, userID); !ok {
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("raw")), "true") {
		userSettings, err := h.userSettingsService.Get(userID)
		if err != nil {
			http.Error(w, "Failed to load user settings", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if userSettings == nil {
			json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
			scopeUserLiveSettings(userSettings, h.configManager, userID, accountID, false)
		}
		json.NewEncoder(w).Encode(userSettings)
		return
	}

	// Get global settings as defaults
	globalSettings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load global settings", http.StatusInternalServerError)
		return
	}
	maxStreams := globalSettings.Live.MaxStreams
	if maxStreams < 0 {
		maxStreams = 0
	}

	shelves := config.CloneShelfConfigs(globalSettings.HomeShelves.Shelves)

	defaults := models.UserSettings{
		Playback: models.PlaybackSettings{
			PreferredPlayer:             globalSettings.Playback.PreferredPlayer,
			PreferredAudioLanguage:      globalSettings.Playback.PreferredAudioLanguage,
			PreferredSubtitleLanguage:   globalSettings.Playback.PreferredSubtitleLanguage,
			AllowedTrackLanguages:       models.StringSlicePtr(globalSettings.Playback.AllowedTrackLanguages),
			PreferredSubtitleMode:       globalSettings.Playback.PreferredSubtitleMode,
			PauseWhenAppInactive:        models.BoolPtr(globalSettings.Playback.PauseWhenAppInactive),
			UseLoadingScreen:            models.BoolPtr(globalSettings.Playback.UseLoadingScreen),
			SubtitleSize:                globalSettings.Playback.SubtitleSize,
			SubtitleColor:               globalSettings.Playback.SubtitleColor,
			SubtitleOpacity:             models.FloatPtr(globalSettings.Playback.SubtitleOpacity),
			SubtitleFont:                models.StringPtr(globalSettings.Playback.SubtitleFont),
			SubtitleBold:                models.BoolPtr(globalSettings.Playback.SubtitleBold),
			SubtitleOutlineEnabled:      models.BoolPtr(globalSettings.Playback.SubtitleOutlineEnabled),
			SubtitleOutlineColor:        globalSettings.Playback.SubtitleOutlineColor,
			SubtitleOutlineWeight:       models.FloatPtr(globalSettings.Playback.SubtitleOutlineWeight),
			SubtitleBackgroundEnabled:   models.BoolPtr(globalSettings.Playback.SubtitleBackgroundEnabled),
			SubtitleBackgroundColor:     globalSettings.Playback.SubtitleBackgroundColor,
			SubtitleBackgroundOpacity:   models.FloatPtr(globalSettings.Playback.SubtitleBackgroundOpacity),
			SeekForwardSeconds:          globalSettings.Playback.SeekForwardSeconds,
			SeekBackwardSeconds:         globalSettings.Playback.SeekBackwardSeconds,
			ForceAACTranscoding:         models.BoolPtr(globalSettings.Playback.ForceAACTranscoding),
			AutoPlayTrailersTV:          models.BoolPtr(globalSettings.Playback.AutoPlayTrailersTV),
			RewindOnResumeFromPause:     models.IntPtr(globalSettings.Playback.RewindOnResumeFromPause),
			RewindOnPlaybackStart:       models.IntPtr(globalSettings.Playback.RewindOnPlaybackStart),
			DisablePrequeue:             models.BoolPtr(globalSettings.Playback.DisablePrequeue),
			PrerollMode:                 globalSettings.Playback.PrerollMode,
			PrerollAssetID:              globalSettings.Playback.PrerollAssetID,
			PrerollMediaScope:           globalSettings.Playback.PrerollMediaScope,
			WatchlistAutoRemoveMovies:   globalSettings.Playback.WatchlistAutoRemoveMovies,
			WatchlistAutoRemoveShows:    globalSettings.Playback.WatchlistAutoRemoveShows,
			PrerollSkipIfPrequeueReady:  models.BoolPtr(globalSettings.Playback.PrerollSkipIfPrequeueReady),
			StreamMigrationEnabled:      models.BoolPtr(globalSettings.Playback.StreamMigrationEnabled),
			IgnoreDVCompatibilityCheck:  models.BoolPtr(globalSettings.Playback.IgnoreDVCompatibilityCheck),
			CreditsDetectionEnabled:     models.BoolPtr(globalSettings.Playback.CreditsDetectionEnabled),
			CreditsAutoSkip:             models.BoolPtr(globalSettings.Playback.CreditsAutoSkip || globalSettings.Playback.CreditsDetection),
			ScrobbleStartDelaySeconds:   models.IntPtr(globalSettings.Playback.ScrobbleStartDelaySeconds),
			MatchFrameRate:              models.BoolPtr(globalSettings.Playback.MatchFrameRate),
			LiveClosedCaptionExtraction: models.BoolPtr(globalSettings.Playback.LiveClosedCaptionExtraction),
			MaxResultsPerResolution:     models.IntPtr(globalSettings.Playback.MaxResultsPerResolution),
		},
		HomeShelves: models.HomeShelvesSettings{
			Shelves:                         shelves,
			ExploreCardPosition:             string(globalSettings.HomeShelves.ExploreCardPosition),
			ItemCap:                         globalSettings.HomeShelves.ItemCap,
			HomeShelfFocusModel:             globalSettings.HomeShelves.HomeShelfFocusModel,
			DisableTvLandscapeCardExpansion: models.BoolPtr(globalSettings.HomeShelves.DisableTvLandscapeCardExpansion),
			HomeShelfScale:                  models.FloatPtr(globalSettings.HomeShelves.HomeShelfScale),
			HomeHeroScale:                   models.FloatPtr(globalSettings.HomeShelves.HomeHeroScale),
		},
		Filtering: models.FilterSettings{
			MaxSizeMovieGB:                         models.FloatPtr(globalSettings.Filtering.MaxSizeMovieGB),
			MaxSizeEpisodeGB:                       models.FloatPtr(globalSettings.Filtering.MaxSizeEpisodeGB),
			MaxResolution:                          models.StringPtr(globalSettings.Filtering.MaxResolution),
			HDRDVPolicy:                            models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy),
			RequiredTerms:                          globalSettings.Filtering.RequiredTerms,
			FilterOutTerms:                         globalSettings.Filtering.FilterOutTerms,
			PreferredTerms:                         globalSettings.Filtering.PreferredTerms,
			NonPreferredTerms:                      globalSettings.Filtering.NonPreferredTerms,
			PreferredScraper:                       models.StringPtr(globalSettings.Filtering.PreferredScraper),
			ServicePriority:                        models.StringPtr(string(globalSettings.Filtering.ServicePriority)),
			UnknownTrackPolicy:                     string(globalSettings.Filtering.UnknownTrackPolicy),
			AdaptivePlaybackEnabled:                models.BoolPtr(globalSettings.Filtering.AdaptivePlaybackEnabled),
			AdaptiveTargetBufferFactor:             models.FloatPtr(globalSettings.Filtering.AdaptiveTargetBufferFactor),
			RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(globalSettings.Filtering.RealDebridRestrictedTermsFilterEnabled),
		},
		LiveTV: models.LiveTVSettings{
			HiddenChannels:     []string{},
			FavoriteChannels:   []string{},
			SelectedCategories: []string{},
			MaxStreams:         &maxStreams,
		},
		Display: models.DisplaySettings{
			BadgeVisibility:                              globalSettings.Display.BadgeVisibility,
			NavigationTabVisibility:                      globalSettings.Display.NavigationTabVisibility,
			WatchStateIconStyle:                          globalSettings.Display.WatchStateIconStyle,
			IncludeUnreleasedMoviesInLists:               models.BoolPtr(globalSettings.Display.IncludeUnreleasedMoviesInLists),
			IncludeUnreleasedShowsInLists:                models.BoolPtr(globalSettings.Display.IncludeUnreleasedShowsInLists),
			IncludeUnreleasedMoviesInSearch:              models.BoolPtr(globalSettings.Display.IncludeUnreleasedMoviesInSearch),
			IncludeUnreleasedShowsInSearch:               models.BoolPtr(globalSettings.Display.IncludeUnreleasedShowsInSearch),
			BypassFilteringForAIOStreamsOnly:             models.BoolPtr(globalSettings.Display.BypassFilteringForAIOStreamsOnly),
			ShowStreamSourceInfo:                         models.BoolPtr(globalSettings.Display.ShowStreamSourceInfo),
			DisableMobileTopCarousel:                     models.BoolPtr(globalSettings.Display.DisableMobileTopCarousel),
			HideContinueWatchingHeroMetadata:             models.BoolPtr(globalSettings.Display.HideContinueWatchingHeroMetadata),
			MoveDetailsRatingsToMetadata:                 models.BoolPtr(globalSettings.Display.MoveDetailsRatingsToMetadata),
			HideDetailsPoster:                            models.BoolPtr(globalSettings.Display.HideDetailsPoster),
			ShowDetailsPrequeueFilename:                  models.BoolPtr(globalSettings.Display.ShowDetailsPrequeueFilename),
			ShowDetailsSelectedTracks:                    models.BoolPtr(globalSettings.Display.ShowDetailsSelectedTracks),
			HideTVDrawerRail:                             models.BoolPtr(globalSettings.Display.HideTVDrawerRail),
			SimpleMode:                                   models.BoolPtr(globalSettings.Display.SimpleMode),
			SimpleModeHomeShelves:                        models.StringSlicePtr(globalSettings.Display.SimpleModeHomeShelves),
			DisableTVHomeCardDimming:                     models.BoolPtr(globalSettings.Display.DisableTVHomeCardDimming),
			EnableAnimations:                             models.BoolPtr(globalSettings.Display.EnableAnimations),
			EnableHeroArtPanning:                         models.BoolPtr(globalSettings.Display.EnableHeroArtPanning),
			EnableHeroArtRotation:                        models.BoolPtr(globalSettings.Display.EnableHeroArtRotation),
			ShowSeriesBackdropForMissingEpisodeArt:       models.BoolPtr(globalSettings.Display.ShowSeriesBackdropForMissingEpisodeArt),
			BlurUnwatchedEpisodeThumbnails:               models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeThumbnails),
			BlurUnwatchedEpisodeThumbnailsIncludeCurrent: models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeThumbnailsIncludeCurrent),
			BlurUnwatchedEpisodeOverviews:                models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeOverviews),
			BlurUnwatchedEpisodeOverviewsIncludeCurrent:  models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeOverviewsIncludeCurrent),
			AppLanguage:                                  globalSettings.Display.AppLanguage,
			Appearance: models.AppearanceSettings{
				FontScale:            globalSettings.Display.Appearance.FontScale,
				AccentColor:          globalSettings.Display.Appearance.AccentColor,
				TextColor:            globalSettings.Display.Appearance.TextColor,
				SecondaryTextColor:   globalSettings.Display.Appearance.SecondaryTextColor,
				BackgroundColor:      globalSettings.Display.Appearance.BackgroundColor,
				ModalBackgroundColor: globalSettings.Display.Appearance.ModalBackgroundColor,
				ButtonStyle:          globalSettings.Display.Appearance.ButtonStyle,
				ButtonRadius:         globalSettings.Display.Appearance.ButtonRadius,
				HighContrast:         globalSettings.Display.Appearance.HighContrast,
				ReduceOverlays:       globalSettings.Display.Appearance.ReduceOverlays,
			},
		},
	}

	userSettings, err := h.userSettingsService.GetWithDefaults(userID, defaults)
	if err != nil {
		http.Error(w, "Failed to load user settings", http.StatusInternalServerError)
		return
	}

	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		scopeUserLiveSettings(&userSettings, h.configManager, userID, accountID, false)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(userSettings)
}

// SaveUserSettings saves user-specific settings
func (h *AdminUIHandler) SaveUserSettings(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	if userID == "" {
		http.Error(w, "userId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, userID); !ok {
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	var settings models.UserSettings
	if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	previous, _ := h.userSettingsService.Get(userID)
	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		restoreScopedLiveSettings(&settings, previous, h.configManager, userID, accountID, false)
		if msg := h.householdStreamLimitViolation(accountID, settings.Playback.MaxConcurrentStreams); msg != "" {
			writeJSONError(w, msg, http.StatusBadRequest)
			return
		}
	}
	keepUserQualityPresets(&settings, previous)
	if err := h.userSettingsService.Update(userID, settings); err != nil {
		http.Error(w, "Failed to save user settings", http.StatusInternalServerError)
		return
	}
	if h.GuideChanged != nil && (previous == nil || liveGuideSourcesChanged(previous.LiveTV, settings.LiveTV)) {
		h.GuideChanged()
	}
	if h.calendarService != nil {
		h.calendarService.Refresh()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(settings)
}

// householdStreamLimitViolation reports why a household may not give one of its
// people this stream limit: a person's limit can't exceed the household's.
func (h *AdminUIHandler) householdStreamLimitViolation(accountID string, limit *int) string {
	if limit == nil || *limit <= 0 || h.accountsService == nil {
		return ""
	}
	account, ok := h.accountsService.Get(accountID)
	if !ok || account.MaxStreams <= 0 || *limit <= account.MaxStreams {
		return ""
	}
	return fmt.Sprintf("A person's stream limit cannot exceed the household limit (%d)", account.MaxStreams)
}

// ResetUserSettings resets user-specific settings to global defaults
func (h *AdminUIHandler) ResetUserSettings(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	if userID == "" {
		http.Error(w, "userId parameter required", http.StatusBadRequest)
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	if err := h.userSettingsService.Delete(userID); err != nil {
		http.Error(w, "Failed to reset user settings", http.StatusInternalServerError)
		return
	}
	if h.calendarService != nil {
		h.calendarService.Refresh()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "User settings reset to global defaults",
	})
}
