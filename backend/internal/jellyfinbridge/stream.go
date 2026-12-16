package jellyfinbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/services/playback"
)

// lazyResolveWait bounds how long the HLS endpoint waits for a stream that
// PlaybackInfo returned before resolution finished.
const lazyResolveWait = 45 * time.Second

type hlsStartResponse struct {
	SessionID   string  `json:"sessionId"`
	PlaylistURL string  `json:"playlistUrl"`
	Duration    float64 `json:"duration"`
}

// handleMasterPlaylist is the TranscodingUrl target. It creates (or reuses) a
// mediastorm HLS session for the play session and redirects to its playlist,
// served through the bridge's /hls/ passthrough so relative segment URIs work.
func (s *Server) handleMasterPlaylist(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	itemID := normalizeID(pathVar(r, "id"))
	sess, ok := s.plays.get(queryValue(r, "PlaySessionId"))
	if !ok {
		// The play session ended (a stop report, a track change) while the
		// player still holds its URL: open a new one for the same source, as
		// Jellyfin starts a new transcode for a stale PlaySessionId.
		log.Printf("[jellyfin-bridge] master playlist for %s: play session %s unknown, opening a new one", itemID, queryValue(r, "PlaySessionId"))
		sess, ok = s.openStreamSession(r, p, itemID, queryValue(r, "MediaSourceId"))
	}
	if !ok || sess.ProfileID != p.Profile.ID || sess.ItemID != itemID {
		log.Printf("[jellyfin-bridge] master playlist for %s: no play session (found=%v)", itemID, ok)
		writeError(w, http.StatusNotFound, "Unknown play session")
		return
	}
	audio := parseIntDefault(queryValue(r, "AudioStreamIndex"), -1)
	opts := hlsOptionsFrom(r)
	sess.mu.Lock()
	if sess.swaps > 0 && sess.status != nil && sess.status.Status == playback.PrequeueStatusReady {
		// The client's track indexes describe the release it was handed;
		// another release plays with its own default pick, and without a
		// subtitle drawn into it. (Cues are asked for with an index from a
		// PlaybackInfo right before, so it is the current release's.)
		audio = sess.status.SelectedAudioTrack
		opts.burn = 0
	}
	sess.mu.Unlock()

	var hlsID, playlist string
	var err error
	if sess.Live && opts.burn > 0 {
		log.Printf("[jellyfin-bridge] %s: subtitle %d is not drawn into a live channel", sess.ItemID, opts.burn)
	}
	if sess.Live {
		hlsID, playlist, err = s.ensureLiveHLS(r.Context(), p, sess)
	} else {
		hlsID, playlist, err = s.ensureVODHLS(r.Context(), p, sess, audio, opts)
	}
	if err != nil {
		log.Printf("[jellyfin-bridge] HLS for %s: %v", sess.ItemID, err)
		// Video transcoding is disabled and this release cannot be copied:
		// the session moves on to the next release, the client retries.
		if errors.Is(err, errUncopyable) && r.Context().Err() == nil && s.swapUncopyableRelease(p, sess) {
			writeError(w, http.StatusServiceUnavailable, "Stream not resolved yet")
			return
		}
		// A definitively dead stream is forgotten so the next PlaybackInfo
		// resolves a fresh one. Aborted requests (hls.js gives up after 20s
		// and retries) and still-resolving streams keep their session.
		if errors.Is(err, errStreamFailed) && r.Context().Err() == nil {
			s.stopHLS(context.Background(), p, sess)
			s.plays.remove(sess.ID)
		}
		writeError(w, http.StatusServiceUnavailable, "Stream not available")
		return
	}
	sess.mu.Lock()
	sess.currentHLS = hlsID
	sess.mu.Unlock()
	file := playlistFile(playlist)
	q := url.Values{"ApiKey": {p.Session.Token}, "token": {p.Session.Token}}
	http.Redirect(w, r, fmt.Sprintf("/videos/%s/hls/%s/%s?%s", sess.ItemID, hlsID, file, q.Encode()), http.StatusFound)
}

