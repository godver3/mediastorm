package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/playback"

	"github.com/gorilla/mux"
)

// defaultStartupShelfLimit caps list data in the startup bundle to reduce payload
// size on low-power devices. Full lists are fetched on demand (e.g. explore page).
const defaultStartupShelfLimit = 20
const startupExploreCollageItemCount = 4
const startupTMDBShelfLimit = 25

// startupTrendingTimeout limits how long the startup handler waits for trending
// data. On cold start, Trending() can take 20-30s enriching metadata from TMDB.
// The startup bundle gates several frontend providers, so keep this short and
// fail open with partial data instead of stalling the whole home screen.
const startupTrendingTimeout = 1500 * time.Millisecond

// Opportunistically include warm shelves; cold providers must not hold startup.
const startupHomeBundleTimeout = 250 * time.Millisecond

// startupCalendarService is the subset of the calendar service used by the
// startup handler. It reads only from the pre-built cache (non-blocking).
type startupCalendarService interface {
	GetForHomeShelf(userID string, loc *time.Location, daysBack, daysForward, limit int) []models.CalendarItem
}

type startupPrequeueStore interface {
	GetByTitleUser(titleID, userID string) (*playback.PrequeueEntry, bool)
}

type startupHistorySnapshot struct {
	watchHistory        []models.WatchHistoryItem
	playbackProgress    []models.PlaybackProgress
	watchHistoryErr     error
	playbackProgressErr error
}

// StartupHandler serves a combined startup payload to reduce the number of
// HTTP round-trips required when the frontend initialises.  All seven data
// fetches are performed concurrently.
type StartupHandler struct {
	userSettings   userSettingsService
	watchlist      watchlistService
	history        historyService
	metadata       metadataService
	cfgManager     *config.Manager
	users          userService
	usersProvider  usersServiceInterface // for kids profile filtering
	calendar       startupCalendarService
	localMedia     localLibraryLister
	prequeueStore  startupPrequeueStore
	hiddenItems    hiddenItemsService
	customLists    startupCustomListsService
	displayList    *DisplayListHandler
	clientSettings clientSettingsService
}

// NewStartupHandler constructs a StartupHandler.
func NewStartupHandler(
	userSettings userSettingsService,
	watchlist watchlistService,
	history historyService,
	metadata metadataService,
	cfgManager *config.Manager,
	users userService,
) *StartupHandler {
	return &StartupHandler{
		userSettings: userSettings,
		watchlist:    watchlist,
		history:      history,
		metadata:     metadata,
		cfgManager:   cfgManager,
		users:        users,
	}
}

// SetCalendar injects the calendar service. Called after construction because
// the calendar service is created after the startup handler in main.go.
func (h *StartupHandler) SetCalendar(cal startupCalendarService) {
	h.calendar = cal
}

func (h *StartupHandler) SetPrequeueStore(store startupPrequeueStore) {
	h.prequeueStore = store
}

func (h *StartupHandler) SetHiddenItemsService(service hiddenItemsService) {
	h.hiddenItems = service
}

// startupCustomListsService is the slice of the custom lists service the home
// manifest needs to notice list edits.
type startupCustomListsService interface {
	ListLists(userID string) ([]models.CustomList, error)
}

func (h *StartupHandler) SetCustomListsService(service startupCustomListsService) {
	h.customLists = service
}

func (h *StartupHandler) SetDisplayListHandler(handler *DisplayListHandler) {
	h.displayList = handler
}

func (h *StartupHandler) SetClientSettingsProvider(provider clientSettingsService) {
	h.clientSettings = provider
}

// StartupResponse is the combined payload returned by GET /api/users/{userID}/startup.
type StartupResponse struct {
	UserSettings             *models.UserSettings      `json:"userSettings"`
	Watchlist                []models.WatchlistItem    `json:"watchlist"`
	WatchlistTotal           int                       `json:"watchlistTotal"`
	ContinueWatching         []models.SeriesWatchState `json:"continueWatching"`
	ContinueWatchingTotal    int                       `json:"continueWatchingTotal"`
	ContinueWatchingRevision string                    `json:"continueWatchingRevision"`
	WatchHistory             []models.WatchHistoryItem `json:"watchHistory"`
	TrendingMovies           *DiscoverNewResponse      `json:"trendingMovies"`
	TrendingSeries           *DiscoverNewResponse      `json:"trendingSeries"`
	// CalendarItems contains the home-shelf calendar window (yesterday + next 2 days).
	// Populated from the pre-built calendar cache; empty if the cache is not ready yet.
	CalendarItems    []models.CalendarItem               `json:"calendarItems,omitempty"`
	HomeShelves      map[string]StartupHomeShelfResponse `json:"homeShelves,omitempty"`
	HomeBundleErrors map[string]string                   `json:"homeBundleErrors,omitempty"`
}

