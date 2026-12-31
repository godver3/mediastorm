package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
)

type fakePlexBridge struct {
	applied []config.PlexBridgeSettings
	removed []string
	err     error
}

func (f *fakePlexBridge) Apply(cfg config.PlexBridgeSettings) error {
	f.applied = append(f.applied, cfg)
	return nil
}
func (f *fakePlexBridge) Status() PlexBridgeStatus {
	return PlexBridgeStatus{Own: []string{"p1"}}
}
func (f *fakePlexBridge) Link() (string, error)               { return "", nil }
func (f *fakePlexBridge) Claim(context.Context, string) error { return nil }
func (f *fakePlexBridge) Unlink(context.Context) error        { return nil }
func (f *fakePlexBridge) Sync(context.Context) error          { return nil }
func (f *fakePlexBridge) UnlinkOwn(_ context.Context, profile string) error {
	f.removed = append(f.removed, profile)
	return f.err
}

type plexBridgeUsers struct{}

func (plexBridgeUsers) Get(id string) (models.User, bool) { return models.User{ID: id}, id == "p1" }

func TestPlexBridgeAdminOwnAccounts(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	cur, err := mgr.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cur.PlexBridge.OwnAccounts {
		t.Fatal("own accounts are on without the admin's doing")
	}
	ctrl := &fakePlexBridge{}
	admin := NewPlexBridgeAdmin(mgr, ctrl, plexBridgeUsers{})
	put := func(s config.PlexBridgeSettings) *httptest.ResponseRecorder {
		body, _ := json.Marshal(s)
		rec := httptest.NewRecorder()
		admin.Put(rec, httptest.NewRequest(http.MethodPut, "/admin/api/plex-bridge", bytes.NewReader(body)))
		return rec
	}
	if rec := put(config.PlexBridgeSettings{Enabled: true, OwnAccounts: true}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"own":["p1"]`) {
		t.Fatalf("put = %d %s", rec.Code, rec.Body.String())
	}
	saved, _ := mgr.Load()
	if len(ctrl.applied) != 1 || !ctrl.applied[0].OwnAccounts || !saved.PlexBridge.OwnAccounts {
		t.Fatalf("applied %+v, saved %+v", ctrl.applied, saved.PlexBridge)
	}
}

func TestPlexBridgeAdminRemovesAnOwnAccount(t *testing.T) {
	ctrl := &fakePlexBridge{}
	admin := NewPlexBridgeAdmin(config.NewManager(filepath.Join(t.TempDir(), "settings.json")), ctrl, plexBridgeUsers{})
	router := mux.NewRouter()
	router.HandleFunc("/admin/api/plex-bridge/own/{profileID}", admin.UnlinkOwn).Methods(http.MethodDelete)
	remove := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/admin/api/plex-bridge/own/p1", nil))
		return rec
	}
	if rec := remove(); rec.Code != http.StatusOK || len(ctrl.removed) != 1 || ctrl.removed[0] != "p1" {
		t.Fatalf("remove = %d %s, removed %v", rec.Code, rec.Body.String(), ctrl.removed)
	}
	ctrl.err = errors.New("not linked")
	if rec := remove(); rec.Code == http.StatusOK || !strings.Contains(rec.Body.String(), "not linked") {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body.String())
	}
}

// Someone deletes a profile that is still chosen: saving other settings has to
// work, but nothing new may point at a profile there is not.
func TestPlexBridgeAdminForgetsDeletedProfiles(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if _, err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Update(func(s *config.Settings) error {
		s.PlexBridge.LocalProfileID, s.PlexBridge.Profiles = "gone", map[string]string{"1": "p1", "2": "gone"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	admin := NewPlexBridgeAdmin(mgr, &fakePlexBridge{}, plexBridgeUsers{})
	put := func(s config.PlexBridgeSettings) int {
		body, _ := json.Marshal(s)
		rec := httptest.NewRecorder()
		admin.Put(rec, httptest.NewRequest(http.MethodPut, "/admin/api/plex-bridge", bytes.NewReader(body)))
		return rec.Code
	}
	for what, s := range map[string]config.PlexBridgeSettings{
		"the local networks' profile": {LocalProfileID: "never"}, "a person's profile": {Profiles: map[string]string{"3": "gone"}},
	} {
		if code := put(s); code != http.StatusBadRequest {
			t.Errorf("%s: %d", what, code)
		}
	}
	if code := put(config.PlexBridgeSettings{ServerName: "Home", LocalProfileID: "gone", Profiles: map[string]string{"1": "p1", "2": "gone"}}); code != http.StatusOK {
		t.Fatalf("saving the name: %d", code)
	}
	saved, _ := mgr.Load()
	if b := saved.PlexBridge; b.ServerName != "Home" || b.LocalProfileID != "" || len(b.Profiles) != 1 || b.Profiles["1"] != "p1" {
		t.Fatalf("saved %+v", b)
	}
}

func TestSettingsKeepPlexAccountsFromOtherAccounts(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if _, err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Update(func(s *config.Settings) error {
		s.PlexBridge.Profiles = map[string]string{"4242": "p1"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for master, want := range map[bool]bool{true: true, false: false} {
		r := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
		ctx := context.WithValue(r.Context(), auth.ContextKeyAccountID, "a1")
		rec := httptest.NewRecorder()
		NewSettingsHandler(mgr).GetSettings(rec, r.WithContext(context.WithValue(ctx, auth.ContextKeyIsMaster, master)))
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "4242") != want {
			t.Errorf("master %v: %d", master, rec.Code)
		}
	}
}

// The Plex bridge learns by a header that nothing goes on with a channel.
func TestEndedLiveStreamsSaySo(t *testing.T) {
	m := NewHLSManager(t.TempDir(), "ffmpeg", "", nil)
	defer m.Shutdown()
	session := &HLSSession{ID: "ended", IsLive: true, OutputDir: t.TempDir(), LastAccess: time.Now()}
	m.sessions[session.ID] = session
	if err := os.WriteFile(filepath.Join(session.OutputDir, "stream.m3u8"), []byte(liveTestPlaylist(0, 3, 2, false)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ended := range []bool{false, true} {
		session.liveSupervisorDone = ended
		rec := httptest.NewRecorder()
		m.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/video/hls/ended/stream.m3u8", nil), session.ID)
		if rec.Code != http.StatusOK || (rec.Header().Get("X-Live-Ended") != "") != ended || !strings.Contains(rec.Body.String(), "segment2.ts") {
			t.Fatalf("ended %v: %d %v %s", ended, rec.Code, rec.Header(), rec.Body)
		}
	}
}
