package plexbridge

import (
	"context"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// Play queues. An app makes one before it plays anything; the server keeps the
// order and the position in it.

type queue struct {
	id      int64
	profile string
	uri     string
	made    time.Time

	mu       sync.Mutex
	items    []listEntry
	original []listEntry // before shuffling
	next     int64
	selected int64
	version  int
}

type queueState struct {
	items    []listEntry
	selected int
	version  int
	shuffled bool
	last     int64 // number of the entry added last
}

func (q *queue) snapshot() queueState {
	q.mu.Lock()
	defer q.mu.Unlock()
	sel := slices.IndexFunc(q.items, func(e listEntry) bool { return e.N == q.selected })
	return queueState{slices.Clone(q.items), max(sel, 0), q.version, q.original != nil, q.next}
}

type queues struct {
	mu   sync.Mutex
	last int64
	m    map[int64]*queue
}

// maxQueues bounds the kept queues; the oldest goes first.
const maxQueues = 300

func newQueues() *queues {
	// Numbers go on after a restart, so that an app's old queue is missing
	// rather than someone else's.
	return &queues{last: time.Now().Unix() % 1_000_000_000, m: map[int64]*queue{}}
}

func (qs *queues) add(q *queue) {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	qs.last++
	q.id, q.made, q.version = qs.last, time.Now(), 1
	qs.m[q.id] = q
	if len(qs.m) > maxQueues {
		oldest := q.id
		for id := range qs.m {
			oldest = min(oldest, id)
		}
		delete(qs.m, oldest)
	}
}

func (qs *queues) get(profile string, id int64) *queue {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	if q := qs.m[id]; q != nil && q.profile == profile {
		return q
	}
	return nil
}

func (s *Server) handleNewQueue(w http.ResponseWriter, r *http.Request) {
	uri := param(r, "uri")
	if id := param(r, "playlistID"); id != "" {
		uri = "/playlists/" + id + "/items"
	}
	guids := s.uriItems(r, uri)
	start := ""
	if key := param(r, "key"); key != "" {
		start, _ = s.guid(key[strings.LastIndexByte(key, '/')+1:])
	}
	items := s.playable(r, guids)
	if start == "" && len(guids) == 1 {
		start = guids[0]
		switch it, err := s.item(r, start); {
		case err != nil:
		case it.Type == dto.KindEpisode && flag(r, "continuous"):
			items = s.following(r, it)
		case it.Type == dto.KindSeries || it.Type == dto.KindSeason:
			if next, ok := onDeck(s.episodes(r, it)); ok {
				start = next.ID
			}
		}
	}
	if len(items) == 0 {
		fail(w, http.StatusBadRequest)
		return
	}
	q := &queue{profile: who(r).Profile.ID, uri: uri}
	for _, it := range items {
		q.next++
		q.items = append(q.items, listEntry{q.next, it})
	}
	q.selected = q.items[max(slices.Index(items, start), 0)].N
	if flag(r, "shuffle") {
		q.shuffle(start == "")
	}
	s.queues.add(q)
	s.sendQueue(w, r, q, true)
}

// following is an episode with the rest of its season. A real server's
// continuous queue ends with the season; the Up Next hub leads on.
func (s *Server) following(r *http.Request, it dto.BaseItemDto) []string {
	out := []string{it.ID}
	if it.SeriesID == "" {
		return out
	}
	found := false
	for _, ep := range s.episodes(r, dto.BaseItemDto{ID: it.SeriesID, Type: dto.KindSeries}) {
		if found && deref(ep.ParentIndexNumber) == deref(it.ParentIndexNumber) {
			out = append(out, ep.ID)
		}
		found = found || ep.ID == it.ID
	}
	return out
}

func (q *queue) shuffle(anyFirst bool) {
	q.original = slices.Clone(q.items)
	rand.Shuffle(len(q.items), func(i, j int) { q.items[i], q.items[j] = q.items[j], q.items[i] })
	if anyFirst {
		q.selected = q.items[0].N
		return
	}
	q.items = move(q.items, q.selected, 0) // what plays stays, and comes first
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(pathVar(r, "id"), 10, 64)
	q := s.queues.get(who(r).Profile.ID, id)
	if q == nil {
		fail(w, http.StatusNotFound)
		return
	}
	n, _ := strconv.ParseInt(pathVar(r, "item"), 10, 64)
	var added []string
	if r.Method == http.MethodPut && pathVar(r, "what") == "" && pathVar(r, "item") == "" {
		uri := param(r, "uri")
		if list := param(r, "playlistID"); list != "" {
			uri = "/playlists/" + list + "/items"
		}
		added = s.playable(r, s.uriItems(r, uri))
	}
	after, _ := strconv.ParseInt(param(r, "after"), 10, 64)
	q.mu.Lock()
	switch {
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		q.version--
	case pathVar(r, "what") == "shuffle":
		if q.original == nil {
			q.shuffle(false)
		}
	case pathVar(r, "what") == "unshuffle":
		if q.original != nil {
			q.items, q.original = q.original, nil
		}
	case pathVar(r, "what") == "reset":
		if len(q.items) > 0 {
			q.selected = q.items[0].N
		}
	case pathVar(r, "item") != "" && r.Method == http.MethodDelete:
		gone := func(e listEntry) bool { return e.N == n }
		q.items = slices.DeleteFunc(q.items, gone)
		if q.original != nil {
			q.original = slices.DeleteFunc(q.original, gone)
		}
	case pathVar(r, "item") != "":
		q.items = move(q.items, n, after)
	case r.Method == http.MethodDelete:
		q.items, q.original = nil, nil
	default:
		var list []listEntry
		for _, it := range added {
			q.next++
			list = append(list, listEntry{q.next, it})
		}
		at := len(q.items)
		if flag(r, "next") {
			at = min(slices.IndexFunc(q.items, func(e listEntry) bool { return e.N == q.selected })+1, at)
		}
		q.items = slices.Insert(q.items, at, list...)
		if q.original != nil {
			q.original = append(q.original, list...)
		}
	}
	q.version++
	if center, _ := strconv.ParseInt(param(r, "center"), 10, 64); center != 0 && slices.ContainsFunc(q.items, func(e listEntry) bool { return e.N == center }) {
		q.selected = center
	}
	q.mu.Unlock()
	s.sendQueue(w, r, q, false)
}

// queueWait is how long a new queue waits for its first title to be found, so
// that the app learns the title's real streams and decides with them.
const queueWait = 40 * time.Second

func (s *Server) sendQueue(w http.ResponseWriter, r *http.Request, q *queue, fresh bool) {
	st := q.snapshot()
	window := min(max(intParam(r, "window", 50), 1), 2*len(st.items)+1)
	from := max(st.selected-window/2, 0)
	shown := st.items[from:min(from+window+window/2, len(st.items))]
	c := container().set("identifier", libraryID).set("playQueueID", q.id)
	c.set("playQueueLastAddedItemID", text(st.last))
	if len(st.items) > 0 {
		sel := st.items[st.selected]
		c.set("playQueueSelectedItemID", sel.N).set("playQueueSelectedItemOffset", st.selected).set("playQueueSelectedMetadataItemID", text(s.ids.num(sel.Item)))
	}
	c.set("playQueueShuffled", st.shuffled).set("playQueueSourceURI", q.uri).set("playQueueTotalCount", len(st.items)).set("playQueueVersion", st.version)
	all := s.sections(r)
	items := s.items(r, entries(userList{Items: shown}))
	byID := map[string]dto.BaseItemDto{}
	for _, it := range items {
		byID[it.ID] = it
	}
	for i, e := range shown {
		it, ok := byID[e.Item]
		if !ok {
			continue
		}
		v := view{section: s.sectionOf(r, all, it)}
		if from+i == st.selected {
			if full, err := s.item(r, it.ID); err == nil {
				it = full
			}
			if home, _ := s.home(r, it.ID); fresh && !home.File {
				ctx, cancel := context.WithTimeout(r.Context(), queueWait)
				_, _ = s.resolve(r.WithContext(ctx), it.ID, map[string]any{"IsPlayback": true})
				cancel()
			}
			v.rich, v.sources = true, s.sourcesOf(r, it)
		}
		n := s.metadata(it, v).set("playQueueItemID", e.N)
		if v.rich && flag(r, "includeMarkers") {
			n.add(s.markers(r, it.ID)...)
		}
		c.add(n)
	}
	reply(w, r, c)
}
