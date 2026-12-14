package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/models"
	"novastream/services/customlists"
	"novastream/services/playback"
)

type DisplayListHandler struct {
	WatchlistService   watchlistService
	CustomListsService customListsService
	Users              userService
	HistoryService     historyService
	HistoryHandler     *HistoryHandler
	MetadataService    metadataService
	MetadataHandler    *MetadataHandler
	HiddenItemsService hiddenItemsService
	PrequeueStore      persistentPrequeueStore
}

type persistentPrequeueStore interface {
	ListAll() []*playback.PrequeueEntry
}

type DisplayListResponse struct {
	Source          string      `json:"source"`
	ListID          string      `json:"listId,omitempty"`
	Items           interface{} `json:"items"`
	Total           int         `json:"total"`
	UnfilteredTotal int         `json:"unfilteredTotal,omitempty"`
	Genres          []string    `json:"genres,omitempty"`
	AlphabetBuckets []string    `json:"alphabetBuckets,omitempty"`
	MetadataPending bool        `json:"metadataPending,omitempty"`
}

const (
	maxDiscoveryListItems   = 500
	watchTMDBShelfURLPrefix = "mediastorm:tmdb:"
)

func NewDisplayListHandler(watchlist watchlistService, customLists customListsService, users userService) *DisplayListHandler {
	return &DisplayListHandler{
		WatchlistService:   watchlist,
		CustomListsService: customLists,
		Users:              users,
	}
}

func (h *DisplayListHandler) SetHistoryService(service historyService) {
	h.HistoryService = service
}

func (h *DisplayListHandler) SetHistoryHandler(handler *HistoryHandler) {
	h.HistoryHandler = handler
}

func (h *DisplayListHandler) SetMetadataService(service metadataService) {
	h.MetadataService = service
}

func (h *DisplayListHandler) SetMetadataHandler(handler *MetadataHandler) {
	h.MetadataHandler = handler
}

func (h *DisplayListHandler) SetHiddenItemsService(service hiddenItemsService) {
	h.HiddenItemsService = service
}

func (h *DisplayListHandler) SetPrequeueStore(store persistentPrequeueStore) {
	h.PrequeueStore = store
}

func (h *DisplayListHandler) Get(w http.ResponseWriter, r *http.Request) {
	view := r.URL.Query().Get("homeView")
	filter := view
	if view != "movies" && view != "shows" && config.IsHomeViewID(view) {
		userID, ok := h.requireUser(w, r)
		if !ok {
			return
		}
		filter = config.HomeViewFilter(h.homeViewSettings(userID).Views, view)
	}
	if homeViewMediaType(filter) != "" {
		h.getHomeView(w, r, filter)
		return
	}
	h.get(w, r)
}

