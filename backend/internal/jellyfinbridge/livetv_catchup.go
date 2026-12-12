package jellyfinbridge

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// liveCatchup is a channel's provider archive: how many days back it
// replays programmes, and the provider's scheme.
type liveCatchup struct {
	Days int    `json:"days"`
	Mode string `json:"mode"`
}

// catchupChannel is the channel to play for a programme that has ended: a
// copy whose URL replays the programme from the provider's archive. It
// reports false for anything else (a channel, a programme on air or still
// to come, no archive, or one the provider no longer keeps): that tunes the
// channel as before.
//
// jellyfin-web and Android TV do not play past programmes from the guide;
// clients that ask for one get the programme instead of today's channel.
//
// The archive plays as a live stream from the programme's start, as in
// mediastorm's own player: the stream is cut into a rolling window like a
// channel, so it has no length a player could seek in (mediastorm's player
// seeks by asking the archive again from a later point).
func (s *Server) catchupChannel(ctx context.Context, p *principal, ch liveChannel, ref itemRef) (liveChannel, bool) {
	if ref.Kind != refProgram || ch.Catchup == nil || ch.Catchup.Days <= 0 || s.deps.Handlers.LiveCatchup == nil || s.deps.EPG == nil {
		return liveChannel{}, false
	}
	_, startUnix, _ := strings.Cut(ref.Source, "@")
	unix, err := strconv.ParseInt(startUnix, 10, 64)
	if err != nil {
		return liveChannel{}, false
	}
	at := time.Unix(unix, 0) // stored (unshifted) start
	for _, prog := range s.cleanSchedule([]string{ch.TvgID}, at.Add(-time.Second), at.Add(time.Second))[ch.TvgID] {
		if prog.Start.Unix() != unix {
			continue
		}
		// The archive is filed by when programmes really aired: the
		// guide's times with the profile's correction, as mediastorm's own
		// apps ask for it.
		offset := s.epgOffset(p)
		start, stop := prog.Start.Add(offset), prog.Stop.Add(offset)
		if stop.After(time.Now()) {
			return liveChannel{}, false
		}
		q := url.Values{
			"channelId": {ch.ID}, "profileId": {p.Profile.ID},
			"start": {start.UTC().Format(time.RFC3339)}, "stop": {stop.UTC().Format(time.RFC3339)},
		}
		if ch.SourceID != "" {
			q.Set("sourceId", ch.SourceID)
		}
		var resp struct {
			URL string `json:"url"`
		}
		if _, err := callJSON(s.deps.Handlers.LiveCatchup, internalRequest(ctx, p, http.MethodGet, "/api/live/catchup?"+q.Encode(), nil, nil), &resp); err != nil || resp.URL == "" {
			return liveChannel{}, false
		}
		archive := ch
		archive.URL, archive.Name, archive.archive = resp.URL, prog.Title, true
		return archive, true
	}
	return liveChannel{}, false
}
