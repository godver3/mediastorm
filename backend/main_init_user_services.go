package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"novastream/handlers"
	"novastream/internal/netproxy"
	client_settings "novastream/services/client_settings"
	"novastream/services/clients"
	content_preferences "novastream/services/content_preferences"
	"novastream/services/customlists"
	"novastream/services/hiddenitems"
	"novastream/services/history"
	"novastream/services/mdblist"
	"novastream/services/qualityprofiles"
	"novastream/services/realtimesessions"
	"novastream/services/scrob"
	"novastream/services/simkl"
	"novastream/services/trakt"
	user_settings "novastream/services/user_settings"
	"novastream/services/watchlist"
)

import ()

func (app *serverApp) initUserServices() {

	// Background cleanup of expired temporary accounts
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			expired := app.accountsService.ListExpired()
			for _, acc := range expired {
				app.sessionsService.RevokeAllForAccount(acc.ID)
				if err := app.accountsService.Delete(acc.ID); err != nil {
					log.Printf("failed to delete expired account %s: %v", acc.ID, err)
				}
			}
			if len(expired) > 0 {
				log.Printf("cleaned up %d expired account(s)", len(expired))
			}
		}
	}()

	app.debugHandler = handlers.NewDebugHandler(log.New(os.Stdout, "[debug] ", log.LstdFlags))
	app.logsHandler = handlers.NewLogsHandler(log.New(os.Stdout, "[logs] ", log.LstdFlags), app.settings.Log.File)
	app.logsHandler.SetDataStore(app.store)

	if app.store != nil {
		app.watchlistService, app.err = watchlist.NewServiceWithStore(app.store)
	} else {
		app.watchlistService, app.err = watchlist.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise watchlist: %v", app.err)
	}
	app.watchlistHandler = handlers.NewWatchlistHandler(app.watchlistService, app.userService, *app.demoMode)

	if app.store != nil {
		app.customListsService, app.err = customlists.NewServiceWithStore(app.store)
	} else {
		app.customListsService, app.err = customlists.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise custom lists: %v", app.err)
	}
	app.customListsHandler = handlers.NewCustomListsHandler(app.customListsService, app.userService)
	app.displayListHandler = handlers.NewDisplayListHandler(app.watchlistService, app.customListsService, app.userService)

	if app.store != nil {
		app.userSettingsService, app.err = user_settings.NewServiceWithStore(app.store)
	} else {
		app.userSettingsService, app.err = user_settings.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise user settings: %v", app.err)
	}
	var kidsProfileIDs []string
	for _, user := range app.userService.ListAll() {
		if user.IsKidsProfile {
			kidsProfileIDs = append(kidsProfileIDs, user.ID)
		}
	}
	if len(kidsProfileIDs) > 0 {
		if changed, err := app.userSettingsService.ApplyKidsProfileDefaults(kidsProfileIDs...); err != nil {
			log.Printf("failed to apply kids profile defaults: %v", err)
		} else if changed > 0 {
			log.Printf("enabled M.O.M. Mode by default for %d kids profile(s)", changed)
		}
	}
	app.userSettingsHandler = handlers.NewUserSettingsHandler(app.userSettingsService, app.userService, app.cfgManager)

	// Initialize content preferences service for per-content language preferences

	if app.store != nil {
		app.contentPreferencesService, app.err = content_preferences.NewServiceWithStore(app.store)
	} else {
		app.contentPreferencesService, app.err = content_preferences.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise content preferences: %v", app.err)
	}
	app.contentPreferencesHandler = handlers.NewContentPreferencesHandler(app.contentPreferencesService, app.userService)
	log.Printf("[startup] phase=services-before-profiles duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	if app.store != nil {
		app.hiddenItemsService, app.err = hiddenitems.NewServiceWithStore(app.store)
	} else {
		app.hiddenItemsService, app.err = hiddenitems.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise hidden items: %v", app.err)
	}
	app.hiddenItemsHandler = handlers.NewHiddenItemsHandler(app.hiddenItemsService, app.userService)

	// Initialize clients service for device tracking

	if app.store != nil {
		app.clientsService, app.err = clients.NewServiceWithStore(app.store)
	} else {
		app.clientsService, app.err = clients.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise clients: %v", app.err)
	}
	app.logsHandler.SetClientsService(app.clientsService)

	if app.store != nil {
		app.clientSettingsService, app.err = client_settings.NewServiceWithStore(app.store)
	} else {
		app.clientSettingsService, app.err = client_settings.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise client settings: %v", app.err)
	}
	clearLegacyAppearanceOverridesOnce(app.settings.Cache.Directory, app.userSettingsService, app.clientSettingsService)
	app.clientsHandler = handlers.NewClientsHandler(app.clientsService, app.clientSettingsService, app.userService)
	app.clientsHandler.SetConfigManager(app.cfgManager)
	log.Printf("[startup] phase=profile-client-services duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	// Wire up user settings to services for per-user settings
	app.debridSearchService.SetUserSettingsProvider(app.userSettingsService)
	app.debridSearchService.SetIMDBResolver(app.metadataService) // Fallback IMDB ID resolution via TVDB
	app.indexerService.SetUserSettingsProvider(app.userSettingsService)
	app.metadataHandler.SetUserSettingsProvider(app.userSettingsService)
	app.userSettingsHandler.HomeShelfAugmenter = app.metadataHandler.AugmentHomeShelves

	// Wire up client settings to services for per-client settings cascade
	app.debridSearchService.SetClientSettingsProvider(app.clientSettingsService)
	app.indexerService.SetClientSettingsProvider(app.clientSettingsService)
	app.metadataHandler.SetClientSettingsProvider(app.clientSettingsService)

	// Quality presets: Sonarr/Radarr quality profiles and custom formats
	// (TRaSH-Guides, Sonarr/Radarr instances or hand-made) used for ranking.
	var qualityPresetStore qualityprofiles.Store
	if app.store != nil {
		qualityPresetStore = app.store.QualityPresets()
	}
	var qualityPresetHTTP *http.Client
	qualityPresetHTTP, app.err = netproxy.NewHTTPClient(90*time.Second, "")
	if app.err != nil {
		log.Printf("[quality-presets] http client: %v; using the default client", app.err)
		qualityPresetHTTP = &http.Client{Timeout: 90 * time.Second}
	}
	app.qualityPresetService = qualityprofiles.NewService(qualityPresetStore, qualityprofiles.NewFetcher(qualityPresetStore, qualityPresetHTTP), func() []qualityprofiles.Source {
		current, err := app.cfgManager.Load()
		if err != nil {
			return qualityprofiles.DefaultSources()
		}
		return handlers.SourcesFromConfig(current.QualityPresets.Sources)
	})
	app.indexerService.SetQualityPresetProvider(app.qualityPresetService)

	if app.store != nil {
		app.historyService, app.err = history.NewServiceWithStore(app.store)
	} else {
		app.historyService, app.err = history.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise watch history: %v", app.err)
	}
	log.Printf("[startup] phase=history-service duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()
	// Wire up metadata service for continue watching generation
	app.historyService.SetMetadataService(app.metadataService)

	// Wire up Trakt scrobbler for syncing watch history
	app.traktClient = trakt.NewClient("", "") // Credentials are per-account now
	traktScrobbler := trakt.NewScrobbler(app.traktClient, app.cfgManager)
	traktScrobbler.SetUserService(app.userService) // For per-profile Trakt account lookup

	// Wire up real-time Trakt scrobble tracker for live playback events
	app.scrobbleTracker = trakt.NewScrobbleStateTracker(app.traktClient, traktScrobbler, 15*time.Minute)
	go app.scrobbleTracker.StartCleanup(context.Background())

	// Wire up MDBList scrobbler
	mdblistScrobbleClient := mdblist.NewScrobbleClient(app.settings.MDBList.APIKey)
	mdblistScrobbler := mdblist.NewScrobbler(mdblistScrobbleClient, app.cfgManager)
	mdblistScrobbler.SetUserService(app.userService)
	app.mdblistRTScrobbler = mdblist.NewScrobbleStateTracker(mdblistScrobbleClient, mdblistScrobbler, 15*time.Minute)
	go app.mdblistRTScrobbler.StartCleanup(context.Background())

	// Wire up Simkl scrobbler
	app.simklClient = simkl.NewClient()
	app.scrobClient = scrob.NewClient()
	simklScrobbler := simkl.NewScrobbler(app.simklClient, app.cfgManager)
	simklScrobbler.SetUserService(app.userService)
	scrobScrobbler := scrob.NewScrobbler(app.scrobClient, app.cfgManager)
	scrobScrobbler.SetUserService(app.userService)
	app.scrobRTScrobbler = scrob.NewScrobbleStateTracker(app.scrobClient, scrobScrobbler, 15*time.Second)
	go app.scrobRTScrobbler.StartCleanup(context.Background())
	app.simklRTScrobbler = simkl.NewScrobbleStateTracker(app.simklClient, simklScrobbler, 15*time.Minute)
	go app.simklRTScrobbler.StartCleanup(context.Background())

	var realtimeSessionStore realtimesessions.Store = realtimesessions.NewMemoryStore()
	if app.store != nil {
		realtimeSessionStore = app.store.RealtimeScrobbleSessions()
	}
	app.realtimeSessionRegistry = realtimesessions.New(realtimeSessionStore, realtimesessions.DefaultCleanupInterval)
	app.scrobbleTracker.SetSessionRegistry(app.realtimeSessionRegistry)
	app.mdblistRTScrobbler.SetSessionRegistry(app.realtimeSessionRegistry)
	app.simklRTScrobbler.SetSessionRegistry(app.realtimeSessionRegistry)
	app.scrobRTScrobbler.SetSessionRegistry(app.realtimeSessionRegistry)
	app.realtimeSessionRegistry.RegisterCleaner("trakt", app.scrobbleTracker)
	app.realtimeSessionRegistry.RegisterCleaner("mdblist", app.mdblistRTScrobbler)
	app.realtimeSessionRegistry.RegisterCleaner("simkl", app.simklRTScrobbler)
	app.realtimeSessionRegistry.RegisterCleaner("scrob", app.scrobRTScrobbler)

	// Wire up multi-scrobblers that fan out to all enabled providers
	multiScrobbler := history.NewMultiScrobbler(traktScrobbler, mdblistScrobbler, simklScrobbler, scrobScrobbler)
	app.historyService.SetTraktScrobbler(multiScrobbler)

	// Wire up history service to metadata handler for hideWatched filtering
	app.metadataHandler.SetHistoryService(app.historyService)
	// Wire up history service to watchlist handler for watch state enrichment
	app.watchlistHandler.SetHistoryService(app.historyService)
	app.customListsHandler.SetHistoryService(app.historyService)
	app.displayListHandler.SetHistoryService(app.historyService)
	// Wire up metadata service for MDBList rating enrichment
	app.watchlistHandler.SetMetadataService(app.metadataService)
	app.watchlistHandler.SetMetadataLanguageProviders(app.cfgManager, app.userSettingsService)
	app.customListsHandler.SetMetadataService(app.metadataService)
	app.customListsHandler.SetMetadataLanguageProviders(app.cfgManager, app.userSettingsService)
	app.displayListHandler.SetMetadataService(app.metadataService)
	app.displayListHandler.SetMetadataHandler(app.metadataHandler)
	app.displayListHandler.SetHiddenItemsService(app.hiddenItemsService)
}
