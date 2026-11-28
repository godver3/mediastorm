package jellyfinbridge

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"novastream/config"
)

func TestWebClientServedAtWeb(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"index.html": "<html>jf</html>", "Main.Bundle.js": "js", "config.json": "{}"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := newHarness(t, config.JellyfinBridgeSettings{WebClientDir: dir})
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	if rec := get("/"); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/web/" {
		t.Fatalf("/ = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec := get("/web/index.html"); rec.Code != http.StatusOK || rec.Body.String() != "<html>jf</html>" {
		t.Fatalf("index = %d %q", rec.Code, rec.Body.String())
	}
	if rec := get("/web/Main.Bundle.js"); rec.Code != http.StatusOK || rec.Body.String() != "js" {
		t.Fatalf("case-sensitive asset = %d", rec.Code)
	}
	if rec := get("/web/missing.js"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset = %d", rec.Code)
	}
	if rec := get("/web/home"); rec.Code != http.StatusOK || rec.Body.String() != "<html>jf</html>" {
		t.Fatalf("client route = %d", rec.Code)
	}
	if rec := get("/web/../../etc/passwd"); rec.Code == http.StatusOK && rec.Body.String() != "<html>jf</html>" {
		t.Fatal("path traversal")
	}
	if rec := get("/System/Info/Public"); rec.Code != http.StatusOK {
		t.Fatalf("API broken behind the web client: %d", rec.Code)
	}

	// Without a build, /web stays an API 404 instead of a broken page.
	none := newHarness(t, config.JellyfinBridgeSettings{WebClientDir: filepath.Join(dir, "absent")})
	rec := httptest.NewRecorder()
	none.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/web/index.html", nil))
	if rec.Code == http.StatusOK {
		t.Fatal("served /web without a build")
	}
}

// With automatic updates on, the downloaded copy is served once it exists; the configured folder
// before that and when the setting is off.
func TestManagedWebClient(t *testing.T) {
	configured, managed := t.TempDir(), t.TempDir()
	for dir, body := range map[string]string{configured: "configured", managed: "managed"} {
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var managedDirs []string
	get := func(cfg config.JellyfinBridgeSettings, target string) (int, string) {
		h := newHarness(t, cfg)
		h.srv.deps.ManagedWebClient = func() []string { return managedDirs }
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec.Code, rec.Body.String()
	}
	index := func(cfg config.JellyfinBridgeSettings) string {
		_, body := get(cfg, "/web/index.html")
		return body
	}
	on := config.JellyfinBridgeSettings{WebClientDir: configured, WebClientAutoUpdate: true}
	if got := index(on); got != "configured" {
		t.Fatalf("before the first download: %q", got)
	}
	managedDirs = []string{managed}
	if got := index(on); got != "managed" {
		t.Fatalf("downloaded: %q", got)
	}
	if got := index(config.JellyfinBridgeSettings{WebClientDir: configured}); got != "configured" {
		t.Fatalf("automatic updates off: %q", got)
	}

	// After an update, a page loaded before it still gets the previous
	// version's chunks; the app and its routes come from the new version.
	previous := t.TempDir()
	for name, body := range map[string]string{"index.html": "previous", "old.chunk.js": "old chunk"} {
		if err := os.WriteFile(filepath.Join(previous, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	managedDirs = []string{managed, previous}
	for target, want := range map[string]string{"/web/old.chunk.js": "old chunk", "/web/index.html": "managed", "/web/": "managed", "/web/details": "managed"} {
		if code, body := get(on, target); code != http.StatusOK || body != want {
			t.Errorf("%s = %d %q, want %q", target, code, body, want)
		}
	}
	if code, _ := get(on, "/web/missing.chunk.js"); code != http.StatusNotFound {
		t.Errorf("a file neither version has = %d", code)
	}
}
