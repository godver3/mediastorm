package api

import (
	"net/http"
	"net/http/pprof"
	"runtime"

	"novastream/handlers"
)

func (rr *routeRegistration) registerDebugAndProfiles() {
	rr.pprofRouter.HandleFunc("/heap", pprof.Handler("heap").ServeHTTP)
	rr.pprofRouter.HandleFunc("/mutex", pprof.Handler("mutex").ServeHTTP)
	rr.pprofRouter.HandleFunc("/threadcreate", pprof.Handler("threadcreate").ServeHTTP)

	// Dev tools (localhost + docker hostname only, no auth required)
	devHandler := handlers.NewDevHandler("/root/mediastorm/docs")
	devRouter := rr.api.PathPrefix("/dev").Subrouter()
	devRouter.Use(directLoopbackOnlyMiddleware)
	devRouter.HandleFunc("/todo", devHandler.TodoEditor).Methods(http.MethodGet, http.MethodPost)

	// Runtime stats endpoint (localhost only, no auth required for debugging)
	runtimeRouter := rr.api.PathPrefix("/debug/runtime").Subrouter()
	runtimeRouter.Use(directLoopbackOnlyMiddleware)
	runtimeRouter.HandleFunc("", func(w http.ResponseWriter, r *http.Request) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{` +
			`"goroutines":` + itoa(runtime.NumGoroutine()) + `,` +
			`"heapAlloc":` + itoa64(m.HeapAlloc) + `,` +
			`"heapSys":` + itoa64(m.HeapSys) + `,` +
			`"heapInuse":` + itoa64(m.HeapInuse) + `,` +
			`"heapObjects":` + itoa64(m.HeapObjects) + `,` +
			`"stackInuse":` + itoa64(m.StackInuse) + `,` +
			`"stackSys":` + itoa64(m.StackSys) + `,` +
			`"mSpanInuse":` + itoa64(m.MSpanInuse) + `,` +
			`"mCacheInuse":` + itoa64(m.MCacheInuse) + `,` +
			`"numGC":` + itoa(int(m.NumGC)) + `,` +
			`"lastGC":` + itoa64(m.LastGC) + `,` +
			`"pauseTotalNs":` + itoa64(m.PauseTotalNs) + `,` +
			`"numCgoCall":` + itoa64(uint64(runtime.NumCgoCall())) + `,` +
			`"numCPU":` + itoa(runtime.NumCPU()) +
			`}`))
	}).Methods(http.MethodGet)

	// Runtime stats endpoint (master only, authenticated)
	rr.adminRouter.HandleFunc("/runtime", func(w http.ResponseWriter, r *http.Request) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{` +
			`"goroutines":` + itoa(runtime.NumGoroutine()) + `,` +
			`"heapAlloc":` + itoa64(m.HeapAlloc) + `,` +
			`"heapSys":` + itoa64(m.HeapSys) + `,` +
			`"heapObjects":` + itoa64(m.HeapObjects) + `,` +
			`"stackInuse":` + itoa64(m.StackInuse) + `,` +
			`"numGC":` + itoa(int(m.NumGC)) + `,` +
			`"lastGC":` + itoa64(m.LastGC) +
			`}`))
	}).Methods(http.MethodGet, http.MethodOptions)

	// User profile routes (with ownership validation)
	rr.profileProtected.HandleFunc("", rr.usersHandler.List).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("", RateLimitHandlerFunc(rr.profileCreateLimiter, rr.usersHandler.Create)).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}", rr.usersHandler.Rename).Methods(http.MethodPatch)
	rr.profileProtected.HandleFunc("/{userID}", rr.usersHandler.Delete).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/color", rr.usersHandler.SetColor).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/color", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/icon", rr.usersHandler.SetIconURL).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/icon", rr.usersHandler.ClearIconURL).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/icon", rr.usersHandler.ServeProfileIcon).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/icon", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/icon/upload", rr.usersHandler.UploadProfileIcon).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/icon/upload", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/pin", rr.usersHandler.SetPin).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/pin", rr.usersHandler.ClearPin).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/pin", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/pin/verify", RateLimitHandlerFunc(rr.pinVerifyLimiter, rr.usersHandler.VerifyPin)).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/pin/verify", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/trakt", rr.usersHandler.SetTraktAccount).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/trakt", rr.usersHandler.ClearTraktAccount).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/trakt", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/mdblist", rr.usersHandler.SetMdblistAccount).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/mdblist", rr.usersHandler.ClearMdblistAccount).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/mdblist", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/simkl", rr.usersHandler.SetSimklAccount).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/simkl", rr.usersHandler.ClearSimklAccount).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/simkl", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/kids-profile", rr.usersHandler.SetKidsProfile).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/kids-profile", rr.usersHandler.Options).Methods(http.MethodOptions)
	// Kids profile content restriction configuration
	rr.profileProtected.HandleFunc("/{userID}/kids/mode", rr.usersHandler.SetKidsMode).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/kids/mode", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/kids/rating", rr.usersHandler.SetKidsMaxRating).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/kids/rating", rr.usersHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/kids/lists", rr.usersHandler.SetKidsAllowedLists).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/kids/lists", rr.usersHandler.AddKidsAllowedList).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/kids/lists", rr.usersHandler.RemoveKidsAllowedList).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/kids/lists", rr.usersHandler.Options).Methods(http.MethodOptions)

	rr.profileProtected.HandleFunc("/{userID}/settings", rr.userSettingsHandler.GetSettings).Methods(http.MethodGet)
	registerSportsPreferenceRoutes(rr.profileProtected, rr.userSettingsHandler)
	rr.profileProtected.HandleFunc("/{userID}/settings/skipping", rr.userSettingsHandler.PatchSkipping).Methods(http.MethodPatch)
	rr.profileProtected.HandleFunc("/{userID}/settings/skipping", rr.userSettingsHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/settings", rr.userSettingsHandler.PutSettings).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/settings/frontend", rr.userSettingsHandler.PatchFrontendSetting).Methods(http.MethodPatch)
	rr.profileProtected.HandleFunc("/{userID}/settings/frontend", rr.userSettingsHandler.GetFrontendSettingState).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/settings/frontend", rr.userSettingsHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/settings", rr.userSettingsHandler.Options).Methods(http.MethodOptions)

	// Client device management routes
	if rr.clientsHandler != nil {
		// Registration endpoint (all authenticated users)
		rr.protected.HandleFunc("/clients/register", rr.clientsHandler.Register).Methods(http.MethodPost)
		rr.protected.HandleFunc("/clients/register", rr.clientsHandler.Options).Methods(http.MethodOptions)

		clientMessageRouter := rr.protected.PathPrefix("/clients").Subrouter()
		clientMessageRouter.Use(MasterOnlyMiddleware())
		clientMessageRouter.HandleFunc("/messages", rr.clientsHandler.SendMessage).Methods(http.MethodPost)
		clientMessageRouter.HandleFunc("/messages", rr.clientsHandler.Options).Methods(http.MethodOptions)

		// Client management (master only for list all, otherwise filtered by user)
		rr.protected.HandleFunc("/clients", rr.clientsHandler.List).Methods(http.MethodGet)
		rr.protected.HandleFunc("/clients", rr.clientsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/clients/{clientID}", rr.clientsHandler.Get).Methods(http.MethodGet)
		rr.protected.HandleFunc("/clients/{clientID}", rr.clientsHandler.Update).Methods(http.MethodPut)
		rr.protected.HandleFunc("/clients/{clientID}", rr.clientsHandler.Delete).Methods(http.MethodDelete)
		rr.protected.HandleFunc("/clients/{clientID}", rr.clientsHandler.Options).Methods(http.MethodOptions)

		// Client-specific filter settings
		rr.protected.HandleFunc("/clients/{clientID}/settings", rr.clientsHandler.GetSettings).Methods(http.MethodGet)
		rr.protected.HandleFunc("/clients/{clientID}/settings", rr.clientsHandler.UpdateSettings).Methods(http.MethodPut)
		rr.protected.HandleFunc("/clients/{clientID}/settings/frontend", rr.clientsHandler.PatchFrontendSetting).Methods(http.MethodPatch)
		rr.protected.HandleFunc("/clients/{clientID}/settings/frontend", rr.clientsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/clients/{clientID}/settings", rr.clientsHandler.Options).Methods(http.MethodOptions)

		// Client ping check (for device identification)
		rr.protected.HandleFunc("/clients/{clientID}/ping", rr.clientsHandler.CheckPing).Methods(http.MethodGet)
		rr.protected.HandleFunc("/clients/{clientID}/ping", rr.clientsHandler.Options).Methods(http.MethodOptions)

		rr.protected.HandleFunc("/clients/{clientID}/messages", rr.clientsHandler.CheckMessages).Methods(http.MethodGet)
		rr.protected.HandleFunc("/clients/{clientID}/messages", rr.clientsHandler.Options).Methods(http.MethodOptions)
	}

	rr.profileProtected.HandleFunc("/{userID}/watchlist", rr.watchlistHandler.List).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/watchlist", rr.watchlistHandler.Add).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/watchlist", rr.watchlistHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/watchlist/{mediaType}/{id}", rr.watchlistHandler.UpdateState).Methods(http.MethodPatch)
	rr.profileProtected.HandleFunc("/{userID}/watchlist/{mediaType}/{id}", rr.watchlistHandler.Remove).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/watchlist/{mediaType}/{id}", rr.watchlistHandler.Options).Methods(http.MethodOptions)
	if rr.hiddenItemsHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/hidden-items", rr.hiddenItemsHandler.List).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/hidden-items", rr.hiddenItemsHandler.Hide).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/hidden-items", rr.hiddenItemsHandler.Options).Methods(http.MethodOptions)
		rr.profileProtected.HandleFunc("/{userID}/hidden-items/{mediaType}/{id}", rr.hiddenItemsHandler.Unhide).Methods(http.MethodDelete)
		rr.profileProtected.HandleFunc("/{userID}/hidden-items/{mediaType}/{id}", rr.hiddenItemsHandler.Options).Methods(http.MethodOptions)
	}
	if rr.displayListHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/display-list", rr.displayListHandler.Get).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/display-list", rr.displayListHandler.Post).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/display-list", rr.displayListHandler.Options).Methods(http.MethodOptions)
	}
	rr.profileProtected.HandleFunc("/{userID}/custom-lists", rr.customListsHandler.ListLists).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists", rr.customListsHandler.CreateList).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists", rr.customListsHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}", rr.customListsHandler.RenameList).Methods(http.MethodPatch)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}", rr.customListsHandler.DeleteList).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}", rr.customListsHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}/items", rr.customListsHandler.ListItems).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}/items", rr.customListsHandler.AddItem).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}/items", rr.customListsHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}/items/{mediaType}/{id}", rr.customListsHandler.RemoveItem).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/custom-lists/{listID}/items/{mediaType}/{id}", rr.customListsHandler.Options).Methods(http.MethodOptions)

	rr.profileProtected.HandleFunc("/{userID}/history/continue", rr.historyHandler.ListContinueWatching).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/continue", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/revision", rr.historyHandler.GetContinueWatchingRevision).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/revision", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/hide", rr.historyHandler.HideFromContinueWatchingByBody).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/hide", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/hidden", rr.historyHandler.ListHiddenFromContinueWatching).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/hidden", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/unhide", rr.historyHandler.UnhideFromContinueWatching).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/unhide", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/{seriesID}/hide", rr.historyHandler.HideFromContinueWatching).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/continue/{seriesID}/hide", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/series/{seriesID}", rr.historyHandler.GetSeriesWatchState).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/series/{seriesID}", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/episodes", rr.historyHandler.RecordEpisode).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/episodes", rr.historyHandler.Options).Methods(http.MethodOptions)

	// Series episode-ordering preference (alternate TVDB orderings)
	rr.profileProtected.HandleFunc("/{userID}/series-ordering/{tvdbID}", rr.historyHandler.GetSeriesOrdering).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/series-ordering/{tvdbID}", rr.historyHandler.SetSeriesOrdering).Methods(http.MethodPut)
	rr.profileProtected.HandleFunc("/{userID}/series-ordering/{tvdbID}", rr.historyHandler.Options).Methods(http.MethodOptions)

	// Watch History endpoints (unified watch tracking for all media)
	rr.profileProtected.HandleFunc("/{userID}/history/watched", rr.historyHandler.ListWatchHistory).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/watched", rr.historyHandler.UpdateWatchHistory).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/watched", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/revision", rr.historyHandler.GetWatchHistoryRevision).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/revision", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/bulk", rr.historyHandler.BulkUpdateWatchHistory).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/bulk", rr.historyHandler.Options).Methods(http.MethodOptions)
}
