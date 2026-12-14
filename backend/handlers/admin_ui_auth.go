package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/internal/profileaccess"

	"novastream/models"
)

// PropagateSettings propagates settings from global to all profiles+clients, or from a profile to its clients
func (h *AdminUIHandler) PropagateSettings(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	userID := r.URL.Query().Get("userId")

	if h.userSettingsService == nil {
		writeJSONError(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	// Load global settings
	globalSettings, err := h.configManager.Load()
	if err != nil {
		writeJSONError(w, "Failed to load global settings", http.StatusInternalServerError)
		return
	}

	// Build the filtering settings from global
	globalFilterSettings := models.FilterSettings{
		MaxSizeMovieGB:                         models.FloatPtr(globalSettings.Filtering.MaxSizeMovieGB),
		MaxSizeEpisodeGB:                       models.FloatPtr(globalSettings.Filtering.MaxSizeEpisodeGB),
		MaxResolution:                          models.StringPtr(globalSettings.Filtering.MaxResolution),
		HDRDVPolicy:                            models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy),
		RequiredTerms:                          globalSettings.Filtering.RequiredTerms,
		FilterOutTerms:                         globalSettings.Filtering.FilterOutTerms,
		PreferredTerms:                         globalSettings.Filtering.PreferredTerms,
		NonPreferredTerms:                      globalSettings.Filtering.NonPreferredTerms,
		PreferredScraper:                       models.StringPtr(globalSettings.Filtering.PreferredScraper),
		ServicePriority:                        models.StringPtr(string(globalSettings.Filtering.ServicePriority)),
		UnknownTrackPolicy:                     string(globalSettings.Filtering.UnknownTrackPolicy),
		AdaptivePlaybackEnabled:                models.BoolPtr(globalSettings.Filtering.AdaptivePlaybackEnabled),
		AdaptiveTargetBufferFactor:             models.FloatPtr(globalSettings.Filtering.AdaptiveTargetBufferFactor),
		RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(globalSettings.Filtering.RealDebridRestrictedTermsFilterEnabled),
	}

	var propagatedProfiles, propagatedClients int

	if userID == "" {
		// Propagate from global to all profiles and their clients
		allUsers := h.usersService.ListAll()
		for _, user := range allUsers {
			// Get or create user settings
			existingSettings, _ := h.userSettingsService.Get(user.ID)
			var newSettings models.UserSettings
			if existingSettings != nil {
				newSettings = *existingSettings
			} else {
				// Start with defaults
				propagateShelves := config.CloneShelfConfigs(globalSettings.HomeShelves.Shelves)
				newSettings = models.UserSettings{
					Playback: models.PlaybackSettings{
						PreferredPlayer:             globalSettings.Playback.PreferredPlayer,
						PreferredAudioLanguage:      globalSettings.Playback.PreferredAudioLanguage,
						PreferredSubtitleLanguage:   globalSettings.Playback.PreferredSubtitleLanguage,
						AllowedTrackLanguages:       models.StringSlicePtr(globalSettings.Playback.AllowedTrackLanguages),
						PreferredSubtitleMode:       globalSettings.Playback.PreferredSubtitleMode,
						PauseWhenAppInactive:        models.BoolPtr(globalSettings.Playback.PauseWhenAppInactive),
						UseLoadingScreen:            models.BoolPtr(globalSettings.Playback.UseLoadingScreen),
						SubtitleSize:                globalSettings.Playback.SubtitleSize,
						SubtitleColor:               globalSettings.Playback.SubtitleColor,
						SubtitleOpacity:             models.FloatPtr(globalSettings.Playback.SubtitleOpacity),
						SubtitleFont:                models.StringPtr(globalSettings.Playback.SubtitleFont),
						SubtitleBold:                models.BoolPtr(globalSettings.Playback.SubtitleBold),
						SubtitleOutlineEnabled:      models.BoolPtr(globalSettings.Playback.SubtitleOutlineEnabled),
						SubtitleOutlineColor:        globalSettings.Playback.SubtitleOutlineColor,
						SubtitleOutlineWeight:       models.FloatPtr(globalSettings.Playback.SubtitleOutlineWeight),
						SubtitleBackgroundEnabled:   models.BoolPtr(globalSettings.Playback.SubtitleBackgroundEnabled),
						SubtitleBackgroundColor:     globalSettings.Playback.SubtitleBackgroundColor,
						SubtitleBackgroundOpacity:   models.FloatPtr(globalSettings.Playback.SubtitleBackgroundOpacity),
						SeekForwardSeconds:          globalSettings.Playback.SeekForwardSeconds,
						SeekBackwardSeconds:         globalSettings.Playback.SeekBackwardSeconds,
						ForceAACTranscoding:         models.BoolPtr(globalSettings.Playback.ForceAACTranscoding),
						AutoPlayTrailersTV:          models.BoolPtr(globalSettings.Playback.AutoPlayTrailersTV),
						RewindOnResumeFromPause:     models.IntPtr(globalSettings.Playback.RewindOnResumeFromPause),
						RewindOnPlaybackStart:       models.IntPtr(globalSettings.Playback.RewindOnPlaybackStart),
						DisablePrequeue:             models.BoolPtr(globalSettings.Playback.DisablePrequeue),
						PrerollMode:                 globalSettings.Playback.PrerollMode,
						PrerollAssetID:              globalSettings.Playback.PrerollAssetID,
						PrerollMediaScope:           globalSettings.Playback.PrerollMediaScope,
						WatchlistAutoRemoveMovies:   globalSettings.Playback.WatchlistAutoRemoveMovies,
						WatchlistAutoRemoveShows:    globalSettings.Playback.WatchlistAutoRemoveShows,
						PrerollSkipIfPrequeueReady:  models.BoolPtr(globalSettings.Playback.PrerollSkipIfPrequeueReady),
						StreamMigrationEnabled:      models.BoolPtr(globalSettings.Playback.StreamMigrationEnabled),
						IgnoreDVCompatibilityCheck:  models.BoolPtr(globalSettings.Playback.IgnoreDVCompatibilityCheck),
						CreditsDetectionEnabled:     models.BoolPtr(globalSettings.Playback.CreditsDetectionEnabled),
						CreditsAutoSkip:             models.BoolPtr(globalSettings.Playback.CreditsAutoSkip || globalSettings.Playback.CreditsDetection),
						ScrobbleStartDelaySeconds:   models.IntPtr(globalSettings.Playback.ScrobbleStartDelaySeconds),
						MatchFrameRate:              models.BoolPtr(globalSettings.Playback.MatchFrameRate),
						LiveClosedCaptionExtraction: models.BoolPtr(globalSettings.Playback.LiveClosedCaptionExtraction),
						MaxResultsPerResolution:     models.IntPtr(globalSettings.Playback.MaxResultsPerResolution),
					},
					HomeShelves: models.HomeShelvesSettings{
						Shelves:                         propagateShelves,
						ExploreCardPosition:             string(globalSettings.HomeShelves.ExploreCardPosition),
						ItemCap:                         globalSettings.HomeShelves.ItemCap,
						HomeShelfFocusModel:             globalSettings.HomeShelves.HomeShelfFocusModel,
						DisableTvLandscapeCardExpansion: models.BoolPtr(globalSettings.HomeShelves.DisableTvLandscapeCardExpansion),
						HomeShelfScale:                  models.FloatPtr(globalSettings.HomeShelves.HomeShelfScale),
						HomeHeroScale:                   models.FloatPtr(globalSettings.HomeShelves.HomeHeroScale),
					},
				}
			}
			// Override filtering with global settings
			newSettings.Filtering = globalFilterSettings
			if err := h.userSettingsService.Update(user.ID, newSettings); err != nil {
				writeJSONError(w, "Failed to update user "+user.ID+": "+err.Error(), http.StatusInternalServerError)
				return
			}
			propagatedProfiles++

			// Also propagate to this user's clients
			if h.clientsService != nil && h.clientSettingsService != nil {
				clients := h.clientsService.ListByUser(user.ID)
				for _, client := range clients {
					// Delete person×device overrides so they inherit from profile
					_ = h.clientSettingsService.Delete(client.ID, user.ID)
					propagatedClients++
				}
			}
		}
	} else {
		// Propagate from profile to its clients only
		// Get the profile's effective settings
		profileSettings, err := h.userSettingsService.Get(userID)
		if err != nil {
			writeJSONError(w, "Failed to get profile settings: "+err.Error(), http.StatusInternalServerError)
			return
		}

		// If profile has no overrides, use global filtering settings
		filterSettingsToPropagate := globalFilterSettings
		if profileSettings != nil {
			filterSettingsToPropagate = profileSettings.Filtering
		}

		if h.clientsService != nil && h.clientSettingsService != nil {
			clients := h.clientsService.ListByUser(userID)
			for _, client := range clients {
				// Delete person×device overrides so they inherit from profile
				_ = h.clientSettingsService.Delete(client.ID, userID)
				propagatedClients++
			}
			// If we want to explicitly set settings on clients instead of just deleting overrides:
			// We delete them so they inherit, which is cleaner
			_ = filterSettingsToPropagate // Used for logging/future enhancement
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":            true,
		"propagatedProfiles": propagatedProfiles,
		"propagatedClients":  propagatedClients,
		"message":            fmt.Sprintf("Settings propagated to %d profiles and %d clients", propagatedProfiles, propagatedClients),
	})
}

// LoginPageData holds data for the login template
type LoginPageData struct {
	Error                 string
	RequirePasswordChange bool
	ServerBasePath        string
}

// IsAuthenticated checks if the request has a valid session (any account)
func (h *AdminUIHandler) IsAuthenticated(r *http.Request) bool {
	if h.sessionsService == nil {
		return false
	}

	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil {
		return false
	}

	_, err = h.sessionsService.Validate(cookie.Value)
	return err == nil
}

// IsMasterAuthenticated checks if the request has a valid master (admin) session
func (h *AdminUIHandler) IsMasterAuthenticated(r *http.Request) bool {
	if h.sessionsService == nil {
		return false
	}

	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil {
		return false
	}

	session, err := h.sessionsService.Validate(cookie.Value)
	if err != nil {
		return false
	}

	return session.IsMaster
}

// getSession retrieves the session from the request cookie
func (h *AdminUIHandler) getSession(r *http.Request) *models.Session {
	if h.sessionsService == nil {
		return nil
	}

	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil {
		return nil
	}

	session, err := h.sessionsService.Validate(cookie.Value)
	if err != nil {
		return nil
	}

	return &session
}

func (h *AdminUIHandler) shouldGateOnboarding(r *http.Request, session *models.Session) bool {
	if session == nil || !session.IsMaster || r.Method != http.MethodGet {
		return false
	}

	path := r.URL.Path
	if h.serverBasePath != "" {
		path = strings.TrimPrefix(path, h.serverBasePath)
		if path == "" {
			path = "/"
		}
	}

	if !strings.HasPrefix(path, "/admin") {
		return false
	}
	if path == "/admin/onboarding" || strings.HasPrefix(path, "/admin/api/") || path == "/admin/login" || path == "/admin/logout" {
		return false
	}

	status, err := h.buildOnboardingStatus()
	if err != nil {
		log.Printf("[admin] failed to evaluate onboarding gate: %v", err)
		return false
	}
	return status.NeedsOnboarding
}

// getPageRoleInfo returns IsAdmin, AccountID, BasePath, and Username based on session and request path
func (h *AdminUIHandler) getPageRoleInfo(r *http.Request) (isAdmin bool, accountID string, basePath string, username string) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		return false, "", h.serverBasePath + "/admin", ""
	}

	isAdmin = session.IsMaster
	accountID = session.AccountID

	// Get username from account
	if h.accountsService != nil {
		if account, ok := h.accountsService.Get(accountID); ok {
			username = account.Username
		}
	}

	// Determine base path from request URL, prepending server base path
	if strings.HasPrefix(r.URL.Path, "/account") {
		basePath = h.serverBasePath + "/account"
	} else {
		basePath = h.serverBasePath + "/admin"
	}

	return isAdmin, accountID, basePath, username
}

