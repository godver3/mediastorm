package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/libraryaccess"
	"novastream/services/sessions"
	"novastream/services/watchrooms"
)

const watchPartyCookieName = "strmr_watch_party"

type WatchPartyHandler struct {
	service        *watchrooms.Service
	sessions       *sessions.Service
	serverBasePath string
	libraryAccess  *libraryaccess.Service
	settings       watchPartySettingsProvider
}

type watchPartySettingsProvider interface {
	Load() (config.Settings, error)
}

func (h *WatchPartyHandler) SetLibraryAccessService(service *libraryaccess.Service) {
	h.libraryAccess = service
}

func (h *WatchPartyHandler) SetSettingsProvider(provider watchPartySettingsProvider) {
	h.settings = provider
}

func NewWatchPartyHandler(service *watchrooms.Service, sessionsService *sessions.Service, serverBasePath string) *WatchPartyHandler {
	serverBasePath = "/" + strings.Trim(serverBasePath, "/")
	if serverBasePath == "/" {
		serverBasePath = ""
	}
	return &WatchPartyHandler{service: service, sessions: sessionsService, serverBasePath: serverBasePath}
}

type watchPartyInviteView struct {
	URL        string    `json:"url"`
	LandingURL string    `json:"landingUrl"`
	ShortCode  string    `json:"shortCode"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

func (h *WatchPartyHandler) CreateInvitation(w http.ResponseWriter, r *http.Request) {
	externalBaseURL, err := h.externalBaseURL()
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusPreconditionRequired)
		return
	}
	invite, err := h.service.CreateExternalInvitation(r.Context(), auth.GetAccountID(r), mux.Vars(r)["userID"], mux.Vars(r)["roomID"])
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeWatchRoomJSON(w, http.StatusCreated, watchPartyInviteView{
		URL: externalBaseURL + "/watch-party/" + invite.Token, LandingURL: externalBaseURL + "/watch-party",
		ShortCode: invite.ShortCode, ExpiresAt: invite.ExpiresAt,
	})
}

func (h *WatchPartyHandler) externalBaseURL() (string, error) {
	if h.settings == nil {
		return "", errors.New("external backend URL is required for external Watch Together access")
	}
	settings, err := h.settings.Load()
	if err != nil {
		return "", errors.New("unable to load the external backend URL")
	}
	if err := settings.Server.NormalizeExternalBackendURL(); err != nil {
		return "", err
	}
	baseURL := strings.TrimRight(settings.Server.ExternalBackendURL, "/")
	if baseURL == "" {
		return "", errors.New("external backend URL is required for external Watch Together access")
	}
	return baseURL, nil
}

func (h *WatchPartyHandler) RevokeInvitation(w http.ResponseWriter, r *http.Request) {
	err := h.service.RevokeExternalInvitation(r.Context(), auth.GetAccountID(r), mux.Vars(r)["userID"], mux.Vars(r)["roomID"])
	if err != nil {
		h.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var watchPartySourceAllowedParams = map[string]bool{
	"mediaType": true, "title": true, "seriesTitle": true, "displayName": true,
	"year": true, "seasonNumber": true, "episodeNumber": true, "episodeName": true,
	"imdbId": true, "tvdbId": true, "tmdbId": true, "titleId": true,
	"headerImage": true, "posterUrl": true, "dv": true, "hdr10": true,
	"dvProfile": true, "forceAAC": true, "preselectedAudioTrack": true,
	"preselectedSubtitleTrack": true,
}

func (h *WatchPartyHandler) BindSource(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source  string                   `json:"source"`
		Params  map[string]string        `json:"params"`
		Episode *models.WatchRoomEpisode `json:"episode,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	source := strings.TrimSpace(body.Source)
	if source == "" {
		writeJSONError(w, "playback source is required", http.StatusBadRequest)
		return
	}
	profileID := mux.Vars(r)["userID"]
	if h.libraryAccess != nil {
		recognized, allowed, err := h.libraryAccess.CanAccessStream(r.Context(), source, auth.GetAccountID(r), profileID, auth.IsMaster(r))
		if err != nil {
			writeJSONError(w, "failed to verify library access", http.StatusInternalServerError)
			return
		}
		if recognized && !allowed {
			writeJSONError(w, "playback source not found", http.StatusNotFound)
			return
		}
	}
	params := make(map[string]string, len(body.Params)+1)
	for key, value := range body.Params {
		value = strings.TrimSpace(value)
		if value != "" && watchPartySourceAllowedParams[key] {
			params[key] = value
		}
	}
	params["profileId"] = profileID
	_, err := h.service.BindExternalSource(r.Context(), auth.GetAccountID(r), profileID, mux.Vars(r)["roomID"], source, params, body.Episode)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeWatchRoomJSON(w, http.StatusOK, map[string]bool{"ready": true})
}

