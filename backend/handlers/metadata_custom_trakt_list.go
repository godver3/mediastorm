package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

// CustomList fetches items from a custom MDBList URL
func (h *MetadataHandler) CustomList(w http.ResponseWriter, r *http.Request) {
	listURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if listURL == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "url parameter required"})
		return
	}

	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	hideUnreleased := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideUnreleased"))) == "true"
	hideWatched := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideWatched"))) == "true"
	lite := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("lite"))) == "true"
	query := parseDisplayListQuery(r)

	// Parse optional pagination parameters (0 = no limit/offset)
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
	artworkLimit := 0
	if artworkLimitStr := r.URL.Query().Get("artworkLimit"); artworkLimitStr != "" {
		if parsed, err := strconv.Atoi(artworkLimitStr); err == nil && parsed > 0 {
			artworkLimit = parsed
		}
	}

	// Validate URL contains mdblist.com/lists/
	if !strings.Contains(listURL, "mdblist.com/lists/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid MDBList URL format"})
		return
	}

	// Auto-fix: remove trailing slashes and add /json if missing
	listURL = strings.TrimRight(listURL, "/")
	if !strings.HasSuffix(listURL, "/json") {
		listURL = listURL + "/json"
	}
	// A curated kids profile sees its own allowed lists unfiltered.
	r = h.withKidsAllowedList(r, userID, listURL)

	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	visibilityFiltered := hideUnreleased || !policy.IncludeMovies || !policy.IncludeShows

	// Resolve visibility before loading: the service checks release dates before
	// pagination. Lite display rows are not authoritative release metadata.
	// Build options — filtering + pagination handled inside the service
	serviceLimit, serviceOffset := limit, offset
	service := h.serviceForUser(userID)
	requiresFullList := query.RequiresFullList()
	// Sorts and filters that MDBList's own rows can answer run before
	// pagination inside the service, so only the requested page is enriched.
	var preQuery *customListPreQuery
	if requiresFullList && h.customListSourceQuerySupported(service, userID, query) {
		preQuery = newCustomListPreQuery(query, sourceTitlesAreDisplayNames(service))
		requiresFullList = false
	}
	if requiresFullList {
		// Query the complete enriched list so filtering and sorting happen before
		// pagination. GetCustomList caches this full-list representation.
		serviceLimit, serviceOffset = 0, 0
	}
	opts := metadatapkg.CustomListOptions{
		DeferArtwork:         strings.EqualFold(r.URL.Query().Get("deferArtwork"), "true"),
		DeferEnrichment:      strings.EqualFold(r.URL.Query().Get("deferEnrichment"), "true") && !requiresFullList,
		Limit:                serviceLimit,
		Offset:               serviceOffset,
		HideUnreleased:       hideUnreleased,
		HideUnreleasedMovies: !policy.IncludeMovies,
		HideUnreleasedShows:  !policy.IncludeShows,
		HideWatched:          hideWatched,
		Lite:                 lite,
		ArtworkLimit:         artworkLimit,
		UserID:               userID,
		Label:                strings.TrimSpace(r.URL.Query().Get("name")),
	}
	if preQuery != nil {
		opts.PreQuery = preQuery.run
	}
	if hideWatched && userID != "" && h.HistoryService != nil {
		opts.HistorySvc = h.HistoryService
	}

	if svc, ok := service.(shelfCardsService); ok && progressiveShelfRequest(r) {
		source, err := svc.GetCustomListSource(r.Context(), listURL)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := h.progressiveCuratedShelf(r, service, source, opts.Label, userID, hideUnreleased, hideWatched, limit, offset)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	}
	items, filteredTotal, unfilteredTotal, err := service.GetCustomList(r.Context(), listURL, opts)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	// Apply kids rating filter for kids profiles.
	if filtered := h.filterTrendingByKids(r.Context(), userID, service, items); len(filtered) != len(items) {
		filteredTotal = len(filtered)
		items = filtered
	}

	// Watch state on every page (clients badge it), not only when a query filters by it.
	if userID != "" && h.HistoryService != nil {
		wh, whErr := h.HistoryService.ListWatchHistory(userID)
		if whErr == nil {
			cw, _ := h.HistoryService.ListSeriesStates(userID)
			pp, _ := h.HistoryService.ListPlaybackProgress(userID)
			idx := buildWatchStateIndex(wh, cw, pp)
			enrichTrendingItems(items, idx, service, strings.EqualFold(r.URL.Query().Get("includeUnwatchedCounts"), "true"))
		}
	}

	// Attach cached ratings before query sorting. Existing enrichment warms
	// missing ratings asynchronously.
	enrichTrendingRatings(items, service)
	genres := displayListGenres(items)
	alphabet := displayListAlphabetBuckets(items, query)
	if preQuery != nil && preQuery.alphabet != nil {
		alphabet = preQuery.alphabet
	}
	if requiresFullList {
		items = query.Apply(items)
		filteredTotal = len(items)
	}
	if requiresFullList {
		items = paginateTrendingItems(items, offset, limit)
	}

	w.Header().Set("Content-Type", "application/json")
	resp := CustomListResponse{Items: items, Total: filteredTotal, Genres: genres, AlphabetBuckets: alphabet}
	if hideUnreleased || hideWatched || visibilityFiltered || query.Active() {
		resp.UnfilteredTotal = unfilteredTotal
	}
	json.NewEncoder(w).Encode(resp)
}

