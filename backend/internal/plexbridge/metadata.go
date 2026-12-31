package plexbridge

import (
	"context"
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
)

// Translation of the core's items into Plex metadata.

const libraryID = "com.plexapp.plugins.library"

// view is what a conversion needs to know besides the item.
type view struct {
	section section
	// rich adds what only detail pages carry.
	rich bool
	// sources are the item's playable versions, when known with their streams.
	sources []dto.MediaSourceInfo
	// req lets a show ask the core for what its item does not tell.
	req *http.Request
}

func (s *Server) itemKey(guid string) string {
	return "/library/metadata/" + strconv.FormatInt(s.ids.num(guid), 10)
}

func text(n int64) string { return strconv.FormatInt(n, 10) }

// version turns an image tag into the number at the end of a picture path.
func version(tag string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(tag))
	return strconv.FormatUint(uint64(h.Sum32()), 10)
}

func millis(ticks *int64) int64 {
	if ticks == nil {
		return 0
	}
	return *ticks / 10000
}

func deref(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

func unix(t *time.Time) int64 {
	if t == nil || t.Year() < 1971 {
		return 0
	}
	return t.Unix()
}

// metadata converts a movie, show, season, episode or recording.
func (s *Server) metadata(it dto.BaseItemDto, v view) *node {
	key := s.itemKey(it.ID)
	n := &node{xml: "Video", json: "Metadata"}
	kind := "movie"
	switch it.Type {
	case dto.KindSeries:
		n.xml, kind = "Directory", "show"
	case dto.KindSeason:
		n.xml, kind = "Directory", "season"
	case dto.KindEpisode:
		kind = "episode"
	}
	own := key
	if n.xml == "Directory" {
		own += "/children"
	}
	num := text(s.ids.num(it.ID))
	n.set("ratingKey", num).set("key", own)
	seriesKey, seasonKey := "", ""
	if it.SeriesID != "" {
		seriesKey = s.itemKey(it.SeriesID)
	}
	if it.SeasonID != "" {
		seasonKey = s.itemKey(it.SeasonID)
	}
	switch kind {
	case "season":
		if it.SeriesID != "" {
			n.set("parentRatingKey", text(s.ids.num(it.SeriesID)))
			n.set("parentGuid", "local://"+text(s.ids.num(it.SeriesID)))
		}
	case "episode":
		if it.SeasonID != "" {
			n.set("parentRatingKey", text(s.ids.num(it.SeasonID)))
			n.set("parentGuid", "local://"+text(s.ids.num(it.SeasonID)))
		}
		if it.SeriesID != "" {
			n.set("grandparentRatingKey", text(s.ids.num(it.SeriesID)))
			n.set("grandparentGuid", "local://"+text(s.ids.num(it.SeriesID)))
		}
	}
	n.set("guid", "local://"+num)
	if len(it.Studios) > 0 {
		n.opt("studio", it.Studios[0].Name)
	}
	n.set("type", kind).set("title", it.Name)
	n.opt("originalTitle", it.OriginalTitle)
	// The core files episodes and seasons under their numbers.
	if sortName := strings.TrimSpace(it.SortName); sortName != "" && kind != "episode" && kind != "season" && !strings.EqualFold(sortName, it.Name) {
		n.set("titleSort", sortName)
	}
	switch kind {
	case "season":
		n.opt("parentKey", seriesKey).opt("parentTitle", it.SeriesName)
	case "episode":
		n.opt("grandparentKey", seriesKey).opt("parentKey", seasonKey)
		n.opt("grandparentTitle", it.SeriesName).opt("parentTitle", seasonTitle(it))
	}
	if v.section.num != 0 {
		n.set("librarySectionTitle", v.section.title).set("librarySectionID", v.section.num).set("librarySectionKey", v.section.path())
	}
	n.opt("contentRating", it.OfficialRating).set("summary", it.Overview)
	switch kind {
	case "show":
		n.set("index", 1)
	case "season":
		n.set("index", deref(it.IndexNumber)).set("parentIndex", 1)
	case "episode":
		n.set("index", deref(it.IndexNumber)).set("parentIndex", deref(it.ParentIndexNumber))
	}
	if it.CriticRating != nil && *it.CriticRating > 0 {
		image := "rottentomatoes://image.rating.rotten"
		if *it.CriticRating >= 60 {
			image = "rottentomatoes://image.rating.ripe"
		}
		n.set("rating", *it.CriticRating/10).set("ratingImage", image)
	}
	if it.CommunityRating != nil && *it.CommunityRating > 0 {
		n.set("audienceRating", *it.CommunityRating).set("audienceRatingImage", "themoviedb://image.rating")
	}
	watchState(n, it, kind)
	if kind == "show" {
		s.seasonCount(n, it, v.req)
	}
	n.opt("year", deref(it.ProductionYear))
	if len(it.Taglines) > 0 {
		n.opt("tagline", it.Taglines[0])
	}
	s.pictures(n, it, kind)
	// With its versions known, an item is as long as the first one, like on
	// a real server; the core reports the stream played last instead.
	d := millis(it.RunTimeTicks)
	if len(v.sources) > 0 && millis(v.sources[0].RunTimeTicks) > 0 {
		d = millis(v.sources[0].RunTimeTicks)
	}
	if d > 0 && kind != "season" {
		n.set("duration", d)
	}
	if it.PremiereDate != nil && it.PremiereDate.Year() > 1 {
		n.set("originallyAvailableAt", it.PremiereDate.Format("2006-01-02"))
	}
	added := unix(it.DateCreated)
	if added == 0 {
		if added = unix(it.PremiereDate); added == 0 {
			added = s.started.Unix()
		}
	}
	n.set("addedAt", added).set("updatedAt", added)
	if kind == "movie" || kind == "episode" {
		sources := v.sources
		if len(sources) == 0 {
			sources = it.MediaSources
		}
		n.add(s.media(it, sources)...)
	}
	s.tags(n, it, v.rich)
	if v.rich {
		s.chapters(n, it)
	}
	return n
}

// seasonCount tells how many seasons a show has: all of them, and those
// besides its specials. Unknown, it tells none rather than a guess.
func (s *Server) seasonCount(n *node, it dto.BaseItemDto, r *http.Request) {
	c, ok := s.deps.Core.(interface {
		Seasons(ctx context.Context, caller jellyfinbridge.Caller, id string) (all, numbered int, ok bool)
	})
	if !ok || r == nil {
		return
	}
	if all, numbered, ok := c.Seasons(r.Context(), who(r), it.ID); ok {
		n.set("childCount", all).set("seasonCount", numbered)
	}
}

func seasonTitle(it dto.BaseItemDto) string {
	if it.SeasonName != "" {
		return it.SeasonName
	}
	if it.ParentIndexNumber == nil {
		return ""
	}
	if *it.ParentIndexNumber == 0 {
		return "Specials"
	}
	return "Season " + strconv.Itoa(*it.ParentIndexNumber)
}

func watchState(n *node, it dto.BaseItemDto, kind string) {
	u := it.UserData
	if kind == "show" || kind == "season" {
		total := deref(it.RecursiveItemCount)
		if total == 0 {
			total = deref(it.EpisodeCount)
		}
		if total == 0 && kind == "season" {
			total = deref(it.ChildCount)
		}
		if total > 0 { // both numbers or none
			left := total
			if u != nil {
				if u.UnplayedItemCount != nil {
					left = min(*u.UnplayedItemCount, total)
				} else if u.Played {
					left = 0
				}
			}
			n.set("leafCount", total).set("viewedLeafCount", total-left)
		}
		if u != nil {
			n.opt("lastViewedAt", unix(u.LastPlayedDate))
		}
		return
	}
	if u == nil {
		return
	}
	n.opt("viewOffset", u.PlaybackPositionTicks/10000)
	if u.Played {
		n.set("viewCount", max(u.PlayCount, 1))
	}
	if u.Played || u.PlaybackPositionTicks > 0 {
		n.opt("lastViewedAt", unix(u.LastPlayedDate))
	}
}

// pictures names the item's artwork. Every path ends in a number that changes
// with the picture, because apps keep them for long.
func (s *Server) pictures(n *node, it dto.BaseItemDto, kind string) {
	at := func(guid, what, tag string) string {
		if guid == "" || tag == "" {
			return ""
		}
		return s.itemKey(guid) + "/" + what + "/" + version(tag)
	}
	thumb := at(it.ID, "thumb", it.ImageTags[dto.ImagePrimary])
	art := ""
	if len(it.BackdropImageTags) > 0 {
		art = at(it.ID, "art", it.BackdropImageTags[0])
	} else if len(it.ParentBackdropImageTags) > 0 {
		art = at(it.ParentBackdropItemID, "art", it.ParentBackdropImageTags[0])
	}
	series := at(it.SeriesID, "thumb", it.SeriesPrimaryImageTag)
	switch kind {
	case "season":
		if thumb == "" {
			thumb = series
		}
		n.opt("parentThumb", series)
	case "episode":
		if thumb == "" {
			thumb = at(it.ID, "thumb", it.ImageTags[dto.ImageThumb])
		}
		if thumb == "" {
			thumb = series
		}
		n.opt("grandparentThumb", series).opt("parentThumb", series)
		if it.SeriesID != "" {
			n.opt("grandparentArt", art)
		}
	}
	n.opt("thumb", thumb).opt("art", art)
	picture := func(kind, url string) {
		if url != "" {
			n.add(el("Image").set("alt", it.Name).set("type", kind).set("url", url))
		}
	}
	if kind == "episode" {
		picture("coverPoster", series)
		picture("snapshot", thumb)
	} else {
		picture("coverPoster", thumb)
	}
	picture("background", art)
	logo := at(it.ID, "clearLogo", it.ImageTags[dto.ImageLogo])
	if logo == "" {
		logo = at(it.ParentLogoItemID, "clearLogo", it.ParentLogoImageTag)
	}
	picture("clearLogo", logo)
}

func (s *Server) tags(n *node, it dto.BaseItemDto, rich bool) {
	tag := func(element, field, name string) *node {
		t := el(element)
		if rich {
			id := s.ids.num(field + ":" + strings.ToLower(name))
			t.set("id", id)
			if _, ok := findField(field); ok {
				t.set("filter", field+"="+text(id))
			}
		}
		return t.set("tag", name)
	}
	for _, g := range it.Genres {
		n.add(tag("Genre", "genre", g))
	}
	roles := 0
	for _, p := range it.People {
		switch p.Type {
		case "Director":
			n.add(tag("Director", "director", p.Name))
		case "Writer":
			n.add(tag("Writer", "writer", p.Name))
		case "Producer":
			n.add(tag("Producer", "producer", p.Name))
		case "Actor", "GuestStar":
			if roles++; !rich && roles > 3 {
				continue
			}
			role := tag("Role", "actor", p.Name).opt("role", p.Role)
			if p.PrimaryImageTag != "" && p.ID != "" {
				role.set("thumb", s.itemKey(p.ID)+"/thumb/"+version(p.PrimaryImageTag))
			}
			n.add(role)
		}
	}
	for _, c := range it.ProductionLocations {
		n.add(tag("Country", "country", c))
	}
	for _, name := range []string{"Imdb", "Tmdb", "Tvdb"} {
		for k, v := range it.ProviderIDs {
			if strings.EqualFold(k, name) && v != "" {
				n.add(el("Guid").set("id", strings.ToLower(name)+"://"+v))
			}
		}
	}
}

func (s *Server) chapters(n *node, it dto.BaseItemDto) {
	type chapter struct {
		start int64
		name  string
	}
	var list []chapter
	for _, c := range it.Chapters {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		start, _ := m["StartPositionTicks"].(float64)
		name, _ := m["Name"].(string)
		list = append(list, chapter{int64(start) / 10000, name})
	}
	for i, c := range list {
		end := millis(it.RunTimeTicks)
		if i+1 < len(list) {
			end = list[i+1].start
		}
		n.add(el("Chapter").set("id", s.ids.num(it.ID+"#c"+strconv.Itoa(i))).set("tag", c.name).set("index", i+1).
			set("startTimeOffset", c.start).set("endTimeOffset", end))
	}
}

// --- versions and streams ----------------------------------------------------

// item fetches one item; rich asks for the version streams too.
func (s *Server) item(r *http.Request, guid string) (dto.BaseItemDto, error) {
	var it dto.BaseItemDto
	err := s.core(r, http.MethodGet, "/items/"+guid, nil, nil, &it)
	return it, err
}

// guid resolves a rating key.
func (s *Server) guid(key string) (string, bool) {
	n, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return "", false
	}
	g, ok := s.ids.key(n)
	return g, ok && !strings.ContainsAny(g, "#:")
}

