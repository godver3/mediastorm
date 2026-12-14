package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"novastream/models"
	"novastream/services/users"
)

// SetProfileColor sets a profile's color.
func (h *AccountUIHandler) SetProfileColor(w http.ResponseWriter, r *http.Request) {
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
		Color string `json:"color"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.SetColor(profileID, req.Color)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrInvalidColor) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// SetProfileIcon downloads an image from the provided URL and sets it as the profile icon.
func (h *AccountUIHandler) SetProfileIcon(w http.ResponseWriter, r *http.Request) {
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
		IconURL string `json:"iconUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.SetIconURL(profileID, req.IconURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// ClearProfileIcon removes the profile icon.
func (h *AccountUIHandler) ClearProfileIcon(w http.ResponseWriter, r *http.Request) {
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

	profile, err := h.usersService.ClearIconURL(profileID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// ServeProfileIcon serves the profile icon image file.
func (h *AccountUIHandler) ServeProfileIcon(w http.ResponseWriter, r *http.Request) {
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	iconPath, err := h.usersService.GetIconPath(profileID)
	if err != nil {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	if iconPath == "" {
		http.Error(w, "No icon set for this profile", http.StatusNotFound)
		return
	}

	// Determine content type from extension
	contentType := "image/png"
	if strings.HasSuffix(iconPath, ".jpg") || strings.HasSuffix(iconPath, ".jpeg") {
		contentType = "image/jpeg"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeFile(w, r, iconPath)
}

// SetProfilePin sets a profile's PIN.
func (h *AccountUIHandler) SetProfilePin(w http.ResponseWriter, r *http.Request) {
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
		Pin string `json:"pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if len(req.Pin) < 4 {
		http.Error(w, "PIN must be at least 4 characters", http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.SetPin(profileID, req.Pin)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// ClearProfilePin clears a profile's PIN.
func (h *AccountUIHandler) ClearProfilePin(w http.ResponseWriter, r *http.Request) {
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

	profile, err := h.usersService.ClearPin(profileID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// SetKidsProfile toggles kids profile mode.
func (h *AccountUIHandler) SetKidsProfile(w http.ResponseWriter, r *http.Request) {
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
		IsKidsProfile bool `json:"isKidsProfile"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.SetKidsProfile(profileID, req.IsKidsProfile)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if req.IsKidsProfile && h.userSettingsService != nil {
		if _, err := h.userSettingsService.ApplyKidsProfileDefaults(profileID); err != nil {
			log.Printf("[account] failed to apply kids profile defaults for %s: %v", profileID, err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// ChangePassword changes the account password.
func (h *AccountUIHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Error(w, "Account not found", http.StatusNotFound)
		return
	}

	// Verify current password
	if _, err := h.accountsService.Authenticate(account.Username, req.CurrentPassword); err != nil {
		http.Error(w, "Current password is incorrect", http.StatusUnauthorized)
		return
	}

	// Update password
	if err := h.accountsService.UpdatePassword(session.AccountID, req.NewPassword); err != nil {
		http.Error(w, "Failed to update password", http.StatusInternalServerError)
		return
	}

	// A password change invalidates every other session for the account while
	// keeping the one that performed the change.
	if h.sessionsService != nil {
		keepToken := ""
		if cookie, err := r.Cookie(sessionCookieName); err == nil {
			keepToken = cookie.Value
		}
		h.sessionsService.RevokeAllForAccountExcept(session.AccountID, keepToken)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "password changed"})
}

// GetContinueWatching returns items to continue watching for a profile.
func (h *AccountUIHandler) GetContinueWatching(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileId := extractProfileIdFromPath(r.URL.Path, "/account/api/history/", "/continue")
	if profileId == "" {
		http.Error(w, "Profile ID required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to this account
	if !h.profileBelongsToAccount(profileId, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	// Return continue watching items (placeholder - integrate with watch history service)
	items := []map[string]interface{}{}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

// SetProfileMdblist links an MDBList account to a profile.
func (h *AccountUIHandler) SetProfileMdblist(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileId := r.URL.Query().Get("profileId")
	if profileId == "" {
		http.Error(w, "Profile ID required", http.StatusBadRequest)
		return
	}

	if !h.profileBelongsToAccount(profileId, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	var req struct {
		MdblistAccountID string `json:"mdblistAccountId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if _, err := h.usersService.SetMdblistAccountID(profileId, req.MdblistAccountID); err != nil {
		http.Error(w, "Failed to link MDBList account", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// ClearProfileMdblist removes MDBList link from a profile.
func (h *AccountUIHandler) ClearProfileMdblist(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileId := r.URL.Query().Get("profileId")
	if profileId == "" {
		http.Error(w, "Profile ID required", http.StatusBadRequest)
		return
	}

	if !h.profileBelongsToAccount(profileId, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	if _, err := h.usersService.ClearMdblistAccountID(profileId); err != nil {
		http.Error(w, "Failed to unlink MDBList account", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// AddToWatchlist adds an item to a profile's watchlist.
func (h *AccountUIHandler) AddToWatchlist(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	profileId := r.URL.Path[len("/account/api/watchlist/"):]
	if profileId == "" {
		http.Error(w, "Profile ID required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to this account
	if !h.profileBelongsToAccount(profileId, session.AccountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	var req struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	// Add to watchlist (placeholder - integrate with watchlist service)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "added"})
}

// profileBelongsToAccount checks if a profile belongs to the given account.
func (h *AccountUIHandler) profileBelongsToAccount(profileId, accountId string) bool {
	profiles := h.usersService.ListForAccount(accountId)
	for _, p := range profiles {
		if p.ID == profileId {
			return true
		}
	}
	return false
}

// extractProfileIdFromPath extracts profile ID from a path like /prefix/{id}/suffix
func extractProfileIdFromPath(path, prefix, suffix string) string {
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	path = path[len(prefix):]
	if suffix != "" && strings.HasSuffix(path, suffix) {
		path = path[:len(path)-len(suffix)]
	}
	return path
}

type accountSessionKey struct{}

// contextWithSession adds session to context.
func contextWithSession(ctx context.Context, session *models.Session) context.Context {
	return context.WithValue(ctx, accountSessionKey{}, session)
}

// sessionFromContext retrieves session from context.
func sessionFromContext(ctx context.Context) *models.Session {
	if session, ok := ctx.Value(accountSessionKey{}).(*models.Session); ok {
		return session
	}
	return nil
}
