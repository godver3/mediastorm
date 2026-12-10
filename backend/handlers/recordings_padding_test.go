package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"novastream/internal/auth"
	"novastream/models"
)

func TestRecordingsHandlerUpdatePadding(t *testing.T) {
	service := &fakeRecordingService{recording: models.Recording{
		ID: "rec-1", UserID: "profile-1", Status: models.RecordingStatusPending,
		PaddingBeforeSeconds: 300, PaddingAfterSeconds: 300,
	}}
	handler := NewRecordingsHandler(service, nil)
	ctx := context.WithValue(context.Background(), auth.ContextKeyIsMaster, true)
	req := httptest.NewRequest(http.MethodPatch, "/api/live/recordings/rec-1",
		strings.NewReader(`{"paddingAfterSeconds":900}`)).WithContext(ctx)
	req = mux.SetURLVars(req, map[string]string{"recordingID": "rec-1"})
	rec := httptest.NewRecorder()
	handler.UpdateRecording(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var got models.Recording
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.PaddingBeforeSeconds != 300 || got.PaddingAfterSeconds != 900 || !got.PaddingCustom {
		t.Fatalf("padding = %d/%d custom=%v, want 300/900 custom", got.PaddingBeforeSeconds, got.PaddingAfterSeconds, got.PaddingCustom)
	}
}

func TestRecordingsHandlerUpdatePaddingRequiresAField(t *testing.T) {
	service := &fakeRecordingService{recording: models.Recording{ID: "rec-1"}}
	handler := NewRecordingsHandler(service, nil)
	ctx := context.WithValue(context.Background(), auth.ContextKeyIsMaster, true)
	req := httptest.NewRequest(http.MethodPatch, "/api/live/recordings/rec-1", strings.NewReader(`{}`)).WithContext(ctx)
	req = mux.SetURLVars(req, map[string]string{"recordingID": "rec-1"})
	rec := httptest.NewRecorder()
	handler.UpdateRecording(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
