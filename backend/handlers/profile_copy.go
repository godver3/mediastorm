package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"novastream/models"
	"novastream/services/customlists"
	"novastream/services/hiddenitems"
	"novastream/services/history"
	"novastream/services/user_settings"
	"novastream/services/users"
	"novastream/services/watchlist"
)

// ProfileCopyServices hold what a new person can take over from an existing
// one besides their settings.
type ProfileCopyServices struct {
	History     *history.Service
	Watchlist   *watchlist.Service
	CustomLists *customlists.Service
	HiddenItems *hiddenitems.Service
}

// SetProfileCopyServices sets the services used to start a person from another.
func (h *AdminUIHandler) SetProfileCopyServices(services ProfileCopyServices) {
	h.profileCopies = services
}

// checkProfileCopySource answers the request and returns false when req starts
// from a person the caller can't use.
func (h *AdminUIHandler) checkProfileCopySource(w http.ResponseWriter, r *http.Request, req CreateProfileRequest) bool {
	if req.CopyFrom == "" {
		return true
	}
	if ok, _ := h.requireProfileScope(w, r, req.CopyFrom); !ok {
		return false
	}
	source, ok := h.usersService.Get(req.CopyFrom)
	if !ok {
		http.Error(w, "The person to copy was not found", http.StatusNotFound)
		return false
	}
	if req.CopyWatchData && req.IsKidsProfile && !source.IsKidsProfile {
		http.Error(w, "Watch history can't be copied from an adult to a kids profile", http.StatusBadRequest)
		return false
	}
	return true
}

// profileCopyResponse is the new person plus the parts that could not be copied.
type profileCopyResponse struct {
	ProfileWithPinStatus
	CopyWarnings []string `json:"copyWarnings,omitempty"`
}

// createProfileCopy creates a person from req.CopyFrom. Once the person exists
// (with the source's kids restrictions), a part that fails to copy is reported
// as a warning instead of failing the request.
func (h *AdminUIHandler) createProfileCopy(w http.ResponseWriter, req CreateProfileRequest, accountID string) {
	source, ok := h.usersService.Get(req.CopyFrom)
	if !ok {
		http.Error(w, "The person to copy was not found", http.StatusNotFound)
		return
	}
	user, err := h.usersService.CreateCopy(source.ID, accountID, req.Name)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrNameRequired) {
			status = http.StatusBadRequest
		} else if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	var warnings []string
	check := func(part string, err error) {
		if err != nil {
			log.Printf("[admin] copy profile %s to %s: %s: %v", source.ID, user.ID, part, err)
			warnings = append(warnings, part)
		}
	}
	if req.IsKidsProfile && !user.IsKidsProfile {
		_, err := h.usersService.SetKidsProfile(user.ID, true)
		check("kids profile", err)
	}
	if req.Color != "" {
		_, err := h.usersService.SetColor(user.ID, req.Color)
		check("color", err)
	}
	if source.HasIcon() {
		check("icon", h.copyProfileIcon(source.ID, user.ID))
	}

	// Lists come before settings: the copied home shelves point at the new lists.
	var listIDs map[string]string
	if req.CopyWatchData {
		if h.profileCopies.CustomLists != nil {
			var err error
			listIDs, err = h.profileCopies.CustomLists.CopyUser(source.ID, user.ID)
			check("custom lists", err)
		}
		if h.profileCopies.History != nil {
			check("watch history", h.profileCopies.History.CopyUser(source.ID, user.ID))
		}
		if h.profileCopies.Watchlist != nil {
			check("watchlist", h.profileCopies.Watchlist.CopyUser(source.ID, user.ID))
		}
		if h.profileCopies.HiddenItems != nil {
			check("hidden titles", h.profileCopies.HiddenItems.CopyUser(source.ID, user.ID))
		}
	}

	if current, ok := h.usersService.Get(user.ID); ok {
		user = current
	}
	if h.userSettingsService != nil {
		_, err := h.copySettings(source, user, allSettingsSections(), true, listIDs)
		check("settings", err)
		if user.IsKidsProfile {
			_, err := h.userSettingsService.ApplyKidsProfileDefaults(user.ID)
			check("kids defaults", err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profileCopyResponse{
		ProfileWithPinStatus: ProfileWithPinStatus{
			ID:                 user.ID,
			AccountID:          user.AccountID,
			Name:               user.Name,
			Color:              user.Color,
			IconURL:            user.IconURL,
			HasPin:             user.HasPin(),
			HasIcon:            user.HasIcon(),
			IsKidsProfile:      user.IsKidsProfile,
			ActivityPrivacy:    user.ActivityPrivacy,
			KidsMode:           user.KidsMode,
			KidsMaxRating:      user.KidsMaxRating,
			KidsMaxMovieRating: user.KidsMaxMovieRating,
			KidsMaxTVRating:    user.KidsMaxTVRating,
			KidsAllowedLists:   user.KidsAllowedLists,
			CreatedAt:          user.CreatedAt,
			UpdatedAt:          user.UpdatedAt,
		},
		CopyWarnings: warnings,
	})
}

func (h *AdminUIHandler) copyProfileIcon(sourceID, targetID string) error {
	path, err := h.usersService.GetIconPath(sourceID)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	contentType := "image/jpeg"
	if strings.EqualFold(filepath.Ext(path), ".png") {
		contentType = "image/png"
	}
	_, err = h.usersService.SetIconFile(targetID, data, contentType)
	return err
}

// GetProfileCopyInfo reports how many of a person's devices have settings of
// their own, which keep winning over settings copied to the person.
func (h *AdminUIHandler) GetProfileCopyInfo(w http.ResponseWriter, r *http.Request) {
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}
	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}
	overrides := 0
	if h.clientsService != nil && h.clientSettingsService != nil {
		for _, client := range h.clientsService.ListByUser(profileID) {
			settings, err := h.clientSettingsService.Get(client.ID, profileID)
			if err == nil && settings != nil && !settings.IsEmpty() {
				overrides++
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]int{"deviceOverrides": overrides})
}

