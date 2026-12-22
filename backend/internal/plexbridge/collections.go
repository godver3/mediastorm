package plexbridge

import (
	"net/http"
	"net/url"
	"novastream/internal/jellyfinbridge/dto"
	"slices"
	"strconv"
	"strings"
)

// collection is a stored one or a mediastorm list (core).
type collection struct {
	num            int64
	core           string // the list's core ID
	stored         userList
	title, summary string
	added          int64
}

func (s *Server) ofStored(l userList) collection {
	return collection{num: s.listKey(l), stored: l, title: l.Title, summary: l.Summary, added: l.Added}
}

func (s *Server) ofCore(it dto.BaseItemDto) collection {
	return collection{num: s.ids.num(it.ID), core: it.ID, title: it.Name, summary: it.Overview, added: unix(it.DateCreated)}
}

// coreLists are the profile's mediastorm lists.
func (s *Server) coreLists(r *http.Request) []dto.BaseItemDto {
	out, _ := s.list(r, "/items", url.Values{"IncludeItemTypes": {dto.KindBoxSet}, "Recursive": {"true"}})
	return slices.DeleteFunc(out, func(it dto.BaseItemDto) bool { return it.Type != dto.KindBoxSet })
}

// sectionCollections lists the collections of a library. A mediastorm list
// belongs to none, so the first library of either kind shows them.
func (s *Server) sectionCollections(r *http.Request, sec section) []collection {
	var out []collection
	for _, l := range s.store.lists(who(r).Profile.ID, true) {
		if l.Section == sec.guid {
			out = append(out, s.ofStored(l))
		}
	}
	for _, other := range s.sections(r) {
		if other.kind == sec.kind && !other.video {
			if other.num == sec.num {
				for _, it := range s.coreLists(r) {
					out = append(out, s.ofCore(it))
				}
			}
			break
		}
	}
	slices.SortStableFunc(out, func(a, b collection) int { return strings.Compare(strings.ToLower(a.title), strings.ToLower(b.title)) })
	return out
}

func (s *Server) findCollection(r *http.Request, key string) (collection, bool) {
	n, _ := strconv.ParseInt(key, 10, 64)
	id, ok := s.ids.key(n)
	if !ok {
		return collection{}, false
	}
	if stored, ok := strings.CutPrefix(id, "list:"); ok {
		l, ok := s.store.list(who(r).Profile.ID, stored, nil)
		return s.ofStored(l), ok && l.Collection
	}
	if it, err := s.item(r, id); err == nil && it.Type == dto.KindBoxSet {
		return s.ofCore(it), true
	}
	return collection{}, false
}

func (s *Server) members(r *http.Request, c collection) []dto.BaseItemDto {
	if c.core != "" {
		out, _ := s.list(r, "/items", url.Values{"ParentId": {c.core}})
		return out
	}
	return s.items(r, entries(c.stored))
}

func (s *Server) collectionNode(c collection, sec section, members []dto.BaseItemDto) *node {
	key := text(c.num)
	kind := sec.kind
	thumb := ""
	for _, it := range members {
		if thumb = s.metadata(it, view{}).str("thumb"); thumb != "" {
			break
		}
	}
	n := &node{xml: "Directory", json: "Metadata"}
	n.set("ratingKey", key).set("key", "/library/collections/"+key+"/children").set("guid", "collection://"+key).set("type", "collection").set("title", c.title).
		set("subtype", kind).set("summary", c.summary).set("index", c.num).opt("thumb", thumb).set("addedAt", c.added).set("updatedAt", max(c.added, c.stored.Updated)).
		set("childCount", text(int64(len(members)))).set("smart", false)
	if sec.num != 0 {
		n.set("librarySectionID", sec.num).set("librarySectionTitle", sec.title).set("librarySectionKey", sec.path())
	}
	return n
}

// collectionHome is the library a collection is shown in.
func (s *Server) collectionHome(r *http.Request, c collection) section {
	var first section
	for _, sec := range s.sections(r) {
		if c.core == "" && sec.guid == c.stored.Section {
			return sec
		}
		if first.num == 0 && !sec.video {
			first = sec
		}
	}
	return first
}

func (s *Server) handleSectionCollections(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.findSection(w, r)
	if !ok {
		return
	}
	list := s.sectionCollections(r, sec)
	start, size := paging(r)
	c := s.sectionHead(sec, "Collections")
	for _, x := range cut(list, start, size) {
		c.add(s.collectionNode(x, sec, s.members(r, x)))
	}
	s.pageInfo(w, r, c, len(list), start)
	reply(w, r, c)
}

