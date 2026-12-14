package api

import (
	"net/http"
	"net/http/pprof"

	"novastream/handlers"
)

func (rr *routeRegistration) registerLiveSportsSharing() {

	// EPG (Electronic Program Guide) endpoints
	if rr.epgHandler != nil {
		rr.protected.HandleFunc("/live/epg/now", rr.epgHandler.GetNowPlaying).Methods(http.MethodGet, http.MethodPost)
		rr.protected.HandleFunc("/live/epg/now", rr.epgHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/live/epg/schedule", rr.epgHandler.GetSchedule).Methods(http.MethodGet)
		rr.protected.HandleFunc("/live/epg/schedule", rr.epgHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/live/epg/schedule/batch", rr.epgHandler.GetScheduleMultiple).Methods(http.MethodGet)
		rr.protected.HandleFunc("/live/epg/schedule/batch", rr.epgHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/live/epg/channel/{id}", rr.epgHandler.GetChannelSchedule).Methods(http.MethodGet)
		rr.protected.HandleFunc("/live/epg/channel/{id}", rr.epgHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/live/epg/status", rr.epgHandler.GetStatus).Methods(http.MethodGet)
		rr.protected.HandleFunc("/live/epg/status", rr.epgHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/live/epg/refresh", rr.epgHandler.Refresh).Methods(http.MethodPost)
		rr.protected.HandleFunc("/live/epg/refresh", rr.epgHandler.Options).Methods(http.MethodOptions)
	}

	// Sports scoreboard endpoints (ESPN-backed live scores + Live TV stream matching)
	if rr.sportsHandler != nil {
		rr.protected.HandleFunc("/sports/scoreboard", rr.sportsHandler.GetScoreboard).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/scoreboard", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/cricket/series", rr.sportsHandler.GetCricketSeries).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/cricket/series", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/leagues", rr.sportsHandler.GetLeagues).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/leagues", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/cycling", rr.sportsHandler.GetCycling).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/cycling", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/cycling/{race}/{year}/{stage}", rr.sportsHandler.GetCyclingStage).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/cycling/{race}/{year}/{stage}", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/standings/{league}", rr.sportsHandler.GetLeagueStandings).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/standings/{league}", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/motogp/standings", rr.sportsHandler.GetMotoGPStandings).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/motogp/standings", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/motogp/circuit/{event}", rr.sportsHandler.GetMotoGPCircuit).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/motogp/circuit/{event}", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/races", rr.sportsHandler.GetRaces).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/races", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/f1/archive/{event}/{session}", rr.sportsHandler.GetF1Archive).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/f1/archive/{event}/{session}", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/races/{league}/{event}/{session}", rr.sportsHandler.GetRaceSession).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/races/{league}/{event}/{session}", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/hub", rr.sportsHandler.GetHub).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/hub", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/settings", rr.sportsHandler.GetSettings).Methods(http.MethodGet)
		rr.protected.Handle("/sports/settings", masterOnlySportsMutation(rr.sportsHandler.PutSettings)).Methods(http.MethodPut)
		rr.protected.HandleFunc("/sports/settings", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.Handle("/sports/logo-cache/clear", masterOnlySportsMutation(rr.sportsHandler.ClearLogoCache)).Methods(http.MethodPost)
		rr.protected.HandleFunc("/sports/logo-cache/clear", rr.sportsHandler.Options).Methods(http.MethodOptions)
		// Public like /images/proxy above - browser <img> tags can't attach an Authorization
		// header, and this only ever proxies a host-allowlisted (*.espncdn.com) URL, so
		// auth wasn't protecting anything real here - it was just silently 401ing every
		// logo request instead.
		rr.api.HandleFunc("/sports/logo", rr.sportsHandler.GetLogo).Methods(http.MethodGet, http.MethodHead)
		rr.api.HandleFunc("/sports/logo", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/live/search", rr.sportsHandler.SearchLiveHub).Methods(http.MethodGet)
		rr.protected.HandleFunc("/live/search", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/status", rr.sportsHandler.GetStatus).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/status", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.Handle("/sports/refresh", masterOnlySportsMutation(rr.sportsHandler.Refresh)).Methods(http.MethodPost)
		rr.protected.HandleFunc("/sports/refresh", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/game/{id}", rr.sportsHandler.GetGame).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/game/{id}", rr.sportsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/game/{id}/streams", rr.sportsHandler.GetGameStreams).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/game/{id}/streams", rr.sportsHandler.Options).Methods(http.MethodOptions)
	}

	// Sports Team Channels endpoints ("Manage Team Channels": persisted primary/backup
	// channel links per team). Static "linked-channels" route registered before the
	// {teamId} wildcard routes so gorilla/mux doesn't treat it as a team ID.
	if rr.sportsLinksHandler != nil {
		rr.protected.HandleFunc("/sports/leagues/{leagueId}/auto-link/preview", rr.sportsLinksHandler.PreviewAutoLinks).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/leagues/{leagueId}/auto-link/preview", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.Handle("/sports/leagues/{leagueId}/auto-link/apply", masterOnlySportsMutation(rr.sportsLinksHandler.ApplyAutoLinks)).Methods(http.MethodPost)
		rr.protected.HandleFunc("/sports/leagues/{leagueId}/auto-link/apply", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/teams", rr.sportsLinksHandler.GetTeams).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/teams", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/teams/linked-channels", rr.sportsLinksHandler.GetLinkedChannels).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/teams/linked-channels", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/teams/{teamId}/links", rr.sportsLinksHandler.GetTeamLinks).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/teams/{teamId}/links", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/sports/teams/{teamId}/channel-suggestions", rr.sportsLinksHandler.GetChannelSuggestions).Methods(http.MethodGet)
		rr.protected.HandleFunc("/sports/teams/{teamId}/channel-suggestions", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.Handle("/sports/teams/{teamId}/links/primary", masterOnlySportsMutation(rr.sportsLinksHandler.SetPrimaryLink)).Methods(http.MethodPut)
		rr.protected.HandleFunc("/sports/teams/{teamId}/links/primary", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.Handle("/sports/teams/{teamId}/links/backup", masterOnlySportsMutation(rr.sportsLinksHandler.AddBackupLink)).Methods(http.MethodPost)
		rr.protected.HandleFunc("/sports/teams/{teamId}/links/backup", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.Handle("/sports/teams/{teamId}/links/reorder", masterOnlySportsMutation(rr.sportsLinksHandler.ReorderBackups)).Methods(http.MethodPut)
		rr.protected.HandleFunc("/sports/teams/{teamId}/links/reorder", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
		rr.protected.Handle("/sports/teams/{teamId}/links/{linkId}", masterOnlySportsMutation(rr.sportsLinksHandler.DeleteLink)).Methods(http.MethodDelete)
		rr.protected.HandleFunc("/sports/teams/{teamId}/links/{linkId}", rr.sportsLinksHandler.Options).Methods(http.MethodOptions)
	}

	// VOD stream usage endpoint
	rr.protected.HandleFunc("/stream-usage", rr.videoHandler.GetStreamUsage).Methods(http.MethodGet)
	rr.protected.HandleFunc("/stream-usage", handleOptions).Methods(http.MethodOptions)

	// One-time shareable playback link creation (recipient opens at /share/{token})
	if rr.shareHandler != nil {
		rr.protected.HandleFunc("/share/create", rr.shareHandler.Create).Methods(http.MethodPost, http.MethodOptions)
	}

	// Video streaming endpoints
	rr.protected.HandleFunc("/video/stream", rr.videoHandler.StreamVideo).Methods(http.MethodGet, http.MethodHead, http.MethodOptions)
	rr.protected.HandleFunc("/video/stream/{displayName}", rr.videoHandler.StreamVideo).Methods(http.MethodGet, http.MethodHead, http.MethodOptions)
	rr.protected.HandleFunc("/video/live/quality", rr.videoHandler.ProbeLiveQuality).Methods(http.MethodPost)
	rr.protected.HandleFunc("/video/live/quality", handleOptions).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/video/metadata", RateLimitHandlerFunc(rr.probeLimiter, rr.videoHandler.ProbeVideo)).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/direct-url", rr.videoHandler.GetDirectURL).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/share-progress", rr.videoHandler.UpdateSharePlaybackProgress).Methods(http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/cropdetect", RateLimitHandlerFunc(rr.probeLimiter, rr.videoHandler.CropDetect)).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/thumbnails/start", RateLimitHandlerFunc(rr.probeLimiter, rr.videoHandler.StartThumbnails)).Methods(http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/thumbnails/status", rr.videoHandler.GetThumbnailsStatus).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/thumbnails/image/{key}/{file}", rr.videoHandler.ServeThumbnailImage).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/credits/detect", rr.videoHandler.DetectCredits).Methods(http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/segments", rr.videoHandler.GetIntroSegments).Methods(http.MethodGet, http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/credits/status", rr.videoHandler.GetCreditsStatus).Methods(http.MethodGet, http.MethodOptions)

	// HLS streaming endpoints for Dolby Vision
	rr.protected.HandleFunc("/video/hls/start", RateLimitHandlerFunc(rr.hlsStartLimiter, rr.videoHandler.StartHLSSession)).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/master.m3u8", rr.videoHandler.ServeHLSMasterPlaylist).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/stream.m3u8", rr.videoHandler.ServeHLSPlaylist).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/subtitle-{track}.m3u8", rr.videoHandler.ServeHLSSubtitlePlaylist).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/subtitles-{track}.vtt", rr.videoHandler.ServeHLSSubtitleTrack).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/subtitles.vtt", rr.videoHandler.ServeHLSSubtitles).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/captions.srt", rr.videoHandler.ServeHLSLiveCaptions).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/cc-status", rr.videoHandler.GetHLSLiveCCStatus).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/keepalive", rr.videoHandler.KeepAliveHLSSession).Methods(http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/live-encode", rr.videoHandler.ForceLiveEncodeHLSSession).Methods(http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/stop", rr.videoHandler.StopHLSSession).Methods(http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/status", rr.videoHandler.GetHLSSessionStatus).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/seek", rr.videoHandler.SeekHLSSession).Methods(http.MethodPost, http.MethodOptions)
	rr.protected.HandleFunc("/video/hls/{sessionID}/{segment}", rr.videoHandler.ServeHLSSegment).Methods(http.MethodGet, http.MethodOptions)

	// Standalone subtitle extraction endpoints (for non-HLS streams)
	rr.protected.HandleFunc("/video/subtitles/tracks", rr.videoHandler.ProbeSubtitleTracks).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/subtitles/start", rr.videoHandler.StartSubtitleExtract).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/subtitles/{sessionID}/subtitles.vtt", rr.videoHandler.ServeExtractedSubtitles).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/video/subtitles/{sessionID}/subtitles.ass", rr.videoHandler.ServeExtractedSubtitles).Methods(http.MethodGet, http.MethodOptions)

	// Subtitle search endpoints (using subliminal)
	rr.protected.HandleFunc("/subtitles/search", rr.subtitlesHandler.Search).Methods(http.MethodGet)
	rr.protected.HandleFunc("/subtitles/search", rr.subtitlesHandler.Options).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/subtitles/download", rr.subtitlesHandler.Download).Methods(http.MethodGet)
	rr.protected.HandleFunc("/subtitles/download", rr.subtitlesHandler.Options).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/subtitles/translate", rr.subtitlesHandler.Translate).Methods(http.MethodGet)
	rr.protected.HandleFunc("/subtitles/translate", rr.subtitlesHandler.Options).Methods(http.MethodOptions)

	rr.protected.HandleFunc("/debug/log", rr.debugHandler.Capture).Methods(http.MethodPost, http.MethodOptions)

	// Log submission endpoint
	rr.protected.HandleFunc("/logs/submit", rr.logsHandler.Submit).Methods(http.MethodPost)
	rr.protected.HandleFunc("/logs/submit", rr.logsHandler.Options).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/logs/frontend", rr.logsHandler.UploadFrontendLogs).Methods(http.MethodPost)
	rr.protected.HandleFunc("/logs/frontend", rr.logsHandler.Options).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/logs/database", rr.logsHandler.SubmitDatabaseSnapshot).Methods(http.MethodPost)
	rr.protected.HandleFunc("/logs/database", rr.logsHandler.Options).Methods(http.MethodOptions)

	// Version endpoint (public)
	versionHandler := handlers.NewVersionHandler()
	rr.api.HandleFunc("/version", versionHandler.GetVersion).Methods(http.MethodGet, http.MethodOptions)

	updatesHandler := handlers.NewUpdatesHandler()
	rr.protected.HandleFunc("/updates/status", updatesHandler.Status).Methods(http.MethodGet)
	rr.protected.HandleFunc("/updates/status", updatesHandler.Options).Methods(http.MethodOptions)

	// Create the monitoring handler once so the admin endpoint and Homepage
	// integration share the exact same active-stream aggregation.
	adminHandler := handlers.NewAdminHandler(rr.videoHandler.GetHLSManager())
	adminHandler.SetProgressService(rr.historyHandler.Service)
	adminHandler.SetUserService(rr.usersSvc)

	// Homepage dashboard integration endpoint (requires API key)
	homepageHandler := handlers.NewHomepageHandler(rr.accountsSvc)
	homepageHandler.SetUserService(rr.usersSvc)
	homepageHandler.SetStreamsProvider(adminHandler)
	homepageHandler.SetMetadataService(rr.metadataHandler.Service)
	homepageHandler.SetAPIKey(rr.homepageAPIKey)
	rr.api.HandleFunc("/homepage", homepageHandler.GetStats).Methods(http.MethodGet, http.MethodOptions)
	rr.protected.HandleFunc("/dashboard/shelf", homepageHandler.GetDashboardShelf).Methods(http.MethodGet, http.MethodOptions)

	// Static assets endpoint (public - rating icons, etc.)
	staticHandler := handlers.NewStaticHandler()
	rr.api.PathPrefix("/static/").Handler(http.StripPrefix("/api/static/", staticHandler))
	rr.api.HandleFunc("/branding/images/{slot}", rr.settingsHandler.ServeBrandingImage).Methods(http.MethodGet, http.MethodHead)

	// Image proxy endpoint (public - no auth required for image loading)
	if rr.imageHandler != nil {
		rr.protected.HandleFunc("/images/warm", rr.imageHandler.Warm).Methods(http.MethodPost)
		rr.protected.HandleFunc("/images/warm", rr.imageHandler.Options).Methods(http.MethodOptions)
		rr.api.HandleFunc("/images/proxy", rr.imageHandler.Proxy).Methods(http.MethodGet, http.MethodHead)
		rr.api.HandleFunc("/images/proxy", rr.imageHandler.Options).Methods(http.MethodOptions)
		rr.api.HandleFunc("/images/gif-first-frame", rr.imageHandler.GIFFirstFrame).Methods(http.MethodGet, http.MethodHead)
		rr.api.HandleFunc("/images/gif-first-frame", rr.imageHandler.Options).Methods(http.MethodOptions)
	}

	// Admin endpoints for monitoring (master only)
	rr.adminRouter = rr.protected.PathPrefix("/admin").Subrouter()
	rr.adminRouter.Use(MasterOnlyMiddleware())
	rr.adminRouter.HandleFunc("/streams", adminHandler.GetActiveStreams).Methods(http.MethodGet, http.MethodOptions)
	rr.adminRouter.HandleFunc("/restart", adminHandler.RestartServer).Methods(http.MethodPost)
	rr.adminRouter.HandleFunc("/restart", handleOptions).Methods(http.MethodOptions)

	// Pprof debug endpoints for profiling (localhost only, no auth required for debugging)
	// These are essential for diagnosing production issues and are safe since they're read-only
	rr.pprofRouter = rr.api.PathPrefix("/debug/pprof").Subrouter()
	rr.pprofRouter.Use(directLoopbackOnlyMiddleware)
	rr.pprofRouter.HandleFunc("/", pprof.Index)
	rr.pprofRouter.HandleFunc("/cmdline", pprof.Cmdline)
	rr.pprofRouter.HandleFunc("/profile", pprof.Profile)
	rr.pprofRouter.HandleFunc("/symbol", pprof.Symbol)
	rr.pprofRouter.HandleFunc("/trace", pprof.Trace)
	rr.pprofRouter.HandleFunc("/allocs", pprof.Handler("allocs").ServeHTTP)
	rr.pprofRouter.HandleFunc("/block", pprof.Handler("block").ServeHTTP)
	rr.pprofRouter.HandleFunc("/goroutine", pprof.Handler("goroutine").ServeHTTP)
}
