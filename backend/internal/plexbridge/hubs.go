package plexbridge

import (
	"cmp"
	"context"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
)

// Hubs are the rows of the home page, a library's "Recommended" page and the
// search. Each has a key that lists everything behind the row, with paging.

type hub struct {
	id, context, title, kind, key, style string
	promoted, random                     bool // random: its titles in a new order each time
	items                                func() []dto.BaseItemDto
	nodes                                func(count int) (shown []*node, total int) // other rows: playlists
	shown                                func() bool                                // whether the row is there at all
}

const defaultHubCount = 12

// continueWatching merges Jellyfin's two rows into Plex's one: what is
// half-watched and the next episode of every started show, one entry per
// show, the last watched first.
func (s *Server) continueWatching(r *http.Request, only *section, all []section) []dto.BaseItemDto {
	var resume, next []dto.BaseItemDto
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		resume, _ = s.list(r, "/useritems/resume", url.Values{"MediaTypes": {"Video"}, "Limit": {"100"}})
	}()
	go func() {
		defer wg.Done()
		next, _ = s.list(r, "/shows/nextup", url.Values{"Limit": {"100"}, "EnableResumable": {"false"}})
	}()
	wg.Wait()
	next = append(s.startedShows(r, all), next...)
	dates := map[string]int64{} // of shows: a next episode was never played itself
	seen := map[string]bool{}
	var out []dto.BaseItemDto
	for _, it := range append(resume, next...) {
		it = s.local(r, it)
		id := it.SeriesID
		if id == "" {
			id = it.ID
		}
		if seen[id] || s.store.hidden(who(r).Profile.ID, it) || only != nil && s.sectionOf(r, all, it).num != only.num {
			continue
		}
		seen[id] = true
		if _, at, _ := played(it); at == 0 && it.SeriesID != "" {
			eps := s.episodes(r, dto.BaseItemDto{ID: it.SeriesID, Type: dto.KindSeries})
			for _, ep := range eps {
				_, at, _ := played(ep)
				dates[it.ID] = max(dates[it.ID], at)
			}
		}
		out = append(out, it)
	}
	slices.SortStableFunc(out, func(a, b dto.BaseItemDto) int {
		_, x, _ := played(a)
		_, y, _ := played(b)
		return cmp.Compare(max(y, dates[b.ID]), max(x, dates[a.ID]))
	})
	return out
}

// begun keeps what was left half-watched: the home page's "Continue
// Watching". The real server lists the episodes shows go on with apart, as
// "On Deck" (nextEpisodes).
func begun(items []dto.BaseItemDto) []dto.BaseItemDto {
	return slices.DeleteFunc(slices.Clone(items), func(it dto.BaseItemDto) bool {
		_, _, offset := played(it)
		return offset == 0
	})
}

func nextEpisodes(items []dto.BaseItemDto) []dto.BaseItemDto {
	return slices.DeleteFunc(slices.Clone(items), func(it dto.BaseItemDto) bool {
		_, _, offset := played(it)
		return offset > 0 || it.Type != dto.KindEpisode
	})
}

// startedShows lists the next episodes of shows in local libraries. The
// history only knows them for shows its metadata source knows.
func (s *Server) startedShows(r *http.Request, all []section) []dto.BaseItemDto {
	var out []dto.BaseItemDto
	for _, sec := range all {
		if sec.kind != "show" {
			continue
		}
		shows, err := s.sectionItems(r, sec, "")
		if err != nil || len(shows) == 0 {
			continue
		}
		if home, _ := s.home(r, shows[0].ID); home.View != sec.guid {
			continue
		}
		for _, show := range shows {
			u, total := show.UserData, deref(show.RecursiveItemCount)
			if u == nil || u.UnplayedItemCount == nil || *u.UnplayedItemCount == 0 || *u.UnplayedItemCount >= total {
				continue
			}
			// Specials that are left do not go on with a finished show.
			if ep, ok := onDeck(s.episodes(r, show)); ok && (deref(ep.ParentIndexNumber) > 0 || ep.UserData != nil && ep.UserData.PlaybackPositionTicks > 0) {
				out = append(out, ep)
			}
		}
	}
	return out
}

// local swaps a title for the file a local library has of it, which is what
// was played: one item, not two.
func (s *Server) local(r *http.Request, it dto.BaseItemDto) dto.BaseItemDto {
	c, ok := s.deps.Core.(interface {
		LocalItem(ctx context.Context, caller jellyfinbridge.Caller, id string) (string, bool)
	})
	if !ok {
		return it
	}
	if guid, ok := c.LocalItem(r.Context(), who(r), it.ID); ok {
		if file, err := s.item(r, guid); err == nil {
			return file
		}
	}
	return it
}

