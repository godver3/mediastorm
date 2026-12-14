package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"novastream/config"

	"novastream/services/trakt"
)

// --- Trakt Integration Handlers ---

// ensureValidTraktToken checks if the Trakt access token is valid and refreshes it if needed.
// Returns the valid access token or an error. Also updates client credentials.
func (h *AdminUIHandler) ensureValidTraktToken() (string, error) {
	settings, err := h.configManager.Load()
	if err != nil {
		return "", fmt.Errorf("failed to load settings: %w", err)
	}

	if settings.Trakt.AccessToken == "" {
		return "", fmt.Errorf("not connected to Trakt")
	}

	// Always update client with current credentials
	h.traktClient.UpdateCredentials(settings.Trakt.ClientID, settings.Trakt.ClientSecret)

	// Check if token is expired or will expire within 1 hour
	if settings.Trakt.ExpiresAt > 0 {
		expiresIn := settings.Trakt.ExpiresAt - time.Now().Unix()
		if expiresIn < 3600 { // Less than 1 hour remaining
			// Need to refresh the token
			if settings.Trakt.RefreshToken == "" {
				return "", fmt.Errorf("token expired and no refresh token available")
			}

			token, err := h.traktClient.RefreshAccessToken(settings.Trakt.RefreshToken)
			if err != nil {
				return "", fmt.Errorf("failed to refresh token: %w", err)
			}

			// Update settings with new tokens
			if err := h.configManager.Update(func(cur *config.Settings) error {
				cur.Trakt.AccessToken = token.AccessToken
				cur.Trakt.RefreshToken = token.RefreshToken
				cur.Trakt.ExpiresAt = token.CreatedAt + int64(token.ExpiresIn)
				return nil
			}); err != nil {
				return "", fmt.Errorf("failed to save refreshed token: %w", err)
			}

			return token.AccessToken, nil
		}
	}

	return settings.Trakt.AccessToken, nil
}

// TraktGetStatus returns the current Trakt connection status
func (h *AdminUIHandler) TraktGetStatus(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
		return
	}

	response := map[string]interface{}{
		"hasCredentials":    settings.Trakt.ClientID != "",
		"connected":         settings.Trakt.AccessToken != "",
		"username":          settings.Trakt.Username,
		"scrobblingEnabled": settings.Trakt.ScrobblingEnabled,
	}

	// Check if token is expired
	if settings.Trakt.AccessToken != "" && settings.Trakt.ExpiresAt > 0 {
		response["expiresAt"] = settings.Trakt.ExpiresAt
		response["expired"] = time.Now().Unix() > settings.Trakt.ExpiresAt
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// TraktSaveCredentials saves Trakt API credentials to settings
func (h *AdminUIHandler) TraktSaveCredentials(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Trakt.ClientID = req.ClientID
		settings.Trakt.ClientSecret = req.ClientSecret

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	// Update the trakt client with new credentials
	h.traktClient.UpdateCredentials(req.ClientID, req.ClientSecret)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// TraktStartAuth initiates the Trakt device code OAuth flow
func (h *AdminUIHandler) TraktStartAuth(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
		return
	}

	if settings.Trakt.ClientID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Trakt credentials not configured. Please save your Client ID first.",
		})
		return
	}

	// Update client with current credentials
	h.traktClient.UpdateCredentials(settings.Trakt.ClientID, settings.Trakt.ClientSecret)

	deviceCode, err := h.traktClient.GetDeviceCode()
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
		"deviceCode":      deviceCode.DeviceCode,
		"userCode":        deviceCode.UserCode,
		"verificationUrl": deviceCode.VerificationURL,
		"expiresIn":       deviceCode.ExpiresIn,
		"interval":        deviceCode.Interval,
	})
}

// TraktCheckAuth polls for Trakt OAuth token
func (h *AdminUIHandler) TraktCheckAuth(w http.ResponseWriter, r *http.Request) {
	// Get device code from URL path
	path := r.URL.Path
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Device code required",
		})
		return
	}

	deviceCode := parts[len(parts)-1]
	if deviceCode == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Device code required",
		})
		return
	}

	token, err := h.traktClient.PollForToken(deviceCode)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if token == nil {
		// Still pending
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authenticated": false,
			"pending":       true,
		})
		return
	}

	// Get user profile
	profile, profileErr := h.traktClient.GetUserProfile(token.AccessToken)

	// Token received, save to settings
	var username string
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.Trakt.AccessToken = token.AccessToken
		settings.Trakt.RefreshToken = token.RefreshToken
		settings.Trakt.ExpiresAt = token.CreatedAt + int64(token.ExpiresIn)
		if profileErr == nil && profile != nil {
			settings.Trakt.Username = profile.Username
		}
		username = settings.Trakt.Username

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save token: " + err.Error(),
		})
	}) {
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"authenticated": true,
		"username":      username,
	})
}

// TraktDisconnect removes Trakt OAuth tokens from settings
func (h *AdminUIHandler) TraktDisconnect(w http.ResponseWriter, r *http.Request) {
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Trakt.AccessToken = ""
		settings.Trakt.RefreshToken = ""
		settings.Trakt.ExpiresAt = 0
		settings.Trakt.Username = ""

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// TraktSetScrobbling enables or disables Trakt scrobbling
func (h *AdminUIHandler) TraktSetScrobbling(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Trakt.ScrobblingEnabled = req.Enabled

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":           true,
		"scrobblingEnabled": req.Enabled,
	})
}

// TraktGetWatchlist retrieves the user's Trakt watchlist
func (h *AdminUIHandler) TraktGetWatchlist(w http.ResponseWriter, r *http.Request) {
	accessToken, err := h.ensureValidTraktToken()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	items, err := h.traktClient.GetAllWatchlist(accessToken)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	// Convert to normalized format
	normalizedItems := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		normalized := map[string]interface{}{
			"type":     trakt.NormalizeMediaType(item.Type),
			"listedAt": item.ListedAt,
		}

		if item.Movie != nil {
			normalized["title"] = item.Movie.Title
			normalized["year"] = item.Movie.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Movie.IDs)
		} else if item.Show != nil {
			normalized["title"] = item.Show.Title
			normalized["year"] = item.Show.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Show.IDs)
		}

		normalizedItems = append(normalizedItems, normalized)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items": normalizedItems,
		"count": len(normalizedItems),
	})
}
