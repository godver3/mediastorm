package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"novastream/services/accounts"
	"novastream/services/users"
)

// ResetUserAccountPassword resets an account's password
func (h *AdminUIHandler) ResetUserAccountPassword(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}
	isAdmin, ownedAccountID, _, _ := h.getPageRoleInfo(r)
	if !isAdmin && accountID != ownedAccountID {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}

	var req ResetPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}
	if err := h.accountsService.UpdatePassword(accountID, req.NewPassword); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		} else if err == accounts.ErrPasswordRequired {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	// Revoke all sessions for this account (force re-login)
	if h.sessionsService != nil {
		h.sessionsService.RevokeAllForAccount(accountID)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "password reset"})
}

// SetAccountMaxStreams updates the max concurrent streams for an account.
func (h *AdminUIHandler) SetAccountMaxStreams(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}

	var req struct {
		MaxStreams int `json:"maxStreams"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := h.accountsService.SetMaxStreams(accountID, req.MaxStreams); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "max streams updated"})
}

// TransferAdmin moves administrator status to another account and invalidates
// sessions for both accounts so cached session roles cannot outlive the change.
func (h *AdminUIHandler) TransferAdmin(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}
	if !h.requireAdminScope(w, r) {
		return
	}

	var req struct {
		AccountID string `json:"accountId"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	_, sourceID, _, _ := h.getPageRoleInfo(r)
	targetID := strings.TrimSpace(req.AccountID)
	if targetID == "" {
		http.Error(w, "accountId is required", http.StatusBadRequest)
		return
	}
	if err := h.accountsService.TransferMaster(sourceID, targetID); err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, accounts.ErrAccountNotFound):
			status = http.StatusNotFound
		case errors.Is(err, accounts.ErrAlreadyMaster), errors.Is(err, accounts.ErrAccountExpired):
			status = http.StatusBadRequest
		case errors.Is(err, accounts.ErrMasterChanged):
			status = http.StatusForbidden
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if h.sessionsService != nil {
		h.sessionsService.RevokeAllForAccount(sourceID)
		h.sessionsService.RevokeAllForAccount(targetID)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":  "admin transferred",
		"adminId": targetID,
	})
}

// SetProfileAllowShareLinks grants or revokes a profile's permission to create
// shareable playback links. Master-only.
func (h *AdminUIHandler) SetProfileAllowShareLinks(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	var req struct {
		AllowShareLinks bool `json:"allowShareLinks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if _, err := h.usersService.SetAllowShareLinks(profileID, req.AllowShareLinks); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "share permission updated"})
}

// SetProfileActivityPrivacy updates a profile's privacy choice for shared
// server activity shelves.
func (h *AdminUIHandler) SetProfileActivityPrivacy(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}
	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req struct {
		ActivityPrivacy string `json:"activityPrivacy"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.SetActivityPrivacy(profileID, req.ActivityPrivacy)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, users.ErrActivityPrivacy) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// RenameAccountRequest represents a request to rename an account
type RenameAccountRequest struct {
	Username string `json:"username"`
}

// RenameUserAccount changes an account's username
func (h *AdminUIHandler) RenameUserAccount(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}
	isAdmin, ownedAccountID, _, _ := h.getPageRoleInfo(r)
	if !isAdmin && accountID != ownedAccountID {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}

	var req RenameAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := h.accountsService.Rename(accountID, req.Username); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		} else if err == accounts.ErrUsernameRequired {
			status = http.StatusBadRequest
		} else if err == accounts.ErrUsernameExists {
			status = http.StatusConflict
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Get the updated account
	account, _ := h.accountsService.Get(accountID)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id":       account.ID,
		"username": account.Username,
		"isMaster": account.IsMaster,
	})
}

// AdminReassignProfileRequest represents a request to reassign a profile to a different account
type AdminReassignProfileRequest struct {
	AccountID string `json:"accountId"`
}

// ReassignProfile moves a profile to a different account
func (h *AdminUIHandler) ReassignProfile(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.usersService == nil || h.accountsService == nil {
		http.Error(w, "Services not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	var req AdminReassignProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Verify target account exists
	if _, ok := h.accountsService.Get(req.AccountID); !ok {
		http.Error(w, "Target account not found", http.StatusNotFound)
		return
	}

	profile, err := h.usersService.Reassign(profileID, req.AccountID)
	if err != nil {
		status := http.StatusInternalServerError
		if err == users.ErrUserNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// HasDefaultPassword returns whether the master account has the default password
func (h *AdminUIHandler) HasDefaultPassword(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.accountsService == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"hasDefaultPassword": false})
		return
	}

	hasDefault := h.accountsService.HasDefaultPassword()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"hasDefaultPassword": hasDefault})
}

// InvitationResponse represents an invitation in API responses
type InvitationResponse struct {
	ID                    string     `json:"id"`
	Token                 string     `json:"token"`
	URL                   string     `json:"url"`
	ExpiresAt             time.Time  `json:"expiresAt"`
	AccountExpiresInHours int        `json:"accountExpiresInHours"`
	RemoteAccessInviteID  string     `json:"remoteAccessInviteId,omitempty"`
	ConnectionCode        string     `json:"connectionCode,omitempty"`
	UsedAt                *time.Time `json:"usedAt,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
}

// CreateInvitationRequest represents a request to create an invitation
type CreateInvitationRequest struct {
	ExpiresInHours           int    `json:"expiresInHours"`
	AccountExpiresInHours    int    `json:"accountExpiresInHours"` // 0 = permanent
	CreateConnectionInvite   bool   `json:"createConnectionInvite"`
	ConnectionInvitePeerName string `json:"connectionInvitePeerName"`
}

// ListInvitations returns all invitations
func (h *AdminUIHandler) ListInvitations(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	invs := h.invitationsService.List()
	result := make([]InvitationResponse, len(invs))

	// Build base URL from request
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	if fwdProto := r.Header.Get("X-Forwarded-Proto"); fwdProto != "" {
		scheme = fwdProto
	}
	host := r.Host
	if fwdHost := r.Header.Get("X-Forwarded-Host"); fwdHost != "" {
		host = fwdHost
	}
	baseURL := fmt.Sprintf("%s://%s", scheme, host)

	for i, inv := range invs {
		result[i] = InvitationResponse{
			ID:                    inv.ID,
			Token:                 inv.Token,
			URL:                   fmt.Sprintf("%s/register?token=%s", baseURL, inv.Token),
			ExpiresAt:             inv.ExpiresAt,
			AccountExpiresInHours: inv.AccountExpiresInHours,
			RemoteAccessInviteID:  inv.RemoteAccessInviteID,
			ConnectionCode:        inv.ConnectionCode,
			UsedAt:                inv.UsedAt,
			CreatedAt:             inv.CreatedAt,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"invitations": result,
	})
}
