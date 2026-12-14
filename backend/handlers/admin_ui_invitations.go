package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/services/accounts"
	"novastream/services/invitations"
	"novastream/services/remoteaccess"
)

// CreateInvitation creates a new invitation link
func (h *AdminUIHandler) CreateInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	session := h.getSession(r)
	if session == nil {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	var req CreateInvitationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Default to 7 days if not specified
		req.ExpiresInHours = 168
	}

	if req.ExpiresInHours <= 0 {
		req.ExpiresInHours = 168 // 7 days
	}

	expiresIn := time.Duration(req.ExpiresInHours) * time.Hour
	opts := invitations.CreateOptions{AccountExpiresInHours: req.AccountExpiresInHours}
	if req.CreateConnectionInvite {
		if h.remoteAccessService == nil {
			http.Error(w, "Remote access service not available", http.StatusInternalServerError)
			return
		}
		peerName := strings.TrimSpace(req.ConnectionInvitePeerName)
		if peerName == "" {
			peerName = "Invited account"
		}
		remoteInv, err := h.remoteAccessService.CreateInvite(r.Context(), session.AccountID, remoteaccess.CreateInviteRequest{
			PeerName:  peerName,
			ExpiresIn: expiresIn,
		})
		if err != nil {
			http.Error(w, "Failed to create connection invitation: "+err.Error(), http.StatusInternalServerError)
			return
		}
		opts.RemoteAccessInviteID = remoteInv.ID
		opts.ConnectionCode = remoteInv.ConnectionCode
	}
	inv, err := h.invitationsService.CreateWithOptions(session.AccountID, expiresIn, opts)
	if err != nil {
		http.Error(w, "Failed to create invitation", http.StatusInternalServerError)
		return
	}

	// Build URL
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

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(InvitationResponse{
		ID:                    inv.ID,
		Token:                 inv.Token,
		URL:                   fmt.Sprintf("%s/register?token=%s", baseURL, inv.Token),
		ExpiresAt:             inv.ExpiresAt,
		AccountExpiresInHours: inv.AccountExpiresInHours,
		RemoteAccessInviteID:  inv.RemoteAccessInviteID,
		ConnectionCode:        inv.ConnectionCode,
		CreatedAt:             inv.CreatedAt,
	})
}

// DeleteInvitation deletes an invitation
func (h *AdminUIHandler) DeleteInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	invitationID := r.URL.Query().Get("invitationId")
	if invitationID == "" {
		http.Error(w, "invitationId parameter required", http.StatusBadRequest)
		return
	}

	inv, err := h.invitationsService.Get(invitationID)
	if err != nil && err != invitations.ErrInvitationNotFound {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if err := h.invitationsService.Delete(invitationID); err != nil {
		status := http.StatusInternalServerError
		if err == invitations.ErrInvitationNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if inv.RemoteAccessInviteID != "" && inv.UsedAt == nil && h.remoteAccessService != nil {
		if err := h.remoteAccessService.RevokeInvite(r.Context(), inv.RemoteAccessInviteID); err != nil {
			log.Printf("[admin] failed to revoke paired remote access invite %s for invitation %s: %v", inv.RemoteAccessInviteID, inv.ID, err)
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// ValidateInvitation checks if an invitation token is valid (public endpoint)
func (h *AdminUIHandler) ValidateInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	token := r.URL.Query().Get("token")
	if token == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": false, "error": "token parameter required"})
		return
	}

	err := h.invitationsService.Validate(token)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": false, "error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	inv, err := h.invitationsService.GetByToken(token)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": true})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"valid":          true,
		"connectionCode": inv.ConnectionCode,
	})
}

