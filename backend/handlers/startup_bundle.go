package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/models"
	calendarpkg "novastream/services/calendar"

	"github.com/gorilla/mux"
)

// GetStartup returns all initial user data in a single response.
func (h *StartupHandler) GetStartup(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	userID := strings.TrimSpace(vars["userID"])
	if userID == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	if h.users != nil && !h.users.Exists(userID) {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}

	hideUnreleased := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideUnreleased"))) == "true"
	hideWatched := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideWatched"))) == "true"
	clientID := requestClientID(r)
	includeTrendingMovies := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("includeTrendingMovies"))) != "false"
	includeTrendingSeries := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("includeTrendingSeries"))) != "false"

	var historySnapshotOnce sync.Once
	var historySnapshot startupHistorySnapshot
	loadHistorySnapshot := func() startupHistorySnapshot {
		historySnapshotOnce.Do(func() {
			historySnapshot.watchHistory, historySnapshot.watchHistoryErr = h.history.ListWatchHistory(userID)
			historySnapshot.playbackProgress, historySnapshot.playbackProgressErr = h.history.ListPlaybackProgress(userID)
		})
		return historySnapshot
	}

	resp := StartupResponse{}
	defaults := h.getDefaultsFromGlobal()
	settings, err := h.userSettings.GetWithDefaults(userID, defaults)
	settings.HomeShelves = models.ResolveHomeView(settings.HomeShelves, r.URL.Query().Get("homeView"))
	if err != nil {
		log.Printf("[startup] user settings error for %s: %v", userID, err)
	} else {
		resp.UserSettings = &settings
	}
	listPolicy := resolveUnreleasedVisibilityPolicy(h.cfgManager, h.userSettings, h.clientSettings, userID, clientID, unreleasedVisibilityLists)
	if hideUnreleased {
		listPolicy.IncludeMovies = false
		listPolicy.IncludeShows = false
	}
	trendingMoviesPolicy := listPolicy
	trendingSeriesPolicy := listPolicy
	if resp.UserSettings != nil {
		if homeShelfHidesUnreleased(resp.UserSettings.HomeShelves.Shelves, "trending-movies") {
			trendingMoviesPolicy.IncludeMovies = false
			trendingMoviesPolicy.IncludeShows = false
		}
		if homeShelfHidesUnreleased(resp.UserSettings.HomeShelves.Shelves, "trending-tv") {
			trendingSeriesPolicy.IncludeMovies = false
			trendingSeriesPolicy.IncludeShows = false
		}
	}
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("hideUnreleasedMovies")), "true") {
		trendingMoviesPolicy.IncludeMovies = false
		trendingMoviesPolicy.IncludeShows = false
	}
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("hideUnreleasedSeries")), "true") {
		trendingSeriesPolicy.IncludeMovies = false
		trendingSeriesPolicy.IncludeShows = false
	}

	startupShelfLimit := defaultStartupShelfLimit
	if resp.UserSettings != nil && resp.UserSettings.HomeShelves.ItemCap > 0 {
		startupShelfLimit = resp.UserSettings.HomeShelves.ItemCap
	}
	startupPayloadLimit := startupShelfLimit + startupExploreCollageItemCount
	var wg sync.WaitGroup

	// 2. Watchlist (capped to the home shelf plus Explore collage overflow;
	// full list is fetched on demand)
	wg.Add(1)
	go func() {
		defer wg.Done()
		items, err := h.watchlist.List(userID)
		if err != nil {
			log.Printf("[startup] watchlist error for %s: %v", userID, err)
			return
		}
		items = h.filterHiddenWatchlistItems(userID, items)
		resp.WatchlistTotal = len(items)
		items = selectStartupWatchlistItems(items, startupShelfLimit, startupExploreCollageItemCount)
		enrichWatchlistArtwork(items, metadataServiceForUser(h.metadata, h.cfgManager, h.userSettings, userID))
		resp.Watchlist = items
	}()

	// 3. Continue watching + playback progress (merged server-side so the
	// frontend doesn't need to build progress maps on the JS thread,
	// capped to the home shelf plus Explore collage overflow)
	wg.Add(1)
	go func() {
		defer wg.Done()
		revision, err := h.history.GetContinueWatchingRevision(userID)
		if err != nil {
			log.Printf("[startup] continue watching revision error for %s: %v", userID, err)
		} else {
			resp.ContinueWatchingRevision = revision
		}

		items, err := h.history.ListContinueWatching(userID)
		if err != nil {
			log.Printf("[startup] continue watching error for %s: %v", userID, err)
			return
		}
		items = h.filterHiddenContinueWatchingItems(userID, items)
		resp.ContinueWatchingTotal = len(items)
		items = h.withPrequeueStatus(userID, items)
		snapshot := loadHistorySnapshot()
		if snapshot.playbackProgressErr != nil {
			log.Printf("[startup] playback progress error for %s: %v", userID, snapshot.playbackProgressErr)
			items = selectStartupContinueWatchingItems(items, startupShelfLimit, startupExploreCollageItemCount)
			resp.ContinueWatching = items
			return
		}
		merged := mergeProgressIntoContinueWatching(items, snapshot.playbackProgress)
		merged = selectStartupContinueWatchingItems(merged, startupShelfLimit, startupExploreCollageItemCount)
		resp.ContinueWatching = merged
	}()

	// 5. Watch history + playback progress for server-side watch state enrichment.
	// The full watch history is NOT sent to the client (too large for JS bridge),
	// but we fetch it here to pre-compute watchState/unwatchedCount on each item.
	var watchHistory []models.WatchHistoryItem
	var playbackProgress []models.PlaybackProgress
	wg.Add(1)
	go func() {
		defer wg.Done()
		snapshot := loadHistorySnapshot()
		if snapshot.watchHistoryErr != nil {
			log.Printf("[startup] watch history error for %s: %v", userID, snapshot.watchHistoryErr)
		} else {
			watchHistory = snapshot.watchHistory
		}
		if snapshot.playbackProgressErr != nil {
			log.Printf("[startup] playback progress error for %s: %v", userID, snapshot.playbackProgressErr)
		} else {
			playbackProgress = snapshot.playbackProgress
		}
	}()

	// 5b. Calendar home-shelf items. Non-blocking:
	// reads only from the pre-built in-memory cache; returns empty when not ready.
	if h.calendar != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tzName := strings.TrimSpace(r.URL.Query().Get("tz"))
			loc := time.UTC
			if tzName != "" {
				if parsed, err := time.LoadLocation(tzName); err == nil {
					loc = parsed
				}
			}
			resp.CalendarItems = h.calendar.GetForHomeShelf(
				userID,
				loc,
				calendarpkg.MaxRecentDaysWindow,
				14,
				startupShelfLimit,
			)
			resp.CalendarItems = h.filterHiddenCalendarItems(userID, resp.CalendarItems)
			if h.usersProvider != nil {
				resp.CalendarItems = filterKidsCalendarItems(h.usersProvider, userID, resp.CalendarItems)
			}
		}()
	}

	// 6-7. Trending movies + series — these call Trending() which on cold cache
	// can take 20-30s for TMDB enrichment. Run them with a deadline so they
	// don't block the entire startup response. If they timeout, the frontend
	// receives empty trending data and fetches it independently.
	// Use a channel to communicate results and avoid data races with the
	// timeout path reading resp fields while goroutines write to them.
	type trendingResult struct {
		movies *DiscoverNewResponse
		series *DiscoverNewResponse
	}
	var trendingCtx context.Context
	var trendingCancel context.CancelFunc
	var trendingCh chan trendingResult
	if includeTrendingMovies || includeTrendingSeries {
		metadataSvc := metadataServiceForUser(h.metadata, h.cfgManager, h.userSettings, userID)
		trendingCtx, trendingCancel = context.WithTimeout(r.Context(), startupTrendingTimeout)
		defer trendingCancel()
		trendingCh = make(chan trendingResult, 1)

		go func() {
			var result trendingResult
			var trendingWg sync.WaitGroup
			var mu sync.Mutex

			if includeTrendingMovies {
				// Trending movies (slimmed — heavy Title fields stripped for startup)
				trendingWg.Add(1)
				go func() {
					defer trendingWg.Done()
					items, err := metadataSvc.Trending(trendingCtx, "movie")
					if err != nil {
						log.Printf("[startup] trending movies error: %v", err)
						return
					}
					items = h.applyFilters(items, userID, trendingMoviesPolicy, hideWatched)
					items = h.filterHiddenTrendingItems(userID, items)
					total := len(items)
					if len(items) > startupPayloadLimit {
						items = items[:startupPayloadLimit]
					}
					items = slimTrendingItems(items)
					mu.Lock()
					result.movies = &DiscoverNewResponse{Items: items, Total: total}
					mu.Unlock()
				}()
			}

			if includeTrendingSeries {
				// Trending series (slimmed — heavy Title fields stripped for startup)
				trendingWg.Add(1)
				go func() {
					defer trendingWg.Done()
					items, err := metadataSvc.Trending(trendingCtx, "series")
					if err != nil {
						log.Printf("[startup] trending series error: %v", err)
						return
					}
					items = h.applyFilters(items, userID, trendingSeriesPolicy, hideWatched)
					items = h.filterHiddenTrendingItems(userID, items)
					total := len(items)
					if len(items) > startupPayloadLimit {
						items = items[:startupPayloadLimit]
					}
					items = slimTrendingItems(items)
					mu.Lock()
					result.series = &DiscoverNewResponse{Items: items, Total: total}
					mu.Unlock()
				}()
			}

			trendingWg.Wait()
			trendingCh <- result
		}()
	}

	// Wait for all fast goroutines (settings, watchlist, continue watching, history)
	wg.Wait()

	// Wait for trending with a timeout — don't block the response if enrichment is slow.
	// When trending times out, leave TrendingMovies/TrendingSeries as nil so the
	// frontend JSON receives null and falls back to independent fetches.
	trendingCompleted := false
	if trendingCh != nil {
		select {
		case tr := <-trendingCh:
			resp.TrendingMovies = tr.movies
			resp.TrendingSeries = tr.series
			trendingCompleted = true
		case <-trendingCtx.Done():
			log.Printf("[startup] trending data timed out after %v, returning partial response", startupTrendingTimeout)
		}
	}

	// Ensure nil slices become empty arrays in JSON
	if resp.Watchlist == nil {
		resp.Watchlist = []models.WatchlistItem{}
	}
	if resp.ContinueWatching == nil {
		resp.ContinueWatching = []models.SeriesWatchState{}
	}
	if resp.WatchHistory == nil {
		resp.WatchHistory = []models.WatchHistoryItem{}
	}
	// Only default trending to empty when it actually completed — a nil value
	// signals the frontend that trending timed out and should be fetched independently.
	if trendingCompleted {
		if resp.TrendingMovies == nil {
			resp.TrendingMovies = &DiscoverNewResponse{Items: []models.TrendingItem{}, Total: 0}
		}
		if resp.TrendingSeries == nil {
			resp.TrendingSeries = &DiscoverNewResponse{Items: []models.TrendingItem{}, Total: 0}
		}
	}

	// Enrich saved watchlist titles without filtering by release visibility,
	// matching the personal display-list endpoint.
	idx := buildWatchStateIndex(watchHistory, resp.ContinueWatching, playbackProgress)
	startupMetadataSvc := metadataServiceForUser(h.metadata, h.cfgManager, h.userSettings, userID)
	warmEpisodeCounts := resp.UserSettings != nil && stringSliceContainsFold(resp.UserSettings.Display.BadgeVisibility, "unwatchedCount")
	enrichWatchlistItems(resp.Watchlist, idx, startupMetadataSvc, warmEpisodeCounts)
	// Enrich with MDBList ratings for sort-by-rating support (bounded by startupPayloadLimit)
	enrichWatchlistRatings(r.Context(), resp.Watchlist, h.metadata)
	// Match display-list watchlist enrichment so the initial home shelf does not
	// need to repair missing movie release metadata after first paint.
	enrichDisplayListReleases(r, resp.Watchlist, h.metadata)
	if resp.TrendingMovies != nil {
		enrichTrendingItems(resp.TrendingMovies.Items, idx, startupMetadataSvc, false)
	}
	if resp.TrendingSeries != nil {
		enrichTrendingItems(resp.TrendingSeries.Items, idx, startupMetadataSvc, false)
	}

	if resp.UserSettings != nil && h.displayList != nil {
		homeCtx, cancel := context.WithTimeout(r.Context(), startupHomeBundleTimeout)
		homeShelves, homeErrors := h.buildStartupHomeShelves(homeCtx, r, userID, resp.UserSettings.HomeShelves.Shelves, startupShelfLimit, hideWatched, clientID)
		cancel()
		if len(homeShelves) > 0 {
			resp.HomeShelves = homeShelves
		}
		if len(homeErrors) > 0 {
			resp.HomeBundleErrors = homeErrors
		}
	}
	if resp.UserSettings != nil && !watchSupportsNativeTMDBShelves(r) {
		compatibleSettings := startupSettingsForWatch(*resp.UserSettings)
		resp.UserSettings = &compatibleSettings
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// watchSupportsNativeTMDBShelves provides a clean cutover for Watch builds
// that implement the native tmdb shelf type. Older clients omit the feature
// and continue to receive the MDBList sentinel compatibility representation.
func watchSupportsNativeTMDBShelves(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("nativeTMDBShelves")), "true") {
		return true
	}
	for _, feature := range strings.Split(r.Header.Get("X-Mediastorm-Features"), ",") {
		if strings.EqualFold(strings.TrimSpace(feature), "tmdb-shelves") {
			return true
		}
	}
	return false
}

