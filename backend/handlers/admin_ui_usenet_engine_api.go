package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"

	"novastream/models"
)

func applyUsenetEngineAPIAuth(req *http.Request, engine config.UsenetEngineSettings) {
	if engine.Username != "" || engine.Password != "" {
		req.SetBasicAuth(engine.Username, engine.Password)
	}
	if strings.TrimSpace(engine.APIKey) != "" {
		req.Header.Set("X-Api-Key", strings.TrimSpace(engine.APIKey))
		if strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(engine.APIKey))
		}
	}
}

func mapUsenetEngineOutputPathForAdminTest(engine config.UsenetEngineSettings, outputPath string) (string, bool, error) {
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" {
		return "", false, fmt.Errorf("webdavBaseUrl is required")
	}
	relative := strings.TrimSpace(outputPath)
	prefixMatched := false
	if prefix := strings.TrimSpace(engine.Config["webdavPathPrefix"]); prefix != "" {
		if rel, ok := trimAdminPathPrefix(relative, prefix); ok {
			relative = rel
			prefixMatched = true
		}
	}
	if !prefixMatched {
		relative = adminUsenetEngineWebDAVRelativePath(relative)
	}
	relative = strings.TrimLeft(relative, "/")
	if relative == "" {
		return "", prefixMatched, fmt.Errorf("recent completed path %q mapped to an empty WebDAV path", outputPath)
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", prefixMatched, fmt.Errorf("parse webdavBaseUrl: %w", err)
	}
	baseURL.Path = joinAdminURLPath(strings.TrimRight(baseURL.Path, "/"), relative)
	baseURL.RawQuery = ""
	baseURL.Fragment = ""
	return baseURL.String(), prefixMatched, nil
}

func adminUsenetEngineWebDAVRelativePath(outputPath string) string {
	outputPath = strings.TrimSpace(outputPath)
	for _, prefix := range []string{"/mnt/davex", "/mnt/nzbdav"} {
		if rel, ok := trimAdminPathPrefix(outputPath, prefix); ok {
			return rel
		}
	}
	for _, marker := range []string{"/webdav/", "/completed-symlinks/", "/completed-downloads/", "/content/", "/__all__/", "/nzbs/"} {
		if idx := strings.Index(outputPath, marker); idx >= 0 {
			if marker == "/webdav/" {
				return outputPath[idx+len(marker):]
			}
			return outputPath[idx+1:]
		}
	}
	return outputPath
}

func trimAdminPathPrefix(value, prefix string) (string, bool) {
	cleanValue := "/" + strings.Trim(strings.TrimSpace(value), "/")
	cleanPrefix := "/" + strings.Trim(strings.TrimSpace(prefix), "/")
	if cleanPrefix == "/" {
		return strings.TrimLeft(cleanValue, "/"), true
	}
	if strings.EqualFold(cleanValue, cleanPrefix) {
		return "", true
	}
	if strings.HasPrefix(strings.ToLower(cleanValue), strings.ToLower(cleanPrefix)+"/") {
		return strings.TrimLeft(cleanValue[len(cleanPrefix):], "/"), true
	}
	return "", false
}

func joinAdminURLPath(basePath, relPath string) string {
	basePath = strings.TrimRight(basePath, "/")
	relPath = strings.TrimLeft(relPath, "/")
	if basePath == "" {
		return "/" + relPath
	}
	if relPath == "" {
		return basePath
	}
	return basePath + "/" + relPath
}

func testUsenetEngineMappedWebDAVURL(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) error {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", rawURL, nil)
	if err != nil {
		return fmt.Errorf("build mapped WebDAV request: %w", err)
	}
	req.Header.Set("Depth", "0")
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "Mapped path check", req)
	if err != nil {
		return fmt.Errorf("send mapped WebDAV request: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusMultiStatus, http.StatusMethodNotAllowed:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("mapped WebDAV path returned HTTP %d; check WebDAV credentials", resp.StatusCode)
	case http.StatusNotFound:
		return fmt.Errorf("mapped WebDAV path returned HTTP 404; check webdavPathPrefix and webdavBaseUrl")
	default:
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return nil
		}
		return fmt.Errorf("mapped WebDAV path returned HTTP %d", resp.StatusCode)
	}
}

func deleteUsenetEngineMappedWebDAVURL(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, rawURL, nil)
	if err != nil {
		return fmt.Errorf("build WebDAV delete request: %w", err)
	}
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 15 * time.Second}, "Usenet Engine WebDAV", "Delete artifact", req)
	if err != nil {
		return fmt.Errorf("send WebDAV delete request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if bodyText := strings.TrimSpace(string(body)); bodyText != "" {
		return fmt.Errorf("WebDAV delete returned HTTP %d: %s", resp.StatusCode, bodyText)
	}
	return fmt.Errorf("WebDAV delete returned HTTP %d", resp.StatusCode)
}

