package jellyfinbridge

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
)

func (h *harness) get(path string) *httptest.ResponseRecorder {
	h.t.Helper()
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestBasePathPrefix(t *testing.T) {
	web := t.TempDir()
	if err := os.WriteFile(filepath.Join(web, "index.html"), []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, config.JellyfinBridgeSettings{BaseURL: "jellyfin/", WebClientDir: web})

	for _, path := range []string{"/jellyfin/System/Info/Public", "/JellyFin/system/info/public", "//jellyfin/System/Info/Public", "/jellyfin//System/Info/Public", "/System/Info/Public"} {
		rec := h.get(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		if info := decode[dto.PublicSystemInfo](t, rec); info.LocalAddress != "http://example.com/jellyfin" {
			t.Fatalf("%s: LocalAddress = %q", path, info.LocalAddress)
		}
	}
	if rec := h.get("/jellyfinx/System/Info/Public"); rec.Code != http.StatusNotFound {
		t.Fatalf("prefix without a segment boundary: %d", rec.Code)
	}

	// Redirects of prefixed requests keep the prefix.
	for path, want := range map[string]string{"/jellyfin": "/jellyfin/web/", "/jellyfin/": "/jellyfin/web/", "/jellyfin/web": "/jellyfin/web/", "/": "/web/"} {
		rec := h.get(path)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != want {
			t.Fatalf("%s: %d -> %q, want %q", path, rec.Code, rec.Header().Get("Location"), want)
		}
	}
	if rec := h.get("/jellyfin/web/index.html"); rec.Code != http.StatusOK || rec.Body.String() != "<html></html>" {
		t.Fatalf("web client under the prefix: %d", rec.Code)
	}

	// The API, authenticated, under the prefix.
	rec := h.do(http.MethodPost, "/jellyfin/Users/AuthenticateByName", "", map[string]string{"Username": "Living Room", "Pw": "alice-pass"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sign-in under the prefix: %d", rec.Code)
	}
	tok := decode[dto.AuthenticationResult](t, rec).AccessToken
	if rec := h.do(http.MethodGet, "/jellyfin/Users/Me", tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("/Users/Me under the prefix: %d", rec.Code)
	}
}

func TestBaseURLCannotShadowRoutes(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	r := mux.NewRouter()
	h.srv.routes(r)
	roots := map[string]bool{"web": true}
	if err := r.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		tpl, err := route.GetPathTemplate()
		if err != nil {
			return nil
		}
		if first, _, _ := strings.Cut(strings.TrimPrefix(tpl, "/"), "/"); first != "" && !strings.HasPrefix(first, "{") {
			roots[first] = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for root := range roots {
		if _, ok := config.NormalizeJellyfinBaseURL("/" + root); ok {
			t.Errorf("base URL /%s is accepted but would hide the bridge's /%s routes", root, root)
		}
	}

	// A base URL refused by the admin page is ignored if it is in the file.
	h = newHarness(t, config.JellyfinBridgeSettings{BaseURL: "/users"})
	tok := h.login("Living Room", "alice-pass")
	if rec := h.do(http.MethodGet, "/Users/Me", tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("/Users/Me with base URL /users: %d", rec.Code)
	}
}

func TestBasePathRedirectWithoutWebClient(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{BaseURL: "/media/jellyfin"})
	if rec := h.get("/media/jellyfin/"); rec.Header().Get("Location") != "/media/jellyfin/system/info/public" {
		t.Fatalf("Location = %q", rec.Header().Get("Location"))
	}
	if rec := h.get("/"); rec.Header().Get("Location") != "/system/info/public" {
		t.Fatalf("Location without the prefix = %q", rec.Header().Get("Location"))
	}
}

func TestInvalidBasePathIsIgnored(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{BaseURL: "/a b"})
	info := decode[dto.PublicSystemInfo](t, h.get("/System/Info/Public"))
	if info.LocalAddress != "http://example.com" {
		t.Fatalf("LocalAddress = %q", info.LocalAddress)
	}
}

func TestBasePathWriterKeepsStreamingInterfaces(t *testing.T) {
	var w http.ResponseWriter = &basePathWriter{ResponseWriter: httptest.NewRecorder(), base: "/jellyfin"}
	if _, ok := w.(http.Flusher); !ok {
		t.Fatal("not a Flusher")
	}
	if _, ok := w.(http.Hijacker); !ok {
		t.Fatal("not a Hijacker")
	}
	if _, _, err := w.(http.Hijacker).Hijack(); err == nil {
		t.Fatal("Hijack of a recorder succeeded")
	}
}

func TestPublicSystemInfoTrustsForwardedHeadersOnlyFromProxies(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{TrustedProxies: []string{"172.18.0.0/16"}})
	address := func(remote, proto, host string) string {
		req := httptest.NewRequest(http.MethodGet, "/System/Info/Public", nil)
		req.RemoteAddr = remote
		req.Header.Set("X-Forwarded-Proto", proto)
		req.Header.Set("X-Forwarded-Host", host)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		return decode[dto.PublicSystemInfo](t, rec).LocalAddress
	}
	cases := []struct {
		name, remote, proto, host, want string
	}{
		{"untrusted client", "203.0.113.5:1234", "https", "evil.example", "http://example.com"},
		{"loopback proxy", "127.0.0.1:1234", "https", "media.example.org", "https://media.example.org"},
		{"configured proxy", "172.18.0.2:1234", "https", "media.example.org", "https://media.example.org"},
		// A proxy that appends: the value it added is the rightmost.
		{"appended to a client value", "172.18.0.2:1234", "http, https", "evil.example, media.example.org", "https://media.example.org"},
		{"bogus scheme from a proxy", "172.18.0.2:1234", "javascript", "media.example.org", "http://media.example.org"},
		{"host with a path from a proxy", "172.18.0.2:1234", "https", "evil.example/x", "https://example.com"},
	}
	for _, tc := range cases {
		if got := address(tc.remote, tc.proto, tc.host); got != tc.want {
			t.Errorf("%s: LocalAddress = %q, want %q", tc.name, got, tc.want)
		}
	}

	// Several header lines count as one list.
	req := httptest.NewRequest(http.MethodGet, "/System/Info/Public", nil)
	req.RemoteAddr = "172.18.0.2:1234"
	req.Header.Add("X-Forwarded-Host", "evil.example")
	req.Header.Add("X-Forwarded-Host", "media.example.org")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if got := decode[dto.PublicSystemInfo](t, rec).LocalAddress; got != "http://media.example.org" {
		t.Errorf("several X-Forwarded-Host lines: LocalAddress = %q", got)
	}
}
