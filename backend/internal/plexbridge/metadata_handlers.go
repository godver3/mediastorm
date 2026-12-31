package plexbridge

import (
	"net/http"
	"net/url"
	"novastream/internal/jellyfinbridge/dto"
	"slices"
	"sort"
	"strconv"
	"strings"
)

func (s *Server) handleMetadata(w http.ResponseWriter, r *http.Request) {
	c := container().set("allowSync", false).set("identifier", libraryID)
	all := s.sections(r)
	for _, key := range strings.Split(pathVar(r, "ids"), ",") {
		if col, ok := s.findCollection(r, key); ok {
			c.add(s.collectionNode(col, s.collectionHome(r, col), s.members(r, col)))
			continue
		}
		guid, ok := s.guid(key)
		if !ok {
			continue
		}
		it, err := s.item(r, guid)
		if err != nil {
			if err == coreError(http.StatusNotFound) {
				continue
			}
			failWith(w, err)
			return
		}
		sources := s.sourcesOf(r, it)
		if len(sources) > 0 && len(it.Chapters) == 0 { // known once probed
			if again, err := s.item(r, guid); err == nil {
				it.Chapters = again.Chapters
			}
		}
		sec := s.sectionOf(r, all, it)
		n := s.metadata(it, view{section: sec, rich: true, sources: sources, req: r})
		n.opt("userRating", s.store.rating(who(r).Profile.ID, guid))
		s.extraParts(r, n, it, all)
		c.add(n)
		if sec.num != 0 {
			c.set("librarySectionID", sec.num).set("librarySectionTitle", sec.title).set("librarySectionUUID", sec.uuid())
		}
	}
	if len(c.kids) == 0 {
		fail(w, http.StatusNotFound)
		return
	}
	reply(w, r, c)
}

// onDeck picks the episode a show goes on with: the one played last if it was
// not finished, the first unwatched one after it, or the first. Specials come
// last, so one that is not begun waits for the regular episodes.
func onDeck(eps []dto.BaseItemDto) (dto.BaseItemDto, bool) {
	next, ok := goesOn(eps)
	if _, _, offset := played(next); ok && (deref(next.ParentIndexNumber) > 0 || offset > 0) {
		return next, true
	}
	regular := slices.DeleteFunc(slices.Clone(eps), func(ep dto.BaseItemDto) bool { return deref(ep.ParentIndexNumber) == 0 })
	if len(regular) < len(eps) {
		if ep, found := goesOn(regular); found {
			return ep, true
		}
	}
	return next, ok
}

func goesOn(eps []dto.BaseItemDto) (dto.BaseItemDto, bool) {
	last := -1
	for i, ep := range eps {
		count, at, offset := played(ep)
		if count == 0 && offset == 0 {
			continue
		}
		if last < 0 {
			last = i
		} else if _, newest, _ := played(eps[last]); at >= newest {
			last = i
		}
	}
	if last >= 0 {
		if _, _, offset := played(eps[last]); offset > 0 {
			return eps[last], true
		}
	}
	for _, ep := range eps[last+1:] {
		if unwatched(ep) {
			return ep, true
		}
	}
	if last < 0 && len(eps) > 0 {
		return eps[0], true
	}
	return dto.BaseItemDto{}, false
}

// extraParts adds what a detail page asks for by parameter.
func (s *Server) extraParts(r *http.Request, n *node, it dto.BaseItemDto, all []section) {
	if flag(r, "includeMarkers") && (it.Type == dto.KindMovie || it.Type == dto.KindEpisode) {
		n.add(s.markers(r, it.ID)...)
	}
	if flag(r, "includeOnDeck") && it.Type == dto.KindSeries {
		if next, ok := onDeck(s.episodes(r, it)); ok {
			ep := s.metadata(next, view{section: s.sectionOf(r, all, next), req: r})
			ep.single = true
			deck := el("OnDeck").add(ep)
			deck.single = true
			n.add(deck)
		}
	}
	if flag(r, "includeExtras") {
		e := el("Extras").set("size", 0)
		e.single = true
		n.add(e)
	}
	if flag(r, "includeRelated") {
		rel := el("Related")
		rel.single = true
		if hub := s.similarHub(r, it, all, 12); hub != nil {
			rel.add(hub)
		}
		n.add(rel)
	}
}