// ensureVODHLS starts (or reuses) the HLS session for a play session. The
// playlist always covers the whole title from 0: Jellyfin clients resume by
// seeking inside it (StartTimeTicks only positions the player), so the
// session must not be offset to the resume point.
func (s *Server) ensureVODHLS(ctx context.Context, p *principal, sess *playSession, audio int, opts hlsOptions) (string, string, error) {
	sess.mu.Lock()
	owner := sess.owner
	sess.mu.Unlock()
	status := s.awaitPrequeue(ctx, p, sess, resolveWaitFor(owner, lazyResolveWait))
	if status != nil && status.Status == playback.PrequeueStatusFailed {
		return "", "", fmt.Errorf("%w: %s", errStreamFailed, firstNonEmpty(status.Error, "no playable release"))
	}
	if status == nil || status.Status != playback.PrequeueStatusReady || status.StreamPath == "" {
		return "", "", fmt.Errorf("stream still resolving")
	}
	s.startThumbnails(p, sess, status)
	opts = s.copyLimits(ctx, p, sess, status, audio, opts)
	key := opts.key(audio)
	// One creation at a time per play session: clients fire duplicate
	// playlist requests, and each would otherwise start its own FFmpeg.
	sess.createMu.Lock()
	defer sess.createMu.Unlock()
	if id, file, ok := s.liveHLSSession(ctx, p, sess, key); ok {
		return id, file, nil
	}

	q := url.Values{}
	q.Set("path", status.StreamPath)
	if status.HasDolbyVision {
		q.Set("dv", "true")
		if status.DolbyVisionProfile != "" {
			q.Set("dvProfile", status.DolbyVisionProfile)
		}
	}
	if status.HasHDR10 {
		q.Set("hdr", "true")
	}
	if audio >= 0 {
		q.Set("audioTrack", strconv.Itoa(audio))
	}
	if status.Duration > 0 {
		q.Set("durationHint", strconv.FormatFloat(status.Duration, 'f', 3, 64))
	}
	// web-stable asks for a full-length, seekable timeline: Jellyfin clients
	// seek inside the playlist instead of re-requesting the stream. mediastorm
	// copies browser-compatible H.264 (cutting at the source keyframes) and
	// only re-encodes what a browser cannot play (HEVC, AV1, 10-bit, HDR/DV).
	q.Set("target", "web-stable")
	if caps := s.clientCapsFor(sess, status, audio, opts); caps != "" {
		q.Set("clientCaps", caps)
	}
	q.Set("profileId", p.Profile.ID)
	q.Set("profileName", p.Profile.Name)
	if p.Client.DeviceID != "" {
		q.Set("clientId", "jellyfin-"+p.Client.DeviceID)
	}
	s.addMediaMetadata(q, sess)

	var resp hlsStartResponse
	if code, err := callJSON(s.deps.Handlers.HLSStart, internalRequest(s.transcodeAllow(ctx), p, http.MethodGet, "/api/video/hls/start?"+q.Encode(), nil, nil), &resp); err != nil {
		return "", "", classifyStartError(code, err)
	}
	if resp.SessionID == "" {
		return "", "", fmt.Errorf("no HLS session returned")
	}
	sess.mu.Lock()
	sess.hls[key] = resp.SessionID
	sess.hlsFiles[resp.SessionID] = playlistFile(resp.PlaylistURL)
	sess.hlsOwners[resp.SessionID] = true
	if sess.hlsCreated == nil {
		sess.hlsCreated = map[string]time.Time{}
	}
	created := time.Now()
	sess.hlsCreated[resp.SessionID] = created
	if resp.Duration > 0 {
		sess.duration = resp.Duration
	}
	sess.mu.Unlock()
	// One stream per play session, as on Jellyfin: the new one (another
	// audio track, the copy fallback, another bitrate) replaces the
	// earlier ones, which would otherwise encode on until they idle out.
	s.stopHLSCreatedBefore(context.WithoutCancel(ctx), p, sess, created)
	return resp.SessionID, resp.PlaylistURL, nil
}

// addMediaMetadata passes title info so mediastorm's Active Streams dashboard
// and notifications show what is playing.
func (s *Server) addMediaMetadata(q url.Values, sess *playSession) {
	ref := sess.Ref
	switch ref.Kind {
	case refMovie:
		t := titleFromRef(ref)
		q.Set("mediaType", "movie")
		q.Set("title", t.Name)
		q.Set("movieName", t.Name)
		q.Set("itemId", t.source()) // as in progress reports: Active Streams stops by it
		if t.Year > 0 {
			q.Set("year", strconv.Itoa(t.Year))
		}
		setExternalIDs(q, sourceExternalIDs(t))
		if t.Poster != "" {
			q.Set("posterUrl", t.Poster)
		}
	case refEpisode:
		series := s.seriesWithArtwork(seriesInfoFromSeasonRef(ref))
		q.Set("mediaType", "episode")
		q.Set("itemId", ref.Source)
		q.Set("title", series.Name)
		q.Set("seriesName", series.Name)
		q.Set("seriesId", series.source())
		series.ExternalIDs = sourceExternalIDs(series)
		q.Set("seasonNumber", strconv.Itoa(ref.Ctx.Season))
		q.Set("episodeNumber", strconv.Itoa(ref.Ctx.Episode))
		if ref.Ctx.Name != "" {
			q.Set("episodeName", ref.Ctx.Name)
		}
		setExternalIDs(q, series.ExternalIDs)
		if series.Poster != "" {
			q.Set("posterUrl", series.Poster)
		}
	}
}

