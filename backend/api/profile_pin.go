package api

import (
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/internal/apierror"
	"novastream/internal/auth"
	"novastream/internal/profileaccess"
	"novastream/models"
	"novastream/services/profileunlock"
	"novastream/services/users"
)

// ProfileUnlockHeader and ProfileUnlockQueryParam carry profile unlock tokens;
// see profileunlock.Header and profileunlock.QueryParam.
const (
	ProfileUnlockHeader = profileunlock.Header
)

// profileIDQueryParams are the query parameters through which a profile id
// enters a request. "userId" is the legacy name for the same thing.
var profileIDQueryParams = []string{"profileId", "userId"}

// profileIDPathVars are the mux route variables that name a profile.
var profileIDPathVars = []string{"userID", "profileID"}

type profilePinUsers interface {
	BelongsToAccount(profileID, accountID string) bool
	HasPin(id string) bool
	PinFingerprint(id string) string
}

type profileUnlockValidator interface {
	Validate(unlockTokens []string, sessionToken, profileID, pinFingerprint string) bool
	Unlocked(sessionToken, profileID, pinFingerprint string) bool
}

// ProfileMiddlewares returns, in order, the checks every authenticated route
// runs on the profile a request names or leaves out. They must follow
// AccountAuthMiddleware. unlocks, policy and streamLimit may be nil.
func ProfileMiddlewares(usersSvc *users.Service, unlocks *profileunlock.Service, policy SecuritySettingsFunc, streamLimit func(profileID string) int) []mux.MiddlewareFunc {
	pins := unlocks != nil && policy != nil
	var usable profileaccess.Usable
	if pins {
		usable = UsableProfiles(usersSvc, unlocks, policy)
	}
	chain := []mux.MiddlewareFunc{
		profileaccess.RequireUsableProfile(usersSvc.ListForAccount, usable),
		profileaccess.DefaultKidsProfile(usersSvc.ListForAccount, usable),
		profileaccess.DefaultLimitedProfile(usersSvc.ListForAccount, usable, streamLimit),
		profileaccess.Middleware(usersSvc.BelongsToAccount),
		profileaccess.BlockKidsFromLiveTV(func(profileID string) bool {
			profile, ok := usersSvc.Get(profileID)
			return ok && profile.IsKidsProfile
		}),
	}
	if pins {
		chain = append(chain, ProfilePinMiddleware(usersSvc, unlocks, policy))
	}
	return chain
}

// UsableProfiles tells which profiles a session may use while the server
// enforces PINs: those without a PIN and those unlocked in this session.
func UsableProfiles(usersSvc profilePinUsers, unlocks profileUnlockValidator, policy SecuritySettingsFunc) profileaccess.Usable {
	return func(r *http.Request) func(models.User) bool {
		if !policy().EnforceProfilePins {
			return nil
		}
		session, _ := r.Context().Value(auth.ContextKeySession).(models.Session)
		return func(p models.User) bool {
			return !p.HasPin() || unlocks.Unlocked(session.Token, p.ID, usersSvc.PinFingerprint(p.ID))
		}
	}
}

// SecuritySettingsFunc returns the current security policy.
type SecuritySettingsFunc func() config.SecuritySettings

// CachedSecuritySettings loads security settings from the config manager at
// most once per ttl so per-request policy checks do not re-read settings.json.
func CachedSecuritySettings(manager *config.Manager, ttl time.Duration) SecuritySettingsFunc {
	var (
		mu       sync.Mutex
		cached   config.SecuritySettings
		loadedAt time.Time
		warned   bool
	)
	return func() config.SecuritySettings {
		mu.Lock()
		defer mu.Unlock()
		if !loadedAt.IsZero() && time.Since(loadedAt) < ttl {
			return cached
		}
		settings, err := manager.Load()
		if err != nil {
			if !warned {
				log.Printf("[profile-pin] failed to load security settings (keeping previous policy): %v", err)
				warned = true
			}
			loadedAt = time.Now()
			return cached
		}
		warned = false
		cached = settings.Security
		loadedAt = time.Now()
		return cached
	}
}