func (s *Server) handleChildren(w http.ResponseWriter, r *http.Request) {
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
	sec := s.sectionOf(r, all, it)
	c := container().set("allowSync", false).set("identifier", libraryID).set("key", text(s.ids.num(guid))).set("nocache", true)
	if sec.num != 0 {
		c.set("librarySectionID", sec.num).set("librarySectionTitle", sec.title).set("librarySectionUUID", sec.uuid())
	}
	self := s.metadata(it, view{section: sec, req: r})
	c.opt("thumb", self.str("thumb")).opt("art", self.str("art"))
	what := pathVar(r, "what")
	var items []dto.BaseItemDto
	switch {
	case it.Type == dto.KindSeries && what == "children":
		items, err = s.list(r, "/shows/"+guid+"/seasons", nil)
		c.set("parentIndex", 1).set("parentTitle", it.Name).opt("parentYear", deref(it.ProductionYear)).opt("summary", it.Overview)
		c.set("title1", sec.title).set("title2", it.Name).set("viewGroup", "season")
		if !flag(r, "excludeAllLeaves") && self.num("leafCount") > 0 && len(items) > 1 {
			c.add(el("Directory").set("leafCount", self.num("leafCount")).opt("thumb", self.str("thumb")).set("viewedLeafCount", self.num("viewedLeafCount")).
				set("key", s.itemKey(guid)+"/allLeaves").set("title", "All episodes"))
		}
	case it.Type == dto.KindSeries:
		items, err = s.list(r, "/shows/"+guid+"/episodes", nil)
		c.set("title1", sec.title).set("title2", it.Name).set("viewGroup", "episode")
	case it.Type == dto.KindSeason && what != "allLeaves":
		items, err = s.list(r, "/shows/"+it.SeriesID+"/episodes", url.Values{"SeasonId": {guid}})
		c.set("grandparentRatingKey", s.ids.num(it.SeriesID)).opt("grandparentTitle", it.SeriesName).opt("grandparentThumb", self.str("parentThumb"))
		c.set("parentIndex", deref(it.IndexNumber)).set("parentTitle", it.Name).set("title1", it.SeriesName).set("title2", it.Name).set("viewGroup", "episode")
	}
	if err != nil {
		failWith(w, err)
		return
	}
	extra := len(c.kids)
	start, size := paging(r)
	total := len(items)
	items = cut(items, start, size)
	for _, child := range items {
		c.add(s.metadata(child, view{section: sec, req: r}))
	}
	if extra > 0 && start > 0 {
		c.kids = c.kids[extra:] // the "all episodes" row is on the first page
	}
	s.pageInfo(w, r, c, total, start)
	if it.Type == dto.KindSeries && what == "children" && c.get("size") == nil {
		c.set("size", len(items))
	}
	reply(w, r, c)
}

// list fetches a whole list from the core.
func (s *Server) list(r *http.Request, path string, q url.Values) ([]dto.BaseItemDto, error) {
	var res dto.QueryResult[dto.BaseItemDto]
	err := s.core(r, http.MethodGet, path, q, nil, &res)
	return res.Items, err
}

func (s *Server) markers(r *http.Request, guid string) []*node {
	var res struct{ Items []dto.MediaSegmentDto }
	if err := s.core(r, http.MethodGet, "/mediasegments/"+guid, nil, nil, &res); err != nil {
		return nil
	}
	kinds := map[string]string{"Intro": "intro", "Outro": "credits", "Commercial": "commercial"}
	slices.SortFunc(res.Items, func(a, b dto.MediaSegmentDto) int { return int((a.StartTicks - b.StartTicks) / 10000) })
	var out []*node
	for i, seg := range res.Items {
		if kind := kinds[seg.Type]; kind != "" && seg.EndTicks > seg.StartTicks {
			out = append(out, el("Marker").set("id", s.ids.num(guid+"#m"+strconv.Itoa(i))).set("type", kind).
				set("startTimeOffset", seg.StartTicks/10000).set("endTimeOffset", seg.EndTicks/10000))
		}
	}
	return out
}

// sortBy orders items in place.
func sortBy(items []dto.BaseItemDto, less func(a, b dto.BaseItemDto) int) {
	sort.SliceStable(items, func(i, j int) bool { return less(items[i], items[j]) < 0 })
}
