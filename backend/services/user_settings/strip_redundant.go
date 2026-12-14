package user_settings

import (
	"log"

	"novastream/config"
	"novastream/models"
)

// ClientsLister returns all known clients so we can map client→profile.
type ClientsLister interface {
	List() []models.Client
}

// ClientSettingsBatch allows bulk read/write of client settings.
type ClientSettingsBatch interface {
	GetAll() map[string]models.ClientFilterSettings
	UpdateBatch(settings map[string]models.ClientFilterSettings) error
}

// StripRedundantOverrides removes per-profile overrides that now match globalSettings,
// then removes per-client overrides that match their parent profile's effective value.
// This is called after global settings are saved.
func (s *Service) StripRedundantOverrides(globalSettings config.Settings, clientsLister ClientsLister, clientSettingsSvc ClientSettingsBatch) {
	s.mu.Lock()
	defer s.mu.Unlock()

	profileChanged := false
	for userID, us := range s.settings {
		changed := s.stripProfileSettings(&us, globalSettings)
		if changed {
			s.settings[userID] = us
		}
		// Clean up entries that are empty (either already were, or became empty after stripping)
		if isSettingsEmpty(us) {
			log.Printf("[strip-redundant] profile %q is empty, removing entry", userID)
			delete(s.settings, userID)
			profileChanged = true
		} else if changed {
			profileChanged = true
		}
	}

	if profileChanged {
		if err := s.saveLocked(); err != nil {
			log.Printf("[strip-redundant] failed to save user settings: %v", err)
		} else {
			log.Printf("[strip-redundant] saved user settings after stripping redundant overrides")
		}
	}

	// Now strip client settings using effective profile values
	if clientsLister == nil || clientSettingsSvc == nil {
		return
	}

	allClients := clientSettingsSvc.GetAll()
	if len(allClients) == 0 {
		return
	}

	// Build device→last-active user for legacy device-only keys
	clientToUser := make(map[string]string)
	for _, c := range clientsLister.List() {
		// List expands person×device instances; last write wins for last-active fallback
		clientToUser[c.ID] = c.UserID
	}

	// Build effective profile settings cache (profile values merged with global defaults)
	effectiveProfiles := make(map[string]models.UserSettings)

	clientChanged := false
	for key, cs := range allClients {
		clientID, userID, ok := models.SplitClientSettingsKey(key)
		if !ok {
			// Legacy device-only key
			clientID = key
			userID = clientToUser[clientID]
		}
		if userID == "" {
			continue
		}

		effective, exists := effectiveProfiles[userID]
		if !exists {
			effective = s.computeEffectiveProfile(userID, globalSettings)
			effectiveProfiles[userID] = effective
		}

		if stripClientSettings(&cs, effective) {
			if cs.IsEmpty() {
				delete(allClients, key)
			} else {
				allClients[key] = cs
			}
			clientChanged = true
		}
	}

	if clientChanged {
		if err := clientSettingsSvc.UpdateBatch(allClients); err != nil {
			log.Printf("[strip-redundant] failed to save client settings: %v", err)
		} else {
			log.Printf("[strip-redundant] saved client settings after stripping redundant overrides")
		}
	}
}

// computeEffectiveProfile returns the profile's settings merged with global defaults.
// Must be called while holding s.mu.
func (s *Service) computeEffectiveProfile(userID string, global config.Settings) models.UserSettings {
	us, ok := s.settings[userID]
	if !ok {
		return globalToUserSettings(global)
	}
	return mergeWithGlobal(us, global)
}

