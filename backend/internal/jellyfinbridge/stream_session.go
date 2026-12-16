package jellyfinbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

// subtitleExtractWait is how long a subtitle request waits for the
// extraction to finish (a variable for tests).
var subtitleExtractWait = 10 * time.Minute

// handleSubtitle serves /Videos/{id}/{msid}/Subtitles/{index}/.../Stream.{fmt}
// by extracting the text track with mediastorm's subtitle extractor.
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
	absolute := parseIntDefault(pathVar(r, "index"), -1)
	want := strings.ToLower(pathVar(r, "fmt"))
	sess.mu.Lock()
	status := sess.status
	file, external := sess.subtitleFiles[absolute]
	sess.mu.Unlock()
	if external {
		serveSubtitleFile(w, file, want)
		return
	}
	if status == nil || status.StreamPath == "" || s.deps.Handlers.SubtitleStart == nil {
		writeError(w, http.StatusNotFound, "Subtitles not available")
		return
	}
	relative := -1
	bitmap, pgs := false, false
	for i, track := range status.SubtitleTracks {
		idx := subtitleTrackIndex(track)
		if idx == absolute {
			relative, bitmap = i, track.IsBitmap
			codec := strings.ToLower(track.Codec)
			pgs = codec == "hdmv_pgs_subtitle" || codec == "pgssub"
			break
		}
	}
	if relative < 0 {
		writeError(w, http.StatusNotFound, "Unknown subtitle stream")
		return
	}
	// Stream.vtt, Stream.srt and Stream.js (jellyfin-web's JSON cues) come
	// from a WebVTT extraction, Stream.ass/.ssa keep the track's own format,
	// Stream.sup is a PGS track copied out as it is.
	format, name := "vtt", "subtitles.vtt"
	switch {
	case want == "ass" || want == "ssa":
		format, name = "ass", "subtitles.ass"
	case want == "sup":
		format, name = "sup", "subtitles.sup"
	}
	// A .sup file holds PGS only; other picture tracks (VobSub, DVB) have no
	// format here.
	if bitmap != (format == "sup") || (format == "sup" && !pgs) {
		writeError(w, http.StatusNotFound, "Subtitle stream not available in this format")
		return
	}
	q := url.Values{"path": {status.StreamPath}, "subtitleTrack": {strconv.Itoa(relative)}, "format": {format}}
	var started subtitleStartResponse
	if _, err := callJSON(s.deps.Handlers.SubtitleStart, internalRequest(r.Context(), p, http.MethodGet, "/api/video/subtitles/start?"+q.Encode(), nil, nil), &started); err != nil || started.SessionID == "" {
		log.Printf("[jellyfin-bridge] subtitle extract: %v", err)
		writeError(w, http.StatusServiceUnavailable, "Subtitle extraction failed")
		return
	}
	// The extractor writes progressively, but clients load external subtitles
	// once, so they are served complete. Text tracks of remote files are
	// interleaved with the video and can take minutes to extract: a client
	// waiting that long without a byte gives up (ExoPlayer's read timeout),
	// so WebVTT, SubRip and JSON cues start at once and are kept alive with
	// blank lines (whitespace in JSON), which their parsers skip.
	trickle := newSubtitleTrickle(w, want)
	if s.deps.SubtitleDone != nil {
		deadline := time.Now().Add(subtitleExtractWait)
		done := s.deps.SubtitleDone(started.SessionID)
		for !done && time.Now().Before(deadline) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			done = s.deps.SubtitleDone(started.SessionID)
			trickle.keepAlive()
		}
		// A partial file would look complete to a client that loads it once
		// (jellyfin-web keeps Stream.js cues for the whole playback), so the
		// track ends early with no sign of it. Report it as unavailable, or
		// cut a response already started, which the client sees as a failed
		// load.
		if !done {
			log.Printf("[jellyfin-bridge] subtitle extract %s still running after %s", started.SessionID, subtitleExtractWait)
			if trickle.started {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Retry-After", "60")
			writeError(w, http.StatusServiceUnavailable, "Subtitles are still being extracted")
			return
		}
	}
	vars := map[string]string{"sessionID": started.SessionID}
	target := "/api/video/subtitles/" + started.SessionID + "/" + name
	if want != "js" && want != "srt" && !trickle.started {
		forward(w, r, p, s.deps.Handlers.SubtitleServe, target, vars)
		return
	}
	rec := httptest.NewRecorder()
	forward(rec, r, p, s.deps.Handlers.SubtitleServe, target, vars)
	if rec.Code != http.StatusOK {
		if trickle.started {
			// Too late for a status. Ending the body normally would hand the
			// client a valid, empty subtitle; the connection is cut instead,
			// which it sees as a failed load.
			log.Printf("[jellyfin-bridge] subtitle %s of %s: extraction failed (%d) after the response started; aborting it", pathVar(r, "index"), sess.ItemID, rec.Code)
			panic(http.ErrAbortHandler)
		}
		writeError(w, rec.Code, "Subtitles not available")
		return
	}
	var body []byte
	switch want {
	case "js":
		body = subtitleJSON(rec.Body.String())
	case "srt":
		body = []byte(vttToSRT(rec.Body.String()))
	default:
		body = rec.Body.Bytes()
	}
	trickle.finish(body)
}

