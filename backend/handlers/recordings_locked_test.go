package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"novastream/internal/auth"
	"novastream/internal/profileaccess"
	"novastream/models"

	"github.com/gorilla/mux"
)

// A recording or rule of a PIN-locked profile stays out of reach by its id,
// whichever profile of the account the request names.
func TestRecordingsOfALockedProfile(t *testing.T) {
	users := &fakeRecordingUsersProvider{users: []models.User{{ID: "locked", AccountID: "acct"}, {ID: "open", AccountID: "acct"}}}
	for _, tc := range []struct {
		name   string
		method string
		body   string
		handle func(*RecordingsHandler) http.HandlerFunc
	}{
		{"get", http.MethodGet, "", func(h *RecordingsHandler) http.HandlerFunc { return h.Get }},
		{"cancel", http.MethodPost, "", func(h *RecordingsHandler) http.HandlerFunc { return h.Cancel }},
		{"delete", http.MethodDelete, "", func(h *RecordingsHandler) http.HandlerFunc { return h.Delete }},
		{"stream", http.MethodGet, "", func(h *RecordingsHandler) http.HandlerFunc { return h.Stream }},
		{"update", http.MethodPatch, `{"paddingBeforeSeconds":60}`, func(h *RecordingsHandler) http.HandlerFunc { return h.UpdateRecording }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for owner, unlocked := range map[string]bool{"locked": false, "open": true} {
				h := NewRecordingsHandler(&fakeRecordingService{recording: models.Recording{ID: "rec", UserID: owner, Status: models.RecordingStatusCompleted}}, users)
				for _, master := range []bool{false, true} {
					req := httptest.NewRequest(tc.method, "/rec", strings.NewReader(tc.body))
					ctx := context.WithValue(req.Context(), auth.ContextKeyAccountID, "acct")
					ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, master)
					req = mux.SetURLVars(req.WithContext(ctx), map[string]string{"recordingID": "rec"})
					req = profileaccess.WithResourceGuard(req, func(w http.ResponseWriter, _ *http.Request, profileID string) bool {
						if profileID == "locked" {
							http.Error(w, "profile is locked", http.StatusForbidden)
						}
						return profileID != "locked"
					})
					w := httptest.NewRecorder()
					profileaccess.Middleware(users.BelongsToAccount)(tc.handle(h)).ServeHTTP(w, req)
					if refused := w.Code == http.StatusForbidden; refused == (unlocked || master) {
						t.Errorf("%s profile, admin %v: HTTP %d", owner, master, w.Code)
					}
				}
			}
		})
	}
}

func TestStoredProfileOfAShareSession(t *testing.T) {
	users := &fakeRecordingUsersProvider{users: []models.User{{ID: "p", AccountID: "acct"}}}
	h := NewRecordingsHandler(&fakeRecordingService{}, users)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	ctx := context.WithValue(req.Context(), auth.ContextKeyAccountID, "acct")
	ctx = context.WithValue(ctx, auth.ContextKeySession, models.Session{Scope: models.SessionScopeStream})
	allowed := false
	profileaccess.Middleware(users.BelongsToAccount)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed = h.requireStoredProfile(w, r, "p")
	})).ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
	if !allowed {
		t.Fatal("a share session lost its recording")
	}
}
