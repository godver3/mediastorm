package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"novastream/models"
	"novastream/services/watchlist"
)

func displayListQuery(r *http.Request, userID string, overrides map[string]string) url.Values {
	query := r.URL.Query()
	query.Del("source")
	if query.Get("userId") == "" {
		query.Set("userId", userID)
	}
	for key, value := range overrides {
		if strings.TrimSpace(value) == "" {
			query.Del(key)
			continue
		}
		query.Set(key, value)
	}
	return query
}

func firstQueryValue(r *http.Request, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(r.URL.Query().Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func watchTMDBShelfID(listURL string) (string, bool) {
	listURL = strings.TrimSpace(listURL)
	if !strings.HasPrefix(listURL, watchTMDBShelfURLPrefix) {
		return "", false
	}
	shelfID := strings.TrimSpace(strings.TrimPrefix(listURL, watchTMDBShelfURLPrefix))
	return shelfID, shelfID != ""
}

func (h *DisplayListHandler) watchTMDBShelfOverrides(userID, shelfID string, views ...string) (map[string]string, bool) {
	if h.MetadataHandler == nil {
		return nil, false
	}
	view := ""
	if len(views) > 0 {
		view = views[0]
	}
	home := h.homeViewSettings(userID)
	home = models.ResolveHomeView(home, view)
	for _, shelf := range home.Shelves {
		if shelf.ID == shelfID && strings.EqualFold(strings.TrimSpace(shelf.Type), "tmdb") {
			return tmdbShelfQueryOverrides(shelf.TMDBSourceType, shelf.TMDBSourceID, shelf.TMDBMediaType, shelf.Sort, shelf.TMDBDiscoverQuery), true
		}
	}
	return nil, false
}

func tmdbShelfQueryOverrides(sourceType, sourceID, mediaType, sortBy, discoverQuery string) map[string]string {
	return map[string]string{
		"url":           "",
		"sourceType":    sourceType,
		"sourceId":      sourceID,
		"mediaType":     mediaType,
		"sort":          sortBy,
		"discoverQuery": discoverQuery,
	}
}

func (h *DisplayListHandler) delegateMetadata(
	w http.ResponseWriter,
	r *http.Request,
	source string,
	handler func(http.ResponseWriter, *http.Request),
	query url.Values,
) {
	query = cappedDisplayListQuery(query)
	filters := &progressiveShelfFilters{}
	ctx := r.Context()
	if progressiveShelfRequest(r) && progressiveShelfSource(source) {
		filters.hidden = h.HiddenItemsService
		if filters.hidden != nil {
			items, err := filters.hidden.List(query.Get("userId"))
			filters.hasHidden = err != nil || len(items) > 0
		}
		ctx = context.WithValue(ctx, progressiveShelfFiltersKey{}, filters)
	}
	delegated := r.Clone(ctx)
	delegatedURL := *r.URL
	delegatedURL.RawQuery = query.Encode()
	delegated.URL = &delegatedURL

	if displayListHidesWatched(r, source) && !sourceFiltersWatched(source) && h.MetadataHandler != nil {
		if payload, status, ok := h.watchedFilteredWindow(delegated, handler, source, query); ok {
			normalised := payload
			if h.HiddenItemsService != nil && !filters.applied {
				normalised = h.filterHiddenPayload(query.Get("userId"), normalised)
			}
			capDisplayListPayload(normalised, query)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(normalised)
			return
		} else if status != 0 {
			http.Error(w, "failed to load display list source", status)
			return
		}
	}

	rec := httptest.NewRecorder()
	handler(rec, delegated)
	if rec.Code >= http.StatusBadRequest {
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}

	var payload interface{}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		http.Error(w, "failed to decode display list source", http.StatusBadGateway)
		return
	}

	normalised := normaliseDisplayListPayload(source, payload)
	if h.HiddenItemsService != nil && !filters.applied {
		normalised = h.filterHiddenPayload(query.Get("userId"), normalised)
	}
	capDisplayListPayload(normalised, query)
	logDisplayListPayloadArtworkTrace(query.Get("userId"), source, normalised)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(normalised)
}

func cappedDisplayListQuery(query url.Values) url.Values {
	capped := make(url.Values, len(query))
	for key, values := range query {
		capped[key] = append([]string(nil), values...)
	}
	offset := 0
	if parsed, err := strconv.Atoi(capped.Get("offset")); err == nil && parsed > 0 {
		offset = parsed
	}
	remaining := maxDiscoveryListItems - offset
	if remaining < 0 {
		remaining = 0
	}
	limit, err := strconv.Atoi(capped.Get("limit"))
	if err != nil || limit <= 0 || limit > remaining {
		forwardedLimit := remaining
		if forwardedLimit == 0 {
			// Metadata handlers treat zero as unlimited. Ask for the smallest
			// possible page and discard it below when the cap is exhausted.
			forwardedLimit = 1
		}
		capped.Set("limit", strconv.Itoa(forwardedLimit))
	}
	return capped
}

func capDisplayListPayload(payload map[string]interface{}, query url.Values) {
	offset := 0
	if parsed, err := strconv.Atoi(query.Get("offset")); err == nil && parsed > 0 {
		offset = parsed
	}
	remaining := maxDiscoveryListItems - offset
	if remaining < 0 {
		remaining = 0
	}

	for _, key := range []string{"items", "movies", "series"} {
		if items, ok := payload[key].([]interface{}); ok && len(items) > remaining {
			payload[key] = items[:remaining]
		}
	}
	for _, key := range []string{"total", "sourceTotal", "unfilteredTotal"} {
		switch value := payload[key].(type) {
		case float64:
			if value > maxDiscoveryListItems {
				payload[key] = float64(maxDiscoveryListItems)
			}
		case int:
			if value > maxDiscoveryListItems {
				payload[key] = maxDiscoveryListItems
			}
		}
	}
}

func (h *DisplayListHandler) filterHiddenPayload(userID string, payload map[string]interface{}) map[string]interface{} {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return payload
	}
	// Preserve the source's pre-pagination total before replacing `total` with
	// the visible count from this response page. Clients need this value to know
	// that another page exists even when the current page has hidden items (or
	// simply contains fewer records than the full source).
	if total, ok := payload["total"]; ok {
		payload["sourceTotal"] = total
	}
	for _, key := range []string{"items", "movies", "series"} {
		rawItems, ok := payload[key].([]interface{})
		if !ok {
			continue
		}
		filtered := rawItems[:0]
		for _, raw := range rawItems {
			itemMap, ok := raw.(map[string]interface{})
			if !ok {
				filtered = append(filtered, raw)
				continue
			}
			titleMap, ok := itemMap["title"].(map[string]interface{})
			if !ok {
				titleMap = itemMap
			}
			if h.HiddenItemsService.ShouldHideTitleMap(userID, titleMap) {
				continue
			}
			filtered = append(filtered, raw)
		}
		payload[key] = filtered
		if key == "items" {
			payload["total"] = len(filtered)
		}
	}
	return payload
}

