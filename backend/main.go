package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"

	"novastream/api"
	"novastream/config"
	"novastream/handlers"
	"novastream/internal/datastore"
	"novastream/internal/integration"
	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinweb"
	"novastream/internal/mediaidentity"
	"novastream/internal/plexbridge"
	"novastream/internal/pool"
	"novastream/internal/stealthproxy"
	"novastream/services/accounts"
	"novastream/services/badstreams"
	"novastream/services/calendar"
	client_settings "novastream/services/client_settings"
	"novastream/services/clients"
	content_preferences "novastream/services/content_preferences"
	"novastream/services/customlists"
	"novastream/services/debrid"
	"novastream/services/demomedia"
	"novastream/services/epg"
	"novastream/services/hiddenitems"
	"novastream/services/history"
	"novastream/services/indexer"
	"novastream/services/invitations"
	"novastream/services/jellyfin"
	"novastream/services/libraryaccess"
	"novastream/services/livelineup"
	"novastream/services/localmedia"
	"novastream/services/mdblist"
	"novastream/services/metadata"
	"novastream/services/notifications"
	"novastream/services/playback"
	"novastream/services/plex"
	"novastream/services/prewarm"
	"novastream/services/qualityprofiles"
	"novastream/services/realtimesessions"
	"novastream/services/recordings"
	"novastream/services/remoteaccess"
	"novastream/services/remotemedia"
	"novastream/services/scheduler"
	"novastream/services/scrob"
	"novastream/services/sessions"
	"novastream/services/simkl"
	"novastream/services/trakt"
	"novastream/services/usenet"
	user_settings "novastream/services/user_settings"
	"novastream/services/users"
	"novastream/services/watchlist"
	"novastream/services/watchrooms"

	"github.com/gorilla/mux"
)