func (h *WatchPartyHandler) Landing(w http.ResponseWriter, _ *http.Request) {
	h.renderPage(w, "Join a Watch Together room", `<p>Enter the code shown on the host's TV.</p>
		<form method="post" action="`+html.EscapeString(h.serverBasePath)+`/watch-party/code"><input id="watch-party-code" name="code" maxlength="9" autocomplete="one-time-code" autocapitalize="characters" spellcheck="false" placeholder="ABCD-EFGH" required><button type="submit">Continue</button></form>
		<script>const codeInput=document.getElementById('watch-party-code');codeInput.addEventListener('input',()=>{const compact=codeInput.value.toUpperCase().replace(/[^A-Z2-7]/g,'').slice(0,8);codeInput.value=compact.length>4?compact.slice(0,4)+'-'+compact.slice(4):compact;});</script>`)
}

func (h *WatchPartyHandler) ResolveCode(w http.ResponseWriter, r *http.Request) {
	invite, err := h.service.ResolveExternalInvitation(r.Context(), r.FormValue("code"), true)
	if err != nil {
		h.renderUnavailable(w)
		return
	}
	http.Redirect(w, r, h.serverBasePath+"/watch-party/code/"+invite.ShortCode, http.StatusSeeOther)
}

func (h *WatchPartyHandler) OpenToken(w http.ResponseWriter, r *http.Request) {
	h.openInvitation(w, r, mux.Vars(r)["token"], false)
}

func (h *WatchPartyHandler) OpenCode(w http.ResponseWriter, r *http.Request) {
	h.openInvitation(w, r, mux.Vars(r)["code"], true)
}

func (h *WatchPartyHandler) openInvitation(w http.ResponseWriter, r *http.Request, secret string, byCode bool) {
	invite, err := h.service.ResolveExternalInvitation(r.Context(), secret, byCode)
	if err != nil {
		h.renderUnavailable(w)
		return
	}
	room, err := h.service.GetForExternalInvite(r.Context(), invite.RoomID)
	if err != nil {
		h.renderUnavailable(w)
		return
	}
	action := h.serverBasePath + "/watch-party/"
	if byCode {
		action += "code/" + invite.ShortCode
	} else {
		action += secret
	}
	h.renderPage(w, "Join "+room.Title, `<p><strong>`+html.EscapeString(room.CreatorName)+`</strong> invited you to watch <strong>`+html.EscapeString(room.Title)+`</strong>.</p>
		<form method="post" action="`+html.EscapeString(action)+`"><label for="name">Display name</label><input id="name" name="name" maxlength="40" autocomplete="nickname" required><button type="submit">Join room</button></form>`)
}

func (h *WatchPartyHandler) JoinToken(w http.ResponseWriter, r *http.Request) {
	h.joinInvitation(w, r, mux.Vars(r)["token"], false)
}

func (h *WatchPartyHandler) JoinCode(w http.ResponseWriter, r *http.Request) {
	h.joinInvitation(w, r, mux.Vars(r)["code"], true)
}

