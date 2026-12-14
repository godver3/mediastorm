package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/accounts"
)

// ClearProfileIcon removes the profile icon
func (h *AdminUIHandler) ClearProfileIcon(w http.ResponseWriter, r *http.Request) {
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

	user, err := h.usersService.ClearIconURL(profileID)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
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

// UploadProfileIcon accepts a multipart form upload and sets it as the profile icon
func (h *AdminUIHandler) UploadProfileIcon(w http.ResponseWriter, r *http.Request) {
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

	// Parse multipart form with 5MB limit
	if err := r.ParseMultipartForm(5 << 20); err != nil {
		http.Error(w, "File too large or invalid form", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("icon")
	if err != nil {
		http.Error(w, "icon file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	// Read file data
	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	// Get content type from header or detect from file
	contentType := header.Header.Get("Content-Type")
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = http.DetectContentType(data)
	}

	user, err := h.usersService.SetIconFile(profileID, data, contentType)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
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

// ServeProfileIcon serves the profile icon image file
func (h *AdminUIHandler) ServeProfileIcon(w http.ResponseWriter, r *http.Request) {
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

// ============================================
// yt-dlp Cookies Upload (Experimental)
// ============================================

// ytdlpCookiesPath returns the path where the yt-dlp cookies file is stored.
func (h *AdminUIHandler) ytdlpCookiesPath() string {
	return filepath.Join(filepath.Dir(h.settingsPath), "yt-dlp-cookies.txt")
}

// GetYTDLPCookiesStatus returns whether a yt-dlp cookies file has been uploaded.
func (h *AdminUIHandler) GetYTDLPCookiesStatus(w http.ResponseWriter, r *http.Request) {
	cookiesPath := h.ytdlpCookiesPath()
	info, err := os.Stat(cookiesPath)
	exists := err == nil

	resp := map[string]interface{}{
		"uploaded": exists,
	}
	if exists {
		resp["fileName"] = "yt-dlp-cookies.txt"
		resp["fileSize"] = info.Size()
		resp["uploadedAt"] = info.ModTime()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// UploadYTDLPCookies accepts a Netscape-format cookies file for yt-dlp.
func (h *AdminUIHandler) UploadYTDLPCookies(w http.ResponseWriter, r *http.Request) {
	// Parse multipart form with 1MB limit (cookie files are small text files)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, "File too large or invalid form", http.StatusBadRequest)
		return
	}

	file, _, err := r.FormFile("cookies")
	if err != nil {
		http.Error(w, "cookies file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	// Basic validation: should be a text file, check for Netscape cookie format markers
	content := string(data)
	if !strings.Contains(content, "\t") {
		http.Error(w, "Invalid cookie file format. Expected Netscape/Mozilla cookie format (tab-separated fields).", http.StatusBadRequest)
		return
	}

	cookiesPath := h.ytdlpCookiesPath()
	if err := os.WriteFile(cookiesPath, data, 0600); err != nil {
		log.Printf("[admin] failed to save yt-dlp cookies: %v", err)
		http.Error(w, "Failed to save cookies file", http.StatusInternalServerError)
		return
	}

	log.Printf("[admin] yt-dlp cookies file uploaded (%d bytes)", len(data))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"uploaded": true,
		"fileSize": len(data),
	})
}

// DeleteYTDLPCookies removes the yt-dlp cookies file.
func (h *AdminUIHandler) DeleteYTDLPCookies(w http.ResponseWriter, r *http.Request) {
	cookiesPath := h.ytdlpCookiesPath()
	if err := os.Remove(cookiesPath); err != nil && !os.IsNotExist(err) {
		log.Printf("[admin] failed to delete yt-dlp cookies: %v", err)
		http.Error(w, "Failed to delete cookies file", http.StatusInternalServerError)
		return
	}

	log.Printf("[admin] yt-dlp cookies file deleted")

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"uploaded": false,
	})
}

// ============================================
// Account Management Handlers (Master Only)
// ============================================

// AdminAccountWithProfiles represents an account with its associated profiles for admin UI
type AdminAccountWithProfiles struct {
	ID         string        `json:"id"`
	Username   string        `json:"username"`
	IsMaster   bool          `json:"isMaster"`
	MaxStreams int           `json:"maxStreams"`
	ExpiresAt  *time.Time    `json:"expiresAt,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
	UpdatedAt  time.Time     `json:"updatedAt"`
	Profiles   []models.User `json:"profiles"`
}

// GetUserAccounts returns all user accounts with their profiles
func (h *AdminUIHandler) GetUserAccounts(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	accountsList := h.accountsService.List()
	result := make([]AdminAccountWithProfiles, 0, len(accountsList))
	for _, acc := range accountsList {
		if !isAdmin && acc.ID != accountID {
			continue
		}
		profiles := h.usersService.ListForAccount(acc.ID)
		result = append(result, AdminAccountWithProfiles{
			ID:         acc.ID,
			Username:   acc.Username,
			IsMaster:   acc.IsMaster,
			MaxStreams: acc.MaxStreams,
			ExpiresAt:  acc.ExpiresAt,
			CreatedAt:  acc.CreatedAt,
			UpdatedAt:  acc.UpdatedAt,
			Profiles:   profiles,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"accounts": result,
	})
}

// AdminCreateAccountRequest represents a request to create a new account
type AdminCreateAccountRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// CreateUserAccount creates a new user account
func (h *AdminUIHandler) CreateUserAccount(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	var req AdminCreateAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	account, err := h.accountsService.Create(req.Username, req.Password)
	if err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrUsernameExists {
			status = http.StatusConflict
		} else if err == accounts.ErrUsernameRequired || err == accounts.ErrPasswordRequired {
			status = http.StatusBadRequest
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Auto-create a default profile for the new account
	if h.usersService != nil {
		if _, err := h.usersService.CreateForAccount(account.ID, req.Username); err != nil {
			fmt.Printf("Warning: failed to auto-create profile for account %s: %v\n", account.ID, err)
		}
	}

	profiles := []models.User{}
	if h.usersService != nil {
		profiles = h.usersService.ListForAccount(account.ID)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(AdminAccountWithProfiles{
		ID:        account.ID,
		Username:  account.Username,
		IsMaster:  account.IsMaster,
		CreatedAt: account.CreatedAt,
		UpdatedAt: account.UpdatedAt,
		Profiles:  profiles,
	})
}

// DeleteUserAccount deletes an account
func (h *AdminUIHandler) DeleteUserAccount(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}

	// Revoke all sessions for this account
	if h.sessionsService != nil {
		h.sessionsService.RevokeAllForAccount(accountID)
	}

	if err := h.accountsService.Delete(accountID); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		} else if err == accounts.ErrCannotDeleteMaster || err == accounts.ErrCannotDeleteLastAcct {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// ResetPasswordRequest represents a request to reset an account's password
type ResetPasswordRequest struct {
	NewPassword string `json:"newPassword"`
}
