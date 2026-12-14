package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"novastream/config"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"novastream/services/simkl"
)

// GetSimklAccounts returns all configured Simkl accounts.
func (h *AdminUIHandler) GetSimklAccounts(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	type simklAccountResponse struct {
		ID             string   `json:"id"`
		Name           string   `json:"name"`
		ClientID       string   `json:"clientId"`
		Username       string   `json:"username,omitempty"`
		Connected      bool     `json:"connected"`
		LinkedProfiles []string `json:"linkedProfiles,omitempty"`
	}
	resp := make([]simklAccountResponse, 0, len(settings.Simkl.Accounts))
	for _, account := range settings.Simkl.Accounts {
		users := h.usersService.GetUsersBySimklAccountID(account.ID)
		if !h.canAccessOwnedIntegration(r, account.OwnerAccountID, users) {
			continue
		}
		linkedProfiles := make([]string, 0, len(users))
		for _, user := range users {
			linkedProfiles = append(linkedProfiles, user.ID)
		}
		resp = append(resp, simklAccountResponse{
			ID:             account.ID,
			Name:           account.Name,
			ClientID:       account.ClientID,
			Username:       account.Username,
			Connected:      account.AccessToken != "",
			LinkedProfiles: linkedProfiles,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// CreateSimklAccount adds a new Simkl account.
func (h *AdminUIHandler) CreateSimklAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string `json:"name"`
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
		AccessToken  string `json:"accessToken"`
		Username     string `json:"username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	if req.ClientID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Client ID is required"})
		return
	}

	account := config.SimklAccount{
		ID:           uuid.New().String(),
		Name:         req.Name,
		ClientID:     req.ClientID,
		ClientSecret: req.ClientSecret,
		AccessToken:  req.AccessToken,
		Username:     req.Username,
	}
	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		account.OwnerAccountID = accountID
	}
	if account.Name == "" {
		account.Name = "Simkl Account"
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.Simkl.Accounts = append(settings.Simkl.Accounts, account)
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(account)
}

// DeleteSimklAccount removes a Simkl account.
func (h *AdminUIHandler) DeleteSimklAccount(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		account := settings.Simkl.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		settings.Simkl.RemoveAccount(accountID)
		for _, user := range h.usersService.GetUsersBySimklAccountID(accountID) {
			_, _ = h.usersService.ClearSimklAccountID(user.ID)
		}
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// UpdateSimklAccount updates a Simkl account's settings.
func (h *AdminUIHandler) UpdateSimklAccount(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	var req struct {
		Name         *string `json:"name,omitempty"`
		ClientID     *string `json:"clientId,omitempty"`
		ClientSecret *string `json:"clientSecret,omitempty"`
		AccessToken  *string `json:"accessToken,omitempty"`
		Username     *string `json:"username,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	var account *config.SimklAccount
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		account = settings.Simkl.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		if req.Name != nil {
			account.Name = *req.Name
		}
		if req.ClientID != nil {
			account.ClientID = *req.ClientID
		}
		if req.ClientSecret != nil {
			account.ClientSecret = *req.ClientSecret
		}
		if req.AccessToken != nil {
			account.AccessToken = *req.AccessToken
		}
		if req.Username != nil {
			account.Username = *req.Username
		}
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(account)
}

// StartSimklAuth starts the Simkl PIN/device authorization flow.
func (h *AdminUIHandler) StartSimklAuth(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	account := settings.Simkl.GetAccountByID(accountID)
	if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
		http.Error(w, "Account not found", http.StatusNotFound)
		return
	}
	if account.ClientID == "" {
		http.Error(w, "Client ID not configured", http.StatusBadRequest)
		return
	}

	start, err := simkl.NewClient().StartAccountAuth(account.ID, account.ClientID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"userCode":        start.UserCode,
		"verificationUrl": start.VerificationURL,
		"expiresIn":       start.ExpiresIn,
		"interval":        start.Interval,
		"authVersion":     start.Version,
	})
}

// CheckSimklAuth polls the Simkl PIN/device flow until the account is authorized.
func (h *AdminUIHandler) CheckSimklAuth(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	userCode := strings.TrimSpace(mux.Vars(r)["userCode"])
	if userCode == "" {
		http.Error(w, "User code is required", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	account := settings.Simkl.GetAccountByID(accountID)
	if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
		http.Error(w, "Account not found", http.StatusNotFound)
		return
	}
	if account.ClientID == "" {
		http.Error(w, "Client ID not configured", http.StatusBadRequest)
		return
	}

	result, err := simkl.NewClient().CheckAccountAuth(account.ID, account.ClientID, userCode)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !result.Done {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"authenticated": false})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		if fresh := settings.Simkl.GetAccountByID(accountID); fresh != nil {
			account = fresh
		}
		account.AccessToken = result.AccessToken
		account.RefreshToken = result.RefreshToken
		account.ExpiresAt = result.ExpiresAt
		account.AuthVersion = ""
		if result.Version == simkl.AuthVersionV2 {
			account.AuthVersion = simkl.AuthVersionV2
		}
		if result.UserID != "" {
			account.Username = result.UserID
		}
		settings.Simkl.UpdateAccount(*account)
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"authenticated": true})
}

// DisconnectSimklAccount clears the stored Simkl access token.
func (h *AdminUIHandler) DisconnectSimklAccount(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	account := settings.Simkl.GetAccountByID(accountID)
	if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
		http.Error(w, "Account not found", http.StatusNotFound)
		return
	}
	if account.AuthVersion == simkl.AuthVersionV2 {
		if err := simkl.NewClient().RevokeToken(account.ClientID, account.RefreshToken); err != nil {
			log.Printf("[simkl] revoke on disconnect failed for %s: %v", account.ID, err)
		}
	}
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		if fresh := settings.Simkl.GetAccountByID(accountID); fresh != nil {
			account = fresh
		}
		account.AccessToken = ""
		account.RefreshToken = ""
		account.ExpiresAt = 0
		account.AuthVersion = ""
		account.Username = ""
		settings.Simkl.UpdateAccount(*account)
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "connected": false})
}

// TestLiveTVRequest represents a request to test a Live TV connection
type TestLiveTVRequest struct {
	Mode                string `json:"mode"`
	PlaylistURL         string `json:"playlistUrl"`
	HDHomeRunHost       string `json:"hdhomerunHost,omitempty"`
	ManifestURL         string `json:"manifestUrl"`
	ProxyURL            string `json:"proxyUrl"`
	XtreamHost          string `json:"xtreamHost"`
	XtreamUsername      string `json:"xtreamUsername"`
	XtreamPassword      string `json:"xtreamPassword"`
	StalkerPortalURL    string `json:"stalkerPortalUrl"`
	StalkerMAC          string `json:"stalkerMac"`
	StalkerSerialNumber string `json:"stalkerSerialNumber"`
	StalkerDeviceID     string `json:"stalkerDeviceId"`
	StalkerDeviceID2    string `json:"stalkerDeviceId2"`
	StalkerSignature    string `json:"stalkerSignature"`
	StalkerModel        string `json:"stalkerModel"`
}
