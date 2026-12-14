package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/history"
	"novastream/services/playback"

	"github.com/gorilla/mux"
)

type historyService interface {
	RecordEpisode(userID string, payload models.EpisodeWatchPayload) (models.SeriesWatchState, error)
	ListContinueWatching(userID string) ([]models.SeriesWatchState, error)
	GetContinueWatchingRevision(userID string) (string, error)
	ListSeriesStates(userID string) ([]models.SeriesWatchState, error)
	GetSeriesWatchState(userID, seriesID string) (*models.SeriesWatchState, error)
	HideFromContinueWatching(userID, seriesID string) error

	// Series ordering (alternate TVDB episode orderings)
	GetSeriesOrdering(userID string, seriesTVDBID int64) (string, error)
	SetSeriesOrdering(userID string, seriesTVDBID int64, seasonType string) error

	// Watch History methods
	GetWatchHistoryRevision(userID string) (string, error)
	ListWatchHistory(userID string) ([]models.WatchHistoryItem, error)
	GetWatchHistoryItem(userID, mediaType, itemID string) (*models.WatchHistoryItem, error)
	ToggleWatched(userID string, update models.WatchHistoryUpdate) (models.WatchHistoryItem, error)
	UpdateWatchHistory(userID string, update models.WatchHistoryUpdate) (models.WatchHistoryItem, error)
	BulkUpdateWatchHistory(userID string, updates []models.WatchHistoryUpdate) ([]models.WatchHistoryItem, error)
	DeleteWatchHistoryItem(userID, mediaType, itemID string) error
	IsWatched(userID, mediaType, itemID string) (bool, error)

	// Playback Progress methods
	UpdatePlaybackProgress(userID string, update models.PlaybackProgressUpdate) (models.PlaybackProgress, error)
	GetPlaybackProgress(userID, mediaType, itemID string) (*models.PlaybackProgress, error)
	ListPlaybackProgress(userID string) ([]models.PlaybackProgress, error)
	DeletePlaybackProgress(userID, mediaType, itemID string) error
	ListAllPlaybackProgress() map[string][]models.PlaybackProgress // For admin dashboard
}

var _ historyService = (*history.Service)(nil)

type continueWatchingPrequeueStore interface {
	GetByTitleUser(titleID, userID string) (*playback.PrequeueEntry, bool)
}

type activePlaybackTracker interface {
	ObservePlaybackActivity(userID string, update models.PlaybackProgressUpdate, percentWatched float64) int
}

type contextualPlaybackProgressService interface {
	UpdatePlaybackProgressContext(ctx context.Context, userID string, update models.PlaybackProgressUpdate) (models.PlaybackProgress, error)
}

type HistoryHandler struct {
	Service                historyService
	Users                  userService
	DemoMode               bool
	PrequeueStore          continueWatchingPrequeueStore
	ActivePlaybackTrackers []activePlaybackTracker
}

type hideContinueWatchingRequest struct {
	SeriesID string `json:"seriesId"`
}

type continueWatchingRevisionResponse struct {
	Revision string `json:"revision"`
}

type watchHistoryRevisionResponse struct {
	Revision string `json:"revision"`
}

func NewHistoryHandler(service historyService, users userService, demoMode bool) *HistoryHandler {
	return &HistoryHandler{Service: service, Users: users, DemoMode: demoMode}
}

func (h *HistoryHandler) SetPrequeueStore(store continueWatchingPrequeueStore) {
	h.PrequeueStore = store
}

func (h *HistoryHandler) SetActivePlaybackTrackers(trackers ...activePlaybackTracker) {
	h.ActivePlaybackTrackers = trackers
}

func (h *HistoryHandler) ListContinueWatching(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	items, err := h.Service.ListContinueWatching(userID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, history.ErrUserIDRequired) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	items = h.withProgressMerged(userID, items)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(h.withPrequeueStatus(userID, items))
}

// withProgressMerged folds the user's playback progress into continue-watching
// items so each carries server-computed percentWatched/resumePercent, a
// `resume` state, and canonical episode item IDs. On a progress lookup failure
// the items are returned unchanged.
func (h *HistoryHandler) withProgressMerged(userID string, items []models.SeriesWatchState) []models.SeriesWatchState {
	if len(items) == 0 {
		return items
	}
	progress, err := h.Service.ListPlaybackProgress(userID)
	if err != nil {
		return items
	}
	return history.MergeProgressIntoContinueWatching(items, progress)
}

func (h *HistoryHandler) withPrequeueStatus(userID string, items []models.SeriesWatchState) []models.SeriesWatchState {
	if h.PrequeueStore == nil || len(items) == 0 {
		return items
	}

	for i := range items {
		entry, ok := h.PrequeueStore.GetByTitleUser(items[i].SeriesID, userID)
		if !ok || entry == nil || !prequeueMatchesContinueWatchingItem(entry, items[i]) {
			continue
		}
		items[i].PrequeueID = entry.ID
		items[i].PrequeueStatus = string(entry.Status)
	}

	return items
}

func prequeueMatchesContinueWatchingItem(entry *playback.PrequeueEntry, item models.SeriesWatchState) bool {
	if entry == nil {
		return false
	}
	if item.NextEpisode == nil {
		return entry.TargetEpisode == nil
	}
	if entry.TargetEpisode == nil {
		return false
	}
	return entry.TargetEpisode.SeasonNumber == item.NextEpisode.SeasonNumber &&
		entry.TargetEpisode.EpisodeNumber == item.NextEpisode.EpisodeNumber
}

func (h *HistoryHandler) GetContinueWatchingRevision(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	revision, err := h.Service.GetContinueWatchingRevision(userID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, history.ErrUserIDRequired) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(continueWatchingRevisionResponse{Revision: revision})
}

