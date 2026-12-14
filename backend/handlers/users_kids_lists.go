package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"novastream/services/users"

	"github.com/gorilla/mux"
)

// SetKidsMaxTVRating sets the maximum TV rating for a kids profile.
func (h *UsersHandler) SetKidsMaxTVRating(w http.ResponseWriter, r *http.Request) {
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
		Rating string `json:"rating"` // TV-Y, TV-Y7, TV-G, TV-PG, TV-14, TV-MA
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

	user, err := h.Service.SetKidsMaxTVRating(id, body.Rating)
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

// SetKidsAllowedLists replaces the allowed lists for a kids profile.
func (h *UsersHandler) SetKidsAllowedLists(w http.ResponseWriter, r *http.Request) {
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
		Lists []string `json:"lists"` // MDBList URLs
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

	user, err := h.Service.SetKidsAllowedLists(id, body.Lists)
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

// AddKidsAllowedList adds a list to the allowed lists for a kids profile.
func (h *UsersHandler) AddKidsAllowedList(w http.ResponseWriter, r *http.Request) {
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
		URL string `json:"url"` // MDBList URL to add
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if strings.TrimSpace(body.URL) == "" {
		http.Error(w, "url is required", http.StatusBadRequest)
		return
	}

	if !h.parentAuthorization.Require(w, r) {
		return
	}

	user, err := h.Service.AddKidsAllowedList(id, body.URL)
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

// RemoveKidsAllowedList removes a list from the allowed lists for a kids profile.
func (h *UsersHandler) RemoveKidsAllowedList(w http.ResponseWriter, r *http.Request) {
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

	// Get URL from query parameter
	listURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if listURL == "" {
		http.Error(w, "url query parameter is required", http.StatusBadRequest)
		return
	}

	if !h.parentAuthorization.Require(w, r) {
		return
	}

	user, err := h.Service.RemoveKidsAllowedList(id, listURL)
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
