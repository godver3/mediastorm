package handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/accounts"
	"novastream/services/sessions"
)

const auditSecret = "tmdb-secret-key-should-never-leak-0123"

// A non-master account with a profile must not receive credentials embedded in the settings page.
func TestSettingsPageRedactsSecretsForNonMaster(t *testing.T) {
	handler, tmpDir := setupAdminUIHandler(t)
	accountsService, _ := accounts.NewService(tmpDir)
	sessionsService, _ := sessions.NewService(tmpDir, sessions.DefaultSessionDuration)
	handler.SetAccountsService(accountsService)
	handler.SetSessionsService(sessionsService)

	mgr := config.NewManager(filepath.Join(tmpDir, "settings.yaml"))
	s, _ := mgr.Load()
	s.Metadata.TMDBAPIKey = auditSecret
	if err := mgr.Save(s); err != nil {
		t.Fatal(err)
	}

	owned, err := accountsService.Create("household", "password")
	if err != nil {
		t.Fatal(err)
	}
	master, _ := accountsService.Get("master")
	body, _ := json.Marshal(map[string]string{"name": "Kid", "accountId": owned.ID})
	createReq := createAuthenticatedRequest(t, http.MethodPost, "/admin/api/profiles", body, sessionsService, master.ID, true)
	createReq.Header.Set("X-Account-Password", accounts.DefaultMasterPassword)
	createRec := httptest.NewRecorder()
	handler.RequireAuth(handler.CreateProfile)(createRec, createReq)
	if createRec.Code != http.StatusOK && createRec.Code != http.StatusCreated {
		t.Fatalf("create profile status = %d: %s", createRec.Code, createRec.Body.String())
	}

	req := createAuthenticatedRequest(t, http.MethodGet, "/account/settings", nil, sessionsService, owned.ID, false)
	rec := httptest.NewRecorder()
	handler.RequireAuth(handler.SettingsPage)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings page status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "currentSettings") {
		t.Fatal("expected settings to be embedded for an account with a profile")
	}
	if strings.Contains(rec.Body.String(), auditSecret) {
		t.Fatal("non-master settings page leaked the TMDB API key")
	}
}

// A share-link (scoped) session created by the master must not pass RequireMasterAuth.
func TestRequireMasterAuthRejectsScopedSession(t *testing.T) {
	handler, tmpDir := setupAdminUIHandler(t)
	accountsService, _ := accounts.NewService(tmpDir)
	sessionsService, _ := sessions.NewService(tmpDir, sessions.DefaultSessionDuration)
	handler.SetAccountsService(accountsService)
	handler.SetSessionsService(sessionsService)
	master, _ := accountsService.Get("master")

	scoped, err := sessionsService.CreateScopedWithResource(master.ID, true, "ua", "127.0.0.1", time.Hour, models.SessionScopeStream, "x")
	if err != nil {
		t.Fatal(err)
	}
	called := false
	req := httptest.NewRequest(http.MethodGet, "/admin/api/settings", nil)
	req.AddCookie(&http.Cookie{Name: "strmr_admin_session", Value: scoped.Token})
	rec := httptest.NewRecorder()
	handler.RequireMasterAuth(func(w http.ResponseWriter, r *http.Request) { called = true })(rec, req)
	if called || rec.Code != http.StatusForbidden {
		t.Fatalf("scoped session reached master route (status %d, called %v)", rec.Code, called)
	}

	// An unscoped master session still works.
	ok := createAuthenticatedRequest(t, http.MethodGet, "/admin/api/settings", nil, sessionsService, master.ID, true)
	okRec := httptest.NewRecorder()
	handler.RequireMasterAuth(func(w http.ResponseWriter, r *http.Request) { called = true })(okRec, ok)
	if !called {
		t.Fatal("master session was rejected")
	}
}

// Non-master accounts must not propagate global settings onto every profile.
func TestPropagateSettingsRequiresMaster(t *testing.T) {
	handler, tmpDir := setupAdminUIHandler(t)
	accountsService, _ := accounts.NewService(tmpDir)
	sessionsService, _ := sessions.NewService(tmpDir, sessions.DefaultSessionDuration)
	handler.SetAccountsService(accountsService)
	handler.SetSessionsService(sessionsService)
	owned, err := accountsService.Create("household", "password")
	if err != nil {
		t.Fatal(err)
	}
	req := createAuthenticatedRequest(t, http.MethodPost, "/admin/api/settings/propagate", bytes.NewBufferString("{}").Bytes(), sessionsService, owned.ID, false)
	rec := httptest.NewRecorder()
	handler.RequireAuth(handler.PropagateSettings)(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("propagate by non-master status = %d, want 403", rec.Code)
	}
}
