package api

import (
	"net/http"

	"novastream/handlers"
)

func (rr *routeRegistration) registerProfileHistory() {
	// Body-based delete: legacy rows keyed by URLs/file paths cannot be addressed
	// via {mediaType}/{id} path params (encoded slashes get normalised away).
	rr.profileProtected.HandleFunc("/{userID}/history/watched/delete", rr.historyHandler.DeleteWatchHistoryItemByBody).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/delete", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/{mediaType}/{id}", rr.historyHandler.GetWatchHistoryItem).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/{mediaType}/{id}", rr.historyHandler.UpdateWatchHistory).Methods(http.MethodPatch)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/{mediaType}/{id}", rr.historyHandler.DeleteWatchHistoryItem).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/{mediaType}/{id}/toggle", rr.historyHandler.ToggleWatched).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/watched/{mediaType}/{id}", rr.historyHandler.Options).Methods(http.MethodOptions)

	// Playback Progress endpoints (continuous progress tracking for native player)
	rr.profileProtected.HandleFunc("/{userID}/history/progress", rr.historyHandler.ListPlaybackProgress).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/progress", rr.historyHandler.UpdatePlaybackProgress).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/progress", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/progress/delete", rr.historyHandler.DeletePlaybackProgressByBody).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc("/{userID}/history/progress/delete", rr.historyHandler.Options).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc("/{userID}/history/progress/{mediaType}/{id}", rr.historyHandler.GetPlaybackProgress).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc("/{userID}/history/progress/{mediaType}/{id}", rr.historyHandler.UpdatePlaybackProgress).Methods(http.MethodPatch)
	rr.profileProtected.HandleFunc("/{userID}/history/progress/{mediaType}/{id}", rr.historyHandler.DeletePlaybackProgress).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc("/{userID}/history/progress/{mediaType}/{id}", rr.historyHandler.Options).Methods(http.MethodOptions)

	// Content Preferences endpoints (per-content audio/subtitle preferences)
	if rr.contentPreferencesHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/preferences/content", rr.contentPreferencesHandler.ListPreferences).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/preferences/content", rr.contentPreferencesHandler.SetPreference).Methods(http.MethodPut)
		rr.profileProtected.HandleFunc("/{userID}/preferences/content", rr.contentPreferencesHandler.Options).Methods(http.MethodOptions)
		rr.profileProtected.HandleFunc("/{userID}/preferences/content/{contentID}", rr.contentPreferencesHandler.GetPreference).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/preferences/content/{contentID}", rr.contentPreferencesHandler.DeletePreference).Methods(http.MethodDelete)
		rr.profileProtected.HandleFunc("/{userID}/preferences/content/{contentID}", rr.contentPreferencesHandler.Options).Methods(http.MethodOptions)
	}

	// Startup bundle endpoint (combines multiple API calls into one for low-power devices)
	if rr.startupHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/startup", rr.startupHandler.GetStartup).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/startup", rr.startupHandler.Options).Methods(http.MethodOptions)
		rr.profileProtected.HandleFunc("/{userID}/home/manifest", rr.startupHandler.GetHomeManifest).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/home/manifest", rr.startupHandler.Options).Methods(http.MethodOptions)
	}

	// Details bundle endpoint (combines details-page API calls into one for low-power devices)
	if rr.detailsBundleHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/details-bundle", handlers.InteractiveMetadataPriority(rr.detailsBundleHandler.GetDetailsBundle)).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/details-bundle", rr.detailsBundleHandler.Options).Methods(http.MethodOptions)
		rr.profileProtected.HandleFunc("/{userID}/details-shell", handlers.InteractiveMetadataPriority(rr.detailsBundleHandler.GetDetailsShell)).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/details-shell", rr.detailsBundleHandler.Options).Methods(http.MethodOptions)
	}

	// Calendar endpoint (upcoming content from watchlist, history, and MDBList)
	if rr.calendarHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/calendar", rr.calendarHandler.GetCalendar).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/calendar", rr.calendarHandler.Options).Methods(http.MethodOptions)
	}
}
