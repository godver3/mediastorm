package jellyfinbridge

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

// handleStream serves /Videos/{id}/stream[.ext] for direct play. Android TV
// sends no credentials on media URLs, so the random PlaySessionId (or the
// MediaSourceId) is the capability that authorizes the request.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	itemID := normalizeID(pathVar(r, "id"))
	sess, ok := s.mediaSession(r, itemID, queryValue(r, "MediaSourceId"))
	if !ok {
		// External players stream without PlaybackInfo: open a session.
		if caller, authed := s.authenticate(r); authed {
			if s.playbackStopped(caller.Profile.ID, itemID) {
				// Opening a session would count as starting the item again.
				writeError(w, http.StatusGone, "Playback was stopped by the server")
				return
			}
			sess, ok = s.openStreamSession(r, caller, itemID, queryValue(r, "MediaSourceId"))
		}
	}
	if !ok || sess.ItemID != itemID {
		writeError(w, http.StatusNotFound, "Unknown play session")
		return
	}
	p, ok := s.principalForSession(r, sess)
	if !ok {
		writeError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if sess.Live {
		s.forwardLiveStream(w, r, p, sess)
		return
	}
	if s.playbackStopped(p.Profile.ID, sess.ItemID) {
		writeError(w, http.StatusGone, "Playback was stopped by the server")
		return
	}
	// The stream may still be resolving: PlaybackInfo answers after a
	// bounded wait, and picking a release (a preset version, Auto: Avoid
	// Video Transcoding) can take longer. Direct players such as mpv retry
	// only briefly, so wait here as the HLS playlist does.
	sess.mu.Lock()
	owner := sess.owner
	sess.mu.Unlock()
	status := s.awaitPrequeue(r.Context(), p, sess, resolveWaitFor(owner, lazyResolveWait))
	if status != nil && status.Status == playback.PrequeueStatusFailed {
		log.Printf("[jellyfin-bridge] stream for %s: %s", sess.ItemID, firstNonEmpty(status.Error, "no playable release"))
		if r.Context().Err() == nil {
			s.plays.remove(sess.ID)
		}
		writeError(w, http.StatusServiceUnavailable, "Stream not available")
		return
	}
	if status == nil || status.StreamPath == "" {
		writeError(w, http.StatusServiceUnavailable, "Stream not resolved yet")
		return
	}
	if sess.Ref.Kind == refRecording && s.streamRunningRecording(w, r, p, sess) {
		return
	}
	// A replacement for a failing release is ready: the client's player
	// fails over to PlaybackInfo (migrate.go).
	s.checkSourceTrouble(sess, "")
	if s.cutoverReady(sess) {
		writeError(w, http.StatusServiceUnavailable, "Switching to another release")
		return
	}
	if r.Method != http.MethodHead && s.migratable(sess) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer sess.trackDirectStream(cancel)()
		go s.watchDirectStream(ctx, sess, status)
		r = r.WithContext(ctx)
	}
	// transmux=0: serve the original bytes with Range support; native
	// players demux MKV/MP4 themselves.
	q := url.Values{"path": {status.StreamPath}, "profileId": {p.Profile.ID}, "transmux": {"0"}}
	// The same details as an HLS start, so Active Streams shows the profile
	// and title instead of "Unknown" and the file name.
	q.Set("profileName", p.Profile.Name)
	if p.Client.DeviceID != "" {
		q.Set("clientId", "jellyfin-"+p.Client.DeviceID)
	}
	s.addMediaMetadata(q, sess)
	forward(w, r, p, s.deps.Handlers.Stream, "/api/video/stream?"+q.Encode(), nil)
}

