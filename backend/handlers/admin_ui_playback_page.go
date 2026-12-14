package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"novastream/config"

	"novastream/models"
)

// PlaybackPage serves the web playback page.
func (h *AdminUIHandler) PlaybackPage(w http.ResponseWriter, r *http.Request) {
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

	data := AdminPageData{
		CurrentPath:    basePath + "/playback",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     !isAdmin && len(usersList) == 0,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.playbackTemplate == nil {
		http.Error(w, "Playback template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.playbackTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Playback template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// DownloadSTRM emits a tokenized .strm file for external players.
func (h *AdminUIHandler) DownloadSTRM(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		http.Error(w, "session token unavailable", http.StatusUnauthorized)
		return
	}
	if h.sessionsService != nil {
		if _, err := h.sessionsService.Validate(cookie.Value); err != nil {
			http.Error(w, "invalid session", http.StatusUnauthorized)
			return
		}
	}

	sourcePath := strings.TrimSpace(r.URL.Query().Get("path"))
	if sourcePath == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}

	q := make(url.Values)
	q.Set("path", sourcePath)
	q.Set("token", cookie.Value)
	q.Set("transmux", "false")
	if profileID := strings.TrimSpace(r.URL.Query().Get("profileId")); profileID != "" {
		q.Set("profileId", profileID)
	}
	if profileName := strings.TrimSpace(r.URL.Query().Get("profileName")); profileName != "" {
		q.Set("profileName", profileName)
	}

	filename := sanitizeSTRMFilename(r.URL.Query().Get("title"))
	if filename == "" {
		filename = "mediastorm"
	}
	displayName := filename
	if filepath.Ext(displayName) == "" {
		if ext := mediaExtensionFromPath(sourcePath); ext != "" {
			displayName += ext
		} else {
			displayName += ".mkv"
		}
	}

	baseURL := strings.TrimRight(h.absoluteRequestURL(r, h.serverBasePath), "/")
	streamURL := baseURL + "/api/video/stream/" + url.PathEscape(displayName) + "?" + q.Encode()

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "m3u") {
		w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.m3u"`, filename))
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1,%s\n%s\n", filename, streamURL)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.strm"`, filename))
	_, _ = w.Write([]byte(streamURL + "\n"))
}

func (h *AdminUIHandler) absoluteRequestURL(r *http.Request, path string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); forwarded != "" {
		scheme = strings.Split(forwarded, ",")[0]
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return scheme + "://" + host + path
}

func sanitizeSTRMFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	replacer := strings.NewReplacer(
		"/", "-",
		"\\", "-",
		":", "-",
		"*", "",
		"?", "",
		`"`, "",
		"<", "",
		">", "",
		"|", "-",
	)
	name = replacer.Replace(name)
	name = strings.Join(strings.Fields(name), " ")
	if len(name) > 120 {
		name = strings.TrimSpace(name[:120])
	}
	return name
}

func mediaExtensionFromPath(sourcePath string) string {
	candidates := []string{sourcePath}
	if parsed, err := url.Parse(sourcePath); err == nil && parsed.Path != "" {
		candidates = append(candidates, parsed.Path)
	}
	for _, candidate := range candidates {
		ext := strings.ToLower(filepath.Ext(strings.TrimSpace(candidate)))
		switch ext {
		case ".mkv", ".mp4", ".m4v", ".avi", ".webm", ".mov", ".ts", ".m2ts", ".mts":
			return ext
		}
	}
	return ""
}

// AccountsPage serves the account management page
func (h *AdminUIHandler) AccountsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	// Households, invitations and remote access share one template; the path
	// picks which section renders.
	currentPath := basePath + "/accounts"
	switch {
	case strings.HasSuffix(r.URL.Path, "/invitations"):
		currentPath = basePath + "/invitations"
	case strings.HasSuffix(r.URL.Path, "/remote-access"):
		currentPath = basePath + "/remote-access"
	}

	data := AdminPageData{
		CurrentPath:    currentPath,
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.accountsTemplate == nil {
		http.Error(w, "Accounts template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.accountsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Accounts template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// LibraryPage serves the local media library management page.
func (h *AdminUIHandler) LibraryPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/library",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.libraryTemplate == nil {
		http.Error(w, "Library template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.libraryTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Library template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) requireLocalMediaAdmin(w http.ResponseWriter, r *http.Request) bool {
	session := adminSessionFromContext(r.Context())
	if session == nil || !session.IsMaster {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return false
	}
	if h.localMediaService == nil {
		http.Error(w, "Local media service unavailable", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (h *AdminUIHandler) ListLocalMediaLibraries(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	libraries, err := h.localMediaService.ListLibraries(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if libraries == nil {
		libraries = []models.LocalMediaLibrary{}
	}
	for i := range libraries {
		libraries[i].SourceType = models.MediaSourceLocal
		libraries[i].SourceName = "Local"
	}
	if h.remoteMediaService != nil {
		remoteLibraries, remoteErr := h.remoteMediaService.ListLibraries(r.Context())
		if remoteErr != nil {
			http.Error(w, remoteErr.Error(), http.StatusInternalServerError)
			return
		}
		for _, remote := range remoteLibraries {
			libraries = append(libraries, models.LocalMediaLibrary{ID: remote.ID, Name: remote.Name, Type: remote.Type, CreatedAt: remote.CreatedAt, UpdatedAt: remote.UpdatedAt, LastScanStartedAt: remote.LastSyncStartedAt, LastScanFinishedAt: remote.LastSyncFinishedAt, LastScanStatus: remote.LastSyncStatus, LastScanError: remote.LastSyncError, LastScanDiscovered: remote.LastSyncTotal, LastScanTotal: remote.LastSyncTotal, LastScanMatched: remote.LastSyncTotal, SourceType: remote.Provider, SourceName: strings.Title(remote.Provider), SourceServerName: remote.ServerName})
		}
	}
	if h.libraryAccessService != nil {
		policies, accessErr := h.libraryAccessService.List(r.Context())
		if accessErr != nil {
			http.Error(w, accessErr.Error(), http.StatusInternalServerError)
			return
		}
		for i := range libraries {
			policy, exists := policies[libraries[i].ID]
			if !exists {
				policy = models.LibraryAccessPolicy{LibraryID: libraries[i].ID, AccessMode: models.LibraryAccessModeRestricted, AllowedAccountIDs: []string{}, AllowedProfileIDs: []string{}}
			}
			libraries[i].Access = &policy
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(libraries)
}

func (h *AdminUIHandler) CreateLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	var input struct {
		models.LocalMediaLibraryCreateInput
		Provider          string `json:"provider"`
		AccountID         string `json:"accountId"`
		ServerID          string `json:"serverId"`
		ServerName        string `json:"serverName"`
		ServerURL         string `json:"serverUrl"`
		ExternalLibraryID string `json:"externalLibraryId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if input.Provider != "" && input.Provider != models.MediaSourceLocal {
		if h.remoteMediaService == nil {
			http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
			return
		}
		library, err := h.remoteMediaService.CreateLibrary(r.Context(), models.RemoteMediaLibraryCreateInput{Name: input.Name, Type: input.Type, Provider: input.Provider, AccountID: input.AccountID, ServerID: input.ServerID, ServerName: input.ServerName, ServerURL: input.ServerURL, ExternalLibraryID: input.ExternalLibraryID})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if h.libraryAccessService != nil {
			// New libraries default to open access so they appear in the app
			// immediately; admins can tighten via the access modal.
			if err := h.libraryAccessService.Set(r.Context(), models.LibraryAccessPolicy{LibraryID: library.ID, AccessMode: models.LibraryAccessModeAll}); err != nil {
				_ = h.remoteMediaService.DeleteLibrary(r.Context(), library.ID)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(library)
		return
	}
	library, err := h.localMediaService.CreateLibrary(r.Context(), input.LocalMediaLibraryCreateInput)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if h.libraryAccessService != nil {
		// New libraries default to open access so they appear in the app
		// immediately; admins can tighten via the access modal.
		if err := h.libraryAccessService.Set(r.Context(), models.LibraryAccessPolicy{LibraryID: library.ID, AccessMode: models.LibraryAccessModeAll}); err != nil {
			_ = h.localMediaService.DeleteLibrary(r.Context(), library.ID)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(library)
}
