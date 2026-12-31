package handlers

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/internal/apiusage"
	"novastream/internal/httpheaders"
	"novastream/internal/indexerpace"
	"novastream/internal/providerbreaker"
	"novastream/internal/requestsecurity"
	"novastream/internal/stealthproxy"

	"novastream/services/accounts"
	"novastream/services/indexer"
)

// LoginPage serves the login page (GET)
func (h *AdminUIHandler) LoginPage(w http.ResponseWriter, r *http.Request) {
	// If already authenticated, redirect to dashboard
	if h.IsAuthenticated(r) {
		http.Redirect(w, r, h.serverBasePath+"/admin", http.StatusSeeOther)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	requirePasswordChange := h.accountsService != nil && h.accountsService.HasDefaultPassword()
	if err := h.loginTemplate.ExecuteTemplate(w, "login", LoginPageData{
		RequirePasswordChange: requirePasswordChange,
		ServerBasePath:        h.serverBasePath,
	}); err != nil {
		fmt.Printf("Login template error: %v\n", err)
		http.Error(w, "Template error", http.StatusInternalServerError)
	}
}

// RegisterPageData holds data for the registration page
type RegisterPageData struct {
	Token             string
	Error             string
	ConnectionCode    string
	HasConnectionCode bool
	ServerBasePath    string
}

// RegisterPage serves the registration page (GET)
func (h *AdminUIHandler) RegisterPage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	// Validate the token if provided
	var validationError string
	var connectionCode string
	if token != "" && h.invitationsService != nil {
		if err := h.invitationsService.Validate(token); err != nil {
			validationError = err.Error()
		} else if inv, err := h.invitationsService.GetByToken(token); err == nil {
			connectionCode = inv.ConnectionCode
		}
	} else if token == "" {
		validationError = "No invitation token provided"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.registerTemplate == nil {
		http.Error(w, "Registration page not available", http.StatusInternalServerError)
		return
	}
	if err := h.registerTemplate.ExecuteTemplate(w, "register", RegisterPageData{
		Token:             token,
		Error:             validationError,
		ConnectionCode:    connectionCode,
		HasConnectionCode: strings.TrimSpace(connectionCode) != "",
		ServerBasePath:    h.serverBasePath,
	}); err != nil {
		fmt.Printf("Register template error: %v\n", err)
		http.Error(w, "Template error", http.StatusInternalServerError)
	}
}

// LoginSubmit handles login form submission (POST)
func (h *AdminUIHandler) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil || h.sessionsService == nil {
		h.renderLoginError(w, "Authentication services not configured")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.renderLoginError(w, "Invalid request")
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	newPassword := r.FormValue("new_password")
	confirmPassword := r.FormValue("confirm_password")

	if username == "" {
		h.renderLoginError(w, "Username is required")
		return
	}
	if password == "" {
		h.renderLoginError(w, "Password is required")
		return
	}

	// Authenticate using accounts service
	account, err := h.accountsService.Authenticate(username, password)
	if err != nil {
		if errors.Is(err, accounts.ErrAccountExpired) {
			h.renderLoginError(w, "This account has expired")
		} else {
			h.renderLoginError(w, "Invalid username or password")
		}
		return
	}
	if account.IsMaster && h.accountsService.HasDefaultPassword() {
		// Replace the shared bootstrap credential before creating a session.
		// This works through Docker bridges without treating bridge networks as
		// trusted localhost peers.
		if strings.TrimSpace(newPassword) == "" {
			h.renderLoginError(w, "Choose a new admin password to finish initial setup")
			return
		}
		if newPassword != confirmPassword {
			h.renderLoginError(w, "New passwords do not match")
			return
		}
		if err := h.accountsService.ReplaceDefaultMasterPassword(newPassword); err != nil {
			if errors.Is(err, accounts.ErrPasswordRequired) || strings.TrimSpace(newPassword) == accounts.DefaultMasterPassword {
				h.renderLoginError(w, "The new password must be different from the default password")
			} else {
				h.renderLoginError(w, "The default password was already changed; sign in again")
			}
			return
		}
	}

	// Check if "remember me" is checked
	rememberMe := r.FormValue("remember") == "1"
	sessionDuration := adminSessionDuration
	if rememberMe {
		sessionDuration = adminSessionDurationRememberMe
	}

	// Create session with appropriate duration
	userAgent := r.Header.Get("User-Agent")
	ipAddress := getClientIPAddress(r)
	session, err := h.sessionsService.CreateWithDuration(account.ID, account.IsMaster, userAgent, ipAddress, sessionDuration)
	if err != nil {
		h.renderLoginError(w, "Failed to create session")
		return
	}

	maxAge := int(sessionDuration.Seconds())

	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    session.Token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   requestsecurity.IsSecure(r),
		SameSite: http.SameSiteLaxMode,
	})

	// Redirect based on account type
	if account.IsMaster {
		http.Redirect(w, r, h.serverBasePath+"/admin", http.StatusSeeOther)
	} else {
		http.Redirect(w, r, h.serverBasePath+"/account", http.StatusSeeOther)
	}
}

// Logout handles logout requests
func (h *AdminUIHandler) Logout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(adminSessionCookieName)
	if err == nil && h.sessionsService != nil {
		h.sessionsService.Revoke(cookie.Value)
	}

	// Clear the cookie
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
}

func (h *AdminUIHandler) renderLoginError(w http.ResponseWriter, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	requirePasswordChange := h.accountsService != nil && h.accountsService.HasDefaultPassword()
	if err := h.loginTemplate.ExecuteTemplate(w, "login", LoginPageData{
		Error:                 errMsg,
		RequirePasswordChange: requirePasswordChange,
		ServerBasePath:        h.serverBasePath,
	}); err != nil {
		fmt.Printf("Login template error: %v\n", err)
		http.Error(w, "Template error", http.StatusInternalServerError)
	}
}