// ProfilePinMiddleware enforces server-side profile PINs when
// security.enforceProfilePins is on. It must run after AccountAuthMiddleware.
//
// A request "targets" a profile when a profile id appears in the route path
// ({userID} / {profileID}), in the profileId/userId query parameters, or in
// the top-level profileId/userId fields of a JSON body. When any targeted
// profile has a PIN, the request must carry a valid unlock token for it
// (X-Profile-Unlock header or profileUnlock query parameter), otherwise it is
// rejected with 403 {"error": "profile is locked", "code": "profile_locked"}.
// For a profile the server filled in (profileaccess.AssumedProfile) an unlock
// in this session is enough, because the client does not know about it.
//
// Exempt: CORS preflight, PIN verification, device registration, diagnostics
// log uploads, stream-scoped share
// sessions (bound to one resource by an already-authorised creator), and all
// requests while enforcement is off.
func ProfilePinMiddleware(usersSvc profilePinUsers, unlocks profileUnlockValidator, policy SecuritySettingsFunc) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		if usersSvc == nil || unlocks == nil || policy == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions || isProfilePinExemptPath(r) || !policy().EnforceProfilePins {
				next.ServeHTTP(w, r)
				return
			}
			session, _ := r.Context().Value(auth.ContextKeySession).(models.Session)
			if session.Scope == models.SessionScopeStream {
				next.ServeHTTP(w, r)
				return
			}

			r = profileaccess.WithResourceGuard(r, func(w http.ResponseWriter, request *http.Request, id string) bool {
				if id == "" || !usersSvc.HasPin(id) {
					return true
				}
				if unlocks.Validate(profileunlock.RequestTokens(request), session.Token, id, usersSvc.PinFingerprint(id)) {
					return true
				}
				apierror.Write(w, http.StatusForbidden, apierror.CodeProfileLocked, "profile is locked", map[string]string{"profileId": id})
				return false
			})
			profileIDs := requestProfileIDs(r)
			var locked []string
			for _, id := range profileIDs {
				// Profiles of other accounts are left to the ownership checks
				// downstream (404) so lock state is never revealed across accounts.
				if !session.IsMaster && !usersSvc.BelongsToAccount(id, session.AccountID) {
					continue
				}
				if usersSvc.HasPin(id) {
					locked = append(locked, id)
				}
			}
			if len(locked) == 0 {
				next.ServeHTTP(w, r)
				return
			}

			tokens := profileunlock.RequestTokens(r)
			for _, id := range locked {
				if id == profileaccess.AssumedProfile(r) && unlocks.Unlocked(session.Token, id, usersSvc.PinFingerprint(id)) {
					continue
				}
				if !unlocks.Validate(tokens, session.Token, id, usersSvc.PinFingerprint(id)) {
					apierror.Write(w, http.StatusForbidden, apierror.CodeProfileLocked, "profile is locked",
						map[string]string{"profileId": id})
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// isProfilePinExemptPath lists routes that carry a profile id but neither read
// nor change that profile's data, so they must work before a profile is
// unlocked.
func isProfilePinExemptPath(r *http.Request) bool {
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/users/") && strings.HasSuffix(path, "/pin/verify"):
		// PIN verification is how a profile gets unlocked.
		return true
	case path == "/api/clients/register":
		// Device registration records the last active profile at app start-up.
		return true
	case path == "/api/debug/log" || strings.HasPrefix(path, "/api/logs/"):
		// Diagnostics uploads must never be blocked.
		return true
	}
	return false
}

// requestProfileIDs returns the distinct profile ids a request refers to.
func requestProfileIDs(r *http.Request) []string {
	seen := make(map[string]struct{})
	var ids []string
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		ids = append(ids, value)
	}

	vars := mux.Vars(r)
	for _, key := range profileIDPathVars {
		add(vars[key])
	}
	query := r.URL.Query()
	for _, key := range profileIDQueryParams {
		for _, value := range query[key] {
			add(value)
		}
	}
	for _, value := range profileaccess.BodyProfileIDs(r) {
		add(value)
	}
	return ids
}