func (s *Server) handleCollections(w http.ResponseWriter, r *http.Request) {
	title := strings.TrimSpace(param(r, "title"))
	var sec section
	for _, x := range s.sections(r) {
		if text(x.num) == param(r, "sectionId") {
			sec = x
		}
	}
	if title == "" || sec.num == 0 || flag(r, "smart") {
		fail(w, http.StatusBadRequest)
		return
	}
	items := s.uriItems(r, param(r, "uri"))
	files := slices.ContainsFunc(items, func(guid string) bool { home, _ := s.home(r, guid); return home.View != "" })
	var made collection
	if !files && len(items) > 0 {
		var res struct {
			ID string `json:"Id"`
		}
		if err := s.core(r, http.MethodPost, "/collections", url.Values{"Name": {title}, "Ids": {strings.Join(items, ",")}}, nil, &res); err == nil && res.ID != "" {
			made, _ = s.findCollection(r, text(s.ids.num(res.ID)))
		}
	}
	if made.num == 0 {
		made = s.ofStored(s.store.createList(userList{Profile: who(r).Profile.ID, Collection: true, Section: sec.guid, Title: title}, items))
	}
	reply(w, r, container().add(s.collectionNode(made, sec, s.members(r, made))))
}

func (s *Server) handleCollection(w http.ResponseWriter, r *http.Request) {
	c, ok := s.findCollection(r, pathVar(r, "id"))
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if c.core == "" {
			s.store.deleteList(c.stored.Profile, c.stored.ID)
		} else if err := s.core(r, http.MethodDelete, "/items/"+c.core, nil, nil, nil); err != nil {
			failWith(w, err)
			return
		}
		done(w)
	case http.MethodPut:
		if c.core == "" {
			s.store.list(c.stored.Profile, c.stored.ID, func(l *userList) { rename(r, l) })
		} else {
			l := userList{Title: c.title}
			if rename(r, &l); l.Title != c.title {
				if err := s.core(r, http.MethodPost, "/playlists/"+c.core, nil, map[string]any{"Name": l.Title}, nil); err != nil {
					failWith(w, err)
					return
				}
			}
		}
		done(w)
	default:
		reply(w, r, container().add(s.collectionNode(c, s.collectionHome(r, c), s.members(r, c))))
	}
}

func (s *Server) handleCollectionItems(w http.ResponseWriter, r *http.Request) {
	c, ok := s.findCollection(r, pathVar(r, "id"))
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	sec := s.collectionHome(r, c)
	if r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodDelete {
		items := s.uriItems(r, param(r, "uri"))
		if r.Method == http.MethodDelete {
			items = nil
			if guid, ok := s.guid(pathVar(r, "item")); ok {
				items = []string{guid}
			}
		}
		if err := s.editCollection(r, c, items, r.Method == http.MethodDelete); err != nil {
			failWith(w, err)
			return
		}
		c, _ = s.findCollection(r, pathVar(r, "id"))
		reply(w, r, container().add(s.collectionNode(c, sec, s.members(r, c))))
		return
	}
	members := s.members(r, c)
	start, size := paging(r)
	all := s.sections(r)
	out := container().set("allowSync", false).set("identifier", libraryID).set("title", c.title)
	for _, it := range cut(members, start, size) {
		out.add(s.metadata(it, view{section: s.sectionOf(r, all, it), req: r}))
	}
	s.pageInfo(w, r, out, len(members), start)
	reply(w, r, out)
}

func (s *Server) editCollection(r *http.Request, c collection, items []string, remove bool) error {
	if len(items) == 0 {
		return coreError(http.StatusBadRequest)
	}
	if c.core == "" {
		s.store.list(c.stored.Profile, c.stored.ID, func(l *userList) {
			if remove {
				l.Items = slices.DeleteFunc(l.Items, func(e listEntry) bool { return slices.Contains(items, e.Item) })
			} else {
				l.add(items...)
			}
		})
		return nil
	}
	method := http.MethodPost
	if remove {
		method = http.MethodDelete
	}
	return s.core(r, method, "/collections/"+c.core+"/items", url.Values{"Ids": {strings.Join(items, ",")}}, nil, nil)
}

// handleRate stores a title's rating (0 to 10, -1: none).
func (s *Server) handleRate(w http.ResponseWriter, r *http.Request) {
	guid, ok := s.guid(param(r, "key"))
	v, err := strconv.ParseFloat(param(r, "rating"), 64)
	if !ok || err != nil || !(v >= -1 && v <= 10) { // also refuses "NaN"
		fail(w, http.StatusBadRequest)
		return
	}
	s.store.rate(who(r).Profile.ID, guid, v)
	s.events.changed(s, r, guid)
	done(w)
}
