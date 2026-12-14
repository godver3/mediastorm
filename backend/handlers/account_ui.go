package handlers

import (
	"embed"
	"encoding/json"
	"html/template"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"novastream/config"
	"novastream/services/accounts"
	"novastream/services/sessions"
	"novastream/services/trakt"
	user_settings "novastream/services/user_settings"
	"novastream/services/users"
)

//go:embed account_templates/*.html
var accountTemplatesFS embed.FS

// AccountUIHandler handles the regular account web UI.
type AccountUIHandler struct {
	templates           *template.Template
	loginTemplate       *template.Template
	dashboardTemplate   *template.Template
	statusTemplate      *template.Template
	settingsTemplate    *template.Template
	historyTemplate     *template.Template
	searchTemplate      *template.Template
	toolsTemplate       *template.Template
	accountsService     *accounts.Service
	sessionsService     *sessions.Service
	usersService        *users.Service
	userSettingsService *user_settings.Service
	hlsManager          *HLSManager
	configManager       *config.Manager
	traktClient         *trakt.Client
	serverBasePath      string // server-level base path from config (e.g. "/mediastorm")
}

// NewAccountUIHandler creates a new account UI handler.
func NewAccountUIHandler(accountsSvc *accounts.Service, sessionsSvc *sessions.Service, usersSvc *users.Service, userSettingsSvc *user_settings.Service, hlsManager *HLSManager, configManager *config.Manager, traktClient *trakt.Client) *AccountUIHandler {
	funcMap := template.FuncMap{
		"json": func(v interface{}) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		"slice": func(s string, start, end int) string {
			if start < 0 {
				start = 0
			}
			if end > len(s) {
				end = len(s)
			}
			if start >= len(s) {
				return ""
			}
			return s[start:end]
		},
		"staticURL":   func(file string) string { return staticURLFor(configManager, file) },
		"manifestURL": func() string { return adminManifestURLFor(configManager) },
		"brandingURL": func(slotName, defaultStatic string) string {
			if configManager == nil {
				return staticBrandingURL("", defaultStatic)
			}
			settings, err := configManager.Load()
			if err != nil {
				return staticBrandingURL("", defaultStatic)
			}
			base := "/" + strings.Trim(settings.Server.BasePath, "/")
			if base == "/" {
				base = ""
			}
			return webUIBrandingURL(settings, base, slotName, defaultStatic)
		},
	}

	// Parse base template first
	baseTmpl := template.Must(template.New("").Funcs(funcMap).ParseFS(accountTemplatesFS, "account_templates/base.html"))

	// Clone base and add each page template
	dashboardTmpl := template.Must(template.Must(baseTmpl.Clone()).ParseFS(accountTemplatesFS, "account_templates/dashboard.html"))
	loginTmpl := template.Must(template.Must(baseTmpl.Clone()).ParseFS(accountTemplatesFS, "account_templates/login.html"))
	statusTmpl := template.Must(template.Must(baseTmpl.Clone()).ParseFS(accountTemplatesFS, "account_templates/status.html"))
	settingsTmpl := template.Must(template.Must(baseTmpl.Clone()).ParseFS(accountTemplatesFS, "account_templates/settings.html"))
	historyTmpl := template.Must(template.Must(baseTmpl.Clone()).ParseFS(accountTemplatesFS, "account_templates/history.html"))
	searchTmpl := template.Must(template.Must(baseTmpl.Clone()).ParseFS(accountTemplatesFS, "account_templates/search.html"))
	toolsTmpl := template.Must(template.Must(baseTmpl.Clone()).ParseFS(accountTemplatesFS, "account_templates/tools.html"))

	// Load server base path from config
	var serverBasePath string
	if configManager != nil {
		if settings, err := configManager.Load(); err == nil {
			serverBasePath = "/" + strings.Trim(settings.Server.BasePath, "/")
			if serverBasePath == "/" {
				serverBasePath = ""
			}
		}
	}

	return &AccountUIHandler{
		templates:           dashboardTmpl,
		loginTemplate:       loginTmpl,
		dashboardTemplate:   dashboardTmpl,
		statusTemplate:      statusTmpl,
		settingsTemplate:    settingsTmpl,
		historyTemplate:     historyTmpl,
		searchTemplate:      searchTmpl,
		toolsTemplate:       toolsTmpl,
		accountsService:     accountsSvc,
		sessionsService:     sessionsSvc,
		usersService:        usersSvc,
		userSettingsService: userSettingsSvc,
		hlsManager:          hlsManager,
		configManager:       configManager,
		traktClient:         traktClient,
		serverBasePath:      serverBasePath,
	}
}

// sessionCookieName is the shared session cookie name (same as admin UI)
const sessionCookieName = "strmr_admin_session"

// LoginPage redirects to the unified login page.
func (h *AccountUIHandler) LoginPage(w http.ResponseWriter, r *http.Request) {
	// Redirect to unified login
	http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
}

// LoginSubmit redirects to the unified login page (POST should go to /admin/login).
func (h *AccountUIHandler) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
}

// Logout handles logout.
func (h *AccountUIHandler) Logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		h.sessionsService.Revoke(cookie.Value)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
}

// RequireAuth is middleware that requires authentication for regular accounts.
func (h *AccountUIHandler) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
			return
		}

		session, err := h.sessionsService.Validate(cookie.Value)
		if err != nil {
			http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
			return
		}

		// Don't allow master accounts here - redirect to admin
		if session.IsMaster {
			http.Redirect(w, r, h.serverBasePath+"/admin", http.StatusSeeOther)
			return
		}

		// Store session in request context
		r = r.WithContext(contextWithSession(r.Context(), &session))
		next(w, r)
	}
}

