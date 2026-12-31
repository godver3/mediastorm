// Package profileaccess enforces account ownership before profile-aware handlers run.
package profileaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/gorilla/mux"

	"novastream/internal/apierror"
	"novastream/internal/auth"
	"novastream/models"
)

const maxProfileBodyBytes = 1 << 20

type ownershipKey struct{}
type resourceGuardKey struct{}

// WithResourceGuard adds entrypoint-specific checks for a resource's stored
// profile, including requests that omit client-supplied profile selectors.
func WithResourceGuard(r *http.Request, guard func(http.ResponseWriter, *http.Request, string) bool) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), resourceGuardKey{}, guard))
}

type ownerCheck func(profileID, accountID string) bool

// Middleware checks profile selectors on both API and cookie-authenticated
// requests. It must run after authentication and independently of PIN policy.
func Middleware(owns func(profileID, accountID string) bool) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = r.WithContext(context.WithValue(r.Context(), ownershipKey{}, ownerCheck(owns)))
			if r.Method == http.MethodOptions || auth.IsMaster(r) || auth.IsShareLinkRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			check := func(id string) bool {
				id = strings.TrimSpace(id)
				if id != "" && (owns == nil || !owns(id, auth.GetAccountID(r))) {
					apierror.Write(w, http.StatusNotFound, "profile_not_found", "profile not found")
					return false
				}
				return true
			}
			hasProfilePath := false
			for _, key := range []string{"userID", "profileID"} {
				id := mux.Vars(r)[key]
				hasProfilePath = hasProfilePath || strings.TrimSpace(id) != ""
				if !check(id) {
					return
				}
			}
			query, padded := r.URL.Query(), false
			for _, key := range []string{"profileId", "userId"} {
				for i, id := range query[key] {
					if !check(id) {
						return
					}
					query[key][i] = strings.TrimSpace(id)
					padded = padded || query[key][i] != id
				}
			}
			if padded {
				// Some handlers compare the id as it is. With a space it would
				// be a profile of its own to them, with stream slots of its own.
				r.URL.RawQuery = query.Encode()
			}
			// Profile-path handlers use that path as the destination. In particular,
			// large watch-history imports need not be buffered or size-limited here.
			// Diagnostic uploads can contain large log records, but never select a
			// profile as an authorization target. Query/path selectors still apply.
			diagnostics := strings.HasSuffix(r.URL.Path, "/api/debug/log") || strings.Contains(r.URL.Path, "/api/logs/")
			if !hasProfilePath && !diagnostics && !checkBody(w, r, check) {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// CheckResource checks the stored profile of an existing playback resource, so
// omitting or substituting a query selector cannot grant access to its session.
// Internal integrations without this entrypoint middleware retain their own
// authorization layer. Share sessions remain restricted to their bound source.
func CheckResource(w http.ResponseWriter, r *http.Request, profileID, resource string) bool {
	check, installed := r.Context().Value(ownershipKey{}).(ownerCheck)
	if !installed {
		return true
	}
	allowed := false
	if session, ok := auth.GetSession(r); ok && session.Scope == models.SessionScopeStream {
		normalize := func(value string) string {
			value = strings.TrimSpace(value)
			if strings.HasPrefix(value, "/webdav/") {
				return strings.TrimPrefix(value, "/webdav")
			}
			if strings.HasPrefix(value, "webdav/") {
				return "/" + strings.TrimPrefix(value, "webdav/")
			}
			return value
		}
		allowed = normalize(resource) != "" && normalize(resource) == normalize(session.ScopeResource)
	} else {
		allowed = auth.IsMaster(r) || (profileID != "" && check != nil && check(profileID, auth.GetAccountID(r)))
	}
	if !allowed {
		apierror.Write(w, http.StatusNotFound, "resource_not_found", "resource not found")
	}
	if allowed {
		if guard, ok := r.Context().Value(resourceGuardKey{}).(func(http.ResponseWriter, *http.Request, string) bool); ok {
			return guard(w, r, profileID)
		}
	}
	return allowed
}

func checkBody(w http.ResponseWriter, r *http.Request, check func(string) bool) bool {
	if r.Body == nil || r.Body == http.NoBody || (r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch && r.Method != http.MethodDelete) {
		return true
	}
	// Handlers decode JSON regardless of Content-Type. Inspect the bytes rather
	// than trusting a header that a caller can omit or change.
	original := r.Body
	peeked, err := io.ReadAll(io.LimitReader(original, maxProfileBodyBytes+1))
	r.Body = restoredBody{Reader: io.MultiReader(bytes.NewReader(peeked), original), Closer: original}
	if err != nil {
		apierror.Write(w, http.StatusBadRequest, "invalid_request", "could not read request body")
		return false
	}
	trimmed := bytes.TrimSpace(peeked)
	if len(peeked) > maxProfileBodyBytes && (len(trimmed) == 0 || trimmed[0] == '{') {
		apierror.Write(w, http.StatusRequestEntityTooLarge, "request_too_large", "profile-aware request body is too large")
		return false
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return true // Binary uploads and top-level bulk arrays carry no profile selector.
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(peeked, &fields) != nil {
		apierror.Write(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return false
	}
	for _, raw := range bodySelectors(peeked) {
		var id string
		if json.Unmarshal(raw, &id) != nil {
			apierror.Write(w, http.StatusBadRequest, "invalid_request", "profile selector must be a string")
			return false
		}
		if !check(id) {
			return false
		}
	}
	return true
}

// bodySelectors returns every value the top-level profileId/userId fields of a
// JSON object take, matched the way encoding/json fills a struct: field names
// in any casing, and each occurrence of a repeated field, because a later null
// leaves the earlier value in place.
func bodySelectors(body []byte) []json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(body))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil
	}
	var values []json.RawMessage
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			break
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			break
		}
		if key, _ := token.(string); strings.EqualFold(key, "profileId") || strings.EqualFold(key, "userId") {
			values = append(values, raw)
		}
	}
	return values
}

// BodyProfileIDs returns the profile ids in the top-level profileId/userId
// fields of a JSON object body and leaves the body readable for the handler.
// Like the handlers, it reads JSON whatever the Content-Type says. It finds
// nothing in bodies over 1 MiB (bulk imports).
func BodyProfileIDs(r *http.Request) []string {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return nil
	}
	original := r.Body
	peeked, err := io.ReadAll(io.LimitReader(original, maxProfileBodyBytes+1))
	r.Body = restoredBody{Reader: io.MultiReader(bytes.NewReader(peeked), original), Closer: original}
	if err != nil || len(peeked) > maxProfileBodyBytes {
		return nil
	}
	var ids []string
	for _, raw := range bodySelectors(peeked) {
		var id string
		if json.Unmarshal(raw, &id) == nil && strings.TrimSpace(id) != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

type restoredBody struct {
	io.Reader
	io.Closer
}
