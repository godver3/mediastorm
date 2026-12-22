package plexbridge

import (
	"net/http"
	"net/url"
	"novastream/internal/jellyfinbridge/dto"
	"slices"
	"strconv"
	"strings"
)

// similarHub is the "Related" row of a detail page.
func (s *Server) similarHub(r *http.Request, it dto.BaseItemDto, all []section, count int) *node {
	if it.Type != dto.KindMovie && it.Type != dto.KindSeries {
		return nil
	}
	items, err := s.list(r, "/items/"+it.ID+"/similar", url.Values{"Limit": {strconv.Itoa(count)}})
	if err != nil || len(items) == 0 {
		return nil
	}
	kind, name := "movie", "movie"
	if it.Type == dto.KindSeries {
		kind, name = "show", "tv"
	}
	return s.hubNode(r, hub{id: name + ".similar", context: "hub." + name + ".similar", title: "Related", kind: kind, key: s.itemKey(it.ID) + "/similar", style: "shelf",
		items: func() []dto.BaseItemDto { return items }}, all, count)
}

// upNext is the hub after an episode: the episode its show goes on with, if
// one of the show's episodes was played and it is another one.
func (s *Server) upNext(r *http.Request, it dto.BaseItemDto, all []section) *node {
	if it.Type != dto.KindEpisode || it.SeriesID == "" {
		return nil
	}
	eps := s.episodes(r, dto.BaseItemDto{ID: it.SeriesID, Type: dto.KindSeries})
	started := slices.ContainsFunc(eps, func(ep dto.BaseItemDto) bool {
		count, _, offset := played(ep)
		return count > 0 || offset > 0
	})
	next, ok := onDeck(eps)
	if !started || !ok || next.ID == it.ID {
		return nil
	}
	h := s.hubNode(r, hub{id: "tv.upnext", context: "hub.tv.upnext", title: "Up Next", kind: "episode", style: "shelf",
		items: func() []dto.BaseItemDto { return []dto.BaseItemDto{next} }}, all, 1)
	return h.unset("key").set("upNext", true)
}

func (s *Server) handleRelated(w http.ResponseWriter, r *http.Request) {
	guid, ok := s.guid(pathVar(r, "id"))
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	it, err := s.item(r, guid)
	if err != nil {
		failWith(w, err)
		return
	}
	all := s.sections(r)
	c := container().set("allowSync", false).set("identifier", libraryID)
	if strings.HasSuffix(r.URL.Path, "/postplay") && it.Type != dto.KindMovie {
		// What the phone app shows after the end, like the real server:
		// related films after a film, the show's next episode after an
		// episode once the show is started, and nothing else.
		if hub := s.upNext(r, it, all); hub != nil {
			c.add(hub)
		}
		reply(w, r, c)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/similar") {
		items, _ := s.list(r, "/items/"+guid+"/similar", nil)
		s.page(w, r, c, items, func(it dto.BaseItemDto) view { return view{section: s.sectionOf(r, all, it)} })
		return
	}
	if hub := s.similarHub(r, it, all, intParam(r, "count", defaultHubCount)); hub != nil {
		c.add(hub)
	}
	reply(w, r, c)
}

// --- search --------------------------------------------------------------------

// find searches the catalogue and the names of the libraries' own titles.
func (s *Server) find(r *http.Request, query string, all []section) []dto.BaseItemDto {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	var out []dto.BaseItemDto
	seen := map[string]bool{}
	add := func(items []dto.BaseItemDto) {
		for _, it := range items { // a played file is also in "My Movies"
			if it = s.local(r, it); !seen[it.ID] {
				seen[it.ID] = true
				out = append(out, it)
			}
		}
	}
	for _, sec := range all {
		items, _ := s.sectionItems(r, sec, "")
		add(slices.DeleteFunc(items, func(it dto.BaseItemDto) bool { return !matchesWords(it.Name, query) }))
	}
	items, _ := s.list(r, "/items", url.Values{"SearchTerm": {query}, "IncludeItemTypes": {"Movie,Series,Episode"}, "Recursive": {"true"}, "Limit": {"100"}})
	add(items)
	return out
}

// matchesWords: every word of the query begins a word of the name.
func matchesWords(name, query string) bool {
	words := strings.Fields(strings.ToLower(name))
	for _, q := range strings.Fields(strings.ToLower(query)) {
		if !slices.ContainsFunc(words, func(w string) bool { return strings.HasPrefix(w, q) }) {
			return false
		}
	}
	return true
}

var searchGroups = []struct{ id, title, kind string }{
	{"movie", "Movies", dto.KindMovie}, {"show", "Shows", dto.KindSeries}, {"episode", "Episodes", dto.KindEpisode},
}

func (s *Server) handleHubSearch(w http.ResponseWriter, r *http.Request) {
	all := s.sections(r)
	found := s.find(r, param(r, "query"), all)
	limit := intParam(r, "limit", 3)
	only := param(r, "sectionId")
	c := container().set("allowSync", false).set("identifier", libraryID)
	for _, g := range searchGroups {
		n := el("Hub")
		var items []dto.BaseItemDto
		for _, it := range found {
			if it.Type == g.kind && (only == "" || text(s.sectionOf(r, all, it).num) == only) {
				items = append(items, it)
			}
		}
		shown := cut(items, 0, limit)
		n.set("title", g.title).set("type", g.id).set("hubIdentifier", g.id).set("context", "").set("size", len(shown)).set("more", len(items) > len(shown)).set("style", "shelf")
		for _, it := range shown {
			n.add(s.metadata(it, view{section: s.sectionOf(r, all, it), req: r}).set("score", "0.9"))
		}
		c.add(n)
	}
	reply(w, r, c)
}

// handleLibrarySearch is the newer search: one typed object per result.
func (s *Server) handleLibrarySearch(w http.ResponseWriter, r *http.Request) {
	all := s.sections(r)
	kinds := param(r, "searchTypes")
	c := container().set("allowSync", false).set("identifier", libraryID)
	for i, it := range cut(s.find(r, param(r, "query"), all), 0, intParam(r, "limit", 30)) {
		if it.Type == dto.KindEpisode && kinds != "" && !strings.Contains(kinds, "episode") && !strings.Contains(kinds, "tv") {
			continue
		}
		m := s.metadata(it, view{section: s.sectionOf(r, all, it), req: r})
		m.single = true
		c.add(el("SearchResult").set("score", float64(1000-min(i, 900))/1000).add(m))
	}
	reply(w, r, c)
}