// added lists a section by date added; a ranking keeps its order.
func (s *Server) added(r *http.Request, sec section) func() []dto.BaseItemDto {
	return func() []dto.BaseItemDto {
		items, _ := s.sectionItems(r, sec, "")
		arrange(items, "addedAt:desc")
		return items
	}
}

// recentlyAdded lists the newest titles of one section, or of the sections
// of a Plex type: 1 films (with personal=1 the libraries of videos, the
// recordings), 2 shows. Each title comes once, with the section it is in.
func (s *Server) recentlyAdded(r *http.Request, all []section, kind, only string, personal bool) ([]dto.BaseItemDto, map[string]section) {
	var items []dto.BaseItemDto
	homes := map[string]section{}
	for _, sec := range all {
		if only != "" && only != text(sec.num) {
			continue
		}
		if kind != "" && (kind != map[string]string{"movie": "1", "show": "2"}[sec.kind] || only == "" && sec.video != personal) {
			continue
		}
		for _, it := range s.added(r, sec)() {
			if _, ok := homes[it.ID]; !ok {
				homes[it.ID] = sec
				items = append(items, it)
			}
		}
	}
	arrange(items, "addedAt:desc")
	return items, homes
}

// recentlyAddedHub is a library's row of its newest titles, on its own page
// and on the home page.
func (s *Server) recentlyAddedHub(r *http.Request, sec section) hub {
	name, kind, key := "movie", "movie", sec.path()+"/all?sort=addedAt:desc"
	if sec.kind == "show" {
		name, kind, key = "tv", "mixed", "/hubs/home/recentlyAdded?type=2&sectionID="+text(sec.num)
	}
	return hub{id: name + ".recentlyadded." + text(sec.num), context: "hub." + name + ".recentlyadded", title: "Recently Added in " + sec.title, kind: kind,
		key: key, style: "shelf", promoted: true, items: s.added(r, sec)}
}

// homeHubs are the rows of the server's home page, as the real server has
// them: the promoted ones, which apps show, with a row per library, the
// others with one per kind of media.
func (s *Server) homeHubs(r *http.Request, all []section, promoted bool) []hub {
	started := sync.OnceValue(func() []dto.BaseItemDto { return s.continueWatching(r, nil, all) })
	hubs := []hub{
		{id: "home.continue", context: "hub.home.continue", title: "Continue Watching", kind: "mixed", key: "/hubs/home/continueWatching", style: "hero", promoted: true,
			items: func() []dto.BaseItemDto { return begun(started()) }},
		{id: "home.ondeck", context: "hub.home.ondeck", title: "On Deck", kind: "episode", key: "/hubs/home/onDeck", style: "shelf", promoted: true,
			items: func() []dto.BaseItemDto { return nextEpisodes(started()) }},
	}
	if promoted {
		for _, sec := range all {
			hubs = append(hubs, s.recentlyAddedHub(r, sec))
		}
	} else {
		recent := func(name, title, kind, query string) hub {
			q, _ := url.ParseQuery(query)
			return hub{id: "home." + name + ".recent", context: "hub.home." + name + ".recent", title: title, kind: kind, key: "/hubs/home/recentlyAdded?" + query, style: "shelf", promoted: true,
				items: func() []dto.BaseItemDto {
					items, _ := s.recentlyAdded(r, all, q.Get("type"), "", q.Get("personal") == "1")
					return items
				}}
		}
		hubs = append(hubs, recent("movies", "Recently Added Movies", "movie", "type=1"), recent("television", "Recently Added TV", "mixed", "type=2"),
			recent("music", "Recently Added Music", "album", "type=8"), recent("photos", "Recently Added Photos", "photo", "type=13"),
			recent("videos", "Recently Added Videos", "clip", "type=1&personal=1"))
	}
	return append(hubs, hub{id: "home.playlists", context: "hub.home.playlists", title: "Recent Playlists", kind: "playlist", style: "shelf", promoted: true,
		key: "/playlists/all?type=15&sort=lastViewedAt:desc&playlistType=video,audio", nodes: func(count int) ([]*node, int) {
			lists := s.store.lists(who(r).Profile.ID, false)
			arrangeLists(lists, "lastViewedAt:desc")
			var out []*node
			for _, l := range cut(lists, 0, count) {
				out = append(out, s.playlistNode(r, l))
			}
			return out, len(lists)
		}})
}

// query lists a section as its list does with these parameters, so that a
// row has what the list behind it has.
func (s *Server) query(r *http.Request, sec section, query string) []dto.BaseItemDto {
	q, _ := url.ParseQuery(query)
	items, _ := s.listed(r, sec, q, "")
	return items
}