// TestIndexerRequest represents a request to test an indexer
type TestIndexerRequest struct {
	URL          string `json:"url"`
	APIKey       string `json:"apiKey"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	UserAgent    string `json:"userAgent"`
	StealthProxy bool   `json:"stealthProxy"`
}

// TestIndexer tests an indexer by running a search
func (h *AdminUIHandler) TestIndexer(w http.ResponseWriter, r *http.Request) {
	var req TestIndexerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.URL == "" {
		http.Error(w, "URL is required", http.StatusBadRequest)
		return
	}

	if strings.EqualFold(strings.TrimSpace(req.Type), "prowlarr") && !isProwlarrPerIndexerURL(req.URL) {
		indexers, err := fetchProwlarrIndexers(r.Context(), req.URL, req.APIKey)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Prowlarr discovery failed: %v", err),
			})
			return
		}
		count := countProwlarrIndexers(indexers, "usenet")
		if count == 0 {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Prowlarr is reachable, but no enabled usenet indexers with search support were found",
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Prowlarr is reachable and %d usenet indexer(s) can be added on save", count),
		})
		return
	}

	// Build the test URL
	testURL := strings.TrimRight(strings.TrimSpace(req.URL), "/")
	if !strings.HasSuffix(strings.ToLower(testURL), "/api") {
		testURL = strings.TrimRight(testURL, "/") + "/api"
	}

	// Make a test search request
	client := &http.Client{Timeout: 15 * time.Second}
	searchURL := fmt.Sprintf("%s?t=search&q=test&apikey=%s", testURL, url.QueryEscape(req.APIKey))

	searchReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, searchURL, nil)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	// Taken before the stealth proxy replaces it.
	indexerHost := searchReq.URL.Hostname()
	httpheaders.SetIndexerSearchHeaders(searchReq, req.UserAgent)
	// Mirror the live search path: if stealth routing is on for this indexer,
	// run the test through the proxy too, so an indexer that only accepts the
	// proxy's client profile is not reported as unreachable.
	if req.StealthProxy {
		// Resolve the endpoint fail-closed: fall back to the managed default when
		// settings cannot be read, so an opted-in indexer is never tested over a
		// direct (unproxied) connection.
		proxy := stealthproxy.DefaultEndpoint()
		if h.configManager != nil {
			if settings, err := h.configManager.Load(); err == nil {
				proxy = settings.EffectiveStealthProxyURL()
			}
		}
		if err := stealthproxy.Rewrite(searchReq, proxy); err != nil {
			// Fail closed, like the live search path: report the failure instead
			// of testing a direct (unproxied) connection.
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Stealth proxy required but request could not be routed: %v", err),
			})
			return
		}
	}
	if err := indexerpace.Wait(r.Context(), indexerHost, indexerpace.Search); err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Test not sent: %v", err),
		})
		return
	}
	resp, err := apiusage.Do(client, displayName(req.Name, "Indexer"), "Indexer search test", searchReq)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusTooManyRequests && indexerpace.Paced(indexerHost) {
			indexerpace.RecordRateLimit(providerbreaker.Shared(), req.Name, indexerHost, resp.Header)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		message := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(string(body)), "cloudflare") {
			message = "HTTP 403: Cloudflare blocked the indexer request. Check that the indexer URL is its Newznab base/API URL (not a login page). If it is correct, contact the indexer about access from your backend server's IP address."
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   message,
		})
		return
	}

	// newznab/torznab indexers report failures (bad API key, exhausted request
	// limit, etc.) with a 200 status and an <error> body. Surface those as a
	// failed test instead of a misleading "reachable and responding".
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Failed to read indexer response: " + err.Error()})
		return
	}
	if msg, isErr := parseNewznabError(body); isErr {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   msg,
		})
		return
	}
	if _, err := parseNewznabFeed(body); err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Indexer is reachable and responding",
	})
}

type SearchDiagnosticsRequest struct {
	Query     string `json:"query"`
	MediaType string `json:"mediaType"`
	IMDBID    string `json:"imdbId"`
	Year      int    `json:"year"`
}

type SearchDiagnosticSourceResult struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Group      string `json:"group"`
	Success    bool   `json:"success"`
	Count      int    `json:"count"`
	DurationMS int64  `json:"durationMs"`
	Error      string `json:"error,omitempty"`
}

type SearchDiagnosticsResponse struct {
	Query             string                         `json:"query"`
	MediaType         string                         `json:"mediaType"`
	TotalResults      int                            `json:"totalResults"`
	DurationMS        int64                          `json:"durationMs"`
	TimeoutSec        float64                        `json:"timeoutSec"`
	DiagnosticTimeout int                            `json:"diagnosticTimeoutSec"`
	Sources           []SearchDiagnosticSourceResult `json:"sources"`
}

type diagnosticsRSSFeed struct {
	XMLName xml.Name `xml:"rss"`
	Channel *struct {
		Items []struct{} `xml:"item"`
	} `xml:"channel"`
}

func parseNewznabFeed(body []byte) (diagnosticsRSSFeed, error) {
	var feed diagnosticsRSSFeed
	if err := xml.Unmarshal(body, &feed); err != nil || feed.Channel == nil {
		return feed, fmt.Errorf("Indexer did not return a Newznab RSS feed; check that its URL points to the Newznab API endpoint")
	}
	return feed, nil
}

// parseNewznabError detects the <error> document newznab/torznab indexers
// return with HTTP 200 (bad API key, exhausted limits, ...).
func parseNewznabError(body []byte) (string, bool) {
	return indexer.ParseNewznabError(body)
}
