package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"novastream/internal/auth"
	"novastream/services/users"

	"github.com/gorilla/mux"
)

// SetSimklAccount associates a Simkl account with a user profile.
func (h *UsersHandler) SetSimklAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		SimklAccountID string `json:"simklAccountId"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.canLinkIntegration(r, "simkl", body.SimklAccountID) {
		http.Error(w, "integration account not found", http.StatusNotFound)
		return
	}
	user, err := h.Service.SetSimklAccountID(id, body.SimklAccountID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// ClearSimklAccount removes the Simkl account association from a user profile.
func (h *UsersHandler) ClearSimklAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	user, err := h.Service.ClearSimklAccountID(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// SetScrobAccount associates a self-hosted Scrob account with a user profile.
func (h *UsersHandler) SetScrobAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(mux.Vars(r)["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}
	if !auth.IsMaster(r) {
		if !h.Service.BelongsToAccount(id, auth.GetAccountID(r)) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}
	var body struct {
		ScrobAccountID string `json:"scrobAccountId"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !h.canLinkIntegration(r, "scrob", body.ScrobAccountID) {
		http.Error(w, "integration account not found", http.StatusNotFound)
		return
	}
	user, err := h.Service.SetScrobAccountID(id, body.ScrobAccountID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(user)
}

// ClearScrobAccount removes the Scrob account association from a user profile.
func (h *UsersHandler) ClearScrobAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(mux.Vars(r)["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}
	if !auth.IsMaster(r) {
		if !h.Service.BelongsToAccount(id, auth.GetAccountID(r)) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}
	user, err := h.Service.ClearScrobAccountID(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(user)
}

// SetPlexAccount associates a Plex account with a user profile.
func (h *UsersHandler) SetPlexAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account (skip for master accounts)
	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		PlexAccountID string `json:"plexAccountId"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.canLinkIntegration(r, "plex", body.PlexAccountID) {
		http.Error(w, "integration account not found", http.StatusNotFound)
		return
	}
	user, err := h.Service.SetPlexAccountID(id, body.PlexAccountID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// ClearPlexAccount removes the Plex account association from a user profile.
func (h *UsersHandler) ClearPlexAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account (skip for master accounts)
	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	user, err := h.Service.ClearPlexAccountID(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// SetKidsProfile sets or clears the kids profile flag for a user.
func (h *UsersHandler) SetKidsProfile(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account (skip for master accounts)
	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		IsKidsProfile bool `json:"isKidsProfile"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.parentAuthorization.Require(w, r) {
		return
	}

	user, err := h.Service.SetKidsProfile(id, body.IsKidsProfile)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// canConfigureKidsProfile checks if the caller can configure a kids profile's settings.
// Master accounts can configure any profile. Regular accounts can only configure profiles
// that belong to their own account.
// Each mutation also requires fresh parental authorization before writing.
func (h *UsersHandler) canConfigureKidsProfile(r *http.Request, profileID string) bool {
	// Master accounts can configure any profile's kids settings
	if auth.IsMaster(r) {
		_, ok := h.Service.Get(profileID)
		return ok
	}

	// Get the target profile
	_, ok := h.Service.Get(profileID)
	if !ok {
		return false
	}

	// Check if caller is in the same account
	accountID := auth.GetAccountID(r)
	return h.Service.BelongsToAccount(profileID, accountID)
}

// SetKidsMode sets the kids restriction mode for a profile.
func (h *UsersHandler) SetKidsMode(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify caller can configure this profile
	if !h.canConfigureKidsProfile(r, id) {
		http.Error(w, "cannot configure kids settings for this profile", http.StatusForbidden)
		return
	}

	var body struct {
		Mode string `json:"mode"` // "rating", "content_list", or ""
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate mode
	validModes := map[string]bool{"": true, "rating": true, "content_list": true}
	if !validModes[body.Mode] {
		http.Error(w, "invalid mode, must be 'rating', 'content_list', or empty", http.StatusBadRequest)
		return
	}

	if !h.parentAuthorization.Require(w, r) {
		return
	}

	user, err := h.Service.SetKidsMode(id, body.Mode)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// SetKidsMaxRating sets the maximum content rating for a kids profile.
func (h *UsersHandler) SetKidsMaxRating(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify caller can configure this profile
	if !h.canConfigureKidsProfile(r, id) {
		http.Error(w, "cannot configure kids settings for this profile", http.StatusForbidden)
		return
	}

	var body struct {
		Rating string `json:"rating"` // G, PG, PG-13, R, NC-17, TV-Y, TV-Y7, TV-G, TV-PG, TV-14, TV-MA
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.parentAuthorization.Require(w, r) {
		return
	}

	user, err := h.Service.SetKidsMaxRating(id, body.Rating)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// SetKidsMaxMovieRating sets the maximum movie rating for a kids profile.
func (h *UsersHandler) SetKidsMaxMovieRating(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify caller can configure this profile
	if !h.canConfigureKidsProfile(r, id) {
		http.Error(w, "cannot configure kids settings for this profile", http.StatusForbidden)
		return
	}

	var body struct {
		Rating string `json:"rating"` // G, PG, PG-13, R, NC-17
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.parentAuthorization.Require(w, r) {
		return
	}

	user, err := h.Service.SetKidsMaxMovieRating(id, body.Rating)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}
