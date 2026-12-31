package plexbridge

import (
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Grabs: the airings that are being recorded or will be.

var grabStatus = map[string]string{"New": "scheduled", "InProgress": "inprogress", "Completed": "complete", "Cancelled": "cancelled"}

func (s *Server) grabNode(r *http.Request, t timer) *node {
	id := grabID + text(s.timerNumber(t.ID))
	status := grabStatus[t.Status]
	if status == "" {
		status = "error"
	}
	n := el("MediaGrabOperation").set("mediaSubscriptionID", s.ruleOf(t)).set("mediaIndex", 0).set("id", id).set("key", "/media/grabbers/operations/"+id).
		set("grabberIdentifier", "tv.plex.grabbers.hdhomerun").set("grabberProtocol", "livetv").set("deviceID", dvrKey).set("status", status).set("provider", epgID)
	if status == "inprogress" && t.StartDate != nil && t.EndDate != nil {
		begin := t.StartDate.Add(-time.Duration(t.PrePaddingSeconds) * time.Second)
		length := t.EndDate.Add(time.Duration(t.PostPaddingSeconds) * time.Second).Sub(begin)
		n.set("percent", int(min(max(100*time.Since(begin)/max(length, 1), 0), 100)))
	}
	return n.add(s.programmeNode(r, airing(t)).one())
}

// handleScheduled lists what will be recorded.
func (s *Server) handleScheduled(w http.ResponseWriter, r *http.Request) {
	timers, err := s.timers(r, timersPath)
	if err != nil {
		failWith(w, err)
		return
	}
	c := container()
	for _, t := range timers {
		if grabStatus[t.Status] == "scheduled" {
			c.add(s.grabNode(r, t))
		}
	}
	reply(w, r, c)
}

// handleGrabs lists what is being recorded: programmes, and the channels of
// the live sessions.
func (s *Server) handleGrabs(w http.ResponseWriter, r *http.Request) {
	c := container()
	for _, l := range s.lives.of(who(r)) {
		c.add(s.operationNode(l))
	}
	timers, err := s.timers(r, timersPath)
	if err != nil { // watching goes on without them
		log.Printf("[plex-bridge] recordings: %v", err)
	}
	for _, t := range timers {
		if grabStatus[t.Status] == "inprogress" {
			c.add(s.grabNode(r, t))
		}
	}
	reply(w, r, c)
}

// handleGrab reads one grab or cancels it. What a running one has recorded
// stays in the library.
func (s *Server) handleGrab(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(pathVar(r, "id"), grabID) {
		s.handleOperations(w, r)
		return
	}
	timers, err := s.timers(r, timersPath)
	if err != nil {
		failWith(w, err)
		return
	}
	i := slices.IndexFunc(timers, func(t timer) bool { return grabID+text(s.timerNumber(t.ID)) == pathVar(r, "id") })
	if i < 0 {
		fail(w, http.StatusNotFound)
		return
	}
	if r.Method != http.MethodDelete {
		reply(w, r, container().add(s.grabNode(r, timers[i])))
		return
	}
	if err := s.core(r, http.MethodDelete, timersPath+"/"+timers[i].ID, nil, nil, nil); err != nil {
		failWith(w, err)
		return
	}
	done(w)
}
