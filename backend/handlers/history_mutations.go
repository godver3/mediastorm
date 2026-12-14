package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/history"

	"github.com/gorilla/mux"
)

func (h *HistoryHandler) GetWatchHistoryRevision(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	revision, err := h.Service.GetWatchHistoryRevision(userID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, history.ErrUserIDRequired) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(watchHistoryRevisionResponse{Revision: revision})
}

// GetWatchHistoryItem returns a specific watch history item
func (h *HistoryHandler) GetWatchHistoryItem(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	vars := mux.Vars(r)
	mediaType := strings.TrimSpace(vars["mediaType"])
	itemID := strings.TrimSpace(vars["id"])

	if mediaType == "" || itemID == "" {
		http.Error(w, "mediaType and id are required", http.StatusBadRequest)
		return
	}

	item, err := h.Service.GetWatchHistoryItem(userID, mediaType, itemID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if item == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(item)
}

// ToggleWatched toggles the watched status for an item
func (h *HistoryHandler) ToggleWatched(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	vars := mux.Vars(r)
	mediaType := strings.TrimSpace(vars["mediaType"])
	itemID := strings.TrimSpace(vars["id"])

	if mediaType == "" || itemID == "" {
		http.Error(w, "mediaType and id are required", http.StatusBadRequest)
		return
	}

	var update models.WatchHistoryUpdate
	if r.Body != http.NoBody {
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&update); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	update.MediaType = mediaType
	update.ItemID = itemID

	item, err := h.Service.ToggleWatched(userID, update)
	if err != nil {
		http.Error(w, err.Error(), watchHistoryErrorStatus(err))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(item)
}

// watchHistoryErrorStatus maps known service validation errors to client error
// codes; everything else stays a 500.
func watchHistoryErrorStatus(err error) int {
	switch {
	case errors.Is(err, history.ErrUserIDRequired),
		errors.Is(err, history.ErrEpisodeNotAddressable):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// UpdateWatchHistory updates or creates a watch history item
func (h *HistoryHandler) UpdateWatchHistory(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	var update models.WatchHistoryUpdate
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&update); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Allow URL params to override body
	vars := mux.Vars(r)
	if mediaType := vars["mediaType"]; mediaType != "" {
		update.MediaType = mediaType
	}
	if itemID := vars["id"]; itemID != "" {
		update.ItemID = itemID
	}

	if update.ItemID == "" {
		update.ItemID = episodeItemIDFromParts(update.MediaType, update.SeriesID, update.ExternalIDs, update.SeasonNumber, update.EpisodeNumber)
	}
	if update.MediaType == "" || update.ItemID == "" {
		http.Error(w, "mediaType and itemID (or seriesId + seasonNumber + episodeNumber for episodes) are required", http.StatusBadRequest)
		return
	}

	item, err := h.Service.UpdateWatchHistory(userID, update)
	if err != nil {
		http.Error(w, err.Error(), watchHistoryErrorStatus(err))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(item)
}

// BulkUpdateWatchHistory updates or creates multiple watch history items
func (h *HistoryHandler) BulkUpdateWatchHistory(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	var updates []models.WatchHistoryUpdate
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&updates); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if len(updates) == 0 {
		http.Error(w, "at least one update is required", http.StatusBadRequest)
		return
	}
	// Episodes may be addressed by series + season + episode, as on the single-item route.
	for i := range updates {
		if updates[i].ItemID == "" {
			updates[i].ItemID = episodeItemIDFromParts(updates[i].MediaType, updates[i].SeriesID, updates[i].ExternalIDs,
				updates[i].SeasonNumber, updates[i].EpisodeNumber)
		}
	}

	var items []models.WatchHistoryItem
	var err error
	if scope := r.URL.Query().Get("scope"); scope != "" {
		if scope != "show" && scope != "season" {
			http.Error(w, "invalid bulk watch scope", http.StatusBadRequest)
			return
		}
		service, ok := h.Service.(interface {
			BulkUpdateScopedWatchHistory(string, []models.WatchHistoryUpdate, string) ([]models.WatchHistoryItem, error)
		})
		if !ok {
			http.Error(w, "scoped bulk watch is not supported", http.StatusBadRequest)
			return
		}
		items, err = service.BulkUpdateScopedWatchHistory(userID, updates, scope)
	} else {
		items, err = h.Service.BulkUpdateWatchHistory(userID, updates)
	}
	if errors.Is(err, history.ErrInvalidBulkScope) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

// DeleteWatchHistoryItem removes a watch-history item entirely.
func (h *HistoryHandler) DeleteWatchHistoryItem(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	vars := mux.Vars(r)
	mediaType := strings.TrimSpace(vars["mediaType"])
	itemID := strings.TrimSpace(vars["id"])

	if mediaType == "" || itemID == "" {
		http.Error(w, "mediaType and id are required", http.StatusBadRequest)
		return
	}

	if err := h.Service.DeleteWatchHistoryItem(userID, mediaType, itemID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// UpdatePlaybackProgress updates the playback progress for a media item
func (h *HistoryHandler) UpdatePlaybackProgress(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	var update models.PlaybackProgressUpdate
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&update); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Device settings are resolved server-side from the authenticated request's
	// client identity; never accept a client ID from the playback payload.
	update.ClientID = requestClientID(r)

	// Allow URL params to override body
	vars := mux.Vars(r)
	if mediaType := vars["mediaType"]; mediaType != "" {
		update.MediaType = mediaType
	}
	if itemID := vars["id"]; itemID != "" {
		update.ItemID = itemID
	}

	if update.ItemID == "" {
		update.ItemID = episodeItemIDFromParts(update.MediaType, update.SeriesID, update.ExternalIDs, update.SeasonNumber, update.EpisodeNumber)
	}
	if update.MediaType == "" || update.ItemID == "" {
		http.Error(w, "mediaType and itemID (or seriesId + seasonNumber + episodeNumber for episodes) are required", http.StatusBadRequest)
		return
	}

	var progress models.PlaybackProgress
	var err error
	if contextualService, ok := h.Service.(contextualPlaybackProgressService); ok {
		progress, err = contextualService.UpdatePlaybackProgressContext(r.Context(), userID, update)
	} else {
		progress, err = h.Service.UpdatePlaybackProgress(userID, update)
	}
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, err.Error(), watchHistoryErrorStatus(err))
		return
	}
	GetStreamTracker().AssociateClientWithPlayback(userID, update, requestClientID(r))
	// Clients that stream straight from the provider via /video/direct-url are
	// only visible through these heartbeats.
	GetStreamTracker().ObserveDirectLinkHeartbeat(userID, h.profileAccountID(r, userID), requestClientID(r), getClientIP(r), update)
	allowedToContinue := !GetStreamTracker().ShouldStopPlayback(userID, update)
	progress.AllowedToContinue = &allowedToContinue
	// Bind the release's required bitrate to the exact active source. Provider
	// read windows use this to prepare a qualified replacement before the native
	// buffer is exhausted; client-write pacing is intentionally not used.
	GetStreamTracker().ObservePlaybackBandwidth(userID, update)
	for _, tracker := range h.ActivePlaybackTrackers {
		if tracker != nil && tracker.ObservePlaybackActivity(userID, update, progress.PercentWatched) > 0 {
			break
		}
	}
	if reason, migrate := GetStreamTracker().ShouldMigratePlayback(userID, update); migrate {
		progress.MigrationRequested = true
		progress.MigrationReason = reason
	} else if reason, prepare := GetStreamTracker().ShouldPreparePlaybackMigration(userID, update); prepare {
		progress.MigrationPreparationRequested = true
		progress.MigrationPreparationReason = reason
	}
	progress.Resume = history.ProgressResume(progress)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(progress)
}

// episodeItemIDFromParts builds the canonical episode item ID server-side when
// a write identifies an episode by seriesId + seasonNumber + episodeNumber
// instead of an explicit itemId. Returns "" for non-episodes or when the parts
// are insufficient, leaving the existing required-field validation in charge.
func episodeItemIDFromParts(mediaType, seriesID string, externalIDs map[string]string, seasonNumber, episodeNumber int) string {
	if mediaidentity.NormalizeMediaType(mediaType) != "episode" {
		return ""
	}
	if strings.TrimSpace(seriesID) == "" {
		return ""
	}
	return history.EpisodeItemID(seriesID, externalIDs, seasonNumber, episodeNumber)
}

// GetPlaybackProgress retrieves the playback progress for a specific media item
func (h *HistoryHandler) GetPlaybackProgress(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	vars := mux.Vars(r)
	mediaType := strings.TrimSpace(vars["mediaType"])
	itemID := strings.TrimSpace(vars["id"])

	if mediaType == "" || itemID == "" {
		http.Error(w, "mediaType and id are required", http.StatusBadRequest)
		return
	}

	progress, err := h.Service.GetPlaybackProgress(userID, mediaType, itemID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if progress == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	withResume := *progress
	withResume.Resume = history.ProgressResume(withResume)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(withResume)
}

// ListPlaybackProgress returns all playback progress items for a user
func (h *HistoryHandler) ListPlaybackProgress(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	items, err := h.Service.ListPlaybackProgress(userID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Optional title scoping (?titleId=&type=series|movie&tmdbId=&tvdbId=&imdbId=)
	// lets a client fetch one series' episode progress instead of every row.
	// Older servers ignore these params and return the full list.
	query := r.URL.Query()
	titleID := strings.TrimSpace(query.Get("titleId"))
	ext := titleExternalIDs{
		imdb: strings.ToLower(strings.TrimSpace(query.Get("imdbId"))),
		tvdb: nonZeroInt64String(trimAndParseInt64(query.Get("tvdbId"))),
		tmdb: nonZeroInt64String(trimAndParseInt64(query.Get("tmdbId"))),
	}
	if titleID != "" || ext.imdb != "" || ext.tvdb != "" || ext.tmdb != "" {
		items = filterProgressForTitle(items, titleID, strings.ToLower(strings.TrimSpace(query.Get("type"))), ext)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(history.WithProgressResume(items))
}

// deleteByBodyRequest identifies an item for the body-based delete endpoints.
// IDs containing slashes or query strings (legacy stream-URL/file-path keys)
// cannot round-trip through path parameters — the router normalises encoded
// slashes — so deletion must be possible via a JSON body instead.
type deleteByBodyRequest struct {
	MediaType string `json:"mediaType"`
	ItemID    string `json:"itemId"`
}

func (h *HistoryHandler) decodeDeleteByBody(w http.ResponseWriter, r *http.Request) (deleteByBodyRequest, bool) {
	var req deleteByBodyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return req, false
	}
	req.MediaType = strings.TrimSpace(req.MediaType)
	req.ItemID = strings.TrimSpace(req.ItemID)
	if req.MediaType == "" || req.ItemID == "" {
		http.Error(w, "mediaType and itemId are required", http.StatusBadRequest)
		return req, false
	}
	return req, true
}

// DeleteWatchHistoryItemByBody removes a watch-history item identified by a JSON body.
func (h *HistoryHandler) DeleteWatchHistoryItemByBody(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	req, ok := h.decodeDeleteByBody(w, r)
	if !ok {
		return
	}
	if err := h.Service.DeleteWatchHistoryItem(userID, req.MediaType, req.ItemID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DeletePlaybackProgressByBody removes a playback-progress row identified by a JSON body.
func (h *HistoryHandler) DeletePlaybackProgressByBody(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	req, ok := h.decodeDeleteByBody(w, r)
	if !ok {
		return
	}
	if err := h.Service.DeletePlaybackProgress(userID, req.MediaType, req.ItemID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
