package handlers

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"novastream/config"

	"novastream/models"
	"novastream/services/diagnostics"
)

// StatusPage serves the server status page
func (h *AdminUIHandler) StatusPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	status := h.getStatus(settings)

	data := AdminPageData{
		CurrentPath:    basePath + "/status",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Schema:         SettingsSchema,
		Status:         status,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}
	if path, err := h.dashboardLayoutPath(); err == nil {
		if layout, err := loadAdminDashboardLayout(path); err == nil {
			if encoded, err := json.Marshal(dashboardLayoutResponse(layout)); err == nil {
				data.DashboardLayout = template.JS(encoded)
			}
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.statusTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Status template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// OnboardingPage serves the guided first-run setup wizard.
func (h *AdminUIHandler) OnboardingPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/onboarding",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.onboardingTemplate == nil {
		http.Error(w, "Onboarding template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.onboardingTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Onboarding template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

type onboardingStatus struct {
	Completed                 bool `json:"completed"`
	Skipped                   bool `json:"skipped"`
	NeedsOnboarding           bool `json:"needsOnboarding"`
	SetupComplete             bool `json:"setupComplete"`
	AdminWalkthroughDismissed bool `json:"adminWalkthroughDismissed"`
	DefaultPassword           bool `json:"defaultPassword"`
	HasStreamingProvider      bool `json:"hasStreamingProvider"`
	HasSearchSource           bool `json:"hasSearchSource"`
	HasMetadataProvider       bool `json:"hasMetadataProvider"`
	HasUsableProfile          bool `json:"hasUsableProfile"`
	AccountCount              int  `json:"accountCount"`
	ProfileCount              int  `json:"profileCount"`
	EnabledDebridProviders    int  `json:"enabledDebridProviders"`
	EnabledUsenetProviders    int  `json:"enabledUsenetProviders"`
	EnabledTorrentScrapers    int  `json:"enabledTorrentScrapers"`
	EnabledUsenetIndexers     int  `json:"enabledUsenetIndexers"`
}

func (h *AdminUIHandler) buildOnboardingStatus() (onboardingStatus, error) {
	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		return onboardingStatus{}, err
	}

	status := onboardingStatus{
		Completed:                 settings.UI.OnboardingCompleted,
		Skipped:                   settings.UI.OnboardingSkipped,
		AdminWalkthroughDismissed: settings.UI.AdminWalkthroughDismissed,
	}

	if h.accountsService != nil {
		status.DefaultPassword = h.accountsService.HasDefaultPassword()
		status.AccountCount = len(h.accountsService.List())
	}
	if h.usersService != nil {
		status.ProfileCount = len(h.usersService.List())
	}

	for _, p := range settings.Streaming.DebridProviders {
		if p.Enabled {
			status.EnabledDebridProviders++
		}
	}
	for _, p := range settings.Usenet {
		if p.Enabled {
			status.EnabledUsenetProviders++
		}
	}
	for _, s := range settings.TorrentScrapers {
		if s.Enabled {
			status.EnabledTorrentScrapers++
		}
	}
	for _, i := range settings.Indexers {
		if i.Enabled {
			status.EnabledUsenetIndexers++
		}
	}

	// Hybrid needs either the usenet or the debrid path, not both; external
	// usenet engines count as streaming providers; TMDB or TVDB covers search.
	paths := diagnostics.PathsFor(settings, "")
	status.HasStreamingProvider = paths.Streamable()
	status.HasSearchSource = paths.UsableSearch()
	status.HasMetadataProvider = diagnostics.HasMetadata(settings)
	status.HasUsableProfile = status.ProfileCount > 0
	status.SetupComplete = !status.DefaultPassword && status.HasStreamingProvider && status.HasSearchSource && status.HasMetadataProvider && status.HasUsableProfile
	status.NeedsOnboarding = !status.Completed && !status.Skipped && !status.SetupComplete

	return status, nil
}

// GetOnboardingStatus returns first-run setup progress for the admin wizard.
func (h *AdminUIHandler) GetOnboardingStatus(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	status, err := h.buildOnboardingStatus()
	if err != nil {
		http.Error(w, "Failed to load onboarding status", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

func (h *AdminUIHandler) updateOnboardingState(update func(*config.Settings)) error {
	// Use the shared manager when it owns this file so the write is
	// serialised with every other settings writer.
	mgr := h.configManager
	if mgr == nil || mgr.ConfigPath() != h.settingsPath {
		mgr = config.NewManager(h.settingsPath)
	}
	return mgr.Update(func(settings *config.Settings) error {
		update(settings)
		return nil
	})
}

// DismissAdminWalkthrough marks the post-onboarding admin tour as shown for this instance.
func (h *AdminUIHandler) DismissAdminWalkthrough(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if err := h.updateOnboardingState(func(settings *config.Settings) {
		settings.UI.AdminWalkthroughDismissed = true
		settings.UI.AdminWalkthroughDismissedAt = now
	}); err != nil {
		http.Error(w, "Failed to save walkthrough state", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "dismissed"})
}

// SkipOnboarding marks first-run setup as skipped.
func (h *AdminUIHandler) SkipOnboarding(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if err := h.updateOnboardingState(func(settings *config.Settings) {
		settings.UI.OnboardingSkipped = true
		settings.UI.OnboardingSkippedAt = now
	}); err != nil {
		http.Error(w, "Failed to save onboarding state", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "skipped"})
}

// CompleteOnboarding marks first-run setup as complete.
func (h *AdminUIHandler) CompleteOnboarding(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if err := h.updateOnboardingState(func(settings *config.Settings) {
		settings.UI.OnboardingCompleted = true
		settings.UI.OnboardingCompletedAt = now
	}); err != nil {
		http.Error(w, "Failed to save onboarding state", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "completed"})
}

// HistoryPage serves the watch history page
func (h *AdminUIHandler) HistoryPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	// Check if non-admin user has no profiles
	noProfiles := !isAdmin && len(usersList) == 0

	data := AdminPageData{
		CurrentPath:    basePath + "/history",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     noProfiles,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.historyTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("History template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// GetSchema returns the settings schema as JSON
func (h *AdminUIHandler) GetSchema(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(SettingsSchema)
}

// GetStatus returns the backend status as JSON
func (h *AdminUIHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	status := h.getStatus(settings)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

// buildStreamsPayload builds the streams JSON payload for both the REST and SSE endpoints.
func addDashboardDeviceInfo(stream map[string]interface{}, clientID string, clientsByID map[string]models.Client) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return
	}
	stream["client_id"] = clientID
	client, ok := clientsByID[clientID]
	if !ok {
		return
	}
	nickname := strings.TrimSpace(client.Nickname)
	if nickname != "" {
		stream["device_nickname"] = nickname
	}
	displayName := nickname
	if displayName == "" {
		displayName = strings.TrimSpace(client.Name)
	}
	if displayName == "" {
		displayName = strings.TrimSpace(client.DeviceName)
	}
	if displayName == "" {
		displayName = strings.TrimSpace(client.DeviceType)
	}
	stream["device_name"] = displayName
	stream["device_type"] = strings.TrimSpace(client.DeviceType)
	stream["device_os"] = strings.TrimSpace(client.OS)
}
