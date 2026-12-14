package main

import (
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"novastream/config"
	"novastream/handlers"
	"novastream/internal/database"
	"novastream/internal/stealthproxy"
	"novastream/internal/webdav"
	"novastream/services/badstreams"
	"novastream/services/playback"
	"novastream/services/sourcehealth"
	"novastream/utils"
)

import ()

func (app *serverApp) setupWebDAVAndKeys() {

	// Create WebDAV handler if enabled

	if app.settings.WebDAV.Enabled {
		// Generate WebDAV password if not set
		if strings.TrimSpace(app.settings.WebDAV.Password) == "" {
			webdavPass, err := utils.GenerateAPIKey()
			if err != nil {
				log.Fatalf("failed to generate WebDAV password: %v", err)
			}
			app.settings.WebDAV.Password = webdavPass
			if err := app.cfgManager.Update(func(s *config.Settings) error {
				s.WebDAV.Password = webdavPass
				return nil
			}); err != nil {
				log.Printf("warning: failed to save WebDAV password: %v", err)
			}
			fmt.Println("🔐 Generated WebDAV credentials and saved them to protected application settings")
		}

		webdavConfig := &webdav.Config{
			Prefix: app.settings.WebDAV.Prefix,
			User:   app.settings.WebDAV.Username,
			Pass:   app.settings.WebDAV.Password,
		}

		// Get database for user repository
		db := app.nzbSystem.Database()
		userRepo := database.NewUserRepository(db.Connection())

		handler, err := webdav.NewHandler(webdavConfig, app.nzbSystem.FileSystem(), nil, userRepo, app.configAdapter.GetConfigGetter())
		if err != nil {
			log.Fatalf("failed to create WebDAV handler: %v", err)
		}
		app.webdavHandler = handler.GetHTTPHandler()
		fmt.Printf("📁 WebDAV endpoint enabled at %s\n", app.settings.WebDAV.Prefix)
	}

	// Generate Homepage API key if not set
	if strings.TrimSpace(app.settings.Server.HomepageAPIKey) == "" {
		homepageKey, err := utils.GenerateAPIKey()
		if err != nil {
			log.Fatalf("failed to generate Homepage API key: %v", err)
		}
		app.settings.Server.HomepageAPIKey = homepageKey
		if err := app.cfgManager.Update(func(s *config.Settings) error {
			s.Server.HomepageAPIKey = homepageKey
			return nil
		}); err != nil {
			log.Printf("warning: failed to save Homepage API key: %v", err)
		}
		fmt.Println("🔐 Generated Homepage API key and saved it to protected application settings")
	}

	app.badStreamsService = badstreams.New(filepath.Join(app.settings.Cache.Directory, "bad_streams.json"))
	app.badStreamsHandler = handlers.NewBadStreamsHandler(app.badStreamsService)
	app.indexerHandler.SetBadStreamsService(app.badStreamsService)
	handlers.SetStreamReleaseBadStreams(app.badStreamsService)

	app.playbackService = playback.NewService(app.cfgManager, app.nzbSystem, app.nzbSystem.MetadataReader())
	if app.demoCatalog != nil {
		app.playbackService.SetDemoCatalog(app.demoCatalog)
	}
	// Wire the preflight availability probe: usenet candidates are
	// segment-sampled concurrently with the full resolve, so dead releases are
	// cancelled and rejected cheaply (fail-open — only a definitive
	// missing-segments verdict rejects).
	app.playbackService.SetUsenetHealthChecker(app.usenetService)
	app.playbackHandler = handlers.NewPlaybackHandler(app.playbackService)
	app.playbackHandler.SetBadStreamsService(app.badStreamsService)
	// Prequeue handler will be created later after historyService is available

	app.usenetHandler = handlers.NewUsenetHandler(app.usenetService)
	sourceHealthService := sourcehealth.New(app.debridPlaybackService, sourcehealth.DefaultConfig())
	app.indexerHandler.SetSourceHealthService(sourceHealthService)
	app.usenetHandler.SetHealthRecorder(sourceHealthService)
	app.usenetHandler.SetIndexerUserAgentLookup(func(indexer string) string {
		current, err := app.cfgManager.Load()
		if err != nil {
			return ""
		}
		return current.IndexerUserAgent(indexer)
	})
	app.usenetHandler.SetIndexerStealthProxyLookup(app.cfgManager.StealthProxyForIndexer)

	// Supervise the built-in stealth proxy: mediastorm runs the bundled proxy
	// process only while the feature is enabled (an indexer opted in and the
	// endpoint is loopback), and stops it otherwise — so nothing runs when the
	// feature is off. A no-op when the proxy binary is absent (plain image / dev).
	app.stealthProxyManager = stealthproxy.NewManager()
	app.stealthProxyManager.SetUAProvider(func() (string, string) {
		current, err := app.cfgManager.Load()
		if err != nil {
			// Fall back to the sensible built-in identities rather than leaving the
			// proxy's own fabricated defaults in place.
			return config.DefaultProwlarrUserAgent, config.DefaultRadarrUserAgent
		}
		return current.UsenetStealth.EffectiveProwlarrUserAgent(), current.UsenetStealth.EffectiveRadarrUserAgent()
	})
	app.stealthProxyManager.SetListenProvider(func() string {
		current, err := app.cfgManager.Load()
		if err != nil {
			return ""
		}
		return current.EffectiveStealthProxyURL()
	})
	app.stealthProxyManager.SetAllowedHostsProvider(func() []string {
		current, err := app.cfgManager.Load()
		if err != nil {
			return nil
		}
		return current.StealthAllowedHosts()
	})
}