func main() {
	app := &serverApp{}
	if app.loadConfigAndLogging() {
		return
	}

	if app.dbURL != "" {
		var dsOpts []datastore.Option
		if app.settings.Database.MaxOpenConns > 0 {
			dsOpts = append(dsOpts, datastore.WithMaxConns(app.settings.Database.MaxOpenConns))
		}
		if app.settings.Database.MaxIdleConns > 0 {
			dsOpts = append(dsOpts, datastore.WithMinConns(app.settings.Database.MaxIdleConns))
		}
		if app.settings.Database.ConnMaxLifetimeMinutes > 0 {
			dsOpts = append(dsOpts, datastore.WithMaxConnLifetime(time.Duration(app.settings.Database.ConnMaxLifetimeMinutes)*time.Minute))
		}
		var dsErr error
		app.store, dsErr = datastore.New(context.Background(), app.dbURL, dsOpts...)
		if dsErr != nil {
			log.Fatalf("failed to initialize PostgreSQL datastore: %v", dsErr)
		}
		defer app.store.Close()
		mappingCtx, stopMappings := context.WithCancel(context.Background())
		defer stopMappings()
		mappingService := mediaidentity.NewEpisodeMappingService(app.store.EpisodeMappings(), nil)
		mediaidentity.SetEpisodeMappingService(mappingService)
		go mappingService.Run(mappingCtx)

		fmt.Println("🐘 PostgreSQL datastore initialized")
		log.Printf("[startup] phase=datastore-connect-and-schema-migrations duration=%s", time.Since(app.startupPhaseStarted))
		app.startupPhaseStarted = time.Now()

		// Run one-time JSON→PostgreSQL migration for existing users
		if migrateErr := datastore.MigrateFromJSON(context.Background(), app.store, app.settings.Cache.Directory); migrateErr != nil {
			log.Printf("Warning: JSON migration encountered errors: %v", migrateErr)
		}
		log.Printf("[startup] phase=legacy-json-migrations duration=%s", time.Since(app.startupPhaseStarted))
		app.startupPhaseStarted = time.Now()
		if migrateErr := datastore.RunDataMigrations(context.Background(), app.store); migrateErr != nil {
			log.Printf("Warning: datastore data migration encountered errors: %v", migrateErr)
		}
		log.Printf("[startup] phase=data-migration-recheck duration=%s", time.Since(app.startupPhaseStarted))
		app.startupPhaseStarted = time.Now()
	} else {
		fmt.Println("")
		fmt.Println("╔══════════════════════════════════════════════════════════════════════╗")
		fmt.Println("║                  ⚠️  DATABASE CONFIGURATION REQUIRED ⚠️                ║")
		fmt.Println("╠══════════════════════════════════════════════════════════════════════╣")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   No DATABASE_URL found. mediastorm now requires PostgreSQL.         ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   If using Docker Compose, update your docker-compose.yml to         ║")
		fmt.Println("║   include the postgres service and DATABASE_URL environment           ║")
		fmt.Println("║   variable. See the updated example at:                              ║")
		fmt.Println("║     → https://github.com/godver3/mediastorm                          ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   For local development:                                             ║")
		fmt.Println("║     docker run -d --name mediastorm-postgres \\                       ║")
		fmt.Println("║       -e POSTGRES_DB=mediastorm \\                                    ║")
		fmt.Println("║       -e POSTGRES_USER=mediastorm \\                                  ║")
		fmt.Println("║       -e POSTGRES_PASSWORD=mediastorm \\                              ║")
		fmt.Println("║       -p 5432:5432 postgres:16-alpine                                ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   Then set: DATABASE_URL=postgres://mediastorm:mediastorm@            ║")
		fmt.Println("║             localhost:5432/mediastorm?sslmode=disable                 ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   Your existing JSON data will be migrated automatically on          ║")
		fmt.Println("║   first startup with PostgreSQL.                                     ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("╚══════════════════════════════════════════════════════════════════════╝")
		fmt.Println("")
		log.Fatal("DATABASE_URL is required. Set it as an environment variable or in settings.json under database.url")
	}
	app.buildCoreHandlers()

	defer app.nzbSystem.Close()
	app.setupWebDAVAndKeys()

	{
		stealthCtx, stealthCancel := context.WithCancel(context.Background())
		go app.stealthProxyManager.Run(stealthCtx, func() bool {
			current, err := app.cfgManager.Load()
			if err != nil {
				return false
			}
			return current.ManageBuiltInStealthProxy()
		}, 10*time.Second)
		defer stealthCancel()
		defer app.stealthProxyManager.Stop()
	}
	app.initAccounts()

	if app.store != nil {
		app.remoteAccessHost = remoteaccess.NewIrohHostManager("", app.settings.Cache.Directory, app.settings.Server.Port)
		app.remoteAccessService = remoteaccess.NewService(app.store.RemoteAccessInvites(), app.remoteAccessHost, app.store.RemoteAccessPairings())
		app.remoteAccessHandler = handlers.NewRemoteAccessHandler(app.remoteAccessService)
		app.r.Use(handlers.RemoteAccessRevocationMiddleware(app.remoteAccessService))
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := app.remoteAccessHost.Stop(ctx); err != nil {
				log.Printf("failed to stop remote access host: %v", err)
			}
		}()
	}
	app.initUserServices()
	app.wireMetadataAndStartup()

	defer app.notificationService.Close()
	app.initPrequeueAndRecordings()
	app.initLiveSportsScheduler()
	app.registerAdminPages()
	app.registerAdminAPIRoutes()
	app.registerAdminIntegrationRoutes()
	app.registerAccountRoutes()
	app.registerAccountMediaAndShareRoutes()
	app.buildHTTPServer()

	defer signal.Stop(app.shutdownChan)
	app.startBackgroundWorkAndServe()

	defer app.shutdownCancel()
	app.shutdownServices()
}

