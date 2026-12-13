package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"novastream/api"
	"novastream/config"
	"novastream/handlers"
	"novastream/internal/accountrecovery"
	"novastream/internal/apiusage"
	"novastream/internal/database"
	"novastream/internal/datastore"
	"novastream/internal/importer"
	"novastream/internal/integration"
	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinweb"
	"novastream/internal/mediaidentity"
	"novastream/internal/netproxy"
	"novastream/internal/nzbfetch"
	"novastream/internal/pool"
	"novastream/internal/providerbreaker"
	"novastream/internal/slogutil"
	"novastream/internal/stealthproxy"
	internalusenet "novastream/internal/usenet"
	"novastream/internal/webdav"
	"novastream/models"
	"novastream/services/accounts"
	"novastream/services/backup"
	"novastream/services/badstreams"
	"novastream/services/calendar"
	client_settings "novastream/services/client_settings"
	"novastream/services/clients"
	content_preferences "novastream/services/content_preferences"
	"novastream/services/credits"
	"novastream/services/customlists"
	"novastream/services/debrid"
	"novastream/services/demomedia"
	"novastream/services/epg"
	"novastream/services/hiddenitems"
	"novastream/services/history"
	"novastream/services/indexer"
	"novastream/services/invitations"
	"novastream/services/jellyfin"
	"novastream/services/landiscovery"
	"novastream/services/letterboxd"
	"novastream/services/libraryaccess"
	"novastream/services/livelineup"
	"novastream/services/localmedia"
	"novastream/services/mdblist"
	"novastream/services/metadata"
	"novastream/services/notifications"
	"novastream/services/numbersstation"
	"novastream/services/playback"
	"novastream/services/plex"
	"novastream/services/prewarm"
	"novastream/services/profileunlock"
	"novastream/services/qualityprofiles"
	"novastream/services/realtimesessions"
	"novastream/services/recordings"
	"novastream/services/remoteaccess"
	"novastream/services/remotemedia"
	"novastream/services/scheduler"
	"novastream/services/scrob"
	"novastream/services/sessions"
	"novastream/services/simkl"
	"novastream/services/sourcehealth"
	"novastream/services/sports"
	"novastream/services/streaming"
	"novastream/services/trakt"
	"novastream/services/usenet"
	"novastream/services/usenetengine"
	user_settings "novastream/services/user_settings"
	"novastream/services/users"
	"novastream/services/watchlist"
	"novastream/services/watchrooms"
	"novastream/utils"

	"github.com/gorilla/mux"
	"golang.org/x/time/rate"
	"gopkg.in/natefinch/lumberjack.v2"
)

