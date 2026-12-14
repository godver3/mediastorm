package handlers

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"novastream/config"

	"novastream/models"
	"novastream/services/plex"
	"novastream/services/trakt"
	user_settings "novastream/services/user_settings"
	"novastream/services/users"
)

// NewAdminUIHandler creates a new admin UI handler
func NewAdminUIHandler(settingsPath, logFile string, hlsManager *HLSManager, usersService *users.Service, userSettingsService *user_settings.Service, configManager *config.Manager) *AdminUIHandler {
	funcMap := template.FuncMap{
		"staticAssetVersion": staticAssetVersion,
		"buildDigest":        GetBackendCommit,
		"json": func(v interface{}) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		"hasSuffix": func(s, suffix string) bool {
			return strings.HasSuffix(s, suffix)
		},
		// onPage reports whether the current path ends with any of the given
		// page suffixes; the sidebar uses it for link and group active state.
		"onPage": func(currentPath string, suffixes ...string) bool {
			for _, suffix := range suffixes {
				if strings.HasSuffix(currentPath, suffix) {
					return true
				}
			}
			return false
		},
		"countEnabled": func(items []interface{}) int {
			count := 0
			for _, item := range items {
				if m, ok := item.(map[string]interface{}); ok {
					if enabled, ok := m["enabled"].(bool); ok && enabled {
						count++
					}
				}
			}
			return count
		},
		"countEnabledProviders": func(providers []config.UsenetSettings) int {
			count := 0
			for _, p := range providers {
				if p.Enabled {
					count++
				}
			}
			return count
		},
		"countEnabledIndexers": func(indexers []config.IndexerConfig) int {
			count := 0
			for _, i := range indexers {
				if i.Enabled {
					count++
				}
			}
			return count
		},
		"countEnabledScrapers": func(scrapers []config.TorrentScraperConfig) int {
			count := 0
			for _, s := range scrapers {
				if s.Enabled {
					count++
				}
			}
			return count
		},
		"countEnabledDebrid": func(providers []config.DebridProviderSettings) int {
			count := 0
			for _, p := range providers {
				if p.Enabled {
					count++
				}
			}
			return count
		},
		"hasEnabledUsenetEngine": func(engines []config.UsenetEngineSettings) bool {
			for _, e := range engines {
				if e.Enabled {
					return true
				}
			}
			return false
		},
		"totalConnections": func(providers []config.UsenetSettings) int {
			total := 0
			for _, p := range providers {
				if p.Enabled {
					total += p.Connections
				}
			}
			return total
		},
		"hasFiltering": func(f config.FilterSettings) bool {
			return f.HDRDVPolicy != "" && f.HDRDVPolicy != config.HDRDVPolicyNoExclusion || f.MaxSizeMovieGB > 0 || len(f.FilterOutTerms) > 0
		},
		"liveTVConfigurationLabel": liveTVConfigurationLabel,
		"join":                     strings.Join,
		// brandingURL resolves an admin webui branding surface to a custom
		// uploaded image (reusing the app branding slots) when one is present,
		// otherwise falls back to the bundled static asset. The server base
		// path is derived from current settings so it stays correct at runtime.
		"staticURL":   func(file string) string { return staticURLFor(configManager, file) },
		"manifestURL": func() string { return adminManifestURLFor(configManager) },
		"brandingURL": func(slotName, defaultStatic string) string {
			settings, err := configManager.Load()
			if err != nil {
				return staticBrandingURL("", defaultStatic)
			}
			base := ""
			if settings.Server.BasePath != "" {
				base = "/" + strings.Trim(settings.Server.BasePath, "/")
				if base == "/" {
					base = ""
				}
			}
			return webUIBrandingURL(settings, base, slotName, defaultStatic)
		},
	}

	// Read base template
	baseContent, err := adminTemplates.ReadFile("admin_templates/base.html")
	if err != nil {
		fmt.Printf("Error reading base template: %v\n", err)
	}

	// Helper to create a page template with base
	createPageTemplate := func(pageName string) *template.Template {
		pageContent, err := adminTemplates.ReadFile("admin_templates/" + pageName)
		if err != nil {
			fmt.Printf("Error reading %s: %v\n", pageName, err)
			return nil
		}
		tmpl := template.New("page").Funcs(funcMap)
		tmpl, err = tmpl.Parse(string(baseContent))
		if err != nil {
			fmt.Printf("Error parsing base for %s: %v\n", pageName, err)
			return nil
		}
		tmpl, err = tmpl.Parse(string(pageContent))
		if err != nil {
			fmt.Printf("Error parsing %s: %v\n", pageName, err)
			return nil
		}
		return tmpl
	}

	// Create login template (standalone, no base)
	var loginTmpl *template.Template
	loginContent, err := adminTemplates.ReadFile("admin_templates/login.html")
	if err != nil {
		fmt.Printf("Error reading login.html: %v\n", err)
	} else {
		loginTmpl, err = template.New("login").Funcs(funcMap).Parse(string(loginContent))
		if err != nil {
			fmt.Printf("Error parsing login.html: %v\n", err)
		}
	}

	// Create register template (standalone, no base)
	var registerTmpl *template.Template
	registerContent, err := adminTemplates.ReadFile("admin_templates/register.html")
	if err != nil {
		fmt.Printf("Error reading register.html: %v\n", err)
	} else {
		registerTmpl, err = template.New("register").Funcs(funcMap).Parse(string(registerContent))
		if err != nil {
			fmt.Printf("Error parsing register.html: %v\n", err)
		}
	}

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

	return &AdminUIHandler{
		settingsTemplate:      createPageTemplate("settings.html"),
		sportsTemplate:        createPageTemplate("sports.html"),
		presetsTemplate:       createPageTemplate("quality_presets.html"),
		statusTemplate:        createPageTemplate("status.html"),
		historyTemplate:       createPageTemplate("history.html"),
		toolsTemplate:         createPageTemplate("tools.html"),
		hiddenItemsTemplate:   createPageTemplate("hidden_items.html"),
		resolvedNZBTemplate:   createPageTemplate("resolved_nzbs.html"),
		badStreamsTemplate:    createPageTemplate("bad_streams.html"),
		shareLinksTemplate:    createPageTemplate("share_links.html"),
		searchTemplate:        createPageTemplate("search.html"),
		playbackTemplate:      createPageTemplate("playback.html"),
		loginTemplate:         loginTmpl,
		registerTemplate:      registerTmpl,
		accountsTemplate:      createPageTemplate("accounts.html"),
		pairedDevicesTemplate: createPageTemplate("paired_devices.html"),
		jfDevicesTemplate:     createPageTemplate("jellyfin_devices.html"),
		libraryTemplate:       createPageTemplate("library.html"),
		kidsSettingsTemplate:  createPageTemplate("kids_settings.html"),
		backupTemplate:        createPageTemplate("backup.html"),
		calendarTemplate:      createPageTemplate("calendar.html"),
		performanceTemplate:   createPageTemplate("performance.html"),
		logsTemplate:          createPageTemplate("logs.html"),
		connectionsTemplate:   createPageTemplate("connections.html"),
		prequeueTemplate:      createPageTemplate("prequeue.html"),
		recordingsTemplate:    createPageTemplate("recordings.html"),
		liveLineupTemplate:    createPageTemplate("live_lineup.html"),
		onboardingTemplate:    createPageTemplate("onboarding.html"),
		notificationsTemplate: createPageTemplate("notifications.html"),
		settingsPath:          settingsPath,
		logFile:               logFile,
		hlsManager:            hlsManager,
		usersService:          usersService,
		userSettingsService:   userSettingsService,
		configManager:         configManager,
		plexClient:            plex.NewClient(plex.GenerateClientID()),
		traktClient:           trakt.NewClient("", ""), // Will be updated with credentials from settings
		serverBasePath:        serverBasePath,
	}
}

