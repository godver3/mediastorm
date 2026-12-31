package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"novastream/api"
	"novastream/config"
	"novastream/handlers"
	"novastream/internal/importer"
	"novastream/internal/jellyfinbridge"
	"novastream/internal/plexbridge"
	"novastream/models"
	"novastream/services/trackselect"
)

// jellyfinBridgeSettings are the current ones of the Jellyfin bridge, with the
// server-wide switches that some of its own inherit.
func (app *serverApp) jellyfinBridgeSettings() (config.JellyfinBridgeSettings, error) {
	current, err := app.cfgManager.Load()
	bridge := current.JellyfinBridge
	bridge.ServerVideoCopy = current.Transmux.DisableVideoTranscoding
	bridge.ServerAudioCopy = current.Transmux.DisableAudioTranscoding
	bridge.ServerAvoidVideoTranscoding = current.Transmux.AvoidVideoTranscoding
	return bridge, err
}

func (app *serverApp) registerAccountMediaAndShareRoutes() {
	app.r.HandleFunc("/account/api/history/continue", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetContinueWatching)).Methods(http.MethodGet)

	// Protected account routes - media libraries
	app.r.HandleFunc("/account/api/library/libraries", app.adminUIHandler.RequireAuth(app.adminUIHandler.ListLocalMediaLibraries)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/libraries", app.adminUIHandler.RequireAuth(app.adminUIHandler.CreateLocalMediaLibrary)).Methods(http.MethodPost)
	app.r.HandleFunc("/account/api/library/libraries/{libraryID}/access", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.SetLibraryAccess)).Methods(http.MethodPut)
	app.r.HandleFunc("/account/api/library/libraries/{libraryID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.UpdateLocalMediaLibrary)).Methods(http.MethodPut)
	app.r.HandleFunc("/account/api/library/libraries/{libraryID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.DeleteLocalMediaLibrary)).Methods(http.MethodDelete)
	app.r.HandleFunc("/account/api/library/libraries/{libraryID}/scan", app.adminUIHandler.RequireAuth(app.adminUIHandler.ScanLocalMediaLibrary)).Methods(http.MethodPost)
	app.r.HandleFunc("/account/api/library/libraries/{libraryID}/items", app.adminUIHandler.RequireAuth(app.adminUIHandler.ListLocalMediaItems)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/libraries/{libraryID}/groups", app.adminUIHandler.RequireAuth(app.adminUIHandler.ListLocalMediaGroups)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/items/{itemID}/artwork/{kind}", app.adminUIHandler.RequireAuth(app.adminUIHandler.GetRemoteMediaArtwork)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/items/{itemID}/playback", app.adminUIHandler.RequireAuth(app.localMediaHandler.GetPlayback)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/search", app.adminUIHandler.RequireAuth(app.adminUIHandler.SearchLocalMediaMetadata)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/fs", app.adminUIHandler.RequireAuth(app.adminUIHandler.BrowseLocalMediaDirectories)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/remote/discover", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.DiscoverRemoteMediaLibraries)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/remote/servers", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.DiscoverRemoteMediaServers)).Methods(http.MethodGet)
	app.r.HandleFunc("/account/api/library/remote/verify", app.adminUIHandler.RequireMasterAuth(app.adminUIHandler.VerifyRemoteMediaServer)).Methods(http.MethodPost)
	app.r.HandleFunc("/account/api/library/items/{itemID}/match", app.adminUIHandler.RequireAuth(app.adminUIHandler.UpdateLocalMediaItemMatch)).Methods(http.MethodPut)
	app.r.HandleFunc("/account/api/library/items/{itemID}", app.adminUIHandler.RequireAuth(app.adminUIHandler.DeleteLocalMediaItem)).Methods(http.MethodDelete)

	fmt.Println("👤 Account management available at /account")
	log.Printf("[startup] phase=account-routes duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()

	// Dedicated browser player handoff backed by the server-side HLS web player.
	webPlaybackHandler := handlers.NewWebPlaybackHandler(app.userService, app.sessionsService, app.settings.Server.BasePath)
	webPlaybackHandler.Branding = app.settingsHandler
	app.r.Handle("/watch/playback.html", webPlaybackHandler).Methods(http.MethodGet, http.MethodHead)

	// One-time share link consumption (public, no auth — opening mints a scoped session).
	app.r.HandleFunc("/share/{token}", app.shareHandler.Open).Methods(http.MethodGet)
	api.RegisterWatchPartyPageRoutes(app.r, app.watchPartyHandler)

	// Retired Expo web export, for local side-by-side comparison only. Registered
	// before /watch/ so its /watch/_expo/ chunk route wins. Not in the
	// image; served only when STRMR_WEB_LEGACY_DIR or a local frontend/dist exists.
	if legacyDir := handlers.ResolveLegacyWebAppDir(); legacyDir != "" {
		legacyHandler := handlers.NewWebAppHandler(legacyDir, "/watch-legacy")
		legacyHandler.Branding = app.settingsHandler
		legacyHandler.IndexPathRewrite = &handlers.PathRewrite{From: "/watch/", To: "/watch-legacy/"}
		app.r.Handle("/watch-legacy", legacyHandler).Methods(http.MethodGet, http.MethodHead)
		app.r.PathPrefix("/watch-legacy/").Handler(legacyHandler).Methods(http.MethodGet, http.MethodHead)
		// The export's JS still requests lazy chunks under /watch/_expo/ (its build-time base).
		app.r.PathPrefix("/watch/_expo/").Handler(handlers.NewWebAppHandler(legacyDir, "/watch")).Methods(http.MethodGet, http.MethodHead)
		fmt.Printf("🎬 Legacy Expo web app available at /watch-legacy (%s)\n", legacyDir)
	} else {
		app.r.Handle("/watch-legacy", http.NotFoundHandler())
		app.r.PathPrefix("/watch-legacy/").Handler(http.NotFoundHandler())
	}

	// Consumer web client built from web/ (STRMR_WEB_APP_DIR, else web/dist).
	webAppHandler := handlers.NewWebAppHandler(handlers.ResolveWebAppDir(), "/watch")
	webAppHandler.Branding = app.settingsHandler
	app.r.Handle("/watch", webAppHandler).Methods(http.MethodGet, http.MethodHead)
	app.r.PathPrefix("/watch/").Handler(webAppHandler).Methods(http.MethodGet, http.MethodHead)
	fmt.Println("🎬 Web app available at /watch")

	// The web client was previewed at /watch-next before the cutover; keep old links working.
	webNextRedirect := handlers.NewWebAppRedirectHandler("/watch-next", "/watch")
	app.r.Handle("/watch-next", webNextRedirect).Methods(http.MethodGet, http.MethodHead)
	app.r.PathPrefix("/watch-next/").Handler(webNextRedirect).Methods(http.MethodGet, http.MethodHead)

	fmt.Println("🎬 Web playback handoff available at /watch/playback.html")

	app.r.HandleFunc("/favicon.ico", app.settingsHandler.ServeWebIcon).Methods(http.MethodGet, http.MethodHead)
	app.r.HandleFunc("/apple-touch-icon.png", app.settingsHandler.ServeAppleTouchIcon).Methods(http.MethodGet, http.MethodHead)
	app.r.HandleFunc("/apple-touch-icon-precomposed.png", app.settingsHandler.ServeAppleTouchIcon).Methods(http.MethodGet, http.MethodHead)

	// Redirect root to admin dashboard
	app.r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusFound)
	}).Methods(http.MethodGet)

	// Mount WebDAV handler if enabled
	if app.webdavHandler != nil {
		app.r.PathPrefix(app.settings.WebDAV.Prefix + "/").Handler(app.webdavHandler)
		fmt.Printf("✅ WebDAV mounted at %s\n", app.settings.WebDAV.Prefix)
	}

	// Remote usenet engine API: lets another mediastorm instance use this
	// backend's built-in usenet engine (env-gated, not an admin setting).
	if engineServer, err := handlers.NewUsenetEngineServer(os.Getenv(handlers.EngineServerKeyEnv), func(ctx context.Context, fileName string, nzb []byte) (string, error) {
		importerSvc := app.nzbSystem.ImporterService()
		if importerSvc == nil {
			return "", fmt.Errorf("importer service not configured")
		}
		return importerSvc.ProcessNZBImmediatelyWithSource(ctx, fileName, nzb, importer.ResolvedNZBSource{
			Title: strings.TrimSuffix(fileName, ".nzb"),
		})
	}); err != nil {
		log.Printf("[engine-server] disabled: %v", err)
	} else if engineServer != nil {
		if app.webdavHandler == nil {
			log.Printf("[engine-server] warning: WebDAV is disabled, remote instances cannot stream completed jobs")
		}
		app.r.Handle("/internal/usenet-engine/api", engineServer).Methods(http.MethodGet, http.MethodPost)
		fmt.Println("✅ Remote usenet engine API enabled at /internal/usenet-engine/api")
	}

	// Jellyfin bridge: a separate listener that lets stock Jellyfin clients
	// sign in with a mediastorm profile, browse and play. It only runs while
	// enabled (admin Integrations page), which starts and stops it live.
	{
		app.jellyfinBridge.Configure(jellyfinbridge.Deps{
			CacheDir:             app.settings.Cache.Directory,
			Accounts:             app.accountsService,
			Users:                app.userService,
			Sessions:             app.sessionsService,
			Metadata:             app.metadataService,
			History:              app.historyService,
			Watchlist:            app.watchlistService,
			CustomLists:          app.customListsService,
			WatchRooms:           bridgeWatchRooms(app.watchRoomsService),
			EPG:                  app.epgService,
			Calendar:             app.calendarService,
			SubtitleDone:         app.videoHandler.SubtitleExtractionDone,
			SubtitleFiles:        app.localMediaService.SubtitleFiles,
			Settings:             app.jellyfinBridgeSettings,
			ThumbnailsEnabled:    app.videoHandler.ThumbnailsEnabled,
			StopRequested:        handlers.GetStreamTracker().ShouldStopPlayback,
			RankingGeneration:    app.prequeueHandler.GetStore().Generation,
			RecordingFrame:       bridgeRecordingFrame(app.recordingsService),
			RecordingCommercials: bridgeRecordingCommercials(app.recordingsService),
			SelectTracks: func(profileID, clientID, titleID string, audio []models.AudioStreamInfo, subtitles []models.SubtitleStreamInfo) *models.TrackSelection {
				return trackselect.Select(audio, subtitles, app.playbackHandler.TrackPreferences.Resolve(profileID, clientID, titleID))
			},
			RecordingPlayback: bridgeRecordingPlayback(app.recordingsService),
			RecordingWatched:  bridgeRecordingWatched(app.recordingsService),
			QualityPresetsInUse: func() bool {
				if !app.qualityPresetService.InUse(context.Background()) {
					return false
				}
				current, err := app.cfgManager.Load()
				return err != nil || len(current.QualityPresets.PickerPresets) > 0
			},
			ThumbnailFrames: func(streamPath string) ([]jellyfinbridge.ThumbnailFrame, bool) {
				frames, done := app.videoHandler.ThumbnailFrames(streamPath)
				out := make([]jellyfinbridge.ThumbnailFrame, len(frames))
				for i, f := range frames {
					out[i] = jellyfinbridge.ThumbnailFrame{TimeSec: f.TimeSec, Path: f.Path}
				}
				return out, done
			},
			StreamPlan: func(hlsSessionID string) (jellyfinbridge.StreamPlan, bool) {
				plan, ok := app.videoHandler.HLSOutputPlan(hlsSessionID)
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
				health, ok := app.videoHandler.HLSSourceHealth(hlsSessionID)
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
				if current, err := app.cfgManager.Load(); err == nil {
					offset = current.Live.EPG.TimeOffsetMinutes
				}
				if app.userSettingsService != nil {
					if us, err := app.userSettingsService.Get(profileID); err == nil && us != nil && us.LiveTV.EPG != nil && us.LiveTV.EPG.TimeOffsetMinutes != nil {
						offset = *us.LiveTV.EPG.TimeOffsetMinutes
					}
				}
				return time.Duration(offset) * time.Minute
			},
			ProfilePinsEnforced: func() bool {
				current, err := app.cfgManager.Load()
				return err == nil && current.Security.EnforceProfilePins
			},
			PlaybackLanguages:    bridgePlaybackLanguages(app.cfgManager, app.userSettingsService),
			SetPlaybackLanguages: bridgeSetPlaybackLanguages(app.userSettingsService),
			ChannelFavorites:     bridgeChannelFavorites(app.userSettingsService),
			SetChannelFavorite:   bridgeSetChannelFavorite(app.userSettingsService),
			Handlers: jellyfinbridge.Handlers{
				Prequeue:          app.prequeueHandler.Prequeue,
				PrequeueStatus:    app.prequeueHandler.GetStatus,
				HLSStart:          app.videoHandler.StartHLSSession,
				LiveHLSStart:      app.videoHandler.StartLiveHLSSession,
				HLSMaster:         app.videoHandler.ServeHLSMasterPlaylist,
				HLSPlaylist:       app.videoHandler.ServeHLSPlaylist,
				HLSSegment:        app.videoHandler.ServeHLSSegment,
				HLSSubPlaylist:    app.videoHandler.ServeHLSSubtitlePlaylist,
				HLSSubTrack:       app.videoHandler.ServeHLSSubtitleTrack,
				HLSKeepAlive:      app.videoHandler.KeepAliveHLSSession,
				HLSStop:           app.videoHandler.StopHLSSession,
				Stream:            app.videoHandler.StreamVideo,
				LiveStream:        app.liveHandler.StreamChannel,
				SubtitleStart:     app.videoHandler.StartSubtitleExtract,
				SubtitleServe:     app.videoHandler.ServeExtractedSubtitles,
				LiveChannels:      app.liveHandler.GetChannels,
				LiveCatchup:       app.liveHandler.GetCatchup,
				ImageProxy:        app.imageHandler.Proxy,
				LocalLibraries:    app.localMediaHandler.ListLibraries,
				LocalGroups:       app.localMediaHandler.ListGroups,
				LocalItemPlayback: app.localMediaHandler.GetPlayback,
				LibraryArtwork:    app.localMediaHandler.GetArtwork,
				ProbeVideo:        app.videoHandler.ProbeVideo,
				SkipSegments:      app.videoHandler.GetIntroSegments,
				ThumbnailsStart:   app.videoHandler.StartThumbnails,
				IndexerSearch:     app.indexerHandler.Search,
				PlaybackResolve:   app.playbackHandler.Resolve,
				PlaybackQueue:     app.playbackHandler.QueueStatus,
				AdoptMigration:    app.prequeueHandler.AdoptMigration,
				// Without a recordings service the bridge offers no DVR.
				RecordingsList:      bridgeRecordings(app.recordingsService, app.recordingsHandler.List),
				RecordingCreateEPG:  bridgeRecordings(app.recordingsService, app.recordingsHandler.CreateEPG),
				RecordingCancel:     bridgeRecordings(app.recordingsService, app.recordingsHandler.Cancel),
				RecordingUpdate:     bridgeRecordings(app.recordingsService, app.recordingsHandler.UpdateRecording),
				RecordingDelete:     bridgeRecordings(app.recordingsService, app.recordingsHandler.Delete),
				RecordingRules:      bridgeRecordings(app.recordingsService, app.recordingsHandler.ListRules),
				RecordingRuleCreate: bridgeRecordings(app.recordingsService, app.recordingsHandler.CreateRule),
				RecordingRuleDelete: bridgeRecordings(app.recordingsService, app.recordingsHandler.DeleteRule),
				RecordingRuleUpdate: bridgeRecordings(app.recordingsService, app.recordingsHandler.UpdateRule),
				RecordingSettings:   bridgeRecordings(app.recordingsService, app.recordingsHandler.GetSettings),
				RecordingStorage:    bridgeRecordings(app.recordingsService, app.recordingsHandler.Storage),
				RecordingStream:     bridgeRecordings(app.recordingsService, app.recordingsHandler.Stream),
				QualityPresets:      app.qualityPresetsHandler.ClientList,
			},

			ManagedWebClient: app.jellyfinWeb.Dirs,
		}, func() (config.JellyfinBridgeSettings, error) {
			return jellyfinbridge.EnsureServerID(app.cfgManager, app.settings.Cache.Directory)
		})
		if app.settings.JellyfinBridge.Enabled {
			if err := app.jellyfinBridge.Apply(app.settings.JellyfinBridge); err == nil {
				fmt.Printf("🪼 Jellyfin bridge listening on port %d\n", app.jellyfinBridge.Status().Port)
			}
		}

		// Plex bridge: the same for Plex apps, translating for the Jellyfin
		// bridge's core, whose own listener may be off.
		app.plexBridge.Configure(plexbridge.Deps{
			CacheDir: app.settings.Cache.Directory,
			Core:     app.jellyfinBridge,
			Sessions: app.sessionsService,
			Users:    app.userService,
			Accounts: app.accountsService,
			Settings: func() (config.PlexBridgeSettings, error) {
				current, err := app.cfgManager.Load()
				return current.PlexBridge, err
			},
			Locked: func(profile string) bool {
				current, err := app.cfgManager.Load()
				return err == nil && current.Security.EnforceProfilePins && app.userService.HasPin(profile)
			},
			FFmpeg: func() string {
				current, _ := app.cfgManager.Load()
				return current.Transmux.FFmpegPath
			},
			Converts: func() bool { return app.videoHandler.GetHLSManager() != nil },
			KeepsAudio: func() bool {
				core, err := app.jellyfinBridgeSettings()
				return err == nil && core.AudioCopyOnly()
			},
			PlexTV: os.Getenv("MEDIASTORM_PLEXTV_URL"), // tests only
		})
		// Also while off: links of deleted profiles end nevertheless.
		_ = app.plexBridge.Apply(app.settings.PlexBridge) // logged, shown on the admin page
	}

	app.addr = fmt.Sprintf("%s:%d", app.settings.Server.Host, app.settings.Server.Port)
	fmt.Printf("Server starting on %s\n", app.addr)

	// Log warning if master account has default password
	if app.accountsService.HasDefaultPassword() {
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
	app.handler = app.r
}
