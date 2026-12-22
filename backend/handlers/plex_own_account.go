package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/mux"

	"novastream/internal/apierror"
	"novastream/internal/auth"
)

// PlexOwnAccounts links profiles with their users' own Plex accounts (the
// Plex bridge).
type PlexOwnAccounts interface {
	// Own describes a profile's link, for the account it belongs to.
	Own(profileID, accountID string) any
	LinkOwn(ctx context.Context, profileID, accountID string) (string, error)
	UnlinkOwn(ctx context.Context, profileID string) error
}

// PlexOwnAccountHandler lets users link, see and unlink their own Plex account
// for a profile of their account.
type PlexOwnAccountHandler struct {
	links PlexOwnAccounts
	users interface {
		BelongsToAccount(profileID, accountID string) bool
	}
}

func NewPlexOwnAccountHandler(links PlexOwnAccounts, users interface {
	BelongsToAccount(profileID, accountID string) bool
}) *PlexOwnAccountHandler {
	return &PlexOwnAccountHandler{links: links, users: users}
}

// profile is the profile in the path if it belongs to the signed-in account.
// That goes for the admin's account too: a Plex account is linked with a
// profile of one's own, never with someone else's.
func (h *PlexOwnAccountHandler) profile(w http.ResponseWriter, r *http.Request) (profileID, accountID string, ok bool) {
	profileID, accountID = mux.Vars(r)["userID"], auth.GetAccountID(r)
	if profileID == "" || accountID == "" || !h.users.BelongsToAccount(profileID, accountID) {
		apierror.Write(w, http.StatusNotFound, "profile_not_found", "profile not found")
		return "", "", false
	}
	return profileID, accountID, true
}

func (h *PlexOwnAccountHandler) answer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Get tells whether the profile is linked, or may be.
func (h *PlexOwnAccountHandler) Get(w http.ResponseWriter, r *http.Request) {
	if profile, account, ok := h.profile(w, r); ok {
		h.answer(w, h.links.Own(profile, account))
	}
}

// Link starts linking and names the plex.tv page where the user approves it.
func (h *PlexOwnAccountHandler) Link(w http.ResponseWriter, r *http.Request) {
	profile, account, ok := h.profile(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	url, err := h.links.LinkOwn(ctx, profile, account)
	if err != nil {
		apierror.Write(w, http.StatusConflict, "plex_link_failed", err.Error())
		return
	}
	h.answer(w, map[string]string{"url": url})
}

// Unlink ends the link, or the wait for the approval.
func (h *PlexOwnAccountHandler) Unlink(w http.ResponseWriter, r *http.Request) {
	profile, account, ok := h.profile(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	if err := h.links.UnlinkOwn(ctx, profile); err != nil {
		apierror.Write(w, http.StatusConflict, "plex_unlink_failed", err.Error())
		return
	}
	h.answer(w, h.links.Own(profile, account))
}
