package jellyfinbridge

import (
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"novastream/models"
)

// alignMember answers a member's Ready (it reports where it is): a member
// holding ahead of a playing room starts when the room reaches it, one
// behind seeks ahead first, one already in step is left alone.
func (s *Server) alignMember(m *syncMember, room *models.WatchRoom, clientPos float64, playing bool) {
	now := time.Now().UTC()
	if !roomPlaying(room) {
		if playing || math.Abs(clientPos-room.Position) > 0.5 {
			s.pushCommand(m, room)
		}
		return
	}
	diff := clientPos - roomPosition(room, now)
	if now.Sub(m.lastCmd) > syncPlayRetryAfter {
		// Catch-up seeks are limited per jump, not forever: a member left
		// behind after its tries gets new ones later.
		m.seekTries = 0
	}
	if playing {
		// jellyfin-web also reports Ready while it briefly plays during a
		// seek or after buffering: leave a playing member alone unless it
		// is clearly off and nothing was sent to it just now.
		switch {
		case math.Abs(diff) < 0.5:
			m.seekTries = 0
		case math.Abs(diff) > syncPlayDrift && now.Sub(m.lastCmd) > syncPlayCooldown && m.seekTries < syncPlaySeekTries:
			s.pushSeek(m, room)
		}
		return
	}
	switch {
	case diff > 0.15 && diff < 30:
		// Holding ahead of the room: start when the room gets there.
		m.lastCmd = now
		cmd := syncCommand{GroupID: m.groupID, PlaylistItemID: m.playlist, When: now.Add(time.Duration(diff * float64(time.Second))),
			PositionTicks: secondsToTicks(clientPos), Command: "Unpause", EmittedAt: now}
		s.sockets.sendToDevice(m.p.Profile.ID, m.p.Client.DeviceID, m.p.Session.Token, "SyncPlayCommand", cmd)
	case m.seekTries < syncPlaySeekTries:
		s.pushSeek(m, room)
	default:
		// Out of catch-up seeks: play along from where the room is.
		s.pushCommand(m, room)
	}
}

func (s *Server) pushState(m *syncMember, room *models.WatchRoom, reason string) {
	s.pushGroup(m, "StateUpdate", map[string]string{"State": groupState(room), "Reason": reason})
}

// roomMembers are the bridge sessions in a room.
func (sp *syncPlay) roomMembers(roomID string) []*syncMember {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	var out []*syncMember
	for _, m := range sp.members {
		if m.roomID == roomID {
			out = append(out, m)
		}
	}
	return out
}

// broadcastRoom pushes the room's state to all its bridge sessions: a seek
// (or a jump made elsewhere) as catch-up seeks, anything else as the
// matching play or pause command.
func (s *Server) broadcastRoom(room *models.WatchRoom, reason string, seek bool) {
	sp := s.syncPlayState()
	sp.mu.Lock()
	v := sp.views[room.ID]
	if v != nil && room.Revision < v.revision {
		// An older read than what members already got.
		sp.mu.Unlock()
		return
	}
	jump := roomPlaying(room) && (seek || v.jumped(room))
	if v != nil {
		v.remember(room)
	}
	sp.mu.Unlock()
	for _, m := range sp.roomMembers(room.ID) {
		s.pushState(m, room, reason)
		if jump {
			m.seekTries = 0
			s.pushSeek(m, room)
		} else {
			s.pushCommand(m, room)
		}
	}
}

// --- membership --------------------------------------------------------------

func (sp *syncPlay) member(p *principal) *syncMember {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.members[memberKey(p)]
}

func (s *Server) addMember(m *syncMember, room *models.WatchRoom) {
	sp := s.syncPlayState()
	sp.mu.Lock()
	sp.members[memberKey(m.p)] = m
	if room != nil {
		names := map[string]bool{}
		for _, n := range joinedNames(room) {
			names[n] = true
		}
		if v := sp.views[room.ID]; v == nil {
			v = &syncRoomView{names: names}
			v.remember(room)
			sp.views[room.ID] = v
		} else {
			// The joiner is announced by the join itself, not again by
			// the watcher.
			v.names = names
		}
	}
	start := !sp.started
	sp.started = true
	sp.mu.Unlock()
	if start {
		go s.syncWatch(sp)
	}
}

// dropMember forgets a session; the room's view goes with its last member.
func (sp *syncPlay) dropMember(m *syncMember) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.members[memberKey(m.p)] != m {
		return
	}
	delete(sp.members, memberKey(m.p))
	for _, other := range sp.members {
		if other.roomID == m.roomID {
			return
		}
	}
	delete(sp.views, m.roomID)
}

