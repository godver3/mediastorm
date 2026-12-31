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

// familyEnv is a household of a PIN-protected parent and a kid without a PIN.
func familyEnv(t *testing.T) (*pinTestEnv, string) {
	env := newPinTestEnv(t)
	if _, err := env.users.SetKidsProfile(env.open, true); err != nil {
		t.Fatal(err)
	}
	env.enforce.Store(true)
	return env, env.login(env.account1)
}

func (env *pinTestEnv) seenProfile(token, target string) string {
	env.t.Helper()
	env.lastURL = nil
	if rec := env.do(pinRequest{method: http.MethodGet, target: target, token: token}); rec.Code != http.StatusOK || env.lastURL == nil {
		env.t.Fatalf("%s: status = %d body=%s", target, rec.Code, rec.Body.String())
	}
	return env.lastURL.Query().Get("userId")
}

func TestOmittedProfileKeepsKidsLimits(t *testing.T) {
	env, token := familyEnv(t)
	if got := env.seenProfile(token, "/api/search?q=x"); got != env.open {
		t.Fatalf("search without a profile ran as %q, want the kid", got)
	}
	if got := env.seenProfile(token, "/api/search?q=x&profileId="+env.open); got != env.open {
		t.Fatalf("a kid named as profileId reached the search as %q", got)
	}
	rec := env.do(pinRequest{method: http.MethodGet, target: "/api/live/channels", token: token})
	if rec.Code != http.StatusForbidden || decodeError(t, rec)["code"] != "kids_live_tv_unavailable" {
		t.Fatalf("live TV without a profile: status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Once the parent is unlocked in this session, requests of their app that
	// name no profile stay unfiltered; other sessions gain nothing.
	env.verify(token, env.locked, "1234")
	if got := env.seenProfile(token, "/api/search?q=x"); got != "" {
		t.Fatalf("unlocked parent was filtered as %q", got)
	}
	if rec := env.do(pinRequest{method: http.MethodGet, target: "/api/live/channels", token: token}); rec.Code != http.StatusOK {
		t.Fatalf("unlocked parent lost live TV: %d", rec.Code)
	}
	if got := env.seenProfile(env.login(env.account1), "/api/search?q=x"); got != env.open {
		t.Fatalf("other session ran as %q, want the kid", got)
	}
	// Naming the parent still takes the token itself.
	expectLocked(t, env.do(pinRequest{method: http.MethodGet, target: "/api/search?q=x&userId=" + env.locked, token: token}), env.locked)

	// A changed PIN ends the unlock.
	if _, err := env.users.SetPin(env.locked, "5678"); err != nil {
		t.Fatal(err)
	}
	if got := env.seenProfile(token, "/api/search?q=x"); got != env.open {
		t.Fatalf("stale unlock ran as %q, want the kid", got)
	}
}

func TestOmittedProfileUnchangedWithoutEnforcement(t *testing.T) {
	env, token := familyEnv(t)
	env.enforce.Store(false)
	env.limits = map[string]int{env.open: 1, env.locked: 1}
	if got := env.seenProfile(token, "/api/search?q=x"); got != "" {
		t.Fatalf("search ran as %q", got)
	}
	env.seenProfile(token, "/api/live/channels")
	env.seenProfile(token, "/api/video/stream?path=/x.mkv")
	if got := env.lastURL.Query().Get("profileId"); got != "" {
		t.Fatalf("stream ran as %q", got)
	}
}

// With every profile locked a request without one is refused, whether or not
// the account has kids. The answer names no profile, so the client asks for the
// PIN of the one it is showing.
func TestOmittedProfileWithEverythingLocked(t *testing.T) {
	for _, kid := range []bool{true, false} {
		env, token := familyEnv(t)
		if _, err := env.users.SetKidsProfile(env.open, kid); err != nil {
			t.Fatal(err)
		}
		if _, err := env.users.SetPin(env.open, "4321"); err != nil {
			t.Fatal(err)
		}
		requests := []pinRequest{
			{method: http.MethodGet, target: "/api/search?q=x"},
			{method: http.MethodGet, target: "/api/live/channels"},
			{method: http.MethodPost, target: "/api/live/channels", body: map[string]any{"profileId": nil}},
			{method: http.MethodGet, target: "/api/video/stream?path=/x.mkv"},
			{method: http.MethodGet, target: "/api/indexers/search?q=x"},
			{method: http.MethodPost, target: "/api/playback/resolve", body: map[string]string{"titleId": "t1"}},
		}
		for _, req := range requests {
			req.token = token
			rec := env.do(req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("kid=%v %s: status = %d, want 403", kid, req.target, rec.Code)
			}
			if body := decodeError(t, rec); body["code"] != "profile_locked" || body["profileId"] != "" {
				t.Fatalf("kid=%v %s: body = %v", kid, req.target, body)
			}
		}
		// A named profile is still reported by name.
		expectLocked(t, env.do(pinRequest{method: http.MethodPost, target: "/api/playback/resolve", token: token, body: map[string]string{"userId": env.locked}}), env.locked)

		// The app cannot know that the server fills in a profile, so the
		// session's unlock is enough for it.
		env.verify(token, env.open, "4321")
		want := ""
		if kid {
			want = env.open
		}
		if got := env.seenProfile(token, "/api/search?q=x"); got != want {
			t.Fatalf("kid=%v: unlocked profile ran as %q", kid, got)
		}
	}
}

// With two kids the request counts as the stricter one, unless it names the
// other.
func TestOmittedProfileWithSeveralKids(t *testing.T) {
	env, token := familyEnv(t)
	curated, err := env.users.CreateForAccount(env.account1, "Toddler")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.users.SetKidsProfile(curated.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := env.users.SetKidsMode(curated.ID, "content_list"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.users.SetKidsMode(env.open, "rating"); err != nil {
		t.Fatal(err)
	}
	if got := env.seenProfile(token, "/api/search?q=x"); got != curated.ID {
		t.Fatalf("ran as %q, want the curated profile", got)
	}
	for _, name := range []string{"userId", "profileId"} {
		if got := env.seenProfile(token, "/api/search?q=x&"+name+"="+env.open); got != env.open {
			t.Fatalf("%s: older kid ran as %q", name, got)
		}
	}
}

// The admin account is not held to this: it can turn the enforcement off.
func TestOmittedProfileLeavesMasterAlone(t *testing.T) {
	env, _ := familyEnv(t)
	if _, err := env.users.SetPin(env.open, "4321"); err != nil {
		t.Fatal(err)
	}
	env.limits = map[string]int{env.open: 1, env.locked: 1}
	session, err := env.sessions.Create(env.account1, true, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if got := env.seenProfile(session.Token, "/api/search?q=x"); got != "" {
		t.Fatalf("master ran as %q", got)
	}
	env.seenProfile(session.Token, "/api/video/stream?path=/x.mkv")
	if got := env.lastURL.Query().Get("profileId"); got != "" {
		t.Fatalf("master's stream ran as %q", got)
	}
}

func TestOmittedProfileKeepsStreamLimit(t *testing.T) {
	env, token := familyEnv(t)
	stream := func(query string) string {
		env.seenProfile(token, "/api/video/stream?path=/a%20b%2Bc.mkv"+query)
		if got := env.lastURL.Query().Get("path"); got != "/a b+c.mkv" {
			t.Fatalf("path changed to %q", got)
		}
		return env.lastURL.Query().Get("profileId")
	}
	if got := stream(""); got != "" {
		t.Fatalf("stream without limits ran as %q", got)
	}
	env.limits = map[string]int{env.open: 1}
	for _, query := range []string{"", "&profileId=", "&userId=%20"} {
		if got := stream(query); got != env.open {
			t.Fatalf("stream%s ran as %q, want the limited kid", query, got)
		}
	}
	for _, path := range []string{"/api/video/stream/Film.mkv", "/api/video/hls/start", "/api/video/direct-url"} {
		env.seenProfile(token, path+"?path=/x.mkv")
		if got := env.lastURL.Query().Get("profileId"); got != env.open {
			t.Fatalf("%s ran as %q, want the limited kid", path, got)
		}
	}
	// The parent has no limit and could name themselves once unlocked.
	env.verify(token, env.locked, "1234")
	if got := stream(""); got != "" {
		t.Fatalf("unlocked parent's stream ran as %q", got)
	}
	env.limits[env.locked] = 3
	if got := stream(""); got != env.open {
		t.Fatalf("stream ran as %q, want the lowest limit", got)
	}
}