type traktShelfSourceItem struct {
	Title     string
	Year      int
	MediaType string
	IMDBID    string
	TMDBID    string
	TVDBID    string
	TraktID   string
	ListedAt  int64
}

type traktShelfDedupeItem struct {
	item traktShelfSourceItem
}

type TraktShelfResponse struct {
	Items           []models.TrendingItem `json:"items"`
	Total           int                   `json:"total"`
	UnfilteredTotal int                   `json:"unfilteredTotal,omitempty"`
	Genres          []string              `json:"genres,omitempty"`
	AlphabetBuckets []string              `json:"alphabetBuckets,omitempty"`
}

// TraktList returns enriched Trakt watchlist/custom-list items for use in home shelves.
func (h *MetadataHandler) TraktList(w http.ResponseWriter, r *http.Request) {
	if h.TraktClient == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "trakt client unavailable"})
		return
	}
	if h.UsersService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "users service unavailable"})
		return
	}

	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "userId parameter required"})
		return
	}
	user, ok := h.UsersService.Get(userID)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "user not found"})
		return
	}

	accountID := strings.TrimSpace(r.URL.Query().Get("accountId"))
	listType := strings.TrimSpace(r.URL.Query().Get("listType"))
	listID := strings.TrimSpace(r.URL.Query().Get("listId"))
	if accountID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "accountId parameter required"})
		return
	}
	if listType != "watchlist" && listType != "custom" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid listType"})
		return
	}
	if listType == "custom" && listID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "listId parameter required for custom lists"})
		return
	}
	if accountID == "__all__" && listType != "watchlist" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "all accounts is only supported for watchlists"})
		return
	}

	hideUnreleased := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideUnreleased"))) == "true"
	hideWatched := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideWatched"))) == "true"
	query := parseDisplayListQuery(r)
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

	settings, err := h.CfgManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to load settings"})
		return
	}

	traktAccounts, err := h.resolveTraktShelfAccounts(user, settings, accountID)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		status := http.StatusForbidden
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	sourceItems, err := h.fetchTraktShelfItems(r.Context(), settings, traktAccounts, listType, listID)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	curated := make([]metadatapkg.CuratedItem, 0, len(sourceItems))
	for _, item := range sourceItems {
		tmdbID, _ := strconv.ParseInt(item.TMDBID, 10, 64)
		tvdbID, _ := strconv.ParseInt(item.TVDBID, 10, 64)
		curated = append(curated, metadatapkg.CuratedItem{
			Title:  item.Title,
			TMDBID: tmdbID, TVDBID: tvdbID,
			Year:      item.Year,
			IMDBID:    item.IMDBID,
			MediaType: item.MediaType,
		})
	}

	label := strings.TrimSpace(r.URL.Query().Get("name"))
	if label == "" {
		if listType == "watchlist" {
			label = "Trakt Watchlist"
		} else {
			label = "Trakt List"
		}
	}

	if _, ok := h.serviceForUser(userID).(shelfCardsService); ok && progressiveShelfRequest(r) {
		resp := h.buildShelfFromCurated(w, r, curated, label, userID, hideUnreleased, hideWatched, limit, offset)
		if resp != nil {
			json.NewEncoder(w).Encode(resp)
		}
		return
	}
	service := h.serviceForUser(userID)
	items, err := getCuratedListForRequest(r, service, curated, label)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	unfilteredTotal := len(items)
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	if hideUnreleased {
		policy.IncludeMovies = false
		policy.IncludeShows = false
	}
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	if hideWatched && h.HistoryService != nil {
		items = filterWatchedItems(items, userID, h.HistoryService)
	}
	items = h.filterTrendingByKids(r.Context(), userID, service, items)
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
	resp := TraktShelfResponse{
		Items:           items,
		Total:           filteredTotal,
		Genres:          genres,
		AlphabetBuckets: alphabet,
	}
	if hideUnreleased || hideWatched {
		resp.UnfilteredTotal = unfilteredTotal
	}
	json.NewEncoder(w).Encode(resp)
}

func (h *MetadataHandler) resolveTraktShelfAccounts(user models.User, settings config.Settings, requestedAccountID string) ([]config.TraktAccount, error) {
	if requestedAccountID == "__all__" {
		if h.AccountsService == nil {
			return nil, fmt.Errorf("accounts service unavailable")
		}
		account, ok := h.AccountsService.Get(user.AccountID)
		if !ok || !account.IsMaster {
			return nil, fmt.Errorf("all trakt accounts are only available to master accounts")
		}
		accounts := make([]config.TraktAccount, 0, len(settings.Trakt.Accounts))
		for _, acc := range settings.Trakt.Accounts {
			if strings.TrimSpace(acc.AccessToken) != "" {
				accounts = append(accounts, acc)
			}
		}
		return accounts, nil
	}

	acc := settings.Trakt.GetAccountByID(requestedAccountID)
	if acc == nil {
		return nil, fmt.Errorf("trakt account not found")
	}

	if h.AccountsService != nil {
		if account, ok := h.AccountsService.Get(user.AccountID); ok && account.IsMaster {
			return []config.TraktAccount{*acc}, nil
		}
	}
	if acc.OwnerAccountID != "" && acc.OwnerAccountID != user.AccountID {
		return nil, fmt.Errorf("trakt account is not available to this profile")
	}

	return []config.TraktAccount{*acc}, nil
}