func (h *HistoryHandler) GetSeriesWatchState(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	vars := mux.Vars(r)
	seriesID := strings.TrimSpace(vars["seriesID"])
	if seriesID == "" {
		http.Error(w, "series id is required", http.StatusBadRequest)
		return
	}

	state, err := h.Service.GetSeriesWatchState(userID, seriesID)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, history.ErrUserIDRequired):
			status = http.StatusBadRequest
		case errors.Is(err, history.ErrSeriesIDRequired):
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	if state == nil {
		http.Error(w, "series watch state not found", http.StatusNotFound)
		return
	}
	// Only series with an up-next episode get resume data; a series state with
	// no next episode would otherwise be merged with movie semantics.
	if state.NextEpisode != nil {
		if merged := h.withProgressMerged(userID, []models.SeriesWatchState{*state}); len(merged) == 1 {
			state = &merged[0]
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(state)
}

// HideFromContinueWatching hides a series/movie from the continue watching list
func (h *HistoryHandler) HideFromContinueWatching(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	vars := mux.Vars(r)
	seriesID := strings.TrimSpace(vars["seriesID"])
	if seriesID == "" {
		http.Error(w, "series id is required", http.StatusBadRequest)
		return
	}

	err := h.Service.HideFromContinueWatching(userID, seriesID)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, history.ErrUserIDRequired):
			status = http.StatusBadRequest
		case errors.Is(err, history.ErrSeriesIDRequired):
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// HideFromContinueWatchingByBody hides a series/movie from the continue watching list using a JSON body.
// This avoids path-segment routing issues for local-media IDs that contain slashes.
func (h *HistoryHandler) HideFromContinueWatchingByBody(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	var req hideContinueWatchingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	seriesID := strings.TrimSpace(req.SeriesID)
	if seriesID == "" {
		http.Error(w, "series id is required", http.StatusBadRequest)
		return
	}

	err := h.Service.HideFromContinueWatching(userID, seriesID)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, history.ErrUserIDRequired):
			status = http.StatusBadRequest
		case errors.Is(err, history.ErrSeriesIDRequired):
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// continueWatchingHiddenService lists and reverses Continue Watching hides.
// It is optional so lightweight history fakes need not implement it.
type continueWatchingHiddenService interface {
	ListHiddenFromContinueWatching(ctx context.Context, userID string) ([]models.HiddenItem, error)
	UnhideFromContinueWatching(userID, seriesID string) error
}

var _ continueWatchingHiddenService = (*history.Service)(nil)

// ListHiddenFromContinueWatching returns the titles this profile hid from Continue Watching.
func (h *HistoryHandler) ListHiddenFromContinueWatching(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	svc, ok := h.Service.(continueWatchingHiddenService)
	if !ok {
		http.Error(w, "not supported", http.StatusNotImplemented)
		return
	}
	items, err := svc.ListHiddenFromContinueWatching(r.Context(), userID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, history.ErrUserIDRequired) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}
	if items == nil {
		items = []models.HiddenItem{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

// UnhideFromContinueWatching clears a title's Continue Watching hide (JSON body
// {"seriesId": ...}, which also takes movie IDs). Unhiding a title that is not
// hidden succeeds.
func (h *HistoryHandler) UnhideFromContinueWatching(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	svc, ok := h.Service.(continueWatchingHiddenService)
	if !ok {
		http.Error(w, "not supported", http.StatusNotImplemented)
		return
	}
	var req hideContinueWatchingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	seriesID := strings.TrimSpace(req.SeriesID)
	if seriesID == "" {
		http.Error(w, "series id is required", http.StatusBadRequest)
		return
	}
	if err := svc.UnhideFromContinueWatching(userID, seriesID); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, history.ErrUserIDRequired) || errors.Is(err, history.ErrSeriesIDRequired) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *HistoryHandler) RecordEpisode(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	var payload models.EpisodeWatchPayload
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	state, err := h.Service.RecordEpisode(userID, payload)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, history.ErrUserIDRequired):
			status = http.StatusBadRequest
		case errors.Is(err, history.ErrSeriesIDRequired):
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(state)
}

// ListWatchHistory returns all watched items for a user
func (h *HistoryHandler) ListWatchHistory(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}

	items, err := h.Service.ListWatchHistory(userID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("fields")), "status") {
		if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "keys") {
			type watchStatusKeysProjection struct {
				Watched []string `json:"watched"`
			}
			watched := make([]string, 0, len(items))
			seen := make(map[string]struct{}, len(items))
			for _, item := range items {
				if !item.Watched {
					continue
				}
				identity := mediaidentity.Resolve(mediaidentity.Input{
					MediaType:     item.MediaType,
					ID:            item.ItemID,
					SeriesID:      item.SeriesID,
					SeasonNumber:  item.SeasonNumber,
					EpisodeNumber: item.EpisodeNumber,
					ExternalIDs:   item.ExternalIDs,
				})
				for _, key := range identity.CandidateKeys {
					if key == "" {
						continue
					}
					if _, exists := seen[key]; exists {
						continue
					}
					seen[key] = struct{}{}
					watched = append(watched, key)
				}
			}
			json.NewEncoder(w).Encode(watchStatusKeysProjection{Watched: watched})
			return
		}

		type watchStatusProjection struct {
			MediaType string `json:"mediaType"`
			ItemID    string `json:"itemId"`
			Watched   bool   `json:"watched"`
		}
		projected := make([]watchStatusProjection, 0, len(items))
		for _, item := range items {
			projected = append(projected, watchStatusProjection{
				MediaType: item.MediaType,
				ItemID:    item.ItemID,
				Watched:   item.Watched,
			})
		}
		json.NewEncoder(w).Encode(projected)
		return
	}
	json.NewEncoder(w).Encode(items)
}