// liveTVConfigurationLabel describes the effective server-wide Live TV setup.
// Resolve the same named-source and legacy fields as playback so the dashboard
// cannot report "Not Set" for a configuration that Live TV is actively using.
func liveTVConfigurationLabel(settings config.LiveSettings) string {
	resolved := resolvedLiveSources(models.ResolvedLiveSource{
		Mode:                settings.Mode,
		PlaylistURL:         settings.PlaylistURL,
		ManifestURL:         settings.ManifestURL,
		ProxyURL:            settings.ProxyURL,
		XtreamHost:          settings.XtreamHost,
		XtreamUsername:      settings.XtreamUsername,
		XtreamPassword:      settings.XtreamPassword,
		StalkerPortalURL:    settings.StalkerPortalURL,
		StalkerMAC:          settings.StalkerMAC,
		StalkerSerialNumber: settings.StalkerSerialNumber,
		StalkerDeviceID:     settings.StalkerDeviceID,
		StalkerDeviceID2:    settings.StalkerDeviceID2,
		StalkerSignature:    settings.StalkerSignature,
		StalkerModel:        settings.StalkerModel,
		PlaylistSources:     configPlaylistSourcesToModel(settings.PlaylistSources),
		Sources:             configPlaylistSourcesToModel(settings.Sources),
	})
	if len(resolved) == 0 {
		return ""
	}

	mode := resolved[0].Mode
	for _, source := range resolved[1:] {
		if source.Mode != mode {
			return "Live TV Configured"
		}
	}

	switch mode {
	case "xtream":
		return "Xtream Configured"
	case "stremio":
		return "Stremio Configured"
	case "stalker":
		return "Stalker Configured"
	default:
		return "M3U Configured"
	}
}

