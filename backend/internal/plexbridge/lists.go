package plexbridge

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
)

// Playlists and collections. mediastorm's own lists hold titles without an
// order, so playlists (episodes, order) live in the bridge's store. A
// collection of titles that are not files is a mediastorm list, which every
// app sees; lists cannot hold files, so one with files stays in the store.

// uriPath reduces the ways apps name library content to a server path:
//
//	server://<machine>/com.plexapp.plugins.library/library/metadata/1,2
//	library://<uuid>/item/%2Flibrary%2Fmetadata%2F1
func uriPath(uri string) string {
	switch {
	case strings.HasPrefix(uri, "library://"):
		rest := strings.TrimPrefix(uri, "library://")
		if _, after, ok := strings.Cut(rest, "/item/"); ok {
			rest = after
		} else if _, after, ok := strings.Cut(rest, "/directory/"); ok {
			rest = after
		}
		if p, err := url.PathUnescape(rest); err == nil {
			rest = p
		}
		return rest
	case strings.HasPrefix(uri, "server://"):
		if _, after, ok := strings.Cut(uri, "/"+libraryID); ok {
			return after
		}
	}
	return uri
}

// ownList matches the bridge's paths that list titles. Others may be a whole
// film.
var ownList = regexp.MustCompile(`^/(library/(sections/\d+/(all|unwatched|newest|recentlyAdded)|metadata/\d+/(children|allLeaves|grandchildren|similar|related)|collections/\d+/(children|items)|all|recentlyAdded|onDeck|search)|playlists/\d+/items|hubs/[^.]+)/?$`)

// uriItems lists the core IDs a URI stands for.
func (s *Server) uriItems(r *http.Request, uri string) []string {
	path := uriPath(uri)
	if keys, ok := strings.CutPrefix(path, "/library/metadata/"); ok && !strings.Contains(keys, "/") {
		keys, _, _ = strings.Cut(keys, "?")
		var out []string
		for _, key := range strings.Split(keys, ",") {
			if guid, ok := s.guid(key); ok {
				out = append(out, guid)
			}
		}
		return out
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	u, err := url.Parse(path)
	if err != nil || !ownList.MatchString(u.Path) {
		return nil
	}
	req.URL, req.RequestURI, req.RemoteAddr = u, u.RequestURI(), r.RemoteAddr
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req.WithContext(context.WithValue(context.WithoutCancel(r.Context()), callerKey{}, visitorOf(r))))
	var res struct {
		MediaContainer struct {
			Metadata []struct{ RatingKey string }
		}
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		return nil
	}
	var out []string
	for _, m := range res.MediaContainer.Metadata {
		if guid, ok := s.guid(m.RatingKey); ok {
			out = append(out, guid)
		}
	}
	return out
}

// playable replaces shows and seasons by their episodes.
func (s *Server) playable(r *http.Request, guids []string) []string {
	var out []string
	for _, it := range s.items(r, guids) {
		switch it.Type {
		case dto.KindSeries, dto.KindSeason:
			for _, ep := range s.episodes(r, it) {
				out = append(out, ep.ID)
			}
		default:
			out = append(out, it.ID)
		}
	}
	return out
}

// episodes lists a show's or season's episodes; specials come last.
func (s *Server) episodes(r *http.Request, it dto.BaseItemDto) []dto.BaseItemDto {
	show, q := it.ID, url.Values{}
	if it.Type == dto.KindSeason {
		show = it.SeriesID
		q.Set("SeasonId", it.ID)
	}
	eps, _ := s.listOnce(r, "/shows/"+show+"/episodes", q)
	slices.SortStableFunc(eps, func(a, b dto.BaseItemDto) int {
		x, y := deref(a.ParentIndexNumber) == 0, deref(b.ParentIndexNumber) == 0
		if x == y {
			return 0
		}
		if x {
			return 1
		}
		return -1
	})
	return eps
}

// items fetches items in the given order; missing ones are left out.
func (s *Server) items(r *http.Request, guids []string) []dto.BaseItemDto {
	known := map[string]dto.BaseItemDto{}
	for rest := guids; len(rest) > 0; {
		n := min(len(rest), 50)
		got, _ := s.list(r, "/items", url.Values{"Ids": {strings.Join(rest[:n], ",")}, "Limit": {strconv.Itoa(n)}})
		for _, it := range got {
			known[it.ID] = it
		}
		rest = rest[n:]
	}
	out := make([]dto.BaseItemDto, 0, len(guids))
	for _, g := range guids {
		it, ok := known[g]
		if !ok {
			one, err := s.item(r, g)
			if err != nil {
				continue
			}
			it, known[g] = one, one
		}
		out = append(out, it)
	}
	return out
}

func (s *Server) listKey(l userList) int64 { return s.ids.num("list:" + l.ID) }

// storedList finds the list a path names.
func (s *Server) storedList(r *http.Request, collection bool, change func(*userList)) (userList, bool) {
	n, _ := strconv.ParseInt(pathVar(r, "id"), 10, 64)
	key, _ := s.ids.key(n)
	id, ok := strings.CutPrefix(key, "list:")
	if !ok {
		return userList{}, false
	}
	if l, ok := s.store.list(who(r).Profile.ID, id, nil); !ok || l.Collection != collection {
		return userList{}, false
	}
	if change == nil {
		return s.store.list(who(r).Profile.ID, id, nil)
	}
	return s.store.list(who(r).Profile.ID, id, change)
}

func entries(l userList) []string {
	out := make([]string, len(l.Items))
	for i, e := range l.Items {
		out[i] = e.Item
	}
	return out
}

