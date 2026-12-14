package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"novastream/config"
	"novastream/internal/accountrecovery"
	"novastream/internal/apiusage"
	"novastream/internal/slogutil"

	"gopkg.in/natefinch/lumberjack.v2"
)

import ()

func (app *serverApp) loadConfigAndLogging() (done bool) {
	log.SetOutput(slogutil.NewRedactingWriter(os.Stderr))
	if len(os.Args) > 1 && os.Args[1] == "recover-account" {
		if err := accountrecovery.Run(os.Args[2:], os.Stdout, os.Getenv); err != nil {
			log.Fatal(err)
		}
		return true
	}

	app.demoMode = flag.Bool("demo", false, "serve curated public domain metadata instead of live feeds")
	app.portOverride = flag.Int("port", 0, "override server port from config")
	flag.Parse()

	fmt.Println("🚀 mediastorm Backend Starting...")
	app.startupStarted = time.Now()
	app.startupPhaseStarted = app.startupStarted
	if *app.demoMode {
		fmt.Println("🧪 Demo mode enabled: returning curated public domain trending rows.")
	}

	// Determine config path (env or default)
	app.configPath = os.Getenv("STRMR_CONFIG")
	if app.configPath == "" {
		app.configPath = os.Getenv("NOVASTREAM_CONFIG") // legacy env var
	}
	if app.configPath == "" {
		app.configPath = filepath.Join("cache", "settings.json")
	}

	// Init config manager and load settings (creates defaults if missing)
	app.cfgManager = config.NewManager(app.configPath)
	app.settings, app.err = app.cfgManager.Load()
	if app.err != nil {
		log.Fatalf("failed to load settings: %v", app.err)
	}
	// Settings writes below go through cfgManager.Update on the stored copy, so
	// the env overrides applied here never reach settings.json.
	applyRuntimeOverrides(&app.settings)
	if config.MigrateGlobalLiveProxyToDefaultSource(&app.settings) {
		if err := app.cfgManager.Update(func(s *config.Settings) error {
			config.MigrateGlobalLiveProxyToDefaultSource(s)
			return nil
		}); err != nil {
			log.Printf("warning: failed to persist global Live TV proxy migration: %v", err)
		}
	}
	apiusage.ConfigureStorageAsync(app.settings.Cache.Directory)

	// Set up file logging with rotation
	if app.settings.Log.File != "" {
		// Ensure log directory exists
		logDir := filepath.Dir(app.settings.Log.File)
		if err := os.MkdirAll(logDir, 0755); err != nil {
			log.Printf("Warning: could not create log directory %s: %v", logDir, err)
		} else {
			fileWriter := &lumberjack.Logger{
				Filename:   app.settings.Log.File,
				MaxSize:    app.settings.Log.MaxSize,
				MaxBackups: app.settings.Log.MaxBackups,
				MaxAge:     app.settings.Log.MaxAge,
				Compress:   app.settings.Log.Compress,
			}
			// Redirect standard log to both console and file
			multiWriter := io.MultiWriter(os.Stdout, fileWriter)
			log.SetOutput(slogutil.NewRedactingWriter(multiWriter))
			log.SetFlags(log.LstdFlags | log.Lshortfile)
			log.Printf("Logging to file: %s", app.settings.Log.File)
		}
	}

	// Apply port override if specified
	if *app.portOverride > 0 {
		app.settings.Server.Port = *app.portOverride
	}
	log.Printf("[startup] phase=config-load duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	// Initialize PostgreSQL DataStore if configured

	app.dbURL = os.Getenv("DATABASE_URL")
	if app.dbURL == "" {
		app.dbURL = app.settings.Database.URL
	}
	return false
}
