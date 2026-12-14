package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"

	"novastream/services/plex"
)

// GetHomeUsers returns the list of users in the Plex Home for an account.
// GET /admin/api/plex/accounts/{accountID}/users
func (h *PlexAccountsHandler) GetHomeUsers(w http.ResponseWriter, r *http.Request) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		jsonError(w, "Account ID required", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		jsonError(w, "Failed to load settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	account := settings.Plex.GetAccountByID(accountID)
	if account == nil {
		jsonError(w, "Account not found", http.StatusNotFound)
		return
	}

	// Verify ownership
	loginAccount, ok := h.accountsService.Get(session.AccountID)
	if !ok || (!loginAccount.IsMaster && account.OwnerAccountID != session.AccountID) {
		jsonError(w, "Not authorized", http.StatusForbidden)
		return
	}

	if account.AuthToken == "" {
		jsonError(w, "Plex account not connected", http.StatusBadRequest)
		return
	}

	if h.plexClient == nil {
		jsonError(w, "Plex client not initialized", http.StatusInternalServerError)
		return
	}

	users, err := h.plexClient.GetHomeUsers(account.AuthToken)
	if err != nil {
		jsonError(w, "Failed to get home users: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"users": users,
		"count": len(users),
	})
}

// PlexHistoryItemResponse is the JSON response for a Plex watch history item.
type PlexHistoryItemResponse struct {
	RatingKey   string            `json:"ratingKey"`
	Title       string            `json:"title"`
	Type        string            `json:"type"` // "movie" or "episode"
	Year        int               `json:"year,omitempty"`
	SeriesTitle string            `json:"seriesTitle,omitempty"`
	Season      int               `json:"season,omitempty"`
	Episode     int               `json:"episode,omitempty"`
	ViewedAt    int64             `json:"viewedAt"`
	ExternalIDs map[string]string `json:"externalIds,omitempty"`
	ServerName  string            `json:"serverName,omitempty"`
}

// GetHistory fetches watch history from connected Plex servers.
// GET /admin/api/plex/accounts/{accountID}/history
// Supports SSE streaming with ?stream=true for progress updates
func (h *PlexAccountsHandler) GetHistory(w http.ResponseWriter, r *http.Request) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		jsonError(w, "Account ID required", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		jsonError(w, "Failed to load settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	account := settings.Plex.GetAccountByID(accountID)
	if account == nil {
		jsonError(w, "Account not found", http.StatusNotFound)
		return
	}

	// Verify ownership
	loginAccount, ok := h.accountsService.Get(session.AccountID)
	if !ok || (!loginAccount.IsMaster && account.OwnerAccountID != session.AccountID) {
		jsonError(w, "Not authorized", http.StatusForbidden)
		return
	}

	if account.AuthToken == "" {
		jsonError(w, "Plex account not connected", http.StatusBadRequest)
		return
	}

	if h.plexClient == nil {
		jsonError(w, "Plex client not initialized", http.StatusInternalServerError)
		return
	}

	// Parse limit from query params (default 500)
	limit := 500
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 5000 {
			limit = parsed
		}
	}

	// Parse plexUserId filter from query params (0 = no filter, show all users)
	plexUserID := 0
	if uid := r.URL.Query().Get("plexUserId"); uid != "" {
		if parsed, err := strconv.Atoi(uid); err == nil && parsed > 0 {
			plexUserID = parsed
		}
	}

	// Check if streaming is requested
	if r.URL.Query().Get("stream") == "true" {
		h.getHistoryStream(w, r, account.AuthToken, limit, plexUserID)
		return
	}

	// Non-streaming: fetch all at once
	historyItems, err := h.plexClient.GetAllWatchHistory(account.AuthToken, limit, plexUserID)
	if err != nil {
		jsonError(w, "Failed to fetch watch history: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Convert to response format
	items := h.convertHistoryItems(historyItems)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items": items,
		"count": len(items),
	})
}

// getHistoryStream streams watch history with SSE progress updates
func (h *PlexAccountsHandler) getHistoryStream(w http.ResponseWriter, r *http.Request, authToken string, limit, plexUserID int) {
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

	// Progress callback
	progress := func(stage string, current, total int) {
		sendProgress(stage, current, total)
	}

	// Fetch with progress
	historyItems, err := h.plexClient.GetAllWatchHistoryWithProgress(authToken, limit, plexUserID, progress)
	if err != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type":  "error",
			"error": err.Error(),
		})
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
		return
	}

	// Convert and send final result
	items := h.convertHistoryItems(historyItems)
	data, _ := json.Marshal(map[string]interface{}{
		"type":  "complete",
		"items": items,
		"count": len(items),
	})
	fmt.Fprintf(w, "data: %s\n\n", data)
	flusher.Flush()
}

