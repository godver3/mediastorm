package main

import (
	"context"
	"log"
	"net/http"
	"path/filepath"
	"time"

	"novastream/api"
	"novastream/handlers"
	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinweb"
	"novastream/services/numbersstation"

	"golang.org/x/time/rate"
)

func (app *serverApp) registerAdminPages() {
	app.schedulerService.SetSimklClient(app.simklClient)
	app.schedulerService.SetScrobClient(app.scrobClient)
	app.schedulerService.SetUsersService(app.userService)
	app.usersHandler.SetConfigManager(app.cfgManager)
	app.schedulerService.SetJellyfinClient(app.jellyfinClient)
	app.schedulerService.SetLocalMediaService(app.localMediaService)
	app.schedulerService.SetRemoteMediaService(app.remoteMediaService)
	if app.store != nil {
		app.schedulerService.SetHistorySyncSnapshotStore(app.store.HistorySyncSnapshots())
	}
	app.schedulerService.SetQualityPresetSyncer(app.qualityPresetService)
	app.scheduledTasksHandler = handlers.NewScheduledTasksHandler(app.cfgManager, app.schedulerService, app.userService)

	// Rate limiter for admin/account login (5/min per IP)
	app.adminLoginLimiter = api.NewIPRateLimiter(rate.Every(12*time.Second), 5)

	// Register admin UI routes
	app.jellyfinBridge = jellyfinbridge.NewController()
	// The web client's recordings list shows the pictures the bridge serves.
	app.recordingsHandler.SetImages(app.jellyfinBridge.RecordingImage)
	app.adminUIHandler = handlers.NewAdminUIHandler(app.configPath, app.settings.Log.File, app.videoHandler.GetHLSManager(), app.userService, app.userSettingsService, app.cfgManager)
	app.adminUIHandler.GuideChanged = app.reconcileProfileLiveGuide
	app.adminUIHandler.SetUsenetPoolManager(app.poolManager)

	// Keep stream throughput (Mbps) EWMAs warm in the background so the admin
	// dashboard shows live transfer speeds immediately on open, not only after a
	// dashboard has been connected for a sampling interval.
	handlers.StartThroughputSampler(context.Background(), app.videoHandler.GetHLSManager())

	app.adminUIHandler.SetDebridSearchService(app.debridSearchService)
	app.adminUIHandler.SetMetadataService(app.metadataService)
	app.adminUIHandler.SetHistoryService(app.historyService)
	app.adminUIHandler.SetWatchlistService(app.watchlistService)
	app.adminUIHandler.SetDatabaseMaintenanceServices(app.historyService, app.watchlistService)
	app.adminUIHandler.SetHiddenItemsService(app.hiddenItemsService)
	app.adminUIHandler.SetProfileCopyServices(handlers.ProfileCopyServices{
		History: app.historyService, Watchlist: app.watchlistService,
		CustomLists: app.customListsService, HiddenItems: app.hiddenItemsService,
	})
	app.adminUIHandler.SetLogsHandler(app.logsHandler)
	app.adminUIHandler.SetResolvedNZBService(app.nzbSystem.ImporterService())
	app.adminUIHandler.SetAccountsService(app.accountsService)
	app.adminUIHandler.SetInvitationsService(app.invitationsService)
	app.adminUIHandler.SetRemoteAccessService(app.remoteAccessService)
	app.adminUIHandler.SetSessionsService(app.sessionsService)
	app.adminUIHandler.SetClientsService(app.clientsService)
	app.adminUIHandler.SetClientSettingsService(app.clientSettingsService)
	app.adminUIHandler.SetCalendarService(app.calendarService)
	app.adminUIHandler.SetNotificationService(app.notificationService)
	app.adminUIHandler.SetLocalMediaService(app.localMediaService)
	app.adminUIHandler.SetRemoteMediaService(app.remoteMediaService)
	app.adminUIHandler.SetLibraryAccessService(app.libraryAccessService)

	var numbersStationHandler *handlers.NumbersStationHandler
	if app.store != nil {
		numbersStationHandler = handlers.NewNumbersStationHandler(numbersstation.New(app.store))
	}
	log.Printf("[startup] phase=admin-service-wiring duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	// Login/logout routes (no auth required)
	app.r.HandleFunc("/admin/login", app.adminUIHandler.LoginPage).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/manifest.webmanifest", app.adminUIHandler.AdminManifest).Methods(http.MethodGet, http.MethodHead)
	app.r.HandleFunc("/admin/latency", app.adminUIHandler.RequireAuth(app.latencyAdmin.ServeLatencyPage)).Methods(http.MethodGet, http.MethodOptions)
	// The latency API is an admin-only JSON endpoint on the cookie-authenticated
	// /admin/api/* namespace (same as the other browser admin APIs) so the
	// latency page can call it from the browser without extra plumbing.
	app.r.HandleFunc("/admin/api/latency", app.adminUIHandler.RequireMasterAuth(app.latencyAdmin.ServePlaybackLatencyJSON)).Methods(http.MethodGet, http.MethodOptions)
	app.r.HandleFunc("/admin/api/latency/clear", app.adminUIHandler.RequireMasterAuth(app.latencyAdmin.ClearLatencySamples)).Methods(http.MethodPost, http.MethodOptions)
	app.r.HandleFunc("/admin/login", api.RateLimitHandlerFunc(app.adminLoginLimiter, app.adminUIHandler.LoginSubmit)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/logout", app.adminUIHandler.Logout).Methods(http.MethodGet, http.MethodPost)

	// Protected admin routes (require session authentication)
	app.r.HandleFunc("/admin", app.adminUIHandler.RequireAuth(app.adminUIHandler.StatusPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/", app.adminUIHandler.RequireAuth(app.adminUIHandler.StatusPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/onboarding", app.adminUIHandler.RequireAuth(app.adminUIHandler.OnboardingPage)).Methods(http.MethodGet)
	app.adminUIHandler.RegisterSportsUI(app.r, app.sportsHandler)
	app.adminUIHandler.RegisterQualityPresets(app.r, app.qualityPresetsHandler)
	liveLineupHandler := &handlers.LiveLineupHandler{
		Live: app.liveHandler, Lineups: app.liveLineupService, Config: app.cfgManager, Users: app.userService, Accounts: app.accountsService,
	}
	app.adminUIHandler.RegisterLiveLineup(app.r, liveLineupHandler)
	// The per-source "Enabled Categories" filter is retired: what it let
	// through is kept as lineup rules. A failure leaves the filter in place.
	if err := liveLineupHandler.MigrateImportFilters(context.Background(), app.userSettingsService); err != nil {
		log.Printf("[live-lineup] category filters not moved into lineups (they still apply): %v", err)
	}
	app.r.HandleFunc("/admin/settings", app.adminUIHandler.RequireAuth(app.adminUIHandler.SettingsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/status", app.adminUIHandler.RequireAuth(app.adminUIHandler.StatusPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/history", app.adminUIHandler.RequireAuth(app.adminUIHandler.HistoryPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/tools", app.adminUIHandler.RequireAuth(app.adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/tasks", app.adminUIHandler.RequireAuth(app.adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/integrations", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/tools/hidden-items", app.adminUIHandler.RequireAuth(app.adminUIHandler.HiddenItemsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/tools/resolved-nzbs", app.adminUIHandler.RequireAuth(app.adminUIHandler.ResolvedNZBsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/tools/bad-streams", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.BadStreamsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/recordings", app.adminUIHandler.RequireAuth(app.adminUIHandler.RecordingsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/prequeue", app.adminUIHandler.RequireAuth(app.adminUIHandler.PrequeuePage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/search", app.adminUIHandler.RequireAuth(app.adminUIHandler.SearchPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/playback", app.adminUIHandler.RequireAuth(app.adminUIHandler.PlaybackPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.AccountsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/invitations", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.AccountsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/remote-access", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.AccountsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/paired-devices", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.PairedDevicesPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/jellyfin-devices", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.JellyfinDevicesPage)).Methods(http.MethodGet)
	jellyfinBridgeAdmin := handlers.NewJellyfinBridgeAdmin(app.cfgManager, jellyfinBridgeController{app.jellyfinBridge})
	// Automatic jellyfin-web updates (Jellyfin Bridge → Web Client), checked daily while on.
	var jellyfinWebErr error
	app.jellyfinWeb, jellyfinWebErr = jellyfinweb.New(filepath.Join(app.settings.Cache.Directory, "jellyfin-web"))
	if jellyfinWebErr != nil {
		log.Printf("[jellyfin-web] automatic updates unavailable: %v", jellyfinWebErr)
	} else {
		jellyfinBridgeAdmin.SetWebClientUpdater(app.jellyfinWeb)
		go app.jellyfinWeb.Run(context.Background(), func() bool {
			s, err := app.cfgManager.Load()
			return err == nil && s.JellyfinBridge.Enabled && s.JellyfinBridge.WebClientAutoUpdate
		})
	}
	plexBridgeAdmin := handlers.NewPlexBridgeAdmin(app.cfgManager, plexBridgeController{app.plexBridge}, app.userService)
	app.r.HandleFunc("/admin/api/plex-bridge", app.adminUIHandler.RequireMasterAuth(plexBridgeAdmin.Get)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/plex-bridge", app.adminUIHandler.RequireMasterAuth(plexBridgeAdmin.Put)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/plex-bridge/link", app.adminUIHandler.RequireMasterAuth(plexBridgeAdmin.Link)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/plex-bridge/claim", app.adminUIHandler.RequireMasterAuth(plexBridgeAdmin.Claim)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/plex-bridge/unlink", app.adminUIHandler.RequireMasterAuth(plexBridgeAdmin.Unlink)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/plex-bridge/own/{profileID}", app.adminUIHandler.RequireMasterAuth(plexBridgeAdmin.UnlinkOwn)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/plex-bridge/sync", app.adminUIHandler.RequireMasterAuth(plexBridgeAdmin.Sync)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/jellyfin-bridge", app.adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.Get)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/jellyfin-bridge", app.adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.Put)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/jellyfin-bridge/test", app.adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.Test)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/jellyfin-bridge/web-client/update", app.adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.UpdateWebClient)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/jellyfin-devices", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.GetJellyfinDevices)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/jellyfin-devices/{deviceID}", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.RevokeJellyfinDevice)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/notifications", app.adminUIHandler.RequireAuth(app.adminUIHandler.NotificationsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/library", app.adminUIHandler.RequireAuth(app.adminUIHandler.LibraryPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/kids-settings", app.adminUIHandler.RequireAuth(app.adminUIHandler.KidsSettingsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/schedule", app.adminUIHandler.RequireAuth(app.adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/calendar", app.adminUIHandler.RequireAuth(app.adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/schedule", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetCalendarData)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/calendar", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetCalendarData)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/schema", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetSchema)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/status", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetStatus)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/hardware-acceleration/status", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.GetHardwareAccelerationStatus)).Methods(http.MethodGet)
	updatesHandler := handlers.NewUpdatesHandler()
	app.r.HandleFunc("/admin/api/updates/status", app.adminUIHandler.RequireAuth(updatesHandler.Status)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/onboarding/status", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.GetOnboardingStatus)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/diagnostics", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.GetDiagnostics)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/onboarding/skip", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.SkipOnboarding)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/onboarding/complete", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.CompleteOnboarding)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/walkthrough/dismiss", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.DismissAdminWalkthrough)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/clients/messages", app.adminUIHandler.RequireMasterAuth(app.clientsHandler.SendMessage)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/streams", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetStreams)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/streams/sse", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetStreamsSSE)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/streams/{streamID}/terminate", app.adminUIHandler.RequireAuth(app.adminUIHandler.TerminateStream)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/restart", app.adminUIHandler.RequireMasterAuth(app.cleanupDashboard.RestartServer)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/dashboard/stats", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetDashboardStats)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/dashboard/layout", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetDashboardLayout)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/dashboard/layout", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.SaveDashboardLayout)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/dashboard/layout", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.ResetDashboardLayout)).Methods(http.MethodDelete)
	if numbersStationHandler != nil {
		numbersStationLimiter := api.NewIPRateLimiter(rate.Every(6*time.Second), 10)
		app.r.HandleFunc("/admin/api/numbers-station", app.adminUIHandler.RequireAuth(numbersStationHandler.State)).Methods(http.MethodGet)
		app.r.HandleFunc("/admin/api/numbers-station/answer", app.adminUIHandler.RequireAuth(api.RateLimitHandlerFunc(numbersStationLimiter, numbersStationHandler.Submit))).Methods(http.MethodPost)
		app.r.HandleFunc("/account/api/numbers-station", app.adminUIHandler.RequireAuth(numbersStationHandler.State)).Methods(http.MethodGet)
		app.r.HandleFunc("/account/api/numbers-station/answer", app.adminUIHandler.RequireAuth(api.RateLimitHandlerFunc(numbersStationLimiter, numbersStationHandler.Submit))).Methods(http.MethodPost)
	}
	app.r.HandleFunc("/admin/api/debrid-status", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetDebridStatus)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/discovery/presets", app.adminUIHandler.RequireAuth(app.settingsHandler.RegionalDiscoveryPresets)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/user-settings", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetUserSettings)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/user-settings", app.adminUIHandler.RequireAuth(app.adminUIHandler.SaveUserSettings)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/user-settings", app.adminUIHandler.RequireAuth(app.adminUIHandler.ResetUserSettings)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/settings/propagate", app.adminUIHandler.RequireAuth(app.adminUIHandler.PropagateSettings)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/users/{userID}/hidden-items", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetHiddenItems)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/users/{userID}/hidden-items/{mediaType}/{id}", app.adminUIHandler.RequireAuth(app.adminUIHandler.UnhideHiddenItem)).Methods(http.MethodDelete)

	// Global settings endpoint (master only)
	app.r.HandleFunc("/admin/api/settings", app.adminUIHandler.RequireMasterAuth(app.settingsHandler.GetSettings)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/settings", app.adminUIHandler.RequireMasterAuth(app.settingsHandler.PutSettings)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/settings/branding/{slot}/image", app.adminUIHandler.RequireMasterAuth(app.settingsHandler.GetBrandingImageStatus)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/settings/branding/{slot}/image", app.adminUIHandler.RequireMasterAuth(app.settingsHandler.UploadBrandingImage)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/settings/branding/{slot}/image", app.adminUIHandler.RequireMasterAuth(app.settingsHandler.DeleteBrandingImage)).Methods(http.MethodDelete)

	// Search and metadata endpoints (for admin search page)
	app.r.HandleFunc("/admin/api/users", app.adminUIHandler.RequireAuth(app.usersHandler.List)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/search", app.adminUIHandler.RequireAuth(app.metadataHandler.Search)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/lists/tmdb/sources", app.adminUIHandler.RequireAuth(app.metadataHandler.TMDBSources)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/metadata/series/details", app.adminUIHandler.RequireAuth(app.metadataHandler.SeriesDetails)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/metadata/movie/details", app.adminUIHandler.RequireAuth(app.metadataHandler.MovieDetails)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/users/{userID}/details-shell", app.adminUIHandler.RequireAuth(app.detailsBundleHandler.GetDetailsShell)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/users/{userID}/details-bundle", app.adminUIHandler.RequireAuth(app.detailsBundleHandler.GetDetailsBundle)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/users/{userID}/history/progress", app.adminUIHandler.RequireAuth(app.historyHandler.UpdatePlaybackProgress)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/indexers/search", app.adminUIHandler.RequireAuth(app.indexerHandler.Search)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/indexers/search-test", app.adminUIHandler.RequireAuth(app.indexerHandler.SearchTest)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/playback/resolve", app.adminUIHandler.RequireAuth(app.playbackHandler.Resolve)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/bad-streams", app.adminUIHandler.RequireMasterAuth(app.badStreamsHandler.List)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/bad-streams", app.adminUIHandler.RequireMasterAuth(app.badStreamsHandler.Mark)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/bad-streams", app.adminUIHandler.RequireMasterAuth(app.badStreamsHandler.Clear)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/bad-streams/{id}", app.adminUIHandler.RequireMasterAuth(app.badStreamsHandler.Delete)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/playback/strm", app.adminUIHandler.RequireAuth(app.adminUIHandler.DownloadSTRM)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/share/create", app.adminUIHandler.RequireAuth(app.shareHandler.Create)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/share/links", app.adminUIHandler.RequireAuth(app.shareHandler.List)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/share/links/active", app.adminUIHandler.RequireAuth(app.shareHandler.SetActive)).Methods(http.MethodPost)
}