// leaveGroup takes a session out of its group. The room keeps going for the
// others; the creator of a room made from a Jellyfin group ends it. Room
// membership is per profile, so it is only given up when no other session
// of the profile uses it: neither another bridge session nor the mediastorm
// app (the membership's client is then the app's, not ours).
func (s *Server) leaveGroup(ctx context.Context, m *syncMember, notify bool) {
	sp := s.syncPlayState()
	sp.dropMember(m)
	if m.roomID != "" && !s.profileStillIn(m) {
		var err error
		switch {
		case m.createdHere && s.membershipIsOurs(ctx, m):
			// (not while the creator still watches it in the app)
			err = s.deps.WatchRooms.End(ctx, m.roomID, m.p.Profile.ID)
		case m.creator:
			// The host's membership cannot be given up; the room's sweep
			// ends it if the host does not come back.
		case s.membershipIsOurs(ctx, m):
			err = s.deps.WatchRooms.Leave(ctx, m.roomID, m.p.Profile.ID)
		}
		if err != nil {
			log.Printf("[jellyfin-bridge] syncplay: leaving room %s: %v", m.roomID, err)
		}
	}
	if notify {
		s.pushGroup(m, "GroupLeft", m.groupID)
	}
}

// membershipIsOurs reports whether the profile's room membership is the
// bridge's to give up: not held by a mediastorm app that is still there.
func (s *Server) membershipIsOurs(ctx context.Context, m *syncMember) bool {
	room, err := s.deps.WatchRooms.Get(ctx, m.roomID, m.p.Profile.ID)
	return err == nil && !appHoldsMembership(room, m.p.Profile.ID)
}

// notMember reports the watch room service's "has not joined" error (the
// profile's membership was given up elsewhere, e.g. by the app).
func notMember(err error) bool {
	return err != nil && strings.Contains(err.Error(), "has not joined")
}

// heartbeat keeps the profile present in the room. A membership the
// mediastorm app claimed (its client ID) keeps that ID: the bridge does not
// take it over, so leaving the Jellyfin group later leaves it to the app.
// A membership given up elsewhere while this session still follows the
// room is taken back.
func (s *Server) heartbeat(ctx context.Context, m *syncMember, room *models.WatchRoom, buffering bool) {
	if appHoldsMembership(room, m.p.Profile.ID) {
		// The app keeps it present itself; it lapses (and the bridge takes
		// over) once the app stops.
		return
	}
	if err := s.deps.WatchRooms.Heartbeat(ctx, room.ID, m.p.Profile.ID, "jellyfin-"+m.p.Client.DeviceID, buffering); notMember(err) {
		_ = s.rejoin(ctx, m)
	}
}

// appHoldsMembership reports whether the profile's membership belongs to a
// mediastorm app that is still present (it heartbeats with its own client
// ID). An app that quit without leaving stops counting once its presence
// lapses.
func appHoldsMembership(room *models.WatchRoom, profileID string) bool {
	if room == nil {
		return false
	}
	for _, member := range room.Members {
		if member.ProfileID == profileID {
			return member.Present && member.ClientID != "" && !strings.HasPrefix(member.ClientID, "jellyfin-")
		}
	}
	return false
}

// rejoin restores a session's room membership after it was given up
// elsewhere while the session still follows the room.
func (s *Server) rejoin(ctx context.Context, m *syncMember) error {
	_, err := s.deps.WatchRooms.Join(ctx, m.roomID, m.p.Profile.ID, "jellyfin-"+m.p.Client.DeviceID, syncPlayCapabilities)
	return err
}

// profileStillIn reports whether another session of the same profile is in
// the room: the room knows profiles, not sessions.
func (s *Server) profileStillIn(m *syncMember) bool {
	for _, other := range s.syncPlayState().roomMembers(m.roomID) {
		if other.p.Profile.ID == m.p.Profile.ID {
			return true
		}
	}
	return false
}

// --- watcher -----------------------------------------------------------------

func (s *Server) syncWatch(sp *syncPlay) {
	t := time.NewTicker(syncPlayTick)
	defer t.Stop()
	for {
		select {
		case <-sp.stop:
			return
		case <-t.C:
			s.syncTick(context.Background())
		}
	}
}

