package api

import (
	"net/http"
	"time"

	"golang.org/x/time/rate"

	"novastream/handlers"
)

// WithPlexOwnAccounts lets users link their own Plex account with a profile of
// theirs (Plex bridge).
func WithPlexOwnAccounts(h *handlers.PlexOwnAccountHandler) RegisterOption {
	return func(o *registerOptions) { o.plexOwnAccounts = h }
}

func (rr *routeRegistration) registerPlexOwnAccounts(h *handlers.PlexOwnAccountHandler) {
	const path = "/{userID}/plex-account"
	linkLimiter := NewIPRateLimiter(rate.Every(6*time.Second), 10) // each asks plex.tv for a PIN
	rr.profileProtected.HandleFunc(path, h.Get).Methods(http.MethodGet)
	rr.profileProtected.HandleFunc(path, h.Unlink).Methods(http.MethodDelete)
	rr.profileProtected.HandleFunc(path, handleOptions).Methods(http.MethodOptions)
	rr.profileProtected.HandleFunc(path+"/link", RateLimitHandlerFunc(linkLimiter, h.Link)).Methods(http.MethodPost)
	rr.profileProtected.HandleFunc(path+"/link", handleOptions).Methods(http.MethodOptions)
}
