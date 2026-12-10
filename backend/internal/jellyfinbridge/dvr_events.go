package jellyfinbridge

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"novastream/models"
)

// Library events: Jellyfin tells clients over the socket when timers and
// series timers come and go (jellyfin-web's guide and timer lists update
// their recording marks from them) and when the library changes (Android
// TV reloads its home rows, jellyfin-web the lists of the folders named).
// mediastorm schedules, starts and ends recordings on its own, and the
// watchlist behind "My Movies" and "My Shows" changes in its own apps too,
// so the bridge reads both for each profile with an open socket and sends
// what changed: one loop for all of them, running only while there are any.

// libraryEventInterval is how often the watched profiles are read.
var libraryEventInterval = 30 * time.Second // var for tests

// libraryEventTimeout bounds one read of a profile.
const libraryEventTimeout = 30 * time.Second

// libraryEventReaders is how many profiles are read at once: one slow
// profile does not hold up the others.
const libraryEventReaders = 4

// libraryEventPatience is how long one pass waits for a socket that is slow
// to take its events (a series recording can schedule dozens of timers at
// once, more than a socket's queue holds) before dropping the rest.
const libraryEventPatience = 2 * time.Second

type libraryEvents struct {
	mu      sync.Mutex
	watches map[string]*eventWatch // by profile
	running bool
	stopped bool
	kick    chan struct{}
	stop    chan struct{}
	done    chan struct{} // closed when the running loop ends
	// ctx ends the reads under way when the loop is stopped.
	ctx    context.Context
	cancel context.CancelFunc
	nextID int
}

// eventWatch is a profile with open sockets: whom to read its state as (the
// sign-in of its newest open socket), and what the state was at the last
// read (nil before the first).
type eventWatch struct {
	sockets map[int]*principal
	last    *eventSnapshot
}

// principal is the sign-in to read the profile's state as.
func (w *eventWatch) principal() *principal {
	newest := -1
	for id := range w.sockets {
		newest = max(newest, id)
	}
	return w.sockets[newest]
}

type eventSnapshot struct {
	recs   map[string]recordingState // nil: not read (no DVR)
	rules  map[string]bool           // active rules
	titles map[string]titleInfo      // watchlist by item ID; nil: not read
}

type recordingState struct {
	scheduled bool
	playable  bool
	status    models.RecordingStatus
}

// watchEvents starts sending a profile's library events while a socket of
// it is open; the returned func ends that.
func (s *Server) watchEvents(p *principal) func() {
	if !s.dvrEnabled(p) && s.deps.Watchlist == nil {
		return func() {}
	}
	e := &s.livetv.events
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return func() {}
	}
	if e.watches == nil {
		e.watches, e.kick, e.stop = map[string]*eventWatch{}, make(chan struct{}, 1), make(chan struct{})
		e.ctx, e.cancel = context.WithCancel(context.Background())
	}
	w := e.watches[p.Profile.ID]
	if w == nil {
		w = &eventWatch{sockets: map[int]*principal{}}
		e.watches[p.Profile.ID] = w
	}
	e.nextID++
	id := e.nextID
	w.sockets[id] = p
	if !e.running {
		e.running, e.done = true, make(chan struct{})
		go s.libraryEventLoop(e.done)
	}
	select { // the first read is the baseline
	case e.kick <- struct{}{}:
	default:
	}
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(w.sockets, id)
		if len(w.sockets) == 0 && e.watches[p.Profile.ID] == w {
			delete(e.watches, p.Profile.ID)
		}
	}
}

// kickDVREvents reads the watched profiles now instead of at the next
// tick: after the bridge itself changed timers, the profile's other devices
// hear of it at once.
func (s *Server) kickDVREvents() {
	e := &s.livetv.events
	e.mu.Lock()
	kick := e.kick
	e.mu.Unlock()
	if kick != nil {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
}

func (s *Server) libraryEventLoop(done chan struct{}) {
	defer close(done)
	e := &s.livetv.events
	ticker := time.NewTicker(libraryEventInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-e.kick:
		case <-e.stop:
			return
		}
		e.mu.Lock()
		if len(e.watches) == 0 {
			e.running = false
			e.mu.Unlock()
			return
		}
		type watched struct {
			w *eventWatch
			p *principal
		}
		list := make([]watched, 0, len(e.watches))
		for _, w := range e.watches {
			list = append(list, watched{w, w.principal()})
		}
		ctx := e.ctx
		e.mu.Unlock()
		readers := make(chan struct{}, libraryEventReaders)
		var wg sync.WaitGroup
		for _, item := range list {
			readers <- struct{}{}
			wg.Add(1)
			go func() {
				defer func() { <-readers; wg.Done() }()
				s.pollEvents(ctx, item.w, item.p)
			}()
		}
		wg.Wait()
	}
}

