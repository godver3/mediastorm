package jellyfinbridge

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
)

// --- live playback ----------------------------------------------------------

// livePlaybackInfo returns an HLS source for a channel (or the channel behind
// a currently airing programme). RequiresOpening=false avoids the
// /LiveStreams/Open round trip.
func (s *Server) livePlaybackInfo(w http.ResponseWriter, r *http.Request, p *principal, itemID string, ref itemRef) {
	channelSourceID := ref.Source
	if ref.Kind == refProgram {
		channelSourceID, _, _ = strings.Cut(ref.Source, "@")
	}
	ch, _, ok := s.findChannel(r.Context(), p, channelSourceID)
	if !ok {
		writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{}, ErrorCode: "NoCompatibleStream"})
		return
	}
	s.noteChannelPlayed(p, ch.ID) // the guide's "recently played" order
	channelRef, _ := s.ids.get(s.channelGUID(ch))
	// A programme that has ended plays from the provider's archive, when it
	// keeps one; anything else tunes the channel.
	archive, archived := s.catchupChannel(r.Context(), p, ch, ref)
	if archived {
		ch = archive
	}
	sess := &playSession{
		ID:            randomHex(16),
		MediaSourceID: randomHex(16),
		ItemID:        itemID,
		ProfileID:     p.Profile.ID,
		DeviceID:      p.Client.DeviceID,
		Ref:           channelRef,
		Live:          true,
		liveURL:       ch.URL,
		live:          &ch,
		owner:         p,
		hls:           map[string]string{},
		hlsFiles:      map[string]string{},
		hlsOwners:     map[string]bool{},
	}
	s.plays.add(sess)

	q := url.Values{"PlaySessionId": {sess.ID}, "MediaSourceId": {sess.MediaSourceID}, "ApiKey": {p.Session.Token}}
	source := dto.MediaSourceInfo{
		Protocol:                "File",
		ID:                      sess.MediaSourceID,
		Type:                    "Default",
		Container:               "ts",
		Name:                    ch.Name,
		IsRemote:                false,
		IsInfiniteStream:        true,
		SupportsTranscoding:     true,
		SupportsDirectStream:    false,
		SupportsDirectPlay:      false,
		MediaStreams:            []dto.MediaStream{{Type: "Video", Index: 0, Codec: "h264", IsDefault: true}, {Type: "Audio", Index: 1, Codec: "aac", IsDefault: true}},
		MediaAttachments:        []any{},
		Formats:                 []string{},
		RequiredHTTPHeaders:     map[string]string{},
		TranscodingURL:          fmt.Sprintf("/videos/%s/master.m3u8?%s", itemID, q.Encode()),
		TranscodingSubProtocol:  "hls",
		TranscodingContainer:    "ts",
		DefaultAudioStreamIndex: intPtr(1),
	}
	// Live channels are never offered for direct play: only native clients
	// could use the raw MPEG-TS, and they also play the HLS URL.
	writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{source}, PlaySessionID: sess.ID})
}

func (s *Server) ensureLiveHLS(ctx context.Context, p *principal, sess *playSession) (string, string, error) {
	sess.createMu.Lock()
	defer sess.createMu.Unlock()
	if id, file, ok := s.liveHLSSession(ctx, p, sess, "live"); ok {
		return id, file, nil
	}
	sess.mu.Lock()
	ch := sess.live
	sess.mu.Unlock()
	if ch == nil {
		return "", "", fmt.Errorf("unknown channel")
	}
	q := url.Values{
		"url":         {ch.URL},
		"profileId":   {p.Profile.ID},
		"profileName": {p.Profile.Name},
		"target":      {s.liveTarget()},
		"title":       {ch.Name},
		"mediaType":   {"live"},
	}
	if ch.SourceID != "" {
		q.Set("sourceId", ch.SourceID)
	}
	if ch.PlaybackID != "" {
		q.Set("channelId", ch.PlaybackID)
	}
	if s.liveTimeshift() && !ch.archive { // an archive plays from the programme's start
		q.Set("timeshift", "1")
		// Without the backlog of the source's own DVR window: jellyfin-web places its live seek
		// bar by wall-clock time, counting media time from the moment playback started, so a
		// playlist reaching back before the tune-in would put every position off by its length
		// and make the time before the tune-in unreachable. Plex apps rewind in the recording
		// their session reports, which may begin before the tune-in (Caller.LiveBacklog).
		if !p.liveBacklog {
			q.Set("timeshiftBacklog", "0")
		}
	}
	var resp hlsStartResponse
	if code, err := callJSON(s.deps.Handlers.LiveHLSStart, internalRequest(s.transcodeAllow(ctx), p, http.MethodGet, "/api/live/hls/start?"+q.Encode(), nil, nil), &resp); err != nil {
		return "", "", classifyStartError(code, err)
	}
	if resp.SessionID == "" {
		return "", "", fmt.Errorf("no live HLS session returned")
	}
	sess.mu.Lock()
	sess.hls["live"] = resp.SessionID
	sess.hlsFiles[resp.SessionID] = playlistFile(resp.PlaylistURL)
	sess.hlsOwners[resp.SessionID] = true
	sess.mu.Unlock()
	return resp.SessionID, resp.PlaylistURL, nil
}

// forwardLiveStream serves a channel as a continuous MPEG-TS for direct play.
func (s *Server) forwardLiveStream(w http.ResponseWriter, r *http.Request, p *principal, sess *playSession) {
	sess.mu.Lock()
	ch := sess.live
	sess.mu.Unlock()
	if ch == nil || s.deps.Handlers.LiveStream == nil {
		writeError(w, http.StatusNotFound, "Channel not available")
		return
	}
	q := url.Values{"url": {ch.URL}, "profileId": {p.Profile.ID}}
	if ch.SourceID != "" {
		q.Set("liveSourceId", ch.SourceID)
	}
	// The bridge's own switches may allow an audio encode the server-wide setting refuses.
	forward(w, r.WithContext(s.transcodeAllow(r.Context())), p, s.deps.Handlers.LiveStream, "/api/live/stream?"+q.Encode(), nil)
}