func normaliseDisplayListPayload(source string, payload interface{}) map[string]interface{} {
	switch typed := payload.(type) {
	case []interface{}:
		return map[string]interface{}{
			"source": source,
			"items":  typed,
			"total":  len(typed),
		}
	case map[string]interface{}:
		typed["source"] = source
		if _, ok := typed["items"]; !ok {
			if movies, ok := typed["movies"]; ok {
				typed["items"] = movies
			}
		}
		if _, ok := typed["total"]; !ok {
			if items, ok := typed["items"].([]interface{}); ok {
				typed["total"] = len(items)
			}
		}
		return typed
	default:
		return map[string]interface{}{
			"source": source,
			"items":  []interface{}{},
			"total":  0,
		}
	}
}

func (h *DisplayListHandler) requireUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	return requireRouteUser(w, r, h.Users)
}

func (h *DisplayListHandler) metadataForUser(userID string) metadataService {
	metadataSvc := h.MetadataService
	if h.MetadataHandler != nil {
		metadataSvc = h.MetadataHandler.serviceForUser(userID)
	}
	return metadataSvc
}

func (h *DisplayListHandler) enrich(userID string, items []models.WatchlistItem, r *http.Request) {
	metadataSvc := h.metadataForUser(userID)

	if h.HistoryService != nil {
		wh, whErr := h.HistoryService.ListWatchHistory(userID)
		cw, _ := h.HistoryService.ListSeriesStates(userID)
		pp, _ := h.HistoryService.ListPlaybackProgress(userID)
		if whErr == nil {
			idx := buildWatchStateIndex(wh, cw, pp)
			warmEpisodeCounts := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("includeUnwatchedCounts")), "true")
			enrichWatchlistItems(items, idx, metadataSvc, warmEpisodeCounts)
		}
	}

	enrichWatchlistRatings(r.Context(), items, metadataSvc)
	enrichWatchlistArtwork(items, metadataSvc)
	enrichDisplayListReleases(r, items, metadataSvc)
}

func enrichDisplayListReleases(r *http.Request, items []models.WatchlistItem, meta metadataService) {
	if meta == nil || len(items) == 0 {
		return
	}

	enrichDisplayListSeriesReleases(items, meta)

	queries := make([]models.BatchMovieReleasesQuery, 0)
	indexes := make([]int, 0)
	for i := range items {
		if strings.ToLower(strings.TrimSpace(items[i].MediaType)) != "movie" {
			continue
		}
		tmdbID, _ := watchlist.NumericIDs(items[i].ExternalIDs)
		imdbID := strings.TrimSpace(items[i].ExternalIDs["imdb"])
		if tmdbID <= 0 && imdbID == "" {
			continue
		}
		queries = append(queries, models.BatchMovieReleasesQuery{
			TitleID: items[i].ID,
			TMDBID:  tmdbID,
			IMDBID:  imdbID,
		})
		indexes = append(indexes, i)
	}
	if len(queries) == 0 {
		return
	}

	results := meta.BatchMovieReleases(r.Context(), queries)
	for i, result := range results {
		if i >= len(indexes) {
			break
		}
		idx := indexes[i]
		items[idx].Status = result.Status
		items[idx].Theatrical = result.Theatrical
		items[idx].HomeRelease = result.HomeRelease
		if items[idx].Status == "" {
			items[idx].Status = models.MovieReleaseStatusFromWindows(items[idx].Theatrical, items[idx].HomeRelease)
		}
	}
}