func setExternalIDs(q url.Values, ext map[string]string) {
	for _, key := range []string{"imdb", "tmdb", "tvdb"} {
		if v := ext[key]; v != "" {
			q.Set(key, v)
		}
	}
}

// handleHLSFile passes HLS playlists, segments and subtitle renditions through
// to mediastorm's HLS manager, after checking the session belongs to the caller.
func (s *Server) handleHLSFile(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	hlsID := pathVar(r, "sid")
	sess, ok := s.plays.byHLS(hlsID)
	if !ok || sess.ProfileID != p.Profile.ID {
		writeError(w, http.StatusNotFound, "Unknown stream")
		return
	}
	file := pathVar(r, "file")
	token := p.Session.Token
	target := func(name string) string {
		return "/api/video/hls/" + hlsID + "/" + name + "?token=" + url.QueryEscape(token)
	}
	vars := map[string]string{"sessionID": hlsID}
	switch {
	case file == "master.m3u8":
		forward(w, r, p, s.deps.Handlers.HLSMaster, target(file), vars)
	case file == "stream.m3u8":
		forward(w, r, p, s.deps.Handlers.HLSPlaylist, target(file), vars)
	case file == "cues": // of the subtitle the stream was asked for with (TextSubtitle)
		vars["segment"] = file
		forward(w, r, p, s.deps.Handlers.HLSSegment, target(file), vars)
	case strings.HasPrefix(file, "subtitle-") && strings.HasSuffix(file, ".m3u8"):
		vars["track"] = strings.TrimSuffix(strings.TrimPrefix(file, "subtitle-"), ".m3u8")
		forward(w, r, p, s.deps.Handlers.HLSSubPlaylist, target(file), vars)
	case strings.HasPrefix(file, "subtitles-") && strings.HasSuffix(file, ".vtt"):
		vars["track"] = strings.TrimSuffix(strings.TrimPrefix(file, "subtitles-"), ".vtt")
		forward(w, r, p, s.deps.Handlers.HLSSubTrack, target(file), vars)
	default:
		vars["segment"] = file
		if sess.Live {
			forward(w, r, p, s.deps.Handlers.HLSSegment, target(file), vars)
			return
		}
		// A replacement for a failing release is ready: the segment fails
		// and the client asks PlaybackInfo again (migrate.go).
		s.segmentRequested(sess, file)
		s.checkSourceTrouble(sess, hlsID)
		if s.cutoverReady(sess) {
			writeError(w, http.StatusServiceUnavailable, "Switching to another release")
			return
		}
		start := time.Now()
		tw := &timingWriter{ResponseWriter: w}
		forward(tw, r, p, s.deps.Handlers.HLSSegment, target(file), vars)
		wait := time.Since(start)
		if tw.status != 0 {
			wait = tw.firstByte.Sub(start)
		}
		s.noteSegmentResult(sess, hlsID, file, tw.status, wait, r.Context().Err() != nil)
	}
}

func (s *Server) keepAliveHLS(ctx context.Context, p *principal, sess *playSession) {
	if s.deps.Handlers.HLSKeepAlive == nil {
		return
	}
	sess.mu.Lock()
	ids := make([]string, 0, len(sess.hlsOwners))
	for id := range sess.hlsOwners {
		ids = append(ids, id)
	}
	sess.mu.Unlock()
	for _, id := range ids {
		_, _ = callJSON(s.deps.Handlers.HLSKeepAlive, internalRequest(ctx, p, http.MethodPost, "/api/video/hls/"+id+"/keepalive", nil, map[string]string{"sessionID": id}), nil)
	}
}

func (s *Server) stopHLS(ctx context.Context, p *principal, sess *playSession) {
	sess.mu.Lock()
	ids := make([]string, 0, len(sess.hlsOwners))
	for id := range sess.hlsOwners {
		ids = append(ids, id)
	}
	sess.hls = map[string]string{}
	sess.hlsOwners = map[string]bool{}
	sess.mu.Unlock()
	if s.deps.Handlers.HLSStop == nil {
		return
	}
	for _, id := range ids {
		_, _ = callJSON(s.deps.Handlers.HLSStop, internalRequest(ctx, p, http.MethodPost, "/api/video/hls/"+id+"/stop", nil, map[string]string{"sessionID": id}), nil)
	}
}

