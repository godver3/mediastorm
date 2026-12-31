package profileaccess

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/gorilla/mux"

	"novastream/internal/apierror"
	"novastream/internal/auth"
	"novastream/models"
)

// Leaving the profile out of a request must never allow more than naming one
// would. The middlewares here and in kids_default.go fill in a profile for
// such requests, chosen from the profiles the session could have named.
//
// An unlock counts for the whole session here: until it expires, a request
// without a profile may do what the unlocked profile may, even after the
// device has switched to another one. The clients send an unlock token only
// for the profiles a request names, so it cannot be asked for.

// Usable returns which of the account's profiles the request's session may
// use without entering a PIN first, or nil while the server does not enforce
// PINs and any profile may be named.
type Usable func(r *http.Request) func(profile models.User) bool

func (u Usable) forRequest(r *http.Request) func(models.User) bool {
	if u == nil {
		return nil
	}
	return u(r)
}

func usableOnly(profiles []models.User, allowed func(models.User) bool) []models.User {
	if allowed == nil {
		return profiles
	}
	var usable []models.User
	for _, p := range profiles {
		if allowed(p) {
			usable = append(usable, p)
		}
	}
	return usable
}

// RequireUsableProfile refuses content and playback requests that name no
// profile while every profile of the account is locked, since naming any of
// them would be refused too. The answer carries no profile id: the client
// knows which profile it is showing, the server does not.
func RequireUsableProfile(list func(accountID string) []models.User, usable Usable) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		if list == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions || auth.IsMaster(r) || auth.IsShareLinkRequest(r) || !needsProfilePath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			allowed, accountID := usable.forRequest(r), auth.GetAccountID(r)
			if allowed == nil || accountID == "" || namesProfile(r) || len(BodyProfileIDs(r)) > 0 {
				next.ServeHTTP(w, r)
				return
			}
			if profiles := list(accountID); len(profiles) > 0 && len(usableOnly(profiles, allowed)) == 0 {
				apierror.Write(w, http.StatusForbidden, apierror.CodeProfileLocked, "profile is locked")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func needsProfilePath(path string) bool {
	if KidsContentPath(path) || KidsLiveTVPath(path) || vodStartPath(path) {
		return true
	}
	return strings.HasSuffix(path, "/api/playback/resolve") || strings.HasSuffix(path, "/api/playback/resolve-batch") ||
		strings.HasSuffix(path, "/api/indexers/search")
}

type assumedProfileKey struct{}

func withAssumedProfile(r *http.Request, id string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), assumedProfileKey{}, id))
}

// AssumedProfile returns the profile the server filled in for a request that
// named none, or "". The client cannot know to send an unlock token for it.
func AssumedProfile(r *http.Request) string {
	id, _ := r.Context().Value(assumedProfileKey{}).(string)
	return id
}

// vodStartPath reports whether path opens a movie or episode playback, where
// the concurrent stream limits are checked.
func vodStartPath(path string) bool {
	i := strings.Index(path, "/api/")
	if i < 0 {
		return false
	}
	path = path[i+len("/api"):]
	return path == "/video/stream" || strings.HasPrefix(path, "/video/stream/") ||
		path == "/video/hls/start" || path == "/video/direct-url"
}

// DefaultLimitedProfile keeps a profile's stream limit from being skipped by
// leaving the profile out of the playback request. While PINs are enforced and
// every profile the session may use has a limit, such a playback counts
// towards the one with the lowest limit. limit returns a profile's concurrent
// stream limit, 0 for none.
func DefaultLimitedProfile(list func(accountID string) []models.User, usable Usable, limit func(profileID string) int) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		if list == nil || limit == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || !vodStartPath(r.URL.Path) || namesProfile(r) || auth.IsMaster(r) || auth.IsShareLinkRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			allowed, accountID := usable.forRequest(r), auth.GetAccountID(r)
			if allowed == nil || accountID == "" {
				next.ServeHTTP(w, r)
				return
			}
			if id := defaultLimitedProfileID(list(accountID), allowed, limit); id != "" {
				// In front, so it wins over an empty profileId in the query.
				query := "profileId=" + url.QueryEscape(id)
				if r.URL.RawQuery != "" {
					query += "&" + r.URL.RawQuery
				}
				r.URL.RawQuery = query
				r = withAssumedProfile(r, id)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// defaultLimitedProfileID picks the profile whose stream limit a playback
// naming none counts towards, or "" when the caller could name one without a
// limit.
func defaultLimitedProfileID(profiles []models.User, allowed func(models.User) bool, limit func(string) int) string {
	id, best := "", 0
	for _, p := range usableOnly(profiles, allowed) {
		n := limit(p.ID)
		if n <= 0 {
			return ""
		}
		if id == "" || n < best {
			id, best = p.ID, n
		}
	}
	return id
}