func (s *Server) playlistNode(r *http.Request, l userList) *node {
	key := s.listKey(l)
	items := s.items(r, entries(l))
	n := &node{xml: "Playlist", json: "Metadata"}
	length, thumb := int64(0), ""
	for _, it := range items {
		length += millis(it.RunTimeTicks)
		if thumb == "" {
			thumb = s.metadata(it, view{}).str("thumb")
		}
	}
	return n.set("ratingKey", text(key)).set("key", "/playlists/"+text(key)+"/items").set("guid", "com.plexapp.agents.none://"+l.ID).set("type", "playlist").
		set("title", l.Title).set("summary", l.Summary).set("smart", false).set("playlistType", "video").opt("composite", thumb).opt("thumb", thumb).
		set("duration", length).set("leafCount", len(items)).set("addedAt", l.Added).set("updatedAt", l.Updated)
}

func (s *Server) handlePlaylists(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.createPlaylist(w, r)
		return
	}
	c := container()
	var lists []userList
	if kind := param(r, "playlistType"); (kind == "" || slices.Contains(strings.Split(kind, ","), "video")) && param(r, "smart") != "1" {
		lists = s.store.lists(who(r).Profile.ID, false)
	}
	arrangeLists(lists, param(r, "sort"))
	start, size := paging(r)
	total := len(lists)
	for _, l := range cut(lists, start, size) {
		c.add(s.playlistNode(r, l))
	}
	s.pageInfo(w, r, c, total, start)
	reply(w, r, c)
}

// arrangeLists sorts playlists by title, or by a date: lastViewedAt is when
// the list was last changed, as its plays are not kept.
func arrangeLists(lists []userList, order string) {
	by, dir, _ := strings.Cut(order, ":")
	date := map[string]func(userList) int64{
		"lastViewedAt": func(l userList) int64 { return l.Updated },
		"updatedAt":    func(l userList) int64 { return l.Updated },
		"addedAt":      func(l userList) int64 { return l.Added },
	}[by]
	if date == nil {
		slices.SortStableFunc(lists, func(a, b userList) int { return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)) })
		return
	}
	slices.SortStableFunc(lists, func(a, b userList) int {
		if dir == "asc" {
			return cmp.Compare(date(a), date(b))
		}
		return cmp.Compare(date(b), date(a))
	})
}

func (s *Server) createPlaylist(w http.ResponseWriter, r *http.Request) {
	title := strings.TrimSpace(param(r, "title"))
	if title == "" || flag(r, "smart") {
		fail(w, http.StatusBadRequest)
		return
	}
	var items []string
	if id, _ := strconv.ParseInt(param(r, "playQueueID"), 10, 64); id != 0 {
		if q := s.queues.get(who(r).Profile.ID, id); q != nil {
			items = entries(userList{Items: q.snapshot().items})
		}
	} else {
		items = s.playable(r, s.uriItems(r, param(r, "uri")))
	}
	l := s.store.createList(userList{Profile: who(r).Profile.ID, Title: title}, items)
	reply(w, r, container().add(s.playlistNode(r, l)))
}

func (s *Server) handlePlaylist(w http.ResponseWriter, r *http.Request) {
	l, ok := s.storedList(r, false, nil)
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		s.store.deleteList(l.Profile, l.ID)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPut:
		s.storedList(r, false, func(l *userList) { rename(r, l) })
		done(w)
	default:
		reply(w, r, container().add(s.playlistNode(r, l)))
	}
}

func rename(r *http.Request, l *userList) {
	q := r.URL.Query()
	for _, name := range []string{"title", "title.value"} {
		if v := strings.TrimSpace(q.Get(name)); v != "" {
			l.Title = v
		}
	}
	for _, name := range []string{"summary", "summary.value"} {
		if q.Has(name) {
			l.Summary = q.Get(name)
		}
	}
}

func (s *Server) handlePlaylistItems(w http.ResponseWriter, r *http.Request) {
	l, ok := s.storedList(r, false, nil)
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPut, http.MethodPost:
		items := s.playable(r, s.uriItems(r, param(r, "uri")))
		l, _ = s.storedList(r, false, func(l *userList) { l.add(items...) })
		reply(w, r, container().set("leafCountAdded", len(items)).set("leafCountRequested", len(items)).add(s.playlistNode(r, l)))
		return
	case http.MethodDelete:
		l, _ = s.storedList(r, false, func(l *userList) { l.Items = nil })
		reply(w, r, container().add(s.playlistNode(r, l)))
		return
	}
	c := container().set("leafCount", len(l.Items)).set("playlistType", "video").set("ratingKey", text(s.listKey(l))).set("smart", false).set("title", l.Title)
	start, size := paging(r)
	all := s.sections(r)
	shown := cut(l.Items, start, size)
	known := map[string]dto.BaseItemDto{}
	for _, it := range s.items(r, entries(userList{Items: shown})) {
		known[it.ID] = it
	}
	for _, e := range shown {
		if it, ok := known[e.Item]; ok {
			c.add(s.metadata(it, view{section: s.sectionOf(r, all, it), req: r}).set("playlistItemID", e.N))
		}
	}
	s.pageInfo(w, r, c, len(l.Items), start)
	reply(w, r, c)
}

// handlePlaylistItem removes or moves one entry.
func (s *Server) handlePlaylistItem(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.ParseInt(pathVar(r, "item"), 10, 64)
	after, _ := strconv.ParseInt(param(r, "after"), 10, 64)
	l, ok := s.storedList(r, false, func(l *userList) {
		if r.Method == http.MethodDelete {
			l.Items = slices.DeleteFunc(l.Items, func(e listEntry) bool { return e.N == n })
		} else {
			l.Items = move(l.Items, n, after)
		}
	})
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	reply(w, r, container().add(s.playlistNode(r, l)))
}

// --- collections -------------------------------------------------------------
