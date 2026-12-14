package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"novastream/config"

	"novastream/models"
	"novastream/services/plex"
)

// PlexGetStatus returns the current Plex connection status
func (h *AdminUIHandler) PlexGetStatus(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
		return
	}

	response := map[string]interface{}{
		"connected": settings.Plex.AuthToken != "",
		"username":  settings.Plex.Username,
	}

	// If we have a token, verify it's still valid
	if settings.Plex.AuthToken != "" && h.plexClient != nil {
		userInfo, err := h.plexClient.GetUserInfo(settings.Plex.AuthToken)
		if err != nil {
			// Token is invalid, clear it (unless it was replaced meanwhile)
			invalid := settings.Plex.AuthToken
			settings.Plex.AuthToken = ""
			settings.Plex.Username = ""
			_ = h.configManager.Update(func(cur *config.Settings) error {
				if cur.Plex.AuthToken != invalid {
					return config.ErrNoChange
				}
				cur.Plex.AuthToken = ""
				cur.Plex.Username = ""
				return nil
			})
			response["connected"] = false
			response["username"] = ""
		} else if userInfo != nil {
			response["username"] = userInfo.Username
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// PlexDisconnect removes the saved Plex auth token
func (h *AdminUIHandler) PlexDisconnect(w http.ResponseWriter, r *http.Request) {
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Plex.AuthToken = ""
		settings.Plex.Username = ""

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// PlexGetWatchlist retrieves the user's Plex watchlist
func (h *AdminUIHandler) PlexGetWatchlist(w http.ResponseWriter, r *http.Request) {
	if h.plexClient == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Plex client not initialized",
		})
		return
	}

	// Try header first, fall back to stored token
	authToken := r.Header.Get("X-Plex-Token")
	if authToken == "" {
		settings, err := h.configManager.Load()
		if err == nil && settings.Plex.AuthToken != "" {
			authToken = settings.Plex.AuthToken
		}
	}
	if authToken == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Not connected to Plex",
		})
		return
	}

	items, err := h.plexClient.GetWatchlist(authToken)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	// Convert to a normalized format with external IDs
	normalizedItems := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		// Try to get external IDs from item details
		externalIDs, _ := h.plexClient.GetItemDetails(authToken, item.RatingKey)
		if externalIDs == nil {
			externalIDs = plex.ParseGUID(item.GUID)
		}

		normalizedItems = append(normalizedItems, map[string]interface{}{
			"ratingKey":   item.RatingKey,
			"title":       item.Title,
			"type":        plex.NormalizeMediaType(item.Type),
			"year":        item.Year,
			"posterUrl":   plex.GetPosterURL(item.Thumb, authToken),
			"backdropUrl": plex.GetPosterURL(item.Art, authToken),
			"externalIds": externalIDs,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items": normalizedItems,
		"count": len(normalizedItems),
	})
}

