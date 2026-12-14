package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/internal/auth"
	"novastream/models"

	"github.com/gorilla/mux"
)

// GetSettings handles GET /api/clients/{clientID}/settings?userId=
func (h *ClientsHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}

	client, ok := h.getAuthorizedClient(w, r, clientID)
	if !ok {
		return
	}
	userID, err := h.resolveSettingsUserID(r, client)
	if err != nil {
		if errors.Is(err, errSettingsProfileForbidden) {
			writeJSONError(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}

	settings, err := h.settings.Get(clientID, userID)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Return empty settings if none configured
	if settings == nil {
		settings = &models.ClientFilterSettings{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(settings)
}

// UpdateSettings handles PUT /api/clients/{clientID}/settings?userId=
func (h *ClientsHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}

	client, ok := h.getAuthorizedClient(w, r, clientID)
	if !ok {
		return
	}
	userID, err := h.resolveSettingsUserID(r, client)
	if err != nil {
		if errors.Is(err, errSettingsProfileForbidden) {
			writeJSONError(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}

	var settings models.ClientFilterSettings
	if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := validateClientFilterTerms("filtering", &settings); err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if settings.AdaptivePlayback != nil && (settings.AdaptivePlayback.MeasuredMbps != nil || settings.AdaptivePlayback.MeasuredAt != nil) {
		log.Printf("[adaptive] stripping persisted throughput from client settings clientId=%q userId=%q", clientID, userID)
		settings.AdaptivePlayback.MeasuredMbps = nil
		settings.AdaptivePlayback.MeasuredAt = nil
	}
	previous, previousErr := h.settings.Get(clientID, userID)
	if previousErr != nil {
		// Without the stored settings the device's preset choices would be
		// lost.
		writeJSONError(w, previousErr.Error(), http.StatusInternalServerError)
		return
	}
	keepClientQualityPresets(&settings, previous)

	if err := h.settings.Update(clientID, userID, settings); err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if settings.AdaptivePlayback != nil || (previous != nil && previous.AdaptivePlayback != nil) {
		var previousAdaptive *models.AdaptivePlaybackSettings
		if previous != nil {
			previousAdaptive = previous.AdaptivePlayback
		}
		log.Printf("[adaptive] client measurement update clientId=%q userId=%q previousMbps=%v previousMeasuredAt=%v nextMbps=%v nextMeasuredAt=%v previousReadError=%v",
			clientID,
			userID,
			adaptiveFloatLogValue(previousAdaptive, func(a *models.AdaptivePlaybackSettings) *float64 { return a.MeasuredMbps }),
			adaptiveInt64LogValue(previousAdaptive, func(a *models.AdaptivePlaybackSettings) *int64 { return a.MeasuredAt }),
			adaptiveFloatLogValue(settings.AdaptivePlayback, func(a *models.AdaptivePlaybackSettings) *float64 { return a.MeasuredMbps }),
			adaptiveInt64LogValue(settings.AdaptivePlayback, func(a *models.AdaptivePlaybackSettings) *int64 { return a.MeasuredAt }),
			previousErr)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(settings)
}

func adaptiveFloatLogValue(settings *models.AdaptivePlaybackSettings, field func(*models.AdaptivePlaybackSettings) *float64) any {
	if settings == nil || field(settings) == nil {
		return nil
	}
	return *field(settings)
}

func adaptiveInt64LogValue(settings *models.AdaptivePlaybackSettings, field func(*models.AdaptivePlaybackSettings) *int64) any {
	if settings == nil || field(settings) == nil {
		return nil
	}
	return *field(settings)
}

// PatchFrontendSetting updates one admin-exposed device override without
// replacing adaptive measurements or other device-specific values.
func (h *ClientsHandler) PatchFrontendSetting(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}
	client, ok := h.getAuthorizedClient(w, r, clientID)
	if !ok {
		return
	}
	userID, err := h.resolveSettingsUserID(r, client)
	if err != nil {
		if errors.Is(err, errSettingsProfileForbidden) {
			writeJSONError(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	patch, err := decodeClientFrontendSettingPatch(json.NewDecoder(r.Body), h.configManager)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	path, supported := clientSettingPath(patch.Path)
	if !supported {
		writeJSONError(w, "setting is not supported for device overrides", http.StatusBadRequest)
		return
	}
	current, err := h.settings.Get(clientID, userID)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	raw, err := json.Marshal(current)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	raw, err = patchJSONObject(raw, path, patch.Value, patch.Reset)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	var next models.ClientFilterSettings
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&next); err != nil {
		writeJSONError(w, "setting is not supported for device overrides", http.StatusBadRequest)
		return
	}
	if err := validateClientFilterTerms("filtering", &next); err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.settings.Update(clientID, userID, next); err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(next)
}

// ResetSettings handles DELETE /api/clients/{clientID}/settings?userId=
// Resets person×device settings to inherit from profile/global defaults
func (h *ClientsHandler) ResetSettings(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}

	client, ok := h.getAuthorizedClient(w, r, clientID)
	if !ok {
		return
	}
	userID, err := h.resolveSettingsUserID(r, client)
	if err != nil {
		if errors.Is(err, errSettingsProfileForbidden) {
			writeJSONError(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := h.settings.Delete(clientID, userID); err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Client settings reset to defaults",
	})
}

// Ping handles POST /api/clients/{clientID}/ping
// Sets a pending ping for the client (called from admin UI to identify a device)
func (h *ClientsHandler) Ping(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}

	// Verify client exists
	client, ok := h.getAuthorizedClient(w, r, clientID)
	if !ok {
		return
	}

	// Set pending ping
	h.pingMu.Lock()
	h.pendingPings[clientID] = pendingPing{timestamp: time.Now()}
	h.pingMu.Unlock()

	log.Printf("[clients] admin ping queued clientId=%q userId=%q account=%q master=%v",
		clientID, client.UserID, auth.GetAccountID(r), auth.IsMaster(r))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":  true,
		"clientId": clientID,
		"message":  "Ping sent to client",
	})
}

// CheckPing handles GET /api/clients/{clientID}/ping
// Checks if there's a pending ping for this client (called by the app)
// Returns and clears the ping if present
func (h *ClientsHandler) CheckPing(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}
	// Quiet miss logs: clients poll this every few seconds while Settings is open.
	if _, ok := h.authorizeClient(w, r, clientID, false); !ok {
		return
	}

	h.pingMu.Lock()
	ping, exists := h.pendingPings[clientID]
	hasPing := exists && time.Since(ping.timestamp) < pingExpiry
	if hasPing {
		delete(h.pendingPings, clientID) // Clear the ping once checked
	}
	h.pingMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"ping": hasPing,
	})
}