// cachedSeriesReleaseProvider is the optional cache-only series release lookup.
type cachedSeriesReleaseProvider interface {
	GetCachedSeriesRelease(tmdbID int64, tvdbID int64) (status string, releaseDate string)
}

// enrichDisplayListSeriesReleases refreshes series release status and premiere
// date from cached metadata: saved items keep the status from when they were
// added (often none), so an unreleased show would otherwise carry no badge.
func enrichDisplayListSeriesReleases(items []models.WatchlistItem, meta metadataService) {
	cached, ok := meta.(cachedSeriesReleaseProvider)
	if !ok {
		return
	}
	for i := range items {
		switch strings.ToLower(strings.TrimSpace(items[i].MediaType)) {
		case "series", "tv", "show":
		default:
			continue
		}
		tmdbID, tvdbID := watchlist.NumericIDs(items[i].ExternalIDs)
		if tmdbID <= 0 && tvdbID <= 0 {
			continue
		}
		status, releaseDate := cached.GetCachedSeriesRelease(tmdbID, tvdbID)
		if status != "" {
			items[i].Status = status
		}
		if releaseDate != "" {
			items[i].ReleaseDate = releaseDate
		}
	}
}

func logDisplayListWatchlistArtworkTrace(userID, source string, items []models.WatchlistItem) {
	if source != "watchlist" && source != "custom-list" {
		return
	}
	for _, item := range items {
		name := strings.ToLower(strings.TrimSpace(item.Name))
		isTarget := strings.Contains(name, "bang my box") || strings.Contains(name, "robyn bird") || strings.Contains(name, "robin byrd")
		hasAnyArtwork := item.PosterURL != "" || item.TextPosterURL != "" || item.BackdropURL != "" ||
			item.TextBackdropURL != "" || len(item.BackdropURLs) > 0
		if !isTarget && hasAnyArtwork {
			continue
		}
		log.Printf(
			"[display-list][artwork] user=%s id=%s mediaType=%s name=%q year=%d target=%t poster=%t textPoster=%t backdrop=%t textBackdrop=%t backdropCount=%d externalIds=%v",
			userID,
			item.ID,
			item.MediaType,
			item.Name,
			item.Year,
			isTarget,
			item.PosterURL != "",
			item.TextPosterURL != "",
			item.BackdropURL != "",
			item.TextBackdropURL != "",
			len(item.BackdropURLs),
			item.ExternalIDs,
		)
	}
}

func logDisplayListPayloadArtworkTrace(userID, source string, payload map[string]interface{}) {
	rawItems, ok := payload["items"].([]interface{})
	if !ok {
		return
	}
	for _, raw := range rawItems {
		itemMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		titleMap, ok := itemMap["title"].(map[string]interface{})
		if !ok {
			titleMap = itemMap
		}
		name := displayListString(titleMap["name"])
		if name == "" {
			name = displayListString(titleMap["title"])
		}
		normalizedName := strings.ToLower(strings.TrimSpace(name))
		isTarget := strings.Contains(normalizedName, "bang my box") || strings.Contains(normalizedName, "robyn bird") || strings.Contains(normalizedName, "robin byrd")
		if !isTarget {
			continue
		}
		posterURL := displayListNestedURL(titleMap["poster"])
		textPosterURL := displayListNestedURL(titleMap["textPoster"])
		backdropURL := displayListNestedURL(titleMap["backdrop"])
		textBackdropURL := displayListNestedURL(titleMap["textBackdrop"])
		log.Printf(
			"[display-list][artwork] user=%s source=%s id=%s mediaType=%s name=%q year=%v target=%t poster=%t textPoster=%t backdrop=%t textBackdrop=%t tmdbId=%v tvdbId=%v imdbId=%v",
			userID,
			source,
			displayListString(titleMap["id"]),
			displayListString(titleMap["mediaType"]),
			name,
			titleMap["year"],
			isTarget,
			posterURL != "",
			textPosterURL != "",
			backdropURL != "",
			textBackdropURL != "",
			titleMap["tmdbId"],
			titleMap["tvdbId"],
			titleMap["imdbId"],
		)
	}
}

func displayListString(value interface{}) string {
	if s, ok := value.(string); ok {
		return s
	}
	return ""
}

func displayListNestedURL(value interface{}) string {
	m, ok := value.(map[string]interface{})
	if !ok {
		return ""
	}
	return displayListString(m["url"])
}
