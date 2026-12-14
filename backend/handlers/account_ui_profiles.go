package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"novastream/models"
)

// GetUserSettings returns user-specific settings as JSON.
func (h *AccountUIHandler) GetUserSettings(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to this account
	if !h.usersService.BelongsToAccount(profileID, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	// Build defaults from global settings, falling back to hardcoded defaults
	defaults := models.DefaultUserSettings()
	if h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil {
			// Merge global playback preferences into defaults
			if globalSettings.Playback.PreferredAudioLanguage != "" {
				defaults.Playback.PreferredAudioLanguage = globalSettings.Playback.PreferredAudioLanguage
			}
			if globalSettings.Playback.PreferredSubtitleLanguage != "" {
				defaults.Playback.PreferredSubtitleLanguage = globalSettings.Playback.PreferredSubtitleLanguage
			}
			defaults.Playback.AllowedTrackLanguages = models.StringSlicePtr(globalSettings.Playback.AllowedTrackLanguages)
			if globalSettings.Playback.PreferredSubtitleMode != "" {
				defaults.Playback.PreferredSubtitleMode = globalSettings.Playback.PreferredSubtitleMode
			}
			if globalSettings.Playback.SubtitleSize != 0 {
				defaults.Playback.SubtitleSize = globalSettings.Playback.SubtitleSize
			}
			defaults.Playback.SubtitleUseCropDetectPosition = models.BoolPtr(globalSettings.Playback.SubtitleUseCropDetectPosition)
			if globalSettings.Playback.SubtitleColor != "" {
				defaults.Playback.SubtitleColor = globalSettings.Playback.SubtitleColor
			}
			defaults.Playback.SubtitleOpacity = models.FloatPtr(globalSettings.Playback.SubtitleOpacity)
			if globalSettings.Playback.SubtitleFont != "" {
				defaults.Playback.SubtitleFont = models.StringPtr(globalSettings.Playback.SubtitleFont)
			}
			defaults.Playback.SubtitleBold = models.BoolPtr(globalSettings.Playback.SubtitleBold)
			defaults.Playback.SubtitleOutlineEnabled = models.BoolPtr(globalSettings.Playback.SubtitleOutlineEnabled)
			if globalSettings.Playback.SubtitleOutlineColor != "" {
				defaults.Playback.SubtitleOutlineColor = globalSettings.Playback.SubtitleOutlineColor
			}
			defaults.Playback.SubtitleOutlineWeight = models.FloatPtr(globalSettings.Playback.SubtitleOutlineWeight)
			defaults.Playback.SubtitleBackgroundEnabled = models.BoolPtr(globalSettings.Playback.SubtitleBackgroundEnabled)
			if globalSettings.Playback.SubtitleBackgroundColor != "" {
				defaults.Playback.SubtitleBackgroundColor = globalSettings.Playback.SubtitleBackgroundColor
			}
			defaults.Playback.SubtitleBackgroundOpacity = models.FloatPtr(globalSettings.Playback.SubtitleBackgroundOpacity)
			defaults.Playback.StreamMigrationEnabled = models.BoolPtr(globalSettings.Playback.StreamMigrationEnabled)
			defaults.Playback.CreditsDetectionEnabled = models.BoolPtr(globalSettings.Playback.CreditsDetectionEnabled)
			defaults.Playback.MatchFrameRate = models.BoolPtr(globalSettings.Playback.MatchFrameRate)
			maxStreams := globalSettings.Live.MaxStreams
			if maxStreams < 0 {
				maxStreams = 0
			}
			defaults.LiveTV.MaxStreams = &maxStreams
		}
	}

	userSettings, err := h.userSettingsService.GetWithDefaults(profileID, defaults)
	if err != nil {
		http.Error(w, "Failed to load user settings", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(userSettings)
}

// SaveUserSettings saves user-specific settings.
func (h *AccountUIHandler) SaveUserSettings(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to this account
	if !h.usersService.BelongsToAccount(profileID, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	var settings models.UserSettings
	if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := h.userSettingsService.Update(profileID, settings); err != nil {
		http.Error(w, "Failed to save user settings", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(settings)
}

// SetProfileMaxStreams sets the per-profile concurrent stream limit.
// Sub-accounts can set this for their own profiles, capped at their account's MaxStreams.
func (h *AccountUIHandler) SetProfileMaxStreams(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to this account
	if !h.usersService.BelongsToAccount(profileID, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	var req struct {
		MaxStreams int `json:"maxStreams"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Validate against account limit
	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Error(w, "Account not found", http.StatusInternalServerError)
		return
	}
	if account.MaxStreams > 0 && req.MaxStreams > account.MaxStreams {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{
			"error": fmt.Sprintf("Profile limit cannot exceed account limit (%d)", account.MaxStreams),
		})
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	// Get current settings, update just maxConcurrentStreams
	settings, err := h.userSettingsService.Get(profileID)
	if err != nil || settings == nil {
		settings = &models.UserSettings{}
	}
	if req.MaxStreams > 0 {
		settings.Playback.MaxConcurrentStreams = &req.MaxStreams
	} else {
		settings.Playback.MaxConcurrentStreams = nil
	}

	if err := h.userSettingsService.Update(profileID, *settings); err != nil {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":     "updated",
		"maxStreams": req.MaxStreams,
	})
}

// GetProfileMaxStreams returns the per-profile stream limit for a given profile.
func (h *AccountUIHandler) GetProfileMaxStreams(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if !h.usersService.BelongsToAccount(profileID, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	maxStreams := 0
	if h.userSettingsService != nil {
		if settings, err := h.userSettingsService.Get(profileID); err == nil && settings != nil {
			if settings.Playback.MaxConcurrentStreams != nil {
				maxStreams = *settings.Playback.MaxConcurrentStreams
			}
		}
	}

	account, _ := h.accountsService.Get(session.AccountID)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"profileMaxStreams": maxStreams,
		"accountMaxStreams": account.MaxStreams,
	})
}

// HistoryPage renders the watch history page.
func (h *AccountUIHandler) HistoryPage(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	profiles := h.usersService.ListForAccount(session.AccountID)

	data := map[string]interface{}{
		"Account":        account,
		"Profiles":       profiles,
		"ActivePage":     "history",
		"BasePath":       h.serverBasePath + "/account",
		"ServerBasePath": h.serverBasePath,
	}

	h.historyTemplate.ExecuteTemplate(w, "history", data)
}

// SearchPage renders the content search page.
func (h *AccountUIHandler) SearchPage(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	profiles := h.usersService.ListForAccount(session.AccountID)

	data := map[string]interface{}{
		"Account":        account,
		"Profiles":       profiles,
		"ActivePage":     "search",
		"BasePath":       h.serverBasePath + "/account",
		"ServerBasePath": h.serverBasePath,
	}

	h.searchTemplate.ExecuteTemplate(w, "search", data)
}

// ToolsPage renders the tools page (Trakt integration, etc).
func (h *AccountUIHandler) ToolsPage(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	profiles := h.usersService.ListForAccount(session.AccountID)

	data := map[string]interface{}{
		"Account":        account,
		"Profiles":       profiles,
		"ActivePage":     "tools",
		"BasePath":       h.serverBasePath + "/account",
		"ServerBasePath": h.serverBasePath,
	}

	h.toolsTemplate.ExecuteTemplate(w, "tools", data)
}

// GetProfiles returns profiles for the authenticated account.
func (h *AccountUIHandler) GetProfiles(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profiles := h.usersService.ListForAccount(session.AccountID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profiles)
}

// CreateProfile creates a new profile for the authenticated account.
func (h *AccountUIHandler) CreateProfile(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		http.Error(w, "Name is required", http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.CreateForAccount(session.AccountID, name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if req.Color != "" {
		if colored, err := h.usersService.SetColor(profile.ID, req.Color); err == nil {
			profile = colored
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// RenameProfile renames a profile.
func (h *AccountUIHandler) RenameProfile(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	// Verify ownership
	if !h.usersService.BelongsToAccount(profileID, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.Rename(profileID, strings.TrimSpace(req.Name))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// DeleteProfile deletes a profile.
func (h *AccountUIHandler) DeleteProfile(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	// Verify ownership
	if !h.usersService.BelongsToAccount(profileID, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	// Check if this is the last profile for the account
	profiles := h.usersService.ListForAccount(session.AccountID)
	if len(profiles) <= 1 {
		http.Error(w, "Cannot delete last profile", http.StatusBadRequest)
		return
	}
	if rejectScheduledTaskProfileDeletion(w, h.configManager, profileID) {
		return
	}

	if err := h.usersService.Delete(profileID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "deleted"})
}