// startupSettingsForWatch keeps TMDB shelves visible in the bundled Watch
// client. Watch currently recognizes custom shelves through its MDBList,
// Trakt, Simkl, Letterboxd, genre, and decade types before consuming the
// preloaded payload keyed by shelf ID. Representing TMDB as an MDBList shelf
// with a non-empty sentinel URL passes that client-side eligibility check;
// the original TMDB fields remain present and the backend still preloads the
// shelf through the TMDB source.
func startupSettingsForWatch(settings models.UserSettings) models.UserSettings {
	shelves := settings.HomeShelves.Shelves
	settings.HomeShelves.Shelves = append([]models.ShelfConfig(nil), shelves...)
	for i := range settings.HomeShelves.Shelves {
		shelf := &settings.HomeShelves.Shelves[i]
		if !strings.EqualFold(strings.TrimSpace(shelf.Type), "tmdb") {
			continue
		}
		shelf.Type = "mdblist"
		shelf.ListURL = watchTMDBShelfURLPrefix + shelf.ID
	}
	return settings
}

func homeShelfHidesUnreleased(shelves []models.ShelfConfig, id string) bool {
	for i := range shelves {
		if shelves[i].ID == id {
			return shelves[i].HideUnreleased
		}
	}
	return false
}

func (h *StartupHandler) hiddenItemsManifestHash(userID string) string {
	if h.hiddenItems == nil {
		return ""
	}
	items, err := h.hiddenItems.List(userID)
	if err != nil || len(items) == 0 {
		return ""
	}
	return hashForManifest(items)
}

