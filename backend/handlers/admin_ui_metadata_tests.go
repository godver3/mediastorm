package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"novastream/internal/urlredact"
)

func buildAIValidationRequest(provider, apiKey, baseURL string) (string, *http.Request, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	providerName := "AI"
	endpoint := ""
	headers := map[string]string{}

	switch provider {
	case "openai":
		providerName = "OpenAI"
		if baseURL == "" {
			baseURL = "https://api.openai.com/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	case "anthropic":
		providerName = "Anthropic"
		if baseURL == "" {
			baseURL = "https://api.anthropic.com/v1"
		}
		endpoint = baseURL + "/models"
		headers["x-api-key"] = apiKey
		headers["anthropic-version"] = "2023-06-01"
	case "openrouter":
		providerName = "OpenRouter"
		if baseURL == "" {
			baseURL = "https://openrouter.ai/api/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	case "nanogpt":
		providerName = "NanoGPT"
		if baseURL == "" {
			baseURL = "https://nano-gpt.com/api/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	case "linkapi":
		providerName = "LinkAPI"
		if baseURL == "" {
			baseURL = "https://api.linkapi.org/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	default:
		providerName = "Gemini"
		endpoint = "https://generativelanguage.googleapis.com/v1beta/models?key=" + apiKey
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return providerName, nil, fmt.Errorf("invalid AI server URL")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return providerName, req, nil
}

// TestMetadata tests metadata provider API keys by making lightweight validation requests
func (h *AdminUIHandler) TestMetadata(w http.ResponseWriter, r *http.Request) {
	var req TestMetadataRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	if req.AIApiKey == "" && req.GeminiApiKey != "" && normalizeAdminAIProvider(req.AIProvider) == "gemini" {
		req.AIProvider = "gemini"
		req.AIApiKey = req.GeminiApiKey
	}

	if req.TVDBApiKey == "" && req.TMDBApiKey == "" && req.AIApiKey == "" && normalizeAdminAIProvider(req.AIProvider) != "ollama" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "No API keys configured",
		})
		return
	}

	type providerResult struct {
		Provider string `json:"provider"`
		Success  bool   `json:"success"`
		Message  string `json:"message,omitempty"`
		Error    string `json:"error,omitempty"`
	}

	var results []providerResult
	allSuccess := true
	client := &http.Client{Timeout: 10 * time.Second}

	// Test TVDB API key
	if req.TVDBApiKey != "" {
		body, _ := json.Marshal(map[string]string{"apikey": req.TVDBApiKey})
		tvdbReq, _ := http.NewRequest(http.MethodPost, "https://api4.thetvdb.com/v4/login", bytes.NewReader(body))
		tvdbReq.Header.Set("Content-Type", "application/json")
		resp, err := apiusage.Do(client, "TVDB", "Credential validation", tvdbReq)
		if err != nil {
			results = append(results, providerResult{Provider: "TVDB", Success: false, Error: err.Error()})
			allSuccess = false
		} else {
			resp.Body.Close()
			if resp.StatusCode < 300 {
				results = append(results, providerResult{Provider: "TVDB", Success: true, Message: "Valid"})
			} else {
				results = append(results, providerResult{Provider: "TVDB", Success: false, Error: fmt.Sprintf("Authentication failed (%s)", resp.Status)})
				allSuccess = false
			}
		}
	} else {
		results = append(results, providerResult{Provider: "TVDB", Success: true, Message: "Not configured"})
	}

	// Test TMDB API key
	if req.TMDBApiKey != "" {
		tmdbReq, _ := http.NewRequest(http.MethodGet, "https://api.themoviedb.org/3/configuration?api_key="+req.TMDBApiKey, nil)
		resp, err := apiusage.Do(client, "TMDB", "Credential validation", tmdbReq)
		if err != nil {
			results = append(results, providerResult{Provider: "TMDB", Success: false, Error: urlredact.Error(err).Error()})
			allSuccess = false
		} else {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				results = append(results, providerResult{Provider: "TMDB", Success: true, Message: "Valid"})
			} else {
				results = append(results, providerResult{Provider: "TMDB", Success: false, Error: fmt.Sprintf("Authentication failed (%s)", resp.Status)})
				allSuccess = false
			}
		}
	} else {
		results = append(results, providerResult{Provider: "TMDB", Success: true, Message: "Not configured"})
	}

	// Ollama uses model availability rather than an API-key requirement.
	if normalizeAdminAIProvider(req.AIProvider) == "ollama" {
		err := validateOllama(r.Context(), client, req.AIBaseURL, req.AIModel, req.AIApiKey)
		result := providerResult{Provider: "Ollama", Success: err == nil, Message: "Server reachable; model available"}
		if err != nil {
			result.Error = err.Error()
			allSuccess = false
		}
		results = append(results, result)
	} else if req.AIApiKey != "" {
		aiProvider := normalizeAdminAIProvider(req.AIProvider)
		providerName, aiReq, err := buildAIValidationRequest(aiProvider, req.AIApiKey, req.AIBaseURL)
		var resp *http.Response
		if err == nil {
			resp, err = apiusage.Do(client, providerName, "Credential validation", aiReq.WithContext(r.Context()))
		}
		if err != nil {
			results = append(results, providerResult{Provider: providerName, Success: false, Error: urlredact.Error(err).Error()})
			allSuccess = false
		} else {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				results = append(results, providerResult{Provider: providerName, Success: true, Message: "Valid"})
			} else {
				results = append(results, providerResult{Provider: providerName, Success: false, Error: fmt.Sprintf("Authentication failed (%s)", resp.Status)})
				allSuccess = false
			}
		}
	} else {
		results = append(results, providerResult{Provider: "AI", Success: true, Message: "Not configured"})
	}

	// Build summary message
	var parts []string
	for _, r := range results {
		if r.Success {
			if r.Message == "Not configured" {
				parts = append(parts, r.Provider+": Not configured")
			} else {
				parts = append(parts, r.Provider+": OK")
			}
		} else {
			parts = append(parts, r.Provider+": "+r.Error)
		}
	}
	summary := strings.Join(parts, ", ")

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": allSuccess,
		"message": summary,
		"error":   summary,
		"results": results,
	})
}