// sectionHubs are a library's rows: the real server's, in its order, each
// listing what its key lists.
func (s *Server) sectionHubs(r *http.Request, all []section, sec section) []hub {
	num, prefix := text(sec.num), "movie"
	if sec.kind == "show" {
		prefix = "tv"
	}
	row := func(name, title, kind, query string, random bool) hub {
		return hub{id: prefix + "." + name + "." + num, context: "hub." + prefix + "." + name, title: title, kind: kind, key: sec.path() + "/all?" + query, style: "shelf", random: random,
			items: func() []dto.BaseItemDto { return s.query(r, sec, query) }}
	}
	inProgress := hub{id: prefix + ".inprogress." + num, context: "hub." + prefix + ".inprogress", title: "Continue Watching", kind: "movie", key: "/hubs/sections/" + num + "/continueWatching/items", style: "shelf",
		items: func() []dto.BaseItemDto { return s.continueWatching(r, &sec, all) }}
	if sec.kind == "show" {
		inProgress.kind = "episode"
		start := row("startwatching", "Start Watching", "show", "type=2&viewedOrInProgressLeafCount=0", true)
		start.shown = func() bool { // once a show of the library is started
			return slices.ContainsFunc(s.query(r, sec, "type=2&viewedOrInProgressLeafCount>>=0"), func(it dto.BaseItemDto) bool { return leavesSeen(it, true) > 0 })
		}
		return []hub{inProgress,
			row("recentlyaired", "Recently Released Episodes", "episode", "type=4&sort=originallyAvailableAt:desc", false),
			s.recentlyAddedHub(r, sec),
			start,
			row("rediscover", "Rediscover", "show", "type=2&lastViewedAt<=-6w&lastViewedAt>=-5y&unwatchedLeaves=1&viewCount>=1", true),
			row("toprated", "Top Rated TV", "show", "type=2&unwatchedLeaves=1&audienceRating>=7.0&sort=audienceRating:desc", true),
			row("recentlyviewed", "Recently Watched Episodes", "episode", "sort=lastViewedAt:desc&unwatched=0&viewOffset=0&type=4", false),
		}
	}
	hubs := []hub{inProgress,
		row("recentlyreleased", "Recently Released Movies", "movie", "sort=originallyAvailableAt:desc&originallyAvailableAt>=-1y", false),
		s.recentlyAddedHub(r, sec),
	}
	hubs = append(hubs, s.pickedHubs(r, sec, time.Now())...)
	return append(hubs,
		row("topunwatched", "Top Unwatched Movies", "movie", "unwatched=1&audienceRating>=7.0&sort=audienceRating:desc", true),
		row("recentlyviewed", "Recently Watched Movies", "movie", "sort=lastViewedAt:desc&unwatched=0&viewOffset=0", false))
}

// pickedHubs is a film library's row of one genre. The real server picks it
// anew now and then; here it changes every hour. Only genres with a title to
// show are picked. The real server has another row, of one person; the core's
// lists do not tell who is in a film.
func (s *Server) pickedHubs(r *http.Request, sec section, now time.Time) []hub {
	items, _ := s.sectionItems(r, sec, "")
	var genres []string
	seen := map[string]bool{}
	for _, it := range items {
		if !unwatched(it) {
			continue
		}
		if number(it.CommunityRating) >= 7 {
			for _, g := range it.Genres {
				if k := "genre:" + strings.ToLower(g); !seen[k] {
					seen[k] = true
					genres = append(genres, g)
				}
			}
		}
	}
	slices.SortFunc(genres, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	if len(genres) == 0 {
		return nil
	}
	g := genres[(uint64(now.Unix()/3600)+uint64(sec.num))%uint64(len(genres))]
	id := text(s.ids.num("genre:" + strings.ToLower(g)))
	query := "unwatched=1&genre=" + id + "&audienceRating>=7.0"
	return []hub{{id: "movie.genre." + text(sec.num) + "." + id, context: "hub.movie.genre", title: "Top Movies in " + g, kind: "movie", key: sec.path() + "/all?" + query, style: "shelf",
		items: func() []dto.BaseItemDto { return s.query(r, sec, query) }}}
}

func (s *Server) hubNode(r *http.Request, h hub, all []section, count int) *node {
	var kids []*node
	total := 0
	if h.nodes != nil {
		kids, total = h.nodes(count)
	} else {
		items := h.items()
		if h.random {
			items = slices.Clone(items)
			rand.Shuffle(len(items), func(a, b int) { items[a], items[b] = items[b], items[a] })
		}
		for _, it := range cut(items, 0, count) {
			kids = append(kids, s.metadata(it, view{section: s.sectionOf(r, all, it), req: r}))
		}
		total = len(items)
	}
	n := el("Hub")
	if len(kids) > 0 {
		keys := make([]string, 0, len(kids))
		for _, k := range kids {
			keys = append(keys, k.str("ratingKey"))
		}
		n.set("hubKey", "/library/metadata/"+strings.Join(keys, ","))
	}
	n.set("key", h.key).set("title", h.title).set("type", h.kind).set("hubIdentifier", h.id).set("context", h.context).
		set("size", len(kids)).set("more", total > len(kids)).opt("random", h.random).set("style", h.style).opt("promoted", h.promoted)
	return n.add(kids...)
}

func (s *Server) sendHubs(w http.ResponseWriter, r *http.Request, hubs []hub, all []section, c *node) {
	count := intParam(r, "count", defaultHubCount)
	if count <= 0 {
		count = defaultHubCount
	}
	made := make([]*node, len(hubs))
	var wg sync.WaitGroup
	for i, h := range hubs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if h.shown == nil || h.shown() {
				made[i] = s.hubNode(r, h, all, count)
			}
		}()
	}
	wg.Wait()
	for _, n := range made {
		if n != nil && (len(n.kids) > 0 || param(r, "includeEmpty") == "1") {
			c.add(n)
		}
	}
	reply(w, r, c)
}

