package profileaccess

import (
	"net/http"
	"slices"
	"strings"

	"github.com/gorilla/mux"

	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/kids"
)

// KidsContentPath reports whether path serves title listings or title
// metadata that kids-profile limits apply to.
func KidsContentPath(path string) bool {
	i := strings.Index(path, "/api/")
	if i < 0 {
		return false
	}
	path = path[i+len("/api"):]
	for _, prefix := range []string{"/discover/", "/lists/", "/metadata/", "/library/"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	for _, exact := range []string{"/search", "/recommendations", "/dashboard/shelf"} {
		if path == exact || strings.HasPrefix(path, exact+"/") {
			return true
		}
	}
	return false
}

// DefaultKidsProfile closes the "omit userId" hole in kids-profile limits.
// Sessions are account-scoped (they do not record an active profile), so the
// only authenticated facts are the account and, while the server enforces
// PINs, which profiles this session may use (see Usable). When a content
// request names no profile (no userId/profileId query or profile path
// variable) and every profile the caller could name is a kids profile, the
// request is treated as coming from the most restrictive of them: its ID is
// set as the userId query parameter so every downstream kids filter applies.
// Master accounts, share links and callers who could name a non-kids profile
// are untouched. While PINs are not enforced a child can name any profile of
// the account, so only accounts made up of kids profiles are covered then.
//
// A kids profile named as profileId alone is passed on as userId too: most
// listings read only that, and would take it for a request without a profile.
func DefaultKidsProfile(list func(accountID string) []models.User, usable Usable) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		if list == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions || auth.IsMaster(r) || auth.IsShareLinkRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			allowed := usable.forRequest(r)
			// Live TV has no filter, only a refusal; it is covered while PINs
			// are enforced, like naming the kids profile would be.
			content := KidsContentPath(r.URL.Path)
			if !content && (allowed == nil || !KidsLiveTVPath(r.URL.Path)) {
				next.ServeHTTP(w, r)
				return
			}
			q := r.URL.Query()
			onlyProfileID := content && strings.TrimSpace(q.Get("userId")) == "" && strings.TrimSpace(q.Get("profileId")) != ""
			accountID := auth.GetAccountID(r)
			if accountID == "" || (namesProfile(r) && !onlyProfileID) {
				next.ServeHTTP(w, r)
				return
			}
			profiles := list(accountID)
			if onlyProfileID {
				named := strings.TrimSpace(q.Get("profileId"))
				if slices.ContainsFunc(profiles, func(p models.User) bool { return p.ID == named && p.IsKidsProfile }) {
					q.Set("userId", named)
					r.URL.RawQuery = q.Encode()
				}
			} else if id := defaultKidsProfileID(profiles, allowed); id != "" {
				q.Del("userId")
				q.Del("profileId")
				q.Set("userId", id)
				r.URL.RawQuery = q.Encode()
				r = withAssumedProfile(r, id)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// defaultKidsProfileID picks the kids profile a request naming none counts as,
// or "" when the caller could name a profile without kids limits. Callers who
// can use no profile at all are turned away by RequireUsableProfile.
func defaultKidsProfileID(profiles []models.User, allowed func(models.User) bool) string {
	return MostRestrictiveKidsProfile(usableOnly(profiles, allowed))
}

func namesProfile(r *http.Request) bool {
	for _, key := range []string{"userID", "profileID"} {
		if strings.TrimSpace(mux.Vars(r)[key]) != "" {
			return true
		}
	}
	q := r.URL.Query()
	return strings.TrimSpace(q.Get("userId")) != "" || strings.TrimSpace(q.Get("profileId")) != ""
}

// MostRestrictiveKidsProfile returns the most restrictive profile's ID when
// every profile is a kids profile, else "". Curated (content_list) profiles
// rank first, then rating profiles by their combined caps.
func MostRestrictiveKidsProfile(profiles []models.User) string {
	if len(profiles) == 0 {
		return ""
	}
	best, bestRank := "", 0
	for _, p := range profiles {
		if !p.IsKidsProfile {
			return ""
		}
		rank := kidsRestrictionRank(p)
		if best == "" || rank < bestRank || (rank == bestRank && p.ID < best) {
			best, bestRank = p.ID, rank
		}
	}
	return best
}

func kidsRestrictionRank(p models.User) int {
	const unlimited = 1000
	switch p.KidsMode {
	case "content_list":
		return 0
	case "rating":
		movie, tv := p.KidsMaxMovieRating, p.KidsMaxTVRating
		if movie == "" && tv == "" {
			movie, tv = p.KidsMaxRating, p.KidsMaxRating
		}
		if movie == "" && tv == "" {
			return unlimited
		}
		level := func(limit, mediaType string) int {
			if strings.TrimSpace(limit) == "" {
				return 100
			}
			return kids.GetRatingLevel(limit, mediaType)
		}
		return 1 + level(movie, "movie") + level(tv, "series")
	}
	return unlimited
}
