package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/recordings"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
)

type updateRecordingPayload struct {
	ProfileID            string `json:"profileId,omitempty"`
	PaddingBeforeSeconds *int   `json:"paddingBeforeSeconds,omitempty"`
	PaddingAfterSeconds  *int   `json:"paddingAfterSeconds,omitempty"`
	Protected            *bool  `json:"protected,omitempty"`
	Watched              *bool  `json:"watched,omitempty"`
}

// UpdateRecording changes a recording: a scheduled (or, padding after only,
// running) recording's padding, whether it is protected from automatic
// deletion, and whether it was watched.
func (h *RecordingsHandler) UpdateRecording(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	var payload updateRecordingPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	padding := payload.PaddingBeforeSeconds != nil || payload.PaddingAfterSeconds != nil
	retention := payload.Protected != nil || payload.Watched != nil
	if !padding && !retention {
		http.Error(w, "paddingBeforeSeconds, paddingAfterSeconds, protected or watched is required", http.StatusBadRequest)
		return
	}
	if retention && h.retention == nil {
		http.Error(w, "recording retention unavailable", http.StatusServiceUnavailable)
		return
	}
	recordingID := strings.TrimSpace(mux.Vars(r)["recordingID"])
	recording, err := h.service.Get(recordingID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, recordings.ErrRecordingNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if !auth.IsMaster(r) {
		if _, ok := h.requireProfileOwnership(w, r, recording.UserID); !ok {
			return
		}
	}
	if profileID := strings.TrimSpace(payload.ProfileID); profileID != "" && profileID != recording.UserID {
		http.Error(w, "recording profile does not match", http.StatusBadRequest)
		return
	}
	updated := recording
	if padding {
		padded, err := h.service.UpdatePadding(recordingID, payload.PaddingBeforeSeconds, payload.PaddingAfterSeconds)
		if err != nil {
			writeRecordingUpdateError(w, err)
			return
		}
		updated = &padded
	}
	if payload.Protected != nil {
		if err := h.retention.SetProtected(recordingID, *payload.Protected); err != nil {
			writeRecordingUpdateError(w, err)
			return
		}
	}
	if payload.Watched != nil {
		if err := h.retention.SetWatched(recording.UserID, recordingID, *payload.Watched); err != nil {
			writeRecordingUpdateError(w, err)
			return
		}
	}
	if retention {
		latest, err := h.service.Get(recordingID)
		if err != nil {
			writeRecordingUpdateError(w, err)
			return
		}
		updated = latest
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.recordingResponse(*updated))
}

func writeRecordingUpdateError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, recordings.ErrRecordingNotFound):
		status = http.StatusNotFound
	case errors.Is(err, recordings.ErrRecordingFinished), errors.Is(err, recordings.ErrRecordingStarted):
		status = http.StatusConflict
	case errors.Is(err, recordings.ErrRetentionUnavailable):
		status = http.StatusServiceUnavailable
	}
	http.Error(w, err.Error(), status)
}

// Storage reports the space recordings take, the free space where they are
// written and the storage limits; with a profile (required for accounts
// that are not the administrator) also what that profile's take.
func (h *RecordingsHandler) Storage(w http.ResponseWriter, r *http.Request) {
	if h.retention == nil {
		http.Error(w, "recording retention unavailable", http.StatusServiceUnavailable)
		return
	}
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if !auth.IsMaster(r) || profileID != "" {
		var ok bool
		if profileID, ok = h.requestProfile(w, r, profileID); !ok {
			return
		}
	}
	usage, err := h.retention.StorageUsage(profileID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !auth.IsMaster(r) {
		// Accounts see their profile's recordings, not the server's.
		// The default keep their rules may follow is theirs to know.
		usage = models.RecordingStorage{UsedBytes: usage.ProfileUsedBytes, ProfileUsedBytes: usage.ProfileUsedBytes, ProfileOnly: true,
			DefaultKeep: usage.DefaultKeep}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(usage)
}

// PreviewDefaultKeep answers GET .../recording-storage/default-keep-preview
// ?mode=&n= (master only): how many recordings, and how many bytes, making
// that the server's default keep would delete now. Nothing is deleted.
func (h *RecordingsHandler) PreviewDefaultKeep(w http.ResponseWriter, r *http.Request) {
	if h.retention == nil {
		http.Error(w, "recording retention unavailable", http.StatusServiceUnavailable)
		return
	}
	if !auth.IsMaster(r) {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	query := r.URL.Query()
	keep := models.RecordingKeep{Mode: models.RecordingKeepMode(strings.TrimSpace(query.Get("mode")))}
	if raw := strings.TrimSpace(query.Get("n")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			http.Error(w, "n must be a whole number", http.StatusBadRequest)
			return
		}
		keep.N = n
	}
	preview, err := h.retention.PreviewDefaultKeep(r.Context(), keep)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, recordings.ErrInvalidDefaultKeep) || errors.Is(err, recordings.ErrInvalidKeep) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(preview)
}