// customListsManifestHash fingerprints the profile's custom lists so adding to,
// removing from, renaming or deleting a list changes the home revision and
// clients reload their custom list shelves. Every item edit bumps the list's
// UpdatedAt, so the list summaries are enough.
func (h *StartupHandler) customListsManifestHash(userID string) string {
	if h.customLists == nil {
		return ""
	}
	lists, err := h.customLists.ListLists(userID)
	if err != nil || len(lists) == 0 {
		return ""
	}
	keys := make([]string, 0, len(lists))
	for _, list := range lists {
		keys = append(keys, fmt.Sprintf("%s:%s:%d:%d", list.ID, list.Name, list.ItemCount, list.UpdatedAt.UnixNano()))
	}
	sort.Strings(keys)
	return hashForManifest(keys)
}

func (h *StartupHandler) filterHiddenWatchlistItems(userID string, items []models.WatchlistItem) []models.WatchlistItem {
	if h.hiddenItems == nil || len(items) == 0 {
		return items
	}
	return h.hiddenItems.FilterHiddenWatchlistItems(userID, items)
}

func (h *StartupHandler) filterHiddenContinueWatchingItems(userID string, items []models.SeriesWatchState) []models.SeriesWatchState {
	if h.hiddenItems == nil || len(items) == 0 {
		return items
	}
	out := items[:0]
	for _, item := range items {
		if h.hiddenItems.IsHidden(userID, "series", item.SeriesID, item.ExternalIDs) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func (h *StartupHandler) filterHiddenCalendarItems(userID string, items []models.CalendarItem) []models.CalendarItem {
	if h.hiddenItems == nil || len(items) == 0 {
		return items
	}
	out := items[:0]
	for _, item := range items {
		if h.hiddenItems.IsHidden(userID, item.MediaType, "", item.ExternalIDs) {
			continue
		}
		out = append(out, item)
	}
	return out
}