func (s *Server) handleHubs(w http.ResponseWriter, r *http.Request) {
	all := s.sections(r)
	hubs := s.homeHubs(r, all, r.URL.Path == "/hubs/promoted")
	if param(r, "identifier") != "" || param(r, "contentDirectoryID") != "" {
		ids := strings.Split(param(r, "identifier"), ",")
		dirs := strings.Split(param(r, "contentDirectoryID"), ",")
		hubs = slices.DeleteFunc(hubs, func(h hub) bool {
			if ids[0] != "" && !slices.Contains(ids, h.id) {
				return true
			}
			if dirs[0] == "" || strings.HasPrefix(h.id, "home.") {
				return false
			}
			return !slices.ContainsFunc(dirs, func(d string) bool { return strings.HasSuffix(h.id, "."+d) })
		})
	}
	s.sendHubs(w, r, hubs, all, container().set("allowSync", false).set("identifier", libraryID))
}

func (s *Server) handleSectionHubs(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.findSection(w, r)
	if !ok {
		return
	}
	all := s.sections(r)
	c := container().set("allowSync", false).set("identifier", libraryID).set("librarySectionID", sec.num).set("librarySectionTitle", sec.title).set("librarySectionUUID", sec.uuid())
	s.sendHubs(w, r, s.sectionHubs(r, all, sec), all, c)
}

func (s *Server) sectionHub(w http.ResponseWriter, r *http.Request, sec section, _ string) {
	s.page(w, r, s.sectionHead(sec, "Continue Watching"), s.continueWatching(r, &sec, s.sections(r)), func(dto.BaseItemDto) view { return view{section: sec} })
}

// handleContinue lists what goes on: everything at /hubs/continueWatching
// (a row) and its items, what was begun at /hubs/home/continueWatching, the
// next episodes at /hubs/home/onDeck, like the real server.
func (s *Server) handleContinue(w http.ResponseWriter, r *http.Request) {
	all := s.sections(r)
	c := container().set("allowSync", false).set("identifier", libraryID)
	if r.URL.Path == "/hubs/continueWatching" {
		s.sendHubs(w, r, []hub{{id: "continueWatching", context: "hub.continueWatching", title: "Continue Watching", kind: "mixed", key: "/hubs/continueWatching/items", style: "hero",
			items: func() []dto.BaseItemDto { return s.continueWatching(r, nil, all) }}}, all, c)
		return
	}
	if pathVar(r, "section") != "" {
		if sec, ok := s.findSection(w, r); ok {
			s.sectionHub(w, r, sec, "")
		}
		return
	}
	items := s.continueWatching(r, nil, all)
	switch r.URL.Path {
	case "/hubs/home/continueWatching":
		items = begun(items)
	case "/hubs/home/onDeck":
		items = nextEpisodes(items)
	}
	s.page(w, r, c, items, func(it dto.BaseItemDto) view { return view{section: s.sectionOf(r, all, it)} })
}

func (s *Server) handleRecentlyAdded(w http.ResponseWriter, r *http.Request) {
	all := s.sections(r)
	items, homes := s.recentlyAdded(r, all, param(r, "type"), cmp.Or(param(r, "sectionID"), param(r, "librarySectionID")), param(r, "personal") == "1")
	s.page(w, r, container().set("allowSync", false).set("identifier", libraryID), items, func(it dto.BaseItemDto) view { return view{section: homes[it.ID]} })
}