// stopHLSCreatedBefore stops the session's HLS sessions created before t
// and returns how many it spared.
func (s *Server) stopHLSCreatedBefore(ctx context.Context, p *principal, sess *playSession, t time.Time) int {
	sess.mu.Lock()
	var ids []string
	spared := 0
	for id := range sess.hlsOwners {
		if created, ok := sess.hlsCreated[id]; !ok || created.Before(t) {
			ids = append(ids, id)
		} else {
			spared++
		}
	}
	for _, id := range ids {
		delete(sess.hlsOwners, id)
		delete(sess.hlsFiles, id)
		delete(sess.hlsCreated, id)
		for key, v := range sess.hls {
			if v == id {
				delete(sess.hls, key)
			}
		}
	}
	sess.mu.Unlock()
	if s.deps.Handlers.HLSStop == nil {
		return spared
	}
	for _, id := range ids {
		_, _ = callJSON(s.deps.Handlers.HLSStop, internalRequest(ctx, p, http.MethodPost, "/api/video/hls/"+id+"/stop", nil, map[string]string{"sessionID": id}), nil)
	}
	return spared
}

// --- direct play -----------------------------------------------------------

// directPlayAllowed decides whether to offer the raw file. Browsers cannot
// play most release containers/codecs, so only native clients (Android TV,
// Swiftfin, Findroid, ...) get direct play; they also fall back to the HLS
// TranscodingUrl on failure. audio is the audio track playback starts with.
func (s *Server) directPlayAllowed(r *http.Request, status *playback.PrequeueStatusResponse, req playbackInfoRequest, videoCodec string, audio int) bool {
	if status == nil || status.Status != playback.PrequeueStatusReady || status.StreamPath == "" {
		return false
	}
	// Clients retry with EnableDirectPlay=false after a failed attempt;
	// offering it again would loop forever.
	if req.EnableDirectPlay != nil && !*req.EnableDirectPlay {
		return false
	}
	client := strings.ToLower(requestClientInfo(r).Client)
	if client == "" || strings.Contains(client, "web") {
		return false
	}
	if strings.Contains(client, "android tv") {
		// Jellyfin's Android TV app declares FLAC, but on Fire TV its audio
		// output rejects decoded FLAC (IllegalArgumentException in
		// DefaultAudioSink) and the app's retry then crashes. It switches
		// audio tracks inside the direct played file too, so any FLAC track
		// rules direct play out; HLS copies the video and converts the audio.
		for _, track := range status.AudioTracks {
			if strings.EqualFold(track.Codec, "flac") {
				return false
			}
		}
	}
	return deviceProfileAccepts(req.DeviceProfile, containerFromPath(status), videoCodec, audioCodecOf(status, audio))
}

type deviceProfile struct {
	DirectPlayProfiles []struct {
		Container  string `json:"Container"`
		VideoCodec string `json:"VideoCodec"`
		AudioCodec string `json:"AudioCodec"`
		Type       string `json:"Type"`
	} `json:"DirectPlayProfiles"`
}

// deviceProfileAccepts checks the container and codecs against the client's
// DirectPlayProfiles. An unknown video codec (stream not probed) is not held
// against the profile; clients fall back to the HLS TranscodingUrl if
// decoding fails. No profile means the client did not restrict direct play.
func deviceProfileAccepts(raw json.RawMessage, container, videoCodec, audioCodec string) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return true
	}
	var profile deviceProfile
	if err := json.Unmarshal(raw, &profile); err != nil || profile.DirectPlayProfiles == nil {
		return true
	}
	listed := func(list, v string) bool {
		if strings.TrimSpace(list) == "" || v == "" {
			return true
		}
		for _, item := range strings.Split(list, ",") {
			if strings.EqualFold(strings.TrimSpace(item), v) {
				return true
			}
		}
		return false
	}
	for _, dp := range profile.DirectPlayProfiles {
		if dp.Type != "" && !strings.EqualFold(dp.Type, "Video") {
			continue
		}
		if listed(dp.Container, container) && listed(dp.VideoCodec, videoCodec) && listed(dp.AudioCodec, audioCodec) {
			return true
		}
	}
	return false
}

// audioCodecOf returns the codec of audio track index (the first track when
// there is no such track).
func audioCodecOf(status *playback.PrequeueStatusResponse, index int) string {
	if status == nil || len(status.AudioTracks) == 0 {
		return ""
	}
	for _, track := range status.AudioTracks {
		if track.Index == index {
			return track.Codec
		}
	}
	return status.AudioTracks[0].Codec
}

// errStreamFailed marks a stream that cannot be played as resolved
// (no release found, expired debrid link, unplayable file).
var errStreamFailed = errors.New("stream failed")