// CopyProfileSettings replaces the chosen sections of a person's settings with
// another person's.
func (h *AdminUIHandler) CopyProfileSettings(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil || h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}
	var req struct {
		ProfileID string   `json:"profileId"`
		CopyFrom  string   `json:"copyFrom"`
		Sections  []string `json:"sections"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, id := range []string{req.ProfileID, req.CopyFrom} {
		if ok, _ := h.requireProfileScope(w, r, id); !ok {
			return
		}
	}
	target, targetOK := h.usersService.Get(req.ProfileID)
	source, sourceOK := h.usersService.Get(req.CopyFrom)
	if !targetOK || !sourceOK {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}
	if source.ID == target.ID {
		http.Error(w, "Choose another person to copy from", http.StatusBadRequest)
		return
	}
	sections, err := parseSettingsSections(req.Sections)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	undoToken, err := h.copySettings(source, target, sections, false, nil)
	if err != nil {
		log.Printf("[admin] copy settings %s to %s: %v", source.ID, target.ID, err)
		http.Error(w, "Failed to copy settings", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"undoToken": undoToken})
}

// UndoCopyProfileSettings puts back the settings the last copy replaced.
func (h *AdminUIHandler) UndoCopyProfileSettings(w http.ResponseWriter, r *http.Request) {
	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}
	var req struct {
		ProfileID string `json:"profileId"`
		UndoToken string `json:"undoToken"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if ok, _ := h.requireProfileScope(w, r, req.ProfileID); !ok {
		return
	}
	if err := h.userSettingsService.UndoCopy(req.ProfileID, req.UndoToken); err != nil {
		if errors.Is(err, user_settings.ErrCopyUndoUnavailable) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		log.Printf("[admin] undo settings copy for %s: %v", req.ProfileID, err)
		http.Error(w, "Failed to undo the copy", http.StatusInternalServerError)
		return
	}
	h.settingsCopied()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// copySettings copies sections of source's settings to target and returns the
// undo token. See mergeCopiedSettings for what stays with the target.
func (h *AdminUIHandler) copySettings(source, target models.User, sections settingsSections, newProfile bool, listIDs map[string]string) (string, error) {
	rules := settingsCopyRules{
		Sections:      sections,
		NewProfile:    newProfile,
		SameHousehold: source.AccountID == target.AccountID,
		SameKidsState: source.IsKidsProfile == target.IsKidsProfile,
		ListIDs:       listIDs,
	}
	if h.configManager != nil {
		if global, err := h.configManager.Load(); err == nil {
			rules.ServerShelves = serverShelfIDs(global.HomeShelves)
		}
	}
	token, err := h.userSettingsService.Copy(source.ID, target.ID, func(from, to models.UserSettings) models.UserSettings {
		return mergeCopiedSettings(from, to, rules)
	})
	if err != nil {
		return "", err
	}
	h.settingsCopied()
	return token, nil
}

// settingsCopied refreshes what is derived from people's settings.
func (h *AdminUIHandler) settingsCopied() {
	if h.GuideChanged != nil {
		h.GuideChanged()
	}
	if h.calendarService != nil {
		h.calendarService.Refresh()
	}
}
