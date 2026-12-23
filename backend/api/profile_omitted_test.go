package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The PIN check must see the same body as the handlers, which decode JSON
// whatever the Content-Type says.
func TestProfilePinSeesBodyLikeHandlers(t *testing.T) {
	env := newPinTestEnv(t)
	env.enforce.Store(true)
	token := env.login(env.account1)
	for name, tc := range map[string]struct{ contentType, body string }{
		"no content type":    {"", `{"profileId":"ID"}`},
		"plain text":         {"text/plain", `{"profileId":"ID"}`},
		"form":               {"application/x-www-form-urlencoded", `{"userId":"ID"}`},
		"other field casing": {"application/json", `{"ProfileID":"ID"}`},
		"repeated with null": {"application/json", `{"profileId":null,"userId":"ID","userId":null}`},
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(tc.body, `"ID"`, `"`+env.locked+`"`, 1)
			r := httptest.NewRequest(http.MethodPost, "/api/playback/resolve", strings.NewReader(body))
			if tc.contentType != "" {
				r.Header.Set("Content-Type", tc.contentType)
			}
			r.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, r)
			expectLocked(t, rec, env.locked)

			env.enforce.Store(false)
			defer env.enforce.Store(true)
			r = httptest.NewRequest(http.MethodPost, "/api/playback/resolve", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+token)
			env.router.ServeHTTP(httptest.NewRecorder(), r)
			if env.lastBody != body {
				t.Fatalf("handler saw body %q, want %q", env.lastBody, body)
			}
		})
	}
}
