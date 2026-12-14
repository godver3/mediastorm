package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"novastream/config"
	"novastream/handlers"
	internalusenet "novastream/internal/usenet"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/landiscovery"
	"novastream/services/metadata"
)

import ()

func (app *serverApp) startBackgroundWorkAndServe() {
	shutdownDone := make(chan struct{})

	// Start background cache manager to warm trending data and custom lists
	// on startup and refresh periodically (every 2 hours)
	app.metadataService.SetCustomListInfoProvider(func() []metadata.CustomListInfo {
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
		if globalCfg, err := app.cfgManager.Load(); err == nil {
			for _, shelf := range globalCfg.HomeShelves.Shelves {
				if shelf.Type == "mdblist" && shelf.Enabled {
					addList(shelf.ListURL, shelf.Name)
				}
			}
		}

		// Per-user shelves
		for userID := range app.userSettingsService.GetUsersWithOverrides() {
			if us, err := app.userSettingsService.Get(userID); err == nil && us != nil {
				for _, shelf := range us.HomeShelves.Shelves {
					if shelf.Type == "mdblist" && shelf.Enabled {
						addList(shelf.ListURL, shelf.Name)
					}
				}
			}
		}

		return infos
	})
	app.metadataService.SetRegionalDiscoveryProvider(func() []metadata.RegionalDiscoveryWarmShelf {
		var result []metadata.RegionalDiscoveryWarmShelf
		global, err := app.cfgManager.Load()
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
		for id := range app.userSettingsService.GetUsersWithOverrides() {
			preferences, err := app.userSettingsService.Get(id)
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
	app.metadataService.SetRatingItemsProvider(func() []metadata.RatingItem {
		seen := make(map[string]bool)
		var items []metadata.RatingItem

		add := func(imdbID, mediaType string) {
			if imdbID == "" || seen[imdbID] {
				return
			}
			seen[imdbID] = true
			items = append(items, metadata.RatingItem{ImdbID: imdbID, MediaType: mediaType})
		}

		for _, user := range app.userService.ListAll() {
			// Watchlist
			if wl, err := app.watchlistService.List(user.ID); err == nil {
				for _, item := range wl {
					add(item.ExternalIDs["imdb"], item.MediaType)
				}
			}

			// Continue watching / playback progress
			if pp, err := app.historyService.ListPlaybackProgress(user.ID); err == nil {
				for _, p := range pp {
					add(p.ExternalIDs["imdb"], p.MediaType)
				}
			}

			// User custom lists
			if lists, err := app.customListsService.ListLists(user.ID); err == nil {
				for _, list := range lists {
					if listItems, err := app.customListsService.ListItems(user.ID, list.ID); err == nil {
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
					poolStats := app.videoHandler.GetStreamPoolStats()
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

	log.Printf("[startup] phase=route-and-background-wiring duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()
	var listener net.Listener
	listener, app.err = net.Listen("tcp", app.addr)
	if app.err != nil {
		log.Fatalf("Server error: %v", app.err)
	}
	log.Printf("[startup] phase=listener-bind duration=%s", time.Since(app.startupPhaseStarted))
	if app.remoteAccessService != nil {
		go superviseRemoteAccess(app.remoteAccessService)
	}
	var lanAdvertiser *landiscovery.Advertiser
	if app.settings.Server.LANDiscoveryEnabled {
		lanAdvertiser = landiscovery.Start(landiscovery.Config{
			Name:     app.settings.Server.LANDiscoveryName,
			Port:     app.settings.Server.Port,
			Version:  handlers.GetBackendVersion(),
			BasePath: app.settings.Server.BasePath,
		})
		if lanAdvertiser.Active() && app.remoteAccessService != nil {
			go publishLANDiscoveryServerID(lanAdvertiser, app.remoteAccessService, shutdownDone)
		}
	} else {
		log.Printf("[lan-discovery] mDNS advertising disabled by settings (server.lanDiscoveryEnabled=false)")
	}

	// Start server in goroutine
	go func() {
		if err := app.srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()
	log.Printf("Server listening on %s", app.addr)
	log.Printf("[startup] phase=ready total=%s", time.Since(app.startupStarted))
	startupNotificationCtx, startupNotificationCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := app.notificationService.NotifySystem(startupNotificationCtx, models.NotificationEventSystemStartup); err != nil {
		log.Printf("[notifications] startup delivery failed: %v", err)
	}
	startupNotificationCancel()

	// Start expensive restore/sync/warmup work after the socket is accepting
	// connections so restart health checks are not blocked by external probes.
	go func() {
		prequeueRestoreCtx, prequeueRestoreCancel := context.WithTimeout(context.Background(), 45*time.Second)
		if err := app.prequeueHandler.GetStore().RestorePersisted(prequeueRestoreCtx); err != nil {
			log.Printf("[prequeue] Warning: persisted restore failed: %v", err)
		}
		prequeueRestoreCancel()

		// Restore magnet links after persisted entries have been loaded so stale
		// torrents can be re-added after a server restart.
		for _, m := range app.prequeueHandler.GetStore().RestoredMagnets() {
			debrid.RegisterMagnet(m.Provider, m.TorrentID, m.MagnetLink)
		}
		app.prequeueHandler.GetStore().CleanupExpiredPersisted(context.Background())

		app.prewarmService.RestorePrequeueEntries()

		// Start scheduler service for background tasks. Its immediate task check
		// may trigger Trakt/Plex/etc. syncs, so keep it behind the listener.
		if err := app.schedulerService.Start(context.Background()); err != nil {
			log.Printf("Warning: failed to start scheduler service: %v", err)
		}
		if app.recordingsService != nil {
			if err := app.recordingsService.Start(context.Background()); err != nil {
				log.Printf("Warning: failed to start recordings service: %v", err)
			}
		}

		// Start prewarm URL refresh and cache warmers after initial restore.
		app.prewarmService.Start(context.Background())
		app.metadataService.StartBackgroundCacheManager(2 * time.Hour)
		app.metadataService.StartBackgroundTopTenWorker(time.Hour)
		app.calendarService.StartBackgroundRefresh(4 * time.Hour)
	}()

	// Wait for shutdown signal
	<-app.shutdownChan
	close(shutdownDone)
	log.Println("🛑 Shutdown signal received, cleaning up...")
	lanAdvertiser.Shutdown()

	// Create shutdown context with timeout
	app.shutdownCtx, app.shutdownCancel = context.WithTimeout(context.Background(), 30*time.Second)
}