// stopLibraryEvents ends the loop for good (server shutdown), cutting the
// reads under way short.
func (s *Server) stopLibraryEvents() {
	e := &s.livetv.events
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return
	}
	e.stopped = true
	if e.stop != nil {
		close(e.stop)
		e.cancel()
	}
	done, running := e.done, e.running
	e.mu.Unlock()
	if running {
		<-done
	}
}

// pollEvents reads a watched profile's recordings, rules and watchlist and
// sends what changed since the last read. A failed read changes nothing.
func (s *Server) pollEvents(parent context.Context, w *eventWatch, p *principal) {
	ctx, cancel := context.WithTimeout(parent, libraryEventTimeout)
	defer cancel()
	next := &eventSnapshot{rules: map[string]bool{}}
	byID := map[string]models.Recording{}
	var active []models.RecordingRule
	if s.dvrEnabled(p) {
		recs, ok := s.fetchRecordings(ctx, p)
		if !ok {
			return
		}
		rules, ok := s.fetchRules(ctx, p)
		if !ok && s.deps.Handlers.RecordingRules != nil {
			return
		}
		next.recs = map[string]recordingState{}
		for _, rec := range recs {
			next.recs[rec.ID] = recordingState{scheduled: scheduled(rec), playable: playable(rec), status: rec.Status}
			byID[rec.ID] = rec
		}
		for _, rule := range rules {
			if rule.Enabled {
				next.rules[rule.ID] = true
				active = append(active, rule)
			}
		}
	}
	if s.deps.Watchlist != nil {
		items, err := s.deps.Watchlist.List(p.Profile.ID)
		if err != nil {
			return
		}
		next.titles = map[string]titleInfo{}
		for _, wi := range items {
			t := titleFromWatchlist(wi)
			next.titles[deriveID(t.refKind(), t.source())] = t
		}
	}
	if ctx.Err() != nil {
		return // cut short: the read may be incomplete
	}
	e := &s.livetv.events
	e.mu.Lock()
	prev := w.last
	w.last = next
	e.mu.Unlock()
	if prev != nil {
		s.sendLibraryEvents(ctx, p, prev, next, byID, active)
	}
}

// timerEvent is Jellyfin's TimerEventInfo.
type timerEvent struct {
	ID        string `json:"Id"`
	ProgramID string `json:"ProgramId,omitempty"`
}

// libraryUpdate collects Jellyfin's LibraryUpdateInfo.
type libraryUpdate struct {
	added, removed, updated         []string
	addedTo, removedFrom, folders   []string
	addedViews, removedViews, views map[string]bool
}

