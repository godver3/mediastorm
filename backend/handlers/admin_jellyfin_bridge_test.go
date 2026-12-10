package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinweb"
)

type fakeBridgeController struct {
	applied []config.JellyfinBridgeSettings
}

func (f *fakeBridgeController) Apply(cfg config.JellyfinBridgeSettings) error {
	f.applied = append(f.applied, cfg)
	return nil
}

func (f *fakeBridgeController) Status() JellyfinBridgeStatus {
	if n := len(f.applied); n > 0 && f.applied[n-1].Enabled {
		return JellyfinBridgeStatus{Running: true, Port: f.applied[n-1].Port, ServerID: f.applied[n-1].ServerID}
	}
	return JellyfinBridgeStatus{}
}

func TestJellyfinBridgeAdminSaveApplies(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	stored, err := mgr.Load()
	if err != nil {
		t.Fatal(err)
	}
	stored.JellyfinBridge.ServerID = "keepme"
	if err := mgr.Save(stored); err != nil {
		t.Fatal(err)
	}
	ctrl := &fakeBridgeController{}
	admin := NewJellyfinBridgeAdmin(mgr, ctrl)

	rec := httptest.NewRecorder()
	admin.Get(rec, httptest.NewRequest(http.MethodGet, "/admin/api/jellyfin-bridge", nil))
	var got jellyfinBridgeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || len(got.Fields) == 0 || got.Status.Running {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}

	if got.WebClient.Found || got.WebClient.Dir != defaultJellyfinWebDir {
		t.Fatalf("web client = %+v, want none in the default dir", got.WebClient)
	}

	web := t.TempDir()
	if err := os.WriteFile(filepath.Join(web, "index.html"), []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(config.JellyfinBridgeSettings{Enabled: true, Port: 8097, ServerID: "attacker", TrustedProxies: []string{" 10.0.0.1 ", ""}, WebClientDir: " " + web + " "})
	rec = httptest.NewRecorder()
	admin.Put(rec, httptest.NewRequest(http.MethodPut, "/admin/api/jellyfin-bridge", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("put = %d %s", rec.Code, rec.Body.String())
	}
	var put jellyfinBridgeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil || !put.WebClient.Found || put.WebClient.Dir != web {
		t.Fatalf("web client after save = %+v", put.WebClient)
	}
	if len(ctrl.applied) != 1 || !ctrl.applied[0].Enabled || ctrl.applied[0].Port != 8097 {
		t.Fatalf("applied = %+v", ctrl.applied)
	}
	saved, _ := mgr.Load()
	if !saved.JellyfinBridge.Enabled || saved.JellyfinBridge.ServerID != "keepme" || len(saved.JellyfinBridge.TrustedProxies) != 1 || saved.JellyfinBridge.TrustedProxies[0] != "10.0.0.1" {
		t.Fatalf("saved = %+v", saved.JellyfinBridge)
	}

	body, _ = json.Marshal(config.JellyfinBridgeSettings{Enabled: true, Port: 0})
	rec = httptest.NewRecorder()
	admin.Put(rec, httptest.NewRequest(http.MethodPut, "/admin/api/jellyfin-bridge", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest || len(ctrl.applied) != 1 {
		t.Fatalf("invalid port accepted: %d", rec.Code)
	}
}

type fakeWebClientUpdater struct {
	dir     string
	updates chan struct{}
}

func (f *fakeWebClientUpdater) Dir() string { return f.dir }
func (f *fakeWebClientUpdater) Status() jellyfinweb.Status {
	return jellyfinweb.Status{Installed: filepath.Base(f.dir), Major: jellyfinweb.SupportedMajor}
}
func (f *fakeWebClientUpdater) Start(time.Duration) { f.updates <- struct{}{} }

// Turning automatic updates on downloads at once; the page reports the managed copy, and
// "Update now" checks again.
func TestJellyfinBridgeAdminWebClientUpdates(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	admin := NewJellyfinBridgeAdmin(mgr, &fakeBridgeController{})
	web := &fakeWebClientUpdater{updates: make(chan struct{}, 4)}
	admin.SetWebClientUpdater(web)

	put := func(s config.JellyfinBridgeSettings) jellyfinBridgeResponse {
		body, _ := json.Marshal(s)
		rec := httptest.NewRecorder()
		admin.Put(rec, httptest.NewRequest(http.MethodPut, "/admin/api/jellyfin-bridge", bytes.NewReader(body)))
		var got jellyfinBridgeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("put = %d %s", rec.Code, rec.Body.String())
		}
		return got
	}
	// With the bridge off nothing is downloaded (the daily check skips it too).
	put(config.JellyfinBridgeSettings{Port: 8096, WebClientAutoUpdate: true})
	if len(web.updates) != 0 {
		t.Fatal("downloaded with the bridge off")
	}
	got := put(config.JellyfinBridgeSettings{Enabled: true, Port: 8096, WebClientAutoUpdate: true})
	select {
	case <-web.updates:
	case <-time.After(5 * time.Second):
		t.Fatal("turning automatic updates on did not download")
	}
	if got.WebClient.Managed || got.WebClient.AutoUpdate == nil {
		t.Fatalf("before the download: %+v", got.WebClient)
	}

	web.dir = filepath.Join(t.TempDir(), "12.4")
	got = put(config.JellyfinBridgeSettings{Enabled: true, Port: 8096, WebClientAutoUpdate: true})
	if !got.WebClient.Managed || !got.WebClient.Found || got.WebClient.Dir != web.dir || got.WebClient.AutoUpdate.Installed != "12.4" {
		t.Fatalf("after the download: %+v", got.WebClient)
	}
	select {
	case <-web.updates:
		t.Fatal("saving again downloaded again")
	default:
	}

	updateNow := func() int {
		rec := httptest.NewRecorder()
		admin.UpdateWebClient(rec, httptest.NewRequest(http.MethodPost, "/admin/api/jellyfin-bridge/web-client/update", nil))
		return rec.Code
	}
	if code := updateNow(); code != http.StatusAccepted || len(web.updates) != 1 {
		t.Fatalf("update now = %d, %d updates", code, len(web.updates))
	}
	<-web.updates

	// Off: the configured folder again, and no downloads.
	if got := put(config.JellyfinBridgeSettings{Port: 8096}); got.WebClient.Managed || got.WebClient.Dir != defaultJellyfinWebDir {
		t.Fatalf("automatic updates off: %+v", got.WebClient)
	}
	if code := updateNow(); code != http.StatusConflict || len(web.updates) != 0 {
		t.Fatalf("update now while off = %d, %d updates", code, len(web.updates))
	}
}

func TestJellyfinBridgeAdminBaseURL(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if _, err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	ctrl := &fakeBridgeController{}
	admin := NewJellyfinBridgeAdmin(mgr, ctrl)
	put := func(baseURL string) int {
		body, _ := json.Marshal(config.JellyfinBridgeSettings{Port: 8096, BaseURL: baseURL})
		rec := httptest.NewRecorder()
		admin.Put(rec, httptest.NewRequest(http.MethodPut, "/admin/api/jellyfin-bridge", bytes.NewReader(body)))
		return rec.Code
	}
	if code := put(" jellyfin/ "); code != http.StatusOK {
		t.Fatalf("put = %d", code)
	}
	if saved, _ := mgr.Load(); saved.JellyfinBridge.BaseURL != "/jellyfin" {
		t.Fatalf("saved base URL = %q", saved.JellyfinBridge.BaseURL)
	}
	for _, bad := range []string{"/web", "/Users", "/a b", "https://host/jellyfin"} {
		if code := put(bad); code != http.StatusBadRequest {
			t.Fatalf("base URL %q accepted: %d", bad, code)
		}
	}
	if saved, _ := mgr.Load(); saved.JellyfinBridge.BaseURL != "/jellyfin" {
		t.Fatalf("rejected base URL saved: %q", saved.JellyfinBridge.BaseURL)
	}
}
