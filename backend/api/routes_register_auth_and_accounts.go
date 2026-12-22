package api

import (
	"net/http"
	"time"

	"novastream/config"
	"novastream/handlers"
	"novastream/internal/profileaccess"

	"golang.org/x/time/rate"
)

func (rr *routeRegistration) registerAuthAndAccounts() {
	var options registerOptions
	for _, opt := range rr.opts {
		if opt != nil {
			opt(&options)
		}
	}
	if rr.videoHandler != nil && rr.liveHandler != nil {
		rr.videoHandler.SetLiveChannelProvider(rr.liveHandler)
	}
	rr.api = rr.r.PathPrefix("/api").Subrouter()

	// Add CORS middleware to API subrouter
	rr.api.Use(corsMiddleware)
	rr.api.Use(apiSecurityMiddleware)

	// Rate limiters for auth endpoints
	loginLimiter := NewIPRateLimiter(rate.Every(12*time.Second), 5)     // 5/min per IP
	defaultPwLimiter := NewIPRateLimiter(rate.Every(6*time.Second), 10) // 10/min per IP
	rr.profileCreateLimiter = NewIPRateLimiter(rate.Every(12*time.Second), 5)
	passwordVerifyLimiter := NewIPRateLimiter(rate.Every(12*time.Second), 5)
	// PINs are short; once the server enforces them, guessing must be throttled.
	rr.pinVerifyLimiter = NewIPRateLimiter(rate.Every(6*time.Second), 10)

	// Rate limiters for resource-intensive endpoints (spawn FFmpeg processes)
	rr.probeLimiter = NewIPRateLimiter(rate.Every(6*time.Second), 10)    // 10/min per IP
	rr.hlsStartLimiter = NewIPRateLimiter(rate.Every(12*time.Second), 5) // 5/min per IP
	rr.liveStartLimiter = newLiveStartLimiter()
	watchRoomInviteLimiter := NewIPRateLimiter(rate.Every(6*time.Second), 10)

	// Auth routes (no authentication required)
	authHandler := handlers.NewAuthHandler(rr.accountsSvc, rr.sessionsSvc)
	if options.unlocks != nil {
		authHandler.SetProfileUnlocks(options.unlocks)
		if rr.usersHandler != nil {
			security := options.security
			rr.usersHandler.SetProfileUnlocks(options.unlocks, func() time.Duration {
				if security == nil {
					return time.Duration(config.DefaultProfileUnlockTTLHours) * time.Hour
				}
				return security().ProfileUnlockTTL()
			})
		}
	}
	rr.api.HandleFunc("/auth/login", RateLimitHandlerFunc(loginLimiter, authHandler.Login)).Methods(http.MethodPost)
	rr.api.HandleFunc("/auth/login", authHandler.Options).Methods(http.MethodOptions)
	rr.api.HandleFunc("/auth/me", authHandler.Me).Methods(http.MethodGet)
	rr.api.HandleFunc("/auth/me", authHandler.Options).Methods(http.MethodOptions)
	rr.api.HandleFunc("/auth/refresh", authHandler.Refresh).Methods(http.MethodPost)
	rr.api.HandleFunc("/auth/refresh", authHandler.Options).Methods(http.MethodOptions)
	rr.api.HandleFunc("/auth/password", authHandler.ChangePassword).Methods(http.MethodPut)
	rr.api.HandleFunc("/auth/password", authHandler.Options).Methods(http.MethodOptions)

	// Check if master account has default password (public endpoint for warning)
	accountsHandler := handlers.NewAccountsHandler(rr.accountsSvc, rr.sessionsSvc, rr.usersSvc)
	rr.api.HandleFunc("/auth/default-password", RateLimitHandlerFunc(defaultPwLimiter, accountsHandler.HasDefaultPassword)).Methods(http.MethodGet)
	rr.api.HandleFunc("/auth/default-password", accountsHandler.Options).Methods(http.MethodOptions)

	// Profile icon endpoint (public - needed for Image components that can't send auth headers)
	// Must be registered before protected routes to avoid auth middleware
	rr.api.HandleFunc("/users/{userID}/icon", rr.usersHandler.ServeProfileIcon).Methods(http.MethodGet)
	rr.api.HandleFunc("/users/{userID}/icon", handleOptions).Methods(http.MethodOptions)
	rr.api.HandleFunc("/branding", rr.settingsHandler.GetPublicBranding).Methods(http.MethodGet)
	rr.api.HandleFunc("/branding", handleOptions).Methods(http.MethodOptions)
	rr.api.HandleFunc("/debug/speed-test", handlers.ServeSpeedTest).Methods(http.MethodGet, http.MethodHead)
	rr.api.HandleFunc("/debug/speed-test", handleOptions).Methods(http.MethodOptions)
	registerWatchPartyGuestRoutes(rr.api, rr.watchPartyHandler)

	if rr.videoHandler != nil {
		rr.api.Handle("/video/internal-stream", directLoopbackOnlyMiddleware(http.HandlerFunc(rr.videoHandler.StreamVideo))).Methods(http.MethodGet, http.MethodHead, http.MethodOptions)
	}

	// A credential-free LAN probe must be registered before the protected catch-all.
	if rr.remoteAccessHandler != nil {
		rr.api.HandleFunc("/remote-access/identity", rr.remoteAccessHandler.Identity).Methods(http.MethodGet)
	}

	// Protected routes - require authentication
	rr.protected = rr.api.PathPrefix("").Subrouter()
	rr.protected.Use(AccountAuthMiddleware(rr.sessionsSvc, rr.accountsSvc))
	if rr.usersSvc != nil {
		rr.protected.Use(profileaccess.DefaultKidsProfile(rr.usersSvc.ListForAccount))
		rr.protected.Use(profileaccess.Middleware(rr.usersSvc.BelongsToAccount))
		rr.protected.Use(profileaccess.BlockKidsFromLiveTV(func(profileID string) bool {
			profile, ok := rr.usersSvc.Get(profileID)
			return ok && profile.IsKidsProfile
		}))
	}
	if options.unlocks != nil && rr.usersSvc != nil && options.security != nil {
		rr.protected.Use(ProfilePinMiddleware(rr.usersSvc, options.unlocks, options.security))
	}

	if options.qualityPresets != nil {
		rr.protected.HandleFunc("/quality-presets", options.qualityPresets.ClientList).Methods(http.MethodGet)
		rr.protected.HandleFunc("/quality-presets", handleOptions).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/quality-presets/assign", options.qualityPresets.Assign).Methods(http.MethodPut)
		rr.protected.HandleFunc("/quality-presets/assign", handleOptions).Methods(http.MethodOptions)
	}

	// Logout requires a valid session to prevent unauthenticated session revocation
	rr.protected.HandleFunc("/auth/logout", authHandler.Logout).Methods(http.MethodPost)
	rr.protected.HandleFunc("/auth/logout", authHandler.Options).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/auth/verify-password", RateLimitHandlerFunc(passwordVerifyLimiter, authHandler.VerifyPassword)).Methods(http.MethodPost)
	rr.protected.HandleFunc("/auth/verify-password", authHandler.Options).Methods(http.MethodOptions)

	if rr.remoteAccessHandler != nil {
		rr.api.HandleFunc("/remote-access/invites/resolve", rr.remoteAccessHandler.ResolveInvite).Methods(http.MethodPost)
		rr.api.HandleFunc("/remote-access/invites/resolve", rr.remoteAccessHandler.Options).Methods(http.MethodOptions)
		rr.api.HandleFunc("/remote-access/invites/claim", rr.remoteAccessHandler.ClaimInvite).Methods(http.MethodPost)
		rr.api.HandleFunc("/remote-access/invites/claim", rr.remoteAccessHandler.Options).Methods(http.MethodOptions)
		rr.api.HandleFunc("/remote-access/pairings/credential", rr.remoteAccessHandler.UpgradePairingCredential).Methods(http.MethodPost)
		rr.api.HandleFunc("/remote-access/pairings/credential", rr.remoteAccessHandler.Options).Methods(http.MethodOptions)

		rr.protected.HandleFunc("/remote-access/status", rr.remoteAccessHandler.Status).Methods(http.MethodGet)
		rr.protected.HandleFunc("/remote-access/status", rr.remoteAccessHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/remote-access/invites/claimed", rr.remoteAccessHandler.ResolveClaimedInvite).Methods(http.MethodGet)
		rr.protected.HandleFunc("/remote-access/invites/claimed", rr.remoteAccessHandler.Options).Methods(http.MethodOptions)

		remoteAccessMaster := rr.protected.PathPrefix("/remote-access").Subrouter()
		remoteAccessMaster.Use(MasterOnlyMiddleware())
		remoteAccessMaster.HandleFunc("/invites", rr.remoteAccessHandler.ListInvites).Methods(http.MethodGet)
		remoteAccessMaster.HandleFunc("/invites", rr.remoteAccessHandler.CreateInvite).Methods(http.MethodPost)
		remoteAccessMaster.HandleFunc("/invites", rr.remoteAccessHandler.Options).Methods(http.MethodOptions)
		remoteAccessMaster.HandleFunc("/invites/{inviteID}", rr.remoteAccessHandler.RevokeInvite).Methods(http.MethodDelete)
		remoteAccessMaster.HandleFunc("/invites/{inviteID}", rr.remoteAccessHandler.Options).Methods(http.MethodOptions)
	}

	// Account management routes (master only)
	masterOnly := rr.protected.PathPrefix("/accounts").Subrouter()
	masterOnly.Use(MasterOnlyMiddleware())
	masterOnly.HandleFunc("", accountsHandler.List).Methods(http.MethodGet)
	masterOnly.HandleFunc("", accountsHandler.Create).Methods(http.MethodPost)
	masterOnly.HandleFunc("", accountsHandler.Options).Methods(http.MethodOptions)
	masterOnly.HandleFunc("/{accountID}", accountsHandler.Get).Methods(http.MethodGet)
	masterOnly.HandleFunc("/{accountID}", accountsHandler.Rename).Methods(http.MethodPatch)
	masterOnly.HandleFunc("/{accountID}", accountsHandler.Delete).Methods(http.MethodDelete)
	masterOnly.HandleFunc("/{accountID}", accountsHandler.Options).Methods(http.MethodOptions)
	masterOnly.HandleFunc("/{accountID}/password", accountsHandler.ResetPassword).Methods(http.MethodPut)
	masterOnly.HandleFunc("/{accountID}/password", accountsHandler.Options).Methods(http.MethodOptions)
	masterOnly.HandleFunc("/{accountID}/max-streams", accountsHandler.SetMaxStreams).Methods(http.MethodPut)
	masterOnly.HandleFunc("/{accountID}/max-streams", accountsHandler.Options).Methods(http.MethodOptions)

	// Profile reassignment (master only)
	masterOnly2 := rr.protected.PathPrefix("/profiles").Subrouter()
	masterOnly2.Use(MasterOnlyMiddleware())
	masterOnly2.HandleFunc("/{profileID}/reassign", accountsHandler.ReassignProfile).Methods(http.MethodPost)
	masterOnly2.HandleFunc("/{profileID}/reassign", accountsHandler.Options).Methods(http.MethodOptions)

	// Profile ownership middleware for user routes
	rr.profileProtected = rr.protected.PathPrefix("/users").Subrouter()
	rr.profileProtected.Use(ProfileOwnershipMiddleware(rr.usersSvc))
	if options.plexOwnAccounts != nil {
		rr.registerPlexOwnAccounts(options.plexOwnAccounts)
	}
	if rr.watchRoomsHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms", rr.watchRoomsHandler.Create).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/account-invites", RateLimitHandlerFunc(watchRoomInviteLimiter, rr.watchRoomsHandler.InviteAccount)).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/account-invites", rr.watchRoomsHandler.RoomAccountInvitations).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/account-invites", rr.watchRoomsHandler.Options).Methods(http.MethodOptions)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/account-invites/{inviteID}", rr.watchRoomsHandler.RevokeAccountInvitation).Methods(http.MethodDelete)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/account-invites/{inviteID}", rr.watchRoomsHandler.Options).Methods(http.MethodOptions)
		rr.profileProtected.HandleFunc("/{userID}/watch-room-account-invitations/{inviteID}/accept", rr.watchRoomsHandler.AcceptAccountInvitation).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-room-account-invitations/{inviteID}/accept", rr.watchRoomsHandler.Options).Methods(http.MethodOptions)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/invitations", rr.watchRoomsHandler.Invitations).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}", rr.watchRoomsHandler.Get).Methods(http.MethodGet)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/join", rr.watchRoomsHandler.Join).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/ready", rr.watchRoomsHandler.Ready).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/state", rr.watchRoomsHandler.State).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/heartbeat", rr.watchRoomsHandler.Heartbeat).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/leave", rr.watchRoomsHandler.Leave).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/end", rr.watchRoomsHandler.End).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}", rr.watchRoomsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/watch-room-account-invitations", rr.watchRoomsHandler.AccountInvitations).Methods(http.MethodGet)
		rr.protected.HandleFunc("/watch-room-account-invitations", rr.watchRoomsHandler.Options).Methods(http.MethodOptions)
		rr.protected.HandleFunc("/watch-room-account-invitations/{inviteID}/decline", rr.watchRoomsHandler.DeclineAccountInvitation).Methods(http.MethodPost)
		rr.protected.HandleFunc("/watch-room-account-invitations/{inviteID}/decline", rr.watchRoomsHandler.Options).Methods(http.MethodOptions)
	}
	if rr.watchPartyHandler != nil {
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/external-invite", RateLimitHandlerFunc(watchRoomInviteLimiter, rr.watchPartyHandler.CreateInvitation)).Methods(http.MethodPost)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/external-invite", rr.watchPartyHandler.RevokeInvitation).Methods(http.MethodDelete)
		rr.profileProtected.HandleFunc("/{userID}/watch-rooms/{roomID}/external-source", rr.watchPartyHandler.BindSource).Methods(http.MethodPost)
	}

	// Settings routes - GET for all authenticated, PUT/POST for master only
	rr.protected.HandleFunc("/settings", rr.settingsHandler.GetSettings).Methods(http.MethodGet)
	rr.protected.HandleFunc("/settings", handleOptions).Methods(http.MethodOptions)

	settingsWriteRouter := rr.protected.PathPrefix("/settings").Subrouter()
	settingsWriteRouter.Use(MasterOnlyMiddleware())
	settingsWriteRouter.HandleFunc("", rr.settingsHandler.PutSettings).Methods(http.MethodPut)
	settingsWriteRouter.HandleFunc("/cache/clear", rr.settingsHandler.ClearMetadataCache).Methods(http.MethodPost)
	settingsWriteRouter.HandleFunc("/cache/clear", handleOptions).Methods(http.MethodOptions)
	settingsWriteRouter.HandleFunc("/branding/{slot}/image", rr.settingsHandler.GetBrandingImageStatus).Methods(http.MethodGet)
	settingsWriteRouter.HandleFunc("/branding/{slot}/image", rr.settingsHandler.UploadBrandingImage).Methods(http.MethodPost)
	settingsWriteRouter.HandleFunc("/branding/{slot}/image", rr.settingsHandler.DeleteBrandingImage).Methods(http.MethodDelete)
	settingsWriteRouter.HandleFunc("/branding/{slot}/image", handleOptions).Methods(http.MethodOptions)

	// Content discovery and metadata (all authenticated users)
	rr.protected.HandleFunc("/discover/new", rr.metadataHandler.DiscoverNew).Methods(http.MethodGet)
	rr.protected.HandleFunc("/discover/new", handleOptions).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/lists/custom", rr.metadataHandler.CustomList).Methods(http.MethodGet)
	rr.protected.HandleFunc("/lists/custom", handleOptions).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/lists/trakt", rr.metadataHandler.TraktList).Methods(http.MethodGet)
	rr.protected.HandleFunc("/lists/trakt", handleOptions).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/lists/simkl", rr.metadataHandler.SimklList).Methods(http.MethodGet)
	rr.protected.HandleFunc("/lists/simkl", handleOptions).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/lists/letterboxd", rr.metadataHandler.LetterboxdList).Methods(http.MethodGet)
	rr.protected.HandleFunc("/lists/letterboxd", handleOptions).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/lists/tmdb", rr.metadataHandler.TMDBList).Methods(http.MethodGet)
	rr.protected.HandleFunc("/lists/tmdb", handleOptions).Methods(http.MethodOptions)
	rr.protected.HandleFunc("/lists/tmdb/sources", rr.metadataHandler.TMDBSources).Methods(http.MethodGet)
}