// globalToUserSettings converts global config values to the UserSettings shape.
func globalToUserSettings(g config.Settings) models.UserSettings {
	return models.UserSettings{
		Metadata: models.MetadataSettings{
			PrimaryLanguage: g.Metadata.EffectivePrimaryLanguage(),
		},
		Playback: models.PlaybackSettings{
			PreferredPlayer:               g.Playback.PreferredPlayer,
			PreferredAudioLanguage:        g.Playback.PreferredAudioLanguage,
			PreferredSubtitleLanguage:     g.Playback.PreferredSubtitleLanguage,
			AllowedTrackLanguages:         models.StringSlicePtr(g.Playback.AllowedTrackLanguages),
			PreferredSubtitleMode:         g.Playback.PreferredSubtitleMode,
			PauseWhenAppInactive:          models.BoolPtr(g.Playback.PauseWhenAppInactive),
			UseLoadingScreen:              models.BoolPtr(g.Playback.UseLoadingScreen),
			SubtitleSize:                  g.Playback.SubtitleSize,
			SubtitleUseCropDetectPosition: models.BoolPtr(g.Playback.SubtitleUseCropDetectPosition),
			SubtitleColor:                 g.Playback.SubtitleColor,
			SubtitleOpacity:               models.FloatPtr(g.Playback.SubtitleOpacity),
			SubtitleFont:                  models.StringPtr(g.Playback.SubtitleFont),
			SubtitleBold:                  models.BoolPtr(g.Playback.SubtitleBold),
			SubtitleOutlineEnabled:        models.BoolPtr(g.Playback.SubtitleOutlineEnabled),
			SubtitleOutlineColor:          g.Playback.SubtitleOutlineColor,
			SubtitleOutlineWeight:         models.FloatPtr(g.Playback.SubtitleOutlineWeight),
			SubtitleBackgroundEnabled:     models.BoolPtr(g.Playback.SubtitleBackgroundEnabled),
			SubtitleBackgroundColor:       g.Playback.SubtitleBackgroundColor,
			SubtitleBackgroundOpacity:     models.FloatPtr(g.Playback.SubtitleBackgroundOpacity),
			SeekForwardSeconds:            g.Playback.SeekForwardSeconds,
			SeekBackwardSeconds:           g.Playback.SeekBackwardSeconds,
			ForceAACTranscoding:           models.BoolPtr(g.Playback.ForceAACTranscoding),
			AutoPlayTrailersTV:            models.BoolPtr(g.Playback.AutoPlayTrailersTV),
			RewindOnResumeFromPause:       models.IntPtr(g.Playback.RewindOnResumeFromPause),
			RewindOnPlaybackStart:         models.IntPtr(g.Playback.RewindOnPlaybackStart),
			DisablePrequeue:               models.BoolPtr(g.Playback.DisablePrequeue),
			PrerollMode:                   g.Playback.PrerollMode,
			PrerollAssetID:                g.Playback.PrerollAssetID,
			PrerollMediaScope:             g.Playback.PrerollMediaScope,
			WatchlistAutoRemoveMovies:     g.Playback.WatchlistAutoRemoveMovies,
			WatchlistAutoRemoveShows:      g.Playback.WatchlistAutoRemoveShows,
			PrerollSkipIfPrequeueReady:    models.BoolPtr(g.Playback.PrerollSkipIfPrequeueReady),
			StreamMigrationEnabled:        models.BoolPtr(g.Playback.StreamMigrationEnabled),
			IgnoreDVCompatibilityCheck:    models.BoolPtr(g.Playback.IgnoreDVCompatibilityCheck),
			CreditsDetectionEnabled:       models.BoolPtr(g.Playback.CreditsDetectionEnabled),
			CreditsAutoSkip:               models.BoolPtr(g.Playback.CreditsAutoSkip || g.Playback.CreditsDetection),
			ScrobbleStartDelaySeconds:     models.IntPtr(g.Playback.ScrobbleStartDelaySeconds),
			MatchFrameRate:                models.BoolPtr(g.Playback.MatchFrameRate),
			LiveClosedCaptionExtraction:   models.BoolPtr(g.Playback.LiveClosedCaptionExtraction),
			MaxResultsPerResolution:       models.IntPtr(g.Playback.MaxResultsPerResolution),
		},
		Filtering: models.FilterSettings{
			MaxSizeMovieGB:                         models.FloatPtr(g.Filtering.MaxSizeMovieGB),
			MaxSizeEpisodeGB:                       models.FloatPtr(g.Filtering.MaxSizeEpisodeGB),
			MaxResolution:                          models.StringPtr(g.Filtering.MaxResolution),
			HDRDVPolicy:                            models.HDRDVPolicy(g.Filtering.HDRDVPolicy),
			RequiredTerms:                          g.Filtering.RequiredTerms,
			FilterOutTerms:                         g.Filtering.FilterOutTerms,
			PreferredTerms:                         g.Filtering.PreferredTerms,
			NonPreferredTerms:                      g.Filtering.NonPreferredTerms,
			DownloadPreferredTerms:                 g.Filtering.DownloadPreferredTerms,
			PreferredScraper:                       models.StringPtr(g.Filtering.PreferredScraper),
			ServicePriority:                        models.StringPtr(string(g.Filtering.ServicePriority)),
			UnknownTrackPolicy:                     string(g.Filtering.UnknownTrackPolicy),
			AdaptivePlaybackEnabled:                models.BoolPtr(g.Filtering.AdaptivePlaybackEnabled),
			AdaptiveTargetBufferFactor:             models.FloatPtr(g.Filtering.AdaptiveTargetBufferFactor),
			RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(g.Filtering.RealDebridRestrictedTermsFilterEnabled),
		},
		AnimeFiltering: models.AnimeFilteringSettings{
			AnimeLanguageEnabled:   models.BoolPtr(g.AnimeFiltering.AnimeLanguageEnabled),
			AnimePreferredLanguage: models.StringPtr(g.AnimeFiltering.AnimePreferredLanguage),
		},
		Display: models.DisplaySettings{
			BadgeVisibility:                        g.Display.BadgeVisibility,
			NavigationTabVisibility:                g.Display.NavigationTabVisibility,
			WatchStateIconStyle:                    g.Display.WatchStateIconStyle,
			IncludeUnreleasedMoviesInLists:         models.BoolPtr(g.Display.IncludeUnreleasedMoviesInLists),
			IncludeUnreleasedShowsInLists:          models.BoolPtr(g.Display.IncludeUnreleasedShowsInLists),
			IncludeUnreleasedMoviesInSearch:        models.BoolPtr(g.Display.IncludeUnreleasedMoviesInSearch),
			IncludeUnreleasedShowsInSearch:         models.BoolPtr(g.Display.IncludeUnreleasedShowsInSearch),
			BypassFilteringForAIOStreamsOnly:       models.BoolPtr(g.Display.BypassFilteringForAIOStreamsOnly),
			ShowStreamSourceInfo:                   models.BoolPtr(g.Display.ShowStreamSourceInfo),
			DisableMobileTopCarousel:               models.BoolPtr(g.Display.DisableMobileTopCarousel),
			HideContinueWatchingHeroMetadata:       models.BoolPtr(g.Display.HideContinueWatchingHeroMetadata),
			MoveDetailsRatingsToMetadata:           models.BoolPtr(g.Display.MoveDetailsRatingsToMetadata),
			HideDetailsPoster:                      models.BoolPtr(g.Display.HideDetailsPoster),
			ShowDetailsPrequeueFilename:            models.BoolPtr(g.Display.ShowDetailsPrequeueFilename),
			ShowDetailsSelectedTracks:              models.BoolPtr(g.Display.ShowDetailsSelectedTracks),
			HideTVDrawerRail:                       models.BoolPtr(g.Display.HideTVDrawerRail),
			SimpleMode:                             models.BoolPtr(g.Display.SimpleMode),
			SimpleModeHomeShelves:                  models.StringSlicePtr(g.Display.SimpleModeHomeShelves),
			DisableTVHomeCardDimming:               models.BoolPtr(g.Display.DisableTVHomeCardDimming),
			EnableAnimations:                       models.BoolPtr(g.Display.EnableAnimations),
			EnableHeroArtPanning:                   models.BoolPtr(g.Display.EnableHeroArtPanning),
			EnableHeroArtRotation:                  models.BoolPtr(g.Display.EnableHeroArtRotation),
			ShowSeriesBackdropForMissingEpisodeArt: models.BoolPtr(g.Display.ShowSeriesBackdropForMissingEpisodeArt),
			AppLanguage:                            g.Display.AppLanguage,
			Appearance: models.AppearanceSettings{
				FontScale:            g.Display.Appearance.FontScale,
				AccentColor:          g.Display.Appearance.AccentColor,
				TextColor:            g.Display.Appearance.TextColor,
				SecondaryTextColor:   g.Display.Appearance.SecondaryTextColor,
				BackgroundColor:      g.Display.Appearance.BackgroundColor,
				ModalBackgroundColor: g.Display.Appearance.ModalBackgroundColor,
				ButtonStyle:          g.Display.Appearance.ButtonStyle,
				ButtonRadius:         g.Display.Appearance.ButtonRadius,
				HighContrast:         g.Display.Appearance.HighContrast,
				ReduceOverlays:       g.Display.Appearance.ReduceOverlays,
			},
		},
		HomeShelves: models.HomeShelvesSettings{
			Views:                           g.HomeShelves.Views,
			Shelves:                         config.CloneShelfConfigs(g.HomeShelves.Shelves),
			ExploreCardPosition:             string(g.HomeShelves.ExploreCardPosition),
			ItemCap:                         g.HomeShelves.ItemCap,
			HomeShelfFocusModel:             g.HomeShelves.HomeShelfFocusModel,
			MobileTopShelfMode:              g.HomeShelves.MobileTopShelfMode,
			MobileTopShelfSourceID:          g.HomeShelves.MobileTopShelfSourceID,
			TVTopShelfMode:                  g.HomeShelves.TVTopShelfMode,
			TVTopShelfSourceID:              g.HomeShelves.TVTopShelfSourceID,
			DisableTvLandscapeCardExpansion: models.BoolPtr(g.HomeShelves.DisableTvLandscapeCardExpansion),
			HomeShelfScale:                  models.FloatPtr(g.HomeShelves.HomeShelfScale),
			HomeHeroScale:                   models.FloatPtr(g.HomeShelves.HomeHeroScale),
		},
		Network: models.NetworkSettings{
			HomeWifiSSID:     g.Network.HomeWifiSSID,
			HomeBackendUrl:   g.Network.HomeBackendUrl,
			RemoteBackendUrl: g.Network.RemoteBackendUrl,
		},
	}
}
