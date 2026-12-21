package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"novastream/services/users"
)

// CreateProfile creates a new profile (admin can create for any account)
func (h *AdminUIHandler) CreateProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	var req CreateProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	targetAccountID := req.AccountId
	if isAdmin {
		if strings.TrimSpace(targetAccountID) == "" {
			http.Error(w, "accountId parameter required", http.StatusBadRequest)
			return
		}
	} else {
		if strings.TrimSpace(targetAccountID) != "" && strings.TrimSpace(targetAccountID) != accountID {
			http.Error(w, "cannot create profiles for another account", http.StatusForbidden)
			return
		}
		targetAccountID = accountID
	}

	req.CopyFrom = strings.TrimSpace(req.CopyFrom)
	if !h.checkProfileCopySource(w, r, req) {
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	if req.CopyFrom != "" {
		h.createProfileCopy(w, req, targetAccountID)
		return
	}

	user, err := h.usersService.CreateForAccount(targetAccountID, req.Name)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "required") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	// Set color if provided
	if req.Color != "" {
		if colored, colorErr := h.usersService.SetColor(user.ID, req.Color); colorErr != nil {
			// Log but don't fail - profile was created
			log.Printf("[admin] failed to set color for new profile %s: %v", user.ID, colorErr)
		} else {
			user = colored
		}
	}

	// Set kids profile flag if requested
	if req.IsKidsProfile {
		user, err = h.usersService.SetKidsProfile(user.ID, true)
		if err != nil {
			log.Printf("[admin] failed to set kids profile for new profile %s: %v", user.ID, err)
		} else if h.userSettingsService != nil {
			if _, settingsErr := h.userSettingsService.ApplyKidsProfileDefaults(user.ID); settingsErr != nil {
				log.Printf("[admin] failed to apply kids profile defaults for %s: %v", user.ID, settingsErr)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		AccountID:          user.AccountID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// RenameProfileRequest represents a request to rename a profile
type RenameProfileRequest struct {
	Name string `json:"name"`
}

// RenameProfile renames a profile
func (h *AdminUIHandler) RenameProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req RenameProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.usersService.Rename(profileID, req.Name)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "required") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// DeleteProfile deletes a profile
func (h *AdminUIHandler) DeleteProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}
	if rejectScheduledTaskProfileDeletion(w, h.configManager, profileID) {
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	err := h.usersService.Delete(profileID)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "last") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// SetProfileColorRequest represents a request to set a profile's color
type SetProfileColorRequest struct {
	Color string `json:"color"`
}

// SetProfileColor updates a profile's color
func (h *AdminUIHandler) SetProfileColor(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetProfileColorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.usersService.SetColor(profileID, req.Color)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if errors.Is(err, users.ErrInvalidColor) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// SetKidsProfileRequest represents a request to set a profile's kids mode
type SetKidsProfileRequest struct {
	IsKidsProfile bool `json:"isKidsProfile"`
}

// SetKidsProfile updates a profile's kids mode flag
func (h *AdminUIHandler) SetKidsProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetKidsProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	user, err := h.usersService.SetKidsProfile(profileID, req.IsKidsProfile)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if req.IsKidsProfile && h.userSettingsService != nil {
		if _, err := h.userSettingsService.ApplyKidsProfileDefaults(profileID); err != nil {
			log.Printf("[admin] failed to apply kids profile defaults for %s: %v", profileID, err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// SetProfileIconRequest represents a request to set a profile's icon URL
type SetProfileIconRequest struct {
	IconURL string `json:"iconUrl"`
}

// SetProfileIcon downloads an image from the provided URL and sets it as the profile icon
func (h *AdminUIHandler) SetProfileIcon(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetProfileIconRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.usersService.SetIconURL(profileID, req.IconURL)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "download") {
			status = http.StatusBadGateway
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}
