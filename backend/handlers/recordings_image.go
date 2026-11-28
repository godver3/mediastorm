package handlers

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"novastream/internal/auth"
	"novastream/internal/profileaccess"
	"novastream/models"
	"novastream/services/recordings"

	"github.com/gorilla/mux"
)

// recordingImageWidth is the default width of a recording's picture (the web
// client's list tile, at twice its size for dense screens).
const recordingImageWidth = 480

// SetImages sets what serves a recording's picture (the Jellyfin bridge's
// image handling: guide image, else a still from the file).
func (h *RecordingsHandler) SetImages(fn func(w http.ResponseWriter, r *http.Request, rec models.Recording, width int)) {
	h.images = fn
}

// Image serves a recording's picture: the programme's guide image, else a still
// from the recorded file. Pictures are 404 when neither exists.
func (h *RecordingsHandler) Image(w http.ResponseWriter, r *http.Request) {
	if h.service == nil || h.images == nil {
		http.Error(w, "recording images unavailable", http.StatusServiceUnavailable)
		return
	}
	recording, err := h.service.Get(strings.TrimSpace(mux.Vars(r)["recordingID"]))
	if err == nil && recording == nil {
		err = recordings.ErrRecordingNotFound
	}
	if err != nil {
		if errors.Is(err, recordings.ErrRecordingNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		log.Printf("[recordings] image lookup failed: %v", err)
		http.Error(w, "recording lookup failed", http.StatusInternalServerError)
		return
	}
	if !auth.IsMaster(r) {
		if _, ok := h.requireProfileOwnership(w, r, recording.UserID); !ok {
			return
		}
	}
	// The recording's profile may be PIN-locked although the request names another one.
	if !profileaccess.CheckResource(w, r, recording.UserID, "") {
		return
	}
	width := recordingImageWidth
	if n, err := strconv.Atoi(r.URL.Query().Get("width")); err == nil && n > 0 {
		width = min(n, 1280)
	}
	h.images(w, r, *recording, width)
}
