package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"novastream/internal/auth"
	"novastream/models"

	"github.com/gorilla/mux"
)

// DeletePlaybackProgress removes playback progress for a specific media item
func (h *HistoryHandler) DeletePlaybackProgress(w http.ResponseWriter, r *http.Request) {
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

	err := h.Service.DeletePlaybackProgress(userID, mediaType, itemID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *HistoryHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

type seriesOrderingResponse struct {
	SeasonType string `json:"seasonType"`
}

type seriesOrderingRequest struct {
	SeasonType string `json:"seasonType"`
}

// GetSeriesOrdering returns the user's selected episode ordering for a series.
// An empty seasonType means the default/official ordering is in effect.
func (h *HistoryHandler) GetSeriesOrdering(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	tvdbID := parseTVDBIDVar(r)
	if tvdbID <= 0 {
		http.Error(w, "valid tvdbId is required", http.StatusBadRequest)
		return
	}
	seasonType, err := h.Service.GetSeriesOrdering(userID, tvdbID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(seriesOrderingResponse{SeasonType: seasonType})
}

// SetSeriesOrdering stores the user's chosen episode ordering for a series.
func (h *HistoryHandler) SetSeriesOrdering(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	tvdbID := parseTVDBIDVar(r)
	if tvdbID <= 0 {
		http.Error(w, "valid tvdbId is required", http.StatusBadRequest)
		return
	}
	var req seriesOrderingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := h.Service.SetSeriesOrdering(userID, tvdbID, req.SeasonType); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	normalized := strings.ToLower(strings.TrimSpace(req.SeasonType))
	if normalized == "official" || normalized == "default" {
		normalized = ""
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(seriesOrderingResponse{SeasonType: normalized})
}

func parseTVDBIDVar(r *http.Request) int64 {
	raw := strings.TrimSpace(mux.Vars(r)["tvdbID"])
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// profileAccountID returns the account owning the profile, falling back to the
// authenticated account when the user service cannot resolve profiles.
func (h *HistoryHandler) profileAccountID(r *http.Request, userID string) string {
	if resolver, ok := h.Users.(interface {
		Get(id string) (models.User, bool)
	}); ok {
		if user, found := resolver.Get(userID); found && user.AccountID != "" {
			return user.AccountID
		}
	}
	return auth.GetAccountID(r)
}

func (h *HistoryHandler) requireUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	return requireRouteUser(w, r, h.Users)
}