func (h *AdminUIHandler) GetHardwareAccelerationStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.hlsManager == nil {
		_ = json.NewEncoder(w).Encode(HWAccelStatus{
			Configured:       "auto",
			EffectiveEncoder: "unavailable",
		})
		return
	}
	_ = json.NewEncoder(w).Encode(h.hlsManager.HardwareAccelerationStatus())
}

// AdminPageData holds data for admin page templates
type AdminPageData struct {
	CurrentPath    string
	BasePath       string // e.g. "/mediastorm/admin" or "/admin"
	ServerBasePath string // server-level prefix only, e.g. "/mediastorm" or ""
	IsAdmin        bool   // true for master accounts, false for regular accounts
	AccountID      string // Account ID for scoping data (empty for master)
	Username       string // Username of logged in account
	Settings       config.Settings
	Schema         map[string]interface{}
	Groups         []map[string]string
	SettingsLayout []SettingsLayoutCategory
	Status         AdminStatus
	Users          []models.User
	UserOverrides  map[string]bool // Map of userID -> hasOverrides for showing indicators
	Version        string
	BuildID        string
	NoProfiles     bool // true when non-admin user has no profiles
	Presets        []config.Preset
	HiddenItems    []adminHiddenItem
	// DashboardLayout is the saved dashboard layout as JSON, embedded in the
	// status page so the module grid renders without a follow-up fetch.
	DashboardLayout template.JS
}

// AdminStatus holds backend status information
type AdminStatus struct {
	BackendReachable bool      `json:"backend_reachable"`
	Timestamp        time.Time `json:"timestamp"`
	StartedAt        time.Time `json:"started_at"`
	UptimeSeconds    float64   `json:"uptime_seconds"`
	UsenetTotal      int       `json:"usenet_total"`
	DebridStatus     string    `json:"debrid_status"`
}

// SettingsPage serves the settings management page
func (h *AdminUIHandler) SettingsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	if !isAdmin {
		// Non-master accounts only see their own live sources and never any
		// credentials: the page embeds these settings into its HTML.
		settings = config.FilterLiveSettingsForAccount(settings, accountID)
		redactSettings(&settings)
	}

	usersList := h.getScopedUsers(isAdmin, accountID)

	// Check if non-admin user has no profiles
	noProfiles := !isAdmin && len(usersList) == 0

	// Get user override information for dropdown indicators
	var userOverrides map[string]bool
	if h.userSettingsService != nil {
		userOverrides = h.userSettingsService.GetUsersWithOverrides()
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/settings",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Schema:         SettingsSchema,
		Groups:         SettingsGroups,
		SettingsLayout: SettingsLayout,
		Users:          usersList,
		UserOverrides:  userOverrides,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     noProfiles,
		Presets:        config.LoadPresets(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.settingsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Settings template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}
