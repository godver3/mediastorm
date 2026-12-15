package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

// buildShelfFromCurated enriches curated items, applies the shared shelf
// filters/pagination and writes the standard shelf response. It returns nil
// (after writing an error) on failure.
func (h *MetadataHandler) buildShelfFromCurated(w http.ResponseWriter, r *http.Request, curated []metadatapkg.CuratedItem, label, userID string, hideUnreleased, hideWatched bool, limit, offset int) *CustomListResponse {
	service := h.serviceForUser(userID)
	if _, ok := service.(shelfCardsService); ok && progressiveShelfRequest(r) {
		resp, err := h.progressiveCuratedShelf(r, service, curated, label, userID, hideUnreleased, hideWatched, limit, offset)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadGateway)
			return nil
		}
		w.Header().Set("Content-Type", "application/json")
		return resp
	}
	items, err := getCuratedListForRequest(r, service, curated, label)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadGateway)
		return nil
	}

	unfilteredTotal := len(items)
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	if hideUnreleased {
		policy.IncludeMovies = false
		policy.IncludeShows = false
	}
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	if hideWatched && userID != "" && h.HistoryService != nil {
		items = filterWatchedItems(items, userID, h.HistoryService)
	}
	items = h.filterTrendingByKids(r.Context(), userID, service, items)
	query := parseDisplayListQuery(r)
	items, genres, alphabet := h.queryTrendingList(userID, service, items, query)
	filteredTotal := len(items)

	if offset > 0 && offset < len(items) {
		items = items[offset:]
	} else if offset >= len(items) {
		items = []models.TrendingItem{}
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}

	w.Header().Set("Content-Type", "application/json")
	resp := &CustomListResponse{Items: items, Total: filteredTotal, Genres: genres, AlphabetBuckets: alphabet}
	if hideUnreleased || hideWatched {
		resp.UnfilteredTotal = unfilteredTotal
	}
	return resp
}

