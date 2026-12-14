package jellyfinbridge

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/models"
)

func (s *Server) handleSyncPlayGroup(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	want := compactID(pathVar(r, "id"))
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if m := sp.member(p); m != nil && m.groupID == want {
		var room *models.WatchRoom
		if m.roomID != "" {
			room, _ = s.deps.WatchRooms.Get(r.Context(), m.roomID, p.Profile.ID)
		}
		writeJSON(w, http.StatusOK, s.groupInfoFor(m, room))
		return
	}
	for _, room := range s.syncRooms(r.Context(), p) {
		if compactID(room.ID) == want {
			writeJSON(w, http.StatusOK, groupInfo{GroupID: want, GroupName: roomGroupName(&room), State: groupState(&room), Participants: joinedNames(&room), LastUpdatedAt: room.AnchorUpdatedAt.UTC()})
			return
		}
	}
	writeError(w, http.StatusNotFound, "Group not found")
}

func decodeSyncBody(r *http.Request, out any) {
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(out)
	}
}

func (s *Server) handleSyncPlayJoin(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	var in struct {
		GroupID string `json:"GroupId"`
	}
	decodeSyncBody(r, &in)
	groupID := compactID(in.GroupID)
	if !s.syncPlayEnabled(p) {
		writeError(w, http.StatusForbidden, "SyncPlay is not available")
		return
	}
	var target *models.WatchRoom
	for _, room := range s.syncRooms(r.Context(), p) {
		if compactID(room.ID) == groupID {
			target = &room
			break
		}
	}
	probe := &syncMember{p: p, groupID: groupID}
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if target == nil {
		s.pushGroup(probe, "GroupDoesNotExist", groupID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if old := sp.member(p); old != nil {
		if old.roomID == target.ID {
			// Joining again (a reconnect, maybe after signing in anew):
			// take the current session and membership, resend the group
			// and its queue.
			old.p, old.loaded, old.seekTries = p, false, 0
			room, err := s.deps.WatchRooms.Join(r.Context(), target.ID, p.Profile.ID, "jellyfin-"+p.Client.DeviceID, syncPlayCapabilities)
			if err != nil {
				s.leaveGroup(r.Context(), old, true)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			s.pushGroup(old, "GroupJoined", s.groupInfoFor(old, room))
			s.pushQueue(old, room)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.leaveGroup(r.Context(), old, true)
	}
	itemID, ok := s.roomItemID(r.Context(), p, target)
	if !ok {
		s.pushGroup(probe, "LibraryAccessDenied", groupID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	room, err := s.deps.WatchRooms.Join(r.Context(), target.ID, p.Profile.ID, "jellyfin-"+p.Client.DeviceID, syncPlayCapabilities)
	if err != nil {
		s.pushGroup(probe, "GroupDoesNotExist", groupID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m := &syncMember{p: p, groupID: groupID, roomID: room.ID, groupName: roomGroupName(room), itemID: itemID,
		playlist: deriveID("syncplay-entry", room.ID), creator: room.CreatorProfileID == p.Profile.ID, createdHere: roomFromJellyfin(room, p.Profile.ID), joinedAt: time.Now().UTC(), lastBeat: time.Now()}
	s.addMember(m, room)
	s.pushGroup(m, "GroupJoined", s.groupInfoFor(m, room))
	for _, other := range sp.roomMembers(room.ID) {
		if other != m {
			s.pushGroup(other, "UserJoined", p.Profile.Name)
		}
	}
	s.pushQueue(m, room)
	s.pushState(m, room, "Play")
	w.WriteHeader(http.StatusNoContent)
}

// handleSyncPlayNew starts a group whose room is created with its first
// queue (a room needs its title up front).
func (s *Server) handleSyncPlayNew(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	var in struct {
		GroupName string `json:"GroupName"`
	}
	decodeSyncBody(r, &in)
	if !s.syncPlayEnabled(p) {
		writeError(w, http.StatusForbidden, "SyncPlay is not available")
		return
	}
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if old := sp.member(p); old != nil {
		s.leaveGroup(r.Context(), old, true)
	}
	name := strings.TrimSpace(in.GroupName)
	if name == "" {
		name = p.Profile.Name
	}
	m := &syncMember{p: p, groupID: randomHex(16), groupName: name, creator: true, joinedAt: time.Now().UTC(), lastBeat: time.Now()}
	s.addMember(m, nil)
	info := s.groupInfoFor(m, nil)
	s.pushGroup(m, "GroupJoined", info)
	writeJSON(w, http.StatusOK, info)
}

// handleSyncPlaySetNewQueue creates the room for a new group from the item
// being played; a room's title is fixed afterwards.
func (s *Server) handleSyncPlaySetNewQueue(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	var in struct {
		PlayingQueue        []string `json:"PlayingQueue"`
		PlayingItemPosition int      `json:"PlayingItemPosition"`
		StartPositionTicks  int64    `json:"StartPositionTicks"`
	}
	decodeSyncBody(r, &in)
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	m := sp.member(p)
	if m == nil {
		s.pushGroup(&syncMember{p: p}, "NotInGroup", "")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if m.roomID != "" || len(in.PlayingQueue) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	idx := in.PlayingItemPosition
	if idx < 0 || idx >= len(in.PlayingQueue) {
		idx = 0
	}
	create, ok := s.roomCreateFor(r.Context(), p, in.PlayingQueue[idx])
	if !ok {
		s.pushGroup(m, "LibraryAccessDenied", m.groupID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// A group made in Jellyfin is open to the creator's household; other
	// households are invited from the mediastorm app.
	for _, profile := range s.deps.Users.ListAll() {
		// Kids profiles are not invited: the title was not chosen for them.
		if profile.ID != p.Profile.ID && profile.AccountID == p.Profile.AccountID && !profile.IsKidsProfile {
			create.InviteeProfileIDs = append(create.InviteeProfileIDs, profile.ID)
		}
	}
	create.ClientID, create.Capabilities = "jellyfin-"+p.Client.DeviceID, syncPlayCapabilities
	room, err := s.deps.WatchRooms.Create(r.Context(), p.Session.AccountID, p.Profile.ID, create)
	if err != nil {
		log.Printf("[jellyfin-bridge] syncplay: creating room: %v", err)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Playing a queue starts the room (as in Jellyfin): it waits for its
	// members to load, and the creator's Ready releases it.
	if updated, err := s.deps.WatchRooms.UpdateState(r.Context(), room.ID, p.Profile.ID, models.WatchRoomStateUpdate{Status: models.WatchRoomStatusPlaying, Position: ticksToSeconds(in.StartPositionTicks)}); err == nil {
		room = updated
	}
	sp.mu.Lock()
	m.roomID, m.itemID, m.playlist, m.createdHere = room.ID, in.PlayingQueue[idx], deriveID("syncplay-entry", room.ID), true
	sp.mu.Unlock()
	s.addMember(m, room)
	s.pushQueue(m, room)
	s.pushState(m, room, "Play")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSyncPlayLeave(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if m := sp.member(p); m != nil {
		s.leaveGroup(r.Context(), m, true)
	} else {
		s.pushGroup(&syncMember{p: p}, "NotInGroup", "")
	}
	w.WriteHeader(http.StatusNoContent)
}

// memberRoom is the session's member entry and current room (the caller
// holds sp.op).
func (s *Server) memberRoom(w http.ResponseWriter, r *http.Request) (*syncMember, *models.WatchRoom, bool) {
	p := principalFrom(r)
	m := s.syncPlayState().member(p)
	if m == nil || m.roomID == "" {
		if m == nil {
			s.pushGroup(&syncMember{p: p}, "NotInGroup", "")
		}
		w.WriteHeader(http.StatusNoContent)
		return nil, nil, false
	}
	room, err := s.deps.WatchRooms.Get(r.Context(), m.roomID, p.Profile.ID)
	if err != nil && !strings.Contains(err.Error(), "not found") {
		// Transient (database, cancelled request): the member stays.
		writeError(w, http.StatusServiceUnavailable, "Group unavailable, try again")
		return nil, nil, false
	}
	if err != nil || room.Status == models.WatchRoomStatusEnded {
		s.syncPlayState().dropMember(m)
		s.pushGroup(m, "GroupLeft", m.groupID)
		w.WriteHeader(http.StatusNoContent)
		return nil, nil, false
	}
	return m, room, true
}

// updateRoom applies a playback change and pushes the result to everyone;
// a revision conflict (someone else changed it first) pushes that instead.
func (s *Server) updateRoom(ctx context.Context, m *syncMember, room *models.WatchRoom, status string, position float64, reason string, seek bool) {
	rev := room.Revision
	update := models.WatchRoomStateUpdate{Status: status, Position: position, ExpectedRevision: &rev}
	updated, err := s.deps.WatchRooms.UpdateState(ctx, room.ID, m.p.Profile.ID, update)
	if notMember(err) && s.rejoin(ctx, m) == nil {
		updated, err = s.deps.WatchRooms.UpdateState(ctx, room.ID, m.p.Profile.ID, update)
	}
	if err != nil {
		if fresh, gerr := s.deps.WatchRooms.Get(ctx, room.ID, m.p.Profile.ID); gerr == nil {
			s.broadcastRoom(fresh, reason, false)
		}
		return
	}
	if updated.WaitingForReady {
		updated = s.readyLoadedMembers(ctx, updated)
	}
	s.broadcastRoom(updated, reason, seek)
}

// readyLoadedMembers reports every bridge session that has its playback
// loaded as ready when a room starts, so the room waits only for those still
// loading (the mediastorm apps report their own).
func (s *Server) readyLoadedMembers(ctx context.Context, room *models.WatchRoom) *models.WatchRoom {
	for _, other := range s.syncPlayState().roomMembers(room.ID) {
		if other.loaded && !other.buffering {
			if r, err := s.deps.WatchRooms.SetReady(ctx, room.ID, other.p.Profile.ID, true); err == nil {
				room = r
			}
		}
	}
	return room
}

func (s *Server) handleSyncPlayPause(w http.ResponseWriter, r *http.Request) {
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if m, room, ok := s.memberRoom(w, r); ok {
		s.updateRoom(r.Context(), m, room, models.WatchRoomStatusPaused, roomPosition(room, time.Now()), "Pause", false)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleSyncPlayUnpause(w http.ResponseWriter, r *http.Request) {
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if m, room, ok := s.memberRoom(w, r); ok {
		if room.Status == models.WatchRoomStatusLobby && !m.creator {
			// The host starts a room; until then this session holds.
			s.pushCommand(m, room)
		} else {
			s.updateRoom(r.Context(), m, room, models.WatchRoomStatusPlaying, roomPosition(room, time.Now()), "Unpause", false)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleSyncPlaySeek(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PositionTicks int64 `json:"PositionTicks"`
	}
	decodeSyncBody(r, &in)
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if m, room, ok := s.memberRoom(w, r); ok {
		status := models.WatchRoomStatusPaused
		if room.Status == models.WatchRoomStatusPlaying {
			status = models.WatchRoomStatusPlaying
		}
		if room.Status == models.WatchRoomStatusLobby {
			// A seek does not start a room still in its lobby (that would
			// skip waiting for everyone to load).
			s.pushCommand(m, room)
		} else {
			s.updateRoom(r.Context(), m, room, status, ticksToSeconds(in.PositionTicks), "Seek", true)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleSyncPlayStop stops this session's playback only: the room keeps
// playing for the others.
func (s *Server) handleSyncPlayStop(w http.ResponseWriter, r *http.Request) {
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if m, _, ok := s.memberRoom(w, r); ok {
		now := time.Now().UTC()
		m.loaded = false
		s.sockets.sendToDevice(m.p.Profile.ID, m.p.Client.DeviceID, m.p.Session.Token, "SyncPlayCommand", syncCommand{GroupID: m.groupID, PlaylistItemID: m.playlist, When: now, Command: "Stop", EmittedAt: now})
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleSyncPlayBuffering(w http.ResponseWriter, r *http.Request) {
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	if m, room, ok := s.memberRoom(w, r); ok {
		m.buffering = true
		m.lastBeat = time.Now()
		s.heartbeat(r.Context(), m, room, true)
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleSyncPlayReady: the session has its playback loaded (or finished
// seeking or buffering). A creator's ready starts a room still in its lobby;
// a room waiting for everyone gets this member's ready; then the session
// gets the room's current command.
func (s *Server) handleSyncPlayReady(w http.ResponseWriter, r *http.Request) {
	var in struct {
		When          *time.Time `json:"When"`
		PositionTicks int64      `json:"PositionTicks"`
		IsPlaying     bool       `json:"IsPlaying"`
	}
	decodeSyncBody(r, &in)
	sp := s.syncPlayState()
	sp.op.Lock()
	defer sp.op.Unlock()
	m, room, ok := s.memberRoom(w, r)
	if !ok {
		return
	}
	// Where the member is now: its report, moved on if it was playing.
	clientPos := ticksToSeconds(in.PositionTicks)
	if in.IsPlaying && in.When != nil {
		if d := time.Since(*in.When).Seconds(); d > 0 && d < 10 {
			clientPos += d
		}
	}
	m.loaded, m.buffering, m.lastBeat = true, false, time.Now()
	ctx := r.Context()
	s.heartbeat(ctx, m, room, false)
	switch {
	case room.Status == models.WatchRoomStatusLobby && m.creator:
		s.updateRoom(ctx, m, room, models.WatchRoomStatusPlaying, roomPosition(room, time.Now()), "Ready", false)
	case room.WaitingForReady:
		if updated, err := s.deps.WatchRooms.SetReady(ctx, room.ID, m.p.Profile.ID, true); err == nil {
			if !updated.WaitingForReady {
				s.broadcastRoom(updated, "Ready", false)
			} else {
				s.pushCommand(m, updated)
			}
		}
	default:
		s.alignMember(m, room, clientPos, in.IsPlaying)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSyncPlayIgnored accepts requests a single-title room has no use for
// (queue editing, next/previous, repeat, shuffle, ping, ignore-wait).
func (s *Server) handleSyncPlayIgnored(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}
