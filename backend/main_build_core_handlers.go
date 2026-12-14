package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/config"
	"novastream/handlers"
	"novastream/internal/integration"
	"novastream/internal/nzbfetch"
	"novastream/internal/pool"
	"novastream/internal/providerbreaker"
	"novastream/services/debrid"
	"novastream/services/demomedia"
	"novastream/services/indexer"
	"novastream/services/metadata"
	"novastream/services/usenet"
	"novastream/services/usenetengine"
	"novastream/utils"
)

import ()

func (app *serverApp) buildCoreHandlers() {
	// NZB download budget: Settings > Streaming > NZB Download Budget, read on
	// every download so it switches without a restart.
	{
		nzbBudgetEnabled := func() bool {
			s, err := app.cfgManager.Load()
			return err == nil && s.Streaming.NZBDownloadBudget
		}
		repo := app.store.NZBAcquisition()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := providerbreaker.Shared().Restore(ctx, repo)
		cancel()
		if err != nil {
			if app.settings.Streaming.NZBDownloadBudget {
				log.Fatalf("initialize NZB download budget: %v", err)
			}
			log.Printf("[nzb-budget] saved indexer pauses not restored: %v", err)
		}
		providerbreaker.Shared().SetPersist(nzbBudgetEnabled)
		nzbfetch.Shared = nzbfetch.NewToggled(repo, nzbBudgetEnabled)
	}
	nzbfetch.Shared.SetDiskCache(filepath.Join(app.settings.Cache.Directory, "nzbs"))
	// Construct router
	app.r = utils.NewRouter()

	// Register API routes
	app.settingsHandler = handlers.NewSettingsHandlerWithDemoMode(app.cfgManager, *app.demoMode)
	mdblistCfg := metadata.MDBListConfig{
		APIKey:         app.settings.MDBList.APIKey,
		Enabled:        app.settings.MDBList.Enabled,
		EnabledRatings: app.settings.MDBList.EnabledRatings,
	}
	app.metadataService = metadata.NewService(app.settings.Metadata.TVDBAPIKey, app.settings.Metadata.TMDBAPIKey, app.settings.Metadata.EffectivePrimaryLanguage(), app.settings.Cache.Directory, app.settings.Cache.MetadataTTLHours, *app.demoMode, mdblistCfg, metadata.AIConfig{
		Provider: app.settings.Metadata.AIProvider,
		APIKey:   app.settings.Metadata.AIAPIKey,
		Model:    app.settings.Metadata.AIModel,
		BaseURL:  app.settings.Metadata.AIBaseURL,
	})
	app.metadataService.SetAllowAdultSearch(app.settings.Metadata.AllowAdultSearch)
	app.metadataService.SetYTDLPProxyURL(app.settings.Playback.YouTubeProxyURL)
	app.metadataHandler = handlers.NewMetadataHandler(app.metadataService, app.cfgManager)
	app.debridSearchService = debrid.NewSearchService(app.cfgManager)
	app.indexerService = indexer.NewService(app.cfgManager, app.metadataService, app.debridSearchService)
	// Demo mode plays only the royalty-free files in <cache>/demo-media.

	if *app.demoMode {
		demoDir := filepath.Join(app.settings.Cache.Directory, "demo-media")
		app.demoCatalog = demomedia.NewCatalog(demoDir)
		app.indexerService.SetDemoCatalog(app.demoCatalog)
		fmt.Printf("🧪 Demo mode sources: %s\n", demoDir)
	}
	app.indexerHandler = handlers.NewIndexerHandler(app.indexerService, *app.demoMode)
	app.indexerHandler.SetMetadataService(app.metadataService)      // Enable episode resolver for pack size filtering
	app.indexerHandler.SetMovieMetadataService(app.metadataService) // Enable movie anime detection for manual search
	// Note: user settings service wiring happens later after userSettingsService is created
	debridProxyService := debrid.NewProxyService(app.cfgManager)
	// Create HealthService with ffprobe path for pre-resolved stream validation
	app.debridHealthService = debrid.NewHealthService(app.cfgManager)
	app.debridHealthService.SetFFProbePath(app.settings.Transmux.FFprobePath)
	app.debridPlaybackService = debrid.NewPlaybackService(app.cfgManager, app.debridHealthService)
	app.debridHandler = handlers.NewDebridHandler(debridProxyService, app.debridPlaybackService)

	// Initialize pool manager early so usenet service can use it
	app.poolManager = pool.NewManager()
	app.settingsHandler.SetPoolManager(app.poolManager)                 // Enable hot reload of usenet providers
	app.settingsHandler.SetMetadataService(app.metadataService)         // Enable hot reload of API keys
	app.settingsHandler.SetDebridSearchService(app.debridSearchService) // Enable hot reload of scrapers
	app.settingsHandler.SetSearchCacheClearer(app.indexerService)       // Clear cached search results on ranking/filtering changes

	app.usenetService = usenet.NewService(app.cfgManager, app.poolManager)
	streamRoot := filepath.Join(app.settings.Cache.Directory, "streams")
	if err := os.MkdirAll(streamRoot, 0o755); err != nil {
		log.Fatalf("failed to create stream cache: %v", err)
	}

	// Initialize config adapter for altmount compatibility
	app.configAdapter = config.NewConfigAdapter(app.cfgManager)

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
	pool.SetLoadMode(app.poolManager, app.settings.UsenetPool.LoadMode)
	providers := config.ToNNTPProviders(app.settings.Usenet)
	if len(providers) > 0 {
		if err := app.poolManager.SetProviders(providers); err != nil {
			log.Printf("warning: failed to initialize usenet pool: %v", err)
		} else {
			log.Printf("initialized usenet pool with %d provider(s)", len(providers))
			if debugArticleID != "" {
				func() {
					ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
					defer cancel()

					if err := warmUpUsenetArticle(ctx, app.poolManager, debugArticleID, debugGroups); err != nil {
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
		if len(usenetengine.EnabledEngines(app.settings, "")) > 0 {
			log.Printf("no NNTP usenet providers configured; usenet streaming uses the external usenet engine")
		} else {
			log.Printf("warning: no usenet providers or external usenet engine configured; usenet streaming will be disabled")
		}
	}

	// Initialize NZB system with queue and metadata
	nzbSystemConfig := integration.NzbConfig{
		QueueDatabasePath:   app.settings.Database.Path,
		MetadataRootPath:    streamRoot,
		Password:            "", // Not used
		Salt:                "", // Not used
		MaxProcessorWorkers: 2,
		MaxDownloadWorkers:  app.settings.Streaming.MaxDownloadWorkers,
	}

	log.Printf("[startup] phase=core-services-and-usenet duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()
	app.nzbSystem, app.err = integration.NewNzbSystem(nzbSystemConfig, app.poolManager, app.configAdapter.GetConfigGetter())
	if app.err != nil {
		log.Fatalf("failed to initialize NZB system: %v", app.err)
	}
	log.Printf("[startup] phase=nzb-system duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()
}
