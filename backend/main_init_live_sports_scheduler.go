package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"novastream/api"
	"novastream/config"
	"novastream/handlers"
	"novastream/services/indexer"
	"novastream/services/profileunlock"
	"novastream/services/scheduler"
	"novastream/services/sessions"
	"novastream/services/sports"
	"novastream/services/watchrooms"
)

func (app *serverApp) initLiveSportsScheduler() {
	app.reconcileProfileLiveGuide = func() {
		if err := app.cfgManager.Update(func(current *config.Settings) error {
			if !app.settingsHandler.EnsureEPGTaskForGuide(current, "profile sources changed") {
				return config.ErrNoChange
			}
			return nil
		}); err != nil {
			log.Printf("[main] failed to persist profile guide task: %v", err)
		}
		if app.epgService.HDHomeRunRefreshDue() {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				if err := app.epgService.Refresh(ctx); err != nil {
					log.Printf("[epg] profile tuner guide refresh failed: %v", err)
				}
			}()
		}
	}
	app.userSettingsHandler.GuideChanged = app.reconcileProfileLiveGuide

	app.epgHandler = handlers.NewEPGHandler(app.epgService, app.cfgManager, app.userSettingsService)
	app.epgHandler.SetLiveChannelProvider(app.liveHandler)
	app.liveHandler.SetEPGService(app.epgService)
	if app.recordingsService != nil {
		app.recordingsService.SetRuleProviders(app.epgService, app.liveHandler, func(profileID string) time.Duration {
			currentSettings, err := app.cfgManager.Load()
			if err != nil {
				return 0
			}
			offset := currentSettings.Live.EPG.TimeOffsetMinutes
			if profileSettings, err := app.userSettingsService.Get(profileID); err == nil && profileSettings != nil && profileSettings.LiveTV.EPG != nil && profileSettings.LiveTV.EPG.TimeOffsetMinutes != nil {
				offset = *profileSettings.LiveTV.EPG.TimeOffsetMinutes
			}
			return time.Duration(offset) * time.Minute
		})
	}
	app.settingsHandler.SetEPGService(app.epgService)                     // Enable auto-refresh when new EPG sources are added
	app.settingsHandler.SetUserSettingsService(app.userSettingsService)   // Enable stripping redundant overrides
	app.settingsHandler.SetClientsLister(app.clientsService)              // Enable client→profile mapping
	app.settingsHandler.SetClientSettingsBatch(app.clientSettingsService) // Enable client settings stripping
	// The hourly update check exists only once presets do (an import adds it).
	if app.qualityPresetService.InUse(context.Background()) && handlers.EnsureQualityPresetSyncTask(&app.settings) {
		if err := app.cfgManager.Update(func(s *config.Settings) error {
			if !handlers.EnsureQualityPresetSyncTask(s) {
				return config.ErrNoChange
			}
			return nil
		}); err != nil {
			log.Printf("[main] failed to persist the quality preset sync task: %v", err)
		}
	}
	if app.settingsHandler.EnsureEPGTaskForGuide(&app.settings, "startup") {
		if err := app.cfgManager.Update(func(s *config.Settings) error {
			// The scheduler has not started yet, so the in-memory task list
			// (with the backfilled task) is the current one.
			s.ScheduledTasks.Tasks = app.settings.ScheduledTasks.Tasks
			return nil
		}); err != nil {
			log.Printf("[main] failed to persist startup EPG refresh task backfill: %v", err)
		} else {
			log.Printf("[main] persisted startup EPG refresh task backfill")
		}
	}

	// Create Sports service and handlers (ESPN-backed live scores + game-to-stream
	// matching, plus the "Manage Team Channels" links CRUD).
	sportsService := sports.NewService(app.settings.Cache.Directory)
	app.sportsHandler = handlers.NewSportsHandler(sportsService, app.liveHandler, app.epgService)
	app.sportsHandler.SetConfigManager(app.cfgManager)
	sportsLinksHandler := handlers.NewSportsLinksHandler(app.store.SportsLinks(), app.liveHandler)
	sportsLinksHandler.SetConfigManager(app.cfgManager)
	sportsService.SetEnabledLeagueIDs(app.settings.Sports.PollingLeagueIDs())
	go func() {
		refresh := func() {
			app.sportsHandler.RefreshBackground(context.Background(), sportsLinksHandler)
		}
		refresh()
		ticker := time.NewTicker(90 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			refresh()
		}
	}()

	// Create subtitles handler for external subtitle search
	subtitlesHandler := handlers.NewSubtitlesHandlerWithConfig(app.cfgManager)

	// Create image proxy handler for resizing and caching TMDB images
	app.imageHandler = handlers.NewImageHandler(app.settings.Cache.Directory)
	app.settingsHandler.SetImageHandler(app.imageHandler)                // Enable clearing image cache
	app.settingsHandler.SetPrequeueStore(app.prequeueHandler.GetStore()) // Clear prequeue when ShowParsedBadges changes
	prerollHandler := handlers.NewPrerollHandler(app.settings.Cache.Directory)

	if app.recordingsService != nil {
		app.recordingsHandler = handlers.NewRecordingsHandler(app.recordingsService, app.userService)
		app.recordingsHandler.SetRuleService(app.recordingsService)
		app.recordingsHandler.SetRetentionService(app.recordingsService)
	} else {
		app.recordingsHandler = handlers.NewRecordingsHandler(nil, app.userService)
	}
	app.recordingsHandler.SetUserSettingsService(app.userSettingsService)
	app.recordingsHandler.SetLiveAccessProvider(app.cfgManager, app.liveHandler)
	// Commercial breaks of recordings in /video/segments (comskip).
	app.recordingsHandler.SetCommercials(bridgeRecordingCommercials(app.recordingsService))
	app.videoHandler.SetRecordingSegments(app.recordingsHandler.CommercialSegments)

	// Shareable playback links: capture current stream + tracks, mint a
	// short-lived stream-scoped session on open. Persisted to Postgres so links
	// survive restarts and can be listed/managed; falls back to in-memory when no
	// datastore is configured.
	var shareLinkRepo handlers.ShareLinkRepo
	if app.store != nil {
		shareLinkRepo = app.store.ShareLinks()
	}
	app.shareHandler = handlers.NewShareHandler(handlers.NewShareStore(shareLinkRepo), app.sessionsService, app.userService, app.settings.Server.BasePath)
	app.shareHandler.SetLibraryAccessService(app.libraryAccessService)
	var watchRoomsHandler *handlers.WatchRoomsHandler

	if app.store != nil {
		app.watchRoomsService = watchrooms.New(app.store.WatchRooms(), app.userService, app.accountsService)
		app.sessionsService.SetWatchPartyPlaybackValidator(func(ctx context.Context, roomID, guestID, resource string) error {
			err := app.watchRoomsService.ValidateExternalPlayback(ctx, roomID, guestID, resource)
			if err == nil || watchrooms.IsExternalPlaybackDenied(err) {
				return err
			}
			return fmt.Errorf("%w: %v", sessions.ErrAuthorityUnavailable, err)
		})
		watchRoomsHandler = handlers.NewWatchRoomsHandler(app.watchRoomsService)
		app.watchPartyHandler = handlers.NewWatchPartyHandler(app.watchRoomsService, app.sessionsService, app.settings.Server.BasePath)
		app.watchPartyHandler.SetLibraryAccessService(app.libraryAccessService)
		app.watchPartyHandler.SetSettingsProvider(app.cfgManager)
		go func() {
			runCleanup := func() {
				ended, deleted, err := app.watchRoomsService.Cleanup(context.Background())
				if err != nil {
					log.Printf("[watch-together] lifecycle cleanup failed: %v", err)
					return
				}
				if ended > 0 || deleted > 0 {
					log.Printf("[watch-together] lifecycle cleanup ended=%d deleted=%d", ended, deleted)
				}
			}
			runCleanup()
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				runCleanup()
			}
		}()
	}

	// Click→first-frame latency instrumentation. Passive: records prequeue + HLS
	// phase timestamps into a rolling window, exposes /admin/latency (a passive
	// click→first-frame observer).
	latencyTracker := handlers.NewPlaybackLatencyTracker(400)
	app.latencyAdmin = handlers.NewPlaybackLatencyAdmin(latencyTracker)
	app.prequeueHandler.SetPlaybackLatencyTracker(latencyTracker)
	app.videoHandler.GetHLSManager().SetPlaybackLatencyTracker(latencyTracker)
	log.Printf("[startup] phase=post-video-service-wiring duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	var profileUnlockStore profileunlock.Store
	if app.store != nil {
		profileUnlockStore = app.store.ProfileUnlocks()
	}
	profileUnlockService := profileunlock.NewService(profileUnlockStore)
	profileUnlockService.StartCleanup(context.Background(), time.Hour)

	selectPreset := func(mediaType, userID, clientID, titleID string, anime bool) (string, string) {
		current, err := app.cfgManager.Load()
		if err != nil {
			return "", "none"
		}
		sel := app.indexerService.SelectQualityPreset(indexer.SearchOptions{MediaType: mediaType, UserID: userID, ClientID: clientID, TitleID: titleID, IsAnime: anime}, current)
		return sel.PresetID, sel.Source
	}
	// A title's default preset is the selection without its remembered one.
	app.prequeueHandler.SetDefaultQualityPreset(func(ctx context.Context, mediaType, userID, clientID, titleID, name string, year int, imdbID string) string {
		anime, _ := app.indexerHandler.TitleAnime(ctx, mediaType, titleID, name, year, imdbID)
		id, _ := selectPreset(mediaType, userID, clientID, "", anime)
		return id
	})
	app.qualityPresetsHandler = &handlers.QualityPresetsHandler{
		Service:        app.qualityPresetService,
		Config:         app.cfgManager,
		UserSettings:   app.userSettingsService,
		ClientSettings: app.clientSettingsService,
		Devices:        app.clientsService,
		ProfileOwner: func(profileID string) string {
			if u, ok := app.userService.Get(profileID); ok {
				return u.AccountID
			}
			return ""
		},
		SearchCache:   app.indexerService,
		PrequeueStore: app.prequeueHandler.GetStore(),
		LibraryCopy:   app.localMediaHandler.FindLibraryCopy,
		TitleAnime:    app.indexerHandler.TitleAnime,
		Select:        selectPreset,
	}
	api.Register(
		app.r,
		app.settingsHandler,
		app.metadataHandler,
		app.indexerHandler,
		app.playbackHandler,
		app.badStreamsHandler,
		app.prequeueHandler,
		app.usenetHandler,
		app.debridHandler,
		app.videoHandler,
		app.usersHandler,
		app.watchlistHandler,
		app.customListsHandler,
		app.displayListHandler,
		app.historyHandler,
		app.debugHandler,
		app.logsHandler,
		app.liveHandler,
		app.recordingsHandler,
		app.localMediaHandler,
		app.epgHandler,
		app.sportsHandler,
		sportsLinksHandler,
		app.userSettingsHandler,
		subtitlesHandler,
		app.clientsHandler,
		app.contentPreferencesHandler,
		app.hiddenItemsHandler,
		app.imageHandler,
		app.startupHandler,
		app.detailsBundleHandler,
		app.calendarHandler,
		app.remoteAccessHandler,
		prerollHandler,
		app.accountsService,
		app.sessionsService,
		app.userService,
		app.shareHandler,
		watchRoomsHandler,
		app.watchPartyHandler,
		app.settings.Server.HomepageAPIKey,
		app.latencyAdmin,
		api.WithProfileUnlocks(profileUnlockService, api.CachedSecuritySettings(app.cfgManager, 3*time.Second)),
		api.WithQualityPresets(app.qualityPresetsHandler),
		api.WithProfileStreamLimits(func(profileID string) int {
			settings, err := app.userSettingsService.Get(profileID)
			if err != nil || settings == nil || settings.Playback.MaxConcurrentStreams == nil {
				return 0
			}
			return *settings.Playback.MaxConcurrentStreams
		}),
	)
	log.Printf("[startup] phase=primary-api-routes duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	// Register Trakt accounts API routes
	app.traktAccountsHandler = handlers.NewTraktAccountsHandler(app.cfgManager, app.traktClient, app.userService, app.accountsService)
	api.RegisterTraktRoutes(app.r, app.traktAccountsHandler, app.sessionsService, app.accountsService)

	// Create Plex client and register Plex accounts handler
	app.plexAccountsHandler = handlers.NewPlexAccountsHandler(app.cfgManager, app.plexClient, app.userService, app.accountsService)

	// Create Jellyfin client and register accounts handler
	app.jellyfinAccountsHandler = handlers.NewJellyfinAccountsHandler(app.cfgManager, app.jellyfinClient)

	// Create scheduler service for background tasks
	app.schedulerService = scheduler.NewService(app.cfgManager, app.plexClient, app.traktClient, app.watchlistService)
	app.schedulerService.SetEPGService(app.epgService)
	app.schedulerService.SetLivePlaylistWarmer(app.liveHandler)
	app.schedulerService.SetHistoryService(app.historyService)
	app.schedulerService.SetMetadataService(app.metadataService)
}
