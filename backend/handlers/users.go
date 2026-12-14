package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/internal/parentauth"
	"novastream/models"
	"novastream/services/profileunlock"
	"novastream/services/users"

	"github.com/gorilla/mux"
)

type usersService interface {
	List() []models.User
	ListForAccount(accountID string) []models.User
	Create(name string) (models.User, error)
	CreateForAccount(accountID, name string) (models.User, error)
	BelongsToAccount(profileID, accountID string) bool
	Get(id string) (models.User, bool)
	Rename(id, name string) (models.User, error)
	SetColor(id, color string) (models.User, error)
	SetIconURL(id, iconURL string) (models.User, error)
	SetIconFile(id string, data []byte, contentType string) (models.User, error)
	ClearIconURL(id string) (models.User, error)
	GetIconPath(id string) (string, error)
	Delete(id string) error
	Exists(id string) bool
	SetPin(id, pin string) (models.User, error)
	ClearPin(id string) (models.User, error)
	VerifyPin(id, pin string) error
	HasPin(id string) bool
	SetMdblistAccountID(id, mdblistAccountID string) (models.User, error)
	ClearMdblistAccountID(id string) (models.User, error)
	SetTraktAccountID(id, traktAccountID string) (models.User, error)
	ClearTraktAccountID(id string) (models.User, error)
	SetSimklAccountID(id, simklAccountID string) (models.User, error)
	ClearSimklAccountID(id string) (models.User, error)
	SetScrobAccountID(id, scrobAccountID string) (models.User, error)
	ClearScrobAccountID(id string) (models.User, error)
	SetPlexAccountID(id, plexAccountID string) (models.User, error)
	ClearPlexAccountID(id string) (models.User, error)
	SetKidsProfile(id string, isKids bool) (models.User, error)
	SetKidsMode(id, mode string) (models.User, error)
	SetKidsMaxRating(id, rating string) (models.User, error)
	SetKidsMaxMovieRating(id, rating string) (models.User, error)
	SetKidsMaxTVRating(id, rating string) (models.User, error)
	SetKidsAllowedLists(id string, lists []string) (models.User, error)
	AddKidsAllowedList(id, listURL string) (models.User, error)
	RemoveKidsAllowedList(id, listURL string) (models.User, error)
}

var _ usersService = (*users.Service)(nil)

type UsersHandler struct {
	Service             usersService
	accounts            accountPasswordVerifier
	parentAuthorization *parentauth.Guard
	configManager       *config.Manager
	unlocks             profileUnlockIssuer
	unlockTTL           func() time.Duration
}

// profileUnlockIssuer issues and revokes server-side profile unlock tokens.
type profileUnlockIssuer interface {
	Issue(req profileunlock.IssueRequest) (string, time.Time, error)
	Validate(unlockTokens []string, sessionToken, profileID, pinFingerprint string) bool
	RevokeProfile(profileID string)
}

type pinFingerprinter interface {
	PinFingerprint(id string) string
}

// SetProfileUnlocks enables unlock-token issuance on PIN verification. ttl
// returns the configured unlock lifetime (0 = session lifetime).
func (h *UsersHandler) SetProfileUnlocks(unlocks profileUnlockIssuer, ttl func() time.Duration) {
	h.unlocks = unlocks
	h.unlockTTL = ttl
}

// VerifyPinResponse is returned by POST /api/users/{id}/pin/verify.
type VerifyPinResponse struct {
	Valid bool `json:"valid"`
	// UnlockToken proves the PIN was verified for this profile within the
	// calling session. Send it as X-Profile-Unlock (or ?profileUnlock=).
	UnlockToken string `json:"unlockToken,omitempty"`
	// ExpiresAt is when UnlockToken stops working (RFC 3339, UTC).
	ExpiresAt string `json:"expiresAt,omitempty"`
}

type accountPasswordVerifier interface {
	Get(id string) (models.Account, bool)
	Authenticate(username, password string) (models.Account, error)
}

func NewUsersHandler(service usersService, accountServices ...accountPasswordVerifier) *UsersHandler {
	handler := &UsersHandler{Service: service}
	if len(accountServices) > 0 {
		handler.accounts = accountServices[0]
		handler.parentAuthorization = parentauth.New(accountServices[0])
	}
	return handler
}

func (h *UsersHandler) SetConfigManager(configManager *config.Manager) {
	h.configManager = configManager
}

