package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"novastream/services/clients"

	"github.com/gorilla/mux"
)

// ReassignRequest is the request body for moving a person×device association.
type ReassignRequest struct {
	UserID     string `json:"userId"`
	FromUserID string `json:"fromUserId,omitempty"`
}

// Reassign handles POST /api/clients/{clientID}/reassign
// Moves a device association (and its person×device settings) from one person to another.
func (h *ClientsHandler) Reassign(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}

	var req ReassignRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if strings.TrimSpace(req.UserID) == "" {
		writeJSONError(w, "userId is required", http.StatusBadRequest)
		return
	}
	existing, ok := h.getAuthorizedClient(w, r, clientID)
	if !ok {
		return
	}
	if !h.canAccessProfile(r, req.UserID) {
		writeJSONError(w, "user not found", http.StatusNotFound)
		return
	}
	fromUserID := strings.TrimSpace(req.FromUserID)
	if fromUserID == "" {
		fromUserID = existing.UserID
	}
	if fromUserID != "" && !h.canAccessProfile(r, fromUserID) {
		writeJSONError(w, "user not found", http.StatusNotFound)
		return
	}

	client, err := h.clients.ReassignUser(clientID, fromUserID, req.UserID)
	if err != nil {
		if errors.Is(err, clients.ErrClientNotFound) {
			writeJSONError(w, "client not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, clients.ErrProfileNotLinked) {
			writeJSONError(w, "device is not associated with that person", http.StatusNotFound)
			return
		}
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if fromUserID != "" {
		if err := h.settings.Move(clientID, fromUserID, req.UserID); err != nil {
			log.Printf("[clients] reassign settings move failed clientId=%q from=%q to=%q err=%v",
				clientID, fromUserID, req.UserID, err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(client)
}

// Options handles OPTIONS requests for CORS
func (h *ClientsHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// writeJSONError writes a JSON error response
func writeJSONError(w http.ResponseWriter, message string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}