type StartupHomeShelfResponse struct {
	TotalPending    bool                  `json:"totalPending,omitempty"`
	MetadataPending bool                  `json:"metadataPending,omitempty"`
	Source          string                `json:"source"`
	ListID          string                `json:"listId,omitempty"`
	Items           []models.TrendingItem `json:"items"`
	Total           int                   `json:"total"`
	UnfilteredTotal int                   `json:"unfilteredTotal,omitempty"`
}

type HomeShelfManifest struct {
	ID             string `json:"id"`
	Type           string `json:"type,omitempty"`
	Enabled        bool   `json:"enabled"`
	Order          int    `json:"order"`
	SourceKey      string `json:"sourceKey,omitempty"`
	Limit          int    `json:"limit,omitempty"`
	HideUnreleased bool   `json:"hideUnreleased,omitempty"`
}

type HomeManifestResponse struct {
	DiscoveryRevision        string              `json:"discoveryRevision,omitempty"`
	Revision                 string              `json:"revision"`
	SettingsHash             string              `json:"settingsHash"`
	ShelvesHash              string              `json:"shelvesHash"`
	ContinueWatchingRevision string              `json:"continueWatchingRevision,omitempty"`
	WatchlistHash            string              `json:"watchlistHash"`
	EpisodeCountsHash        string              `json:"episodeCountsHash,omitempty"`
	HiddenItemsHash          string              `json:"hiddenItemsHash,omitempty"`
	CustomListsHash          string              `json:"customListsHash,omitempty"`
	WatchlistTotal           int                 `json:"watchlistTotal"`
	Shelves                  []HomeShelfManifest `json:"shelves"`
	GeneratedAt              time.Time           `json:"generatedAt"`
}

// GetHomeManifest returns a cheap fingerprint for the home page data/config.
// Clients use this before automatic refreshes so foreground/staleness checks
// can avoid reloading full shelf payloads when the backend would send the same
// home state they already have.
func (h *StartupHandler) GetHomeManifest(w http.ResponseWriter, r *http.Request) {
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

	resp := HomeManifestResponse{GeneratedAt: time.Now().UTC()}
	defaults := h.getDefaultsFromGlobal()
	settings, err := h.userSettings.GetWithDefaults(userID, defaults)
	settings.HomeShelves = models.ResolveHomeView(settings.HomeShelves, r.URL.Query().Get("homeView"))
	if err != nil {
		log.Printf("[home-manifest] user settings error for %s: %v", userID, err)
	} else {
		resp.SettingsHash = hashForManifest(settings.HomeShelves, settings.Display)
		resp.Shelves = buildHomeShelfManifest(settings.HomeShelves.Shelves)
		resp.ShelvesHash = hashForManifest(resp.Shelves)
		resp.DiscoveryRevision = regionalHomeRevision(settings.HomeShelves.Shelves, resp.GeneratedAt)
	}

	if h.history != nil {
		if revision, err := h.history.GetContinueWatchingRevision(userID); err != nil {
			log.Printf("[home-manifest] continue watching revision error for %s: %v", userID, err)
		} else {
			resp.ContinueWatchingRevision = revision
		}
	}

	if h.watchlist != nil {
		if items, err := h.watchlist.List(userID); err != nil {
			log.Printf("[home-manifest] watchlist error for %s: %v", userID, err)
		} else {
			items = h.filterHiddenWatchlistItems(userID, items)
			resp.WatchlistTotal = len(items)
			resp.WatchlistHash = watchlistManifestHash(items)
			resp.EpisodeCountsHash = cachedEpisodeCountsManifestHash(
				items,
				metadataServiceForUser(h.metadata, h.cfgManager, h.userSettings, userID),
			)
		}
	}
	resp.HiddenItemsHash = h.hiddenItemsManifestHash(userID)
	resp.CustomListsHash = h.customListsManifestHash(userID)

	resp.Revision = hashForManifest(
		resp.SettingsHash,
		resp.ShelvesHash,
		resp.ContinueWatchingRevision,
		resp.WatchlistHash,
		resp.EpisodeCountsHash,
		resp.WatchlistTotal,
		resp.HiddenItemsHash,
		resp.CustomListsHash,
		resp.DiscoveryRevision,
	)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