// mediaSession finds the play session of a media request: by PlaySessionId,
// by a media source ID the bridge handed out, or, for a request with the
// user's token, the user's newest play session of the item. Clients such as
// Plezy build static stream and subtitle URLs themselves, with the item's own
// ID as media source and no play session.
func (s *Server) mediaSession(r *http.Request, itemID, mediaSourceID string) (*playSession, bool) {
	if sess, ok := s.plays.get(queryValue(r, "PlaySessionId")); ok && sess.ItemID == itemID {
		return sess, true
	}
	if sess, ok := s.playByMediaSource(mediaSourceID); ok && sess.ItemID == itemID {
		return sess, true
	}
	// The media source ETag is the per-device source ID (a capability) even
	// when the source carries the item ID; Android TV passes it as tag on its
	// token-less direct play URL.
	if sess, ok := s.playByMediaSource(queryValue(r, "Tag")); ok && sess.ItemID == itemID {
		return sess, true
	}
	p, ok := s.authenticate(r)
	if !ok {
		return nil, false
	}
	if sess, ok := s.plays.latestForItem(p.Profile.ID, itemID, p.Client.DeviceID, ""); ok {
		return sess, true
	}
	return s.plays.latestForProfileItem(p.Profile.ID, itemID)
}

func (s *Server) playByMediaSource(mediaSourceID string) (*playSession, bool) {
	mediaSourceID = strings.ToLower(strings.TrimSpace(mediaSourceID))
	if mediaSourceID == "" {
		return nil, false
	}
	s.plays.mu.Lock()
	defer s.plays.mu.Unlock()
	// VOD media source IDs are stable per device and item, so a replaced
	// play session can share one; the newest is the live one.
	var best *playSession
	for _, sess := range s.plays.byID {
		if sess.MediaSourceID == mediaSourceID && (best == nil || sess.created.After(best.created)) {
			best = sess
		}
	}
	return best, best != nil
}

// principalForSession authenticates a media request: a token if present,
// otherwise the play session's owner (the session ID is the capability).
// The owner's token is re-validated so logout, revocation, password changes
// and account expiry also end token-less streaming.
func (s *Server) principalForSession(r *http.Request, sess *playSession) (*principal, bool) {
	if p, ok := s.authenticate(r); ok {
		return p, p.Profile.ID == sess.ProfileID
	}
	sess.mu.Lock()
	owner := sess.owner
	sess.mu.Unlock()
	if owner == nil {
		return nil, false
	}
	session, err := s.deps.Sessions.ValidateScoped(owner.Session.Token, models.SessionScopeJellyfin)
	if err != nil || (s.deps.Accounts != nil && s.deps.Accounts.IsExpired(session.AccountID)) {
		s.plays.remove(sess.ID)
		return nil, false
	}
	profile, ok := s.deps.Users.Get(sess.ProfileID)
	if !ok || !s.deps.Users.BelongsToAccount(profile.ID, session.AccountID) {
		return nil, false
	}
	return &principal{Session: session, Profile: profile, Client: owner.Client}, true
}

// liveHLSSession returns the cached mediastorm HLS session for key if it is
// still alive. Sessions reaped by the HLS manager (long pause, idle cleanup)
// are dropped so the caller creates a fresh one.
func (s *Server) liveHLSSession(ctx context.Context, p *principal, sess *playSession, key string) (string, string, bool) {
	sess.mu.Lock()
	id, ok := sess.hls[key]
	file := sess.hlsFiles[id]
	sess.mu.Unlock()
	if !ok {
		return "", "", false
	}
	if file == "" {
		file = "stream.m3u8"
	}
	if s.deps.Handlers.HLSKeepAlive != nil {
		req := internalRequest(ctx, p, http.MethodPost, "/api/video/hls/"+id+"/keepalive", nil, map[string]string{"sessionID": id})
		if code, err := callJSON(s.deps.Handlers.HLSKeepAlive, req, nil); err != nil && code == http.StatusNotFound {
			sess.mu.Lock()
			delete(sess.hls, key)
			delete(sess.hlsOwners, id)
			delete(sess.hlsFiles, id)
			sess.mu.Unlock()
			return "", "", false
		}
	}
	return id, file, true
}

// classifyStartError marks HLS start rejections that retrying the same
// resolved stream cannot fix (bad/expired source: 4xx other than rate
// limits) as definitive; server errors and cancellations stay transient.
func classifyStartError(code int, err error) error {
	if code == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: %w: %v", errStreamFailed, errUncopyable, err)
	}
	if code >= 400 && code < 500 && code != http.StatusTooManyRequests && code != http.StatusRequestTimeout {
		return fmt.Errorf("%w: %v", errStreamFailed, err)
	}
	return err
}

