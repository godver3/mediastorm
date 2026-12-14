package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/config"

	"novastream/models"
	"novastream/services/calendar"
)

// KidsSettingsPage serves the kids profile settings page
func (h *AdminUIHandler) KidsSettingsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	// Verify the profile ID exists and belongs to the account (for non-admin)
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Redirect(w, r, basePath+"/accounts", http.StatusFound)
		return
	}

	// Non-admin users can only configure their own account's profiles
	if !isAdmin && !h.profileBelongsToAccount(profileID, accountID) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/kids-settings",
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
	if h.kidsSettingsTemplate == nil {
		http.Error(w, "Kids settings template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.kidsSettingsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Kids settings template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// BackupPage serves the backup management page
func (h *AdminUIHandler) BackupPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	// Backup page is only for admins
	if !isAdmin {
		http.Redirect(w, r, basePath, http.StatusFound)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/backup",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.backupTemplate == nil {
		http.Error(w, "Backup template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.backupTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Backup template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// ConnectionsPage serves the connections dashboard page
func (h *AdminUIHandler) ConnectionsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	if !isAdmin {
		http.Redirect(w, r, basePath, http.StatusFound)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, _ := mgr.Load()

	data := AdminPageData{
		CurrentPath:    basePath + "/connections",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		Settings:       settings,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.connectionsTemplate == nil {
		http.Error(w, "Connections template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.connectionsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Connections template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// CalendarPage serves the schedule page.
func (h *AdminUIHandler) CalendarPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)
	noProfiles := !isAdmin && len(usersList) == 0

	// Load global settings to get MDBList shelves for the calendar sources panel
	mgr := config.NewManager(h.settingsPath)
	settings, _ := mgr.Load()

	data := AdminPageData{
		CurrentPath:    basePath + "/schedule",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     noProfiles,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.calendarTemplate == nil {
		http.Error(w, "Calendar template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.calendarTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Schedule template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// GetCalendarData returns calendar data for a user as JSON.
// Query params: user (userID), tz (timezone), days (int), source (filter).
func (h *AdminUIHandler) GetCalendarData(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("user"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "user query parameter required"})
		return
	}

	if h.calendarService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "calendar service not available"})
		return
	}

	// Parse timezone
	tzName := strings.TrimSpace(r.URL.Query().Get("tz"))
	loc := time.UTC
	if tzName != "" {
		parsed, err := time.LoadLocation(tzName)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid timezone: " + tzName})
			return
		}
		loc = parsed
	}

	// Parse days
	days := 30
	if daysStr := r.URL.Query().Get("days"); daysStr != "" {
		if parsed, err := strconv.Atoi(daysStr); err == nil && parsed > 0 {
			days = parsed
		}
	}
	if days > 90 {
		days = 90
	}

	// Parse source filter
	sourceFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))

	cached := h.calendarService.Get(userID)
	if cached == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(models.CalendarResponse{
			Items:      []models.CalendarItem{},
			Total:      0,
			Timezone:   loc.String(),
			Days:       days,
			RecentDays: calendar.RecentDaysWindow,
		})
		return
	}

	nowInTZ := time.Now().In(loc)
	todayStart := time.Date(nowInTZ.Year(), nowInTZ.Month(), nowInTZ.Day(), 0, 0, 0, 0, loc)
	recentStart := todayStart.AddDate(0, 0, -calendar.RecentDaysWindow)
	cutoff := todayStart.AddDate(0, 0, days)

	var result []models.CalendarItem
	for _, item := range cached.Items {
		if sourceFilter != "" && item.Source != sourceFilter {
			continue
		}
		// Build full air datetime using air time + timezone when available.
		// This prevents premature filtering of episodes that air later in the day
		// and ensures correct date display when converting across timezones.
		airDT := calendar.ParseAirDateTime(item.AirDate, item.AirTime, item.AirTimezone)
		airInTZ := airDT.In(loc)
		airDateInTZ := time.Date(airInTZ.Year(), airInTZ.Month(), airInTZ.Day(), 0, 0, 0, 0, loc)
		if airDateInTZ.Before(recentStart) || airDateInTZ.After(cutoff) {
			continue
		}
		adjusted := item
		adjusted.AirDate = airInTZ.Format("2006-01-02")
		if item.AirTime != "" {
			adjusted.AirTime = airInTZ.Format("15:04")
			adjusted.AirTimezone = loc.String()
		}
		result = append(result, adjusted)
	}
	if result == nil {
		result = []models.CalendarItem{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(models.CalendarResponse{
		Items:       result,
		Total:       len(result),
		Timezone:    loc.String(),
		Days:        days,
		RecentDays:  calendar.RecentDaysWindow,
		RefreshedAt: cached.RefreshedAt.Format(time.RFC3339),
	})
}

// PlexCreatePIN creates a new Plex OAuth PIN
func (h *AdminUIHandler) PlexCreatePIN(w http.ResponseWriter, r *http.Request) {
	if h.plexClient == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Plex client not initialized",
		})
		return
	}

	pin, err := h.plexClient.CreatePIN()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id":      pin.ID,
		"code":    pin.Code,
		"authUrl": h.plexClient.GetAuthURL(pin.Code),
	})
}

// PlexCheckPIN checks the status of a Plex OAuth PIN
func (h *AdminUIHandler) PlexCheckPIN(w http.ResponseWriter, r *http.Request) {
	if h.plexClient == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Plex client not initialized",
		})
		return
	}

	// Get PIN ID from URL path
	path := r.URL.Path
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "PIN ID required",
		})
		return
	}

	pinIDStr := parts[len(parts)-1]
	pinID, err := strconv.Atoi(pinIDStr)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid PIN ID",
		})
		return
	}

	pin, err := h.plexClient.CheckPIN(pinID)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if pin.AuthToken != "" {
		// Authentication successful, also get user info
		userInfo, _ := h.plexClient.GetUserInfo(pin.AuthToken)

		// Save auth token to settings for persistence
		_ = h.configManager.Update(func(settings *config.Settings) error {
			settings.Plex.AuthToken = pin.AuthToken
			if userInfo != nil {
				settings.Plex.Username = userInfo.Username
			}
			return nil
		})

		response := map[string]interface{}{
			"authenticated": true,
			"authToken":     pin.AuthToken,
		}
		if userInfo != nil {
			response["username"] = userInfo.Username
			response["email"] = userInfo.Email
		}
		json.NewEncoder(w).Encode(response)
	} else {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authenticated": false,
			"pending":       true,
		})
	}
}
