package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/services/trakt"
)

// Disconnect removes OAuth tokens from a Trakt account.
// POST /api/trakt/accounts/{id}/disconnect
func (h *TraktAccountsHandler) Disconnect(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		jsonError(w, "Account ID required", http.StatusBadRequest)
		return
	}

	if !updateSettings(w, h.configManager, "Failed to save settings: ", func(settings *config.Settings) error {

		account := settings.Trakt.GetAccountByID(accountID)
		if account == nil {
			jsonError(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		if !requireTraktAccountAccess(w, r, account) {
			return errSettingsUpdateAborted
		}

		account.AccessToken = ""
		account.RefreshToken = ""
		account.ExpiresAt = 0
		account.Username = ""

		settings.Trakt.UpdateAccount(*account)
		return nil
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// SetScrobbling enables or disables scrobbling for a Trakt account.
// POST /api/trakt/accounts/{id}/scrobbling
func (h *TraktAccountsHandler) SetScrobbling(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		jsonError(w, "Account ID required", http.StatusBadRequest)
		return
	}

	var req struct {
		Enabled bool `json:"enabled"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if !updateSettings(w, h.configManager, "Failed to save settings: ", func(settings *config.Settings) error {

		account := settings.Trakt.GetAccountByID(accountID)
		if account == nil {
			jsonError(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		if !requireTraktAccountAccess(w, r, account) {
			return errSettingsUpdateAborted
		}

		account.ScrobblingEnabled = req.Enabled
		settings.Trakt.UpdateAccount(*account)
		return nil
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":           true,
		"scrobblingEnabled": req.Enabled,
	})
}

// GetWatchlist retrieves the watchlist for a specific Trakt account.
// GET /api/trakt/accounts/{id}/watchlist
func (h *TraktAccountsHandler) GetWatchlist(w http.ResponseWriter, r *http.Request) {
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

	account := settings.Trakt.GetAccountByID(accountID)
	if account == nil {
		jsonError(w, "Account not found", http.StatusNotFound)
		return
	}
	if !requireTraktAccountAccess(w, r, account) {
		return
	}

	accessToken, err := h.ensureValidAccountToken(account)
	if err != nil {
		jsonError(w, "Failed to validate token: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if accessToken == "" {
		jsonError(w, "Account not connected", http.StatusUnauthorized)
		return
	}

	// Update client with account credentials
	tc := h.traktClient.WithCredentials(account.ClientID, account.ClientSecret)

	items, err := tc.GetAllWatchlist(accessToken)
	if err != nil {
		jsonError(w, "Failed to fetch watchlist: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Convert to normalized format
	normalizedItems := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		normalized := map[string]interface{}{
			"type":     trakt.NormalizeMediaType(item.Type),
			"listedAt": item.ListedAt,
		}

		if item.Movie != nil {
			normalized["title"] = item.Movie.Title
			normalized["year"] = item.Movie.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Movie.IDs)
		} else if item.Show != nil {
			normalized["title"] = item.Show.Title
			normalized["year"] = item.Show.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Show.IDs)
		}

		normalizedItems = append(normalizedItems, normalized)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items": normalizedItems,
		"count": len(normalizedItems),
	})
}

// GetHistory retrieves the watch history for a specific Trakt account.
// GET /api/trakt/accounts/{id}/history
func (h *TraktAccountsHandler) GetHistory(w http.ResponseWriter, r *http.Request) {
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

	account := settings.Trakt.GetAccountByID(accountID)
	if account == nil {
		jsonError(w, "Account not found", http.StatusNotFound)
		return
	}
	if !requireTraktAccountAccess(w, r, account) {
		return
	}

	accessToken, err := h.ensureValidAccountToken(account)
	if err != nil {
		jsonError(w, "Failed to validate token: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if accessToken == "" {
		jsonError(w, "Account not connected", http.StatusUnauthorized)
		return
	}

	// Update client with account credentials
	tc := h.traktClient.WithCredentials(account.ClientID, account.ClientSecret)

	// Check if all items requested
	if r.URL.Query().Get("all") == "true" {
		items, err := tc.GetAllWatchHistory(accessToken)
		if err != nil {
			jsonError(w, "Failed to fetch history: "+err.Error(), http.StatusInternalServerError)
			return
		}

		normalizedItems := h.normalizeHistoryItems(items)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"items":      normalizedItems,
			"count":      len(normalizedItems),
			"totalCount": len(normalizedItems),
		})
		return
	}

	// Parse pagination params
	page := 1
	limit := 100
	if p := r.URL.Query().Get("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}

	items, totalCount, err := tc.GetWatchHistory(accessToken, page, limit, "")
	if err != nil {
		jsonError(w, "Failed to fetch history: "+err.Error(), http.StatusInternalServerError)
		return
	}

	normalizedItems := h.normalizeHistoryItems(items)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items":      normalizedItems,
		"count":      len(normalizedItems),
		"totalCount": totalCount,
		"page":       page,
		"limit":      limit,
	})
}

// normalizeHistoryItems converts Trakt history items to a normalized format.
func (h *TraktAccountsHandler) normalizeHistoryItems(items []trakt.HistoryItem) []map[string]interface{} {
	normalizedItems := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		normalized := map[string]interface{}{
			"id":        item.ID,
			"type":      trakt.NormalizeMediaType(item.Type),
			"watchedAt": item.WatchedAt,
			"action":    item.Action,
		}

		if item.Movie != nil {
			normalized["title"] = item.Movie.Title
			normalized["year"] = item.Movie.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Movie.IDs)
		} else if item.Episode != nil && item.Show != nil {
			normalized["title"] = fmt.Sprintf("%s - S%02dE%02d - %s", item.Show.Title, item.Episode.Season, item.Episode.Number, item.Episode.Title)
			normalized["seriesTitle"] = item.Show.Title
			normalized["episodeTitle"] = item.Episode.Title
			normalized["season"] = item.Episode.Season
			normalized["episode"] = item.Episode.Number
			normalized["year"] = item.Show.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Show.IDs)
			normalized["episodeIds"] = trakt.IDsToMap(item.Episode.IDs)
		}

		normalizedItems = append(normalizedItems, normalized)
	}
	return normalizedItems
}

// ensureValidAccountToken checks if the Trakt access token is valid and refreshes if needed.
func (h *TraktAccountsHandler) ensureValidAccountToken(account *config.TraktAccount) (string, error) {
	return h.traktClient.EnsureValidToken(account, h.configManager)
}

// GetLists retrieves custom lists for a specific Trakt account.
// GET /api/trakt/accounts/{accountID}/lists
func (h *TraktAccountsHandler) GetLists(w http.ResponseWriter, r *http.Request) {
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

	account := settings.Trakt.GetAccountByID(accountID)
	if account == nil {
		jsonError(w, "Account not found", http.StatusNotFound)
		return
	}
	if !requireTraktAccountAccess(w, r, account) {
		return
	}

	accessToken, err := h.ensureValidAccountToken(account)
	if err != nil {
		jsonError(w, "Failed to validate token: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if accessToken == "" {
		jsonError(w, "Account not connected", http.StatusUnauthorized)
		return
	}

	// Update client with account credentials
	tc := h.traktClient.WithCredentials(account.ClientID, account.ClientSecret)

	lists, err := tc.GetUserLists(accessToken)
	if err != nil {
		jsonError(w, "Failed to fetch lists: "+err.Error(), http.StatusInternalServerError)
		return
	}
	smartLists, err := tc.GetUserSmartLists(accessToken)
	if err != nil {
		jsonError(w, "Failed to fetch smart lists: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Convert to normalized format
	normalizedLists := make([]map[string]interface{}, 0, len(lists)+len(smartLists))
	for _, list := range lists {
		normalized := map[string]interface{}{
			"id":          list.IDs.Slug,
			"traktId":     list.IDs.Trakt,
			"name":        list.Name,
			"description": list.Description,
			"privacy":     list.Privacy,
			"itemCount":   list.ItemCount,
			"createdAt":   list.CreatedAt,
			"updatedAt":   list.UpdatedAt,
		}
		normalizedLists = append(normalizedLists, normalized)
	}
	for _, list := range smartLists {
		normalized := map[string]interface{}{
			"id":        trakt.EncodeSmartListID(list.MediaType, list.IDs.Slug),
			"traktId":   list.IDs.Trakt,
			"name":      list.Name,
			"privacy":   list.Privacy,
			"createdAt": list.CreatedAt,
			"updatedAt": list.UpdatedAt,
			"smart":     true,
			"source":    list.Source,
			"mediaType": list.MediaType,
		}
		normalizedLists = append(normalizedLists, normalized)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"lists": normalizedLists,
		"count": len(normalizedLists),
	})
}

// Helper for JSON error responses
func jsonError(w http.ResponseWriter, message string, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"error": message,
	})
}