// parseLimitOffset reads optional pagination parameters; a zero limit is unlimited.
func parseLimitOffset(r *http.Request) (int, int) {
	limit := 0
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	offset := 0
	if offsetStr := r.URL.Query().Get("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	return limit, offset
}

// CuratedList enriches a caller-provided list of items (POST with JSON body).
func (h *MetadataHandler) CuratedList(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Items []metadatapkg.CuratedItem `json:"items"`
		Label string                    `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON body"})
		return
	}
	if len(req.Items) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "items must not be empty"})
		return
	}

	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	service := h.serviceForUser(userID)
	items, err := getCuratedListForRequest(r, service, req.Items, req.Label)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	items = h.filterTrendingByKids(r.Context(), userID, service, items)

	// Enrich with watch state if user context is available
	if userID != "" && h.HistoryService != nil {
		wh, whErr := h.HistoryService.ListWatchHistory(userID)
		if whErr == nil {
			cw, _ := h.HistoryService.ListSeriesStates(userID)
			pp, _ := h.HistoryService.ListPlaybackProgress(userID)
			idx := buildWatchStateIndex(wh, cw, pp)
			enrichTrendingItems(items, idx, service, strings.EqualFold(r.URL.Query().Get("includeUnwatchedCounts"), "true"))
		}
	}
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)

	// Enrich with MDBList ratings for sort-by-rating support
	enrichTrendingRatings(items, service)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
}

// TMDBSources resolves a source-builder search term, numeric ID, or TMDB URL.
func (h *MetadataHandler) TMDBSources(w http.ResponseWriter, r *http.Request) {
	sourceType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sourceType")))
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if sourceType == "" || (query == "" && sourceType != metadatapkg.TMDBSourceCustomDiscover) {
		writeJSONError(w, "sourceType and query are required", http.StatusBadRequest)
		return
	}
	service := h.serviceForUser(r.URL.Query().Get("userId"))
	svc, ok := service.(tmdbSourceSearchService)
	if !ok {
		writeJSONError(w, "TMDB source search is unavailable", http.StatusServiceUnavailable)
		return
	}
	results, err := svc.SearchTMDBSources(r.Context(), sourceType, query)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, metadatapkg.ErrInvalidTMDBList) ||
			strings.Contains(strings.ToLower(err.Error()), "requires a numeric id") {
			status = http.StatusBadRequest
		}
		writeJSONError(w, err.Error(), status)
		return
	}
	if results == nil {
		results = []metadatapkg.TMDBSourceResult{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"items": results})
}

// TMDBList returns a shelf built from any TMDB source-builder type.
func (h *MetadataHandler) TMDBList(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("sourceType")), forYouSourceType) {
		h.forYouList(w, r)
		return
	}
	service := h.serviceForUser(r.URL.Query().Get("userId"))
	svc, ok := service.(tmdbListService)
	if !ok {
		writeJSONError(w, "TMDB lists are unavailable", http.StatusServiceUnavailable)
		return
	}
	limit, offset := parseLimitOffset(r)
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	hideUnreleased := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("hideUnreleased")), "true")
	hideWatched := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("hideWatched")), "true")
	postFilterPagination := limit > 0 && (hideUnreleased || hideWatched)
	loadOpts := parseShelfLoadOptions(r)
	opts := metadatapkg.TMDBListOptions{
		DeferArtwork:  loadOpts.DeferArtwork,
		SourceType:    strings.TrimSpace(r.URL.Query().Get("sourceType")),
		SourceID:      strings.TrimSpace(r.URL.Query().Get("sourceId")),
		MediaType:     strings.TrimSpace(r.URL.Query().Get("mediaType")),
		Sort:          strings.TrimSpace(r.URL.Query().Get("sort")),
		DiscoverQuery: strings.TrimSpace(r.URL.Query().Get("discoverQuery")),
		Limit:         limit,
		Offset:        offset,
		ArtworkLimit:  loadOpts.ArtworkLimit,
	}
	if _, ok := service.(shelfCardsService); ok && progressiveShelfRequest(r) && !metadatapkg.IsCountryChartQuery(opts.DiscoverQuery) {
		response, err := h.progressiveTMDBShelf(r, service, svc, opts, userID, hideUnreleased, hideWatched, limit, offset)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
		return
	}
	if postFilterPagination {
		// Visibility filters run after TMDB mapping. Load the bounded source
		// result from the beginning so filtering cannot leave a short page or
		// apply the offset before excluded titles are removed.
		opts.Limit = maxDiscoveryListItems
		opts.Offset = 0
	}
	items, total, err := svc.GetTMDBList(r.Context(), opts)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, metadatapkg.ErrInvalidTMDBList) {
			status = http.StatusBadRequest
		}
		writeJSONError(w, err.Error(), status)
		return
	}
	if items == nil {
		items = []models.TrendingItem{}
	}

	unfilteredTotal := total
	completeResultSet := opts.Offset == 0 && len(items) >= unfilteredTotal
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	if hideUnreleased {
		policy.IncludeMovies = false
		policy.IncludeShows = false
	}
	// Hiding unreleased movies needs accurate windows, so fetch them; otherwise
	// badges use cached windows only and misses are warmed in the background.
	enrichTrendingMovieReleaseVisibility(r.Context(), items, service, !policy.IncludeMovies)
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	if hideWatched && userID != "" && h.HistoryService != nil {
		items = filterWatchedItems(items, userID, h.HistoryService)
	}
	items = h.filterTrendingByKids(r.Context(), userID, service, items)
	if completeResultSet {
		total = len(items)
	} else {
		// A filtered page cannot reveal the filtered total for unseen TMDB
		// pages. Keep the stable source total instead of subtracting only the
		// removals observed on this page.
		total = unfilteredTotal
	}
	if postFilterPagination {
		items = paginateTrendingItems(items, offset, limit)
	}
	enrichTrendingRatings(items, service)

	response := DiscoverNewResponse{MetadataPending: r.URL.Query().Get("shelfPhase") == "cards" && !metadatapkg.IsCountryChartQuery(opts.DiscoverQuery), Items: items, Total: total}
	if hideUnreleased || hideWatched || total != unfilteredTotal {
		response.UnfilteredTotal = unfilteredTotal
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// DiscoverByGenre returns TMDB discover results for a specific genre
func (h *MetadataHandler) DiscoverByGenre(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	mediaType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	service := h.serviceForUser(r.URL.Query().Get("userId"))
	genreIDStr := strings.TrimSpace(r.URL.Query().Get("genreId"))

	if genreIDStr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "genreId is required"})
		return
	}

	genreID, err := strconv.ParseInt(genreIDStr, 10, 64)
	if err != nil || genreID <= 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid genreId"})
		return
	}

	limit := 0
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	offset := 0
	if offsetStr := r.URL.Query().Get("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	loadOpts := parseShelfLoadOptions(r)
	var items []models.TrendingItem
	var total int
	if svc, ok := service.(discoverByGenreOptionsService); ok {
		items, total, err = svc.DiscoverByGenreWithOptions(r.Context(), mediaType, genreID, limit, offset, loadOpts)
	} else {
		items, total, err = service.DiscoverByGenre(r.Context(), mediaType, genreID, limit, offset)
	}
	if err != nil {
		log.Printf("[metadata] discover genre error type=%s genreId=%d: %v", mediaType, genreID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if items == nil {
		items = []models.TrendingItem{}
	}
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("hideUnreleased")), "true") {
		policy.IncludeMovies = false
		policy.IncludeShows = false
	}
	// Hiding unreleased movies needs accurate windows, so fetch them; otherwise
	// badges use cached windows only and misses are warmed in the background.
	enrichTrendingMovieReleaseVisibility(r.Context(), items, service, !policy.IncludeMovies)
	beforeVisibility := len(items)
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	total -= beforeVisibility - len(items)

	// Apply kids rating filter for kids profiles.
	if filtered := h.filterTrendingByKids(r.Context(), userID, service, items); len(filtered) != len(items) {
		total -= len(items) - len(filtered)
		items = filtered
	}

	// Enrich with MDBList ratings for sort-by-rating support
	enrichTrendingRatings(items, service)
	log.Printf(
		"[metadata] discover genre handler complete type=%s genreId=%d limit=%d offset=%d count=%d total=%d duration=%s",
		mediaType,
		genreID,
		limit,
		offset,
		len(items),
		total,
		time.Since(start).Round(time.Millisecond),
	)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(DiscoverNewResponse{MetadataPending: r.URL.Query().Get("shelfPhase") == "cards", Items: items, Total: total})
}

// DiscoverByDecade returns TMDB discover results for a specific decade
func (h *MetadataHandler) DiscoverByDecade(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	mediaType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	service := h.serviceForUser(r.URL.Query().Get("userId"))
	decadeStr := strings.TrimSpace(r.URL.Query().Get("decade"))

	if decadeStr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "decade is required"})
		return
	}

	decade, err := strconv.Atoi(decadeStr)
	if err != nil || decade < 1900 || decade%10 != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid decade"})
		return
	}

	limit := 0
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	offset := 0
	if offsetStr := r.URL.Query().Get("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	loadOpts := parseShelfLoadOptions(r)
	var items []models.TrendingItem
	var total int
	if svc, ok := service.(discoverByDecadeOptionsService); ok {
		items, total, err = svc.DiscoverByDecadeWithOptions(r.Context(), mediaType, decade, limit, offset, loadOpts)
	} else {
		items, total, err = service.DiscoverByDecade(r.Context(), mediaType, decade, limit, offset)
	}
	if err != nil {
		log.Printf("[metadata] discover decade error type=%s decade=%d: %v", mediaType, decade, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if items == nil {
		items = []models.TrendingItem{}
	}
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("hideUnreleased")), "true") {
		policy.IncludeMovies = false
		policy.IncludeShows = false
	}
	// Hiding unreleased movies needs accurate windows, so fetch them; otherwise
	// badges use cached windows only and misses are warmed in the background.
	enrichTrendingMovieReleaseVisibility(r.Context(), items, service, !policy.IncludeMovies)
	beforeVisibility := len(items)
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	total -= beforeVisibility - len(items)

	// Apply kids rating filter for kids profiles.
	if filtered := h.filterTrendingByKids(r.Context(), userID, service, items); len(filtered) != len(items) {
		total -= len(items) - len(filtered)
		items = filtered
	}

	// Enrich with MDBList ratings for sort-by-rating support
	enrichTrendingRatings(items, service)
	log.Printf(
		"[metadata] discover decade handler complete type=%s decade=%d limit=%d offset=%d count=%d total=%d duration=%s",
		mediaType,
		decade,
		limit,
		offset,
		len(items),
		total,
		time.Since(start).Round(time.Millisecond),
	)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(DiscoverNewResponse{MetadataPending: r.URL.Query().Get("shelfPhase") == "cards", Items: items, Total: total})
}