// playlistFile names the playlist inside an HLS session URL.
func playlistFile(playlistURL string) string {
	if strings.HasSuffix(playlistURL, "master.m3u8") {
		return "master.m3u8"
	}
	return "stream.m3u8"
}

// --- external subtitles -----------------------------------------------------

type subtitleStartResponse struct {
	SessionID string `json:"sessionId"`
}

// handleSubtitle serves /Videos/{id}/{msid}/Subtitles/{index}/.../Stream.{fmt}
// by extracting the text track with mediastorm's subtitle extractor.
// subtitleExtractWait is how long a subtitle request waits for the
// extraction to finish (a variable for tests).
var subtitleExtractWait = 10 * time.Minute

func (s *Server) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.mediaSession(r, normalizeID(pathVar(r, "id")), pathVar(r, "msid"))
	if !ok {
		writeError(w, http.StatusNotFound, "Unknown play session")
		return
	}
	p, ok := s.principalForSession(r, sess)
	if !ok {
		writeError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	sess.mu.Lock()
	status := sess.status
	sess.mu.Unlock()
	if status == nil || status.StreamPath == "" || s.deps.Handlers.SubtitleStart == nil {
		writeError(w, http.StatusNotFound, "Subtitles not available")
		return
	}
	absolute := parseIntDefault(pathVar(r, "index"), -1)
	relative := -1
	for i, track := range status.SubtitleTracks {
		idx := subtitleTrackIndex(track)
		if idx == absolute {
			relative = i
			break
		}
	}
	if relative < 0 {
		writeError(w, http.StatusNotFound, "Unknown subtitle stream")
		return
	}
	// Stream.vtt and Stream.js (jellyfin-web's JSON cues) come from a WebVTT
	// extraction, Stream.ass/.ssa keep the track's own format.
	format, file := "vtt", "subtitles.vtt"
	want := strings.ToLower(pathVar(r, "fmt"))
	if want == "ass" || want == "ssa" {
		format, file = "ass", "subtitles.ass"
	}
	q := url.Values{"path": {status.StreamPath}, "subtitleTrack": {strconv.Itoa(relative)}, "format": {format}}
	var started subtitleStartResponse
	if _, err := callJSON(s.deps.Handlers.SubtitleStart, internalRequest(r.Context(), p, http.MethodGet, "/api/video/subtitles/start?"+q.Encode(), nil, nil), &started); err != nil || started.SessionID == "" {
		log.Printf("[jellyfin-bridge] subtitle extract: %v", err)
		writeError(w, http.StatusServiceUnavailable, "Subtitle extraction failed")
		return
	}
	// The extractor writes progressively; clients fetch the file once, so wait
	// for it to finish (text tracks extract in seconds).
	if s.deps.SubtitleDone != nil {
		// Clients load external subtitles once, so serve them complete. Text
		// tracks of remote files are interleaved with the video and can take
		// minutes to extract.
		deadline := time.Now().Add(subtitleExtractWait)
		done := s.deps.SubtitleDone(started.SessionID)
		for !done && time.Now().Before(deadline) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			done = s.deps.SubtitleDone(started.SessionID)
		}
		// A partial file would look complete to a client that loads it once
		// (jellyfin-web keeps Stream.js cues for the whole playback), so the
		// track ends early with no sign of it. Report it as unavailable.
		if !done {
			log.Printf("[jellyfin-bridge] subtitle extract %s still running after %s", started.SessionID, subtitleExtractWait)
			w.Header().Set("Retry-After", "60")
			writeError(w, http.StatusServiceUnavailable, "Subtitles are still being extracted")
			return
		}
	}
	vars := map[string]string{"sessionID": started.SessionID}
	target := "/api/video/subtitles/" + started.SessionID + "/" + file
	if want != "js" {
		forward(w, r, p, s.deps.Handlers.SubtitleServe, target, vars)
		return
	}
	rec := httptest.NewRecorder()
	forward(rec, r, p, s.deps.Handlers.SubtitleServe, target, vars)
	if rec.Code != http.StatusOK {
		writeError(w, rec.Code, "Subtitles not available")
		return
	}
	writeJSON(w, http.StatusOK, subtitleTrackInfo{TrackEvents: vttTrackEvents(rec.Body.String())})
}