func (h *DisplayListHandler) get(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	if source == "" {
		source = "watchlist"
	}
	// Use the existing remote-shelf transport so current Watch clients can
	// render personal list shelves without a frontend update. Resolve locally;
	// this sentinel must never reach an external MDBList provider.
	customListShelf := false
	listID := strings.TrimSpace(r.URL.Query().Get("listId"))
	if source == "mdblist" || source == "mdblist-url" || source == "mdblist-shelf" {
		if listURL := strings.TrimSpace(r.URL.Query().Get("url")); strings.HasPrefix(listURL, customListShelfURLPrefix) {
			source = "custom-list"
			listID = strings.TrimSpace(strings.TrimPrefix(listURL, customListShelfURLPrefix))
			customListShelf = true
		}
	}
	metadataSource := source != "watchlist" &&
		source != "custom-list" &&
		source != "custom_user_list" &&
		source != "custom-user-list" &&
		source != "continue-watching" &&
		source != "continue_watching" &&
		source != "permanent-prequeue"
	if metadataSource && h.MetadataHandler == nil {
		http.Error(w, "metadata source is unavailable", http.StatusServiceUnavailable)
		return
	}

	var items []models.WatchlistItem
	var err error

	switch source {
	case "watchlist":
		if h.WatchlistService == nil {
			http.Error(w, "watchlist source is unavailable", http.StatusServiceUnavailable)
			return
		}
		items, err = h.WatchlistService.List(userID)
	case "custom-list", "custom_user_list", "custom-user-list":
		source = "custom-list"
		if h.CustomListsService == nil {
			http.Error(w, "custom list source is unavailable", http.StatusServiceUnavailable)
			return
		}
		if listID == "" {
			http.Error(w, "listId is required for custom-list source", http.StatusBadRequest)
			return
		}
		items, err = h.CustomListsService.ListItems(userID, listID)
	case "continue-watching", "continue_watching":
		source = "continue-watching"
		if h.HistoryHandler == nil {
			http.Error(w, "continue-watching source is unavailable", http.StatusServiceUnavailable)
			return
		}
		h.delegateMetadata(w, r, source, h.HistoryHandler.ListContinueWatching, displayListQuery(r, userID, nil))
		return
	case "permanent-prequeue":
		if h.PrequeueStore == nil {
			http.Error(w, "permanent prequeue source is unavailable", http.StatusServiceUnavailable)
			return
		}
		items = permanentPrequeueWatchlistItems(h.PrequeueStore.ListAll(), userID)
	case "top-ten":
		h.delegateMetadata(w, r, source, h.MetadataHandler.TopTen, displayListQuery(r, userID, map[string]string{
			"type": firstQueryValue(r, "mediaType", "type"),
		}))
		return
	case "popular-on-server":
		h.delegateMetadata(w, r, source, h.MetadataHandler.PopularOnServer, displayListQuery(r, userID, nil))
		return
	case "recently-watched":
		h.delegateMetadata(w, r, source, h.MetadataHandler.RecentlyWatched, displayListQuery(r, userID, nil))
		return
	case "trending":
		h.delegateMetadata(w, r, source, h.MetadataHandler.DiscoverNew, displayListQuery(r, userID, map[string]string{
			"type": firstQueryValue(r, "mediaType", "type"),
		}))
		return
	case "genre":
		h.delegateMetadata(w, r, source, h.MetadataHandler.DiscoverByGenre, displayListQuery(r, userID, map[string]string{
			"type": firstQueryValue(r, "mediaType", "type"),
		}))
		return
	case "decade":
		h.delegateMetadata(w, r, source, h.MetadataHandler.DiscoverByDecade, displayListQuery(r, userID, map[string]string{
			"type": firstQueryValue(r, "mediaType", "type"),
		}))
		return
	case "mdblist", "mdblist-url", "mdblist-shelf", "seasonal":
		if shelfID, ok := watchTMDBShelfID(r.URL.Query().Get("url")); ok {
			overrides, found := h.watchTMDBShelfOverrides(userID, shelfID, r.URL.Query().Get("homeView"))
			if !found {
				http.Error(w, "TMDB shelf is unavailable", http.StatusNotFound)
				return
			}
			source = "tmdb-list"
			h.delegateMetadata(w, r, source, h.MetadataHandler.TMDBList, displayListQuery(r, userID, overrides))
			return
		}
		source = "mdblist"
		h.delegateMetadata(w, r, source, h.MetadataHandler.CustomList, displayListQuery(r, userID, nil))
		return
	case "stremio", "stremio-catalog":
		source = "stremio"
		h.delegateMetadata(w, r, source, h.MetadataHandler.StremioList, displayListQuery(r, userID, nil))
		return
	case "tmdb-list":
		h.delegateMetadata(w, r, source, h.MetadataHandler.TMDBList, displayListQuery(r, userID, nil))
		return
	case "trakt-list":
		h.delegateMetadata(w, r, source, h.MetadataHandler.TraktList, displayListQuery(r, userID, nil))
		return
	case "publicmetadb-list":
		h.delegateMetadata(w, r, source, h.MetadataHandler.PublicMetaDBList, displayListQuery(r, userID, nil))
		return
	case "simkl-list":
		h.delegateMetadata(w, r, source, h.MetadataHandler.SimklList, displayListQuery(r, userID, nil))
		return
	case "letterboxd-list":
		h.delegateMetadata(w, r, source, h.MetadataHandler.LetterboxdList, displayListQuery(r, userID, nil))
		return
	case "personalized", "my-recommended":
		source = "personalized"
		h.delegateMetadata(w, r, source, h.MetadataHandler.GetPersonalizedRecommendations, displayListQuery(r, userID, nil))
		return
	case "custom-ai":
		h.delegateMetadata(w, r, source, h.MetadataHandler.GetAICustomRecommendations, displayListQuery(r, userID, nil))
		return
	case "similar":
		h.delegateMetadata(w, r, source, h.MetadataHandler.Similar, displayListQuery(r, userID, map[string]string{
			"type": firstQueryValue(r, "mediaType", "type"),
		}))
		return
	case "collection":
		h.delegateMetadata(w, r, source, h.MetadataHandler.CollectionDetails, displayListQuery(r, userID, map[string]string{
			"id": firstQueryValue(r, "collectionId", "id"),
		}))
		return
	default:
		http.Error(w, "unsupported display list source", http.StatusBadRequest)
		return
	}

	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, customlists.ErrUserIDRequired), errors.Is(err, customlists.ErrListIDRequired):
			status = http.StatusBadRequest
		case errors.Is(err, os.ErrNotExist):
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	if h.HiddenItemsService != nil {
		items = h.HiddenItemsService.FilterHiddenWatchlistItems(userID, items)
	}
	h.enrich(userID, items, r)
	unfilteredTotal := 0
	if customListShelf {
		unfilteredTotal = len(items)
	}
	// Personal watchlists retain explicitly saved titles regardless of release
	// status. Discovery and other lists still follow release visibility settings.
	if source != "watchlist" && h.MetadataHandler != nil {
		policy := resolveUnreleasedVisibilityPolicy(
			h.MetadataHandler.CfgManager,
			h.MetadataHandler.UserSettings,
			h.MetadataHandler.ClientSettings,
			userID,
			requestClientID(r),
			unreleasedVisibilityLists,
		)
		items = filterWatchlistItemsByUnreleasedVisibility(items, policy)
	}
	if customListShelf {
		if strings.EqualFold(r.URL.Query().Get("hideUnreleased"), "true") {
			items = filterWatchlistItemsByUnreleasedVisibility(items, unreleasedVisibilityPolicy{})
		}
	}
	if displayListHidesWatched(r, source) {
		items = filterWatchedWatchlistItems(items)
	}
	items, genres, alphabet := queryWatchlistItems(items, parseDisplayListQuery(r))
	total := len(items)
	limit, offset := parseLimitOffset(r)
	if offset >= len(items) {
		items = []models.WatchlistItem{}
	} else {
		if offset > 0 {
			items = items[offset:]
		}
		if limit > 0 && limit < len(items) {
			items = items[:limit]
		}
	}

	if items == nil {
		items = []models.WatchlistItem{}
	}
	logDisplayListWatchlistArtworkTrace(userID, source, items)
	responseItems := interface{}(items)
	metadataPending := false
	if source == "permanent-prequeue" || customListShelf {
		trendingItems := watchlistItemsToTrending(items)
		if customListShelf {
			deferArtwork := strings.EqualFold(r.URL.Query().Get("shelfPhase"), "cards") ||
				strings.EqualFold(r.URL.Query().Get("deferArtwork"), "true")
			metadataSvc := h.metadataForUser(userID)
			postersPending := enrichCustomListShelfTextPosters(r.Context(), trendingItems, metadataSvc, deferArtwork)
			logosPending := fillMissingTitleLogos(r.Context(), trendingItems, metadataSvc, deferArtwork)
			metadataPending = postersPending || logosPending
		}
		responseItems = trendingItems
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(DisplayListResponse{
		Source:          source,
		ListID:          listID,
		Items:           responseItems,
		Total:           total,
		UnfilteredTotal: unfilteredTotal,
		Genres:          genres,
		AlphabetBuckets: alphabet,
		MetadataPending: metadataPending,
	})
}

