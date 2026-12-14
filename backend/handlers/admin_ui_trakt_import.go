package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/trakt"
)

// normalizeTraktHistoryItems converts Trakt history items to normalized format
func (h *AdminUIHandler) normalizeTraktHistoryItems(items []trakt.HistoryItem) []map[string]interface{} {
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

// TraktGetHistory retrieves the user's Trakt watch history
func (h *AdminUIHandler) TraktGetHistory(w http.ResponseWriter, r *http.Request) {
	accessToken, err := h.ensureValidTraktToken()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	// Check if all items requested
	if r.URL.Query().Get("all") == "true" {
		items, err := h.traktClient.GetAllWatchHistory(accessToken)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": err.Error(),
			})
			return
		}

		normalizedItems := h.normalizeTraktHistoryItems(items)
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

	items, totalCount, err := h.traktClient.GetWatchHistory(accessToken, page, limit, "")
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	normalizedItems := h.normalizeTraktHistoryItems(items)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items":      normalizedItems,
		"count":      len(normalizedItems),
		"totalCount": totalCount,
		"page":       page,
		"limit":      limit,
	})
}

// TraktImportWatchlist imports selected Trakt watchlist items to mediastorm watchlist
func (h *AdminUIHandler) TraktImportWatchlist(w http.ResponseWriter, r *http.Request) {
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
			Title       string            `json:"title"`
			MediaType   string            `json:"type"`
			Year        int               `json:"year"`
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
		// Fetch metadata (overview and artwork) from metadata service if available
		var metadata itemMetadata
		if h.metadataService != nil {
			metadata = h.fetchMetadataForItem(ctx, item.MediaType, item.Title, item.Year, item.ExternalIDs)
		}
		externalIDs := mergeImportedWatchlistIDs(item.ExternalIDs, metadata.ExternalIDs)
		itemID := ""
		for _, key := range []string{"tmdb", "imdb", "tvdb", "trakt"} {
			if value := strings.TrimSpace(externalIDs[key]); value != "" {
				itemID = value
				break
			}
		}
		if itemID == "" {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: no valid ID found", item.Title))
			continue
		}
		name := item.Title
		if metadata.Name != "" {
			name = metadata.Name
		}

		input := models.WatchlistUpsert{
			ID:              itemID,
			MediaType:       item.MediaType,
			Name:            name,
			Overview:        metadata.Overview,
			Year:            item.Year,
			PosterURL:       metadata.PosterURL,
			BackdropURL:     metadata.BackdropURL,
			ExternalIDs:     externalIDs,
			Status:          metadata.Status,
			LifecycleStatus: metadata.LifecycleStatus,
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

// TraktImportHistory imports Trakt watch history to local history
func (h *AdminUIHandler) TraktImportHistory(w http.ResponseWriter, r *http.Request) {
	if h.historyService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "History service not initialized",
		})
		return
	}

	var req struct {
		ProfileID string `json:"profileId"`
		Items     []struct {
			ID           int64             `json:"id"`
			Title        string            `json:"title"`
			MediaType    string            `json:"type"`
			Year         int               `json:"year"`
			WatchedAt    time.Time         `json:"watchedAt"`
			ExternalIDs  map[string]string `json:"externalIds"`
			SeriesTitle  string            `json:"seriesTitle,omitempty"`
			EpisodeTitle string            `json:"episodeTitle,omitempty"`
			Season       int               `json:"season,omitempty"`
			Episode      int               `json:"episode,omitempty"`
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
	var historyUpdates []models.WatchHistoryUpdate

	watched := true
	for _, item := range req.Items {
		var itemID string
		var seriesID string

		if item.MediaType == "movie" {
			// For movies, use TMDB > IMDB > TVDB
			if tmdbID, ok := item.ExternalIDs["tmdb"]; ok && tmdbID != "" {
				itemID = tmdbID
			} else if imdbID, ok := item.ExternalIDs["imdb"]; ok && imdbID != "" {
				itemID = imdbID
			} else if tvdbID, ok := item.ExternalIDs["tvdb"]; ok && tvdbID != "" {
				itemID = tvdbID
			}
		} else if item.MediaType == "episode" {
			// For episodes, construct composite ID like tmdb:tv:SHOWID:s01e02 (lowercase for consistency)
			if tmdbID, ok := item.ExternalIDs["tmdb"]; ok && tmdbID != "" {
				seriesID = fmt.Sprintf("tmdb:tv:%s", tmdbID)
				itemID = fmt.Sprintf("tmdb:tv:%s:s%02de%02d", tmdbID, item.Season, item.Episode)
			} else if tvdbID, ok := item.ExternalIDs["tvdb"]; ok && tvdbID != "" {
				seriesID = fmt.Sprintf("tvdb:series:%s", tvdbID)
				itemID = fmt.Sprintf("tvdb:series:%s:s%02de%02d", tvdbID, item.Season, item.Episode)
			} else if imdbID, ok := item.ExternalIDs["imdb"]; ok && imdbID != "" {
				seriesID = fmt.Sprintf("imdb:%s", imdbID)
				itemID = fmt.Sprintf("imdb:%s:s%02de%02d", imdbID, item.Season, item.Episode)
			}
		}

		if itemID == "" {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: no valid ID found", item.Title))
			continue
		}

		historyItem := models.WatchHistoryUpdate{
			MediaType:   item.MediaType,
			ItemID:      itemID,
			Watched:     &watched,
			WatchedAt:   item.WatchedAt,
			ExternalIDs: item.ExternalIDs,
		}

		// For movies, set the name
		if item.MediaType == "movie" {
			historyItem.Name = item.Title
			historyItem.Year = item.Year
		} else if item.MediaType == "episode" {
			// For episodes, set series and episode info
			historyItem.SeriesID = seriesID
			historyItem.SeriesName = item.SeriesTitle
			historyItem.Name = item.EpisodeTitle
			historyItem.SeasonNumber = item.Season
			historyItem.EpisodeNumber = item.Episode
			historyItem.Year = item.Year
		}

		historyUpdates = append(historyUpdates, historyItem)
	}

	// Use ImportWatchHistory (no scrobble) to avoid creating duplicate watch events
	// on Trakt when importing items that already came from Trakt.
	imported, err := h.historyService.ImportWatchHistory(req.ProfileID, historyUpdates)
	if err != nil {
		errorCount = len(historyUpdates)
		errors = append(errors, err.Error())
	} else {
		successCount = imported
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