// PlexImportWatchlist imports selected items to mediastorm watchlist
func (h *AdminUIHandler) PlexImportWatchlist(w http.ResponseWriter, r *http.Request) {
	if h.watchlistService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Watchlist service not initialized",
		})
		return
	}

	var req struct {
		ProfileID string `json:"profileId"`
		Items     []struct {
			RatingKey   string            `json:"ratingKey"`
			Title       string            `json:"title"`
			MediaType   string            `json:"type"`
			Year        int               `json:"year"`
			PosterURL   string            `json:"posterUrl"`
			BackdropURL string            `json:"backdropUrl"`
			ExternalIDs map[string]string `json:"externalIds"`
		} `json:"items"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if req.ProfileID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Profile ID required",
		})
		return
	}

	if len(req.Items) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "No items to import",
		})
		return
	}

	successCount := 0
	errorCount := 0
	var errors []string

	ctx := r.Context()

	for _, item := range req.Items {
		metadata := itemMetadata{}
		if h.metadataService != nil {
			metadata = h.fetchMetadataForItem(ctx, item.MediaType, item.Title, item.Year, item.ExternalIDs)
		}
		externalIDs := mergeImportedWatchlistIDs(item.ExternalIDs, metadata.ExternalIDs)
		if externalIDs == nil {
			externalIDs = make(map[string]string)
		}
		externalIDs["plex"] = item.RatingKey
		name := item.Title
		if metadata.Name != "" {
			name = metadata.Name
		}

		input := models.WatchlistUpsert{
			ID:              item.RatingKey,
			MediaType:       item.MediaType,
			Name:            name,
			Overview:        metadata.Overview,
			Year:            item.Year,
			PosterURL:       item.PosterURL,
			BackdropURL:     item.BackdropURL,
			ExternalIDs:     externalIDs,
			Status:          metadata.Status,
			LifecycleStatus: metadata.LifecycleStatus,
		}
		if input.PosterURL == "" {
			input.PosterURL = metadata.PosterURL
		}
		if input.BackdropURL == "" {
			input.BackdropURL = metadata.BackdropURL
		}

		_, err := h.watchlistService.AddOrUpdate(req.ProfileID, input)
		if err != nil {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: %v", item.Title, err))
		} else {
			successCount++
		}
	}

	w.Header().Set("Content-Type", "application/json")
	response := map[string]interface{}{
		"success":    errorCount == 0,
		"imported":   successCount,
		"failed":     errorCount,
		"totalItems": len(req.Items),
	}
	if len(errors) > 0 {
		response["errors"] = errors
	}
	json.NewEncoder(w).Encode(response)
}

// itemMetadata holds metadata fetched for watchlist import
type itemMetadata struct {
	Name            string
	Overview        string
	PosterURL       string
	BackdropURL     string
	Status          string
	LifecycleStatus string
	ExternalIDs     map[string]string
}

// fetchMetadataForItem fetches overview and artwork for a watchlist item from metadata service
func (h *AdminUIHandler) fetchMetadataForItem(ctx context.Context, mediaType, name string, year int, externalIDs map[string]string) itemMetadata {
	if h.metadataService == nil {
		return itemMetadata{}
	}

	// Parse external IDs
	var tmdbID, tvdbID int64
	var imdbID string
	if id, ok := externalIDs["tmdb"]; ok && id != "" {
		if parsed, err := strconv.ParseInt(id, 10, 64); err == nil {
			tmdbID = parsed
		}
	}
	if id, ok := externalIDs["tvdb"]; ok && id != "" {
		if parsed, err := strconv.ParseInt(id, 10, 64); err == nil {
			tvdbID = parsed
		}
	}
	if id, ok := externalIDs["imdb"]; ok && id != "" {
		imdbID = id
	}

	var result itemMetadata

	switch strings.ToLower(mediaType) {
	case "movie":
		query := models.MovieDetailsQuery{
			Name:   name,
			Year:   year,
			IMDBID: imdbID,
			TMDBID: tmdbID,
			TVDBID: tvdbID,
		}
		if title, err := h.metadataService.MovieDetails(ctx, query); err == nil && title != nil {
			result.Name = title.Name
			result.Overview = title.Overview
			result.Status = title.Status
			result.LifecycleStatus = title.LifecycleStatus
			result.ExternalIDs = importedTitleExternalIDs(title)
			if title.Poster != nil {
				result.PosterURL = title.Poster.URL
			}
			if title.Backdrop != nil {
				result.BackdropURL = title.Backdrop.URL
			}
		}
	case "series", "show", "tv":
		query := models.SeriesDetailsQuery{
			Name:   name,
			Year:   year,
			TMDBID: tmdbID,
			TVDBID: tvdbID,
		}
		if title, err := h.metadataService.SeriesInfo(ctx, query); err == nil && title != nil {
			result.Name = title.Name
			result.Overview = title.Overview
			result.Status = title.Status
			result.LifecycleStatus = title.LifecycleStatus
			result.ExternalIDs = importedTitleExternalIDs(title)
			if title.Poster != nil {
				result.PosterURL = title.Poster.URL
			}
			if title.Backdrop != nil {
				result.BackdropURL = title.Backdrop.URL
			}
		}
	}

	return result
}

func importedTitleExternalIDs(title *models.Title) map[string]string {
	if title == nil {
		return nil
	}
	ids := make(map[string]string, 3)
	if title.TMDBID > 0 {
		ids["tmdb"] = strconv.FormatInt(title.TMDBID, 10)
	}
	if title.TVDBID > 0 {
		ids["tvdb"] = strconv.FormatInt(title.TVDBID, 10)
	}
	if strings.TrimSpace(title.IMDBID) != "" {
		ids["imdb"] = strings.TrimSpace(title.IMDBID)
	}
	return ids
}

func mergeImportedWatchlistIDs(base, resolved map[string]string) map[string]string {
	ids := make(map[string]string, len(base)+len(resolved))
	for key, value := range base {
		if value = strings.TrimSpace(value); value != "" {
			ids[strings.ToLower(strings.TrimSpace(key))] = value
		}
	}
	for key, value := range resolved {
		if value = strings.TrimSpace(value); value != "" {
			ids[strings.ToLower(strings.TrimSpace(key))] = value
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}