// sendLibraryEvents sends what changed between two reads. The events that
// matter most go first: series timers, then the library change, then the
// single timers.
func (s *Server) sendLibraryEvents(ctx context.Context, p *principal, prev, next *eventSnapshot, recs map[string]models.Recording, rules []models.RecordingRule) {
	var series, timers [][]byte
	u := libraryUpdate{addedViews: map[string]bool{}, removedViews: map[string]bool{}, views: map[string]bool{}}
	if prev.recs != nil && next.recs != nil {
		for _, id := range sortedKeys(prev.recs) {
			before := prev.recs[id]
			now := next.recs[id] // zero when gone
			if before.scheduled && !now.scheduled {
				// Cancelled, finished or deleted: no longer a timer.
				timers = append(timers, socketMessage("TimerCancelled", timerEvent{ID: compactID(id)}))
			}
			if before.playable && !now.playable {
				u.removed = append(u.removed, deriveID(refRecording, id))
				u.removedViews[viewRecordings] = true
			}
		}
		for _, id := range sortedKeys(next.recs) {
			now, rec := next.recs[id], recs[id]
			before, had := prev.recs[id]
			if now.scheduled && !before.scheduled {
				timers = append(timers, socketMessage("TimerCreated", timerEvent{ID: compactID(id), ProgramID: s.timerFor(ctx, p, rec, rules).ProgramID}))
			}
			switch {
			case now.playable && !before.playable:
				u.added = append(u.added, s.recordingItem(ctx, p, rec).ID)
				u.addedViews[viewRecordings] = true
			case now.playable && had && before.status != now.status:
				u.updated = append(u.updated, s.recordingItem(ctx, p, rec).ID) // finished, or stopped
				u.views[viewRecordings] = true
			}
		}
		for _, id := range sortedKeys(prev.rules) {
			if !next.rules[id] {
				series = append(series, socketMessage("SeriesTimerCancelled", timerEvent{ID: compactID(id)}))
			}
		}
		for _, id := range sortedKeys(next.rules) {
			if !prev.rules[id] {
				series = append(series, socketMessage("SeriesTimerCreated", timerEvent{ID: compactID(id)}))
			}
		}
	}
	if prev.titles != nil && next.titles != nil {
		view := func(t titleInfo) string {
			if t.MediaType == "series" {
				return viewShows
			}
			return viewMovies
		}
		for _, id := range sortedKeys(next.titles) {
			if _, had := prev.titles[id]; !had {
				t := next.titles[id]
				u.added = append(u.added, s.ids.put(t.refKind(), t.source(), t.context()))
				u.addedViews[view(t)] = true
			}
		}
		for _, id := range sortedKeys(prev.titles) {
			if _, has := next.titles[id]; !has {
				u.removed = append(u.removed, id)
				u.removedViews[view(prev.titles[id])] = true
			}
		}
		if len(u.addedViews)+len(u.removedViews) > 0 {
			s.views.invalidate(p.Profile.ID) // the watchlist views are cached
		}
	}
	messages := series
	if len(u.added)+len(u.removed)+len(u.updated) > 0 {
		messages = append(messages, s.libraryChanged(p, u))
	}
	messages = append(messages, timers...)
	if len(messages) > 0 {
		s.sockets.deliver(p.Profile.ID, messages, libraryEventPatience)
	}
}

// libraryChanged is the LibraryChanged message for an update. Clients read
// every list, so none is null.
func (s *Server) libraryChanged(p *principal, u libraryUpdate) []byte {
	u.addedTo, u.removedFrom, u.folders = []string{}, []string{}, []string{}
	for _, def := range s.viewDefs(p.Profile) {
		in, out := u.addedViews[def.Key], u.removedViews[def.Key]
		if !in && !out && !u.views[def.Key] {
			continue
		}
		folder := s.viewItem(p.Profile, def).ID
		u.folders = append(u.folders, folder)
		if in {
			u.addedTo = append(u.addedTo, folder)
		}
		if out {
			u.removedFrom = append(u.removedFrom, folder)
		}
	}
	orEmpty := func(list []string) []string {
		if list == nil {
			return []string{}
		}
		return list
	}
	return socketMessage("LibraryChanged", map[string]any{
		"FoldersAddedTo": u.addedTo, "FoldersRemovedFrom": u.removedFrom, "CollectionFolders": u.folders,
		"ItemsAdded": orEmpty(u.added), "ItemsRemoved": orEmpty(u.removed), "ItemsUpdated": orEmpty(u.updated), "IsEmpty": false,
	})
}

// socketMessage is a Jellyfin socket message, as socketHub.broadcast sends.
func socketMessage(messageType string, data any) []byte {
	msg, _ := json.Marshal(map[string]any{"MessageType": messageType, "Data": data, "MessageId": randomHex(16)})
	return msg
}

// deliver sends messages, in order, to every socket of a profile. Unlike
// broadcast it waits, up to patience for the whole delivery, for a socket
// whose queue is full: the writer drains it within milliseconds unless the
// client has stopped reading.
func (h *socketHub) deliver(profileID string, messages [][]byte, patience time.Duration) {
	deadline := time.Now().Add(patience)
	h.mu.Lock() // held: remove closes a socket's queue under it
	defer h.mu.Unlock()
	for c := range h.clients {
		if c.profileID != profileID {
			continue
		}
		for _, msg := range messages {
			wait := time.Until(deadline)
			if wait <= 0 {
				c.send(0x1, msg)
				continue
			}
			timer := time.NewTimer(wait)
			select {
			case c.out <- socketFrame{0x1, msg}:
			case <-timer.C:
			}
			timer.Stop()
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