// getScopedUsers returns users scoped to the account (all users for admin, filtered for regular accounts)
func (h *AdminUIHandler) getScopedUsers(isAdmin bool, accountID string) []models.User {
	if h.usersService == nil {
		return nil
	}

	if isAdmin {
		return h.usersService.List()
	}

	// For non-admin, filter to only their profiles
	allUsers := h.usersService.List()
	var scopedUsers []models.User
	for _, u := range allUsers {
		if u.AccountID == accountID {
			scopedUsers = append(scopedUsers, u)
		}
	}
	return scopedUsers
}

// profileBelongsToAccount checks if a profile belongs to the given account
func (h *AdminUIHandler) profileBelongsToAccount(profileID, accountID string) bool {
	if h.usersService == nil {
		return false
	}
	return h.usersService.BelongsToAccount(profileID, accountID)
}

func (h *AdminUIHandler) canAccessOwnedIntegration(r *http.Request, ownerAccountID string, linkedUsers []models.User) bool {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if isAdmin || accountID == "" {
		return true
	}
	if ownerAccountID != "" {
		return ownerAccountID == accountID
	}
	// Preserve access to legacy integrations created before ownership metadata
	// existed when they are already linked to one of this account's profiles.
	linkedToAccount := false
	for _, user := range linkedUsers {
		if user.AccountID != accountID {
			return false
		}
		linkedToAccount = true
	}
	return linkedToAccount
}

