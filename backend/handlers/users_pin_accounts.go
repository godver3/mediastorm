package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/internal/apierror"
	"novastream/internal/auth"
	"novastream/services/profileunlock"
	"novastream/services/users"

	"github.com/gorilla/mux"
)

// ClearIconURL removes the profile icon.
func (h *UsersHandler) ClearIconURL(w http.ResponseWriter, r *http.Request) {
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

	user, err := h.Service.ClearIconURL(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// ServeProfileIcon serves the profile icon image file.
func (h *UsersHandler) ServeProfileIcon(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	iconPath, err := h.Service.GetIconPath(id)
	if err != nil {
		if errors.Is(err, users.ErrUserNotFound) {
			http.Error(w, "profile not found", http.StatusNotFound)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	if iconPath == "" {
		http.Error(w, "no icon set for this profile", http.StatusNotFound)
		return
	}

	// Determine content type from extension
	contentType := "image/png"
	if strings.HasSuffix(iconPath, ".jpg") || strings.HasSuffix(iconPath, ".jpeg") {
		contentType = "image/jpeg"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeFile(w, r, iconPath)
}

func (h *UsersHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// SetPin sets or updates a user's PIN.
func (h *UsersHandler) SetPin(w http.ResponseWriter, r *http.Request) {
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
		Pin string `json:"pin"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.requirePinChangeAuthorization(w, r, id, false) {
		return
	}

	user, err := h.Service.SetPin(id, body.Pin)
	if err == nil && h.unlocks != nil {
		h.unlocks.RevokeProfile(id)
	}
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, users.ErrUserNotFound):
			status = http.StatusNotFound
		case errors.Is(err, users.ErrPinRequired), errors.Is(err, users.ErrPinTooShort):
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// requirePinChangeAuthorization lets an ordinary (non-kids) profile manage its
// own PIN without the account password when that cannot weaken a restriction:
// a first PIN only adds protection, and a valid unlock token for the profile
// proves its current PIN. A child knows a kids profile's own PIN, so kids
// profiles always need parental authorization, as do scoped sessions.
func (h *UsersHandler) requirePinChangeAuthorization(w http.ResponseWriter, r *http.Request, id string, clearing bool) bool {
	if user, ok := h.Service.Get(id); ok && !user.IsKidsProfile && auth.GetSessionScope(r) == "" {
		hasPin := h.Service.HasPin(id)
		if !hasPin && !clearing {
			return true
		}
		if hasPin && h.currentPinProven(r, id) {
			return true
		}
	}
	return h.parentAuthorization.Require(w, r)
}

// currentPinProven reports whether the request carries a valid unlock token,
// issued by PIN verification in this session, for the profile's current PIN.
func (h *UsersHandler) currentPinProven(r *http.Request, id string) bool {
	fingerprinter, ok := h.Service.(pinFingerprinter)
	session, hasSession := auth.GetSession(r)
	if h.unlocks == nil || !ok || !hasSession {
		return false
	}
	return h.unlocks.Validate(profileunlock.RequestTokens(r), session.Token, id, fingerprinter.PinFingerprint(id))
}

// ClearPin removes a user's PIN.
func (h *UsersHandler) ClearPin(w http.ResponseWriter, r *http.Request) {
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

	if !h.requirePinChangeAuthorization(w, r, id, true) {
		return
	}

	user, err := h.Service.ClearPin(id)
	if err == nil && h.unlocks != nil {
		h.unlocks.RevokeProfile(id)
	}
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// VerifyPin verifies a user's PIN.
func (h *UsersHandler) VerifyPin(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	var body struct {
		Pin string `json:"pin"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	err := h.Service.VerifyPin(id, body.Pin)
	if err != nil {
		switch {
		case errors.Is(err, users.ErrUserNotFound):
			apierror.Write(w, http.StatusNotFound, "profile_not_found", err.Error())
		case errors.Is(err, users.ErrPinInvalid):
			// Stays 401 with the original "invalid PIN" text: shipped Expo builds
			// detect a wrong PIN by status 401 and the tvOS client by the word
			// "pin" in the body. The session itself remains valid.
			code := apierror.CodePinInvalid
			if strings.TrimSpace(body.Pin) == "" {
				code = apierror.CodePinRequired
			}
			apierror.Write(w, http.StatusUnauthorized, code, err.Error())
		default:
			apierror.Write(w, http.StatusInternalServerError, "", err.Error())
		}
		return
	}

	resp := VerifyPinResponse{Valid: true}
	if h.unlocks != nil {
		if session, ok := auth.GetSession(r); ok && session.Token != "" {
			var ttl time.Duration
			if h.unlockTTL != nil {
				ttl = h.unlockTTL()
			}
			fingerprint := ""
			if fp, ok := h.Service.(pinFingerprinter); ok {
				fingerprint = fp.PinFingerprint(id)
			}
			token, expiresAt, issueErr := h.unlocks.Issue(profileunlock.IssueRequest{
				SessionToken:     session.Token,
				SessionExpiresAt: session.ExpiresAt,
				AccountID:        session.AccountID,
				ProfileID:        id,
				PinFingerprint:   fingerprint,
				TTL:              ttl,
			})
			if issueErr != nil {
				log.Printf("[users] failed to issue profile unlock for %s: %v", id, issueErr)
			} else {
				resp.UnlockToken = token
				resp.ExpiresAt = expiresAt.UTC().Format(time.RFC3339)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// SetTraktAccount associates a Trakt account with a user profile.
func (h *UsersHandler) SetTraktAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account (skip for master accounts)
	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		TraktAccountID string `json:"traktAccountId"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.canLinkIntegration(r, "trakt", body.TraktAccountID) {
		http.Error(w, "integration account not found", http.StatusNotFound)
		return
	}
	user, err := h.Service.SetTraktAccountID(id, body.TraktAccountID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// ClearTraktAccount removes the Trakt account association from a user profile.
func (h *UsersHandler) ClearTraktAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account (skip for master accounts)
	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	user, err := h.Service.ClearTraktAccountID(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// SetMdblistAccount associates an MDBList account with a user profile.
func (h *UsersHandler) SetMdblistAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account (skip for master accounts)
	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	var body struct {
		MdblistAccountID string `json:"mdblistAccountId"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !h.canLinkIntegration(r, "mdblist", body.MdblistAccountID) {
		http.Error(w, "integration account not found", http.StatusNotFound)
		return
	}
	user, err := h.Service.SetMdblistAccountID(id, body.MdblistAccountID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// ClearMdblistAccount removes the MDBList account association from a user profile.
func (h *UsersHandler) ClearMdblistAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := strings.TrimSpace(vars["userID"])
	if id == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return
	}

	// Verify profile belongs to the logged-in account (skip for master accounts)
	if !auth.IsMaster(r) {
		accountID := auth.GetAccountID(r)
		if !h.Service.BelongsToAccount(id, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	} else if !h.Service.Exists(id) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}

	user, err := h.Service.ClearMdblistAccountID(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}