func validateUsenetEngineCleanupArtifactURL(engine config.UsenetEngineSettings, artifactURL string) error {
	artifact, err := url.Parse(strings.TrimSpace(artifactURL))
	if err != nil || artifact.Scheme == "" || artifact.Host == "" {
		return fmt.Errorf("artifactUrl must be an absolute WebDAV URL")
	}
	base, err := url.Parse(strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return fmt.Errorf("webdavBaseUrl must be an absolute URL")
	}
	if !strings.EqualFold(artifact.Scheme, base.Scheme) || !strings.EqualFold(artifact.Host, base.Host) {
		return fmt.Errorf("artifactUrl must be under the configured WebDAV Root Location")
	}
	basePath := strings.TrimRight(base.EscapedPath(), "/")
	artifactPath := artifact.EscapedPath()
	if basePath == "" {
		basePath = "/"
	}
	if basePath == "/" {
		if !strings.HasPrefix(artifactPath, "/") {
			return fmt.Errorf("artifactUrl must be under the configured WebDAV Root Location")
		}
		return nil
	}
	if artifactPath != basePath && !strings.HasPrefix(artifactPath, basePath+"/") {
		return fmt.Errorf("artifactUrl must be under the configured WebDAV Root Location")
	}
	return nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// TestDebridProviderRequest represents a request to test a debrid provider
type TestDebridProviderRequest struct {
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	APIKey       string `json:"apiKey"`
	ProxyEnabled bool   `json:"proxyEnabled"`
	ProxyURL     string `json:"proxyUrl"`
}

func (r TestDebridProviderRequest) providerSettings() config.DebridProviderSettings {
	return config.DebridProviderSettings{
		Name:         r.Name,
		Provider:     r.Provider,
		APIKey:       r.APIKey,
		Enabled:      true,
		ProxyEnabled: r.ProxyEnabled,
		ProxyURL:     r.ProxyURL,
	}
}

// ProfileWithPinStatus represents a profile with its PIN status
type ProfileWithPinStatus struct {
	ID                 string    `json:"id"`
	AccountID          string    `json:"accountId,omitempty"`
	Name               string    `json:"name"`
	Color              string    `json:"color,omitempty"`
	IconURL            string    `json:"iconUrl,omitempty"`
	HasPin             bool      `json:"hasPin"`
	HasIcon            bool      `json:"hasIcon"`
	IsKidsProfile      bool      `json:"isKidsProfile"`
	AllowShareLinks    bool      `json:"allowShareLinks"`
	ActivityPrivacy    string    `json:"activityPrivacy"`
	KidsMode           string    `json:"kidsMode,omitempty"`
	KidsMaxRating      string    `json:"kidsMaxRating,omitempty"`
	KidsMaxMovieRating string    `json:"kidsMaxMovieRating,omitempty"`
	KidsMaxTVRating    string    `json:"kidsMaxTVRating,omitempty"`
	KidsAllowedLists   []string  `json:"kidsAllowedLists,omitempty"`
	TraktAccountID     string    `json:"traktAccountId,omitempty"`
	MdblistAccountID   string    `json:"mdblistAccountId,omitempty"`
	SimklAccountID     string    `json:"simklAccountId,omitempty"`
	ScrobAccountID     string    `json:"scrobAccountId,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

// GetProfiles returns all profiles with their PIN status (for admin dashboard)
func (h *AdminUIHandler) GetProfiles(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)

	// Admin shows ALL profiles, regular accounts only see their own
	users := h.getScopedUsers(isAdmin, accountID)
	profiles := make([]ProfileWithPinStatus, len(users))
	for i, u := range users {
		profiles[i] = ProfileWithPinStatus{
			ID:                 u.ID,
			AccountID:          u.AccountID,
			Name:               u.Name,
			Color:              u.Color,
			IconURL:            u.IconURL,
			HasPin:             u.HasPin(),
			HasIcon:            u.HasIcon(),
			IsKidsProfile:      u.IsKidsProfile,
			AllowShareLinks:    u.AllowShareLinks,
			ActivityPrivacy:    models.NormalizeActivityPrivacy(u.ActivityPrivacy),
			KidsMode:           u.KidsMode,
			KidsMaxRating:      u.KidsMaxRating,
			KidsMaxMovieRating: u.KidsMaxMovieRating,
			KidsMaxTVRating:    u.KidsMaxTVRating,
			KidsAllowedLists:   u.KidsAllowedLists,
			TraktAccountID:     u.TraktAccountID,
			MdblistAccountID:   u.MdblistAccountID,
			SimklAccountID:     u.SimklAccountID,
			ScrobAccountID:     u.ScrobAccountID,
			CreatedAt:          u.CreatedAt,
			UpdatedAt:          u.UpdatedAt,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profiles)
}

// SetProfilePinRequest represents a request to set a profile's PIN
type SetProfilePinRequest struct {
	Pin string `json:"pin"`
}

// SetProfilePin sets a profile's PIN
func (h *AdminUIHandler) SetProfilePin(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetProfilePinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	user, err := h.usersService.SetPin(profileID, req.Pin)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "required") || strings.Contains(err.Error(), "at least") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		ActivityPrivacy:    models.NormalizeActivityPrivacy(user.ActivityPrivacy),
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// ClearProfilePin removes a profile's PIN
func (h *AdminUIHandler) ClearProfilePin(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	user, err := h.usersService.ClearPin(profileID)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		ActivityPrivacy:    models.NormalizeActivityPrivacy(user.ActivityPrivacy),
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// CreateProfileRequest represents a request to create a profile
type CreateProfileRequest struct {
	Name          string `json:"name"`
	Color         string `json:"color,omitempty"`
	AccountId     string `json:"accountId,omitempty"`
	IsKidsProfile bool   `json:"isKidsProfile,omitempty"`
	// CopyFrom is the ID of an existing person to start the new one from.
	CopyFrom string `json:"copyFrom,omitempty"`
	// CopyWatchData also copies watch history, progress, lists and hidden titles.
	CopyWatchData bool `json:"copyWatchData,omitempty"`
}
