package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"

	"novastream/services/plex"
)

// getWatchlistStream streams watchlist with SSE progress updates
func (h *PlexAccountsHandler) getWatchlistStream(w http.ResponseWriter, r *http.Request, authToken string) {
	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		jsonError(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	// Send progress updates via SSE
	sendProgress := func(stage string, current, total int) {
		data, _ := json.Marshal(map[string]interface{}{
			"type":    "progress",
			"stage":   stage,
			"current": current,
			"total":   total,
		})
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	// Fetch watchlist with progress
	watchlistItems, err := h.plexClient.GetWatchlistWithProgress(authToken, func(stage string, current, total int) {
		sendProgress(stage, current, total)
	})
	if err != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type":  "error",
			"error": err.Error(),
		})
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
		return
	}

	// Fetch details in parallel with progress
	externalIDsList := h.plexClient.GetWatchlistDetailsWithProgress(authToken, watchlistItems, func(stage string, current, total int) {
		sendProgress(stage, current, total)
	})

	// Convert and send final result
	items := h.convertWatchlistItems(watchlistItems, externalIDsList)
	data, _ := json.Marshal(map[string]interface{}{
		"type":  "complete",
		"items": items,
		"count": len(items),
	})
	fmt.Fprintf(w, "data: %s\n\n", data)
	flusher.Flush()
}

// convertWatchlistItems converts plex watchlist items to response format
func (h *PlexAccountsHandler) convertWatchlistItems(watchlistItems []plex.WatchlistItem, externalIDsList []map[string]string) []PlexWatchlistItemResponse {
	items := make([]PlexWatchlistItemResponse, 0, len(watchlistItems))
	for i, item := range watchlistItems {
		var externalIDs map[string]string
		if externalIDsList != nil && i < len(externalIDsList) {
			externalIDs = externalIDsList[i]
		}
		if externalIDs == nil {
			externalIDs = plex.ParseGUID(item.GUID)
		}

		respItem := PlexWatchlistItemResponse{
			RatingKey:   item.RatingKey,
			Title:       item.Title,
			Type:        plex.NormalizeMediaType(item.Type),
			Year:        item.Year,
			PosterURL:   item.Thumb,
			ExternalIDs: externalIDs,
		}

		items = append(items, respItem)
	}
	return items
}