func permanentPrequeueWatchlistItems(entries []*playback.PrequeueEntry, userID string) []models.WatchlistItem {
	filtered := make([]*playback.PrequeueEntry, 0, len(entries))
	for _, entry := range entries {
		if entry == nil || !entry.Persistent || entry.UserID != userID {
			continue
		}
		filtered = append(filtered, entry)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].CreatedAt.After(filtered[j].CreatedAt)
	})

	items := make([]models.WatchlistItem, 0, len(filtered))
	for _, entry := range filtered {
		items = append(items, models.WatchlistItem{
			ID:          entry.TitleID,
			MediaType:   entry.MediaType,
			Name:        entry.TitleName,
			Year:        entry.Year,
			AddedAt:     entry.CreatedAt,
			ExternalIDs: canonicalTitleExternalIDs(entry.TitleID),
		})
	}
	return items
}

func canonicalTitleExternalIDs(titleID string) map[string]string {
	parts := strings.Split(strings.TrimSpace(titleID), ":")
	ids := make(map[string]string)
	if len(parts) >= 2 {
		switch strings.ToLower(parts[0]) {
		case "tmdb":
			ids["tmdb"] = parts[len(parts)-1]
		case "tvdb":
			ids["tvdb"] = parts[len(parts)-1]
		case "imdb":
			ids["imdb"] = parts[len(parts)-1]
		}
	} else if strings.HasPrefix(strings.ToLower(titleID), "tt") {
		ids["imdb"] = titleID
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}

func watchlistItemsToTrending(items []models.WatchlistItem) []models.TrendingItem {
	result := make([]models.TrendingItem, 0, len(items))
	for i, item := range items {
		title := models.Title{
			ID:              item.ID,
			Name:            item.Name,
			Overview:        item.Overview,
			Year:            item.Year,
			MediaType:       item.MediaType,
			Genres:          item.Genres,
			RuntimeMinutes:  item.RuntimeMinutes,
			WatchState:      item.WatchState,
			UnwatchedCount:  item.UnwatchedCount,
			Ratings:         item.Ratings,
			Status:          item.Status,
			LifecycleStatus: item.LifecycleStatus,
			Theatrical:      item.Theatrical,
			HomeRelease:     item.HomeRelease,
			ReleaseDate:     item.ReleaseDate,
		}
		if value := item.ExternalIDs["tmdb"]; value != "" {
			title.TMDBID, _ = strconv.ParseInt(value, 10, 64)
		}
		if value := item.ExternalIDs["tvdb"]; value != "" {
			title.TVDBID, _ = strconv.ParseInt(value, 10, 64)
		}
		title.IMDBID = item.ExternalIDs["imdb"]
		if item.PosterURL != "" {
			title.Poster = &models.Image{URL: item.PosterURL, Type: "poster"}
		}
		if item.TextPosterURL != "" {
			title.TextPoster = &models.Image{URL: item.TextPosterURL, Type: "poster"}
		}
		if item.BackdropURL != "" {
			title.Backdrop = &models.Image{URL: item.BackdropURL, Type: "backdrop"}
		}
		if item.TextBackdropURL != "" {
			title.TextBackdrop = &models.Image{URL: item.TextBackdropURL, Type: "backdrop"}
		}
		if item.LogoURL != "" {
			title.Logo = &models.Image{URL: item.LogoURL, Type: "logo"}
		}
		for _, url := range item.BackdropURLs {
			if url != "" {
				title.Backdrops = append(title.Backdrops, models.Image{URL: url, Type: "backdrop"})
			}
		}
		result = append(result, models.TrendingItem{Rank: i + 1, Title: title})
	}
	return result
}

func (h *DisplayListHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *DisplayListHandler) Post(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	if source != "curated" {
		http.Error(w, "unsupported display list source", http.StatusBadRequest)
		return
	}
	if h.MetadataHandler == nil {
		http.Error(w, "metadata source is unavailable", http.StatusServiceUnavailable)
		return
	}
	h.delegateMetadata(w, r, source, h.MetadataHandler.CuratedList, displayListQuery(r, userID, nil))
}