// Dashboard renders the main account dashboard (profiles page).
func (h *AccountUIHandler) Dashboard(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	profiles := h.usersService.ListForAccount(session.AccountID)

	// Build per-profile stream limits map for display
	profileStreamLimits := map[string]int{}
	if h.userSettingsService != nil {
		for _, p := range profiles {
			if settings, err := h.userSettingsService.Get(p.ID); err == nil && settings != nil {
				if settings.Playback.MaxConcurrentStreams != nil && *settings.Playback.MaxConcurrentStreams > 0 {
					profileStreamLimits[p.ID] = *settings.Playback.MaxConcurrentStreams
				}
			}
		}
	}

	data := map[string]interface{}{
		"Account":             account,
		"Profiles":            profiles,
		"ProfileStreamLimits": profileStreamLimits,
		"ActivePage":          "profiles",
		"BasePath":            h.serverBasePath + "/account",
		"ServerBasePath":      h.serverBasePath,
	}

	h.dashboardTemplate.ExecuteTemplate(w, "dashboard", data)
}

// StatusPage renders the status monitoring page.
func (h *AccountUIHandler) StatusPage(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	profiles := h.usersService.ListForAccount(session.AccountID)

	data := map[string]interface{}{
		"Account":        account,
		"Profiles":       profiles,
		"ActivePage":     "status",
		"BasePath":       h.serverBasePath + "/account",
		"ServerBasePath": h.serverBasePath,
	}

	h.statusTemplate.ExecuteTemplate(w, "status", data)
}

// GetStatus returns basic backend status as JSON.
func (h *AccountUIHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	status := map[string]interface{}{
		"reachable": true,
		"timestamp": time.Now(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

// GetStreams returns active streams filtered to the account's profiles.
func (h *AccountUIHandler) GetStreams(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Get account's profile IDs for filtering
	profiles := h.usersService.ListForAccount(session.AccountID)
	profileIDs := make(map[string]bool)
	for _, p := range profiles {
		profileIDs[p.ID] = true
	}

	streams := []map[string]interface{}{}

	// Get HLS sessions filtered by profile
	if h.hlsManager != nil {
		h.hlsManager.mu.RLock()
		for _, sess := range h.hlsManager.sessions {
			sess.mu.RLock()
			// Only include if profile belongs to this account
			if profileIDs[sess.ProfileID] {
				filename := filepath.Base(sess.Path)
				if filename == "" || filename == "." {
					filename = filepath.Base(sess.OriginalPath)
				}
				streams = append(streams, map[string]interface{}{
					"id":             sess.ID,
					"type":           "hls",
					"path":           sess.Path,
					"original_path":  sess.OriginalPath,
					"filename":       filename,
					"profile_id":     sess.ProfileID,
					"profile_name":   sess.ProfileName,
					"created_at":     sess.CreatedAt,
					"last_access":    sess.LastAccess,
					"duration":       sess.Duration,
					"bytes_streamed": sess.BytesStreamed,
					"has_dv":         sess.HasDV && !sess.DVDisabled,
					"has_hdr":        sess.HasHDR,
					"dv_profile":     sess.DVProfile,
					"segments":       sess.SegmentsCreated,
				})
			}
			sess.mu.RUnlock()
		}
		h.hlsManager.mu.RUnlock()
	}

	// Get direct streams from the global tracker, filtered by profile
	tracker := GetStreamTracker()
	for _, stream := range tracker.GetActiveStreams() {
		// Only include if profile belongs to this account
		if profileIDs[stream.ProfileID] {
			streams = append(streams, map[string]interface{}{
				"id":             stream.ID,
				"type":           "direct",
				"path":           stream.Path,
				"filename":       stream.Filename,
				"profile_id":     stream.ProfileID,
				"profile_name":   stream.ProfileName,
				"client_ip":      stream.ClientIP,
				"created_at":     stream.StartTime,
				"last_access":    stream.LastActivity,
				"bytes_streamed": stream.BytesStreamed,
				"content_length": stream.ContentLength,
				"user_agent":     stream.UserAgent,
			})
		}
	}

	// Direct-link playbacks stream from the provider and carry no transport data.
	for _, playback := range dashboardDirectLinkPlaybacks(h.hlsManager) {
		if !profileIDs[playback.ProfileID] {
			continue
		}
		profileName := ""
		for _, p := range profiles {
			if p.ID == playback.ProfileID {
				profileName = p.Name
				break
			}
		}
		streams = append(streams, map[string]interface{}{
			"id":             playback.ID,
			"type":           directLinkStreamType,
			"path":           playback.Path,
			"filename":       playback.Filename,
			"profile_id":     playback.ProfileID,
			"profile_name":   profileName,
			"client_ip":      playback.ClientIP,
			"created_at":     playback.StartTime,
			"last_access":    playback.LastHeartbeat,
			"bytes_streamed": int64(0),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"streams": streams,
	})
}

// SettingsPage renders the profile settings page.
func (h *AccountUIHandler) SettingsPage(w http.ResponseWriter, r *http.Request) {
	session := sessionFromContext(r.Context())
	if session == nil {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	account, ok := h.accountsService.Get(session.AccountID)
	if !ok {
		http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
		return
	}

	profiles := h.usersService.ListForAccount(session.AccountID)

	data := map[string]interface{}{
		"Account":        account,
		"Profiles":       profiles,
		"ActivePage":     "settings",
		"BasePath":       h.serverBasePath + "/account",
		"ServerBasePath": h.serverBasePath,
	}

	h.settingsTemplate.ExecuteTemplate(w, "settings", data)
}
