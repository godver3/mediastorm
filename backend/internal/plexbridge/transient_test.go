package plexbridge

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Apps put a transient token into URLs they hand on; it opens the server as the profile that
// asked for it.
func TestTransientToken(t *testing.T) {
	s := newTestServer(t)
	token := s.tree("GET", "/security/token?type=delegation&scope=all").str("token")
	if !strings.HasPrefix(token, "transient-") || len(token) != len("transient-")+36 {
		t.Fatalf("token %q", token)
	}
	s.anonymous = true
	if got := s.get("GET", "/library/sections?X-Plex-Token="+token); got.Code != http.StatusOK {
		t.Fatalf("with the transient token: %d", got.Code)
	}
	c, ok := s.tokens.find(token, time.Now())
	if !ok || c.profile != "p1" {
		t.Fatalf("the token stands for %q", c.profile)
	}
	if again := s.tree("GET", "/security/token?X-Plex-Token="+token).str("token"); again != token {
		t.Fatal("a transient token prolonged itself")
	}
	if _, ok := s.tokens.find(token, time.Now().Add(transientLife+time.Minute)); ok {
		t.Fatal("an expired token still works")
	}
	if got := s.get("GET", "/library/sections?X-Plex-Token=transient-nope"); got.Code != http.StatusUnauthorized {
		t.Fatalf("an unknown token answers %d", got.Code)
	}
	s.anonymous = false
	s.profile = "p2"
	if other := s.tree("GET", "/security/token").str("token"); other == token {
		t.Fatal("two callers got the same token")
	}
}
