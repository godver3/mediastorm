package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"novastream/models"
)

// GetLogs returns combined backend/frontend log entries.
func (h *AdminUIHandler) GetLogs(w http.ResponseWriter, r *http.Request) {
	isAdmin, _, _, _ := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if h.logsHandler == nil {
		http.Error(w, "Logs handler not configured", http.StatusInternalServerError)
		return
	}

	linesCount := 500
	if l := r.URL.Query().Get("lines"); l != "" {
		if val, err := strconv.Atoi(l); err == nil && val > 0 {
			linesCount = val
		}
	}
	if linesCount > 5000 {
		linesCount = 5000
	}

	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if source == "" {
		source = "all"
	}
	clientID := strings.TrimSpace(r.URL.Query().Get("clientId"))

	entries, err := h.logsHandler.ReadCombinedLogEntries(linesCount, source, clientID)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to read logs: %v", err), http.StatusInternalServerError)
		return
	}

	frontendClients := []frontendLogSummary(nil)
	frontendClients, _ = h.logsHandler.ListFrontendLogSummaries()
	if h.clientsService != nil {
		clients := h.clientsService.List()
		users := []models.User(nil)
		if h.usersService != nil {
			users = h.usersService.List()
		}
		frontendClients = enrichFrontendLogSummaries(frontendClients, clients, users)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"source":          source,
		"clientId":        clientID,
		"entries":         entries,
		"frontendClients": frontendClients,
	})
}

func enrichFrontendLogSummaries(summaries []frontendLogSummary, clients []models.Client, users []models.User) []frontendLogSummary {
	clientsByID := make(map[string]models.Client, len(clients))
	for _, client := range clients {
		existing, ok := clientsByID[client.ID]
		if !ok || client.LastSeenAt.After(existing.LastSeenAt) {
			clientsByID[client.ID] = client
		}
	}
	profileNamesByID := make(map[string]string, len(users))
	for _, user := range users {
		profileNamesByID[user.ID] = user.Name
	}

	for i := range summaries {
		client, ok := clientsByID[summaries[i].ClientID]
		if !ok {
			continue
		}
		summaries[i].Name = client.Name
		summaries[i].DeviceName = client.DeviceName
		if client.DeviceType != "" {
			summaries[i].DeviceType = client.DeviceType
		}
		if client.OS != "" {
			summaries[i].OS = client.OS
		}
		if client.AppVersion != "" {
			summaries[i].AppVersion = client.AppVersion
		}
		summaries[i].ProfileName = profileNamesByID[client.UserID]
		lastSeenAt := client.LastSeenAt
		summaries[i].LastSeenAt = &lastSeenAt
	}
	return summaries
}

func (h *AdminUIHandler) SubmitLogsPackage(w http.ResponseWriter, r *http.Request) {
	isAdmin, _, _, _ := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.logsHandler == nil {
		http.Error(w, "Logs handler not configured", http.StatusInternalServerError)
		return
	}

	var req struct {
		ClientID string `json:"clientId"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(io.LimitReader(r.Body, maxUploadSize)).Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("invalid payload: %v", err), http.StatusBadRequest)
			return
		}
	}

	url, err := h.logsHandler.SubmitStoredLogsPackage(req.ClientID)
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to submit logs package: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"url": url})
}
