package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"novastream/internal/auth"
	"novastream/internal/profileaccess"
	"novastream/models"

	"github.com/gorilla/mux"
)

// A recording's picture is served only to the account that owns its profile, at the list tile's
// width unless asked otherwise.
func TestRecordingImage(t *testing.T) {
	service := &fakeRecordingService{recording: models.Recording{ID: "rec-1", UserID: "profile-1", Status: models.RecordingStatusCompleted}}
	users := &fakeRecordingUsersProvider{users: []models.User{
		{ID: "profile-1", AccountID: "acct-1"},
		{ID: "profile-2", AccountID: "acct-2"},
	}}
	h := NewRecordingsHandler(service, users)
	var served []int
	h.SetImages(func(w http.ResponseWriter, _ *http.Request, rec models.Recording, width int) {
		served = append(served, width)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("JPEG " + rec.ID))
	})
	get := func(id, query, account string) *httptest.ResponseRecorder {
		ctx := context.WithValue(context.Background(), auth.ContextKeyAccountID, account)
		req := httptest.NewRequest(http.MethodGet, "/api/live/recordings/"+id+"/image"+query, nil).WithContext(ctx)
		req = mux.SetURLVars(req, map[string]string{"recordingID": id})
		rec := httptest.NewRecorder()
		h.Image(rec, req)
		return rec
	}

	if rec := get("rec-1", "?profileId=profile-1", "acct-1"); rec.Code != http.StatusOK || rec.Body.String() != "JPEG rec-1" {
		t.Fatalf("owner: %d %q", rec.Code, rec.Body.String())
	}
	if rec := get("rec-1", "?profileId=profile-1&width=99999", "acct-1"); rec.Code != http.StatusOK {
		t.Fatalf("owner with width: %d", rec.Code)
	}
	if len(served) != 2 || served[0] != recordingImageWidth || served[1] != 1280 {
		t.Fatalf("widths %v, want [%d 1280]", served, recordingImageWidth)
	}
	if rec := get("rec-1", "?profileId=profile-2", "acct-2"); rec.Code == http.StatusOK {
		t.Fatalf("another account got the picture: %d", rec.Code)
	}
	if rec := get("rec-1", "?profileId=profile-1", "acct-2"); rec.Code == http.StatusOK {
		t.Fatalf("another account naming the owner's profile got the picture: %d", rec.Code)
	}
	if len(served) != 2 {
		t.Fatalf("pictures served to other accounts: %v", served)
	}

	if rec := get("rec-missing", "?profileId=profile-1", "acct-1"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown recording: %d", rec.Code)
	}

	// The master sees every recording's picture.
	master := httptest.NewRequest(http.MethodGet, "/api/live/recordings/rec-1/image", nil)
	master = mux.SetURLVars(master.WithContext(context.WithValue(master.Context(), auth.ContextKeyIsMaster, true)), map[string]string{"recordingID": "rec-1"})
	rec := httptest.NewRecorder()
	h.Image(rec, master)
	if rec.Code != http.StatusOK {
		t.Fatalf("master: %d", rec.Code)
	}

	// A PIN-locked owner profile stays locked, whichever profile the request names.
	locked := profileaccess.Middleware(users.BelongsToAccount)(http.HandlerFunc(h.Image))
	req := httptest.NewRequest(http.MethodGet, "/api/live/recordings/rec-1/image?profileId=profile-1", nil)
	req = mux.SetURLVars(req.WithContext(context.WithValue(req.Context(), auth.ContextKeyAccountID, "acct-1")), map[string]string{"recordingID": "rec-1"})
	req = profileaccess.WithResourceGuard(req, func(w http.ResponseWriter, _ *http.Request, profileID string) bool {
		if profileID == "profile-1" {
			http.Error(w, "pin required", http.StatusForbidden)
			return false
		}
		return true
	})
	served = nil
	rec = httptest.NewRecorder()
	locked.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || len(served) != 0 {
		t.Fatalf("PIN-locked profile: %d, served %v", rec.Code, served)
	}

	// Without the bridge's image handling there are no pictures.
	h.images = nil
	if rec := get("rec-1", "?profileId=profile-1", "acct-1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("without images: %d", rec.Code)
	}
}