// syncTick follows every room with bridge members: heartbeats, membership
// changes, state changes made elsewhere, and rooms that ended.
func (s *Server) syncTick(ctx context.Context) {
	// Bounded: a stalled database must not hold every SyncPlay request.
	ctx, cancel := context.WithTimeout(ctx, syncPlayTickBudget)
	defer cancel()
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	sp.mu.Lock()
	all := make([]*syncMember, 0, len(sp.members))
	for _, m := range sp.members {
		all = append(all, m)
	}
	sp.mu.Unlock()
	now := time.Now()
	rooms := map[string][]*syncMember{}
	for _, m := range all {
		// A session whose socket is gone for good leaves, so the room stops
		// counting it as present.
		if s.sockets.has(m.p.Profile.ID, m.p.Client.DeviceID, m.p.Session.Token) {
			m.noSocket = time.Time{}
		} else if m.noSocket.IsZero() {
			m.noSocket = now
		} else if now.Sub(m.noSocket) > syncPlaySocketGrace {
			// Its own time budget: the tick's may be spent by now.
			leaveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.leaveGroup(leaveCtx, m, false)
			cancel()
			continue
		}
		if m.roomID != "" {
			rooms[m.roomID] = append(rooms[m.roomID], m)
		}
	}
	for roomID, live := range rooms {
		if len(live) == 0 {
			continue
		}
		// Read the room as each member profile: a profile that lost access
		// answers "not found" while the room still runs for the others, so
		// only that profile's sessions leave.
		var (
			room      *models.WatchRoom
			err       error
			transient bool
			lost      = map[string]bool{}
			seen      = map[string]bool{}
		)
		for _, m := range live {
			pid := m.p.Profile.ID
			if seen[pid] {
				continue
			}
			seen[pid] = true
			r, gerr := s.deps.WatchRooms.Get(ctx, roomID, pid)
			switch {
			case gerr == nil:
				room = r
			case strings.Contains(gerr.Error(), "not found"):
				lost[pid] = true
			default:
				transient = true
			}
			if transient {
				break
			}
		}
		if transient {
			continue // try again next tick
		}
		if room == nil {
			err = errors.New("watch room not found")
		}
		if err == nil && len(lost) > 0 {
			kept := live[:0:0]
			for _, m := range live {
				if lost[m.p.Profile.ID] {
					s.syncPlayState().dropMember(m)
					s.pushGroup(m, "GroupLeft", m.groupID)
					continue
				}
				kept = append(kept, m)
			}
			live = kept
		}
		if err == nil && room.Status != models.WatchRoomStatusEnded {
			for _, m := range live {
				if now.Sub(m.lastBeat) >= syncPlayHeartbeat {
					m.lastBeat = now
					s.heartbeat(ctx, m, room, m.buffering)
				}
			}
		}
		if err != nil || room.Status == models.WatchRoomStatusEnded {
			for _, m := range live {
				s.syncPlayState().dropMember(m)
				s.pushGroup(m, "GroupLeft", m.groupID)
			}
			continue
		}
		s.syncRoomChanges(ctx, room, live)
	}
}

func (s *Server) syncRoomChanges(ctx context.Context, room *models.WatchRoom, members []*syncMember) {
	sp := s.syncPlayState()
	sp.mu.Lock()
	v := sp.views[room.ID]
	if v == nil {
		// Its last member left since this tick started.
		sp.mu.Unlock()
		return
	}
	changed := room.Revision > v.revision
	current := map[string]bool{}
	for _, n := range joinedNames(room) {
		current[n] = true
	}
	var joined, left []string
	for n := range current {
		if !v.names[n] {
			joined = append(joined, n)
		}
	}
	for n := range v.names {
		if !current[n] {
			left = append(left, n)
		}
	}
	v.names = current
	sp.mu.Unlock()
	for _, m := range members {
		for _, n := range joined {
			s.pushGroup(m, "UserJoined", n)
		}
		for _, n := range left {
			s.pushGroup(m, "UserLeft", n)
		}
	}
	if changed && room.WaitingForReady {
		// Started elsewhere: sessions that have the title loaded are ready.
		room = s.readyLoadedMembers(ctx, room)
	}
	if changed {
		reason := "Pause"
		if roomPlaying(room) {
			reason = "Unpause"
		}
		s.broadcastRoom(room, reason, false)
	}
}

func (s *Server) stopSyncPlay() {
	sp := s.syncPlayState()
	sp.mu.Lock()
	defer sp.mu.Unlock()
	select {
	case <-sp.stop:
	default:
		close(sp.stop)
	}
}

// --- endpoints ---------------------------------------------------------------

func (s *Server) handleUtcTime(w http.ResponseWriter, _ *http.Request) {
	received := time.Now().UTC()
	writeJSON(w, http.StatusOK, map[string]string{
		"RequestReceptionTime":     received.Format(time.RFC3339Nano),
		"ResponseTransmissionTime": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// syncRooms are the rooms the profile can join, as Jellyfin groups.
func (s *Server) syncRooms(ctx context.Context, p *principal) []models.WatchRoom {
	if !s.syncPlayEnabled(p) {
		return nil
	}
	rooms, err := s.deps.WatchRooms.Invitations(ctx, p.Profile.ID)
	if err != nil {
		return nil
	}
	out := rooms[:0]
	for _, room := range rooms {
		if room.Status == models.WatchRoomStatusEnded {
			continue
		}
		if _, ok := s.roomItemID(ctx, p, &room); ok {
			out = append(out, room)
		}
	}
	return out
}

func (s *Server) handleSyncPlayList(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	groups := []groupInfo{}
	for _, room := range s.syncRooms(r.Context(), p) {
		groups = append(groups, groupInfo{GroupID: compactID(room.ID), GroupName: roomGroupName(&room), State: groupState(&room),
			Participants: joinedNames(&room), LastUpdatedAt: room.AnchorUpdatedAt.UTC()})
	}
	writeJSON(w, http.StatusOK, groups)
}
