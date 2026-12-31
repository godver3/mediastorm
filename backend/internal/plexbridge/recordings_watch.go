package plexbridge

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
)

// mediastorm starts and ends recordings by itself, so the library they are in
// changes without anybody asking. While an app of a profile listens for
// notifications, the bridge looks at the profile's recordings now and then
// and announces what came, ended or is gone.

// recordingInterval is how often the bridge looks.
var recordingInterval = 30 * time.Second // var for tests

// watched is a profile whose recordings are looked at.
type watched struct {
	apps   int
	caller jellyfinbridge.Caller // the newest app's; an older sign-in may have ended
	stop   context.CancelFunc
}

// watchKey: each server looks for its own apps, so that stopping one of a
// profile's servers does not silence the others.
type watchKey struct {
	server  *Server
	profile string
}

// watchRecordings begins it for the app of a request and returns what ends it.
func (s *Server) watchRecordings(r *http.Request) func() {
	e, key := s.events, watchKey{s, who(r).Profile.ID}
	e.mu.Lock()
	defer e.mu.Unlock()
	w := e.watches[key]
	if w == nil {
		ctx, stop := context.WithCancel(context.Background())
		w = &watched{stop: stop}
		if e.watches == nil {
			e.watches = map[watchKey]*watched{}
		}
		e.watches[key] = w
		go s.recordingLoop(ctx, w, r.RemoteAddr)
	}
	w.apps++
	w.caller = who(r)
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if w.apps--; w.apps == 0 {
			w.stop()
			delete(e.watches, key)
		}
	}
}

func (s *Server) recordingLoop(ctx context.Context, w *watched, from string) {
	tick := time.NewTicker(recordingInterval)
	defer tick.Stop()
	var last map[string]dto.BaseItemDto
	for {
		s.events.mu.Lock()
		caller := w.caller
		s.events.mu.Unlock()
		r := (&http.Request{Method: http.MethodGet, URL: &url.URL{}, Header: http.Header{}, RemoteAddr: from}).WithContext(context.WithValue(ctx, callerKey{}, visitor{Caller: caller}))
		if items, err := s.list(r, "/livetv/recordings", nil); err == nil {
			now := map[string]dto.BaseItemDto{}
			for _, it := range items {
				now[it.ID] = it
			}
			if last != nil {
				s.tellRecordings(r, last, now)
			}
			last = now
		}
		select {
		case <-ctx.Done():
			return
		case <-s.quit:
			return
		case <-tick.C:
		}
	}
}

func (s *Server) tellRecordings(r *http.Request, last, now map[string]dto.BaseItemDto) {
	section := ""
	tell := func(it dto.BaseItemDto, kind int) {
		if section == "" {
			for _, sec := range s.sections(r) {
				if sec.video {
					section = text(sec.num)
				}
			}
		}
		s.events.tell(s, who(r).Profile.ID, "timeline", "TimelineEntry", map[string]any{"identifier": libraryID, "sectionID": section,
			"itemID": text(s.ids.num(it.ID)), "type": kind, "title": it.Name, "state": 5, "updatedAt": time.Now().Unix()})
	}
	for id, it := range now {
		if before, ok := last[id]; !ok || before.Status != it.Status {
			tell(it, 1)
		}
	}
	for id, it := range last {
		if _, ok := now[id]; !ok {
			tell(it, -1) // apps take this type for "deleted"
		}
	}
}