// serverApp carries what the phases of main share.
type serverApp struct {
	demoMode                  *bool
	portOverride              *int
	startupStarted            time.Time
	startupPhaseStarted       time.Time
	configPath                string
	cfgManager                *config.Manager
	settings                  config.Settings
	err                       error
	store                     *datastore.DataStore
	dbURL                     string
	r                         *mux.Router
	settingsHandler           *handlers.SettingsHandler
	metadataService           *metadata.Service
	metadataHandler           *handlers.MetadataHandler
	debridSearchService       *debrid.SearchService
	indexerService            *indexer.Service
	demoCatalog               *demomedia.Catalog
	indexerHandler            *handlers.IndexerHandler
	debridHealthService       *debrid.HealthService
	debridPlaybackService     *debrid.PlaybackService
	debridHandler             *handlers.DebridHandler
	poolManager               pool.Manager
	usenetService             *usenet.Service
	configAdapter             *config.ConfigAdapter
	nzbSystem                 *integration.NzbSystem
	webdavHandler             http.Handler
	badStreamsService         *badstreams.Service
	badStreamsHandler         *handlers.BadStreamsHandler
	playbackService           *playback.Service
	playbackHandler           *handlers.PlaybackHandler
	prequeueHandler           *handlers.PrequeueHandler
	usenetHandler             *handlers.UsenetHandler
	stealthProxyManager       *stealthproxy.Manager
	accountsService           *accounts.Service
	userService               *users.Service
	usersHandler              *handlers.UsersHandler
	sessionsService           *sessions.Service
	invitationsService        *invitations.Service
	remoteAccessHandler       *handlers.RemoteAccessHandler
	remoteAccessHost          *remoteaccess.IrohHostManager
	remoteAccessService       *remoteaccess.Service
	debugHandler              *handlers.DebugHandler
	logsHandler               *handlers.LogsHandler
	watchlistService          *watchlist.Service
	watchlistHandler          *handlers.WatchlistHandler
	customListsService        *customlists.Service
	customListsHandler        *handlers.CustomListsHandler
	displayListHandler        *handlers.DisplayListHandler
	userSettingsService       *user_settings.Service
	userSettingsHandler       *handlers.UserSettingsHandler
	contentPreferencesService *content_preferences.Service
	contentPreferencesHandler *handlers.ContentPreferencesHandler
	hiddenItemsService        *hiddenitems.Service
	hiddenItemsHandler        *handlers.HiddenItemsHandler
	clientsService            *clients.Service
	clientSettingsService     *client_settings.Service
	clientsHandler            *handlers.ClientsHandler
	qualityPresetService      *qualityprofiles.Service
	historyService            *history.Service
	traktClient               *trakt.Client
	scrobbleTracker           *trakt.ScrobbleStateTracker
	mdblistRTScrobbler        *mdblist.ScrobbleStateTracker
	simklClient               *simkl.Client
	scrobClient               *scrob.Client
	scrobRTScrobbler          *scrob.ScrobbleStateTracker
	simklRTScrobbler          *simkl.ScrobbleStateTracker
	realtimeSessionRegistry   *realtimesessions.Registry
	historyHandler            *handlers.HistoryHandler
	plexClient                *plex.Client
	jellyfinClient            *jellyfin.Client
	localMediaService         *localmedia.Service
	localMediaProvider        *localmedia.Provider
	remoteMediaService        *remotemedia.Service
	libraryAccessService      *libraryaccess.Service
	remoteMediaProvider       *remotemedia.Provider
	startupHandler            *handlers.StartupHandler
	detailsBundleHandler      *handlers.DetailsBundleHandler
	calendarService           *calendar.Service
	notificationService       *notifications.Service
	calendarHandler           *handlers.CalendarHandler
	recordingsService         *recordings.Service
	debridStreamingProvider   *debrid.StreamingProvider
	videoHandler              *handlers.VideoHandler
	cleanupDashboard          *handlers.AdminHandler
	liveHandler               *handlers.LiveHandler
	liveLineupService         *livelineup.Service
	localMediaHandler         *handlers.LocalMediaHandler
	epgService                *epg.Service
	reconcileProfileLiveGuide func()
	epgHandler                *handlers.EPGHandler
	sportsHandler             *handlers.SportsHandler
	imageHandler              *handlers.ImageHandler
	recordingsHandler         *handlers.RecordingsHandler
	shareHandler              *handlers.ShareHandler
	watchPartyHandler         *handlers.WatchPartyHandler
	watchRoomsService         *watchrooms.Service
	latencyAdmin              *handlers.PlaybackLatencyAdmin
	qualityPresetsHandler     *handlers.QualityPresetsHandler
	traktAccountsHandler      *handlers.TraktAccountsHandler
	plexAccountsHandler       *handlers.PlexAccountsHandler
	jellyfinAccountsHandler   *handlers.JellyfinAccountsHandler
	schedulerService          *scheduler.Service
	scheduledTasksHandler     *handlers.ScheduledTasksHandler
	adminLoginLimiter         *api.IPRateLimiter
	jellyfinBridge            *jellyfinbridge.Controller
	plexBridge                *plexbridge.Controller
	adminUIHandler            *handlers.AdminUIHandler
	jellyfinWeb               *jellyfinweb.Updater
	prewarmService            *prewarm.Service
	accountUIHandler          *handlers.AccountUIHandler
	addr                      string
	handler                   http.Handler
	srv                       *http.Server
	shutdownChan              chan os.Signal
	shutdownCtx               context.Context
	shutdownCancel            context.CancelFunc
}