// convertHistoryItems converts plex history items to response format
func (h *PlexAccountsHandler) convertHistoryItems(historyItems []plex.WatchHistoryItem) []PlexHistoryItemResponse {
	items := make([]PlexHistoryItemResponse, 0, len(historyItems))
	for _, item := range historyItems {
		respItem := PlexHistoryItemResponse{
			RatingKey:   item.RatingKey,
			Title:       item.Title,
			Type:        item.Type,
			Year:        item.Year,
			ViewedAt:    item.ViewedAt,
			ExternalIDs: item.ExternalIDs,
			ServerName:  item.ServerName,
		}

		// For episodes, set series info
		if item.Type == "episode" {
			respItem.SeriesTitle = item.GrandparentTitle
			respItem.Season = item.ParentIndex
			respItem.Episode = item.Index
		}

		items = append(items, respItem)
	}
	return items
}

// GetServers returns owned Plex servers and their selectable connection URLs.
// GET /admin/api/plex/accounts/{accountID}/servers
func (h *PlexAccountsHandler) GetServers(w http.ResponseWriter, r *http.Request) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		jsonError(w, "Account ID required", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		jsonError(w, "Failed to load settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	account := settings.Plex.GetAccountByID(accountID)
	if account == nil {
		jsonError(w, "Account not found", http.StatusNotFound)
		return
	}

	// Verify ownership
	loginAccount, ok := h.accountsService.Get(session.AccountID)
	if !ok || (!loginAccount.IsMaster && account.OwnerAccountID != session.AccountID) {
		jsonError(w, "Not authorized", http.StatusForbidden)
		return
	}

	if account.AuthToken == "" {
		jsonError(w, "Plex account not connected", http.StatusBadRequest)
		return
	}

	if h.plexClient == nil {
		jsonError(w, "Plex client not initialized", http.StatusInternalServerError)
		return
	}

	servers, err := h.plexClient.GetOwnedVisibleServers(account.AuthToken)
	if err != nil {
		jsonError(w, "Failed to get servers: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Convert to simple response
	type serverInfo struct {
		ID          string                `json:"id"`
		Name        string                `json:"name"`
		Platform    string                `json:"platform"`
		Online      bool                  `json:"online"`
		Connections []plex.PlexConnection `json:"connections"`
	}

	result := make([]serverInfo, 0, len(servers))
	for _, s := range servers {
		connections := make([]plex.PlexConnection, 0, len(s.Connections))
		for _, connection := range s.Connections {
			if _, err := plex.NormalizeServerURL(connection.URI); err == nil {
				connections = append(connections, connection)
			}
		}
		result = append(result, serverInfo{
			ID:          s.ClientIdentifier,
			Name:        s.Name,
			Platform:    s.Platform,
			Online:      s.Presence,
			Connections: connections,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"servers": result,
		"count":   len(result),
	})
}

// PlexWatchlistItemResponse is the JSON response for a Plex watchlist item.
type PlexWatchlistItemResponse struct {
	RatingKey   string            `json:"ratingKey"`
	Title       string            `json:"title"`
	Type        string            `json:"type"` // "movie" or "show"
	Year        int               `json:"year,omitempty"`
	PosterURL   string            `json:"posterUrl,omitempty"`
	ExternalIDs map[string]string `json:"externalIds,omitempty"`
}

// GetWatchlist fetches watchlist from Plex for a specific account.
// GET /admin/api/plex/accounts/{accountID}/watchlist
// Supports SSE streaming with ?stream=true for progress updates
func (h *PlexAccountsHandler) GetWatchlist(w http.ResponseWriter, r *http.Request) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		jsonError(w, "Account ID required", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		jsonError(w, "Failed to load settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	account := settings.Plex.GetAccountByID(accountID)
	if account == nil {
		jsonError(w, "Account not found", http.StatusNotFound)
		return
	}

	// Verify ownership
	loginAccount, ok := h.accountsService.Get(session.AccountID)
	if !ok || (!loginAccount.IsMaster && account.OwnerAccountID != session.AccountID) {
		jsonError(w, "Not authorized", http.StatusForbidden)
		return
	}

	if account.AuthToken == "" {
		jsonError(w, "Plex account not connected", http.StatusBadRequest)
		return
	}

	if h.plexClient == nil {
		jsonError(w, "Plex client not initialized", http.StatusInternalServerError)
		return
	}

	// Check if streaming is requested
	if r.URL.Query().Get("stream") == "true" {
		h.getWatchlistStream(w, r, account.AuthToken)
		return
	}

	// Non-streaming: fetch all at once
	watchlistItems, err := h.plexClient.GetWatchlist(account.AuthToken)
	if err != nil {
		jsonError(w, "Failed to fetch watchlist: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Fetch details in parallel
	externalIDsList := h.plexClient.GetWatchlistDetailsWithProgress(account.AuthToken, watchlistItems, nil)

	// Convert to response format
	items := h.convertWatchlistItems(watchlistItems, externalIDsList)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items": items,
		"count": len(items),
	})
}