// TestMDBListRequest represents a request to test an MDBList API key
type TestMDBListRequest struct {
	APIKey string `json:"apiKey"`
}

// TestMDBList tests an MDBList API key by querying a known IMDB ID
func (h *AdminUIHandler) TestMDBList(w http.ResponseWriter, r *http.Request) {
	var req TestMDBListRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	if req.APIKey == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "API key is required",
		})
		return
	}

	client := &http.Client{Timeout: 10 * time.Second}
	apiReq, _ := http.NewRequest(http.MethodGet, "https://api.mdblist.com/imdb/movie/tt0120338?apikey="+req.APIKey, nil)
	resp, err := apiusage.Do(client, "MDBList", "Credential validation", apiReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Connection failed: %v", urlredact.Error(err)),
		})
		return
	}
	resp.Body.Close()

	if resp.StatusCode == 200 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": "API key is valid",
		})
	} else if resp.StatusCode == http.StatusTooManyRequests {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Rate limited by MDBList API — try again in a minute",
		})
	} else {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Authentication failed (%s)", resp.Status),
		})
	}
}

// GetMDBListAccounts returns all configured MDBList accounts.
func (h *AdminUIHandler) GetMDBListAccounts(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	result := make([]config.MDBListAccount, 0, len(settings.MDBList.Accounts))
	for _, account := range settings.MDBList.Accounts {
		linkedUsers := h.usersService.GetUsersByMdblistAccountID(account.ID)
		if h.canAccessOwnedIntegration(r, account.OwnerAccountID, linkedUsers) {
			result = append(result, account)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// CreateMDBListAccount adds a new MDBList account.
func (h *AdminUIHandler) CreateMDBListAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		APIKey string `json:"apiKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if req.APIKey == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "API key is required"})
		return
	}

	account := config.MDBListAccount{
		ID:     uuid.New().String(),
		Name:   req.Name,
		APIKey: req.APIKey,
	}
	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		account.OwnerAccountID = accountID
	}

	if account.Name == "" {
		account.Name = "MDBList Account"
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.MDBList.Accounts = append(settings.MDBList.Accounts, account)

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

// DeleteMDBListAccount removes an MDBList account.
func (h *AdminUIHandler) DeleteMDBListAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	accountID := vars["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		account := settings.MDBList.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersByMdblistAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		settings.MDBList.RemoveAccount(accountID)
		for _, user := range h.usersService.GetUsersByMdblistAccountID(accountID) {
			_, _ = h.usersService.ClearMdblistAccountID(user.ID)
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

// UpdateMDBListAccount updates an MDBList account's settings.
func (h *AdminUIHandler) UpdateMDBListAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	accountID := vars["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	var req struct {
		Name   *string `json:"name,omitempty"`
		APIKey *string `json:"apiKey,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	var account *config.MDBListAccount
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		account = settings.MDBList.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersByMdblistAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}

		if req.Name != nil {
			account.Name = *req.Name
		}
		if req.APIKey != nil {
			account.APIKey = *req.APIKey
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
