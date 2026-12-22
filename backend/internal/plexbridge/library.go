package plexbridge

import (
	"cmp"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
)

// Library sections, their lists and filters. The core hands over a section's
// whole list; sorting, filtering and paging follow Plex's rules here.

func pathVar(r *http.Request, name string) string {
	v := mux.Vars(r)[name]
	if u, err := url.PathUnescape(v); err == nil {
		return u
	}
	return v
}

// section is a library: one of the core's film or show views.
type section struct {
	num   int64
	guid  string
	title string
	kind  string // movie or show
	agent string
	video bool // recordings: videos without a catalogue entry
	files bool // a library of files, whose episodes can be listed
}

func (sec section) path() string { return "/library/sections/" + text(sec.num) }

// uuid formats the core's id the way Plex writes section ids.
func (sec section) uuid() string {
	g := sec.guid
	if len(g) != 32 {
		return g
	}
	return g[:8] + "-" + g[8:12] + "-" + g[12:16] + "-" + g[16:20] + "-" + g[20:]
}

// sections lists a profile's libraries; none if they cannot be read.
func (s *Server) sections(r *http.Request) []section {
	all, err := s.readSections(r)
	if err != nil {
		log.Printf("[plex-bridge] libraries: %v", err)
	}
	return all
}

func (s *Server) readSections(r *http.Request) ([]section, error) {
	views, err := s.listOnce(r, "/userviews", nil)
	var out []section
	for _, v := range views {
		sec := section{num: s.ids.num(v.ID), guid: v.ID, title: v.Name}
		switch v.CollectionType {
		case dto.CollectionMovies:
			sec.kind, sec.agent = "movie", "tv.plex.agents.movie"
		case dto.CollectionTVShows:
			sec.kind, sec.agent = "show", "tv.plex.agents.series"
		case dto.CollectionHomeVideos:
			sec.kind, sec.agent, sec.video = "movie", "tv.plex.agents.none", true
		default:
			continue
		}
		home, _ := s.home(r, v.ID)
		sec.files = home.Files
		out = append(out, sec)
	}
	return out, err
}

// home asks the core where an item lives.
func (s *Server) home(r *http.Request, guid string) (jellyfinbridge.ItemHome, bool) {
	if c, ok := s.deps.Core.(interface {
		ItemHome(profileID, id string) (jellyfinbridge.ItemHome, bool)
	}); ok {
		return c.ItemHome(who(r).Profile.ID, guid)
	}
	return jellyfinbridge.ItemHome{}, false
}

// sectionOf picks the one library Plex wants for an item: where it lives, or
// the first of its type for titles any library may list.
func (s *Server) sectionOf(r *http.Request, all []section, it dto.BaseItemDto) section {
	if home, ok := s.home(r, it.ID); ok && home.View != "" {
		for _, sec := range all {
			if sec.guid == home.View {
				return sec
			}
		}
	}
	kind := "movie"
	if it.Type == dto.KindSeries || it.Type == dto.KindSeason || it.Type == dto.KindEpisode {
		kind = "show"
	}
	for _, sec := range all {
		if sec.kind == kind && !sec.video {
			return sec
		}
	}
	return section{}
}

func (s *Server) findSection(w http.ResponseWriter, r *http.Request) (section, bool) {
	all, err := s.readSections(r)
	if err != nil {
		failWith(w, err)
		return section{}, false
	}
	for _, sec := range all {
		if text(sec.num) == pathVar(r, "section") {
			return sec, true
		}
	}
	fail(w, http.StatusNotFound)
	return section{}, false
}

func (s *Server) sectionNode(sec section) *node {
	scanner := "Plex Movie"
	if sec.kind == "show" {
		scanner = "Plex TV Series"
	}
	if sec.video {
		scanner = "Plex Video Files"
	}
	at := s.started.Unix()
	return el("Directory").set("allowSync", false).set("art", "/:/resources/"+sec.kind+"-fanart.jpg").set("composite", sec.path()+"/composite/1").
		set("filters", true).set("refreshing", false).set("thumb", "/:/resources/"+sec.kind+".png").
		set("key", text(sec.num)).set("type", sec.kind).set("title", sec.title).set("agent", sec.agent).set("scanner", scanner).
		set("language", "en-US").set("uuid", sec.uuid()).set("updatedAt", at).set("createdAt", at).set("scannedAt", at).
		set("content", true).set("directory", true).set("contentChangedAt", at).set("hidden", 0).
		add(el("Location").set("id", sec.num).set("path", "/mediastorm/"+strings.ReplaceAll(strings.ToLower(sec.title), " ", "-")))
}

func (s *Server) handleSections(w http.ResponseWriter, r *http.Request) {
	all, err := s.readSections(r)
	if err != nil {
		failWith(w, err)
		return
	}
	c := container().set("allowSync", false).set("title1", "Plex Library")
	for _, sec := range all {
		c.add(s.sectionNode(sec))
	}
	reply(w, r, c)
}

