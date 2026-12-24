package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"novastream/config"
	"novastream/handlers"
	"novastream/internal/nzbfilesystem"
	"novastream/internal/webdav"
	"novastream/models"
	"novastream/services/credits"
	"novastream/services/debrid"
	"novastream/services/epg"
	"novastream/services/livelineup"
	"novastream/services/recordings"
	"novastream/services/streaming"
)

func (app *serverApp) initPrequeueAndRecordings() {
	app.calendarService.SetReleaseObserver(app.notificationService)
	app.historyService.SetWatchStateChangedHook(app.calendarService.Invalidate)
	app.calendarHandler = handlers.NewCalendarHandler(app.calendarService, app.userService, *app.demoMode)
	app.startupHandler.SetCalendar(app.calendarService)

	// Create prequeue handler now that history service is available
	// Video prober and HLS creator are optional - we'll set them after videoHandler is created
	app.prequeueHandler = handlers.NewPrequeueHandler(app.indexerService, app.playbackService, app.historyService, nil, nil, *app.demoMode)
	app.prequeueHandler.SetBadStreamsService(app.badStreamsService)
	app.prequeueHandler.SetUsersService(app.userService)
	app.prequeueHandler.SetKidsTitleGate(app.metadataHandler.KidsAllowsTitle)
	app.playbackHandler.SetUsersService(app.userService)
	app.playbackHandler.SetReleasePickRecorder(app.prequeueHandler)
	if app.store != nil {
		app.prequeueHandler.SetReleaseContinuityStore(app.store)
		app.prequeueHandler.GetStore().SetDataStore(app.store)
	}
	app.prequeueHandler.GetStore().SetStoragePath(app.settings.Cache.Directory)
	app.displayListHandler.SetPrequeueStore(app.prequeueHandler.GetStore())
	app.historyHandler.SetPrequeueStore(app.prequeueHandler.GetStore())
	app.startupHandler.SetPrequeueStore(app.prequeueHandler.GetStore())
	// A preset that changed (edited, or synced from upstream) ranks releases
	// differently: drop resolved prequeues as well as cached searches.
	app.qualityPresetService.SetOnChange(func(string) {
		app.indexerService.ClearSearchCache()
		app.prequeueHandler.GetStore().DeleteAll()
	})
	log.Printf("[startup] phase=prequeue-handler-wiring duration=%s", time.Since(app.startupPhaseStarted))

	if app.settings.Transmux.FFmpegPath == "" {
		app.settings.Transmux.FFmpegPath = "ffmpeg"
	}

	// Best-effort save so the config persists the defaults (and a -port
	// override). Applied to the stored settings under the save lock: Trakt or
	// Simkl token refreshes may already be writing in the background.
	app.startupPhaseStarted = time.Now()
	_ = app.cfgManager.Update(func(s *config.Settings) error {
		if s.Transmux.FFmpegPath == "" {
			s.Transmux.FFmpegPath = "ffmpeg"
		}
		if *app.portOverride > 0 {
			s.Server.Port = *app.portOverride
		}
		return nil
	})
	log.Printf("[startup] phase=config-default-save duration=%s", time.Since(app.startupPhaseStarted))

	// Recordings service is created early so its streaming provider can join the
	// composite provider, letting recordings play through the shared HLS pipeline.

	if app.store != nil {
		app.recordingsService = recordings.NewService(app.store.Recordings(), app.settings.Transmux.FFmpegPath, filepath.Join(app.settings.Cache.Directory, "recordings"))
		app.recordingsService.SetRuleRepository(app.store.RecordingRules())
		// Retention: rules' keep and the storage limits (read on each pass).
		app.recordingsService.SetRetentionRepository(app.store.RecordingRetention())
		app.recordingsService.SetStorageLimits(func() recordings.StorageLimits {
			current, err := app.cfgManager.Load()
			if err != nil {
				// Unknown limits delete nothing for space.
				return recordings.StorageLimits{}
			}
			const gb = int64(1) << 30
			storage := current.Live.RecordingStorage
			return recordings.StorageLimits{MaxBytes: int64(storage.MaxSizeGB) * gb, MinFreeBytes: int64(storage.MinFreeGB) * gb}
		})
		// The default keep that rules and recordings keeping "default"
		// follow; a settings save that changes it starts a pass.
		app.recordingsService.SetDefaultKeep(func() models.RecordingKeep {
			current, err := app.cfgManager.Load()
			if err != nil {
				// Unknown: keep all, which deletes nothing.
				return models.RecordingKeep{Mode: models.RecordingKeepAll}
			}
			keep := current.Live.RecordingStorage.DefaultKeep
			return models.RecordingKeep{Mode: models.RecordingKeepMode(keep.Mode), N: keep.N}
		})
		app.settingsHandler.SetRecordingDefaultKeepChanged(app.recordingsService.DefaultKeepChanged)
		// Recording playback marks recordings watched (history sees the
		// item ID before it rewrites it).
		app.historyService.SetRecordingPlaybackObserver(app.recordingsService.NotePlayback)
		var lastComskip atomic.Pointer[recordings.ComskipConfig] // kept when the settings cannot be read
		app.recordingsService.SetComskip(func() recordings.ComskipConfig {
			current, err := app.cfgManager.Load()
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
	if app.recordingsService != nil {
		recordingsStreamProvider = recordings.NewStreamProvider(app.recordingsService)
	}

	// Create composite streaming provider that handles both usenet and debrid
	app.debridStreamingProvider = debrid.NewStreamingProvider(app.cfgManager)
	streamProviders := []streaming.Provider{app.localMediaProvider, app.remoteMediaProvider, recordingsStreamProvider, app.debridStreamingProvider, app.nzbSystem}
	if app.demoCatalog != nil {
		streamProviders = []streaming.Provider{app.demoCatalog}
	}
	compositeProvider := debrid.NewCompositeProvider(streamProviders...)
	app.prequeueHandler.GetStore().SetStreamPathValidator(func(ctx context.Context, streamPath string) error {
		cleanPath := strings.TrimSpace(streamPath)
		if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
			// Pre-resolved external URLs (e.g. AIOStreams/Comet proxy links) expire
			// when the upstream addon refreshes. Probe the URL so an expired link is
			// detected and the ready entry is dropped, forcing a fresh re-search
			// instead of serving a dead "404 - Link expired" link.
			return app.prequeueHandler.ValidateExternalURL(ctx, cleanPath)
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
	app.startupPhaseStarted = time.Now()
	app.videoHandler = handlers.NewVideoHandlerWithProvider(
		app.settings.Transmux.Enabled,
		app.settings.Transmux.FFmpegPath,
		app.settings.Transmux.FFprobePath,
		app.settings.Transmux.HLSTempDirectory,
		compositeProvider,
	)
	log.Printf("[startup] phase=video-handler duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()
	app.videoHandler.SetThumbnailCacheDir(app.settings.Cache.Directory)
	app.playbackHandler.SetThumbnailPrewarmer(app.videoHandler)
	app.videoHandler.SetPrequeueStore(app.prequeueHandler.GetStore())
	// FFmpeg reads Usenet files through the WebDAV server, where missing
	// articles otherwise only show up as a cut-off response.
	webdav.SetContentFailureHook(app.videoHandler.ReportContentFailure)
	nzbfilesystem.SetGapHook(app.videoHandler.ReportFilledGap)
	localBaseURL := fmt.Sprintf("http://127.0.0.1:%d", app.settings.Server.Port)
	app.videoHandler.SetLocalBaseURL(localBaseURL)
	app.debridHealthService.SetFullProber(app.videoHandler)
	app.playbackService.SetDebridFullProber(app.videoHandler)
	// Cast capability cache (passive probe + playback observation). HTTP list/describe
	// endpoints can be mounted later; the store is required for cast session decisions.
	castCapsHandler := handlers.NewCastCapabilitiesHandler(app.settings.Cache.Directory)
	app.videoHandler.SetCastCapabilities(castCapsHandler.Store())
	app.videoHandler.GetHLSManager().AddPlaybackActivityObserver(app.notificationService)
	handlers.GetStreamTracker().AddPlaybackActivityObserver(app.notificationService)
	// Drop transports whose player went away, so they stop holding stream slots.
	handlers.GetStreamTracker().StartIdleStreamReaper(context.Background())
	app.historyHandler.SetActivePlaybackTrackers(handlers.GetStreamTracker())
	app.cleanupDashboard = handlers.NewAdminHandler(app.videoHandler.GetHLSManager())
	app.cleanupDashboard.SetProgressService(app.historyService)
	app.cleanupDashboard.SetUserService(app.userService)
	app.realtimeSessionRegistry.SetActivePlaybackProvider(app.cleanupDashboard)
	realtimeRecoveryCtx, realtimeRecoveryCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	app.realtimeSessionRegistry.Recover(realtimeRecoveryCtx)
	realtimeRecoveryCancel()
	go app.realtimeSessionRegistry.Start(context.Background())

	if app.videoHandler != nil && app.settings.WebDAV.Enabled {
		app.videoHandler.ConfigureLocalWebDAVAccess(localBaseURL, app.settings.WebDAV.Prefix, app.settings.WebDAV.Username, app.settings.WebDAV.Password)
	}

	// Enable usenet track probing when WebDAV and ffprobe are both configured.
	if app.settings.WebDAV.Enabled && strings.TrimSpace(app.settings.Transmux.FFprobePath) != "" {
		app.usenetHandler.ConfigureTrackProbing(
			app.nzbSystem.ImporterService(),
			app.nzbSystem.MetadataReader(),
			app.playbackService,
			app.settings.Transmux.FFprobePath,
			localBaseURL,
			app.settings.WebDAV.Prefix,
			app.settings.WebDAV.Username,
			app.settings.WebDAV.Password,
		)
	}

	// Wire up prequeue handler with video prober, HLS creator, metadata prober, user settings, and config
	// This allows prequeue to detect Dolby Vision/HDR10, create HLS sessions, and select tracks with proper defaults
	if app.videoHandler != nil {
		app.prequeueHandler.SetVideoProber(app.videoHandler)
		app.prequeueHandler.SetHLSCreator(app.videoHandler)
		app.prequeueHandler.SetMetadataProber(app.videoHandler)
		app.prequeueHandler.SetFullProber(app.videoHandler) // Combined prober for single ffprobe call
		app.prequeueHandler.SetUserSettingsService(app.userSettingsService)
		app.prequeueHandler.SetContentPreferencesService(app.contentPreferencesService)
		app.indexerService.SetTitlePresetProvider(app.qualityPresetService) // preset memory per title and device
		app.prequeueHandler.SetTitlePresetMemory(app.qualityPresetService)
		app.prequeueHandler.SetClientSettingsService(app.clientSettingsService)
		app.prequeueHandler.SetConfigManager(app.cfgManager)
		app.prequeueHandler.SetMetadataService(app.metadataService)      // For episode counting in pack size filtering
		app.prequeueHandler.SetMovieMetadataService(app.metadataService) // For movie anime detection
		// Manual source resolve shares prequeue's track selection (includeTrackSelection).
		app.playbackHandler.SetVideoProber(app.videoHandler)
		app.playbackHandler.SetTrackPreferenceResolver(app.prequeueHandler.TrackPreferenceResolver())

		// Wire up subtitle pre-extraction for direct streaming (SDR content)
		if subtitleMgr := app.videoHandler.GetSubtitleExtractManager(); subtitleMgr != nil {
			app.prequeueHandler.SetSubtitleExtractor(subtitleMgr)
			app.playbackHandler.SetSubtitleExtractor(subtitleMgr)
			app.playbackHandler.SetVideoProber(app.videoHandler) // For probing subtitle streams
			log.Printf("[main] Subtitle pre-extraction configured for prequeue and playback handlers")
		}
		log.Printf("[main] Prequeue handler configured with video prober, HLS creator, full prober, user settings, client settings, config, and metadata")

		// Configure credits detection
		creditsDetector := credits.NewDetector()
		app.videoHandler.SetCreditsDetector(creditsDetector)
		log.Printf("[main] Credits detector configured")

		// Configure video handler with user settings for HDR/DV policy checks
		app.videoHandler.SetUserSettingsService(app.userSettingsService)
		app.videoHandler.SetClientSettingsService(app.clientSettingsService)
		app.videoHandler.SetConfigManager(app.cfgManager)
		app.videoHandler.SetUsersService(app.userService)
		app.videoHandler.SetAccountsService(app.accountsService)
		app.videoHandler.SetLibraryAccessService(app.libraryAccessService)
	}

	app.liveHandler = handlers.NewLiveHandler(nil, app.settings.Transmux.Enabled, app.settings.Transmux.FFmpegPath, app.settings.Live.PlaylistCacheTTLHours, app.settings.Live.ProbeSizeMB, app.settings.Live.AnalyzeDurationSec, app.settings.Live.LowLatency, app.cfgManager, app.userSettingsService)
	app.liveHandler.SetUsersService(app.userService)
	app.liveHandler.SetHLSManager(app.videoHandler.GetHLSManager())
	app.videoHandler.RegisterHLSStreamSlots()
	// Live TV lineups: shown categories and channels, their names and order,
	// per server, household and profile.
	var liveLineupStore livelineup.Store
	if app.store != nil {
		liveLineupStore = app.store.LiveLineups()
	}
	app.liveLineupService = livelineup.NewService(liveLineupStore)
	app.liveHandler.SetLineups(app.liveLineupService)
	app.localMediaHandler = handlers.NewLocalMediaHandler(app.localMediaService, app.userService, app.settings.Transmux.Enabled)
	app.localMediaHandler.SetMetadataLanguageProviders(app.metadataService, app.cfgManager, app.userSettingsService)
	app.localMediaHandler.SetRemoteMediaService(app.remoteMediaService)
	app.localMediaHandler.SetLibraryAccessService(app.libraryAccessService)
	app.localMediaHandler.SetNZBFiles(app.playbackService, app.videoHandler)
	// Catalog titles a local library has play from there ("Library copy").
	app.prequeueHandler.SetLibraryCopies(app.localMediaHandler.FindLibraryCopy)
	app.userSettingsHandler.LocalMedia = app.localMediaService
	app.userSettingsHandler.SetPrequeueStore(app.prequeueHandler.GetStore())
	app.userSettingsHandler.SetSearchCacheClearer(app.indexerService)

	// Create EPG service and handler for Electronic Program Guide
	app.epgService = epg.NewService(app.settings.Cache.Directory, app.cfgManager)
	app.epgService.SetProfileHDHomeRunSources(func(current config.Settings) []config.LivePlaylistSource {
		var result []config.LivePlaylistSource
		for _, profile := range app.userService.ListAll() {
			if preferences, err := app.userSettingsService.Get(profile.ID); err == nil && preferences != nil {
				result = append(result, epg.ProfileHDHomeRunSources(preferences.LiveTV, current.Live)...)
			}
		}
		return result
	})
}