// subtitleJSON is a track as jellyfin-web's JSON cues.
func subtitleJSON(vtt string) []byte {
	body, _ := json.Marshal(subtitleTrackInfo{TrackEvents: vttTrackEvents(vtt)})
	return body
}

// subtitleTrickleAfter is how long a subtitle request waits for the
// extraction before its response starts.
var subtitleTrickleAfter = 3 * time.Second

// subtitleTrickle starts a text subtitle response before the extraction is
// done and keeps it alive (see handleSubtitle).
type subtitleTrickle struct {
	w        http.ResponseWriter
	format   string
	begun    time.Time
	last     time.Time
	started  bool
	disabled bool
}

func newSubtitleTrickle(w http.ResponseWriter, format string) *subtitleTrickle {
	now := time.Now()
	return &subtitleTrickle{w: w, format: format, begun: now, last: now, disabled: format != "vtt" && format != "srt" && format != "js"}
}

func (t *subtitleTrickle) contentType() string {
	switch t.format {
	case "js":
		return "application/json; charset=utf-8"
	case "srt":
		return "application/x-subrip; charset=utf-8"
	case "ass", "ssa":
		return "text/x-ssa; charset=utf-8"
	}
	return "text/vtt; charset=utf-8"
}

// keepAlive starts the response once the extraction takes a while, and
// then sends a filler byte every two seconds.
func (t *subtitleTrickle) keepAlive() {
	if t.disabled || time.Since(t.begun) < subtitleTrickleAfter {
		return
	}
	if !t.started {
		t.started = true
		t.w.Header().Set("Content-Type", t.contentType())
		t.w.Header().Set("Cache-Control", "no-cache")
		t.w.WriteHeader(http.StatusOK)
		if t.format == "vtt" {
			_, _ = io.WriteString(t.w, "WEBVTT\n\n")
		}
	} else if time.Since(t.last) < 2*time.Second {
		return
	} else if t.format == "js" {
		_, _ = io.WriteString(t.w, " ")
	} else {
		_, _ = io.WriteString(t.w, "\n")
	}
	t.last = time.Now()
	if f, ok := t.w.(http.Flusher); ok {
		f.Flush()
	}
}

// finish writes the complete subtitle: the whole response, or the rest of
// one already started (a WebVTT file without the header sent first).
func (t *subtitleTrickle) finish(body []byte) {
	if !t.started {
		t.w.Header().Set("Content-Type", t.contentType())
		t.w.WriteHeader(http.StatusOK)
		_, _ = t.w.Write(body)
		return
	}
	if t.format == "vtt" {
		body = []byte(vttBody(string(body)))
	}
	_, _ = t.w.Write(body)
}

// vttBody is a WebVTT file without its header block.
func vttBody(vtt string) string {
	vtt = strings.ReplaceAll(strings.TrimPrefix(vtt, string(rune(0xFEFF))), "\r\n", "\n")
	if !strings.HasPrefix(vtt, "WEBVTT") {
		return vtt
	}
	if i := strings.Index(vtt, "\n\n"); i >= 0 {
		return vtt[i+2:]
	}
	return ""
}

// vttToSRT converts WebVTT cues to SubRip (Stream.srt).
func vttToSRT(vtt string) string {
	var b strings.Builder
	stamp := func(ticks int64) string {
		ms := ticks / 10_000
		return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000)
	}
	for i, ev := range vttTrackEvents(vtt) {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, stamp(ev.StartPositionTicks), stamp(ev.EndPositionTicks), ev.Text)
	}
	return b.String()
}
