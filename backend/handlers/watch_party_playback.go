package handlers

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"novastream/models"
	"novastream/services/watchrooms"
)

func (h *WatchPartyHandler) PlaybackGrant(w http.ResponseWriter, r *http.Request) {
	roomID := mux.Vars(r)["roomID"]
	guestSession, guestID, ok := h.requireGuestSession(w, r, roomID)
	if !ok {
		return
	}
	room, err := h.service.GetForExternalGuest(r.Context(), roomID, guestID)
	if err != nil {
		h.writeError(w, err)
		return
	}
	// Paused is allowed so a guest following an episode change while the
	// host is paused can load the new source.
	if room.Status != models.WatchRoomStatusPlaying && room.Status != models.WatchRoomStatusPaused {
		writeJSONError(w, "watch party has not started", http.StatusConflict)
		return
	}
	source, err := h.service.ExternalSourceForGuest(r.Context(), roomID, guestID)
	if err != nil {
		h.writeError(w, err)
		return
	}
	duration := time.Until(guestSession.ExpiresAt)
	if duration > SharePlaybackSessionTTL {
		duration = SharePlaybackSessionTTL
	}
	streamSession, err := h.sessions.CreateWatchPartyPlayback(guestSession.AccountID, r.UserAgent(), clientIPForShare(r), duration, roomID, guestID, source.Resource)
	if err != nil {
		writeJSONError(w, "failed to grant watch party playback", http.StatusInternalServerError)
		return
	}
	values := url.Values{}
	for key, value := range source.Params {
		if watchPartySourceAllowedParams[key] || key == "profileId" {
			values.Set(key, value)
		}
	}
	values.Set("token", streamSession.Token)
	values.Set("shareMode", "1")
	values.Set("sharedSource", "1")
	values.Set("watchPartyRoomId", roomID)
	values.Set("startOffset", strconv.FormatFloat(room.Position, 'f', 2, 64))
	writeWatchRoomJSON(w, http.StatusOK, map[string]string{"url": h.serverBasePath + "/watch/playback.html?" + values.Encode()})
}

func (h *WatchPartyHandler) Heartbeat(w http.ResponseWriter, r *http.Request) {
	roomID := mux.Vars(r)["roomID"]
	_, guestID, ok := h.requireGuestSession(w, r, roomID)
	if !ok {
		return
	}
	if err := h.service.HeartbeatExternalGuest(r.Context(), roomID, guestID, r.UserAgent(), false); err != nil {
		h.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *WatchPartyHandler) writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, watchrooms.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, watchrooms.ErrNotCreator), errors.Is(err, watchrooms.ErrNotMember):
		status = http.StatusForbidden
	case errors.Is(err, watchrooms.ErrInviteUnavailable), errors.Is(err, watchrooms.ErrRoomEnded):
		status = http.StatusGone
	case errors.Is(err, watchrooms.ErrIncompatibleClient), errors.Is(err, watchrooms.ErrInvalidState), errors.Is(err, watchrooms.ErrInvalidMedia):
		status = http.StatusBadRequest
	case errors.Is(err, watchrooms.ErrShareLinksDisabled):
		status = http.StatusForbidden
	case errors.Is(err, watchrooms.ErrSourceUnavailable), errors.Is(err, watchrooms.ErrSourceConflict):
		status = http.StatusConflict
	}
	writeJSONError(w, strings.TrimSpace(err.Error()), status)
}

func (h *WatchPartyHandler) renderUnavailable(w http.ResponseWriter) {
	h.renderPage(w, "Invitation unavailable", `<p>This Watch Together invitation has expired, was replaced, or the room has ended.</p>`)
}

func (h *WatchPartyHandler) renderPage(w http.ResponseWriter, title, content string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	_, _ = w.Write([]byte(`<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1, maximum-scale=1, user-scalable=no"><title>` + html.EscapeString(title) + `</title><style>body{margin:0;min-height:100vh;display:grid;place-items:center;background:#070b14;color:#e2e8f0;font:16px system-ui;padding:24px;box-sizing:border-box}.card{width:min(480px,100%);background:#0f172a;border:1px solid #334155;border-radius:20px;padding:28px;box-sizing:border-box}h1{color:#fff;margin-top:0}h2{font-size:16px;margin-top:24px}p,#status{line-height:1.5;color:#cbd5e1}label{display:block;margin:18px 0 8px}input{width:100%;box-sizing:border-box;padding:14px;border-radius:10px;border:1px solid #475569;background:#020617;color:#fff;font-size:18px;text-transform:none}button{width:100%;margin-top:16px;padding:14px;border:0;border-radius:10px;background:#2563eb;color:#fff;font-size:17px;font-weight:700;cursor:pointer}button:disabled{opacity:.5;cursor:not-allowed}.ready-button.is-ready{background:#334155}.member{display:flex;justify-content:space-between;gap:16px;padding:10px 0;border-bottom:1px solid #1e293b}.member-state{color:#94a3b8;font-size:14px;white-space:nowrap}.inline-error{min-height:20px;margin-top:8px;color:#fca5a5;font-size:14px}a{color:#93c5fd}</style></head><body><main class="card"><h1>` + html.EscapeString(title) + `</h1>` + content + `</main></body></html>`))
}