func (s *Server) sectionHead(sec section, title2 string) *node {
	return container().set("allowSync", false).set("art", "/:/resources/"+sec.kind+"-fanart.jpg").set("identifier", libraryID).
		set("librarySectionID", sec.num).set("librarySectionTitle", sec.title).set("librarySectionUUID", sec.uuid()).
		set("thumb", "/:/resources/"+sec.kind+".png").set("title1", sec.title).set("title2", title2)
}

// handleSection is the old directory of a section; newer apps only test that
// it answers.
func (s *Server) handleSection(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.findSection(w, r)
	if !ok {
		return
	}
	c := container().set("allowSync", false).set("art", "/:/resources/"+sec.kind+"-fanart.jpg").set("content", "secondary").set("identifier", libraryID).
		set("librarySectionID", sec.num).set("thumb", "/:/resources/"+sec.kind+".png").set("title1", sec.title).set("viewGroup", "secondary")
	for _, d := range [][2]string{{"all", "All"}, {"unwatched", "Unwatched"}, {"newest", "Recently Released"}, {"recentlyAdded", "Recently Added"}, {"onDeck", "On Deck"}, {"genre", "By Genre"}, {"year", "By Year"}, {"firstCharacter", "By First Letter"}} {
		dir := el("Directory").set("key", d[0]).set("title", d[1])
		if d[0] == "genre" || d[0] == "year" || d[0] == "firstCharacter" {
			dir.set("secondary", true)
		}
		c.add(dir)
	}
	reply(w, r, c)
}

var plexType = map[string]string{"1": dto.KindMovie, "2": dto.KindSeries, "3": dto.KindSeason, "4": dto.KindEpisode}

// sectionItems lists a section, or the episodes of its shows.
func (s *Server) sectionItems(r *http.Request, sec section, kind string) ([]dto.BaseItemDto, error) {
	q := url.Values{"ParentId": {sec.guid}}
	switch {
	case sec.kind == "show" && kind == "4":
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", dto.KindEpisode)
	case kind != "" && (sec.kind == "movie") != (kind == "1"), kind == "3":
		return nil, nil
	}
	items, err := s.listOnce(r, "/items", q)
	if kind == "4" {
		items = slices.DeleteFunc(items, func(it dto.BaseItemDto) bool { return it.Type != dto.KindEpisode })
	}
	return items, err
}

func (s *Server) handleAll(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.findSection(w, r)
	if !ok {
		return
	}
	kind := param(r, "type")
	if kind != "" && plexType[kind] == "" {
		reply(w, r, s.pageInfo(w, r, s.sectionHead(sec, "All"), 0, 0))
		return
	}
	q, asWritten := r.URL.Query(), r.URL.RawQuery
	switch pathVar(r, "list") {
	case "unwatched":
		q.Set("unwatched", "1")
		asWritten = "push=1&" + asWritten + "&pop=1&unwatched=1"
	case "newest":
		q.Set("sort", "originallyAvailableAt:desc")
	case "recentlyAdded":
		q.Set("sort", "addedAt:desc")
	}
	items, err := s.listed(r, sec, q, asWritten)
	if err != nil {
		failWith(w, err)
		return
	}
	order := cmp.Or(q.Get("sort"), "titleSort")
	title := "All Movies"
	if sec.kind == "show" {
		title = "All Shows"
	}
	c := s.sectionHead(sec, title).set("viewGroup", sec.kind)
	if flag(r, "includeMeta") {
		c.add(s.describe(sec, kind, order))
	}
	s.page(w, r, c, items, func(it dto.BaseItemDto) view { return view{section: sec} })
}

// listed is a section's list with a query's filters and order; asWritten is
// the query's text, for filters in groups ("": it has none).
func (s *Server) listed(r *http.Request, sec section, q url.Values, asWritten string) ([]dto.BaseItemDto, error) {
	kind := q.Get("type")
	items, err := s.sectionItems(r, sec, kind)
	if err != nil {
		return nil, err
	}
	if sec.kind == "show" && (kind == "" || kind == "2") && asksForViews(q) {
		items = s.withEpisodeViews(r, sec, items)
	}
	items = s.filter(items, q, asWritten)
	arrange(items, cmp.Or(q.Get("sort"), "titleSort"))
	return items, nil
}

// asksForViews: a query filters or sorts by what was watched when.
func asksForViews(q url.Values) bool {
	for name, v := range q {
		key := strings.TrimRight(name, "!<>=")
		sort := strings.Join(v, ",")
		if name == "sort" && (strings.Contains(sort, "lastViewedAt") || strings.Contains(sort, "viewOffset")) ||
			slices.Contains([]string{"lastViewedAt", "viewCount", "viewedOrInProgressLeafCount", "inProgress"}, key) {
			return true
		}
	}
	return false
}

