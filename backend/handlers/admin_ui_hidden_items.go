package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"

	"novastream/config"

	"github.com/gorilla/mux"
	"novastream/models"
)

func (h *AdminUIHandler) HiddenItemsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)
	hiddenItems, err := h.scopedHiddenItems(usersList)
	if err != nil {
		log.Printf("[admin-ui] hidden items page load failed: %v", err)
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/hidden-items",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     len(usersList) == 0,
		HiddenItems:    hiddenItems,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	if h.hiddenItemsTemplate == nil {
		http.Error(w, "Hidden items template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.hiddenItemsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Hidden items template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

type adminHiddenItem struct {
	models.HiddenItem
	UserID      string `json:"userId"`
	ProfileName string `json:"profileName,omitempty"`
}

func (h *AdminUIHandler) GetHiddenItems(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(mux.Vars(r)["userID"]), "all") {
		h.getAllHiddenItems(w, r)
		return
	}
	profileID, ok := h.requireAdminProfileAccess(w, r)
	if !ok {
		return
	}
	if h.hiddenItemsService == nil {
		jsonError(w, "hidden items service unavailable", http.StatusServiceUnavailable)
		return
	}
	items, err := h.hiddenItemsService.List(profileID)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	response := make([]adminHiddenItem, 0, len(items))
	for _, item := range items {
		response = append(response, adminHiddenItem{
			HiddenItem:  item,
			UserID:      profileID,
			ProfileName: h.profileName(profileID),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (h *AdminUIHandler) getAllHiddenItems(w http.ResponseWriter, r *http.Request) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if h.hiddenItemsService == nil {
		jsonError(w, "hidden items service unavailable", http.StatusServiceUnavailable)
		return
	}
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)
	response, err := h.scopedHiddenItems(usersList)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (h *AdminUIHandler) scopedHiddenItems(usersList []models.User) ([]adminHiddenItem, error) {
	if h.hiddenItemsService == nil {
		return nil, errors.New("hidden items service unavailable")
	}
	response := make([]adminHiddenItem, 0)
	for _, user := range usersList {
		items, err := h.hiddenItemsService.List(user.ID)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			response = append(response, adminHiddenItem{
				HiddenItem:  item,
				UserID:      user.ID,
				ProfileName: user.Name,
			})
		}
	}
	sort.Slice(response, func(i, j int) bool {
		if response[i].HiddenAt.Equal(response[j].HiddenAt) {
			return response[i].ProfileName < response[j].ProfileName
		}
		return response[i].HiddenAt.After(response[j].HiddenAt)
	})
	return response, nil
}

func (h *AdminUIHandler) UnhideHiddenItem(w http.ResponseWriter, r *http.Request) {
	profileID, ok := h.requireAdminProfileAccess(w, r)
	if !ok {
		return
	}
	if h.hiddenItemsService == nil {
		jsonError(w, "hidden items service unavailable", http.StatusServiceUnavailable)
		return
	}
	vars := mux.Vars(r)
	removed, err := h.hiddenItemsService.Unhide(profileID, vars["mediaType"], vars["id"])
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !removed {
		jsonError(w, "hidden item not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *AdminUIHandler) requireAdminProfileAccess(w http.ResponseWriter, r *http.Request) (string, bool) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return "", false
	}
	profileID := strings.TrimSpace(mux.Vars(r)["userID"])
	if profileID == "" {
		jsonError(w, "profile id is required", http.StatusBadRequest)
		return "", false
	}
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if !isAdmin && !h.profileBelongsToAccount(profileID, accountID) {
		jsonError(w, "profile not found", http.StatusNotFound)
		return "", false
	}
	return profileID, true
}

func (h *AdminUIHandler) profileName(profileID string) string {
	if h.usersService == nil {
		return ""
	}
	for _, user := range h.usersService.List() {
		if user.ID == profileID {
			return user.Name
		}
	}
	return ""
}

func (h *AdminUIHandler) ShareLinksPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/share-links",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.shareLinksTemplate == nil {
		http.Error(w, "Share links template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.shareLinksTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Share links template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) ResolvedNZBsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/resolved-nzbs",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.resolvedNZBTemplate == nil {
		http.Error(w, "Resolved NZBs template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.resolvedNZBTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Resolved NZBs template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) BadStreamsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/bad-streams",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.badStreamsTemplate == nil {
		http.Error(w, "Bad Streams template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.badStreamsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Bad Streams template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) ListResolvedNZBs(w http.ResponseWriter, r *http.Request) {
	if h.resolvedNZBService == nil {
		http.Error(w, `{"error":"resolved NZB service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	perPage, _ := strconv.Atoi(r.URL.Query().Get("perPage"))
	result, err := h.resolvedNZBService.ListResolvedNZBs(r.Context(), r.URL.Query().Get("q"), page, perPage)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (h *AdminUIHandler) DeleteResolvedNZB(w http.ResponseWriter, r *http.Request) {
	if h.resolvedNZBService == nil {
		http.Error(w, `{"error":"resolved NZB service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	key := mux.Vars(r)["key"]
	if strings.TrimSpace(key) == "" {
		http.Error(w, `{"error":"key is required"}`, http.StatusBadRequest)
		return
	}
	if err := h.resolvedNZBService.DeleteResolvedNZB(r.Context(), key); err != nil {
		status := http.StatusInternalServerError
		if os.IsNotExist(err) {
			status = http.StatusNotFound
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
}

// PrequeuePage serves the active prequeues viewer page
func (h *AdminUIHandler) PrequeuePage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	data := AdminPageData{
		CurrentPath:    basePath + "/prequeue",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.prequeueTemplate == nil {
		http.Error(w, "Prequeue template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.prequeueTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Prequeue template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// RecordingsPage serves the recordings management page.
func (h *AdminUIHandler) RecordingsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/recordings",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.recordingsTemplate == nil {
		http.Error(w, "Recordings template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.recordingsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Recordings template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// SearchPage serves the search test page
func (h *AdminUIHandler) SearchPage(w http.ResponseWriter, r *http.Request) {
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
		CurrentPath:    basePath + "/search",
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
	if h.searchTemplate == nil {
		http.Error(w, "Search template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.searchTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Search template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}