func (h *AdminUIHandler) requireAdminScope(w http.ResponseWriter, r *http.Request) bool {
	isAdmin, _, _, _ := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return false
	}
	return true
}

func (h *AdminUIHandler) requireProfileScope(w http.ResponseWriter, r *http.Request, profileID string) (bool, string) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if isAdmin {
		return true, accountID
	}
	if !h.profileBelongsToAccount(profileID, accountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return false, accountID
	}
	return true, accountID
}

// RequireAuth is middleware that allows any authenticated account and passes session to context
func (h *AdminUIHandler) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	owned := profileaccess.Middleware(h.profileBelongsToAccount)(http.HandlerFunc(next))
	return func(w http.ResponseWriter, r *http.Request) {
		session := h.getSession(r)
		if session == nil {
			http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
			return
		}
		if session.Scope != "" {
			http.Error(w, "session not permitted for this endpoint", http.StatusForbidden)
			return
		}
		if h.shouldGateOnboarding(r, session) {
			http.Redirect(w, r, h.serverBasePath+"/admin/onboarding", http.StatusSeeOther)
			return
		}
		// Add session to context for handlers to use
		ctx := context.WithValue(r.Context(), adminSessionContextKey{}, session)
		// Also set auth context keys so shared handlers (e.g., usersHandler) can access account info
		ctx = context.WithValue(ctx, auth.ContextKeyAccountID, session.AccountID)
		ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, session.IsMaster)
		ctx = context.WithValue(ctx, auth.ContextKeySession, *session)
		owned.ServeHTTP(w, r.WithContext(ctx))
	}
}

// CaptureDebugLog accepts browser debug logs through the admin/account session-auth routes.
func (h *AdminUIHandler) CaptureDebugLog(w http.ResponseWriter, r *http.Request) {
	NewDebugHandler(log.Default()).Capture(w, r)
}

// RequireMasterAuth is middleware that only allows master (admin) accounts
func (h *AdminUIHandler) RequireMasterAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session := h.getSession(r)
		// Scoped sessions (share links) carry the creator's IsMaster flag but
		// must never unlock master-only admin routes.
		if session == nil || !session.IsMaster || session.Scope != "" {
			http.Error(w, "Admin access required", http.StatusForbidden)
			return
		}
		ctx := context.WithValue(r.Context(), adminSessionContextKey{}, session)
		// Also set auth context keys so shared handlers can access account info
		ctx = context.WithValue(ctx, auth.ContextKeyAccountID, session.AccountID)
		ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, session.IsMaster)
		next(w, r.WithContext(ctx))
	}
}