func main() {
	log.SetOutput(slogutil.NewRedactingWriter(os.Stderr))
	if len(os.Args) > 1 && os.Args[1] == "recover-account" {
		if err := accountrecovery.Run(os.Args[2:], os.Stdout, os.Getenv); err != nil {
			log.Fatal(err)
		}
		return
	}

	demoMode := flag.Bool("demo", false, "serve curated public domain metadata instead of live feeds")
	portOverride := flag.Int("port", 0, "override server port from config")
	flag.Parse()

	fmt.Println("🚀 mediastorm Backend Starting...")
	startupStarted := time.Now()
	startupPhaseStarted := startupStarted
	if *demoMode {
		fmt.Println("🧪 Demo mode enabled: returning curated public domain trending rows.")
	}

	// Determine config path (env or default)
	configPath := os.Getenv("STRMR_CONFIG")
	if configPath == "" {
		configPath = os.Getenv("NOVASTREAM_CONFIG") // legacy env var
	}
	if configPath == "" {
		configPath = filepath.Join("cache", "settings.json")
	}

	// Init config manager and load settings (creates defaults if missing)
	cfgManager := config.NewManager(configPath)
	settings, err := cfgManager.Load()
	if err != nil {
		log.Fatalf("failed to load settings: %v", err)
	}
	// Settings writes below go through cfgManager.Update on the stored copy, so
	// the env overrides applied here never reach settings.json.
	applyRuntimeOverrides(&settings)
	if config.MigrateGlobalLiveProxyToDefaultSource(&settings) {
		if err := cfgManager.Update(func(s *config.Settings) error {
			config.MigrateGlobalLiveProxyToDefaultSource(s)
			return nil
		}); err != nil {
			log.Printf("warning: failed to persist global Live TV proxy migration: %v", err)
		}
	}
	apiusage.ConfigureStorageAsync(settings.Cache.Directory)

	// Set up file logging with rotation
	if settings.Log.File != "" {
		// Ensure log directory exists
		logDir := filepath.Dir(settings.Log.File)
		if err := os.MkdirAll(logDir, 0755); err != nil {
			log.Printf("Warning: could not create log directory %s: %v", logDir, err)
		} else {
			fileWriter := &lumberjack.Logger{
				Filename:   settings.Log.File,
				MaxSize:    settings.Log.MaxSize,
				MaxBackups: settings.Log.MaxBackups,
				MaxAge:     settings.Log.MaxAge,
				Compress:   settings.Log.Compress,
			}
			// Redirect standard log to both console and file
			multiWriter := io.MultiWriter(os.Stdout, fileWriter)
			log.SetOutput(slogutil.NewRedactingWriter(multiWriter))
			log.SetFlags(log.LstdFlags | log.Lshortfile)
			log.Printf("Logging to file: %s", settings.Log.File)
		}
	}

	// Apply port override if specified
	if *portOverride > 0 {
		settings.Server.Port = *portOverride
	}
	log.Printf("[startup] phase=config-load duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	// Initialize PostgreSQL DataStore if configured
	var store *datastore.DataStore
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = settings.Database.URL
	}
	if dbURL != "" {
		var dsOpts []datastore.Option
		if settings.Database.MaxOpenConns > 0 {
			dsOpts = append(dsOpts, datastore.WithMaxConns(settings.Database.MaxOpenConns))
		}
		if settings.Database.MaxIdleConns > 0 {
			dsOpts = append(dsOpts, datastore.WithMinConns(settings.Database.MaxIdleConns))
		}
		if settings.Database.ConnMaxLifetimeMinutes > 0 {
			dsOpts = append(dsOpts, datastore.WithMaxConnLifetime(time.Duration(settings.Database.ConnMaxLifetimeMinutes)*time.Minute))
		}
		var dsErr error
		store, dsErr = datastore.New(context.Background(), dbURL, dsOpts...)
		if dsErr != nil {
			log.Fatalf("failed to initialize PostgreSQL datastore: %v", dsErr)
		}
		defer store.Close()
		mappingCtx, stopMappings := context.WithCancel(context.Background())
		defer stopMappings()
		mappingService := mediaidentity.NewEpisodeMappingService(store.EpisodeMappings(), nil)
		mediaidentity.SetEpisodeMappingService(mappingService)
		go mappingService.Run(mappingCtx)

		fmt.Println("🐘 PostgreSQL datastore initialized")
		log.Printf("[startup] phase=datastore-connect-and-schema-migrations duration=%s", time.Since(startupPhaseStarted))
		startupPhaseStarted = time.Now()

		// Run one-time JSON→PostgreSQL migration for existing users
		if migrateErr := datastore.MigrateFromJSON(context.Background(), store, settings.Cache.Directory); migrateErr != nil {
			log.Printf("Warning: JSON migration encountered errors: %v", migrateErr)
		}
		log.Printf("[startup] phase=legacy-json-migrations duration=%s", time.Since(startupPhaseStarted))
		startupPhaseStarted = time.Now()
		if migrateErr := datastore.RunDataMigrations(context.Background(), store); migrateErr != nil {
			log.Printf("Warning: datastore data migration encountered errors: %v", migrateErr)
		}
		log.Printf("[startup] phase=data-migration-recheck duration=%s", time.Since(startupPhaseStarted))
		startupPhaseStarted = time.Now()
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
	// NZB download budget: Settings > Streaming > NZB Download Budget, read on
	// every download so it switches without a restart.
	{
		nzbBudgetEnabled := func() bool {
			s, err := cfgManager.Load()
			return err == nil && s.Streaming.NZBDownloadBudget
		}
		repo := store.NZBAcquisition()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := providerbreaker.Shared().Restore(ctx, repo)
		cancel()
		if err != nil {
			if settings.Streaming.NZBDownloadBudget {
				log.Fatalf("initialize NZB download budget: %v", err)
			}
			log.Printf("[nzb-budget] saved indexer pauses not restored: %v", err)
		}
		providerbreaker.Shared().SetPersist(nzbBudgetEnabled)
		nzbfetch.Shared = nzbfetch.NewToggled(repo, nzbBudgetEnabled)
	}
	nzbfetch.Shared.SetDiskCache(filepath.Join(settings.Cache.Directory, "nzbs"))
	// Construct router
	var r *mux.Router = utils.NewRouter()

	// Register API routes
	settingsHandler := handlers.NewSettingsHandlerWithDemoMode(cfgManager, *demoMode)
	mdblistCfg := metadata.MDBListConfig{
		APIKey:         settings.MDBList.APIKey,
		Enabled:        settings.MDBList.Enabled,
		EnabledRatings: settings.MDBList.EnabledRatings,
	}
	metadataService := metadata.NewService(settings.Metadata.TVDBAPIKey, settings.Metadata.TMDBAPIKey, settings.Metadata.EffectivePrimaryLanguage(), settings.Cache.Directory, settings.Cache.MetadataTTLHours, *demoMode, mdblistCfg, metadata.AIConfig{
		Provider: settings.Metadata.AIProvider,
		APIKey:   settings.Metadata.AIAPIKey,
		Model:    settings.Metadata.AIModel,
		BaseURL:  settings.Metadata.AIBaseURL,
	})
	metadataService.SetAllowAdultSearch(settings.Metadata.AllowAdultSearch)
	metadataService.SetYTDLPProxyURL(settings.Playback.YouTubeProxyURL)
	metadataHandler := handlers.NewMetadataHandler(metadataService, cfgManager)
	debridSearchService := debrid.NewSearchService(cfgManager)
	indexerService := indexer.NewService(cfgManager, metadataService, debridSearchService)
	// Demo mode plays only the royalty-free files in <cache>/demo-media.
	var demoCatalog *demomedia.Catalog
	if *demoMode {
		demoDir := filepath.Join(settings.Cache.Directory, "demo-media")
		demoCatalog = demomedia.NewCatalog(demoDir)
		indexerService.SetDemoCatalog(demoCatalog)
		fmt.Printf("🧪 Demo mode sources: %s\n", demoDir)
	}
	indexerHandler := handlers.NewIndexerHandler(indexerService, *demoMode)
	indexerHandler.SetMetadataService(metadataService)      // Enable episode resolver for pack size filtering
	indexerHandler.SetMovieMetadataService(metadataService) // Enable movie anime detection for manual search
	// Note: user settings service wiring happens later after userSettingsService is created
	debridProxyService := debrid.NewProxyService(cfgManager)
	// Create HealthService with ffprobe path for pre-resolved stream validation
	debridHealthService := debrid.NewHealthService(cfgManager)
	debridHealthService.SetFFProbePath(settings.Transmux.FFprobePath)
	debridPlaybackService := debrid.NewPlaybackService(cfgManager, debridHealthService)
	debridHandler := handlers.NewDebridHandler(debridProxyService, debridPlaybackService)

	// Initialize pool manager early so usenet service can use it
	poolManager := pool.NewManager()
	settingsHandler.SetPoolManager(poolManager)                 // Enable hot reload of usenet providers
	settingsHandler.SetMetadataService(metadataService)         // Enable hot reload of API keys
	settingsHandler.SetDebridSearchService(debridSearchService) // Enable hot reload of scrapers
	settingsHandler.SetSearchCacheClearer(indexerService)       // Clear cached search results on ranking/filtering changes

	usenetService := usenet.NewService(cfgManager, poolManager)
	streamRoot := filepath.Join(settings.Cache.Directory, "streams")
	if err := os.MkdirAll(streamRoot, 0o755); err != nil {
		log.Fatalf("failed to create stream cache: %v", err)
	}

	// Initialize config adapter for altmount compatibility
	configAdapter := config.NewConfigAdapter(cfgManager)

	// Initialize NNTP pool if configured
	debugArticleID := strings.TrimSpace(os.Getenv("NOVASTREAM_DEBUG_ARTICLE_ID"))
	debugGroupsEnv := strings.TrimSpace(os.Getenv("NOVASTREAM_DEBUG_ARTICLE_GROUPS"))
	var debugGroups []string
	if debugGroupsEnv != "" {
		for _, g := range strings.Split(debugGroupsEnv, ",") {
			trimmed := strings.TrimSpace(g)
			if trimmed != "" {
				debugGroups = append(debugGroups, trimmed)
			}
		}
	}
	pool.SetLoadMode(poolManager, settings.UsenetPool.LoadMode)
	providers := config.ToNNTPProviders(settings.Usenet)
	if len(providers) > 0 {
		if err := poolManager.SetProviders(providers); err != nil {
			log.Printf("warning: failed to initialize usenet pool: %v", err)
		} else {
			log.Printf("initialized usenet pool with %d provider(s)", len(providers))
			if debugArticleID != "" {
				func() {
					ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
					defer cancel()

					if err := warmUpUsenetArticle(ctx, poolManager, debugArticleID, debugGroups); err != nil {
						slog.Warn("startup NNTP warmup failed",
							"article_id", debugArticleID,
							"groups", debugGroups,
							"error", err,
						)
					}
				}()
			}
		}
	} else {
		if len(usenetengine.EnabledEngines(settings, "")) > 0 {
			log.Printf("no NNTP usenet providers configured; usenet streaming uses the external usenet engine")
		} else {
			log.Printf("warning: no usenet providers or external usenet engine configured; usenet streaming will be disabled")
		}
	}

	// Initialize NZB system with queue and metadata
	nzbSystemConfig := integration.NzbConfig{
		QueueDatabasePath:   settings.Database.Path,
		MetadataRootPath:    streamRoot,
		Password:            "", // Not used
		Salt:                "", // Not used
		MaxProcessorWorkers: 2,
		MaxDownloadWorkers:  settings.Streaming.MaxDownloadWorkers,
	}

	log.Printf("[startup] phase=core-services-and-usenet duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()
	nzbSystem, err := integration.NewNzbSystem(nzbSystemConfig, poolManager, configAdapter.GetConfigGetter())
	if err != nil {
		log.Fatalf("failed to initialize NZB system: %v", err)
	}
	log.Printf("[startup] phase=nzb-system duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()
	defer nzbSystem.Close()

	// Create WebDAV handler if enabled
	var webdavHandler http.Handler
	if settings.WebDAV.Enabled {
		// Generate WebDAV password if not set
		if strings.TrimSpace(settings.WebDAV.Password) == "" {
			webdavPass, err := utils.GenerateAPIKey()
			if err != nil {
				log.Fatalf("failed to generate WebDAV password: %v", err)
			}
			settings.WebDAV.Password = webdavPass
			if err := cfgManager.Update(func(s *config.Settings) error {
				s.WebDAV.Password = webdavPass
				return nil
			}); err != nil {
				log.Printf("warning: failed to save WebDAV password: %v", err)
			}
			fmt.Println("🔐 Generated WebDAV credentials and saved them to protected application settings")
		}

		webdavConfig := &webdav.Config{
			Prefix: settings.WebDAV.Prefix,
			User:   settings.WebDAV.Username,
			Pass:   settings.WebDAV.Password,
		}

		// Get database for user repository
		db := nzbSystem.Database()
		userRepo := database.NewUserRepository(db.Connection())

		handler, err := webdav.NewHandler(webdavConfig, nzbSystem.FileSystem(), nil, userRepo, configAdapter.GetConfigGetter())
		if err != nil {
			log.Fatalf("failed to create WebDAV handler: %v", err)
		}
		webdavHandler = handler.GetHTTPHandler()
		fmt.Printf("📁 WebDAV endpoint enabled at %s\n", settings.WebDAV.Prefix)
	}

	// Generate Homepage API key if not set
	if strings.TrimSpace(settings.Server.HomepageAPIKey) == "" {
		homepageKey, err := utils.GenerateAPIKey()
		if err != nil {
			log.Fatalf("failed to generate Homepage API key: %v", err)
		}
		settings.Server.HomepageAPIKey = homepageKey
		if err := cfgManager.Update(func(s *config.Settings) error {
			s.Server.HomepageAPIKey = homepageKey
			return nil
		}); err != nil {
			log.Printf("warning: failed to save Homepage API key: %v", err)
		}
		fmt.Println("🔐 Generated Homepage API key and saved it to protected application settings")
	}

	badStreamsService := badstreams.New(filepath.Join(settings.Cache.Directory, "bad_streams.json"))
	badStreamsHandler := handlers.NewBadStreamsHandler(badStreamsService)
	indexerHandler.SetBadStreamsService(badStreamsService)
	handlers.SetStreamReleaseBadStreams(badStreamsService)

	playbackService := playback.NewService(cfgManager, nzbSystem, nzbSystem.MetadataReader())
	if demoCatalog != nil {
		playbackService.SetDemoCatalog(demoCatalog)
	}
	// Wire the preflight availability probe: usenet candidates are
	// segment-sampled concurrently with the full resolve, so dead releases are
	// cancelled and rejected cheaply (fail-open — only a definitive
	// missing-segments verdict rejects).
	playbackService.SetUsenetHealthChecker(usenetService)
	playbackHandler := handlers.NewPlaybackHandler(playbackService)
	playbackHandler.SetBadStreamsService(badStreamsService)
	// Prequeue handler will be created later after historyService is available
	var prequeueHandler *handlers.PrequeueHandler
	usenetHandler := handlers.NewUsenetHandler(usenetService)
	sourceHealthService := sourcehealth.New(debridPlaybackService, sourcehealth.DefaultConfig())
	indexerHandler.SetSourceHealthService(sourceHealthService)
	usenetHandler.SetHealthRecorder(sourceHealthService)
	usenetHandler.SetIndexerUserAgentLookup(func(indexer string) string {
		current, err := cfgManager.Load()
		if err != nil {
			return ""
		}
		return current.IndexerUserAgent(indexer)
	})
	usenetHandler.SetIndexerStealthProxyLookup(cfgManager.StealthProxyForIndexer)

	// Supervise the built-in stealth proxy: mediastorm runs the bundled proxy
	// process only while the feature is enabled (an indexer opted in and the
	// endpoint is loopback), and stops it otherwise — so nothing runs when the
	// feature is off. A no-op when the proxy binary is absent (plain image / dev).
	stealthProxyManager := stealthproxy.NewManager()
	stealthProxyManager.SetUAProvider(func() (string, string) {
		current, err := cfgManager.Load()
		if err != nil {
			// Fall back to the sensible built-in identities rather than leaving the
			// proxy's own fabricated defaults in place.
			return config.DefaultProwlarrUserAgent, config.DefaultRadarrUserAgent
		}
		return current.UsenetStealth.EffectiveProwlarrUserAgent(), current.UsenetStealth.EffectiveRadarrUserAgent()
	})
	stealthProxyManager.SetListenProvider(func() string {
		current, err := cfgManager.Load()
		if err != nil {
			return ""
		}
		return current.EffectiveStealthProxyURL()
	})
	stealthProxyManager.SetAllowedHostsProvider(func() []string {
		current, err := cfgManager.Load()
		if err != nil {
			return nil
		}
		return current.StealthAllowedHosts()
	})
	{
		stealthCtx, stealthCancel := context.WithCancel(context.Background())
		go stealthProxyManager.Run(stealthCtx, func() bool {
			current, err := cfgManager.Load()
			if err != nil {
				return false
			}
			return current.ManageBuiltInStealthProxy()
		}, 10*time.Second)
		defer stealthCancel()
		defer stealthProxyManager.Stop()
	}

	// Initialize accounts before users — users table has a foreign key on accounts,
	// so the master account must exist before the default user can be created.
	var accountsService *accounts.Service
	if store != nil {
		accountsService, err = accounts.NewServiceWithStore(store)
	} else {
		accountsService, err = accounts.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise accounts: %v", err)
	}
	if initialPassword := accountsService.InitialMasterPassword(); initialPassword != "" {
		credentialPath := filepath.Join(settings.Cache.Directory, "initial_admin_password")
		if err := os.WriteFile(credentialPath, []byte(initialPassword+"\n"), 0o600); err != nil {
			log.Fatalf("failed to write initial admin credential: %v", err)
		}
		accountsService.SetBootstrapCredentialPath(credentialPath)
		fmt.Printf("🔐 Initial admin password written to %s (removed after password change)\n", credentialPath)
	}

	var userService *users.Service
	if store != nil {
		userService, err = users.NewServiceWithStore(store, settings.Cache.Directory)
	} else {
		userService, err = users.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise users: %v", err)
	}
	usersHandler := handlers.NewUsersHandler(userService, accountsService)
	var sessionsService *sessions.Service
	if store != nil {
		sessionsService, err = sessions.NewServiceWithStore(store, 0)
	} else {
		sessionsService, err = sessions.NewService(settings.Cache.Directory, 0)
	}
	if err != nil {
		log.Fatalf("failed to initialise sessions: %v", err)
	}
	var invitationsService *invitations.Service
	if store != nil {
		invitationsService, err = invitations.NewServiceWithStore(store)
	} else {
		invitationsService, err = invitations.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise invitations: %v", err)
	}
	var remoteAccessHandler *handlers.RemoteAccessHandler
	var remoteAccessHost *remoteaccess.IrohHostManager
	var remoteAccessService *remoteaccess.Service
	if store != nil {
		remoteAccessHost = remoteaccess.NewIrohHostManager("", settings.Cache.Directory, settings.Server.Port)
		remoteAccessService = remoteaccess.NewService(store.RemoteAccessInvites(), remoteAccessHost, store.RemoteAccessPairings())
		remoteAccessHandler = handlers.NewRemoteAccessHandler(remoteAccessService)
		r.Use(handlers.RemoteAccessRevocationMiddleware(remoteAccessService))
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := remoteAccessHost.Stop(ctx); err != nil {
				log.Printf("failed to stop remote access host: %v", err)
			}
		}()
	}

	// Background cleanup of expired temporary accounts
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			expired := accountsService.ListExpired()
			for _, acc := range expired {
				sessionsService.RevokeAllForAccount(acc.ID)
				if err := accountsService.Delete(acc.ID); err != nil {
					log.Printf("failed to delete expired account %s: %v", acc.ID, err)
				}
			}
			if len(expired) > 0 {
				log.Printf("cleaned up %d expired account(s)", len(expired))
			}
		}
	}()

	debugHandler := handlers.NewDebugHandler(log.New(os.Stdout, "[debug] ", log.LstdFlags))
	logsHandler := handlers.NewLogsHandler(log.New(os.Stdout, "[logs] ", log.LstdFlags), settings.Log.File)
	logsHandler.SetDataStore(store)

	var watchlistService *watchlist.Service
	if store != nil {
		watchlistService, err = watchlist.NewServiceWithStore(store)
	} else {
		watchlistService, err = watchlist.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise watchlist: %v", err)
	}
	watchlistHandler := handlers.NewWatchlistHandler(watchlistService, userService, *demoMode)
	var customListsService *customlists.Service
	if store != nil {
		customListsService, err = customlists.NewServiceWithStore(store)
	} else {
		customListsService, err = customlists.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise custom lists: %v", err)
	}
	customListsHandler := handlers.NewCustomListsHandler(customListsService, userService)
	displayListHandler := handlers.NewDisplayListHandler(watchlistService, customListsService, userService)

	var userSettingsService *user_settings.Service
	if store != nil {
		userSettingsService, err = user_settings.NewServiceWithStore(store)
	} else {
		userSettingsService, err = user_settings.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise user settings: %v", err)
	}
	var kidsProfileIDs []string
	for _, user := range userService.ListAll() {
		if user.IsKidsProfile {
			kidsProfileIDs = append(kidsProfileIDs, user.ID)
		}
	}
	if len(kidsProfileIDs) > 0 {
		if changed, err := userSettingsService.ApplyKidsProfileDefaults(kidsProfileIDs...); err != nil {
			log.Printf("failed to apply kids profile defaults: %v", err)
		} else if changed > 0 {
			log.Printf("enabled M.O.M. Mode by default for %d kids profile(s)", changed)
		}
	}
	userSettingsHandler := handlers.NewUserSettingsHandler(userSettingsService, userService, cfgManager)

	// Initialize content preferences service for per-content language preferences
	var contentPreferencesService *content_preferences.Service
	if store != nil {
		contentPreferencesService, err = content_preferences.NewServiceWithStore(store)
	} else {
		contentPreferencesService, err = content_preferences.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise content preferences: %v", err)
	}
	contentPreferencesHandler := handlers.NewContentPreferencesHandler(contentPreferencesService, userService)
	log.Printf("[startup] phase=services-before-profiles duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	var hiddenItemsService *hiddenitems.Service
	if store != nil {
		hiddenItemsService, err = hiddenitems.NewServiceWithStore(store)
	} else {
		hiddenItemsService, err = hiddenitems.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise hidden items: %v", err)
	}
	hiddenItemsHandler := handlers.NewHiddenItemsHandler(hiddenItemsService, userService)

	// Initialize clients service for device tracking
	var clientsService *clients.Service
	if store != nil {
		clientsService, err = clients.NewServiceWithStore(store)
	} else {
		clientsService, err = clients.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise clients: %v", err)
	}
	logsHandler.SetClientsService(clientsService)
	var clientSettingsService *client_settings.Service
	if store != nil {
		clientSettingsService, err = client_settings.NewServiceWithStore(store)
	} else {
		clientSettingsService, err = client_settings.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise client settings: %v", err)
	}
	clearLegacyAppearanceOverridesOnce(settings.Cache.Directory, userSettingsService, clientSettingsService)
	clientsHandler := handlers.NewClientsHandler(clientsService, clientSettingsService, userService)
	clientsHandler.SetConfigManager(cfgManager)
	log.Printf("[startup] phase=profile-client-services duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	// Wire up user settings to services for per-user settings
	debridSearchService.SetUserSettingsProvider(userSettingsService)
	debridSearchService.SetIMDBResolver(metadataService) // Fallback IMDB ID resolution via TVDB
	indexerService.SetUserSettingsProvider(userSettingsService)
	metadataHandler.SetUserSettingsProvider(userSettingsService)

	// Wire up client settings to services for per-client settings cascade
	debridSearchService.SetClientSettingsProvider(clientSettingsService)
	indexerService.SetClientSettingsProvider(clientSettingsService)
	metadataHandler.SetClientSettingsProvider(clientSettingsService)

	// Quality presets: Sonarr/Radarr quality profiles and custom formats
	// (TRaSH-Guides, Sonarr/Radarr instances or hand-made) used for ranking.
	var qualityPresetStore qualityprofiles.Store
	if store != nil {
		qualityPresetStore = store.QualityPresets()
	}
	qualityPresetHTTP, err := netproxy.NewHTTPClient(90*time.Second, "")
	if err != nil {
		log.Printf("[quality-presets] http client: %v; using the default client", err)
		qualityPresetHTTP = &http.Client{Timeout: 90 * time.Second}
	}
	qualityPresetService := qualityprofiles.NewService(qualityPresetStore, qualityprofiles.NewFetcher(qualityPresetStore, qualityPresetHTTP), func() []qualityprofiles.Source {
		current, err := cfgManager.Load()
		if err != nil {
			return qualityprofiles.DefaultSources()
		}
		return handlers.SourcesFromConfig(current.QualityPresets.Sources)
	})
	indexerService.SetQualityPresetProvider(qualityPresetService)

	var historyService *history.Service
	if store != nil {
		historyService, err = history.NewServiceWithStore(store)
	} else {
		historyService, err = history.NewService(settings.Cache.Directory)
	}
	if err != nil {
		log.Fatalf("failed to initialise watch history: %v", err)
	}
	log.Printf("[startup] phase=history-service duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()
	// Wire up metadata service for continue watching generation
	historyService.SetMetadataService(metadataService)

	// Wire up Trakt scrobbler for syncing watch history
	traktClient := trakt.NewClient("", "") // Credentials are per-account now
	traktScrobbler := trakt.NewScrobbler(traktClient, cfgManager)
	traktScrobbler.SetUserService(userService) // For per-profile Trakt account lookup

	// Wire up real-time Trakt scrobble tracker for live playback events
	scrobbleTracker := trakt.NewScrobbleStateTracker(traktClient, traktScrobbler, 15*time.Minute)
	go scrobbleTracker.StartCleanup(context.Background())

	// Wire up MDBList scrobbler
	mdblistScrobbleClient := mdblist.NewScrobbleClient(settings.MDBList.APIKey)
	mdblistScrobbler := mdblist.NewScrobbler(mdblistScrobbleClient, cfgManager)
	mdblistScrobbler.SetUserService(userService)
	mdblistRTScrobbler := mdblist.NewScrobbleStateTracker(mdblistScrobbleClient, mdblistScrobbler, 15*time.Minute)
	go mdblistRTScrobbler.StartCleanup(context.Background())

	// Wire up Simkl scrobbler
	simklClient := simkl.NewClient()
	scrobClient := scrob.NewClient()
	simklScrobbler := simkl.NewScrobbler(simklClient, cfgManager)
	simklScrobbler.SetUserService(userService)
	scrobScrobbler := scrob.NewScrobbler(scrobClient, cfgManager)
	scrobScrobbler.SetUserService(userService)
	scrobRTScrobbler := scrob.NewScrobbleStateTracker(scrobClient, scrobScrobbler, 15*time.Second)
	go scrobRTScrobbler.StartCleanup(context.Background())
	simklRTScrobbler := simkl.NewScrobbleStateTracker(simklClient, simklScrobbler, 15*time.Minute)
	go simklRTScrobbler.StartCleanup(context.Background())

	var realtimeSessionStore realtimesessions.Store = realtimesessions.NewMemoryStore()
	if store != nil {
		realtimeSessionStore = store.RealtimeScrobbleSessions()
	}
	realtimeSessionRegistry := realtimesessions.New(realtimeSessionStore, realtimesessions.DefaultCleanupInterval)
	scrobbleTracker.SetSessionRegistry(realtimeSessionRegistry)
	mdblistRTScrobbler.SetSessionRegistry(realtimeSessionRegistry)
	simklRTScrobbler.SetSessionRegistry(realtimeSessionRegistry)
	scrobRTScrobbler.SetSessionRegistry(realtimeSessionRegistry)
	realtimeSessionRegistry.RegisterCleaner("trakt", scrobbleTracker)
	realtimeSessionRegistry.RegisterCleaner("mdblist", mdblistRTScrobbler)
	realtimeSessionRegistry.RegisterCleaner("simkl", simklRTScrobbler)
	realtimeSessionRegistry.RegisterCleaner("scrob", scrobRTScrobbler)

	// Wire up multi-scrobblers that fan out to all enabled providers
	multiScrobbler := history.NewMultiScrobbler(traktScrobbler, mdblistScrobbler, simklScrobbler, scrobScrobbler)
	historyService.SetTraktScrobbler(multiScrobbler)

	// Wire up history service to metadata handler for hideWatched filtering
	metadataHandler.SetHistoryService(historyService)
	// Wire up history service to watchlist handler for watch state enrichment
	watchlistHandler.SetHistoryService(historyService)
	customListsHandler.SetHistoryService(historyService)
	displayListHandler.SetHistoryService(historyService)
	// Wire up metadata service for MDBList rating enrichment
	watchlistHandler.SetMetadataService(metadataService)
	watchlistHandler.SetMetadataLanguageProviders(cfgManager, userSettingsService)
	customListsHandler.SetMetadataService(metadataService)
	customListsHandler.SetMetadataLanguageProviders(cfgManager, userSettingsService)
	displayListHandler.SetMetadataService(metadataService)
	displayListHandler.SetMetadataHandler(metadataHandler)
	displayListHandler.SetHiddenItemsService(hiddenItemsService)
	// Wire up users service to metadata handler for kids profile filtering
	metadataHandler.SetUsersService(userService)
	metadataHandler.SetAccountsService(accountsService)
	// Wire up watchlist service to metadata handler for AI recommendations
	metadataHandler.SetWatchlistService(watchlistService)
	metadataHandler.SetTraktClient(traktClient)
	metadataHandler.SetSimklClient(simklClient)
	mdblistListsClient := mdblist.NewListsClient(settings.MDBList.APIKey)
	metadataHandler.SetMDBListListsClient(mdblistListsClient)
	settingsHandler.SetMDBListListsClient(mdblistListsClient)
	metadataHandler.SetLetterboxdClient(letterboxd.NewClient())

	// Enrich missing artwork for existing watchlist items (one-time, background).
	// Warms the metadata cache for externally-synced items (Trakt/MDBList/Plex)
	// that arrive with only IDs, so their thumbnails populate without a manual
	// remove-and-re-add.
	go func() {
		var userIDs []string
		for _, u := range userService.ListAll() {
			userIDs = append(userIDs, u.ID)
		}
		watchlistHandler.EnrichMissingArtwork(userIDs)
	}()

	historyHandler := handlers.NewHistoryHandler(historyService, userService, *demoMode)
	displayListHandler.SetHistoryHandler(historyHandler)
	plexClient := plex.NewClient(plex.GenerateClientID())
	jellyfinClient := jellyfin.NewClient()
	localMediaService, err := localmedia.NewService(store, metadataService, settings.Transmux.FFprobePath)
	if err != nil {
		log.Fatalf("failed to initialise local media service: %v", err)
	}
	localMediaProvider := localmedia.NewProvider(localMediaService)
	remoteMediaService, err := remotemedia.NewService(store, cfgManager, plexClient, jellyfinClient)
	if err != nil {
		log.Fatalf("failed to initialise remote media service: %v", err)
	}
	libraryAccessService := libraryaccess.New(store.LibraryAccess(), store.LocalMedia(), store.RemoteMedia())
	remotePlaybackReporter := remotemedia.NewPlaybackReporter(remoteMediaService)
	remotePlaybackReporter.SetUserService(userService)
	log.Printf("[startup] phase=media-and-scrobble-services duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()
	multiRTScrobbler := history.NewMultiRealTimeScrobbler(
		scrobbleTracker,
		mdblistRTScrobbler,
		simklRTScrobbler,
		scrobRTScrobbler,
	)
	historyService.SetTraktRealTimeScrobbler(multiRTScrobbler)
	historyService.SetRealtimePlaybackObserver(remotePlaybackReporter)
	toScrobbleStartDelay := func(seconds int) time.Duration {
		if seconds < 0 {
			seconds = 0
		} else if seconds > 3600 {
			seconds = 3600
		}
		return time.Duration(seconds) * time.Second
	}
	historyService.SetScrobbleStartDelayResolver(func(userID, clientID string) time.Duration {
		if clientID != "" {
			if deviceSettings, err := clientSettingsService.Get(clientID, userID); err == nil &&
				deviceSettings != nil && deviceSettings.ScrobbleStartDelaySeconds != nil {
				return toScrobbleStartDelay(*deviceSettings.ScrobbleStartDelaySeconds)
			}
		}
		if profileSettings, err := userSettingsService.Get(userID); err == nil &&
			profileSettings != nil && profileSettings.Playback.ScrobbleStartDelaySeconds != nil {
			return toScrobbleStartDelay(*profileSettings.Playback.ScrobbleStartDelaySeconds)
		}
		globalSettings, err := cfgManager.Load()
		if err != nil {
			return 0
		}
		return toScrobbleStartDelay(globalSettings.Playback.ScrobbleStartDelaySeconds)
	})
	watchlistAutoRemover := watchlist.NewAutoRemover(watchlistService, func(userID string) (string, string) {
		var movies, shows string
		if globalSettings, err := cfgManager.Load(); err == nil {
			movies, shows = globalSettings.Playback.WatchlistAutoRemoveMovies, globalSettings.Playback.WatchlistAutoRemoveShows
		}
		if profileSettings, err := userSettingsService.Get(userID); err == nil && profileSettings != nil {
			if v := profileSettings.Playback.WatchlistAutoRemoveMovies; v != "" {
				movies = v
			}
			if v := profileSettings.Playback.WatchlistAutoRemoveShows; v != "" {
				shows = v
			}
		}
		return movies, shows
	}, historyService.IsSeriesFullyWatched)
	historyService.SetWatchEventObserver(watchlistAutoRemover.HandleWatchEvent)
	remoteMediaProvider := remotemedia.NewProvider(remoteMediaService)

	// Startup handler bundles multiple API calls for low-power devices
	startupHandler := handlers.NewStartupHandler(
		userSettingsService, watchlistService, historyService,
		metadataService, cfgManager, userService,
	)
	startupHandler.SetUsersProvider(userService)
	startupHandler.SetLocalMedia(localMediaService)
	startupHandler.SetHiddenItemsService(hiddenItemsService)
	startupHandler.SetCustomListsService(customListsService)
	startupHandler.SetDisplayListHandler(displayListHandler)
	startupHandler.SetClientSettingsProvider(clientSettingsService)

	// Details bundle handler bundles details-page API calls for low-power devices
	detailsBundleHandler := handlers.NewDetailsBundleHandler(
		metadataService, historyService, contentPreferencesService, userService,
	)
	detailsBundleHandler.SetConfigManager(cfgManager)
	detailsBundleHandler.SetUserSettingsProvider(userSettingsService)
	detailsBundleHandler.SetWatchlistService(watchlistService)
	detailsBundleHandler.SetKidsGate(metadataHandler)

	// Calendar service provides upcoming content from watchlist, history, and MDBList
	calendarService := calendar.New(metadataService, watchlistService, historyService, userSettingsService, userService)
	if store != nil {
		// Serve the last persisted calendars immediately after a restart; the
		// background refresh then only rebuilds profiles whose entry is old.
		calendarService.SetStore(store.UserCalendars())
		calendarLoadCtx, cancelCalendarLoad := context.WithTimeout(context.Background(), 20*time.Second)
		calendarService.LoadPersisted(calendarLoadCtx)
		cancelCalendarLoad()
	}
	notificationService := notifications.New(store.Notifications(), notifications.WithProfiles(userService), notifications.WithClients(clientsService),
		notifications.WithMasterCheck(func(profileID string) bool {
			profile, ok := userService.Get(profileID)
			if !ok {
				return false
			}
			account, ok := accountsService.Get(profile.AccountID)
			return ok && account.IsMaster
		}))
	defer notificationService.Close()
	calendarService.SetReleaseObserver(notificationService)
	historyService.SetWatchStateChangedHook(calendarService.Invalidate)
	calendarHandler := handlers.NewCalendarHandler(calendarService, userService, *demoMode)
	startupHandler.SetCalendar(calendarService)

	// Create prequeue handler now that history service is available
	// Video prober and HLS creator are optional - we'll set them after videoHandler is created
	prequeueHandler = handlers.NewPrequeueHandler(indexerService, playbackService, historyService, nil, nil, *demoMode)
	prequeueHandler.SetBadStreamsService(badStreamsService)
	prequeueHandler.SetUsersService(userService)
	prequeueHandler.SetKidsTitleGate(metadataHandler.KidsAllowsTitle)
	playbackHandler.SetUsersService(userService)
	playbackHandler.SetReleasePickRecorder(prequeueHandler)
	if store != nil {
		prequeueHandler.SetReleaseContinuityStore(store)
		prequeueHandler.GetStore().SetDataStore(store)
	}
	prequeueHandler.GetStore().SetStoragePath(settings.Cache.Directory)
	displayListHandler.SetPrequeueStore(prequeueHandler.GetStore())
	historyHandler.SetPrequeueStore(prequeueHandler.GetStore())
	startupHandler.SetPrequeueStore(prequeueHandler.GetStore())
	// A preset that changed (edited, or synced from upstream) ranks releases
	// differently: drop resolved prequeues as well as cached searches.
	qualityPresetService.SetOnChange(func(string) {
		indexerService.ClearSearchCache()
		prequeueHandler.GetStore().DeleteAll()
	})
	log.Printf("[startup] phase=prequeue-handler-wiring duration=%s", time.Since(startupPhaseStarted))

	if settings.Transmux.FFmpegPath == "" {
		settings.Transmux.FFmpegPath = "ffmpeg"
	}

	// Best-effort save so the config persists the defaults (and a -port
	// override). Applied to the stored settings under the save lock: Trakt or
	// Simkl token refreshes may already be writing in the background.
	startupPhaseStarted = time.Now()
	_ = cfgManager.Update(func(s *config.Settings) error {
		if s.Transmux.FFmpegPath == "" {
			s.Transmux.FFmpegPath = "ffmpeg"
		}
		if *portOverride > 0 {
			s.Server.Port = *portOverride
		}
		return nil
	})
	log.Printf("[startup] phase=config-default-save duration=%s", time.Since(startupPhaseStarted))

	// Recordings service is created early so its streaming provider can join the
	// composite provider, letting recordings play through the shared HLS pipeline.
	var recordingsService *recordings.Service
	if store != nil {
		recordingsService = recordings.NewService(store.Recordings(), settings.Transmux.FFmpegPath, filepath.Join(settings.Cache.Directory, "recordings"))
		recordingsService.SetRuleRepository(store.RecordingRules())
		var lastComskip atomic.Pointer[recordings.ComskipConfig] // kept when the settings cannot be read
		recordingsService.SetComskip(func() recordings.ComskipConfig {
			current, err := cfgManager.Load()
			if err != nil {
				// A passing read error must not stop a long analysis.
				if last := lastComskip.Load(); last != nil {
					return *last
				}
				return recordings.ComskipConfig{}
			}
			c := current.Live.Comskip
			cfg := recordings.ComskipConfig{Enabled: c.Enabled, Path: c.Path, IniPath: c.IniPath}
			lastComskip.Store(&cfg)
			return cfg
		})
	}
	var recordingsStreamProvider streaming.Provider
	if recordingsService != nil {
		recordingsStreamProvider = recordings.NewStreamProvider(recordingsService)
	}

	// Create composite streaming provider that handles both usenet and debrid
	debridStreamingProvider := debrid.NewStreamingProvider(cfgManager)
	streamProviders := []streaming.Provider{localMediaProvider, remoteMediaProvider, recordingsStreamProvider, debridStreamingProvider, nzbSystem}
	if demoCatalog != nil {
		streamProviders = []streaming.Provider{demoCatalog}
	}
	compositeProvider := debrid.NewCompositeProvider(streamProviders...)
	prequeueHandler.GetStore().SetStreamPathValidator(func(ctx context.Context, streamPath string) error {
		cleanPath := strings.TrimSpace(streamPath)
		if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
			// Pre-resolved external URLs (e.g. AIOStreams/Comet proxy links) expire
			// when the upstream addon refreshes. Probe the URL so an expired link is
			// detected and the ready entry is dropped, forcing a fresh re-search
			// instead of serving a dead "404 - Link expired" link.
			return prequeueHandler.ValidateExternalURL(ctx, cleanPath)
		}
		if strings.HasPrefix(cleanPath, "/webdav/") {
			cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
		} else if strings.HasPrefix(cleanPath, "webdav/") {
			cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
		}
		if cleanPath == "" {
			return fmt.Errorf("empty stream path")
		}
		resp, err := compositeProvider.Stream(ctx, streaming.Request{
			Path:        cleanPath,
			RangeHeader: "bytes=0-0",
			Method:      http.MethodGet,
		})
		if resp != nil {
			_ = resp.Close()
		}
		return err
	})

	// Create video handler with composite provider
	startupPhaseStarted = time.Now()
	videoHandler := handlers.NewVideoHandlerWithProvider(
		settings.Transmux.Enabled,
		settings.Transmux.FFmpegPath,
		settings.Transmux.FFprobePath,
		settings.Transmux.HLSTempDirectory,
		compositeProvider,
	)
	log.Printf("[startup] phase=video-handler duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()
	videoHandler.SetThumbnailCacheDir(settings.Cache.Directory)
	playbackHandler.SetThumbnailPrewarmer(videoHandler)
	videoHandler.SetPrequeueStore(prequeueHandler.GetStore())
	// FFmpeg reads Usenet files through the WebDAV server, where missing
	// articles otherwise only show up as a cut-off response.
	webdav.SetContentFailureHook(videoHandler.ReportContentFailure)
	localBaseURL := fmt.Sprintf("http://127.0.0.1:%d", settings.Server.Port)
	videoHandler.SetLocalBaseURL(localBaseURL)
	debridHealthService.SetFullProber(videoHandler)
	playbackService.SetDebridFullProber(videoHandler)
	// Cast capability cache (passive probe + playback observation). HTTP list/describe
	// endpoints can be mounted later; the store is required for cast session decisions.
	castCapsHandler := handlers.NewCastCapabilitiesHandler(settings.Cache.Directory)
	videoHandler.SetCastCapabilities(castCapsHandler.Store())
	videoHandler.GetHLSManager().AddPlaybackActivityObserver(notificationService)
	handlers.GetStreamTracker().AddPlaybackActivityObserver(notificationService)
	// Drop transports whose player went away, so they stop holding stream slots.
	handlers.GetStreamTracker().StartIdleStreamReaper(context.Background())
	historyHandler.SetActivePlaybackTrackers(handlers.GetStreamTracker())
	cleanupDashboard := handlers.NewAdminHandler(videoHandler.GetHLSManager())
	cleanupDashboard.SetProgressService(historyService)
	cleanupDashboard.SetUserService(userService)
	realtimeSessionRegistry.SetActivePlaybackProvider(cleanupDashboard)
	realtimeRecoveryCtx, realtimeRecoveryCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	realtimeSessionRegistry.Recover(realtimeRecoveryCtx)
	realtimeRecoveryCancel()
	go realtimeSessionRegistry.Start(context.Background())

	if videoHandler != nil && settings.WebDAV.Enabled {
		videoHandler.ConfigureLocalWebDAVAccess(localBaseURL, settings.WebDAV.Prefix, settings.WebDAV.Username, settings.WebDAV.Password)
	}

	// Enable usenet track probing when WebDAV and ffprobe are both configured.
	if settings.WebDAV.Enabled && strings.TrimSpace(settings.Transmux.FFprobePath) != "" {
		usenetHandler.ConfigureTrackProbing(
			nzbSystem.ImporterService(),
			nzbSystem.MetadataReader(),
			playbackService,
			settings.Transmux.FFprobePath,
			localBaseURL,
			settings.WebDAV.Prefix,
			settings.WebDAV.Username,
			settings.WebDAV.Password,
		)
	}

	// Wire up prequeue handler with video prober, HLS creator, metadata prober, user settings, and config
	// This allows prequeue to detect Dolby Vision/HDR10, create HLS sessions, and select tracks with proper defaults
	if videoHandler != nil {
		prequeueHandler.SetVideoProber(videoHandler)
		prequeueHandler.SetHLSCreator(videoHandler)
		prequeueHandler.SetMetadataProber(videoHandler)
		prequeueHandler.SetFullProber(videoHandler) // Combined prober for single ffprobe call
		prequeueHandler.SetUserSettingsService(userSettingsService)
		prequeueHandler.SetContentPreferencesService(contentPreferencesService)
		indexerService.SetTitlePresetProvider(qualityPresetService) // preset memory per title and device
		prequeueHandler.SetTitlePresetMemory(qualityPresetService)
		prequeueHandler.SetClientSettingsService(clientSettingsService)
		prequeueHandler.SetConfigManager(cfgManager)
		prequeueHandler.SetMetadataService(metadataService)      // For episode counting in pack size filtering
		prequeueHandler.SetMovieMetadataService(metadataService) // For movie anime detection
		// Manual source resolve shares prequeue's track selection (includeTrackSelection).
		playbackHandler.SetVideoProber(videoHandler)
		playbackHandler.SetTrackPreferenceResolver(prequeueHandler.TrackPreferenceResolver())

		// Wire up subtitle pre-extraction for direct streaming (SDR content)
		if subtitleMgr := videoHandler.GetSubtitleExtractManager(); subtitleMgr != nil {
			prequeueHandler.SetSubtitleExtractor(subtitleMgr)
			playbackHandler.SetSubtitleExtractor(subtitleMgr)
			playbackHandler.SetVideoProber(videoHandler) // For probing subtitle streams
			log.Printf("[main] Subtitle pre-extraction configured for prequeue and playback handlers")
		}
		log.Printf("[main] Prequeue handler configured with video prober, HLS creator, full prober, user settings, client settings, config, and metadata")

		// Configure credits detection
		creditsDetector := credits.NewDetector()
		videoHandler.SetCreditsDetector(creditsDetector)
		log.Printf("[main] Credits detector configured")

		// Configure video handler with user settings for HDR/DV policy checks
		videoHandler.SetUserSettingsService(userSettingsService)
		videoHandler.SetClientSettingsService(clientSettingsService)
		videoHandler.SetConfigManager(cfgManager)
		videoHandler.SetUsersService(userService)
		videoHandler.SetAccountsService(accountsService)
		videoHandler.SetLibraryAccessService(libraryAccessService)
	}

	liveHandler := handlers.NewLiveHandler(nil, settings.Transmux.Enabled, settings.Transmux.FFmpegPath, settings.Live.PlaylistCacheTTLHours, settings.Live.ProbeSizeMB, settings.Live.AnalyzeDurationSec, settings.Live.LowLatency, cfgManager, userSettingsService)
	liveHandler.SetUsersService(userService)
	liveHandler.SetHLSManager(videoHandler.GetHLSManager())
	videoHandler.RegisterHLSStreamSlots()
	// Live TV lineups: shown categories and channels, their names and order,
	// per server, household and profile.
	var liveLineupStore livelineup.Store
	if store != nil {
		liveLineupStore = store.LiveLineups()
	}
	liveLineupService := livelineup.NewService(liveLineupStore)
	liveHandler.SetLineups(liveLineupService)
	localMediaHandler := handlers.NewLocalMediaHandler(localMediaService, userService, settings.Transmux.Enabled)
	localMediaHandler.SetMetadataLanguageProviders(metadataService, cfgManager, userSettingsService)
	localMediaHandler.SetRemoteMediaService(remoteMediaService)
	localMediaHandler.SetLibraryAccessService(libraryAccessService)
	// Catalog titles a local library has play from there ("Library copy").
	prequeueHandler.SetLibraryCopies(localMediaHandler.FindLibraryCopy)
	userSettingsHandler.LocalMedia = localMediaService
	userSettingsHandler.SetPrequeueStore(prequeueHandler.GetStore())
	userSettingsHandler.SetSearchCacheClearer(indexerService)

	// Create EPG service and handler for Electronic Program Guide
	epgService := epg.NewService(settings.Cache.Directory, cfgManager)
	epgService.SetProfileHDHomeRunSources(func(current config.Settings) []config.LivePlaylistSource {
		var result []config.LivePlaylistSource
		for _, profile := range userService.ListAll() {
			if preferences, err := userSettingsService.Get(profile.ID); err == nil && preferences != nil {
				result = append(result, epg.ProfileHDHomeRunSources(preferences.LiveTV, current.Live)...)
			}
		}
		return result
	})
	reconcileProfileLiveGuide := func() {
		if err := cfgManager.Update(func(current *config.Settings) error {
			if !settingsHandler.EnsureEPGTaskForGuide(current, "profile sources changed") {
				return config.ErrNoChange
			}
			return nil
		}); err != nil {
			log.Printf("[main] failed to persist profile guide task: %v", err)
		}
		if epgService.HDHomeRunRefreshDue() {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				if err := epgService.Refresh(ctx); err != nil {
					log.Printf("[epg] profile tuner guide refresh failed: %v", err)
				}
			}()
		}
	}
	userSettingsHandler.GuideChanged = reconcileProfileLiveGuide

	epgHandler := handlers.NewEPGHandler(epgService, cfgManager, userSettingsService)
	epgHandler.SetLiveChannelProvider(liveHandler)
	liveHandler.SetEPGService(epgService)
	if recordingsService != nil {
		recordingsService.SetRuleProviders(epgService, liveHandler, func(profileID string) time.Duration {
			currentSettings, err := cfgManager.Load()
			if err != nil {
				return 0
			}
			offset := currentSettings.Live.EPG.TimeOffsetMinutes
			if profileSettings, err := userSettingsService.Get(profileID); err == nil && profileSettings != nil && profileSettings.LiveTV.EPG != nil && profileSettings.LiveTV.EPG.TimeOffsetMinutes != nil {
				offset = *profileSettings.LiveTV.EPG.TimeOffsetMinutes
			}
			return time.Duration(offset) * time.Minute
		})
	}
	settingsHandler.SetEPGService(epgService)                     // Enable auto-refresh when new EPG sources are added
	settingsHandler.SetUserSettingsService(userSettingsService)   // Enable stripping redundant overrides
	settingsHandler.SetClientsLister(clientsService)              // Enable client→profile mapping
	settingsHandler.SetClientSettingsBatch(clientSettingsService) // Enable client settings stripping
	// The hourly update check exists only once presets do (an import adds it).
	if qualityPresetService.InUse(context.Background()) && handlers.EnsureQualityPresetSyncTask(&settings) {
		if err := cfgManager.Update(func(s *config.Settings) error {
			if !handlers.EnsureQualityPresetSyncTask(s) {
				return config.ErrNoChange
			}
			return nil
		}); err != nil {
			log.Printf("[main] failed to persist the quality preset sync task: %v", err)
		}
	}
	if settingsHandler.EnsureEPGTaskForGuide(&settings, "startup") {
		if err := cfgManager.Update(func(s *config.Settings) error {
			// The scheduler has not started yet, so the in-memory task list
			// (with the backfilled task) is the current one.
			s.ScheduledTasks.Tasks = settings.ScheduledTasks.Tasks
			return nil
		}); err != nil {
			log.Printf("[main] failed to persist startup EPG refresh task backfill: %v", err)
		} else {
			log.Printf("[main] persisted startup EPG refresh task backfill")
		}
	}

	// Create Sports service and handlers (ESPN-backed live scores + game-to-stream
	// matching, plus the "Manage Team Channels" links CRUD).
	sportsService := sports.NewService(settings.Cache.Directory)
	sportsHandler := handlers.NewSportsHandler(sportsService, liveHandler, epgService)
	sportsHandler.SetConfigManager(cfgManager)
	sportsLinksHandler := handlers.NewSportsLinksHandler(store.SportsLinks(), liveHandler)
	sportsLinksHandler.SetConfigManager(cfgManager)
	sportsService.SetEnabledLeagueIDs(settings.Sports.PollingLeagueIDs())
	go func() {
		refresh := func() {
			sportsHandler.RefreshBackground(context.Background(), sportsLinksHandler)
		}
		refresh()
		ticker := time.NewTicker(90 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			refresh()
		}
	}()

	// Create subtitles handler for external subtitle search
	subtitlesHandler := handlers.NewSubtitlesHandlerWithConfig(cfgManager)

	// Create image proxy handler for resizing and caching TMDB images
	imageHandler := handlers.NewImageHandler(settings.Cache.Directory)
	settingsHandler.SetImageHandler(imageHandler)                // Enable clearing image cache
	settingsHandler.SetPrequeueStore(prequeueHandler.GetStore()) // Clear prequeue when ShowParsedBadges changes
	prerollHandler := handlers.NewPrerollHandler(settings.Cache.Directory)

	var recordingsHandler *handlers.RecordingsHandler
	if recordingsService != nil {
		recordingsHandler = handlers.NewRecordingsHandler(recordingsService, userService)
		recordingsHandler.SetRuleService(recordingsService)
	} else {
		recordingsHandler = handlers.NewRecordingsHandler(nil, userService)
	}
	recordingsHandler.SetUserSettingsService(userSettingsService)
	recordingsHandler.SetLiveAccessProvider(cfgManager, liveHandler)
	// Commercial breaks of recordings in /video/segments (comskip).
	recordingsHandler.SetCommercials(bridgeRecordingCommercials(recordingsService))
	videoHandler.SetRecordingSegments(recordingsHandler.CommercialSegments)

	// Shareable playback links: capture current stream + tracks, mint a
	// short-lived stream-scoped session on open. Persisted to Postgres so links
	// survive restarts and can be listed/managed; falls back to in-memory when no
	// datastore is configured.
	var shareLinkRepo handlers.ShareLinkRepo
	if store != nil {
		shareLinkRepo = store.ShareLinks()
	}
	shareHandler := handlers.NewShareHandler(handlers.NewShareStore(shareLinkRepo), sessionsService, userService, settings.Server.BasePath)
	shareHandler.SetLibraryAccessService(libraryAccessService)
	var watchRoomsHandler *handlers.WatchRoomsHandler
	var watchPartyHandler *handlers.WatchPartyHandler
	var watchRoomsService *watchrooms.Service
	if store != nil {
		watchRoomsService = watchrooms.New(store.WatchRooms(), userService, accountsService)
		sessionsService.SetWatchPartyPlaybackValidator(func(ctx context.Context, roomID, guestID, resource string) error {
			err := watchRoomsService.ValidateExternalPlayback(ctx, roomID, guestID, resource)
			if err == nil || watchrooms.IsExternalPlaybackDenied(err) {
				return err
			}
			return fmt.Errorf("%w: %v", sessions.ErrAuthorityUnavailable, err)
		})
		watchRoomsHandler = handlers.NewWatchRoomsHandler(watchRoomsService)
		watchPartyHandler = handlers.NewWatchPartyHandler(watchRoomsService, sessionsService, settings.Server.BasePath)
		watchPartyHandler.SetLibraryAccessService(libraryAccessService)
		watchPartyHandler.SetSettingsProvider(cfgManager)
		go func() {
			runCleanup := func() {
				ended, deleted, err := watchRoomsService.Cleanup(context.Background())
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
	latencyAdmin := handlers.NewPlaybackLatencyAdmin(latencyTracker)
	prequeueHandler.SetPlaybackLatencyTracker(latencyTracker)
	videoHandler.GetHLSManager().SetPlaybackLatencyTracker(latencyTracker)
	log.Printf("[startup] phase=post-video-service-wiring duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	var profileUnlockStore profileunlock.Store
	if store != nil {
		profileUnlockStore = store.ProfileUnlocks()
	}
	profileUnlockService := profileunlock.NewService(profileUnlockStore)
	profileUnlockService.StartCleanup(context.Background(), time.Hour)

	selectPreset := func(mediaType, userID, clientID, titleID string, anime bool) (string, string) {
		current, err := cfgManager.Load()
		if err != nil {
			return "", "none"
		}
		sel := indexerService.SelectQualityPreset(indexer.SearchOptions{MediaType: mediaType, UserID: userID, ClientID: clientID, TitleID: titleID, IsAnime: anime}, current)
		return sel.PresetID, sel.Source
	}
	// A title's default preset is the selection without its remembered one.
	prequeueHandler.SetDefaultQualityPreset(func(ctx context.Context, mediaType, userID, clientID, titleID, name string, year int, imdbID string) string {
		anime, _ := indexerHandler.TitleAnime(ctx, mediaType, titleID, name, year, imdbID)
		id, _ := selectPreset(mediaType, userID, clientID, "", anime)
		return id
	})
	qualityPresetsHandler := &handlers.QualityPresetsHandler{
		Service:        qualityPresetService,
		Config:         cfgManager,
		UserSettings:   userSettingsService,
		ClientSettings: clientSettingsService,
		Devices:        clientsService,
		ProfileOwner: func(profileID string) string {
			if u, ok := userService.Get(profileID); ok {
				return u.AccountID
			}
			return ""
		},
		SearchCache:   indexerService,
		PrequeueStore: prequeueHandler.GetStore(),
		LibraryCopy:   localMediaHandler.FindLibraryCopy,
		TitleAnime:    indexerHandler.TitleAnime,
		Select:        selectPreset,
	}
	api.Register(
		r,
		settingsHandler,
		metadataHandler,
		indexerHandler,
		playbackHandler,
		badStreamsHandler,
		prequeueHandler,
		usenetHandler,
		debridHandler,
		videoHandler,
		usersHandler,
		watchlistHandler,
		customListsHandler,
		displayListHandler,
		historyHandler,
		debugHandler,
		logsHandler,
		liveHandler,
		recordingsHandler,
		localMediaHandler,
		epgHandler,
		sportsHandler,
		sportsLinksHandler,
		userSettingsHandler,
		subtitlesHandler,
		clientsHandler,
		contentPreferencesHandler,
		hiddenItemsHandler,
		imageHandler,
		startupHandler,
		detailsBundleHandler,
		calendarHandler,
		remoteAccessHandler,
		prerollHandler,
		accountsService,
		sessionsService,
		userService,
		shareHandler,
		watchRoomsHandler,
		watchPartyHandler,
		settings.Server.HomepageAPIKey,
		latencyAdmin,
		api.WithProfileUnlocks(profileUnlockService, api.CachedSecuritySettings(cfgManager, 3*time.Second)),
		api.WithQualityPresets(qualityPresetsHandler),
	)
	log.Printf("[startup] phase=primary-api-routes duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	// Register Trakt accounts API routes
	traktAccountsHandler := handlers.NewTraktAccountsHandler(cfgManager, traktClient, userService, accountsService)
	api.RegisterTraktRoutes(r, traktAccountsHandler, sessionsService, accountsService)

	// Create Plex client and register Plex accounts handler
	plexAccountsHandler := handlers.NewPlexAccountsHandler(cfgManager, plexClient, userService, accountsService)

	// Create Jellyfin client and register accounts handler
	jellyfinAccountsHandler := handlers.NewJellyfinAccountsHandler(cfgManager, jellyfinClient)

	// Create scheduler service for background tasks
	schedulerService := scheduler.NewService(cfgManager, plexClient, traktClient, watchlistService)
	schedulerService.SetEPGService(epgService)
	schedulerService.SetLivePlaylistWarmer(liveHandler)
	schedulerService.SetHistoryService(historyService)
	schedulerService.SetMetadataService(metadataService)
	schedulerService.SetSimklClient(simklClient)
	schedulerService.SetScrobClient(scrobClient)
	schedulerService.SetUsersService(userService)
	usersHandler.SetConfigManager(cfgManager)
	schedulerService.SetJellyfinClient(jellyfinClient)
	schedulerService.SetLocalMediaService(localMediaService)
	schedulerService.SetRemoteMediaService(remoteMediaService)
	if store != nil {
		schedulerService.SetHistorySyncSnapshotStore(store.HistorySyncSnapshots())
	}
	schedulerService.SetQualityPresetSyncer(qualityPresetService)
	scheduledTasksHandler := handlers.NewScheduledTasksHandler(cfgManager, schedulerService, userService)

	// Rate limiter for admin/account login (5/min per IP)
	adminLoginLimiter := api.NewIPRateLimiter(rate.Every(12*time.Second), 5)

	// Register admin UI routes
	jellyfinBridge := jellyfinbridge.NewController()
	// The web client's recordings list shows the pictures the bridge serves.
	recordingsHandler.SetImages(jellyfinBridge.RecordingImage)
	adminUIHandler := handlers.NewAdminUIHandler(configPath, settings.Log.File, videoHandler.GetHLSManager(), userService, userSettingsService, cfgManager)
	adminUIHandler.GuideChanged = reconcileProfileLiveGuide
	adminUIHandler.SetUsenetPoolManager(poolManager)

	// Keep stream throughput (Mbps) EWMAs warm in the background so the admin
	// dashboard shows live transfer speeds immediately on open, not only after a
	// dashboard has been connected for a sampling interval.
	handlers.StartThroughputSampler(context.Background(), videoHandler.GetHLSManager())

	adminUIHandler.SetDebridSearchService(debridSearchService)
	adminUIHandler.SetMetadataService(metadataService)
	adminUIHandler.SetHistoryService(historyService)
	adminUIHandler.SetWatchlistService(watchlistService)
	adminUIHandler.SetDatabaseMaintenanceServices(historyService, watchlistService)
	adminUIHandler.SetHiddenItemsService(hiddenItemsService)
	adminUIHandler.SetLogsHandler(logsHandler)
	adminUIHandler.SetResolvedNZBService(nzbSystem.ImporterService())
	adminUIHandler.SetAccountsService(accountsService)
	adminUIHandler.SetInvitationsService(invitationsService)
	adminUIHandler.SetRemoteAccessService(remoteAccessService)
	adminUIHandler.SetSessionsService(sessionsService)
	adminUIHandler.SetClientsService(clientsService)
	adminUIHandler.SetClientSettingsService(clientSettingsService)
	adminUIHandler.SetCalendarService(calendarService)
	adminUIHandler.SetNotificationService(notificationService)
	adminUIHandler.SetLocalMediaService(localMediaService)
	adminUIHandler.SetRemoteMediaService(remoteMediaService)
	adminUIHandler.SetLibraryAccessService(libraryAccessService)

	var numbersStationHandler *handlers.NumbersStationHandler
	if store != nil {
		numbersStationHandler = handlers.NewNumbersStationHandler(numbersstation.New(store))
	}
	log.Printf("[startup] phase=admin-service-wiring duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	// Login/logout routes (no auth required)
	r.HandleFunc("/admin/login", adminUIHandler.LoginPage).Methods(http.MethodGet)
	r.HandleFunc("/admin/manifest.webmanifest", adminUIHandler.AdminManifest).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/admin/latency", adminUIHandler.RequireAuth(latencyAdmin.ServeLatencyPage)).Methods(http.MethodGet, http.MethodOptions)
	// The latency API is an admin-only JSON endpoint on the cookie-authenticated
	// /admin/api/* namespace (same as the other browser admin APIs) so the
	// latency page can call it from the browser without extra plumbing.
	r.HandleFunc("/admin/api/latency", adminUIHandler.RequireMasterAuth(latencyAdmin.ServePlaybackLatencyJSON)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/latency/clear", adminUIHandler.RequireMasterAuth(latencyAdmin.ClearLatencySamples)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/admin/login", api.RateLimitHandlerFunc(adminLoginLimiter, adminUIHandler.LoginSubmit)).Methods(http.MethodPost)
	r.HandleFunc("/admin/logout", adminUIHandler.Logout).Methods(http.MethodGet, http.MethodPost)

	// Protected admin routes (require session authentication)
	r.HandleFunc("/admin", adminUIHandler.RequireAuth(adminUIHandler.StatusPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/", adminUIHandler.RequireAuth(adminUIHandler.StatusPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/onboarding", adminUIHandler.RequireAuth(adminUIHandler.OnboardingPage)).Methods(http.MethodGet)
	adminUIHandler.RegisterSportsUI(r, sportsHandler)
	adminUIHandler.RegisterQualityPresets(r, qualityPresetsHandler)
	liveLineupHandler := &handlers.LiveLineupHandler{
		Live: liveHandler, Lineups: liveLineupService, Config: cfgManager, Users: userService, Accounts: accountsService,
	}
	adminUIHandler.RegisterLiveLineup(r, liveLineupHandler)
	// The per-source "Enabled Categories" filter is retired: what it let
	// through is kept as lineup rules. A failure leaves the filter in place.
	if err := liveLineupHandler.MigrateImportFilters(context.Background(), userSettingsService); err != nil {
		log.Printf("[live-lineup] category filters not moved into lineups (they still apply): %v", err)
	}
	r.HandleFunc("/admin/settings", adminUIHandler.RequireAuth(adminUIHandler.SettingsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/status", adminUIHandler.RequireAuth(adminUIHandler.StatusPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/history", adminUIHandler.RequireAuth(adminUIHandler.HistoryPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/tools", adminUIHandler.RequireAuth(adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/tasks", adminUIHandler.RequireAuth(adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/integrations", adminUIHandler.RequireMasterAuth(adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/tools/hidden-items", adminUIHandler.RequireAuth(adminUIHandler.HiddenItemsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/tools/resolved-nzbs", adminUIHandler.RequireAuth(adminUIHandler.ResolvedNZBsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/tools/bad-streams", adminUIHandler.RequireMasterAuth(adminUIHandler.BadStreamsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/recordings", adminUIHandler.RequireAuth(adminUIHandler.RecordingsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/prequeue", adminUIHandler.RequireAuth(adminUIHandler.PrequeuePage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/search", adminUIHandler.RequireAuth(adminUIHandler.SearchPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/playback", adminUIHandler.RequireAuth(adminUIHandler.PlaybackPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/accounts", adminUIHandler.RequireAuth(adminUIHandler.AccountsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/invitations", adminUIHandler.RequireMasterAuth(adminUIHandler.AccountsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/remote-access", adminUIHandler.RequireMasterAuth(adminUIHandler.AccountsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/paired-devices", adminUIHandler.RequireMasterAuth(adminUIHandler.PairedDevicesPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/jellyfin-devices", adminUIHandler.RequireMasterAuth(adminUIHandler.JellyfinDevicesPage)).Methods(http.MethodGet)
	jellyfinBridgeAdmin := handlers.NewJellyfinBridgeAdmin(cfgManager, jellyfinBridgeController{jellyfinBridge})
	// Automatic jellyfin-web updates (Jellyfin Bridge → Web Client), checked daily while on.
	jellyfinWeb, jellyfinWebErr := jellyfinweb.New(filepath.Join(settings.Cache.Directory, "jellyfin-web"))
	if jellyfinWebErr != nil {
		log.Printf("[jellyfin-web] automatic updates unavailable: %v", jellyfinWebErr)
	} else {
		jellyfinBridgeAdmin.SetWebClientUpdater(jellyfinWeb)
		go jellyfinWeb.Run(context.Background(), func() bool {
			s, err := cfgManager.Load()
			return err == nil && s.JellyfinBridge.Enabled && s.JellyfinBridge.WebClientAutoUpdate
		})
	}
	r.HandleFunc("/admin/api/jellyfin-bridge", adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.Get)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/jellyfin-bridge", adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.Put)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/jellyfin-bridge/test", adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.Test)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/jellyfin-bridge/web-client/update", adminUIHandler.RequireMasterAuth(jellyfinBridgeAdmin.UpdateWebClient)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/jellyfin-devices", adminUIHandler.RequireMasterAuth(adminUIHandler.GetJellyfinDevices)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/jellyfin-devices/{deviceID}", adminUIHandler.RequireMasterAuth(adminUIHandler.RevokeJellyfinDevice)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/notifications", adminUIHandler.RequireAuth(adminUIHandler.NotificationsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/library", adminUIHandler.RequireAuth(adminUIHandler.LibraryPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/kids-settings", adminUIHandler.RequireAuth(adminUIHandler.KidsSettingsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/schedule", adminUIHandler.RequireAuth(adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/calendar", adminUIHandler.RequireAuth(adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/schedule", adminUIHandler.RequireAuth(adminUIHandler.GetCalendarData)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/calendar", adminUIHandler.RequireAuth(adminUIHandler.GetCalendarData)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/schema", adminUIHandler.RequireAuth(adminUIHandler.GetSchema)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/status", adminUIHandler.RequireAuth(adminUIHandler.GetStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/hardware-acceleration/status", adminUIHandler.RequireMasterAuth(adminUIHandler.GetHardwareAccelerationStatus)).Methods(http.MethodGet)
	updatesHandler := handlers.NewUpdatesHandler()
	r.HandleFunc("/admin/api/updates/status", adminUIHandler.RequireAuth(updatesHandler.Status)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/onboarding/status", adminUIHandler.RequireMasterAuth(adminUIHandler.GetOnboardingStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/diagnostics", adminUIHandler.RequireMasterAuth(adminUIHandler.GetDiagnostics)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/onboarding/skip", adminUIHandler.RequireMasterAuth(adminUIHandler.SkipOnboarding)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/onboarding/complete", adminUIHandler.RequireMasterAuth(adminUIHandler.CompleteOnboarding)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/walkthrough/dismiss", adminUIHandler.RequireMasterAuth(adminUIHandler.DismissAdminWalkthrough)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/clients/messages", adminUIHandler.RequireMasterAuth(clientsHandler.SendMessage)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/streams", adminUIHandler.RequireAuth(adminUIHandler.GetStreams)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/streams/sse", adminUIHandler.RequireAuth(adminUIHandler.GetStreamsSSE)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/streams/{streamID}/terminate", adminUIHandler.RequireAuth(adminUIHandler.TerminateStream)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/restart", adminUIHandler.RequireMasterAuth(cleanupDashboard.RestartServer)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/dashboard/stats", adminUIHandler.RequireAuth(adminUIHandler.GetDashboardStats)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/dashboard/layout", adminUIHandler.RequireAuth(adminUIHandler.GetDashboardLayout)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/dashboard/layout", adminUIHandler.RequireMasterAuth(adminUIHandler.SaveDashboardLayout)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/dashboard/layout", adminUIHandler.RequireMasterAuth(adminUIHandler.ResetDashboardLayout)).Methods(http.MethodDelete)
	if numbersStationHandler != nil {
		numbersStationLimiter := api.NewIPRateLimiter(rate.Every(6*time.Second), 10)
		r.HandleFunc("/admin/api/numbers-station", adminUIHandler.RequireAuth(numbersStationHandler.State)).Methods(http.MethodGet)
		r.HandleFunc("/admin/api/numbers-station/answer", adminUIHandler.RequireAuth(api.RateLimitHandlerFunc(numbersStationLimiter, numbersStationHandler.Submit))).Methods(http.MethodPost)
		r.HandleFunc("/account/api/numbers-station", adminUIHandler.RequireAuth(numbersStationHandler.State)).Methods(http.MethodGet)
		r.HandleFunc("/account/api/numbers-station/answer", adminUIHandler.RequireAuth(api.RateLimitHandlerFunc(numbersStationLimiter, numbersStationHandler.Submit))).Methods(http.MethodPost)
	}
	r.HandleFunc("/admin/api/debrid-status", adminUIHandler.RequireAuth(adminUIHandler.GetDebridStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/discovery/presets", adminUIHandler.RequireAuth(settingsHandler.RegionalDiscoveryPresets)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/user-settings", adminUIHandler.RequireAuth(adminUIHandler.GetUserSettings)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/user-settings", adminUIHandler.RequireAuth(adminUIHandler.SaveUserSettings)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/user-settings", adminUIHandler.RequireAuth(adminUIHandler.ResetUserSettings)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/settings/propagate", adminUIHandler.RequireAuth(adminUIHandler.PropagateSettings)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/users/{userID}/hidden-items", adminUIHandler.RequireAuth(adminUIHandler.GetHiddenItems)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/users/{userID}/hidden-items/{mediaType}/{id}", adminUIHandler.RequireAuth(adminUIHandler.UnhideHiddenItem)).Methods(http.MethodDelete)

	// Global settings endpoint (master only)
	r.HandleFunc("/admin/api/settings", adminUIHandler.RequireMasterAuth(settingsHandler.GetSettings)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/settings", adminUIHandler.RequireMasterAuth(settingsHandler.PutSettings)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/settings/branding/{slot}/image", adminUIHandler.RequireMasterAuth(settingsHandler.GetBrandingImageStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/settings/branding/{slot}/image", adminUIHandler.RequireMasterAuth(settingsHandler.UploadBrandingImage)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/settings/branding/{slot}/image", adminUIHandler.RequireMasterAuth(settingsHandler.DeleteBrandingImage)).Methods(http.MethodDelete)

	// Search and metadata endpoints (for admin search page)
	r.HandleFunc("/admin/api/users", adminUIHandler.RequireAuth(usersHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/search", adminUIHandler.RequireAuth(metadataHandler.Search)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/lists/tmdb/sources", adminUIHandler.RequireAuth(metadataHandler.TMDBSources)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/metadata/series/details", adminUIHandler.RequireAuth(metadataHandler.SeriesDetails)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/metadata/movie/details", adminUIHandler.RequireAuth(metadataHandler.MovieDetails)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/users/{userID}/details-shell", adminUIHandler.RequireAuth(detailsBundleHandler.GetDetailsShell)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/users/{userID}/details-bundle", adminUIHandler.RequireAuth(detailsBundleHandler.GetDetailsBundle)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/users/{userID}/history/progress", adminUIHandler.RequireAuth(historyHandler.UpdatePlaybackProgress)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/indexers/search", adminUIHandler.RequireAuth(indexerHandler.Search)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/indexers/search-test", adminUIHandler.RequireAuth(indexerHandler.SearchTest)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/playback/resolve", adminUIHandler.RequireAuth(playbackHandler.Resolve)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/bad-streams", adminUIHandler.RequireMasterAuth(badStreamsHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/bad-streams", adminUIHandler.RequireMasterAuth(badStreamsHandler.Mark)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/bad-streams", adminUIHandler.RequireMasterAuth(badStreamsHandler.Clear)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/bad-streams/{id}", adminUIHandler.RequireMasterAuth(badStreamsHandler.Delete)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/playback/strm", adminUIHandler.RequireAuth(adminUIHandler.DownloadSTRM)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/share/create", adminUIHandler.RequireAuth(shareHandler.Create)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/share/links", adminUIHandler.RequireAuth(shareHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/share/links/active", adminUIHandler.RequireAuth(shareHandler.SetActive)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/share/links", adminUIHandler.RequireAuth(shareHandler.Delete)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/tools/share-links", adminUIHandler.RequireAuth(adminUIHandler.ShareLinksPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/debug/log", adminUIHandler.RequireAuth(adminUIHandler.CaptureDebugLog)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/admin/api/video/metadata", adminUIHandler.RequireAuth(videoHandler.ProbeVideo)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/start", adminUIHandler.RequireAuth(videoHandler.StartHLSSession)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/master.m3u8", adminUIHandler.RequireAuth(videoHandler.ServeHLSMasterPlaylist)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/stream.m3u8", adminUIHandler.RequireAuth(videoHandler.ServeHLSPlaylist)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/subtitle-{track}.m3u8", adminUIHandler.RequireAuth(videoHandler.ServeHLSSubtitlePlaylist)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/subtitles-{track}.vtt", adminUIHandler.RequireAuth(videoHandler.ServeHLSSubtitleTrack)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/subtitles.vtt", adminUIHandler.RequireAuth(videoHandler.ServeHLSSubtitles)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/captions.srt", adminUIHandler.RequireAuth(videoHandler.ServeHLSLiveCaptions)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/cc-status", adminUIHandler.RequireAuth(videoHandler.GetHLSLiveCCStatus)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/keepalive", adminUIHandler.RequireAuth(videoHandler.KeepAliveHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/live-encode", adminUIHandler.RequireAuth(videoHandler.ForceLiveEncodeHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/stop", adminUIHandler.RequireAuth(videoHandler.StopHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/status", adminUIHandler.RequireAuth(videoHandler.GetHLSSessionStatus)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/seek", adminUIHandler.RequireAuth(videoHandler.SeekHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/admin/api/video/hls/{sessionID}/{segment}", adminUIHandler.RequireAuth(videoHandler.ServeHLSSegment)).Methods(http.MethodGet, http.MethodOptions)

	// Provider test endpoints
	r.HandleFunc("/admin/api/test/indexer", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.indexer", "Indexer test", "Provider Tests", adminUIHandler.TestIndexer))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/scraper", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.scraper", "Scraper test", "Provider Tests", adminUIHandler.TestScraper))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/usenet-provider", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.usenet_provider", "Usenet provider test", "Provider Tests", adminUIHandler.TestUsenetProvider))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/usenet-engine", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.usenet_engine", "Usenet engine test", "Provider Tests", adminUIHandler.TestUsenetEngine))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/usenet-engine/delete-artifact", adminUIHandler.RequireMasterAuth(adminUIHandler.DeleteUsenetEngineTestArtifact)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/debrid-provider", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.debrid_provider", "Debrid provider test", "Provider Tests", adminUIHandler.TestDebridProvider))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/subtitles", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.subtitles", "Subtitles test", "Provider Tests", adminUIHandler.TestSubtitles))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/metadata", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.metadata", "Metadata test", "Provider Tests", adminUIHandler.TestMetadata))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/resolved-nzbs", adminUIHandler.RequireMasterAuth(adminUIHandler.ListResolvedNZBs)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/resolved-nzbs/{key}", adminUIHandler.RequireMasterAuth(adminUIHandler.DeleteResolvedNZB)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/test/mdblist", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.mdblist", "MDBList test", "Provider Tests", adminUIHandler.TestMDBList))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/test/live", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.test.live", "Live TV test", "Provider Tests", adminUIHandler.TestLiveTV))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/connections/search-diagnostics", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.search.diagnostics", "Search diagnostics", "Search Diagnostics", adminUIHandler.RunSearchDiagnostics))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/connections/search-timeout", adminUIHandler.RequireMasterAuth(apiusage.Track("connections.search.timeout", "Save search timeout", "Search Diagnostics", adminUIHandler.SaveSearchTimeout))).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/connections/usage", adminUIHandler.RequireMasterAuth(adminUIHandler.GetConnectionsUsage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/logs/database", adminUIHandler.RequireMasterAuth(logsHandler.SubmitDatabaseSnapshot)).Methods(http.MethodPost)

	// Profile management endpoints
	r.HandleFunc("/admin/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.GetProfiles)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/profiles/{userID}/custom-lists", adminUIHandler.RequireAuth(adminUIHandler.ProfileCustomLists(customListsHandler))).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.CreateProfile)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.RenameProfile)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.DeleteProfile)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/profiles/pin", adminUIHandler.RequireAuth(adminUIHandler.SetProfilePin)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/profiles/pin", adminUIHandler.RequireAuth(adminUIHandler.ClearProfilePin)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/profiles/color", adminUIHandler.RequireAuth(adminUIHandler.SetProfileColor)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/profiles/kids", adminUIHandler.RequireAuth(adminUIHandler.SetKidsProfile)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/notifications", adminUIHandler.RequireAuth(adminUIHandler.ListNotificationChannels)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/notifications", adminUIHandler.RequireAuth(adminUIHandler.SaveNotificationChannel)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/notifications", adminUIHandler.RequireAuth(adminUIHandler.DeleteNotificationChannel)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/notifications/test", adminUIHandler.RequireAuth(adminUIHandler.TestNotificationChannel)).Methods(http.MethodPost)
	// Content discovery endpoints (for admin kids-settings preview)
	r.HandleFunc("/admin/api/discover/new", adminUIHandler.RequireAuth(metadataHandler.DiscoverNew)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/lists/custom", adminUIHandler.RequireAuth(metadataHandler.CustomList)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/lists/trakt", adminUIHandler.RequireAuth(metadataHandler.TraktList)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/lists/publicmetadb", adminUIHandler.RequireAuth(metadataHandler.PublicMetaDBList)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/lists/simkl", adminUIHandler.RequireAuth(metadataHandler.SimklList)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/lists/letterboxd", adminUIHandler.RequireAuth(metadataHandler.LetterboxdList)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/lists/letterboxd/sources", adminUIHandler.RequireAuth(metadataHandler.LetterboxdSources)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/home-shelves/stremio/manifest", adminUIHandler.RequireAuth(metadataHandler.StremioManifest)).Methods(http.MethodGet)
	// Kids profile settings endpoints (for admin kids-settings page)
	r.HandleFunc("/admin/api/users/{userID}/kids/mode", adminUIHandler.RequireAuth(usersHandler.SetKidsMode)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/kids/rating", adminUIHandler.RequireAuth(usersHandler.SetKidsMaxRating)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/kids/rating/movie", adminUIHandler.RequireAuth(usersHandler.SetKidsMaxMovieRating)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/kids/rating/tv", adminUIHandler.RequireAuth(usersHandler.SetKidsMaxTVRating)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/kids/lists", adminUIHandler.RequireAuth(usersHandler.SetKidsAllowedLists)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/kids/lists", adminUIHandler.RequireAuth(usersHandler.AddKidsAllowedList)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/users/{userID}/kids/lists", adminUIHandler.RequireAuth(usersHandler.RemoveKidsAllowedList)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/profiles/icon", adminUIHandler.RequireAuth(adminUIHandler.SetProfileIcon)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/profiles/icon", adminUIHandler.RequireAuth(adminUIHandler.ClearProfileIcon)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/profiles/icon", adminUIHandler.RequireAuth(adminUIHandler.ServeProfileIcon)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/profiles/icon/upload", adminUIHandler.RequireAuth(adminUIHandler.UploadProfileIcon)).Methods(http.MethodPost)

	// Live TV endpoints for admin panel
	r.HandleFunc("/admin/api/live/categories", adminUIHandler.RequireAuth(liveHandler.AdminGetCategories)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/channels", adminUIHandler.RequireAuth(liveHandler.AdminGetChannels)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/stremio/streams", adminUIHandler.RequireAuth(liveHandler.GetStremioStreamOptions)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/stream", adminUIHandler.RequireAuth(liveHandler.StreamChannel)).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/admin/api/live/hls/start", adminUIHandler.RequireAuth(videoHandler.StartLiveHLSSession)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/admin/api/video/live-direct/{ticket}/stream.ts", adminUIHandler.RequireAuth(videoHandler.ServeLiveDirect)).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/admin/api/live/epg/now", adminUIHandler.RequireAuth(epgHandler.GetNowPlaying)).Methods(http.MethodGet, http.MethodPost)
	r.HandleFunc("/admin/api/live/epg/schedule", adminUIHandler.RequireAuth(epgHandler.GetSchedule)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/epg/schedule/batch", adminUIHandler.RequireAuth(epgHandler.GetScheduleMultiple)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/recordings", adminUIHandler.RequireAuth(recordingsHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/recording-rules", adminUIHandler.RequireAuth(recordingsHandler.ListRules)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/recording-rules", adminUIHandler.RequireAuth(recordingsHandler.CreateRule)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/live/recording-rules/{ruleID}", adminUIHandler.RequireAuth(recordingsHandler.UpdateRule)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/live/recording-rules/{ruleID}", adminUIHandler.RequireAuth(recordingsHandler.DeleteRule)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/live/recording-settings", adminUIHandler.RequireAuth(recordingsHandler.GetSettings)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/recording-settings", adminUIHandler.RequireAuth(recordingsHandler.UpdateSettings)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/live/recordings/epg", adminUIHandler.RequireAuth(recordingsHandler.CreateEPG)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/live/recordings/time-block", adminUIHandler.RequireAuth(recordingsHandler.CreateTimeBlock)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/live/recordings/{recordingID}", adminUIHandler.RequireAuth(recordingsHandler.Get)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/recordings/{recordingID}", adminUIHandler.RequireAuth(recordingsHandler.Delete)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/live/recordings/{recordingID}", adminUIHandler.RequireAuth(recordingsHandler.UpdatePadding)).Methods(http.MethodPatch)
	r.HandleFunc("/admin/api/live/recordings/{recordingID}/stream", adminUIHandler.RequireAuth(recordingsHandler.Stream)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/live/recordings/{recordingID}/cancel", adminUIHandler.RequireAuth(recordingsHandler.Cancel)).Methods(http.MethodPost)

	// User account management endpoints (master account only)
	r.HandleFunc("/admin/api/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetUserAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreateUserAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/accounts", adminUIHandler.RequireAuth(adminUIHandler.RenameUserAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/admin/api/accounts", adminUIHandler.RequireAuth(adminUIHandler.DeleteUserAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/accounts/password", adminUIHandler.RequireAuth(adminUIHandler.ResetUserAccountPassword)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/accounts/transfer-admin", adminUIHandler.RequireMasterAuth(adminUIHandler.TransferAdmin)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/accounts/max-streams", adminUIHandler.RequireMasterAuth(adminUIHandler.SetAccountMaxStreams)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/profiles/share-links", adminUIHandler.RequireMasterAuth(adminUIHandler.SetProfileAllowShareLinks)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/profiles/activity-privacy", adminUIHandler.RequireAuth(adminUIHandler.SetProfileActivityPrivacy)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/accounts/default-password", adminUIHandler.RequireAuth(adminUIHandler.HasDefaultPassword)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/libraries", adminUIHandler.RequireAuth(adminUIHandler.ListLocalMediaLibraries)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/libraries", adminUIHandler.RequireAuth(adminUIHandler.CreateLocalMediaLibrary)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/library/libraries/{libraryID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateLocalMediaLibrary)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/library/libraries/{libraryID}/access", adminUIHandler.RequireMasterAuth(adminUIHandler.SetLibraryAccess)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/library/libraries/{libraryID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteLocalMediaLibrary)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/library/libraries/{libraryID}/scan", adminUIHandler.RequireAuth(adminUIHandler.ScanLocalMediaLibrary)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/library/libraries/{libraryID}/items", adminUIHandler.RequireAuth(adminUIHandler.ListLocalMediaItems)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/libraries/{libraryID}/groups", adminUIHandler.RequireAuth(adminUIHandler.ListLocalMediaGroups)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/items/{itemID}/artwork/{kind}", adminUIHandler.RequireAuth(adminUIHandler.GetRemoteMediaArtwork)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/search", adminUIHandler.RequireAuth(adminUIHandler.SearchLocalMediaMetadata)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/fs", adminUIHandler.RequireAuth(adminUIHandler.BrowseLocalMediaDirectories)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/remote/discover", adminUIHandler.RequireMasterAuth(adminUIHandler.DiscoverRemoteMediaLibraries)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/remote/servers", adminUIHandler.RequireMasterAuth(adminUIHandler.DiscoverRemoteMediaServers)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/library/remote/verify", adminUIHandler.RequireMasterAuth(adminUIHandler.VerifyRemoteMediaServer)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/library/items/{itemID}/match", adminUIHandler.RequireAuth(adminUIHandler.UpdateLocalMediaItemMatch)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/library/items/{itemID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteLocalMediaItem)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/profiles/reassign", adminUIHandler.RequireAuth(adminUIHandler.ReassignProfile)).Methods(http.MethodPut)

	// Invitation link management endpoints (master account only)
	r.HandleFunc("/admin/api/invitations", adminUIHandler.RequireMasterAuth(adminUIHandler.ListInvitations)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/invitations", adminUIHandler.RequireMasterAuth(adminUIHandler.CreateInvitation)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/invitations", adminUIHandler.RequireMasterAuth(adminUIHandler.DeleteInvitation)).Methods(http.MethodDelete)
	if remoteAccessHandler != nil {
		r.HandleFunc("/admin/api/remote-access/status", adminUIHandler.RequireMasterAuth(remoteAccessHandler.Status)).Methods(http.MethodGet)
		r.HandleFunc("/admin/api/remote-access/invites", adminUIHandler.RequireMasterAuth(remoteAccessHandler.ListInvites)).Methods(http.MethodGet)
		r.HandleFunc("/admin/api/remote-access/invites", adminUIHandler.RequireMasterAuth(remoteAccessHandler.CreateInvite)).Methods(http.MethodPost)
		r.HandleFunc("/admin/api/remote-access/invites/{inviteID}", adminUIHandler.RequireMasterAuth(remoteAccessHandler.RevokeInvite)).Methods(http.MethodDelete)
		r.HandleFunc("/admin/api/remote-access/paired-devices", adminUIHandler.RequireMasterAuth(adminUIHandler.GetPairedDevices)).Methods(http.MethodGet)
		r.HandleFunc("/admin/api/remote-access/paired-devices/{inviteID}", adminUIHandler.RequireMasterAuth(adminUIHandler.RevokePairedDevice)).Methods(http.MethodDelete)
	}

	// Public registration endpoints (no auth required)
	r.HandleFunc("/register", adminUIHandler.RegisterPage).Methods(http.MethodGet)
	r.HandleFunc("/api/register/validate", adminUIHandler.ValidateInvitation).Methods(http.MethodGet)
	r.HandleFunc("/api/register", adminUIHandler.RegisterWithInvitation).Methods(http.MethodPost)

	// Cache management endpoints
	r.HandleFunc("/admin/api/cache/clear", adminUIHandler.RequireAuth(adminUIHandler.ClearMetadataCache)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/database/clear", adminUIHandler.RequireMasterAuth(adminUIHandler.ClearDatabaseData)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/cache/manager/status", adminUIHandler.RequireAuth(adminUIHandler.GetCacheManagerStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/cache/manager/refresh", adminUIHandler.RequireAuth(adminUIHandler.RefreshTrendingCache)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/topten/worker/status", adminUIHandler.RequireAuth(adminUIHandler.GetTopTenWorkerStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/topten/worker/refresh", adminUIHandler.RequireAuth(adminUIHandler.RefreshTopTenWorker)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/calendar/worker/status", adminUIHandler.RequireAuth(adminUIHandler.GetCalendarWorkerStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/calendar/worker/refresh", adminUIHandler.RequireAuth(adminUIHandler.RefreshCalendar)).Methods(http.MethodPost)

	// yt-dlp cookies management (experimental)
	r.HandleFunc("/admin/api/ytdlp-cookies", adminUIHandler.RequireMasterAuth(adminUIHandler.GetYTDLPCookiesStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/ytdlp-cookies", adminUIHandler.RequireMasterAuth(adminUIHandler.UploadYTDLPCookies)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/ytdlp-cookies", adminUIHandler.RequireMasterAuth(adminUIHandler.DeleteYTDLPCookies)).Methods(http.MethodDelete)

	// History endpoints (admin session auth, no PIN required)
	r.HandleFunc("/admin/api/history/watched", adminUIHandler.RequireAuth(adminUIHandler.GetWatchHistory)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/history/continue", adminUIHandler.RequireAuth(adminUIHandler.GetContinueWatching)).Methods(http.MethodGet)

	// Plex integration endpoints
	r.HandleFunc("/admin/api/plex/status", adminUIHandler.RequireAuth(adminUIHandler.PlexGetStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/pin", adminUIHandler.RequireAuth(adminUIHandler.PlexCreatePIN)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/plex/pin/{id}", adminUIHandler.RequireAuth(adminUIHandler.PlexCheckPIN)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/disconnect", adminUIHandler.RequireAuth(adminUIHandler.PlexDisconnect)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/plex/watchlist", adminUIHandler.RequireAuth(adminUIHandler.PlexGetWatchlist)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/import", adminUIHandler.RequireAuth(adminUIHandler.PlexImportWatchlist)).Methods(http.MethodPost)

	// Trakt integration endpoints
	r.HandleFunc("/admin/api/trakt/status", adminUIHandler.RequireAuth(adminUIHandler.TraktGetStatus)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/credentials", adminUIHandler.RequireAuth(adminUIHandler.TraktSaveCredentials)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/auth/start", adminUIHandler.RequireAuth(adminUIHandler.TraktStartAuth)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/auth/check/{deviceCode}", adminUIHandler.RequireAuth(adminUIHandler.TraktCheckAuth)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/disconnect", adminUIHandler.RequireAuth(adminUIHandler.TraktDisconnect)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/scrobbling", adminUIHandler.RequireAuth(adminUIHandler.TraktSetScrobbling)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/watchlist", adminUIHandler.RequireAuth(adminUIHandler.TraktGetWatchlist)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/history", adminUIHandler.RequireAuth(adminUIHandler.TraktGetHistory)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/import/watchlist", adminUIHandler.RequireAuth(adminUIHandler.TraktImportWatchlist)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/import/history", adminUIHandler.RequireAuth(adminUIHandler.TraktImportHistory)).Methods(http.MethodPost)

	// Trakt multi-account management (admin routes)
	r.HandleFunc("/admin/api/trakt/accounts", adminUIHandler.RequireAuth(traktAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/accounts", adminUIHandler.RequireAuth(traktAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}", adminUIHandler.RequireAuth(traktAccountsHandler.GetAccount)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}", adminUIHandler.RequireAuth(traktAccountsHandler.UpdateAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}", adminUIHandler.RequireAuth(traktAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}/auth/start", adminUIHandler.RequireAuth(traktAccountsHandler.StartAuth)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}/auth/check/{deviceCode}", adminUIHandler.RequireAuth(traktAccountsHandler.CheckAuth)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}/disconnect", adminUIHandler.RequireAuth(traktAccountsHandler.Disconnect)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}/scrobbling", adminUIHandler.RequireAuth(traktAccountsHandler.SetScrobbling)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}/history", adminUIHandler.RequireAuth(traktAccountsHandler.GetHistory)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}/watchlist", adminUIHandler.RequireAuth(traktAccountsHandler.GetWatchlist)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/trakt/accounts/{accountID}/lists", adminUIHandler.RequireAuth(traktAccountsHandler.GetLists)).Methods(http.MethodGet)

	// Profile Trakt linking (admin routes)
	r.HandleFunc("/admin/api/users/{userID}/trakt", adminUIHandler.RequireAuth(usersHandler.SetTraktAccount)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/trakt", adminUIHandler.RequireAuth(usersHandler.ClearTraktAccount)).Methods(http.MethodDelete)

	// Profile MDBList linking (admin routes)
	r.HandleFunc("/admin/api/users/{userID}/mdblist", adminUIHandler.RequireAuth(usersHandler.SetMdblistAccount)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/mdblist", adminUIHandler.RequireAuth(usersHandler.ClearMdblistAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/users/{userID}/simkl", adminUIHandler.RequireAuth(usersHandler.SetSimklAccount)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/simkl", adminUIHandler.RequireAuth(usersHandler.ClearSimklAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/users/{userID}/scrob", adminUIHandler.RequireAuth(usersHandler.SetScrobAccount)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/scrob", adminUIHandler.RequireAuth(usersHandler.ClearScrobAccount)).Methods(http.MethodDelete)

	// MDBList multi-account management (admin routes)
	r.HandleFunc("/admin/api/mdblist/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetMDBListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/mdblist/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreateMDBListAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/mdblist/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateMDBListAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/admin/api/mdblist/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteMDBListAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/publicmetadb/accounts", adminUIHandler.RequireAuth(adminUIHandler.ListPublicMetaDBAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/publicmetadb/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreatePublicMetaDBAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/publicmetadb/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeletePublicMetaDBAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/publicmetadb/accounts/{accountID}/lists", adminUIHandler.RequireAuth(adminUIHandler.PublicMetaDBLists)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/simkl/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetSimklAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/simkl/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreateSimklAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/simkl/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateSimklAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/admin/api/simkl/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteSimklAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/simkl/accounts/{accountID}/auth/start", adminUIHandler.RequireAuth(adminUIHandler.StartSimklAuth)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/simkl/accounts/{accountID}/auth/check/{userCode}", adminUIHandler.RequireAuth(adminUIHandler.CheckSimklAuth)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/simkl/accounts/{accountID}/disconnect", adminUIHandler.RequireAuth(adminUIHandler.DisconnectSimklAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/scrob/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetScrobAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/scrob/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreateScrobAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/scrob/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateScrobAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/admin/api/scrob/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteScrobAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/scrob/accounts/{accountID}/test", adminUIHandler.RequireAuth(adminUIHandler.TestScrobAccount)).Methods(http.MethodPost)

	// Plex multi-account management (admin routes)
	r.HandleFunc("/admin/api/plex/accounts", adminUIHandler.RequireAuth(plexAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/accounts", adminUIHandler.RequireAuth(plexAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}", adminUIHandler.RequireAuth(plexAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}/pin", adminUIHandler.RequireAuth(plexAccountsHandler.CreatePIN)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}/pin/{pinID}", adminUIHandler.RequireAuth(plexAccountsHandler.CheckPIN)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}/disconnect", adminUIHandler.RequireAuth(plexAccountsHandler.Disconnect)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}/history", adminUIHandler.RequireAuth(plexAccountsHandler.GetHistory)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}/servers", adminUIHandler.RequireAuth(plexAccountsHandler.GetServers)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}/users", adminUIHandler.RequireAuth(plexAccountsHandler.GetHomeUsers)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/accounts/{accountID}/watchlist", adminUIHandler.RequireAuth(plexAccountsHandler.GetWatchlist)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/plex/import/history", adminUIHandler.RequireAuth(adminUIHandler.PlexImportHistory)).Methods(http.MethodPost)

	// Jellyfin multi-account management (admin routes)
	r.HandleFunc("/admin/api/jellyfin/accounts", adminUIHandler.RequireAuth(jellyfinAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/jellyfin/accounts", adminUIHandler.RequireAuth(jellyfinAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/jellyfin/accounts/{accountID}", adminUIHandler.RequireAuth(jellyfinAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/jellyfin/accounts/{accountID}/test", adminUIHandler.RequireAuth(jellyfinAccountsHandler.TestConnection)).Methods(http.MethodPost)

	// Profile Plex linking (admin routes)
	r.HandleFunc("/admin/api/users/{userID}/plex", adminUIHandler.RequireAuth(usersHandler.SetPlexAccount)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/users/{userID}/plex", adminUIHandler.RequireAuth(usersHandler.ClearPlexAccount)).Methods(http.MethodDelete)

	// Client device management (admin routes)
	r.HandleFunc("/admin/api/clients", adminUIHandler.RequireAuth(clientsHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/clients/{clientID}", adminUIHandler.RequireAuth(clientsHandler.Get)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/clients/{clientID}", adminUIHandler.RequireAuth(clientsHandler.Update)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/clients/{clientID}", adminUIHandler.RequireAuth(clientsHandler.Delete)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/clients/{clientID}/settings", adminUIHandler.RequireAuth(clientsHandler.GetSettings)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/clients/{clientID}/settings", adminUIHandler.RequireAuth(clientsHandler.UpdateSettings)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/clients/{clientID}/settings", adminUIHandler.RequireAuth(clientsHandler.ResetSettings)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/clients/{clientID}/ping", adminUIHandler.RequireAuth(clientsHandler.Ping)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/clients/{clientID}/reassign", adminUIHandler.RequireAuth(clientsHandler.Reassign)).Methods(http.MethodPost)

	// Scheduled tasks routes (master account only)
	r.HandleFunc("/admin/api/scheduled-tasks", adminUIHandler.RequireAuth(scheduledTasksHandler.ListTasks)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/scheduled-tasks", adminUIHandler.RequireAuth(scheduledTasksHandler.CreateTask)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/scheduled-tasks/{taskID}", adminUIHandler.RequireAuth(scheduledTasksHandler.UpdateTask)).Methods(http.MethodPut)
	r.HandleFunc("/admin/api/scheduled-tasks/{taskID}", adminUIHandler.RequireAuth(scheduledTasksHandler.DeleteTask)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/scheduled-tasks/{taskID}/run", adminUIHandler.RequireAuth(scheduledTasksHandler.RunTaskNow)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/scheduled-tasks/{taskID}/toggle", adminUIHandler.RequireAuth(scheduledTasksHandler.ToggleTask)).Methods(http.MethodPost)

	// Backup routes (master account only)
	backupService, err := backup.NewService(settings.Cache.Directory, cfgManager)
	if err != nil {
		log.Printf("warning: failed to initialize backup service: %v", err)
	} else {
		if store != nil {
			backupService.SetDataStore(store)
		}
		backupHandler := handlers.NewBackupHandler(backupService)
		schedulerService.SetBackupService(backupService)
		r.HandleFunc("/admin/backup", adminUIHandler.RequireMasterAuth(adminUIHandler.BackupPage)).Methods(http.MethodGet)
		r.HandleFunc("/admin/api/backups", adminUIHandler.RequireMasterAuth(backupHandler.ListBackups)).Methods(http.MethodGet)
		r.HandleFunc("/admin/api/backups", adminUIHandler.RequireMasterAuth(backupHandler.CreateBackup)).Methods(http.MethodPost)
		r.HandleFunc("/admin/api/backups/restore", adminUIHandler.RequireMasterAuth(backupHandler.RestoreBackupUpload)).Methods(http.MethodPost)
		r.HandleFunc("/admin/api/backups/{filename}/download", adminUIHandler.RequireMasterAuth(backupHandler.DownloadBackup)).Methods(http.MethodGet)
		r.HandleFunc("/admin/api/backups/{filename}/restore", adminUIHandler.RequireMasterAuth(backupHandler.RestoreBackup)).Methods(http.MethodPost)
		r.HandleFunc("/admin/api/backups/{filename}", adminUIHandler.RequireMasterAuth(backupHandler.DeleteBackup)).Methods(http.MethodDelete)
		r.HandleFunc("/api/admin/export", adminUIHandler.RequireMasterAuth(backupHandler.ExportData)).Methods(http.MethodGet)
		r.HandleFunc("/api/admin/import", adminUIHandler.RequireMasterAuth(backupHandler.ImportData)).Methods(http.MethodPost)
		fmt.Println("💾 Backup management available at /admin/backup")
	}

	// Prewarm service for pre-resolving continue watching items
	prewarmService := prewarm.NewService(cfgManager, settings.Cache.Directory)
	if store != nil {
		prewarmService.SetDataStore(store)
	}
	prewarmService.SetHistoryService(historyService)
	prewarmService.SetMovieInfoProvider(metadataService)
	prewarmService.SetUsersService(userService)
	prewarmService.SetShelfProvider(startupHandler)
	prewarmService.SetClientsService(clientsService)
	prewarmService.SetPrequeueStore(prequeueHandler.GetStore())
	prewarmService.SetDebridStreaming(debridStreamingProvider)
	prewarmService.SetWorkerFunc(prequeueHandler.RunWorkerSync)
	prewarmService.SetScopedWorkerFunc(prequeueHandler.RunWorkerSyncScoped)
	prewarmService.SetScopeKeyFunc(prequeueHandler.PrequeueSettingsScopeKey)
	schedulerService.SetPrewarmService(prewarmService)
	prequeueHandler.SetPrewarmService(prewarmService)
	if videoHandler != nil {
		videoHandler.SetPrewarmService(prewarmService)
	}

	// Admin prequeue viewer endpoint
	prequeueAdminHandler := handlers.NewAdminHandler(videoHandler.GetHLSManager())
	prequeueAdminHandler.SetUserService(userService)
	prequeueAdminHandler.SetPrequeueStore(prequeueHandler.GetStore())
	r.HandleFunc("/admin/api/prequeue", adminUIHandler.RequireMasterAuth(prequeueAdminHandler.GetPrequeueEntries)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/prequeue", adminUIHandler.RequireMasterAuth(prequeueAdminHandler.ClearAllPrequeueEntries)).Methods(http.MethodDelete)
	r.HandleFunc("/admin/api/prequeue/{prequeueID}", adminUIHandler.RequireMasterAuth(prequeueAdminHandler.ClearPrequeueEntry)).Methods(http.MethodDelete)

	// Connections dashboard (admin-only)
	r.HandleFunc("/admin/connections", adminUIHandler.RequireMasterAuth(adminUIHandler.ConnectionsPage)).Methods(http.MethodGet)

	// Performance monitoring (admin-only)
	r.HandleFunc("/admin/performance", adminUIHandler.RequireMasterAuth(adminUIHandler.PerformancePage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/logs", adminUIHandler.RequireAuth(adminUIHandler.LogsPage)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/logs", adminUIHandler.RequireAuth(adminUIHandler.GetLogs)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/logs/package", adminUIHandler.RequireAuth(adminUIHandler.SubmitLogsPackage)).Methods(http.MethodPost)
	r.HandleFunc("/admin/api/performance", adminUIHandler.RequireMasterAuth(adminUIHandler.GetPerformanceMetrics)).Methods(http.MethodGet)
	r.HandleFunc("/admin/api/performance/sse", adminUIHandler.RequireMasterAuth(adminUIHandler.GetPerformanceSSE)).Methods(http.MethodGet)

	fmt.Println("📊 Admin dashboard available at /admin")

	// Register account UI routes (for regular/non-master accounts)
	accountUIHandler := handlers.NewAccountUIHandler(accountsService, sessionsService, userService, userSettingsService, videoHandler.GetHLSManager(), cfgManager, traktClient)

	// Account login/logout routes (no auth required)
	r.HandleFunc("/account/login", accountUIHandler.LoginPage).Methods(http.MethodGet)
	r.HandleFunc("/account/login", api.RateLimitHandlerFunc(adminLoginLimiter, accountUIHandler.LoginSubmit)).Methods(http.MethodPost)
	r.HandleFunc("/account/logout", accountUIHandler.Logout).Methods(http.MethodGet, http.MethodPost)

	log.Printf("[startup] phase=admin-routes duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	// Protected account routes - Pages (use adminUIHandler with unified templates)
	r.HandleFunc("/account", adminUIHandler.RequireAuth(adminUIHandler.StatusPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/status", adminUIHandler.RequireAuth(adminUIHandler.StatusPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/settings", adminUIHandler.RequireAuth(adminUIHandler.SettingsPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/history", adminUIHandler.RequireAuth(adminUIHandler.HistoryPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/jellyfin-devices", adminUIHandler.RequireAuth(adminUIHandler.JellyfinDevicesPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/jellyfin-devices", adminUIHandler.RequireAuth(adminUIHandler.GetJellyfinDevices)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/jellyfin-devices/{deviceID}", adminUIHandler.RequireAuth(adminUIHandler.RevokeJellyfinDevice)).Methods(http.MethodDelete)
	r.HandleFunc("/account/tools", adminUIHandler.RequireAuth(adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/tasks", adminUIHandler.RequireAuth(adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/integrations", adminUIHandler.RequireAuth(adminUIHandler.ToolsPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/tools/share-links", adminUIHandler.RequireAuth(adminUIHandler.ShareLinksPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/recordings", adminUIHandler.RequireAuth(adminUIHandler.RecordingsPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/playback", adminUIHandler.RequireAuth(adminUIHandler.PlaybackPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/library", adminUIHandler.RequireAuth(adminUIHandler.LibraryPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/accounts", adminUIHandler.RequireAuth(adminUIHandler.AccountsPage)).Methods(http.MethodGet) // Shows as "Profiles" for non-admin
	r.HandleFunc("/account/notifications", adminUIHandler.RequireAuth(adminUIHandler.NotificationsPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/kids-settings", adminUIHandler.RequireAuth(adminUIHandler.KidsSettingsPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/schedule", adminUIHandler.RequireAuth(adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/calendar", adminUIHandler.RequireAuth(adminUIHandler.CalendarPage)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/schedule", adminUIHandler.RequireAuth(adminUIHandler.GetCalendarData)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/calendar", adminUIHandler.RequireAuth(adminUIHandler.GetCalendarData)).Methods(http.MethodGet)

	// Protected account routes - Status APIs
	r.HandleFunc("/account/api/status", adminUIHandler.RequireAuth(adminUIHandler.GetStatus)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/streams", adminUIHandler.RequireAuth(adminUIHandler.GetStreams)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/streams/sse", adminUIHandler.RequireAuth(adminUIHandler.GetStreamsSSE)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/streams/{streamID}/terminate", adminUIHandler.RequireAuth(adminUIHandler.TerminateStream)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/dashboard/stats", adminUIHandler.RequireAuth(adminUIHandler.GetDashboardStats)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/epg/now", adminUIHandler.RequireAuth(epgHandler.GetNowPlaying)).Methods(http.MethodGet, http.MethodPost)
	r.HandleFunc("/account/api/live/epg/schedule", adminUIHandler.RequireAuth(epgHandler.GetSchedule)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/epg/schedule/batch", adminUIHandler.RequireAuth(epgHandler.GetScheduleMultiple)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/recordings", adminUIHandler.RequireAuth(recordingsHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/recording-rules", adminUIHandler.RequireAuth(recordingsHandler.ListRules)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/recording-rules", adminUIHandler.RequireAuth(recordingsHandler.CreateRule)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/live/recording-rules/{ruleID}", adminUIHandler.RequireAuth(recordingsHandler.UpdateRule)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/live/recording-rules/{ruleID}", adminUIHandler.RequireAuth(recordingsHandler.DeleteRule)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/live/recording-settings", adminUIHandler.RequireAuth(recordingsHandler.GetSettings)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/recording-settings", adminUIHandler.RequireAuth(recordingsHandler.UpdateSettings)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/live/recordings/epg", adminUIHandler.RequireAuth(recordingsHandler.CreateEPG)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/live/recordings/time-block", adminUIHandler.RequireAuth(recordingsHandler.CreateTimeBlock)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/live/recordings/{recordingID}", adminUIHandler.RequireAuth(recordingsHandler.Get)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/recordings/{recordingID}", adminUIHandler.RequireAuth(recordingsHandler.Delete)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/live/recordings/{recordingID}", adminUIHandler.RequireAuth(recordingsHandler.UpdatePadding)).Methods(http.MethodPatch)
	r.HandleFunc("/account/api/live/recordings/{recordingID}/stream", adminUIHandler.RequireAuth(recordingsHandler.Stream)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/live/recordings/{recordingID}/cancel", adminUIHandler.RequireAuth(recordingsHandler.Cancel)).Methods(http.MethodPost)

	// Protected account routes - Playback UI APIs (session-auth aliases for existing API handlers)
	r.HandleFunc("/account/api/search", adminUIHandler.RequireAuth(metadataHandler.Search)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/metadata/series/details", adminUIHandler.RequireAuth(metadataHandler.SeriesDetails)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/metadata/movie/details", adminUIHandler.RequireAuth(metadataHandler.MovieDetails)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/users/{userID}/details-shell", adminUIHandler.RequireAuth(detailsBundleHandler.GetDetailsShell)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/users/{userID}/details-bundle", adminUIHandler.RequireAuth(detailsBundleHandler.GetDetailsBundle)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/indexers/search", adminUIHandler.RequireAuth(indexerHandler.Search)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/playback/resolve", adminUIHandler.RequireAuth(playbackHandler.Resolve)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/playback/strm", adminUIHandler.RequireAuth(adminUIHandler.DownloadSTRM)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/share/create", adminUIHandler.RequireAuth(shareHandler.Create)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/share/links", adminUIHandler.RequireAuth(shareHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/share/links/active", adminUIHandler.RequireAuth(shareHandler.SetActive)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/share/links", adminUIHandler.RequireAuth(shareHandler.Delete)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/debug/log", adminUIHandler.RequireAuth(adminUIHandler.CaptureDebugLog)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/account/api/video/metadata", adminUIHandler.RequireAuth(videoHandler.ProbeVideo)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/start", adminUIHandler.RequireAuth(videoHandler.StartHLSSession)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/live-direct/{ticket}/stream.ts", adminUIHandler.RequireAuth(videoHandler.ServeLiveDirect)).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/account/api/video/hls/{sessionID}/master.m3u8", adminUIHandler.RequireAuth(videoHandler.ServeHLSMasterPlaylist)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/stream.m3u8", adminUIHandler.RequireAuth(videoHandler.ServeHLSPlaylist)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/subtitle-{track}.m3u8", adminUIHandler.RequireAuth(videoHandler.ServeHLSSubtitlePlaylist)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/subtitles-{track}.vtt", adminUIHandler.RequireAuth(videoHandler.ServeHLSSubtitleTrack)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/subtitles.vtt", adminUIHandler.RequireAuth(videoHandler.ServeHLSSubtitles)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/captions.srt", adminUIHandler.RequireAuth(videoHandler.ServeHLSLiveCaptions)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/cc-status", adminUIHandler.RequireAuth(videoHandler.GetHLSLiveCCStatus)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/keepalive", adminUIHandler.RequireAuth(videoHandler.KeepAliveHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/live-encode", adminUIHandler.RequireAuth(videoHandler.ForceLiveEncodeHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/stop", adminUIHandler.RequireAuth(videoHandler.StopHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/status", adminUIHandler.RequireAuth(videoHandler.GetHLSSessionStatus)).Methods(http.MethodGet, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/seek", adminUIHandler.RequireAuth(videoHandler.SeekHLSSession)).Methods(http.MethodPost, http.MethodOptions)
	r.HandleFunc("/account/api/video/hls/{sessionID}/{segment}", adminUIHandler.RequireAuth(videoHandler.ServeHLSSegment)).Methods(http.MethodGet, http.MethodOptions)

	// Protected account routes - Profile APIs
	r.HandleFunc("/account/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.GetProfiles)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/profiles/{userID}/custom-lists", adminUIHandler.RequireAuth(adminUIHandler.ProfileCustomLists(customListsHandler))).Methods(http.MethodGet)
	r.HandleFunc("/account/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.CreateProfile)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.RenameProfile)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/profiles", adminUIHandler.RequireAuth(adminUIHandler.DeleteProfile)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/profiles/color", adminUIHandler.RequireAuth(adminUIHandler.SetProfileColor)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/profiles/icon", adminUIHandler.RequireAuth(adminUIHandler.SetProfileIcon)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/profiles/icon", adminUIHandler.RequireAuth(adminUIHandler.ClearProfileIcon)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/profiles/icon", adminUIHandler.RequireAuth(adminUIHandler.ServeProfileIcon)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/profiles/icon/upload", adminUIHandler.RequireAuth(adminUIHandler.UploadProfileIcon)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/profiles/pin", adminUIHandler.RequireAuth(adminUIHandler.SetProfilePin)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/profiles/pin", adminUIHandler.RequireAuth(adminUIHandler.ClearProfilePin)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/profiles/kids", adminUIHandler.RequireAuth(adminUIHandler.SetKidsProfile)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/profiles/activity-privacy", adminUIHandler.RequireAuth(adminUIHandler.SetProfileActivityPrivacy)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetUserAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/accounts", adminUIHandler.RequireAuth(adminUIHandler.RenameUserAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/account/api/accounts/password", adminUIHandler.RequireAuth(adminUIHandler.ResetUserAccountPassword)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/scheduled-tasks", adminUIHandler.RequireAuth(scheduledTasksHandler.ListTasks)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/scheduled-tasks", adminUIHandler.RequireAuth(scheduledTasksHandler.CreateTask)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/scheduled-tasks/{taskID}", adminUIHandler.RequireAuth(scheduledTasksHandler.UpdateTask)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/scheduled-tasks/{taskID}", adminUIHandler.RequireAuth(scheduledTasksHandler.DeleteTask)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/scheduled-tasks/{taskID}/run", adminUIHandler.RequireAuth(scheduledTasksHandler.RunTaskNow)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/scheduled-tasks/{taskID}/toggle", adminUIHandler.RequireAuth(scheduledTasksHandler.ToggleTask)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/plex/accounts", adminUIHandler.RequireAuth(plexAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/plex/accounts", adminUIHandler.RequireAuth(plexAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/plex/accounts/{accountID}", adminUIHandler.RequireAuth(plexAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/plex/accounts/{accountID}/pin", adminUIHandler.RequireAuth(plexAccountsHandler.CreatePIN)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/plex/accounts/{accountID}/pin/{pinID}", adminUIHandler.RequireAuth(plexAccountsHandler.CheckPIN)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/plex/accounts/{accountID}/disconnect", adminUIHandler.RequireAuth(plexAccountsHandler.Disconnect)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/trakt/accounts", adminUIHandler.RequireAuth(traktAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/trakt/accounts", adminUIHandler.RequireAuth(traktAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/trakt/accounts/{accountID}", adminUIHandler.RequireAuth(traktAccountsHandler.GetAccount)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/trakt/accounts/{accountID}", adminUIHandler.RequireAuth(traktAccountsHandler.UpdateAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/account/api/trakt/accounts/{accountID}", adminUIHandler.RequireAuth(traktAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/trakt/accounts/{accountID}/auth/start", adminUIHandler.RequireAuth(traktAccountsHandler.StartAuth)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/trakt/accounts/{accountID}/auth/check/{deviceCode}", adminUIHandler.RequireAuth(traktAccountsHandler.CheckAuth)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/trakt/accounts/{accountID}/disconnect", adminUIHandler.RequireAuth(traktAccountsHandler.Disconnect)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/users/{userID}/trakt", adminUIHandler.RequireAuth(usersHandler.SetTraktAccount)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/trakt", adminUIHandler.RequireAuth(usersHandler.ClearTraktAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/users/{userID}/plex", adminUIHandler.RequireAuth(usersHandler.SetPlexAccount)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/plex", adminUIHandler.RequireAuth(usersHandler.ClearPlexAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/mdblist/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetMDBListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/mdblist/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreateMDBListAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/mdblist/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateMDBListAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/account/api/mdblist/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteMDBListAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/publicmetadb/accounts", adminUIHandler.RequireAuth(adminUIHandler.ListPublicMetaDBAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/publicmetadb/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreatePublicMetaDBAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/publicmetadb/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeletePublicMetaDBAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/publicmetadb/accounts/{accountID}/lists", adminUIHandler.RequireAuth(adminUIHandler.PublicMetaDBLists)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/simkl/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetSimklAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/simkl/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreateSimklAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/simkl/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateSimklAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/account/api/simkl/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteSimklAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/simkl/accounts/{accountID}/auth/start", adminUIHandler.RequireAuth(adminUIHandler.StartSimklAuth)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/simkl/accounts/{accountID}/auth/check/{userCode}", adminUIHandler.RequireAuth(adminUIHandler.CheckSimklAuth)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/simkl/accounts/{accountID}/disconnect", adminUIHandler.RequireAuth(adminUIHandler.DisconnectSimklAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/scrob/accounts", adminUIHandler.RequireAuth(adminUIHandler.GetScrobAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/scrob/accounts", adminUIHandler.RequireAuth(adminUIHandler.CreateScrobAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/scrob/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateScrobAccount)).Methods(http.MethodPatch)
	r.HandleFunc("/account/api/scrob/accounts/{accountID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteScrobAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/scrob/accounts/{accountID}/test", adminUIHandler.RequireAuth(adminUIHandler.TestScrobAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/jellyfin/accounts", adminUIHandler.RequireAuth(jellyfinAccountsHandler.ListAccounts)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/jellyfin/accounts", adminUIHandler.RequireAuth(jellyfinAccountsHandler.CreateAccount)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/jellyfin/accounts/{accountID}", adminUIHandler.RequireAuth(jellyfinAccountsHandler.DeleteAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/jellyfin/accounts/{accountID}/test", adminUIHandler.RequireAuth(jellyfinAccountsHandler.TestConnection)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/users/{userID}/mdblist", adminUIHandler.RequireAuth(usersHandler.SetMdblistAccount)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/mdblist", adminUIHandler.RequireAuth(usersHandler.ClearMdblistAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/users/{userID}/simkl", adminUIHandler.RequireAuth(usersHandler.SetSimklAccount)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/simkl", adminUIHandler.RequireAuth(usersHandler.ClearSimklAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/users/{userID}/scrob", adminUIHandler.RequireAuth(usersHandler.SetScrobAccount)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/scrob", adminUIHandler.RequireAuth(usersHandler.ClearScrobAccount)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/notifications", adminUIHandler.RequireAuth(adminUIHandler.ListNotificationChannels)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/notifications", adminUIHandler.RequireAuth(adminUIHandler.SaveNotificationChannel)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/notifications", adminUIHandler.RequireAuth(adminUIHandler.DeleteNotificationChannel)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/notifications/test", adminUIHandler.RequireAuth(adminUIHandler.TestNotificationChannel)).Methods(http.MethodPost)
	// Content discovery endpoints (for account kids-settings preview)
	r.HandleFunc("/account/api/discover/new", adminUIHandler.RequireAuth(metadataHandler.DiscoverNew)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/lists/custom", adminUIHandler.RequireAuth(metadataHandler.CustomList)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/lists/trakt", adminUIHandler.RequireAuth(metadataHandler.TraktList)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/lists/publicmetadb", adminUIHandler.RequireAuth(metadataHandler.PublicMetaDBList)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/lists/simkl", adminUIHandler.RequireAuth(metadataHandler.SimklList)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/lists/letterboxd", adminUIHandler.RequireAuth(metadataHandler.LetterboxdList)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/lists/letterboxd/sources", adminUIHandler.RequireAuth(metadataHandler.LetterboxdSources)).Methods(http.MethodGet)
	// Kids profile settings endpoints (for account kids-settings page)
	r.HandleFunc("/account/api/users/{userID}/kids/mode", adminUIHandler.RequireAuth(usersHandler.SetKidsMode)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/kids/rating", adminUIHandler.RequireAuth(usersHandler.SetKidsMaxRating)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/kids/rating/movie", adminUIHandler.RequireAuth(usersHandler.SetKidsMaxMovieRating)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/kids/rating/tv", adminUIHandler.RequireAuth(usersHandler.SetKidsMaxTVRating)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/kids/lists", adminUIHandler.RequireAuth(usersHandler.SetKidsAllowedLists)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/users/{userID}/kids/lists", adminUIHandler.RequireAuth(usersHandler.AddKidsAllowedList)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/users/{userID}/kids/lists", adminUIHandler.RequireAuth(usersHandler.RemoveKidsAllowedList)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/profiles/max-streams", accountUIHandler.RequireAuth(accountUIHandler.GetProfileMaxStreams)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/profiles/max-streams", accountUIHandler.RequireAuth(accountUIHandler.SetProfileMaxStreams)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/profiles/mdblist", accountUIHandler.RequireAuth(accountUIHandler.SetProfileMdblist)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/profiles/mdblist", accountUIHandler.RequireAuth(accountUIHandler.ClearProfileMdblist)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/password", accountUIHandler.RequireAuth(accountUIHandler.ChangePassword)).Methods(http.MethodPut)

	// Account settings expose the same authenticated Live TV source test as admin settings.
	r.HandleFunc("/account/api/test/live", adminUIHandler.RequireAuth(apiusage.Track("connections.test.live", "Live TV test", "Provider Tests", adminUIHandler.TestLiveTV))).Methods(http.MethodPost)

	// Protected account routes - User Settings API
	r.HandleFunc("/account/api/discovery/presets", adminUIHandler.RequireAuth(settingsHandler.RegionalDiscoveryPresets)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/user-settings", adminUIHandler.RequireAuth(adminUIHandler.GetUserSettings)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/user-settings", adminUIHandler.RequireAuth(adminUIHandler.SaveUserSettings)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/user-settings", adminUIHandler.RequireAuth(adminUIHandler.ResetUserSettings)).Methods(http.MethodDelete)

	// Protected account routes - Client device management (same handlers as admin)
	r.HandleFunc("/account/api/clients", adminUIHandler.RequireAuth(clientsHandler.List)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/clients/{clientID}", adminUIHandler.RequireAuth(clientsHandler.Get)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/clients/{clientID}", adminUIHandler.RequireAuth(clientsHandler.Update)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/clients/{clientID}/settings", adminUIHandler.RequireAuth(clientsHandler.GetSettings)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/clients/{clientID}/settings", adminUIHandler.RequireAuth(clientsHandler.UpdateSettings)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/clients/{clientID}/settings", adminUIHandler.RequireAuth(clientsHandler.ResetSettings)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/clients/{clientID}/ping", adminUIHandler.RequireAuth(clientsHandler.Ping)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/clients/{clientID}/reassign", adminUIHandler.RequireAuth(clientsHandler.Reassign)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/clients/{clientID}", adminUIHandler.RequireAuth(clientsHandler.Delete)).Methods(http.MethodDelete)

	// Protected account routes - History API
	r.HandleFunc("/account/api/history/watched", adminUIHandler.RequireAuth(adminUIHandler.GetWatchHistory)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/history/continue", adminUIHandler.RequireAuth(adminUIHandler.GetContinueWatching)).Methods(http.MethodGet)

	// Protected account routes - media libraries
	r.HandleFunc("/account/api/library/libraries", adminUIHandler.RequireAuth(adminUIHandler.ListLocalMediaLibraries)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/libraries", adminUIHandler.RequireAuth(adminUIHandler.CreateLocalMediaLibrary)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/library/libraries/{libraryID}/access", adminUIHandler.RequireMasterAuth(adminUIHandler.SetLibraryAccess)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/library/libraries/{libraryID}", adminUIHandler.RequireAuth(adminUIHandler.UpdateLocalMediaLibrary)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/library/libraries/{libraryID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteLocalMediaLibrary)).Methods(http.MethodDelete)
	r.HandleFunc("/account/api/library/libraries/{libraryID}/scan", adminUIHandler.RequireAuth(adminUIHandler.ScanLocalMediaLibrary)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/library/libraries/{libraryID}/items", adminUIHandler.RequireAuth(adminUIHandler.ListLocalMediaItems)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/libraries/{libraryID}/groups", adminUIHandler.RequireAuth(adminUIHandler.ListLocalMediaGroups)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/items/{itemID}/artwork/{kind}", adminUIHandler.RequireAuth(adminUIHandler.GetRemoteMediaArtwork)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/search", adminUIHandler.RequireAuth(adminUIHandler.SearchLocalMediaMetadata)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/fs", adminUIHandler.RequireAuth(adminUIHandler.BrowseLocalMediaDirectories)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/remote/discover", adminUIHandler.RequireMasterAuth(adminUIHandler.DiscoverRemoteMediaLibraries)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/remote/servers", adminUIHandler.RequireMasterAuth(adminUIHandler.DiscoverRemoteMediaServers)).Methods(http.MethodGet)
	r.HandleFunc("/account/api/library/remote/verify", adminUIHandler.RequireMasterAuth(adminUIHandler.VerifyRemoteMediaServer)).Methods(http.MethodPost)
	r.HandleFunc("/account/api/library/items/{itemID}/match", adminUIHandler.RequireAuth(adminUIHandler.UpdateLocalMediaItemMatch)).Methods(http.MethodPut)
	r.HandleFunc("/account/api/library/items/{itemID}", adminUIHandler.RequireAuth(adminUIHandler.DeleteLocalMediaItem)).Methods(http.MethodDelete)

	fmt.Println("👤 Account management available at /account")
	log.Printf("[startup] phase=account-routes duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()

	// Dedicated browser player handoff backed by the server-side HLS web player.
	webPlaybackHandler := handlers.NewWebPlaybackHandler(userService, sessionsService, settings.Server.BasePath)
	webPlaybackHandler.Branding = settingsHandler
	r.Handle("/watch/playback.html", webPlaybackHandler).Methods(http.MethodGet, http.MethodHead)

	// One-time share link consumption (public, no auth — opening mints a scoped session).
	r.HandleFunc("/share/{token}", shareHandler.Open).Methods(http.MethodGet)
	api.RegisterWatchPartyPageRoutes(r, watchPartyHandler)

	// Retired Expo web export, for local side-by-side comparison only. Registered
	// before /watch/ so its /watch/_expo/ chunk route wins. Not in the
	// image; served only when STRMR_WEB_LEGACY_DIR or a local frontend/dist exists.
	if legacyDir := handlers.ResolveLegacyWebAppDir(); legacyDir != "" {
		legacyHandler := handlers.NewWebAppHandler(legacyDir, "/watch-legacy")
		legacyHandler.Branding = settingsHandler
		legacyHandler.IndexPathRewrite = &handlers.PathRewrite{From: "/watch/", To: "/watch-legacy/"}
		r.Handle("/watch-legacy", legacyHandler).Methods(http.MethodGet, http.MethodHead)
		r.PathPrefix("/watch-legacy/").Handler(legacyHandler).Methods(http.MethodGet, http.MethodHead)
		// The export's JS still requests lazy chunks under /watch/_expo/ (its build-time base).
		r.PathPrefix("/watch/_expo/").Handler(handlers.NewWebAppHandler(legacyDir, "/watch")).Methods(http.MethodGet, http.MethodHead)
		fmt.Printf("🎬 Legacy Expo web app available at /watch-legacy (%s)\n", legacyDir)
	} else {
		r.Handle("/watch-legacy", http.NotFoundHandler())
		r.PathPrefix("/watch-legacy/").Handler(http.NotFoundHandler())
	}

	// Consumer web client built from web/ (STRMR_WEB_APP_DIR, else web/dist).
	webAppHandler := handlers.NewWebAppHandler(handlers.ResolveWebAppDir(), "/watch")
	webAppHandler.Branding = settingsHandler
	r.Handle("/watch", webAppHandler).Methods(http.MethodGet, http.MethodHead)
	r.PathPrefix("/watch/").Handler(webAppHandler).Methods(http.MethodGet, http.MethodHead)
	fmt.Println("🎬 Web app available at /watch")

	// The web client was previewed at /watch-next before the cutover; keep old links working.
	webNextRedirect := handlers.NewWebAppRedirectHandler("/watch-next", "/watch")
	r.Handle("/watch-next", webNextRedirect).Methods(http.MethodGet, http.MethodHead)
	r.PathPrefix("/watch-next/").Handler(webNextRedirect).Methods(http.MethodGet, http.MethodHead)

	fmt.Println("🎬 Web playback handoff available at /watch/playback.html")

	r.HandleFunc("/favicon.ico", settingsHandler.ServeWebIcon).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/apple-touch-icon.png", settingsHandler.ServeAppleTouchIcon).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/apple-touch-icon-precomposed.png", settingsHandler.ServeAppleTouchIcon).Methods(http.MethodGet, http.MethodHead)

	// Redirect root to admin dashboard
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusFound)
	}).Methods(http.MethodGet)

	// Mount WebDAV handler if enabled
	if webdavHandler != nil {
		r.PathPrefix(settings.WebDAV.Prefix + "/").Handler(webdavHandler)
		fmt.Printf("✅ WebDAV mounted at %s\n", settings.WebDAV.Prefix)
	}

	// Remote usenet engine API: lets another mediastorm instance use this
	// backend's built-in usenet engine (env-gated, not an admin setting).
	if engineServer, err := handlers.NewUsenetEngineServer(os.Getenv(handlers.EngineServerKeyEnv), func(ctx context.Context, fileName string, nzb []byte) (string, error) {
		importerSvc := nzbSystem.ImporterService()
		if importerSvc == nil {
			return "", fmt.Errorf("importer service not configured")
		}
		return importerSvc.ProcessNZBImmediatelyWithSource(ctx, fileName, nzb, importer.ResolvedNZBSource{
			Title: strings.TrimSuffix(fileName, ".nzb"),
		})
	}); err != nil {
		log.Printf("[engine-server] disabled: %v", err)
	} else if engineServer != nil {
		if webdavHandler == nil {
			log.Printf("[engine-server] warning: WebDAV is disabled, remote instances cannot stream completed jobs")
		}
		r.Handle("/internal/usenet-engine/api", engineServer).Methods(http.MethodGet, http.MethodPost)
		fmt.Println("✅ Remote usenet engine API enabled at /internal/usenet-engine/api")
	}

	// Jellyfin bridge: a separate listener that lets stock Jellyfin clients
	// sign in with a mediastorm profile, browse and play. It only runs while
	// enabled (admin Integrations page), which starts and stops it live.
	{
		jellyfinBridge.Configure(jellyfinbridge.Deps{
			CacheDir:     settings.Cache.Directory,
			Accounts:     accountsService,
			Users:        userService,
			Sessions:     sessionsService,
			Metadata:     metadataService,
			History:      historyService,
			Watchlist:    watchlistService,
			CustomLists:  customListsService,
			WatchRooms:   bridgeWatchRooms(watchRoomsService),
			EPG:          epgService,
			Calendar:     calendarService,
			SubtitleDone: videoHandler.SubtitleExtractionDone,
			Settings: func() (config.JellyfinBridgeSettings, error) {
				current, err := cfgManager.Load()
				bridge := current.JellyfinBridge
				// For the bridge's switches that inherit the server-wide ones.
				bridge.ServerVideoCopy = current.Transmux.DisableVideoTranscoding
				bridge.ServerAudioCopy = current.Transmux.DisableAudioTranscoding
				bridge.ServerAvoidVideoTranscoding = current.Transmux.AvoidVideoTranscoding
				return bridge, err
			},
			ThumbnailsEnabled:    videoHandler.ThumbnailsEnabled,
			StopRequested:        handlers.GetStreamTracker().ShouldStopPlayback,
			RankingGeneration:    prequeueHandler.GetStore().Generation,
			RecordingFrame:       bridgeRecordingFrame(recordingsService),
			RecordingCommercials: bridgeRecordingCommercials(recordingsService),
			QualityPresetsInUse: func() bool {
				if !qualityPresetService.InUse(context.Background()) {
					return false
				}
				current, err := cfgManager.Load()
				return err != nil || len(current.QualityPresets.PickerPresets) > 0
			},
			ThumbnailFrames: func(streamPath string) ([]jellyfinbridge.ThumbnailFrame, bool) {
				frames, done := videoHandler.ThumbnailFrames(streamPath)
				out := make([]jellyfinbridge.ThumbnailFrame, len(frames))
				for i, f := range frames {
					out[i] = jellyfinbridge.ThumbnailFrame{TimeSec: f.TimeSec, Path: f.Path}
				}
				return out, done
			},
			StreamPlan: func(hlsSessionID string) (jellyfinbridge.StreamPlan, bool) {
				plan, ok := videoHandler.HLSOutputPlan(hlsSessionID)
				return jellyfinbridge.StreamPlan{
					Live:                 plan.Live,
					SourceVideoCodec:     plan.SourceVideoCodec,
					SourcePixFmt:         plan.SourcePixFmt,
					SourceHDR:            plan.SourceHDR,
					SourceDV:             plan.SourceDV,
					SourceAudioCodec:     plan.SourceAudioCodec,
					VideoCodec:           plan.VideoCodec,
					VideoCopied:          plan.VideoCopied,
					Encoder:              plan.Encoder,
					HardwareEncode:       plan.HardwareEncode,
					AudioCodec:           plan.AudioCodec,
					AudioCopied:          plan.AudioCopied,
					AudioChannels:        plan.AudioChannels,
					CompletionPercentage: plan.CompletionPercentage,
					EncodeFPS:            plan.EncodeFPS,
					Container:            plan.Container,
					VideoRange:           plan.VideoRange,
				}, ok
			},
			SourceFailure: handlers.ConfirmedStreamFailure,
			HLSSourceHealth: func(hlsSessionID string) (jellyfinbridge.SourceHealth, bool) {
				health, ok := videoHandler.HLSSourceHealth(hlsSessionID)
				return jellyfinbridge.SourceHealth{
					Completed:              health.Completed,
					FatalError:             health.FatalError,
					ContentFailure:         health.ContentFailure,
					UpstreamStatus:         health.UpstreamStatus,
					RecoveryExhausted:      health.RecoveryExhausted,
					SourceBlockedFor:       health.SourceBlockedFor,
					SegmentTimeouts:        health.SegmentTimeouts,
					LastSegmentTimeout:     health.LastSegmentTimeout,
					PreviousSegmentTimeout: health.PreviousSegmentTimeout,
				}, ok
			},
			MigrationRequested: handlers.GetStreamTracker().ShouldMigratePlayback,
			EPGTimeOffset: func(profileID string) time.Duration {
				offset := 0
				if current, err := cfgManager.Load(); err == nil {
					offset = current.Live.EPG.TimeOffsetMinutes
				}
				if userSettingsService != nil {
					if us, err := userSettingsService.Get(profileID); err == nil && us != nil && us.LiveTV.EPG != nil && us.LiveTV.EPG.TimeOffsetMinutes != nil {
						offset = *us.LiveTV.EPG.TimeOffsetMinutes
					}
				}
				return time.Duration(offset) * time.Minute
			},
			ProfilePinsEnforced: func() bool {
				current, err := cfgManager.Load()
				return err == nil && current.Security.EnforceProfilePins
			},
			PlaybackLanguages:    bridgePlaybackLanguages(cfgManager, userSettingsService),
			SetPlaybackLanguages: bridgeSetPlaybackLanguages(userSettingsService),
			ChannelFavorites:     bridgeChannelFavorites(userSettingsService),
			SetChannelFavorite:   bridgeSetChannelFavorite(userSettingsService),
			Handlers: jellyfinbridge.Handlers{
				Prequeue:          prequeueHandler.Prequeue,
				PrequeueStatus:    prequeueHandler.GetStatus,
				HLSStart:          videoHandler.StartHLSSession,
				LiveHLSStart:      videoHandler.StartLiveHLSSession,
				HLSMaster:         videoHandler.ServeHLSMasterPlaylist,
				HLSPlaylist:       videoHandler.ServeHLSPlaylist,
				HLSSegment:        videoHandler.ServeHLSSegment,
				HLSSubPlaylist:    videoHandler.ServeHLSSubtitlePlaylist,
				HLSSubTrack:       videoHandler.ServeHLSSubtitleTrack,
				HLSKeepAlive:      videoHandler.KeepAliveHLSSession,
				HLSStop:           videoHandler.StopHLSSession,
				Stream:            videoHandler.StreamVideo,
				LiveStream:        liveHandler.StreamChannel,
				SubtitleStart:     videoHandler.StartSubtitleExtract,
				SubtitleServe:     videoHandler.ServeExtractedSubtitles,
				LiveChannels:      liveHandler.GetChannels,
				LiveCatchup:       liveHandler.GetCatchup,
				ImageProxy:        imageHandler.Proxy,
				LocalLibraries:    localMediaHandler.ListLibraries,
				LocalGroups:       localMediaHandler.ListGroups,
				LocalItemPlayback: localMediaHandler.GetPlayback,
				LibraryArtwork:    localMediaHandler.GetArtwork,
				ProbeVideo:        videoHandler.ProbeVideo,
				SkipSegments:      videoHandler.GetIntroSegments,
				ThumbnailsStart:   videoHandler.StartThumbnails,
				IndexerSearch:     indexerHandler.Search,
				PlaybackResolve:   playbackHandler.Resolve,
				PlaybackQueue:     playbackHandler.QueueStatus,
				AdoptMigration:    prequeueHandler.AdoptMigration,
				// Without a recordings service the bridge offers no DVR.
				RecordingsList:      bridgeRecordings(recordingsService, recordingsHandler.List),
				RecordingCreateEPG:  bridgeRecordings(recordingsService, recordingsHandler.CreateEPG),
				RecordingCancel:     bridgeRecordings(recordingsService, recordingsHandler.Cancel),
				RecordingDelete:     bridgeRecordings(recordingsService, recordingsHandler.Delete),
				RecordingRules:      bridgeRecordings(recordingsService, recordingsHandler.ListRules),
				RecordingRuleCreate: bridgeRecordings(recordingsService, recordingsHandler.CreateRule),
				RecordingRuleDelete: bridgeRecordings(recordingsService, recordingsHandler.DeleteRule),
				RecordingRuleUpdate: bridgeRecordings(recordingsService, recordingsHandler.UpdateRule),
				RecordingSettings:   bridgeRecordings(recordingsService, recordingsHandler.GetSettings),
				RecordingStream:     bridgeRecordings(recordingsService, recordingsHandler.Stream),
				QualityPresets:      qualityPresetsHandler.ClientList,
			},

			ManagedWebClient: jellyfinWeb.Dirs,
		}, func() (config.JellyfinBridgeSettings, error) {
			return jellyfinbridge.EnsureServerID(cfgManager, settings.Cache.Directory)
		})
		if settings.JellyfinBridge.Enabled {
			if err := jellyfinBridge.Apply(settings.JellyfinBridge); err == nil {
				fmt.Printf("🪼 Jellyfin bridge listening on port %d\n", jellyfinBridge.Status().Port)
			}
		}
	}

	addr := fmt.Sprintf("%s:%d", settings.Server.Host, settings.Server.Port)
	fmt.Printf("Server starting on %s\n", addr)

	// Log warning if master account has default password
	if accountsService.HasDefaultPassword() {
		fmt.Println("")
		fmt.Println("╔══════════════════════════════════════════════════════════════════════╗")
		fmt.Println("║                      ⚠️  SECURITY WARNING ⚠️                          ║")
		fmt.Println("╠══════════════════════════════════════════════════════════════════════╣")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   The master account 'admin' still has the DEFAULT PASSWORD.        ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   Replace it during the initial sign-in at:                         ║")
		fmt.Println("║     → Admin UI → Login                                              ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("║   Default credentials:  admin / admin                               ║")
		fmt.Println("║                                                                      ║")
		fmt.Println("╚══════════════════════════════════════════════════════════════════════╝")
		fmt.Println("")
	}

	// Wrap handler with base path prefix stripping if configured
	var handler http.Handler = r
	if settings.Server.BasePath != "" {
		handler = utils.BasePathHandler(settings.Server.BasePath, r)
		fmt.Printf("📁 Base path prefix: %s (requests to %s/* will be routed normally)\n", settings.Server.BasePath, settings.Server.BasePath)
	}

	// Create HTTP server with timeouts
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0, // No write timeout for streaming
		IdleTimeout:       120 * time.Second,
	}

	// Setup graceful shutdown
	shutdownChan := make(chan os.Signal, 1)
	signal.Notify(shutdownChan, shutdownSignals()...)
	defer signal.Stop(shutdownChan)
	shutdownDone := make(chan struct{})

	// Start background cache manager to warm trending data and custom lists
	// on startup and refresh periodically (every 2 hours)
	metadataService.SetCustomListInfoProvider(func() []metadata.CustomListInfo {
		seen := make(map[string]bool)
		var infos []metadata.CustomListInfo

		addList := func(u, name string) {
			u = strings.TrimSpace(u)
			// Internal personal-list shelves resolve through display-list and must
			// not enter the external MDBList cache warmer.
			if u != "" && !strings.HasPrefix(u, "mediastorm:") && !seen[u] {
				seen[u] = true
				infos = append(infos, metadata.CustomListInfo{URL: u, Name: name})
			}
		}

		// Global shelves
		if globalCfg, err := cfgManager.Load(); err == nil {
			for _, shelf := range globalCfg.HomeShelves.Shelves {
				if shelf.Type == "mdblist" && shelf.Enabled {
					addList(shelf.ListURL, shelf.Name)
				}
			}
		}

		// Per-user shelves
		for userID := range userSettingsService.GetUsersWithOverrides() {
			if us, err := userSettingsService.Get(userID); err == nil && us != nil {
				for _, shelf := range us.HomeShelves.Shelves {
					if shelf.Type == "mdblist" && shelf.Enabled {
						addList(shelf.ListURL, shelf.Name)
					}
				}
			}
		}

		return infos
	})
	metadataService.SetRegionalDiscoveryProvider(func() []metadata.RegionalDiscoveryWarmShelf {
		var result []metadata.RegionalDiscoveryWarmShelf
		global, err := cfgManager.Load()
		if err != nil {
			return nil
		}
		add := func(id string, enabled bool, sourceType, sourceID, mediaType, query, sort, language string) {
			if !enabled || (!strings.HasPrefix(id, "regional-") && !metadata.IsCountryChartQuery(query)) {
				return
			}
			result = append(result, metadata.RegionalDiscoveryWarmShelf{Language: language, Options: metadata.TMDBListOptions{SourceType: sourceType, SourceID: sourceID, MediaType: mediaType, DiscoverQuery: query, Sort: sort}})
		}
		addViews := func(views map[string]config.HomeViewSettings, language string) {
			for _, view := range views {
				if view.Deleted || view.Shelves == nil {
					continue
				}
				for _, shelf := range *view.Shelves {
					if shelf.Type == "tmdb" {
						add(shelf.ID, shelf.Enabled, shelf.TMDBSourceType, shelf.TMDBSourceID, shelf.TMDBMediaType, shelf.TMDBDiscoverQuery, shelf.Sort, language)
					}
				}
			}
		}
		language := global.Metadata.EffectivePrimaryLanguage()
		for _, shelf := range global.HomeShelves.Shelves {
			if shelf.Type == "tmdb" {
				add(shelf.ID, shelf.Enabled, shelf.TMDBSourceType, shelf.TMDBSourceID, shelf.TMDBMediaType, shelf.TMDBDiscoverQuery, shelf.Sort, language)
			}
		}
		addViews(global.HomeShelves.Views, language)
		for id := range userSettingsService.GetUsersWithOverrides() {
			preferences, err := userSettingsService.Get(id)
			if err != nil || preferences == nil {
				continue
			}
			profileLanguage := preferences.Metadata.PrimaryLanguage
			if profileLanguage == "" {
				profileLanguage = language
			}
			addViews(preferences.HomeShelves.Views, profileLanguage)
			for _, shelf := range preferences.HomeShelves.Shelves {
				if shelf.Type == "tmdb" {
					add(shelf.ID, shelf.Enabled, shelf.TMDBSourceType, shelf.TMDBSourceID, shelf.TMDBMediaType, shelf.TMDBDiscoverQuery, shelf.Sort, profileLanguage)
				}
			}
		}
		return result
	})
	metadataService.SetRatingItemsProvider(func() []metadata.RatingItem {
		seen := make(map[string]bool)
		var items []metadata.RatingItem

		add := func(imdbID, mediaType string) {
			if imdbID == "" || seen[imdbID] {
				return
			}
			seen[imdbID] = true
			items = append(items, metadata.RatingItem{ImdbID: imdbID, MediaType: mediaType})
		}

		for _, user := range userService.ListAll() {
			// Watchlist
			if wl, err := watchlistService.List(user.ID); err == nil {
				for _, item := range wl {
					add(item.ExternalIDs["imdb"], item.MediaType)
				}
			}

			// Continue watching / playback progress
			if pp, err := historyService.ListPlaybackProgress(user.ID); err == nil {
				for _, p := range pp {
					add(p.ExternalIDs["imdb"], p.MediaType)
				}
			}

			// User custom lists
			if lists, err := customListsService.ListLists(user.ID); err == nil {
				for _, list := range lists {
					if listItems, err := customListsService.ListItems(user.ID, list.ID); err == nil {
						for _, item := range listItems {
							add(item.ExternalIDs["imdb"], item.MediaType)
						}
					}
				}
			}
		}

		return items
	})

	if strings.EqualFold(strings.TrimSpace(os.Getenv("STRMR_RUNTIME_LOGS")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("STRMR_RUNTIME_LOGS")), "true") {
		// Start periodic runtime stats logger for memory/crash correlation.
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-shutdownDone:
					return
				case <-ticker.C:
					var m runtime.MemStats
					runtime.ReadMemStats(&m)
					poolStats := videoHandler.GetStreamPoolStats()
					usenetReaders, usenetSegments, usenetEstMB := internalusenet.GlobalReaderStats()
					log.Printf("[runtime] goroutines=%d heap_alloc=%dMB heap_sys=%dMB heap_inuse=%dMB stack_inuse=%dMB num_gc=%d "+
						"pool_slots=%d pool_active=%d pool_buffer=%dMB "+
						"usenet_readers=%d usenet_segments=%d usenet_est_mb=%d",
						runtime.NumGoroutine(),
						m.HeapAlloc/1024/1024,
						m.HeapSys/1024/1024,
						m.HeapInuse/1024/1024,
						m.StackInuse/1024/1024,
						m.NumGC,
						poolStats.TotalSlots,
						poolStats.ActiveSlots,
						poolStats.TotalBufferMB,
						usenetReaders,
						usenetSegments,
						usenetEstMB,
					)
				}
			}
		}()
	}

	log.Printf("[startup] phase=route-and-background-wiring duration=%s", time.Since(startupPhaseStarted))
	startupPhaseStarted = time.Now()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("Server error: %v", err)
	}
	log.Printf("[startup] phase=listener-bind duration=%s", time.Since(startupPhaseStarted))
	if remoteAccessService != nil {
		go superviseRemoteAccess(remoteAccessService)
	}
	var lanAdvertiser *landiscovery.Advertiser
	if settings.Server.LANDiscoveryEnabled {
		lanAdvertiser = landiscovery.Start(landiscovery.Config{
			Name:     settings.Server.LANDiscoveryName,
			Port:     settings.Server.Port,
			Version:  handlers.GetBackendVersion(),
			BasePath: settings.Server.BasePath,
		})
		if lanAdvertiser.Active() && remoteAccessService != nil {
			go publishLANDiscoveryServerID(lanAdvertiser, remoteAccessService, shutdownDone)
		}
	} else {
		log.Printf("[lan-discovery] mDNS advertising disabled by settings (server.lanDiscoveryEnabled=false)")
	}

	// Start server in goroutine
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()
	log.Printf("Server listening on %s", addr)
	log.Printf("[startup] phase=ready total=%s", time.Since(startupStarted))
	startupNotificationCtx, startupNotificationCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := notificationService.NotifySystem(startupNotificationCtx, models.NotificationEventSystemStartup); err != nil {
		log.Printf("[notifications] startup delivery failed: %v", err)
	}
	startupNotificationCancel()

	// Start expensive restore/sync/warmup work after the socket is accepting
	// connections so restart health checks are not blocked by external probes.
	go func() {
		prequeueRestoreCtx, prequeueRestoreCancel := context.WithTimeout(context.Background(), 45*time.Second)
		if err := prequeueHandler.GetStore().RestorePersisted(prequeueRestoreCtx); err != nil {
			log.Printf("[prequeue] Warning: persisted restore failed: %v", err)
		}
		prequeueRestoreCancel()

		// Restore magnet links after persisted entries have been loaded so stale
		// torrents can be re-added after a server restart.
		for _, m := range prequeueHandler.GetStore().RestoredMagnets() {
			debrid.RegisterMagnet(m.Provider, m.TorrentID, m.MagnetLink)
		}
		prequeueHandler.GetStore().CleanupExpiredPersisted(context.Background())

		prewarmService.RestorePrequeueEntries()

		// Start scheduler service for background tasks. Its immediate task check
		// may trigger Trakt/Plex/etc. syncs, so keep it behind the listener.
		if err := schedulerService.Start(context.Background()); err != nil {
			log.Printf("Warning: failed to start scheduler service: %v", err)
		}
		if recordingsService != nil {
			if err := recordingsService.Start(context.Background()); err != nil {
				log.Printf("Warning: failed to start recordings service: %v", err)
			}
		}

		// Start prewarm URL refresh and cache warmers after initial restore.
		prewarmService.Start(context.Background())
		metadataService.StartBackgroundCacheManager(2 * time.Hour)
		metadataService.StartBackgroundTopTenWorker(time.Hour)
		calendarService.StartBackgroundRefresh(4 * time.Hour)
	}()

	// Wait for shutdown signal
	<-shutdownChan
	close(shutdownDone)
	log.Println("🛑 Shutdown signal received, cleaning up...")
	lanAdvertiser.Shutdown()

	// Create shutdown context with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	shutdownNotificationCtx, shutdownNotificationCancel := context.WithTimeout(shutdownCtx, 10*time.Second)
	if err := notificationService.NotifySystem(shutdownNotificationCtx, models.NotificationEventSystemShutdown); err != nil {
		log.Printf("[notifications] shutdown delivery failed: %v", err)
	}
	shutdownNotificationCancel()

	// Stop background cache manager
	metadataService.StopBackgroundCacheManager()
	metadataService.StopBackgroundTopTenWorker()
	prewarmService.Stop()

	// Stop scheduler service
	log.Println("🧹 Stopping scheduler service...")
	if err := schedulerService.Stop(shutdownCtx); err != nil {
		log.Printf("Scheduler shutdown error: %v", err)
	}
	if recordingsService != nil {
		log.Println("🧹 Stopping recordings service...")
		if err := recordingsService.Stop(shutdownCtx); err != nil {
			log.Printf("Recordings shutdown error: %v", err)
		}
	}

	// Stop calendar service background refresh
	calendarService.Stop()

	// Stop NZB system workers first to cancel background processing
	log.Println("🧹 Stopping NZB system workers...")
	if err := nzbSystem.StopService(shutdownCtx); err != nil {
		log.Printf("NZB system shutdown error: %v", err)
	}

	if jellyfinBridge.Status().Running {
		log.Println("🧹 Stopping Jellyfin bridge...")
		jellyfinBridge.Shutdown(shutdownCtx)
	}

	// Cleanup video handler (includes HLS manager shutdown)
	if videoHandler != nil {
		log.Println("🧹 Cleaning up video handler...")
		videoHandler.Shutdown()
	}

	// Shutdown HTTP server gracefully
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	log.Println("✅ Shutdown complete")
}

// publishLANDiscoveryServerID adds the remote-access identity to the mDNS TXT
// record once the Iroh host has started (it may start after the listener).
func publishLANDiscoveryServerID(advertiser *landiscovery.Advertiser, service *remoteaccess.Service, done <-chan struct{}) {
	publish := func() {
		if id, err := service.PublicIdentity(); err == nil && id != "" {
			advertiser.SetServerID(id)
		}
	}
	publish()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			publish()
		}
	}
}

func superviseRemoteAccess(service *remoteaccess.Service) {
	if service == nil {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		summary, err := service.Supervise(ctx)
		if err != nil {
			log.Printf("[remote-access] supervise failed: %v", err)
			return
		}
		if summary.Started || summary.Stopped || summary.Updated > 0 {
			log.Printf("[remote-access] supervise active=%d started=%t stopped=%t updated=%d", summary.Active, summary.Started, summary.Stopped, summary.Updated)
		}
	}
	run()
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		run()
	}
}

type countingWriter struct {
	total int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	cw.total += int64(len(p))
	return len(p), nil
}

func clearLegacyAppearanceOverridesOnce(cacheDir string, userSettingsService *user_settings.Service, clientSettingsService *client_settings.Service) {
	markerPath := filepath.Join(cacheDir, ".appearance-overrides-cleared-v1")
	if _, err := os.Stat(markerPath); err == nil {
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("[appearance-migration] warning: could not read migration marker: %v", err)
		return
	}

	profileCount, err := userSettingsService.ClearAppearanceOverrides()
	if err != nil {
		log.Printf("[appearance-migration] warning: failed to clear profile appearance overrides: %v", err)
		return
	}
	clientCount, err := clientSettingsService.ClearAppearanceOverrides()
	if err != nil {
		log.Printf("[appearance-migration] warning: failed to clear client appearance overrides: %v", err)
		return
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		log.Printf("[appearance-migration] warning: failed to create cache dir for marker: %v", err)
		return
	}
	if err := os.WriteFile(markerPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
		log.Printf("[appearance-migration] warning: failed to write migration marker: %v", err)
		return
	}

	log.Printf("[appearance-migration] cleared legacy appearance overrides: profiles=%d clients=%d", profileCount, clientCount)
}

func warmUpUsenetArticle(ctx context.Context, manager pool.Manager, messageID string, groups []string) error {
	slog.Info("startup NNTP warmup begin",
		"article_id", messageID,
		"groups", groups,
	)

	cp, err := manager.GetPool()
	if err != nil {
		return fmt.Errorf("get pool: %w", err)
	}

	cw := &countingWriter{}
	writer := io.Writer(cw)

	start := time.Now()
	bytes, err := cp.Body(ctx, messageID, writer, groups)
	duration := time.Since(start)

	if err != nil {
		slog.Warn("startup NNTP warmup error",
			"article_id", messageID,
			"bytes", bytes,
			"counted", cw.total,
			"duration", duration,
			"error", err,
		)
		return err
	}

	slog.Info("startup NNTP warmup complete",
		"article_id", messageID,
		"bytes", bytes,
		"counted", cw.total,
		"duration", duration,
	)

	return nil
}

// jellyfinBridgeController adapts the bridge controller to the admin API.
type jellyfinBridgeController struct{ c *jellyfinbridge.Controller }

func (a jellyfinBridgeController) Apply(cfg config.JellyfinBridgeSettings) error {
	return a.c.Apply(cfg)
}

func (a jellyfinBridgeController) Status() handlers.JellyfinBridgeStatus {
	st := a.c.Status()
	return handlers.JellyfinBridgeStatus{Running: st.Running, Port: st.Port, ServerID: st.ServerID, Error: st.Error}
}

// bridgeWatchRooms hands the watch rooms to the Jellyfin bridge (SyncPlay)
// only when they exist: a nil *Service in the interface would look set.
func bridgeWatchRooms(service *watchrooms.Service) jellyfinbridge.WatchRoomService {
	if service == nil {
		return nil
	}
	return service
}

// bridgeRecordingCommercials gives the Jellyfin bridge comskip's commercial
// breaks when recording is available.
func bridgeRecordingCommercials(service *recordings.Service) func(string) []models.CommercialBreak {
	if service == nil {
		return nil
	}
	return service.Commercials
}

// bridgeRecordingFrame gives the Jellyfin bridge stills from recordings when
// recording is available.
func bridgeRecordingFrame(service *recordings.Service) func(context.Context, string, int) ([]byte, error) {
	if service == nil {
		return nil
	}
	return service.Frame
}

// bridgeRecordings hands a recordings handler to the Jellyfin bridge only
// when recording is available.
func bridgeRecordings(service *recordings.Service, h http.HandlerFunc) http.HandlerFunc {
	if service == nil {
		return nil
	}
	return h
}

// bridgeChannelFavorites gives the Jellyfin bridge the favourite channels of
// a profile's Live TV settings, the ones mediastorm's own apps show.
func bridgeChannelFavorites(service *user_settings.Service) func(string) []string {
	if service == nil {
		return nil
	}
	return func(profileID string) []string {
		settings, err := service.Get(profileID)
		if err != nil || settings == nil {
			return nil
		}
		return settings.LiveTV.FavoriteChannels
	}
}

// bridgeSetChannelFavorite lets the Jellyfin bridge add a channel to a
// profile's favourites or remove it, changing nothing else in its settings.
func bridgeSetChannelFavorite(service *user_settings.Service) func(string, string, bool) error {
	if service == nil {
		return nil
	}
	return service.SetFavoriteChannel
}
