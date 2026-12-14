package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

// GetAIRecommendations returns AI-powered personalized recommendations.
// It collects the user's watched titles from history and watchlist, then
// asks the configured AI provider for recommendations and resolves them to TMDB titles.
func (h *MetadataHandler) GetAIRecommendations(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "userId is required"})
		return
	}

	// Collect watched titles from watch history and watchlist
	var watchedTitles []string
	var mediaTypes []string
	seen := make(map[string]bool)

	// From watch history (recently watched items)
	if h.HistoryService != nil {
		history, err := h.HistoryService.ListWatchHistory(userID)
		if err == nil {
			for _, item := range history {
				if item.Watched && item.Name != "" {
					key := item.Name
					if item.MediaType == "episode" && item.SeriesName != "" {
						key = item.SeriesName
					}
					if !seen[key] {
						seen[key] = true
						mt := item.MediaType
						if mt == "episode" {
							mt = "series"
						}
						watchedTitles = append(watchedTitles, key)
						mediaTypes = append(mediaTypes, mt)
					}
				}
			}
		}
	}

	// From watchlist
	if h.WatchlistService != nil {
		wl, err := h.WatchlistService.List(userID)
		if err == nil {
			for _, item := range wl {
				if item.Name != "" && !seen[item.Name] {
					seen[item.Name] = true
					watchedTitles = append(watchedTitles, item.Name)
					mediaTypes = append(mediaTypes, item.MediaType)
				}
			}
		}
	}

	// Limit to most recent 30 titles to avoid huge prompts
	if len(watchedTitles) > 30 {
		watchedTitles = watchedTitles[:30]
		mediaTypes = mediaTypes[:30]
	}

	if len(watchedTitles) == 0 {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(DiscoverNewResponse{Items: []models.TrendingItem{}, Total: 0})
		return
	}

	service := h.serviceForUser(userID)
	items, err := service.GetAIRecommendations(r.Context(), watchedTitles, mediaTypes, userID)
	if err != nil {
		log.Printf("[metadata] ai recommendations error user=%s: %v", userID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if items == nil {
		items = []models.TrendingItem{}
	}
	items = h.filterTrendingByKids(r.Context(), userID, service, items)
	enrichTrendingRatings(items, service)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(DiscoverNewResponse{Items: items, Total: len(items)})
}

// GetAISimilar returns AI-powered recommendations similar to a specific title.
func (h *MetadataHandler) GetAISimilar(w http.ResponseWriter, r *http.Request) {
	seedTitle := strings.TrimSpace(r.URL.Query().Get("title"))
	mediaType := strings.TrimSpace(r.URL.Query().Get("type"))
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	service := h.serviceForUser(userID)
	if seedTitle == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "title is required"})
		return
	}
	if mediaType == "" {
		mediaType = "movie"
	}

	// Detach from the request context — the model takes ~35s and the client
	// will cancel the HTTP connection before it finishes. Use a background
	// context with a generous timeout so the result is always cached even
	// if the client navigates away.
	aiCtx, cancel := context.WithTimeout(context.Background(), 210*time.Second)
	defer cancel()
	items, err := service.GetAISimilar(aiCtx, seedTitle, mediaType)
	if err != nil {
		log.Printf("[metadata] ai similar error seed=%q: %v", seedTitle, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if items == nil {
		items = []models.TrendingItem{}
	}
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	items = h.filterTrendingByKids(r.Context(), userID, service, items)
	enrichTrendingRatings(items, service)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(DiscoverNewResponse{Items: items, Total: len(items)})
}

// GetAICustomRecommendations returns recommendations based on a free-text query.
func (h *MetadataHandler) GetAICustomRecommendations(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	service := h.serviceForUser(r.URL.Query().Get("userId"))
	if query == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "q (query) is required"})
		return
	}

	items, err := service.GetAICustomRecommendations(r.Context(), query)
	if err != nil {
		log.Printf("[metadata] ai custom recommendations error query=%q: %v", query, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if items == nil {
		items = []models.TrendingItem{}
	}
	items = h.filterTrendingByKids(r.Context(), strings.TrimSpace(r.URL.Query().Get("userId")), service, items)
	enrichTrendingRatings(items, service)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(DiscoverNewResponse{Items: items, Total: len(items)})
}

// GetAISurprise returns a single random movie/show recommendation.
func (h *MetadataHandler) GetAISurprise(w http.ResponseWriter, r *http.Request) {
	decade := strings.TrimSpace(r.URL.Query().Get("decade"))
	mediaType := strings.TrimSpace(r.URL.Query().Get("mediaType"))
	service := h.serviceForUser(r.URL.Query().Get("userId"))
	item, err := service.GetAISurprise(r.Context(), decade, mediaType)
	if err != nil {
		log.Printf("[metadata] ai surprise error: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Drop the suggestion if it exceeds a kids profile's rating limit.
	if item != nil {
		if filtered := h.filterTrendingByKids(r.Context(), strings.TrimSpace(r.URL.Query().Get("userId")), service, []models.TrendingItem{*item}); len(filtered) == 0 {
			item = nil
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(item)
}

// TopTen handles GET /api/discover/top-ten
// Aggregates trending movies/TV, all enabled MDBList shelves, and TMDB genre
// discovery to produce a cross-list scored top-10 ranking for today.
//
// Query params:
//
//	type: "all" (default), "movie", or "tv"
func (h *MetadataHandler) TopTen(w http.ResponseWriter, r *http.Request) {
	mediaType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	if mediaType == "" {
		mediaType = "all"
	}
	service := h.serviceForUser(r.URL.Query().Get("userId"))
	debugMode := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("debug")), "1") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("debug")), "true")

	w.Header().Set("X-TopTen-Handler", "metadata-handler-v1")
	log.Printf("[topten] starting (mediaType=%s)", mediaType)
	var (
		items []models.TrendingItem
		debug []metadatapkg.TopTenDebugEntry
		err   error
	)
	if svc, ok := service.(topTenCandidatesOptionsService); ok {
		items, err = svc.GetTopTenCandidatesWithOptions(r.Context(), mediaType, nil, parseShelfLoadOptions(r))
	} else if svc, ok := service.(topTenCandidatesService); ok {
		items, err = svc.GetTopTenCandidates(r.Context(), mediaType, nil)
	} else if debugMode {
		if svc, ok := service.(topTenDebugService); ok {
			items, debug, err = svc.GetTopTenDebug(r.Context(), mediaType, nil)
		} else {
			items, err = service.GetTopTen(r.Context(), mediaType, nil)
		}
	} else {
		items, err = service.GetTopTen(r.Context(), mediaType, nil)
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	items = h.filterTrendingByKids(r.Context(), userID, service, items)
	items = selectTopTenResponseItems(items, mediaType)

	// Watch state shows under the rank on each card.
	if userID != "" && h.HistoryService != nil {
		wh, whErr := h.HistoryService.ListWatchHistory(userID)
		if whErr == nil {
			cw, _ := h.HistoryService.ListSeriesStates(userID)
			pp, _ := h.HistoryService.ListPlaybackProgress(userID)
			warmEpisodeCounts := strings.EqualFold(r.URL.Query().Get("includeUnwatchedCounts"), "true")
			enrichTrendingItems(items, buildWatchStateIndex(wh, cw, pp), service, warmEpisodeCounts)
		}
	}
	enrichTrendingRatings(items, service)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(TopTenResponse{Items: items, Total: len(items), Debug: debug})
}

func selectTopTenResponseItems(items []models.TrendingItem, mediaType string) []models.TrendingItem {
	// Filter before limiting so incomplete cached candidates do not consume slots.
	eligible := make([]models.TrendingItem, 0, len(items))
	for _, item := range items {
		title := item.Title
		if title.Poster == nil || strings.TrimSpace(title.Poster.URL) == "" {
			continue
		}
		if title.TMDBID <= 0 && title.TVDBID <= 0 && strings.TrimSpace(title.IMDBID) == "" {
			continue
		}
		if mediaType != "" && mediaType != "all" {
			view := "shows"
			if mediaType == "movie" {
				view = "movies"
			}
			if !matchesHomeView(title.MediaType, view) {
				continue
			}
		}
		eligible = append(eligible, item)
	}
	items = eligible
	normalized := strings.ToLower(strings.TrimSpace(mediaType))
	if normalized != "" && normalized != "all" {
		limit := minInt(10, len(items))
		selected := append([]models.TrendingItem(nil), items[:limit]...)
		for i := range selected {
			selected[i].Rank = i + 1
		}
		return selected
	}

	movies := make([]models.TrendingItem, 0, 5)
	shows := make([]models.TrendingItem, 0, 5)
	for _, item := range items {
		switch strings.ToLower(strings.TrimSpace(item.Title.MediaType)) {
		case "movie", "movies", "film", "films":
			if len(movies) < 5 {
				movies = append(movies, item)
			}
		case "series", "tv", "show", "shows":
			if len(shows) < 5 {
				shows = append(shows, item)
			}
		}
	}

	selected := make([]models.TrendingItem, 0, len(movies)+len(shows))
	for i := 0; i < 5; i++ {
		if i < len(movies) {
			selected = append(selected, movies[i])
		}
		if i < len(shows) {
			selected = append(selected, shows[i])
		}
	}
	for i := range selected {
		selected[i].Rank = i + 1
	}
	return selected
}

// GetProgress returns a snapshot of active metadata enrichment progress.
func (h *MetadataHandler) GetProgress(w http.ResponseWriter, r *http.Request) {
	snapshot := h.Service.GetProgressSnapshot()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(snapshot)
}

// cachedPopularOnServer holds a cached "Popular on This Server" response.
type cachedPopularOnServer struct {
	items     []models.TrendingItem
	total     int
	key       string
	expiresAt time.Time
}

// cachedRecentlyWatched holds a cached "Recently Watched" response.
type cachedRecentlyWatched struct {
	items     []models.TrendingItem
	total     int
	key       string
	expiresAt time.Time
}

// PopularOnServerResponse is the JSON payload for the "Popular on This Server" shelf.
type PopularOnServerResponse struct {
	Items []models.TrendingItem `json:"items"`
	Total int                   `json:"total"`
}

// PopularOnServer handles GET /api/discover/popular-on-server
func (h *MetadataHandler) PopularOnServer(w http.ResponseWriter, r *http.Request) {
	service := h.serviceForUser("")
	windowDays := 90
	minViews := 2
	if h.CfgManager != nil {
		cfg, err := h.CfgManager.Load()
		if err == nil && cfg.HomeShelves.PopularOnServerWindowDays >= 7 && cfg.HomeShelves.PopularOnServerWindowDays <= 365 {
			windowDays = cfg.HomeShelves.PopularOnServerWindowDays
		}
	}
	windowDays = sharedShelfIntQuery(r, "activityWindowDays", 7, 365, windowDays)
	minViews = sharedShelfIntQuery(r, "minimumProfiles", 1, 100, minViews)

	historyService, historyOK := h.HistoryService.(sharedShelfHistoryService)
	usersService, usersOK := h.UsersService.(sharedShelfUsersService)
	if !historyOK || !usersOK {
		h.writeSharedShelfResponse(w, r, service, nil, 0)
		return
	}

	eligibleUsers, privacyKey := eligibleSharedShelfUsers(usersService.ListAll())
	eligibleIDs := make(map[string]bool, len(eligibleUsers))
	for id := range eligibleUsers {
		eligibleIDs[id] = true
	}
	viewerUserID, hideWatched := sharedShelfViewerFilter(r)
	offset, limit := sharedShelfPage(r, 20)
	cacheKey := fmt.Sprintf("%s:%s:%t:%d:%d:%d:%d", privacyKey, viewerUserID, hideWatched, windowDays, minViews, offset, limit)

	h.popularCacheMu.Lock()
	if h.popularCache != nil && h.popularCache.key == cacheKey && h.popularCache.expiresAt.After(time.Now()) {
		cached := h.popularCache
		h.popularCacheMu.Unlock()
		h.writeSharedShelfResponse(w, r, service, cached.items, cached.total)
		return
	}
	h.popularCacheMu.Unlock()

	popular := historyService.AggregatePopularTitles(eligibleIDs, windowDays, minViews)
	if hideWatched {
		filtered := make([]models.PopularTitle, 0, len(popular))
		for _, item := range popular {
			title := titleFromSharedShelfItem(item.ItemID, item.Name, item.MediaType, item.Year, item.ExternalIDs)
			if !isTrendingItemWatched(models.TrendingItem{Title: title}, viewerUserID, h.HistoryService) {
				filtered = append(filtered, item)
			}
		}
		popular = filtered
	}
	total := len(popular)
	if offset >= len(popular) {
		popular = nil
	} else {
		popular = popular[offset:minInt(len(popular), offset+limit)]
	}

	items := parallelSharedShelfItems(r.Context(), popular, func(ctx context.Context, pt models.PopularTitle) models.TrendingItem {
		title := titleFromSharedShelfItem(
			pt.ItemID,
			pt.Name,
			pt.MediaType,
			pt.Year,
			pt.ExternalIDs,
		)
		title = enrichSharedShelfTitle(ctx, service, title)
		title.CardSubtitle = fmt.Sprintf("%d %s", pt.WatchCount, pluralizeView(pt.WatchCount))
		title.ForceTitleOverlay = true
		return models.TrendingItem{Title: title, Rank: pt.WatchCount}
	})

	h.popularCacheMu.Lock()
	h.popularCache = &cachedPopularOnServer{
		items:     items,
		total:     total,
		key:       cacheKey,
		expiresAt: time.Now().Add(10 * time.Minute),
	}
	h.popularCacheMu.Unlock()

	h.writeSharedShelfResponse(w, r, service, items, total)
}

// RecentlyWatchedResponse uses the same item contract as every other home shelf.
type RecentlyWatchedResponse struct {
	Items []models.TrendingItem `json:"items"`
	Total int                   `json:"total"`
}