// withEpisodeViews adds to shows what their episodes tell: when one was last
// played and whether one is begun. The core's shows only count what is left.
func (s *Server) withEpisodeViews(r *http.Request, sec section, shows []dto.BaseItemDto) []dto.BaseItemDto {
	eps, _ := s.sectionItems(r, sec, "4")
	type views struct {
		at    int64
		begun bool
	}
	of := map[string]views{}
	for _, ep := range eps {
		_, at, offset := played(ep)
		v := of[ep.SeriesID]
		v.at, v.begun = max(v.at, at), v.begun || offset > 0
		of[ep.SeriesID] = v
	}
	out := slices.Clone(shows)
	for i, it := range out {
		v, ok := of[it.ID]
		if !ok {
			continue
		}
		var u dto.UserItemData
		if it.UserData != nil {
			u = *it.UserData
		}
		if v.at > when(u.LastPlayedDate) {
			t := time.Unix(v.at, 0)
			u.LastPlayedDate = &t
		}
		if v.begun && u.PlaybackPositionTicks == 0 {
			u.PlaybackPositionTicks = 1 // a show's own position is never shown
		}
		out[i].UserData = &u
	}
	return out
}

// operators are the comparisons each type of field has.
var operators = []struct {
	kind string
	ops  [][2]string
}{
	{"tag", [][2]string{{"=", "is"}, {"!=", "is not"}}},
	{"integer", [][2]string{{"=", "is"}, {"!=", "is not"}, {">>=", "is greater than"}, {"<<=", "is less than"}}},
	{"string", [][2]string{{"=", "contains"}, {"!=", "does not contain"}, {"==", "is"}, {"!==", "is not"}, {"<=", "begins with"}, {">=", "ends with"}}},
	{"boolean", [][2]string{{"=", "is true"}, {"!=", "is false"}}},
	{"date", [][2]string{{"<<=", "is before"}, {">>=", "is after"}}},
}

// describe tells an app how the list can be filtered and sorted.
func (s *Server) describe(sec section, kind, order string) *node {
	types := []struct{ number, name, title string }{{"1", "movie", "Movies"}}
	if sec.kind == "show" {
		types = []struct{ number, name, title string }{{"2", "show", "TV Shows"}, {"4", "episode", "Episodes"}}
		if !sec.files { // the catalogue's shows do not list their episodes together
			types = types[:1]
		}
	}
	active := slices.IndexFunc(types, func(t struct{ number, name, title string }) bool { return t.number == kind })
	meta := el("Meta").one()
	for i, t := range types {
		n := el("Type").set("key", sec.path()+"/all?type="+t.number).set("type", t.name).set("title", t.title).set("active", i == max(active, 0))
		n.add(s.filterNodes(sec)...)
		by, desc := strings.CutSuffix(order, ":desc")
		for _, so := range sortNodes(sec) {
			so.xml, so.json = "Sort", "Sort"
			if i == max(active, 0) && so.str("key") == strings.TrimSuffix(by, ":asc") {
				dir := "asc"
				if desc {
					dir = "desc"
				}
				so.set("active", true).set("activeDirection", dir)
			}
			n.add(so)
		}
		for _, f := range fields {
			if f.key == "firstCharacter" || f.key == "unwatchedLeaves" && sec.kind == "movie" || f.key == "unwatched" && sec.kind == "show" {
				continue
			}
			ft := f.kind
			if f.listed && ft == "string" {
				ft = "tag"
			}
			n.add(el("Field").set("key", f.key).set("title", f.title).set("type", ft))
		}
		meta.add(n)
	}
	meta.add(el("Type").set("key", sec.path()+"/folder").set("type", "folder").set("title", "Folders").set("active", false))
	for _, o := range operators {
		n := el("FieldType").set("type", o.kind)
		for _, op := range o.ops {
			n.add(el("Operator").set("key", op[0]).set("title", op[1]))
		}
		meta.add(n)
	}
	return meta
}

// page fills a container with the requested part of a list.
func (s *Server) page(w http.ResponseWriter, r *http.Request, c *node, items []dto.BaseItemDto, of func(dto.BaseItemDto) view) {
	start, size := paging(r)
	for _, it := range cut(items, start, size) {
		v := of(it)
		v.req = r
		c.add(s.metadata(it, v))
	}
	s.pageInfo(w, r, c, len(items), start)
	reply(w, r, c)
}

// paging reads the wanted range; size is -1 for everything. A size of 0 means
// "only the total" together with a start, and nothing without one.
func paging(r *http.Request) (start, size int) {
	from, count := param(r, "X-Plex-Container-Start"), param(r, "X-Plex-Container-Size")
	start, _ = strconv.Atoi(from)
	size, err := strconv.Atoi(count)
	if err != nil || size < 0 || size == 0 && from == "" {
		size = -1
	}
	return max(start, 0), size
}

func cut[T any](items []T, start, size int) []T {
	if start >= len(items) {
		return nil
	}
	items = items[start:]
	if size >= 0 && size < len(items) {
		items = items[:size]
	}
	return items
}

// pageInfo reports the total when a range was asked for.
func (s *Server) pageInfo(w http.ResponseWriter, r *http.Request, c *node, total, start int) *node {
	if param(r, "X-Plex-Container-Start") != "" || param(r, "X-Plex-Container-Size") != "" {
		c.set("totalSize", total).set("offset", start)
		w.Header().Set("X-Plex-Container-Start", strconv.Itoa(start))
		w.Header().Set("X-Plex-Container-Total-Size", strconv.Itoa(total))
	}
	return c
}

// --- sorting -------------------------------------------------------------------
