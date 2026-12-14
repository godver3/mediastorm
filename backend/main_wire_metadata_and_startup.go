package main

import (
	"context"
	"log"
	"time"

	"novastream/handlers"
	"novastream/services/calendar"
	"novastream/services/history"
	"novastream/services/jellyfin"
	"novastream/services/letterboxd"
	"novastream/services/libraryaccess"
	"novastream/services/localmedia"
	"novastream/services/mdblist"
	"novastream/services/notifications"
	"novastream/services/plex"
	"novastream/services/remotemedia"
	"novastream/services/watchlist"
)

import ()

func (app *serverApp) wireMetadataAndStartup() {
	// Wire up users service to metadata handler for kids profile filtering
	app.metadataHandler.SetUsersService(app.userService)
	app.metadataHandler.SetAccountsService(app.accountsService)
	// Wire up watchlist service to metadata handler for AI recommendations
	app.metadataHandler.SetWatchlistService(app.watchlistService)
	app.metadataHandler.SetTraktClient(app.traktClient)
	app.metadataHandler.SetSimklClient(app.simklClient)
	mdblistListsClient := mdblist.NewListsClient(app.settings.MDBList.APIKey)
	app.metadataHandler.SetMDBListListsClient(mdblistListsClient)
	app.settingsHandler.SetMDBListListsClient(mdblistListsClient)
	app.metadataHandler.SetLetterboxdClient(letterboxd.NewClient())

	// Enrich missing artwork for existing watchlist items (one-time, background).
	// Warms the metadata cache for externally-synced items (Trakt/MDBList/Plex)
	// that arrive with only IDs, so their thumbnails populate without a manual
	// remove-and-re-add.
	go func() {
		var userIDs []string
		for _, u := range app.userService.ListAll() {
			userIDs = append(userIDs, u.ID)
		}
		app.watchlistHandler.EnrichMissingArtwork(userIDs)
	}()

	app.historyHandler = handlers.NewHistoryHandler(app.historyService, app.userService, *app.demoMode)
	app.displayListHandler.SetHistoryHandler(app.historyHandler)
	app.plexClient = plex.NewClient(plex.GenerateClientID())
	app.jellyfinClient = jellyfin.NewClient()
	app.localMediaService, app.err = localmedia.NewService(app.store, app.metadataService, app.settings.Transmux.FFprobePath)
	if app.err != nil {
		log.Fatalf("failed to initialise local media service: %v", app.err)
	}
	app.localMediaProvider = localmedia.NewProvider(app.localMediaService)
	app.remoteMediaService, app.err = remotemedia.NewService(app.store, app.cfgManager, app.plexClient, app.jellyfinClient)
	if app.err != nil {
		log.Fatalf("failed to initialise remote media service: %v", app.err)
	}
	app.libraryAccessService = libraryaccess.New(app.store.LibraryAccess(), app.store.LocalMedia(), app.store.RemoteMedia())
	remotePlaybackReporter := remotemedia.NewPlaybackReporter(app.remoteMediaService)
	remotePlaybackReporter.SetUserService(app.userService)
	log.Printf("[startup] phase=media-and-scrobble-services duration=%s", time.Since(app.startupPhaseStarted))
	app.startupPhaseStarted = time.Now()
	multiRTScrobbler := history.NewMultiRealTimeScrobbler(
		app.scrobbleTracker,
		app.mdblistRTScrobbler,
		app.simklRTScrobbler,
		app.scrobRTScrobbler,
	)
	app.historyService.SetTraktRealTimeScrobbler(multiRTScrobbler)
	app.historyService.SetRealtimePlaybackObserver(remotePlaybackReporter)
	toScrobbleStartDelay := func(seconds int) time.Duration {
		if seconds < 0 {
			seconds = 0
		} else if seconds > 3600 {
			seconds = 3600
		}
		return time.Duration(seconds) * time.Second
	}
	app.historyService.SetScrobbleStartDelayResolver(func(userID, clientID string) time.Duration {
		if clientID != "" {
			if deviceSettings, err := app.clientSettingsService.Get(clientID, userID); err == nil &&
				deviceSettings != nil && deviceSettings.ScrobbleStartDelaySeconds != nil {
				return toScrobbleStartDelay(*deviceSettings.ScrobbleStartDelaySeconds)
			}
		}
		if profileSettings, err := app.userSettingsService.Get(userID); err == nil &&
			profileSettings != nil && profileSettings.Playback.ScrobbleStartDelaySeconds != nil {
			return toScrobbleStartDelay(*profileSettings.Playback.ScrobbleStartDelaySeconds)
		}
		globalSettings, err := app.cfgManager.Load()
		if err != nil {
			return 0
		}
		return toScrobbleStartDelay(globalSettings.Playback.ScrobbleStartDelaySeconds)
	})
	watchlistAutoRemover := watchlist.NewAutoRemover(app.watchlistService, func(userID string) (string, string) {
		var movies, shows string
		if globalSettings, err := app.cfgManager.Load(); err == nil {
			movies, shows = globalSettings.Playback.WatchlistAutoRemoveMovies, globalSettings.Playback.WatchlistAutoRemoveShows
		}
		if profileSettings, err := app.userSettingsService.Get(userID); err == nil && profileSettings != nil {
			if v := profileSettings.Playback.WatchlistAutoRemoveMovies; v != "" {
				movies = v
			}
			if v := profileSettings.Playback.WatchlistAutoRemoveShows; v != "" {
				shows = v
			}
		}
		return movies, shows
	}, app.historyService.IsSeriesFullyWatched)
	app.historyService.SetWatchEventObserver(watchlistAutoRemover.HandleWatchEvent)
	app.remoteMediaProvider = remotemedia.NewProvider(app.remoteMediaService)

	// Startup handler bundles multiple API calls for low-power devices
	app.startupHandler = handlers.NewStartupHandler(
		app.userSettingsService, app.watchlistService, app.historyService,
		app.metadataService, app.cfgManager, app.userService,
	)
	app.startupHandler.SetUsersProvider(app.userService)
	app.startupHandler.SetLocalMedia(app.localMediaService)
	app.startupHandler.SetHiddenItemsService(app.hiddenItemsService)
	app.startupHandler.SetCustomListsService(app.customListsService)
	app.startupHandler.SetDisplayListHandler(app.displayListHandler)
	app.startupHandler.SetClientSettingsProvider(app.clientSettingsService)

	// Details bundle handler bundles details-page API calls for low-power devices
	app.detailsBundleHandler = handlers.NewDetailsBundleHandler(
		app.metadataService, app.historyService, app.contentPreferencesService, app.userService,
	)
	app.detailsBundleHandler.SetConfigManager(app.cfgManager)
	app.detailsBundleHandler.SetUserSettingsProvider(app.userSettingsService)
	app.detailsBundleHandler.SetWatchlistService(app.watchlistService)
	app.detailsBundleHandler.SetKidsGate(app.metadataHandler)

	// Calendar service provides upcoming content from watchlist, history, and MDBList
	app.calendarService = calendar.New(app.metadataService, app.watchlistService, app.historyService, app.userSettingsService, app.userService)
	if app.store != nil {
		// Serve the last persisted calendars immediately after a restart; the
		// background refresh then only rebuilds profiles whose entry is old.
		app.calendarService.SetStore(app.store.UserCalendars())
		calendarLoadCtx, cancelCalendarLoad := context.WithTimeout(context.Background(), 20*time.Second)
		app.calendarService.LoadPersisted(calendarLoadCtx)
		cancelCalendarLoad()
	}
	app.notificationService = notifications.New(app.store.Notifications(), notifications.WithProfiles(app.userService), notifications.WithClients(app.clientsService),
		notifications.WithMasterCheck(func(profileID string) bool {
			profile, ok := app.userService.Get(profileID)
			if !ok {
				return false
			}
			account, ok := app.accountsService.Get(profile.AccountID)
			return ok && account.IsMaster
		}))
}