// sourcesOf lists an item's versions, with their streams when they are known
// without searching for the title.
func (s *Server) sourcesOf(r *http.Request, it dto.BaseItemDto) []dto.MediaSourceInfo {
	sources := s.knownSources(r, it)
	for i := range sources {
		s.store.tracks(who(r).Profile.ID, mediaKey(it.ID, sources, i)).apply(&sources[i])
	}
	return sources
}

func (s *Server) knownSources(r *http.Request, it dto.BaseItemDto) []dto.MediaSourceInfo {
	if it.Type != dto.KindMovie && it.Type != dto.KindEpisode && it.Type != dto.KindVideo {
		return nil
	}
	home, _ := s.home(r, it.ID)
	sources := it.MediaSources
	if home.File && len(sources) < 2 {
		var info dto.PlaybackInfoResponse
		if err := s.core(r, http.MethodPost, "/items/"+it.ID+"/playbackinfo", nil, map[string]any{"IsPlayback": false}, &info); err == nil && len(info.MediaSources) > 0 {
			return info.MediaSources
		}
	}
	for i := range sources {
		ask := map[string]any{"IsPlayback": false, "MediaSourceId": sources[i].ID}
		var info dto.PlaybackInfoResponse
		if err := s.core(r, http.MethodPost, "/items/"+it.ID+"/playbackinfo", nil, ask, &info); err == nil && len(info.MediaSources) > 0 && len(info.MediaSources[0].MediaStreams) > 0 {
			name := sources[i].Name
			sources[i] = info.MediaSources[0]
			sources[i].Name = name
		}
		if !home.File {
			break // only the version last played has known streams
		}
	}
	return sources
}
