package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"

	"novastream/services/debrid"
)

// TestDebridProvider tests a debrid provider by checking their API
func (h *AdminUIHandler) TestDebridProvider(w http.ResponseWriter, r *http.Request) {
	var req TestDebridProviderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.APIKey == "" {
		http.Error(w, "API Key is required", http.StatusBadRequest)
		return
	}

	// Every test request goes through the provider's proxy when enabled, so
	// the test proves the proxied path and never leaks the server IP.
	providerSettings := req.providerSettings()
	client, err := debrid.NewProviderHTTPClient(providerSettings, 15*time.Second)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	providerClient := func() (interface {
		GetAccountInfo(ctx context.Context) (*debrid.AccountInfo, error)
	}, error) {
		p, err := debrid.NewProviderFromSettings(providerSettings)
		if err != nil {
			return nil, err
		}
		infoClient, ok := p.(interface {
			GetAccountInfo(ctx context.Context) (*debrid.AccountInfo, error)
		})
		if !ok {
			return nil, fmt.Errorf("provider %q has no account info", providerSettings.Provider)
		}
		return infoClient, nil
	}

	switch strings.ToLower(req.Provider) {
	case "realdebrid":
		// Test Real-Debrid by getting user info
		apiReq, err := http.NewRequest(http.MethodGet, "https://api.real-debrid.com/rest/1.0/user", nil)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to create request: %v", err),
			})
			return
		}
		apiReq.Header.Set("Authorization", fmt.Sprintf("Bearer %s", req.APIKey))
		apiReq.Header.Set("User-Agent", "mediastorm/1.0")
		apiReq.Header.Set("Accept", "application/json")

		resp, err := apiusage.Do(client, "Real-Debrid", "Credential validation", apiReq)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid API key",
			})
			return
		}

		if resp.StatusCode >= 400 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))),
			})
			return
		}

		var user struct {
			Username string `json:"username"`
			Email    string `json:"email"`
			Type     string `json:"type"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "Real-Debrid API is reachable",
			})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", user.Username, user.Type),
		})

	case "torbox":
		// Test Torbox by getting user info
		apiReq, err := http.NewRequest(http.MethodGet, "https://api.torbox.app/v1/api/user/me", nil)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to create request: %v", err),
			})
			return
		}
		apiReq.Header.Set("Authorization", fmt.Sprintf("Bearer %s", req.APIKey))

		resp, err := apiusage.Do(client, "TorBox", "Credential validation", apiReq)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, 2048))
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to read response: %v", err),
			})
			return
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			errorMessage := "Invalid API key"
			if strings.Contains(strings.ToLower(string(body)), "error code: 1010") {
				errorMessage = "TorBox request blocked by Cloudflare (error code 1010)"
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   errorMessage,
			})
			return
		}

		var result struct {
			Success bool `json:"success"`
			Data    struct {
				Email string `json:"email"`
				Plan  int    `json:"plan"`
			} `json:"data"`
			Detail string `json:"detail"`
		}
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&result); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "TorBox API is reachable",
			})
			return
		}

		if !result.Success {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   result.Detail,
			})
			return
		}

		planNames := map[int]string{0: "Free", 1: "Essential", 2: "Pro", 3: "Standard"}
		planName := planNames[result.Data.Plan]
		if planName == "" {
			planName = fmt.Sprintf("Plan %d", result.Data.Plan)
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", result.Data.Email, planName),
		})

	case "debridlink":
		infoClient, err := providerClient()
		var info *debrid.AccountInfo
		if err == nil {
			info, err = infoClient.GetAccountInfo(r.Context())
		}
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": fmt.Sprintf("Connected as %s (premium: %t)", info.Username, info.PremiumActive)})

	case "alldebrid":
		// Test AllDebrid by getting user info
		apiReq, err := http.NewRequest(http.MethodGet, "https://api.alldebrid.com/v4/user?agent=mediastorm", nil)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to create request: %v", err),
			})
			return
		}
		apiReq.Header.Set("Authorization", fmt.Sprintf("Bearer %s", req.APIKey))

		resp, err := apiusage.Do(client, "AllDebrid", "Credential validation", apiReq)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid API key",
			})
			return
		}

		var adResult struct {
			Status string `json:"status"`
			Data   struct {
				User struct {
					Username  string `json:"username"`
					Email     string `json:"email"`
					IsPremium bool   `json:"isPremium"`
				} `json:"user"`
			} `json:"data"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&adResult); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "AllDebrid API is reachable",
			})
			return
		}

		if adResult.Status != "success" {
			errMsg := "Unknown error"
			if adResult.Error != nil {
				errMsg = adResult.Error.Message
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   errMsg,
			})
			return
		}

		accountType := "Free"
		if adResult.Data.User.IsPremium {
			accountType = "Premium"
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", adResult.Data.User.Username, accountType),
		})

	case "premiumize":
		infoClient, err := providerClient()
		var info *debrid.AccountInfo
		if err == nil {
			info, err = infoClient.GetAccountInfo(r.Context())
		}
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   err.Error(),
			})
			return
		}

		accountType := "Free"
		if info.PremiumActive {
			accountType = "Premium"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as customer %s (%s)", info.Username, accountType),
		})

	case "torrin":
		infoClient, err := providerClient()
		var info *debrid.AccountInfo
		if err == nil {
			info, err = infoClient.GetAccountInfo(r.Context())
		}
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   err.Error(),
			})
			return
		}

		accountType := "Free"
		if info.PremiumActive {
			accountType = "Premium"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", info.Username, accountType),
		})

	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Unknown provider: %s", req.Provider),
		})
	}
}

// ToolsPage serves the tools page
func (h *AdminUIHandler) ToolsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	usersList := h.getScopedUsers(isAdmin, accountID)

	currentPath := basePath + "/tools"
	if strings.HasSuffix(r.URL.Path, "/tasks") {
		currentPath = basePath + "/tasks"
	} else if strings.HasSuffix(r.URL.Path, "/integrations") {
		currentPath = basePath + "/integrations"
	}

	data := AdminPageData{
		CurrentPath:    currentPath,
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.toolsTemplate == nil {
		http.Error(w, "Tools template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.toolsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Tools template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}
