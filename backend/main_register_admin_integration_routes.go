package main

import (
	"fmt"
	"log"
	"net/http"
	"time"

	"novastream/api"
	"novastream/handlers"
	"novastream/services/backup"
	"novastream/services/prewarm"
)

import ()

func (app *serverApp) registerAdminIntegrationRoutes() {
	app.r.HandleFunc("/admin/api/trakt/history", app.adminUIHandler.RequireAuth(app.adminUIHandler.TraktGetHistory)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/trakt/import/watchlist", app.adminUIHandler.RequireAuth(app.adminUIHandler.TraktImportWatchlist)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/trakt/import/history", app.adminUIHandler.RequireAuth(app.adminUIHandler.TraktImportHistory)).Methods(http.MethodPost)

	// Trakt multi-account management (admin routes)
	app.r.HandleFunc("/admin/api/trakt/accounts", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/trakt/accounts", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.GetAccount)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.UpdateAccount)).Methods(http.MethodPatch)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}/auth/start", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.StartAuth)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}/auth/check/{deviceCode}", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.CheckAuth)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}/disconnect", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.Disconnect)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}/scrobbling", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.SetScrobbling)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}/history", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.GetHistory)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}/watchlist", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.GetWatchlist)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/trakt/accounts/{accountID}/lists", app.adminUIHandler.RequireAuth(app.traktAccountsHandler.GetLists)).Methods(http.MethodGet)

	// Profile Trakt linking (admin routes)
	app.r.HandleFunc("/admin/api/users/{userID}/trakt", app.adminUIHandler.RequireAuth(app.usersHandler.SetTraktAccount)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/users/{userID}/trakt", app.adminUIHandler.RequireAuth(app.usersHandler.ClearTraktAccount)).Methods(http.MethodDelete)

	// Profile MDBList linking (admin routes)
	app.r.HandleFunc("/admin/api/users/{userID}/mdblist", app.adminUIHandler.RequireAuth(app.usersHandler.SetMdblistAccount)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/users/{userID}/mdblist", app.adminUIHandler.RequireAuth(app.usersHandler.ClearMdblistAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/users/{userID}/simkl", app.adminUIHandler.RequireAuth(app.usersHandler.SetSimklAccount)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/users/{userID}/simkl", app.adminUIHandler.RequireAuth(app.usersHandler.ClearSimklAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/users/{userID}/scrob", app.adminUIHandler.RequireAuth(app.usersHandler.SetScrobAccount)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/users/{userID}/scrob", app.adminUIHandler.RequireAuth(app.usersHandler.ClearScrobAccount)).Methods(http.MethodDelete)

	// MDBList multi-account management (admin routes)
	app.r.HandleFunc("/admin/api/mdblist/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetMDBListAccounts)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/mdblist/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.CreateMDBListAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/mdblist/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.UpdateMDBListAccount)).Methods(http.MethodPatch)
	app.r.HandleFunc("/admin/api/mdblist/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.DeleteMDBListAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/publicmetadb/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.ListPublicMetaDBAccounts)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/publicmetadb/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.CreatePublicMetaDBAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/publicmetadb/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.DeletePublicMetaDBAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/publicmetadb/accounts/{accountID}/lists", app.adminUIHandler.RequireAuth(app.adminUIHandler.PublicMetaDBLists)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/simkl/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetSimklAccounts)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/simkl/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.CreateSimklAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/simkl/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.UpdateSimklAccount)).Methods(http.MethodPatch)
	app.r.HandleFunc("/admin/api/simkl/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.DeleteSimklAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/simkl/accounts/{accountID}/auth/start", app.adminUIHandler.RequireAuth(app.adminUIHandler.StartSimklAuth)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/simkl/accounts/{accountID}/auth/check/{userCode}", app.adminUIHandler.RequireAuth(app.adminUIHandler.CheckSimklAuth)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/simkl/accounts/{accountID}/disconnect", app.adminUIHandler.RequireAuth(app.adminUIHandler.DisconnectSimklAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/scrob/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetScrobAccounts)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/scrob/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.CreateScrobAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/scrob/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.UpdateScrobAccount)).Methods(http.MethodPatch)
	app.r.HandleFunc("/admin/api/scrob/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.DeleteScrobAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/scrob/accounts/{accountID}/test", app.adminUIHandler.RequireAuth(app.adminUIHandler.TestScrobAccount)).Methods(http.MethodPost)

	// Plex multi-account management (admin routes)
	app.r.HandleFunc("/admin/api/plex/accounts", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/plex/accounts", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}/pin", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.CreatePIN)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}/pin/{pinID}", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.CheckPIN)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}/disconnect", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.Disconnect)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}/history", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.GetHistory)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}/servers", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.GetServers)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}/users", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.GetHomeUsers)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/plex/accounts/{accountID}/watchlist", app.adminUIHandler.RequireAuth(app.plexAccountsHandler.GetWatchlist)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/plex/import/history", app.adminUIHandler.RequireAuth(app.adminUIHandler.PlexImportHistory)).Methods(http.MethodPost)

	// Jellyfin multi-account management (admin routes)
	app.r.HandleFunc("/admin/api/jellyfin/accounts", app.adminUIHandler.RequireAuth(app.jellyfinAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/jellyfin/accounts", app.adminUIHandler.RequireAuth(app.jellyfinAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/jellyfin/accounts/{accountID}", app.adminUIHandler.RequireAuth(app.jellyfinAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/jellyfin/accounts/{accountID}/test", app.adminUIHandler.RequireAuth(app.jellyfinAccountsHandler.TestConnection)).Methods(http.MethodPost)

	// Profile Plex linking (admin routes)
	app.r.HandleFunc("/admin/api/users/{userID}/plex", app.adminUIHandler.RequireAuth(app.usersHandler.SetPlexAccount)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/users/{userID}/plex", app.adminUIHandler.RequireAuth(app.usersHandler.ClearPlexAccount)).Methods(http.MethodDelete)

	// Client device management (admin routes)
	app.r.HandleFunc("/admin/api/clients", app.adminUIHandler.RequireAuth(app.clientsHandler.List)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/clients/{clientID}", app.adminUIHandler.RequireAuth(app.clientsHandler.Get)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/clients/{clientID}", app.adminUIHandler.RequireAuth(app.clientsHandler.Update)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/clients/{clientID}", app.adminUIHandler.RequireAuth(app.clientsHandler.Delete)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/clients/{clientID}/settings", app.adminUIHandler.RequireAuth(app.clientsHandler.GetSettings)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/clients/{clientID}/settings", app.adminUIHandler.RequireAuth(app.clientsHandler.UpdateSettings)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/clients/{clientID}/settings", app.adminUIHandler.RequireAuth(app.clientsHandler.ResetSettings)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/clients/{clientID}/ping", app.adminUIHandler.RequireAuth(app.clientsHandler.Ping)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/clients/{clientID}/reassign", app.adminUIHandler.RequireAuth(app.clientsHandler.Reassign)).Methods(http.MethodPost)

	// Scheduled tasks routes (master account only)
	app.r.HandleFunc("/admin/api/scheduled-tasks", app.adminUIHandler.RequireAuth(app.scheduledTasksHandler.ListTasks)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/scheduled-tasks", app.adminUIHandler.RequireAuth(app.scheduledTasksHandler.CreateTask)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/scheduled-tasks/{taskID}", app.adminUIHandler.RequireAuth(app.scheduledTasksHandler.UpdateTask)).Methods(http.MethodPut)
	app.r.HandleFunc("/admin/api/scheduled-tasks/{taskID}", app.adminUIHandler.RequireAuth(app.scheduledTasksHandler.DeleteTask)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/scheduled-tasks/{taskID}/run", app.adminUIHandler.RequireAuth(app.scheduledTasksHandler.RunTaskNow)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/scheduled-tasks/{taskID}/toggle", app.adminUIHandler.RequireAuth(app.scheduledTasksHandler.ToggleTask)).Methods(http.MethodPost)

	// Backup routes (master account only)
	var backupService *backup.Service
	backupService, app.err = backup.NewService(app.settings.Cache.Directory, app.cfgManager)
	if app.err != nil {
		log.Printf("warning: failed to initialize backup service: %v", app.err)
	} else {
		if app.store != nil {
			backupService.SetDataStore(app.store)
		}
		backupHandler := handlers.NewBackupHandler(backupService)
		app.schedulerService.SetBackupService(backupService)
		app.r.HandleFunc("/admin/backup", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.BackupPage)).Methods(http.MethodGet)
		app.r.HandleFunc("/admin/api/backups", app.adminUIHandler.RequireMasterAuth(backupHandler.ListBackups)).Methods(http.MethodGet)
		app.r.HandleFunc("/admin/api/backups", app.adminUIHandler.RequireMasterAuth(backupHandler.CreateBackup)).Methods(http.MethodPost)
		app.r.HandleFunc("/admin/api/backups/restore", app.adminUIHandler.RequireMasterAuth(backupHandler.RestoreBackupUpload)).Methods(http.MethodPost)
		app.r.HandleFunc("/admin/api/backups/{filename}/download", app.adminUIHandler.RequireMasterAuth(backupHandler.DownloadBackup)).Methods(http.MethodGet)
		app.r.HandleFunc("/admin/api/backups/{filename}/restore", app.adminUIHandler.RequireMasterAuth(backupHandler.RestoreBackup)).Methods(http.MethodPost)
		app.r.HandleFunc("/admin/api/backups/{filename}", app.adminUIHandler.RequireMasterAuth(backupHandler.DeleteBackup)).Methods(http.MethodDelete)
		app.r.HandleFunc("/api/admin/export", app.adminUIHandler.RequireMasterAuth(backupHandler.ExportData)).Methods(http.MethodGet)
		app.r.HandleFunc("/api/admin/import", app.adminUIHandler.RequireMasterAuth(backupHandler.ImportData)).Methods(http.MethodPost)
		fmt.Println("💾 Backup management available at /admin/backup")
	}

	// Prewarm service for pre-resolving continue watching items
	app.prewarmService = prewarm.NewService(app.cfgManager, app.settings.Cache.Directory)
	if app.store != nil {
		app.prewarmService.SetDataStore(app.store)
	}
	app.prewarmService.SetHistoryService(app.historyService)
	app.prewarmService.SetMovieInfoProvider(app.metadataService)
	app.prewarmService.SetUsersService(app.userService)
	app.prewarmService.SetShelfProvider(app.startupHandler)
	app.prewarmService.SetClientsService(app.clientsService)
	app.prewarmService.SetPrequeueStore(app.prequeueHandler.GetStore())
	app.prewarmService.SetDebridStreaming(app.debridStreamingProvider)
	app.prewarmService.SetWorkerFunc(app.prequeueHandler.RunWorkerSync)
	app.prewarmService.SetScopedWorkerFunc(app.prequeueHandler.RunWorkerSyncScoped)
	app.prewarmService.SetScopeKeyFunc(app.prequeueHandler.PrequeueSettingsScopeKey)
	app.schedulerService.SetPrewarmService(app.prewarmService)
	app.prequeueHandler.SetPrewarmService(app.prewarmService)
	if app.videoHandler != nil {
		app.videoHandler.SetPrewarmService(app.prewarmService)
	}

	// Admin prequeue viewer endpoint
	prequeueAdminHandler := handlers.NewAdminHandler(app.videoHandler.GetHLSManager())
	prequeueAdminHandler.SetUserService(app.userService)
	prequeueAdminHandler.SetPrequeueStore(app.prequeueHandler.GetStore())
	app.r.HandleFunc("/admin/api/prequeue", app.adminUIHandler.RequireMasterAuth(prequeueAdminHandler.GetPrequeueEntries)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/prequeue", app.adminUIHandler.RequireMasterAuth(prequeueAdminHandler.ClearAllPrequeueEntries)).Methods(http.MethodDelete)
	app.r.HandleFunc("/admin/api/prequeue/{prequeueID}", app.adminUIHandler.RequireMasterAuth(prequeueAdminHandler.ClearPrequeueEntry)).Methods(http.MethodDelete)

	// Connections dashboard (admin-only)
	app.r.HandleFunc("/admin/connections", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.ConnectionsPage)).Methods(http.MethodGet)

	// Performance monitoring (admin-only)
	app.r.HandleFunc("/admin/performance", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.PerformancePage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/logs", app.adminUIHandler.RequireAuth(app.adminUIHandler.LogsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/logs", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetLogs)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/logs/package", app.adminUIHandler.RequireAuth(app.adminUIHandler.SubmitLogsPackage)).Methods(http.MethodPost)
	app.r.HandleFunc("/admin/api/performance", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.GetPerformanceMetrics)).Methods(http.MethodGet)
	app.r.HandleFunc("/admin/api/performance/sse", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.GetPerformanceSSE)).Methods(http.MethodGet)

	fmt.Println("📊 Admin dashboard available at /admin")

	// Register account UI routes (for regular/non-master accounts)
	app.accountUIHandler = handlers.NewAccountUIHandler(app.accountsService, app.sessionsService, app.userService, app.userSettingsService, app.videoHandler.GetHLSManager(), app.cfgManager, app.traktClient)

	// Account login/logout routes (no auth required)
	app.r.HandleFunc("/account/login", app.accountUIHandler.LoginPage).Methods(http.MethodGet)
	app.r.HandleFunc("/account/login", api.RateLimitHandlerFunc(app.adminLoginLimiter, app.accountUIHandler.LoginSubmit)).Methods(http.MethodPost)
	app.r.HandleFunc("/account/logout", app.accountUIHandler.Logout).Methods(http.MethodGet, http.MethodPost)

	log.Printf("[startup] phase=admin-routes duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	// Protected account routes - Pages (use adminUIHandler with unified templates)
	app.r.HandleFunc("/account", app.adminUIHandler.RequireAuth(app.adminUIHandler.StatusPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/status", app.adminUIHandler.RequireAuth(app.adminUIHandler.StatusPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/settings", app.adminUIHandler.RequireAuth(app.adminUIHandler.SettingsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/history", app.adminUIHandler.RequireAuth(app.adminUIHandler.HistoryPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/jellyfin-devices", app.adminUIHandler.RequireAuth(app.adminUIHandler.JellyfinDevicesPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/jellyfin-devices", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetJellyfinDevices)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/jellyfin-devices/{deviceID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.RevokeJellyfinDevice)).Methods(http.MethodDelete)
	app.r.HandleFunc("/account/tools", app.adminUIHandler.RequireAuth(app.adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/tasks", app.adminUIHandler.RequireAuth(app.adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/integrations", app.adminUIHandler.RequireAuth(app.adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/tools/share-links", app.adminUIHandler.RequireAuth(app.adminUIHandler.ShareLinksPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/recordings", app.adminUIHandler.RequireAuth(app.adminUIHandler.RecordingsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/playback", app.adminUIHandler.RequireAuth(app.adminUIHandler.PlaybackPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/library", app.adminUIHandler.RequireAuth(app.adminUIHandler.LibraryPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/accounts", app.adminUIHandler.RequireAuth(app.adminUIHandler.AccountsPage)).Methods(http.MethodGet) // Shows as "Profiles" for non-admin
	app.r.HandleFunc("/account/notifications", app.adminUIHandler.RequireAuth(app.adminUIHandler.NotificationsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/kids-settings", app.adminUIHandler.RequireAuth(app.adminUIHandler.KidsSettingsPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/schedule", app.adminUIHandler.RequireAuth(app.adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/calendar", app.adminUIHandler.RequireAuth(app.adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/schedule", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetCalendarData)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/calendar", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetCalendarData)).Methods(http.MethodGet)

	// Protected account routes - Status APIs
	app.r.HandleFunc("/account/api/status", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetStatus)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/streams", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetStreams)).Methods(http.MethodGet)
}
