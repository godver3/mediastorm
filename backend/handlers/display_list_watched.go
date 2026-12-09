package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"novastream/models"
)

// displayListHidesWatched reports whether a display-list request should drop
// fully watched titles. The watchlist and history-driven sources (continue
// watching, recently watched) always show everything.
func displayListHidesWatched(r *http.Request, source string) bool {
	if !strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("hideWatched")), "true") {
		return false
	}
	switch source {
	case "watchlist", "continue-watching", "recently-watched":
		return false
	}
	return true
}

// filterWatchedWatchlistItems drops items whose enriched watch state is complete.
func filterWatchedWatchlistItems(items []models.WatchlistItem) []models.WatchlistItem {
	visible := make([]models.WatchlistItem, 0, len(items))
	for _, item := range items {
		if item.WatchState != "complete" {
			visible = append(visible, item)
		}
	}
	return visible
}

// filterWatchedPayload drops fully watched titles from a delegated metadata
// payload. Sources that already filter by hideWatched pass through unchanged
// (their items are unwatched); the rest (top ten, genre, decade, similar,
// recommendations, collections, AI) are filtered here. Like filterHiddenPayload
// it keeps the source total as sourceTotal so clients still page onward.
func filterWatchedPayload(userID string, historySvc historyServiceInterface, payload map[string]interface{}) map[string]interface{} {
	userID = strings.TrimSpace(userID)
	if userID == "" || historySvc == nil {
		return payload
	}
	removed := 0
	for _, key := range []string{"items", "movies", "series"} {
		rawItems, ok := payload[key].([]interface{})
		if !ok {
			continue
		}
		filtered := make([]interface{}, 0, len(rawItems))
		for _, raw := range rawItems {
			if payloadItemWatched(userID, historySvc, raw) {
				removed++
				continue
			}
			filtered = append(filtered, raw)
		}
		payload[key] = filtered
	}
	if removed == 0 {
		return payload
	}
	if _, ok := payload["sourceTotal"]; !ok {
		if total, ok := payload["total"]; ok {
			payload["sourceTotal"] = total
		}
	}
	if items, ok := payload["items"].([]interface{}); ok {
		payload["total"] = len(items)
	}
	return payload
}

func payloadItemWatched(userID string, historySvc historyServiceInterface, raw interface{}) bool {
	itemMap, ok := raw.(map[string]interface{})
	if !ok {
		return false
	}
	titleMap, ok := itemMap["title"].(map[string]interface{})
	if !ok {
		titleMap = itemMap
	}
	encoded, err := json.Marshal(titleMap)
	if err != nil {
		return false
	}
	var title models.Title
	if err := json.Unmarshal(encoded, &title); err != nil {
		return false
	}
	return isTrendingItemWatched(models.TrendingItem{Title: title}, userID, historySvc)
}

// sourceFiltersWatched lists display-list sources whose metadata handler
// already applies hideWatched before paginating.
func sourceFiltersWatched(source string) bool {
	switch source {
	case "trending", "popular-on-server", "mdblist", "tmdb-list", "trakt-list",
		"simkl-list", "publicmetadb-list", "letterboxd-list", "stremio":
		return true
	}
	return false
}

// watchedFilteredWindow serves a page of a source that does not filter watched
// titles itself. Clients page by the visible count, so the page must come from
// the filtered list: read the source from its start, drop watched titles, then
// slice. The read window grows (to the discovery cap) until the page is full
// or the source ends. ok is false (status 0) when the payload has no item list,
// so the caller falls back to the unfiltered path.
func (h *DisplayListHandler) watchedFilteredWindow(
	r *http.Request,
	handler func(http.ResponseWriter, *http.Request),
	source string,
	query url.Values,
) (map[string]interface{}, int, bool) {
	limit, offset := 0, 0
	if v, err := strconv.Atoi(query.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if v, err := strconv.Atoi(query.Get("offset")); err == nil && v > 0 {
		offset = v
	}
	want := offset + limit
	window := want * 2
	if limit == 0 || window > maxDiscoveryListItems {
		window = maxDiscoveryListItems
	}
	userID := query.Get("userId")
	for {
		windowQuery := cloneValues(query)
		windowQuery.Set("offset", "0")
		windowQuery.Set("limit", strconv.Itoa(window))
		req := r.Clone(r.Context())
		u := *r.URL
		u.RawQuery = windowQuery.Encode()
		req.URL = &u
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code >= http.StatusBadRequest {
			return nil, rec.Code, false
		}
		var raw interface{}
		if err := json.NewDecoder(rec.Body).Decode(&raw); err != nil {
			return nil, http.StatusBadGateway, false
		}
		payload := normaliseDisplayListPayload(source, raw)
		items, ok := payload["items"].([]interface{})
		if !ok {
			return nil, 0, false
		}
		read := len(items)
		sourceTotal := read
		if t, ok := payload["total"].(float64); ok && int(t) > sourceTotal {
			sourceTotal = int(t)
		}
		payload = filterWatchedPayload(userID, h.MetadataHandler.HistoryService, payload)
		visible := payload["items"].([]interface{})
		exhausted := read < window || read >= sourceTotal
		if len(visible) < want && !exhausted && window < maxDiscoveryListItems {
			window *= 2
			if window > maxDiscoveryListItems {
				window = maxDiscoveryListItems
			}
			continue
		}
		total := len(visible)
		if !exhausted {
			// Unknown remainder: keep the total past this page so clients ask again.
			total += sourceTotal - read
		}
		page := visible
		if offset >= len(page) {
			page = []interface{}{}
		} else {
			page = page[offset:]
		}
		if limit > 0 && limit < len(page) {
			page = page[:limit]
		}
		payload["items"] = page
		payload["total"] = total
		delete(payload, "sourceTotal")
		return payload, 0, true
	}
}

func cloneValues(values url.Values) url.Values {
	out := make(url.Values, len(values))
	for k, v := range values {
		out[k] = append([]string(nil), v...)
	}
	return out
}