func (h *UsersHandler) canLinkIntegration(r *http.Request, kind, integrationID string) bool {
	if auth.IsMaster(r) || auth.GetAccountID(r) == "" {
		return true
	}
	if strings.TrimSpace(integrationID) == "" {
		return false
	}
	// Production wiring always supplies the config manager. Permit direct
	// handler invocations without one so isolated callers retain old behavior.
	if h.configManager == nil {
		return true
	}
	settings, err := h.configManager.Load()
	if err != nil {
		return false
	}
	accountID := auth.GetAccountID(r)
	switch kind {
	case "plex":
		account := settings.Plex.GetAccountByID(integrationID)
		return account != nil && account.OwnerAccountID == accountID
	case "trakt":
		account := settings.Trakt.GetAccountByID(integrationID)
		return account != nil && account.OwnerAccountID == accountID
	case "mdblist":
		account := settings.MDBList.GetAccountByID(integrationID)
		if account == nil {
			return false
		}
		if account.OwnerAccountID != "" {
			return account.OwnerAccountID == accountID
		}
		linkedToAccount := false
		for _, profile := range h.Service.List() {
			if profile.MdblistAccountID != integrationID {
				continue
			}
			if profile.AccountID != accountID {
				return false
			}
			linkedToAccount = true
		}
		return linkedToAccount
	case "simkl":
		account := settings.Simkl.GetAccountByID(integrationID)
		if account == nil {
			return false
		}
		if account.OwnerAccountID != "" {
			return account.OwnerAccountID == accountID
		}
		linkedToAccount := false
		for _, profile := range h.Service.List() {
			if profile.SimklAccountID != integrationID {
				continue
			}
			if profile.AccountID != accountID {
				return false
			}
			linkedToAccount = true
		}
		return linkedToAccount
	case "scrob":
		account := settings.Scrob.GetAccountByID(integrationID)
		return account != nil && account.OwnerAccountID == accountID
	}
	return false
}

func (h *UsersHandler) List(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// All accounts (including master) only see their own profiles in the frontend app
	// Admin web UI uses a separate endpoint (/admin/api/profiles) to see all profiles
	accountID := auth.GetAccountID(r)
	json.NewEncoder(w).Encode(h.Service.ListForAccount(accountID))
}

func (h *UsersHandler) Create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	accountID := auth.GetAccountID(r)
	if h.accounts == nil {
		http.Error(w, "account authentication is unavailable", http.StatusInternalServerError)
		return
	}
	account, ok := h.accounts.Get(accountID)
	if !ok {
		http.Error(w, "account not found", http.StatusUnauthorized)
		return
	}
	verified, err := h.accounts.Authenticate(account.Username, body.Password)
	if err != nil || verified.ID != accountID {
		http.Error(w, "invalid account password", http.StatusUnauthorized)
		return
	}

	// Create the profile only after re-authenticating the logged-in account.
	user, err := h.Service.CreateForAccount(accountID, body.Name)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, users.ErrNameRequired):
			status = http.StatusBadRequest
		case errors.Is(err, users.ErrStorageDirRequired):
			status = http.StatusInternalServerError
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(user)
}

func (h *UsersHandler) Rename(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account
	accountID := auth.GetAccountID(r)
	if !h.Service.BelongsToAccount(id, accountID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		Name string `json:"name"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.Service.Rename(id, body.Name)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, users.ErrNameRequired):
			status = http.StatusBadRequest
		case errors.Is(err, users.ErrUserNotFound):
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

func (h *UsersHandler) Delete(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account
	accountID := auth.GetAccountID(r)
	if !h.Service.BelongsToAccount(id, accountID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	if rejectScheduledTaskProfileDeletion(w, h.configManager, id) {
		return
	}

	if !h.parentAuthorization.Require(w, r) {
		return
	}

	if err := h.Service.Delete(id); err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, users.ErrUserNotFound):
			status = http.StatusNotFound
		case strings.Contains(err.Error(), "cannot delete the last user"):
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *UsersHandler) SetColor(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account
	accountID := auth.GetAccountID(r)
	if !h.Service.BelongsToAccount(id, accountID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		Color string `json:"color"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.Service.SetColor(id, body.Color)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, users.ErrInvalidColor) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// SetIconURL downloads an image from the provided URL and sets it as the profile icon.
func (h *UsersHandler) SetIconURL(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account
	accountID := auth.GetAccountID(r)
	if !h.Service.BelongsToAccount(id, accountID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		IconURL string `json:"iconUrl"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.Service.SetIconURL(id, body.IconURL)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, users.ErrUserNotFound):
			status = http.StatusNotFound
		case errors.Is(err, users.ErrInvalidIconURL):
			status = http.StatusBadRequest
		case errors.Is(err, users.ErrInvalidImageFormat):
			status = http.StatusBadRequest
		case errors.Is(err, users.ErrIconDownloadFailed):
			status = http.StatusBadGateway
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// UploadProfileIcon accepts a multipart form upload and sets it as the profile icon.
func (h *UsersHandler) UploadProfileIcon(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account
	accountID := auth.GetAccountID(r)
	if !h.Service.BelongsToAccount(id, accountID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	// Parse multipart form with 5MB limit
	if err := r.ParseMultipartForm(5 << 20); err != nil {
		http.Error(w, "file too large or invalid form", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("icon")
	if err != nil {
		http.Error(w, "icon file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	// Read file data
	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "failed to read file", http.StatusInternalServerError)
		return
	}

	// Get content type from header or detect from file
	contentType := header.Header.Get("Content-Type")
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = http.DetectContentType(data)
	}

	user, err := h.Service.SetIconFile(id, data, contentType)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, users.ErrUserNotFound):
			status = http.StatusNotFound
		case errors.Is(err, users.ErrInvalidImageFormat):
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}
