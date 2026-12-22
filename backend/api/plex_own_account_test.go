package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"novastream/handlers"
	"novastream/internal/profileaccess"
)

type fakePlexLinks struct{ calls []string }

func (f *fakePlexLinks) Own(profile, account string) any {
	f.calls = append(f.calls, "own "+profile+" "+account)
	return map[string]bool{"available": true}
}

func (f *fakePlexLinks) LinkOwn(_ context.Context, profile, account string) (string, error) {
	f.calls = append(f.calls, "link "+profile+" "+account)
	return "https://app.plex.tv/auth", nil
}

func (f *fakePlexLinks) UnlinkOwn(_ context.Context, profile string) error {
	f.calls = append(f.calls, "unlink "+profile)
	return nil
}

// newPlexLinkEnv serves the routes of own Plex accounts behind the same
// middleware as RegisterRoutes.
func newPlexLinkEnv(t *testing.T) (*pinTestEnv, *fakePlexLinks) {
	env := newPinTestEnv(t)
	links := &fakePlexLinks{}
	router := mux.NewRouter()
	protected := router.PathPrefix("/api").Subrouter()
	protected.Use(AccountAuthMiddleware(env.sessions, env.accounts))
	protected.Use(profileaccess.Middleware(env.users.BelongsToAccount))
	protected.Use(ProfilePinMiddleware(env.users, env.unlocks, env.policy))
	rr := &routeRegistration{profileProtected: protected.PathPrefix("/users").Subrouter()}
	rr.profileProtected.Use(ProfileOwnershipMiddleware(env.users))
	rr.registerPlexOwnAccounts(handlers.NewPlexOwnAccountHandler(links, env.users))
	env.router = router
	return env, links
}

var plexLinkCalls = []struct{ method, path string }{
	{http.MethodGet, "/plex-account"},
	{http.MethodPost, "/plex-account/link"},
	{http.MethodDelete, "/plex-account"},
}

func TestPlexAccountIsLinkedOnlyWithOnesOwnProfile(t *testing.T) {
	env, links := newPlexLinkEnv(t)
	user := env.login(env.account1)
	master, err := env.sessions.Create("master", true, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range plexLinkCalls {
		for name, r := range map[string]struct {
			token, profile string
			want           int
		}{
			"nobody":            {"", env.open, http.StatusUnauthorized},
			"foreign profile":   {user, env.foreign, http.StatusNotFound},
			"unknown profile":   {user, "nope", http.StatusNotFound},
			"admin for someone": {master.Token, env.open, http.StatusNotFound},
		} {
			if rec := env.do(pinRequest{method: c.method, target: "/api/users/" + r.profile + c.path, token: r.token}); rec.Code != r.want {
				t.Errorf("%s %s as %s: HTTP %d, want %d", c.method, c.path, name, rec.Code, r.want)
			}
		}
	}
	// Naming an own profile as well does not help.
	if rec := env.do(pinRequest{method: http.MethodPost, target: "/api/users/" + env.foreign + "/plex-account/link?profileId=" + env.open, token: user}); rec.Code != http.StatusNotFound {
		t.Errorf("foreign profile beside an own one: HTTP %d", rec.Code)
	}
	if len(links.calls) != 0 {
		t.Fatalf("refused requests reached the bridge: %v", links.calls)
	}

	for _, c := range plexLinkCalls {
		if rec := env.do(pinRequest{method: c.method, target: "/api/users/" + env.open + c.path, token: user}); rec.Code != http.StatusOK {
			t.Errorf("%s %s: HTTP %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	own := env.open + " " + env.account1
	if want := []string{"own " + own, "link " + own, "unlink " + env.open, "own " + own}; !slices.Equal(links.calls, want) {
		t.Errorf("calls = %v, want %v", links.calls, want)
	}
}

func TestLockedProfileIsNotLinkedWithoutItsPin(t *testing.T) {
	env, links := newPlexLinkEnv(t)
	env.enforce.Store(true)
	token := env.login(env.account1)
	for _, c := range plexLinkCalls {
		expectLocked(t, env.do(pinRequest{method: c.method, target: "/api/users/" + env.locked + c.path, token: token}), env.locked)
	}
	if len(links.calls) != 0 {
		t.Fatalf("a locked profile reached the bridge: %v", links.calls)
	}
}

func TestLinkingAPlexAccountIsRateLimited(t *testing.T) {
	env, links := newPlexLinkEnv(t)
	token := env.login(env.account1)
	last := 0
	for range 15 {
		last = env.do(pinRequest{method: http.MethodPost, target: "/api/users/" + env.open + "/plex-account/link", token: token}).Code
	}
	if last != http.StatusTooManyRequests || len(links.calls) > 11 || !strings.HasPrefix(links.calls[0], "link ") {
		t.Fatalf("last = HTTP %d after %d links", last, len(links.calls))
	}
}
