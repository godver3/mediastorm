package plexbridge

import (
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// The profile's channels as one DVR of the server, and their guide as the
// media provider that belongs to it.

const (
	dvrKey = "1"
	epgID  = "tv.plex.providers.epg.xmltv:" + dvrKey
	lineup = "lineup://tv.plex.providers.epg.xmltv/mediastorm#mediastorm"
)

// hasTV reports whether the profile has live TV.
func (s *Server) hasTV(r *http.Request) bool {
	views, err := s.listOnce(r, "/userviews", nil)
	if err != nil {
		log.Printf("[plex-bridge] libraries: %v", err)
	}
	return slices.ContainsFunc(views, func(v dto.BaseItemDto) bool { return v.CollectionType == dto.CollectionLiveTV })
}

// channelKey is what apps tune by.
func (s *Server) channelKey(ch dto.BaseItemDto) string { return text(s.ids.num(ch.ID)) }

func (s *Server) channels(r *http.Request) ([]dto.BaseItemDto, error) {
	return s.list(r, "/livetv/channels", url.Values{"AddCurrentProgram": {"false"}})
}

func (s *Server) handleDVRs(w http.ResponseWriter, r *http.Request) {
	want := pathVar(r, "dvr")
	if want != "" && want != dvrKey {
		fail(w, http.StatusNotFound)
		return
	}
	c := container()
	if !s.hasTV(r) {
		reply(w, r, c)
		return
	}
	channels, err := s.channels(r)
	if err != nil {
		failWith(w, err)
		return
	}
	reply(w, r, c.add(el("Dvr").set("key", dvrKey).set("uuid", s.machineID+"-dvr").set("language", "").set("lineupTitle", s.name()).
		set("lineup", lineup).set("refreshedAt", s.started.Unix()).set("epgIdentifier", epgID).
		add(s.tunerNode(channels), el("Lineup").set("id", lineup).set("title", s.name()))))
}

// tunerNode is the one device of the DVR: it stands for every live source.
func (s *Server) tunerNode(channels []dto.BaseItemDto) *node {
	d := el("Device").set("parentID", dvrKey).set("key", dvrKey).set("uuid", "device://tv.plex.grabbers.hdhomerun/mediastorm").set("uri", "").
		set("protocol", "livetv").set("status", "alive").set("state", "enabled").set("lastSeenAt", time.Now().Unix()).set("canTranscode", false).
		set("deviceId", "mediastorm").set("make", "mediastorm").set("model", "mediastorm").set("thumb", "/:/resources/dvr-device.png").set("tuners", 4)
	for _, ch := range channels {
		key := s.channelKey(ch)
		d.add(el("ChannelMapping").set("channelKey", key).set("deviceIdentifier", ch.ChannelNumber).set("enabled", true).set("lineupIdentifier", key))
	}
	return d
}

func (s *Server) handleTuners(w http.ResponseWriter, r *http.Request) {
	c := container()
	if s.hasTV(r) {
		channels, err := s.channels(r)
		if err != nil {
			failWith(w, err)
			return
		}
		c.add(s.tunerNode(channels))
	}
	reply(w, r, c)
}

// liveProvider is the guide among /media/providers. It lists only what the
// bridge answers.
func (s *Server) liveProvider() *node {
	const base = "/" + epgID
	feature := func(kind, key string) *node { return el("Feature").set("key", base+key).set("type", kind) }
	pivot := func(id, key, kind, title, context, symbol string) *node {
		return el("Pivot").set("id", id).set("key", key).set("type", kind).set("title", title).set("context", context).set("symbol", symbol)
	}
	content := feature("content", "/sections").add(el("Directory").set("id", epgID).set("hubKey", base+"/hubs/discover").set("title", "Live TV & DVR").add(
		pivot("dvr.whatson", base+"/hubs/discover", "hub", "What's On", "content.dvr.discover", "star"),
		pivot("dvr.guide", "view://dvr/guide", "view", "Guide", "content.dvr.guide", "guide")))
	// The official apps offer to record where this feature is. A real server
	// records for owners with a Plex Pass only, so without one it is not named;
	// apps that just ask are served all the same.
	var record *node
	if s.hasPass() {
		record = el("Feature").set("key", "/media/subscriptions").set("type", "subscribe").set("flavor", "record")
	}
	return el("MediaProvider").set("id", 2).set("parentID", 1).set("identifier", epgID).set("providerIdentifier", "tv.plex.providers.epg.xmltv").
		set("title", "Live TV & DVR").set("types", "video").set("protocols", "livetv").set("epgSource", "XMLTV").set("friendlyName", s.name()).add(
		content, feature("metadata", "/metadata"), el("Feature").set("key", "/photo/:/transcode").set("type", "imagetranscoder"),
		feature("promoted", "/hubs/discover?promoted=1&includeTypeFirst=1"), feature("grid", "/grid"),
		el("Feature").set("scrobbleKey", "/:/scrobble").set("unscrobbleKey", "/:/unscrobble").set("key", "/:/timeline").set("type", "timeline"), record)
}

func (s *Server) handleLineup(w http.ResponseWriter, r *http.Request) {
	channels, err := s.channels(r)
	if err != nil {
		failWith(w, err)
		return
	}
	c := container()
	for _, ch := range channels {
		key := s.channelKey(ch)
		c.add(el("Channel").set("id", key).set("key", key).set("identifier", key).set("gridKey", key).set("title", ch.Name).set("callSign", ch.Name).
			opt("vcn", ch.ChannelNumber).opt("number", ch.ChannelNumber).opt("thumb", s.channelThumb(r, ch.ID, ch.ImageTags[dto.ImagePrimary])))
	}
	reply(w, r, c)
}

func (s *Server) programmes(r *http.Request, q url.Values) ([]dto.BaseItemDto, error) {
	return s.list(r, "/livetv/programs", q)
}

// airingNow returns the programme a channel shows at now, if the guide knows it.
func (s *Server) airingNow(r *http.Request, channel string, now time.Time) *dto.BaseItemDto {
	date := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	items, err := s.programmes(r, url.Values{"ChannelIds": {channel}, "MinEndDate": {date(now.Add(time.Second))}, "MaxStartDate": {date(now.Add(time.Second))}, "SortBy": {"StartDate"}})
	if err != nil {
		return nil
	}
	for _, it := range items {
		if it.StartDate != nil && it.EndDate != nil && !it.StartDate.After(now) && it.EndDate.After(now) {
			return &it
		}
	}
	return nil
}

// guideSpan is how much of the guide a request without an end gets.
const guideSpan = 12 * time.Hour

// handleGrid lists programmes by time, channel and kind.
func (s *Server) handleGrid(w http.ResponseWriter, r *http.Request) {
	q, ok := s.gridQuery(r, time.Now())
	c := container()
	if ok {
		items, err := s.programmes(r, q)
		if err != nil {
			failWith(w, err)
			return
		}
		for _, it := range items {
			c.add(s.programmeNode(r, it))
		}
	}
	reply(w, r, c)
}

// gridQuery translates the filters of a guide request; false: nothing can
// match.
func (s *Server) gridQuery(r *http.Request, now time.Time) (url.Values, bool) {
	q := url.Values{"SortBy": {"StartDate"}}
	from, to := now, time.Time{}
	if day, err := time.ParseInLocation("2006-01-02", param(r, "date"), time.Local); err == nil {
		from, to = day, day.AddDate(0, 0, 1)
	}
	// A filter is written endsAt>=1797530400, which is the parameter "endsAt>".
	bound := func(name string) time.Time {
		v := param(r, name)
		if v == "now" {
			return now
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return time.Unix(n, 0)
		}
		return time.Time{}
	}
	if t := bound("endsAt>"); !t.IsZero() {
		from = t
	}
	if t := bound("beginsAt<"); !t.IsZero() {
		to = t
	}
	if to.IsZero() {
		to = from.Add(guideSpan)
	}
	if !to.After(from) { // one moment, what is on then: the core reads a second of the guide
		to = from.Add(time.Second)
	}
	date := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	q.Set("MinEndDate", date(from.Add(time.Second))) // what ends as the window begins is not in it
	q.Set("MaxStartDate", date(to))
	if t := bound("beginsAt>"); !t.IsZero() {
		q.Set("MinStartDate", date(t))
	}
	if t := bound("endsAt<"); !t.IsZero() {
		q.Set("MaxEndDate", date(t))
	}
	for _, name := range []string{"channelGridKey", "channelIdentifier"} {
		if param(r, name) == "" {
			continue
		}
		var ids []string
		for _, key := range strings.Split(param(r, name), ",") {
			if guid, ok := s.guid(key); ok {
				ids = append(ids, guid)
			}
		}
		if len(ids) == 0 {
			return nil, false
		}
		q.Set("ChannelIds", strings.Join(ids, ","))
	}
	films, shows := false, false
	for _, kind := range strings.Split(param(r, "type"), ",") {
		films, shows = films || kind == "1", shows || kind == "2" || kind == "4"
	}
	if films != shows {
		q.Set("IsMovie", strconv.FormatBool(films))
	}
	return q, true
}

// programmeNode describes a programme and, in its Media, when and where it is
// on. Programmes are many and soon over, so their numbers are not stored.
func (s *Server) programmeNode(r *http.Request, it dto.BaseItemDto) *node {
	num := text(s.ids.brief(it.ID))
	n := (&node{xml: "Video", json: "Metadata"}).set("ratingKey", num).set("key", "/"+epgID+"/metadata/"+num).set("guid", "local://"+num)
	thumb := ""
	switch tag := it.ImageTags[dto.ImagePrimary]; {
	case tag != "" && tag == it.ChannelPrimaryImageTag: // no picture of its own: the core gives the channel's logo
		thumb = s.channelThumb(nil, it.ChannelID, tag) // apps load it through the photo transcoder
	case tag != "":
		thumb = "/library/metadata/" + num + "/thumb/" + version(tag)
	}
	if it.IsMovie != nil && *it.IsMovie {
		n.set("type", "movie").set("title", it.Name)
	} else {
		title := it.EpisodeTitle
		if title == "" {
			title = it.Name
		}
		n.set("type", "episode").set("title", title).set("grandparentTitle", it.Name).opt("grandparentThumb", thumb)
		if it.IndexNumber != nil {
			n.set("index", *it.IndexNumber).set("parentIndex", deref(it.ParentIndexNumber)).opt("parentTitle", seasonTitle(it))
		}
	}
	n.set("summary", it.Overview).opt("year", deref(it.ProductionYear)).opt("contentRating", it.OfficialRating).opt("thumb", thumb).set("duration", millis(it.RunTimeTicks))
	if it.StartDate != nil && it.EndDate != nil {
		now := time.Now()
		airing := !it.StartDate.After(now) && it.EndDate.After(now)
		channel := text(s.ids.num(it.ChannelID))
		n.set("addedAt", it.StartDate.Unix()).set("onAir", airing)
		n.add(el("Media").set("id", num).set("beginsAt", it.StartDate.Unix()).set("endsAt", it.EndDate.Unix()).set("duration", millis(it.RunTimeTicks)).
			set("channelID", channel).set("channelIdentifier", channel).set("channelCallSign", it.ChannelName).set("channelTitle", it.ChannelName).
			opt("channelVcn", it.ChannelNumber).opt("channelThumb", s.channelThumb(r, it.ChannelID, it.ChannelPrimaryImageTag)).
			set("onAir", airing).set("origin", "livetv").set("protocol", "livetv"))
	}
	s.tags(n, dto.BaseItemDto{Genres: it.Genres}, false)
	s.marks(n, it)
	return n
}

func (s *Server) handleProgramme(w http.ResponseWriter, r *http.Request) {
	if guid, ok := s.guid(pathVar(r, "id")); ok {
		if it, err := s.item(r, guid); err == nil && it.Type == dto.KindProgram {
			reply(w, r, container().set("identifier", epgID).add(s.programmeNode(r, it)))
			return
		}
	}
	fail(w, http.StatusNotFound)
}

// handleDiscover is the start page of live TV.
func (s *Server) handleDiscover(w http.ResponseWriter, r *http.Request) {
	count := intParam(r, "count", 12)
	if count <= 0 {
		count = 12
	}
	c := container().set("identifier", "tv.plex.providers.epg.xmltv")
	for _, h := range []struct{ id, title, kind, filter string }{
		{"today.onrightnow", "On Now", "mixed", "IsAiring"},
		{"today.upcomingmovies", "Movies On Later", "movie", "IsMovie"},
		{"today.upcomingsports", "Sports On Later", "episode", "IsSports"},
		{"today.upcomingnews", "News On Later", "episode", "IsNews"},
	} {
		q := url.Values{"SortBy": {"StartDate"}, "Limit": {strconv.Itoa(count)}, h.filter: {"true"}}
		grid := "?type=1,4&beginsAt%3C=now&endsAt%3E=now"
		if h.filter != "IsAiring" {
			q.Set("MinStartDate", time.Now().UTC().Format(time.RFC3339))
			grid = "?type=4&beginsAt%3E=now"
			if h.kind == "movie" {
				grid = "?type=1&beginsAt%3E=now"
			}
		}
		items, err := s.programmes(r, q)
		if err != nil {
			failWith(w, err)
			return
		}
		hub := el("Hub").set("key", "/"+epgID+"/grid"+grid).set("title", h.title).set("type", h.kind).set("hubIdentifier", h.id).
			set("context", "hub."+h.id).set("size", len(items)).set("more", false).set("style", "shelf")
		if h.filter == "IsAiring" {
			hub.set("promoted", true)
		}
		for _, it := range items {
			hub.add(s.programmeNode(r, it))
		}
		c.add(hub)
	}
	reply(w, r, c)
}