func (h *WatchPartyHandler) joinInvitation(w http.ResponseWriter, r *http.Request, secret string, byCode bool) {
	invite, err := h.service.ResolveExternalInvitation(r.Context(), secret, byCode)
	if err != nil {
		h.renderUnavailable(w)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len([]rune(name)) > 40 {
		h.renderPage(w, "Display name required", `<p>Enter a display name of 40 characters or fewer.</p><p><a href="javascript:history.back()">Go back</a></p>`)
		return
	}
	capabilities := models.WatchRoomClientCapabilities{StateSync: true, ProtocolVersion: 1}
	if session, guestID, ok := h.guestSession(r, invite.RoomID); ok {
		if _, err := h.service.JoinExternalGuest(r.Context(), invite, guestID, name, r.UserAgent(), capabilities); err != nil {
			h.writeError(w, err)
			return
		}
		// Refresh the browser cookie while preserving the room-scoped token. A
		// returning guest must keep the same derived member ID so browser back /
		// rejoin cannot leave an orphaned Away member in the room.
		h.setWatchPartyCookie(w, r, session)
		h.redirectToRoom(w, r, invite.RoomID)
		return
	}
	duration := time.Until(invite.ExpiresAt)
	if duration <= 0 {
		h.renderUnavailable(w)
		return
	}
	session, err := h.sessions.CreateScopedWithResource(invite.AccountID, false, r.UserAgent(), clientIPForShare(r), duration, models.SessionScopeWatchParty, invite.RoomID)
	if err != nil {
		http.Error(w, "failed to join watch party", http.StatusInternalServerError)
		return
	}
	guestID := watchPartyGuestID(session.Token)
	if _, err := h.service.JoinExternalGuest(r.Context(), invite, guestID, name, r.UserAgent(), capabilities); err != nil {
		_ = h.sessions.Revoke(session.Token)
		h.writeError(w, err)
		return
	}
	h.setWatchPartyCookie(w, r, session)
	h.redirectToRoom(w, r, invite.RoomID)
}

func (h *WatchPartyHandler) setWatchPartyCookie(w http.ResponseWriter, r *http.Request, session models.Session) {
	http.SetCookie(w, &http.Cookie{Name: watchPartyCookieName, Value: session.Token, Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode, Expires: session.ExpiresAt})
}

func (h *WatchPartyHandler) redirectToRoom(w http.ResponseWriter, r *http.Request, roomID string) {
	http.Redirect(w, r, h.serverBasePath+"/watch-party/room/"+roomID, http.StatusSeeOther)
}

func watchPartyGuestID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

func (h *WatchPartyHandler) guestSession(r *http.Request, roomID string) (models.Session, string, bool) {
	session, guestID, err := h.lookupGuestSession(r, roomID)
	return session, guestID, err == nil
}

// errGuestSessionMissing means the request carries no usable guest session for
// the room. Any other lookupGuestSession error is a failure to load the session
// (for example a brief database outage) and must not be reported as 401: the
// web player treats 401 as the end of the room and stops playback for good.
var errGuestSessionMissing = errors.New("watch party session required")

func (h *WatchPartyHandler) lookupGuestSession(r *http.Request, roomID string) (models.Session, string, error) {
	if session, guestID, ok := verifiedGuestFromContext(r, roomID); ok {
		return session, guestID, nil
	}
	cookie, err := r.Cookie(watchPartyCookieName)
	if err != nil || h.sessions == nil {
		return models.Session{}, "", errGuestSessionMissing
	}
	session, err := h.sessions.Validate(cookie.Value)
	if err != nil {
		if errors.Is(err, sessions.ErrSessionNotFound) || errors.Is(err, sessions.ErrSessionExpired) || errors.Is(err, sessions.ErrInvalidToken) {
			return models.Session{}, "", errGuestSessionMissing
		}
		return models.Session{}, "", err
	}
	if session.Scope != models.SessionScopeWatchParty || session.ScopeResource != roomID {
		return models.Session{}, "", errGuestSessionMissing
	}
	return session, watchPartyGuestID(session.Token), nil
}

// requireGuestSession resolves the guest session for a JSON endpoint, writing
// 401 when there is none and 503 when it could not be loaded.
func (h *WatchPartyHandler) requireGuestSession(w http.ResponseWriter, r *http.Request, roomID string) (models.Session, string, bool) {
	session, guestID, err := h.lookupGuestSession(r, roomID)
	switch {
	case err == nil:
		return session, guestID, true
	case errors.Is(err, errGuestSessionMissing):
		writeJSONError(w, "watch party session required", http.StatusUnauthorized)
	default:
		writeJSONError(w, "watch party session temporarily unavailable", http.StatusServiceUnavailable)
	}
	return models.Session{}, "", false
}

type watchPartyRoomView struct {
	ID                string                   `json:"id"`
	Title             string                   `json:"title"`
	CreatorName       string                   `json:"creatorName"`
	Status            string                   `json:"status"`
	WaitingForReady   bool                     `json:"waitingForReady"`
	Position          float64                  `json:"position"`
	Revision          int64                    `json:"revision"`
	Members           []models.WatchRoomMember `json:"members"`
	CurrentGuestReady bool                     `json:"currentGuestReady"`
	PlaybackReady     bool                     `json:"playbackReady"`
	Episode           *models.WatchRoomEpisode `json:"episode,omitempty"`
	// SourceBoundAt changes whenever the host binds a new source (a new
	// episode); a guest already playing reloads when it changes.
	SourceBoundAt *time.Time `json:"sourceBoundAt,omitempty"`
}

func externalRoomView(room *models.WatchRoom, guestID string) watchPartyRoomView {
	members := make([]models.WatchRoomMember, 0, len(room.Members))
	currentGuestReady := false
	for _, member := range room.Members {
		if member.Joined {
			if member.IsGuest && member.ProfileID == "guest:"+guestID {
				currentGuestReady = member.Ready
			}
			member.ProfileID = ""
			member.IconURL = ""
			member.ClientID = ""
			members = append(members, member)
		}
	}
	return watchPartyRoomView{ID: room.ID, Title: room.Title, CreatorName: room.CreatorName, Status: room.Status,
		WaitingForReady: room.WaitingForReady, Position: room.Position, Revision: room.Revision, Members: members,
		CurrentGuestReady: currentGuestReady, Episode: room.Episode}
}

func (h *WatchPartyHandler) RoomPage(w http.ResponseWriter, r *http.Request) {
	roomID := mux.Vars(r)["roomID"]
	_, guestID, ok := h.guestSession(r, roomID)
	if !ok {
		h.renderUnavailable(w)
		return
	}
	room, err := h.service.GetForExternalGuest(r.Context(), roomID, guestID)
	if err != nil {
		h.renderUnavailable(w)
		return
	}
	content := `<p>Connected to <strong>` + html.EscapeString(room.Title) + `</strong>.</p>
	<div id="status">Waiting for the host…</div>
	<div id="members"></div>
	<button id="readyButton" class="ready-button" type="button" onclick="toggleReady()">I’m ready</button>
	<div id="readyError" class="inline-error" role="status"></div>
	<script>
	const roomId=` + string(mustJSON(roomID)) + `;
	const base=` + string(mustJSON(h.serverBasePath)) + `;
	let grantRequested=false;
	let currentGuestReady=false;
	let readyBusy=false;
	function renderReady(room){
		currentGuestReady=Boolean(room.currentGuestReady);
		const button=document.getElementById('readyButton');
		button.hidden=room.status!=='lobby';
		button.disabled=readyBusy||room.status!=='lobby';
		button.classList.toggle('is-ready',currentGuestReady);
		button.textContent=currentGuestReady?'Mark not ready':'I’m ready';
	}
	async function toggleReady(){
		if(readyBusy)return;
		readyBusy=true;
		const button=document.getElementById('readyButton');
		const error=document.getElementById('readyError');
		button.disabled=true;
		error.textContent='';
		try{
			const response=await fetch(base+'/api/watch-party/room/'+encodeURIComponent(roomId)+'/ready',{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify({ready:!currentGuestReady})});
			if(!response.ok)throw new Error('Unable to update readiness.');
			currentGuestReady=!currentGuestReady;
			button.classList.toggle('is-ready',currentGuestReady);
			button.textContent=currentGuestReady?'Mark not ready':'I’m ready';
		}catch(err){error.textContent=err&&err.message?err.message:'Unable to update readiness.'}
		finally{readyBusy=false;button.disabled=false}
	}
	async function refresh(){
		try{
			const response=await fetch(base+'/api/watch-party/room/'+encodeURIComponent(roomId),{credentials:'same-origin',cache:'no-store'});
			if(!response.ok)throw new Error();
			const room=await response.json();
			renderReady(room);
			document.getElementById('status').textContent=room.status==='lobby'?'Waiting for the host to start…':room.status==='ended'?'This room has ended.':room.waitingForReady?'Preparing synchronized playback…':room.playbackReady?'Joining playback…':'The host is preparing playback…';
			document.getElementById('members').innerHTML='<h2>In the room</h2>'+room.members.map(m=>{const state=!m.present?'Away':m.buffering?'Buffering':m.ready?'Ready':'Not ready';return '<div class="member"><span>'+escapeHTML(m.name)+(m.isCreator?' · Host':'')+'</span><span class="member-state">'+state+'</span></div>'}).join('');
			if(room.status==='playing'&&room.playbackReady&&!grantRequested){
				grantRequested=true;
				const grant=await fetch(base+'/api/watch-party/room/'+encodeURIComponent(roomId)+'/playback-grant',{method:'POST',credentials:'same-origin'});
				if(!grant.ok)throw new Error();
				const payload=await grant.json();
				window.location.replace(payload.url);
			}
		}catch{grantRequested=false;document.getElementById('status').textContent='Unable to reach the room.'}
	}
	function escapeHTML(v){const d=document.createElement('div');d.textContent=v||'';return d.innerHTML}
	refresh();setInterval(refresh,2000);
	</script>`
	h.renderPage(w, "Watch Together", content)
}

func mustJSON(value string) []byte {
	b, _ := json.Marshal(value)
	return b
}

func (h *WatchPartyHandler) RoomSnapshot(w http.ResponseWriter, r *http.Request) {
	roomID := mux.Vars(r)["roomID"]
	_, guestID, ok := h.requireGuestSession(w, r, roomID)
	if !ok {
		return
	}
	buffering, _ := strconv.ParseBool(r.URL.Query().Get("buffering"))
	if err := h.service.HeartbeatExternalGuest(r.Context(), roomID, guestID, r.UserAgent(), buffering); err != nil {
		h.writeError(w, err)
		return
	}
	room, err := h.service.GetForExternalGuest(r.Context(), roomID, guestID)
	if err != nil {
		h.writeError(w, err)
		return
	}
	view := externalRoomView(room, guestID)
	if source, err := h.service.ExternalSourceForGuest(r.Context(), roomID, guestID); err == nil {
		view.PlaybackReady = true
		boundAt := source.BoundAt
		view.SourceBoundAt = &boundAt
	}
	writeWatchRoomJSON(w, http.StatusOK, view)
}

func (h *WatchPartyHandler) Ready(w http.ResponseWriter, r *http.Request) {
	roomID := mux.Vars(r)["roomID"]
	_, guestID, ok := h.requireGuestSession(w, r, roomID)
	if !ok {
		return
	}
	var body struct {
		Ready bool `json:"ready"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := h.service.SetExternalGuestReady(r.Context(), roomID, guestID, body.Ready); err != nil {
		h.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
