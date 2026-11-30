package handlers

import (
	"encoding/json"
	"net/http"
)

// AIStatusResponse tells clients whether AI features (the Search page's AI toggle)
// can be offered.
type AIStatusResponse struct {
	Available bool `json:"available"`
}

type aiConfiguredReporter interface {
	AIConfigured() bool
}

// GetAIStatus handles GET /api/recommendations/status. Kids profiles never get AI
// search, so they are reported unavailable whatever the provider.
func (h *MetadataHandler) GetAIStatus(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	service := h.serviceForUser(userID)
	available := false
	if _, kids := h.kidsProfile(userID); kids {
		// Leave available false.
	} else if reporter, ok := service.(aiConfiguredReporter); ok {
		available = reporter.AIConfigured()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(AIStatusResponse{Available: available})
}