// RegisterWithInvitationRequest represents a request to register using an invitation
type RegisterWithInvitationRequest struct {
	Token           string `json:"token"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	ConfirmPassword string `json:"confirmPassword"`
}

// RegisterWithInvitation creates a new account using an invitation token (public endpoint)
func (h *AdminUIHandler) RegisterWithInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil || h.accountsService == nil {
		http.Error(w, "Services not available", http.StatusInternalServerError)
		return
	}

	var req RegisterWithInvitationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Invalid request body"})
		return
	}

	// Validate passwords match
	if req.Password != req.ConfirmPassword {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Passwords do not match"})
		return
	}

	// Validate the invitation token
	if err := h.invitationsService.Validate(req.Token); err != nil {
		status := http.StatusBadRequest
		if err == invitations.ErrInvitationNotFound {
			status = http.StatusNotFound
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Retrieve the invitation to check account expiry settings
	inv, err := h.invitationsService.GetByToken(req.Token)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to retrieve invitation"})
		return
	}

	// Create the account (with optional expiry)
	var expiresAt *time.Time
	if inv.AccountExpiresInHours > 0 {
		t := time.Now().UTC().Add(time.Duration(inv.AccountExpiresInHours) * time.Hour)
		expiresAt = &t
	}
	account, err := h.accountsService.CreateWithExpiry(req.Username, req.Password, expiresAt)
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

	// Mark the invitation as used
	if err := h.invitationsService.MarkUsed(req.Token, account.ID); err != nil {
		// Log the error but don't fail - account was already created
		fmt.Printf("Warning: failed to mark invitation as used: %v\n", err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":        true,
		"message":        "Account created successfully. You can now log in.",
		"connectionCode": inv.ConnectionCode,
	})
}

// ClearMetadataCache clears all cached metadata files
func (h *AdminUIHandler) ClearMetadataCache(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	if err := h.metadataService.ClearCache(); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	log.Printf("[admin] metadata cache cleared by user request")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Metadata cache cleared"})
}

type clearDatabaseDataRequest struct {
	Dataset      string `json:"dataset"`
	Confirmation string `json:"confirmation"`
}

var databaseDeletionConfirmations = map[string]string{
	"watch_history":     "DELETE WATCH HISTORY",
	"playback_progress": "DELETE PLAYBACK PROGRESS",
	"watchlists":        "DELETE WATCHLISTS",
}

// ClearDatabaseData permanently removes one supported category of profile
// data. Route-level master authentication and server-side typed confirmation
// protect this destructive operation.
func (h *AdminUIHandler) ClearDatabaseData(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.databaseMaintenance == nil {
		jsonError(w, "database maintenance is not available", http.StatusServiceUnavailable)
		return
	}

	var req clearDatabaseDataRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	requiredConfirmation, ok := databaseDeletionConfirmations[req.Dataset]
	if !ok {
		jsonError(w, "unsupported database dataset", http.StatusBadRequest)
		return
	}
	if req.Confirmation != requiredConfirmation {
		jsonError(w, "confirmation text does not match", http.StatusBadRequest)
		return
	}

	var (
		deleted int
		err     error
	)
	switch req.Dataset {
	case "watch_history":
		deleted, err = h.databaseMaintenance.ClearWatchHistory()
	case "playback_progress":
		deleted, err = h.databaseMaintenance.ClearPlaybackProgress()
	case "watchlists":
		deleted, err = h.databaseMaintenance.ClearWatchlists()
	}
	if err != nil {
		log.Printf("[admin] failed to clear database dataset %s: %v", req.Dataset, err)
		jsonError(w, "failed to delete database data", http.StatusInternalServerError)
		return
	}

	log.Printf("[admin] permanently deleted database dataset %s (%d entries)", req.Dataset, deleted)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"dataset": req.Dataset,
		"deleted": deleted,
	})
}

// GetCacheManagerStatus returns the current status of the background metadata cache manager.
func (h *AdminUIHandler) GetCacheManagerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	json.NewEncoder(w).Encode(h.metadataService.GetCacheManagerStatus())
}

// RefreshTrendingCache triggers an immediate refresh of the trending metadata cache.
func (h *AdminUIHandler) RefreshTrendingCache(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	h.metadataService.RefreshTrendingCache()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Refresh started"})
}

// GetTopTenWorkerStatus returns the current status of the background API top ten worker.
func (h *AdminUIHandler) GetTopTenWorkerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	json.NewEncoder(w).Encode(h.metadataService.GetTopTenWorkerStatus())
}

// RefreshTopTenWorker triggers an immediate refresh of the cached API top ten data.
func (h *AdminUIHandler) RefreshTopTenWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	h.metadataService.TriggerTopTenRefresh()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Refresh started"})
}

// GetCalendarWorkerStatus returns the current status of the calendar background worker.
func (h *AdminUIHandler) GetCalendarWorkerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.calendarService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "calendar service not available"})
		return
	}
	json.NewEncoder(w).Encode(h.calendarService.GetStatus())
}

// RefreshCalendar triggers an immediate refresh of the calendar data.
func (h *AdminUIHandler) RefreshCalendar(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.calendarService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "calendar service not available"})
		return
	}
	h.calendarService.Refresh()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Calendar refresh started"})
}