type SendClientMessageRequest struct {
	Message    string   `json:"message"`
	TargetAll  bool     `json:"targetAll"`
	ProfileIDs []string `json:"profileIds"`
}

type ClientMessageResponse struct {
	ID        string    `json:"id"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"createdAt"`
}

// SendMessage handles POST /api/clients/messages.
// It queues a short-lived popup message for all profiles or selected profiles.
func (h *ClientsHandler) SendMessage(w http.ResponseWriter, r *http.Request) {
	var req SendClientMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	message := strings.TrimSpace(req.Message)
	if message == "" {
		writeJSONError(w, "message is required", http.StatusBadRequest)
		return
	}
	if len(message) > clientMessageMaxLength {
		writeJSONError(w, "message is too long", http.StatusBadRequest)
		return
	}

	profileIDs := make(map[string]struct{})
	for _, id := range req.ProfileIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		profileIDs[id] = struct{}{}
	}
	if !req.TargetAll && len(profileIDs) == 0 {
		writeJSONError(w, "select at least one profile or send to all profiles", http.StatusBadRequest)
		return
	}

	now := time.Now().UTC()
	msg := pendingClientMessage{
		ID:                  now.Format("20060102150405.000000000"),
		Message:             message,
		TargetAll:           req.TargetAll,
		ProfileIDs:          profileIDs,
		TargetProfileCount:  targetProfileCount(req.TargetAll, profileIDs),
		CreatedAt:           now,
		DeliveredProfileIDs: make(map[string]struct{}),
	}

	h.messageMu.Lock()
	h.pruneExpiredMessagesLocked(now)
	h.pendingMessages = append(h.pendingMessages, msg)
	h.messageMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": ClientMessageResponse{
			ID:        msg.ID,
			Message:   msg.Message,
			CreatedAt: msg.CreatedAt,
		},
	})
}

// CheckMessages handles GET /api/clients/{clientID}/messages?profileId=...
// It returns and clears messages that match this client/profile pair.
func (h *ClientsHandler) CheckMessages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := strings.TrimSpace(vars["clientID"])
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if clientID == "" {
		writeJSONError(w, "client id is required", http.StatusBadRequest)
		return
	}
	if profileID == "" {
		writeJSONError(w, "profileId is required", http.StatusBadRequest)
		return
	}
	// Quiet miss logs: clients may poll messages frequently.
	if _, ok := h.authorizeClient(w, r, clientID, false); !ok {
		return
	}
	if !h.canAccessProfile(r, profileID) {
		writeJSONError(w, "client not found", http.StatusNotFound)
		return
	}
	// Deliver when this profile is (or becomes) linked to the device. Require either
	// an existing association or last-active match so random profiles cannot drain messages.
	if !h.clients.HasProfile(clientID, profileID) {
		writeJSONError(w, "client not found", http.StatusNotFound)
		return
	}

	now := time.Now().UTC()
	messages := make([]ClientMessageResponse, 0)

	h.messageMu.Lock()
	h.pruneExpiredMessagesLocked(now)
	for i := range h.pendingMessages {
		msg := &h.pendingMessages[i]
		if _, delivered := msg.DeliveredProfileIDs[profileID]; delivered {
			continue
		}
		if !msg.TargetAll {
			if _, ok := msg.ProfileIDs[profileID]; !ok {
				continue
			}
		}
		msg.DeliveredProfileIDs[profileID] = struct{}{}
		messages = append(messages, ClientMessageResponse{
			ID:        msg.ID,
			Message:   msg.Message,
			CreatedAt: msg.CreatedAt,
		})
	}
	h.pruneDeliveredMessagesLocked()
	h.messageMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"messages": messages,
	})
}

func (h *ClientsHandler) pruneExpiredMessagesLocked(now time.Time) {
	if len(h.pendingMessages) == 0 {
		return
	}
	next := h.pendingMessages[:0]
	for _, msg := range h.pendingMessages {
		if now.Sub(msg.CreatedAt) <= clientMessageExpiry {
			next = append(next, msg)
		}
	}
	h.pendingMessages = next
}

func (h *ClientsHandler) pruneDeliveredMessagesLocked() {
	if len(h.pendingMessages) == 0 {
		return
	}
	next := h.pendingMessages[:0]
	for _, msg := range h.pendingMessages {
		if msg.TargetProfileCount > 0 && len(msg.DeliveredProfileIDs) >= msg.TargetProfileCount {
			continue
		}
		next = append(next, msg)
	}
	h.pendingMessages = next
}

func targetProfileCount(targetAll bool, profileIDs map[string]struct{}) int {
	if targetAll {
		return 0
	}
	return len(profileIDs)
}
