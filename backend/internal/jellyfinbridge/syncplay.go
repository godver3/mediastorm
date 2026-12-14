package jellyfinbridge

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

// Jellyfin SyncPlay on top of mediastorm watch rooms, so Jellyfin clients and
// the mediastorm apps watch together in the same room.
//
// The watch room stays the single source of truth: Jellyfin requests (pause,
// unpause, seek, ready, buffering) become room updates, and room changes,
// whoever made them, become SyncPlay commands pushed over the Jellyfin
// WebSocket. A watcher reads each room with Jellyfin members once a second
// (the mediastorm apps poll at the same rate) and heartbeats those members
// so the room sees them as present.
//
// Differences from Jellyfin's own SyncPlay, by design:
//   - Groups are the profile's watch rooms (created by it or inviting it); a
//     group created from a Jellyfin client becomes a room open to the
//     creator's household, and more people are invited from the mediastorm app.
//   - A room plays one title or episode: queue editing, next/previous,
//     shuffle and repeat are accepted and ignored.
//   - A member who joins late catches up instead of pausing everyone, and a
//     buffering member does not hold the group (as in the mediastorm apps).
//   - Only the room's creator starts a room that is still in its lobby.

// WatchRoomService is the part of mediastorm's watch rooms the bridge uses.
type WatchRoomService interface {
	Create(ctx context.Context, actorAccountID, creatorID string, in models.WatchRoomCreate) (*models.WatchRoom, error)
	Invitations(ctx context.Context, profileID string) ([]models.WatchRoom, error)
	Get(ctx context.Context, roomID, profileID string) (*models.WatchRoom, error)
	Join(ctx context.Context, roomID, profileID, clientID string, capabilities models.WatchRoomClientCapabilities) (*models.WatchRoom, error)
	SetReady(ctx context.Context, roomID, profileID string, ready bool) (*models.WatchRoom, error)
	UpdateState(ctx context.Context, roomID, profileID string, update models.WatchRoomStateUpdate) (*models.WatchRoom, error)
	Heartbeat(ctx context.Context, roomID, profileID, clientID string, buffering bool) error
	Leave(ctx context.Context, roomID, profileID string) error
	End(ctx context.Context, roomID, profileID string) error
}

// syncPlayCapabilities is what a bridge member tells the room it can do: it
// plays natively and follows the shared state.
var syncPlayCapabilities = models.WatchRoomClientCapabilities{NativePlayback: true, StateSync: true, ProtocolVersion: 1}

const (
	syncPlayTick        = time.Second
	syncPlayHeartbeat   = 5 * time.Second
	syncPlayLead        = 400 * time.Millisecond // time clients get to act on a command
	syncPlaySocketGrace = 45 * time.Second       // a member without a socket this long leaves
	// syncPlaySeekLead is how far ahead of the room a catching-up member
	// seeks: it then holds until the room gets there (jellyfin-web only
	// corrects a position on its own when it is ahead).
	syncPlaySeekLead  = 3 * time.Second
	syncPlaySeekTries = 3               // catch-up seeks before a member just plays along
	syncPlayJump      = 1.5             // seconds a room may move unexpectedly before members seek
	syncPlayDrift     = 2.0             // seconds a playing member may be off before it is corrected
	syncPlayCooldown  = 5 * time.Second // after a command, a member settles before it is corrected again
	// syncPlayResolveWait bounds how long a joining member's queue waits
	// for its stream to resolve (it is sent anyway afterwards).
	syncPlayResolveWait = 60 * time.Second
	// syncPlayRetryAfter gives a member whose catch-up seeks ran out new
	// ones once it has been left alone this long.
	syncPlayRetryAfter = 30 * time.Second
	// syncPlayTickBudget bounds one watcher pass.
	syncPlayTickBudget = 10 * time.Second
)

// syncMember is one Jellyfin session (profile + device) in a group.
type syncMember struct {
	p *principal
	// groupID is the GroupId this session knows the group by: the room ID,
	// or for the creator of a group made in Jellyfin the ID it got before
	// the room existed.
	groupID   string
	roomID    string // "" until a group created in Jellyfin gets its queue
	groupName string
	itemID    string // the room's title or episode as a Jellyfin item
	playlist  string // PlaylistItemId of that single entry
	creator   bool
	// createdHere marks the creator of a room made from a Jellyfin group:
	// leaving ends that room, as in Jellyfin. A room made in the app keeps
	// running when its host leaves the Jellyfin group (the host may still
	// be watching in the app; the room's own sweep ends abandoned rooms).
	createdHere bool
	queueGen    int  // bumps with every queue sent, so a late one is dropped
	loaded      bool // reported Ready since joining: playback is loaded
	buffering   bool
	joinedAt    time.Time
	noSocket    time.Time // when the socket was first seen missing
	lastBeat    time.Time
	seekTries   int       // catch-up seeks since the member last played in step
	lastCmd     time.Time // when the last play/pause/seek command went to it
}

func memberKey(p *principal) string { return p.Profile.ID + "|" + p.Client.DeviceID }

// syncRoomView is what the watcher last told the members of a room.
type syncRoomView struct {
	revision int64
	names    map[string]bool
	// The room's last state as pushed: where it was at its anchor and
	// whether it was playing, to tell a seek from playback going on.
	playing bool
	pos     float64
	anchor  time.Time
}

// anchorPosition is the room's position at its anchor (rooms come back with
// the position at read time).
func anchorPosition(room *models.WatchRoom) float64 {
	if roomPlaying(room) {
		return room.Position - time.Since(room.AnchorUpdatedAt).Seconds()
	}
	return room.Position
}

func (v *syncRoomView) remember(room *models.WatchRoom) {
	v.revision, v.playing, v.pos, v.anchor = room.Revision, roomPlaying(room), anchorPosition(room), room.AnchorUpdatedAt
}

// jumped reports whether a playing room moved somewhere playback alone
// would not have taken it (a seek, or a resume at another position).
func (v *syncRoomView) jumped(room *models.WatchRoom) bool {
	if v == nil || !roomPlaying(room) {
		return false
	}
	expected := v.pos
	if v.playing {
		expected += room.AnchorUpdatedAt.Sub(v.anchor).Seconds()
	}
	d := anchorPosition(room) - expected
	return d > syncPlayJump || d < -syncPlayJump
}

type syncPlay struct {
	// op serialises everything that reads or changes members and pushes to
	// them (handlers, the watcher, late queues). SyncPlay traffic is small,
	// and one order of events keeps older room states from overtaking newer
	// ones. Waiting for streams happens outside it.
	op      sync.Mutex
	mu      sync.Mutex
	members map[string]*syncMember
	views   map[string]*syncRoomView
	started bool
	stop    chan struct{}
}

func (s *Server) syncPlayState() *syncPlay {
	s.syncOnce.Do(func() {
		s.sync = &syncPlay{members: map[string]*syncMember{}, views: map[string]*syncRoomView{}, stop: make(chan struct{})}
	})
	return s.sync
}

// syncPlayAccess is the user policy's SyncPlayAccess.
func (s *Server) syncPlayAccess(profile models.User) string {
	if s.deps.WatchRooms == nil || profile.IsKidsProfile {
		return "None"
	}
	return "CreateAndJoinGroups"
}

func (s *Server) syncPlayEnabled(p *principal) bool {
	return s.deps.WatchRooms != nil && p != nil && !p.Profile.IsKidsProfile
}

// --- DTOs ---------------------------------------------------------------------

type groupInfo struct {
	GroupID       string    `json:"GroupId"`
	GroupName     string    `json:"GroupName"`
	State         string    `json:"State"`
	Participants  []string  `json:"Participants"`
	LastUpdatedAt time.Time `json:"LastUpdatedAt"`
}

type groupUpdate struct {
	GroupID string `json:"GroupId"`
	Type    string `json:"Type"`
	Data    any    `json:"Data"`
}

type syncQueueItem struct {
	ItemID         string `json:"ItemId"`
	PlaylistItemID string `json:"PlaylistItemId"`
}

type playQueueUpdate struct {
	Reason             string          `json:"Reason"`
	LastUpdate         time.Time       `json:"LastUpdate"`
	Playlist           []syncQueueItem `json:"Playlist"`
	PlayingItemIndex   int             `json:"PlayingItemIndex"`
	StartPositionTicks int64           `json:"StartPositionTicks"`
	IsPlaying          bool            `json:"IsPlaying"`
	ShuffleMode        string          `json:"ShuffleMode"`
	RepeatMode         string          `json:"RepeatMode"`
}

type syncCommand struct {
	GroupID        string    `json:"GroupId"`
	PlaylistItemID string    `json:"PlaylistItemId"`
	When           time.Time `json:"When"`
	PositionTicks  int64     `json:"PositionTicks"`
	Command        string    `json:"Command"`
	EmittedAt      time.Time `json:"EmittedAt"`
}

// groupState maps a room's state to Jellyfin's group states.
func groupState(room *models.WatchRoom) string {
	switch {
	case room == nil || room.Status == models.WatchRoomStatusLobby:
		return "Idle"
	case room.Status == models.WatchRoomStatusPlaying && room.WaitingForReady:
		return "Waiting"
	case room.Status == models.WatchRoomStatusPlaying:
		return "Playing"
	}
	return "Paused"
}

func roomPlaying(room *models.WatchRoom) bool {
	return room.Status == models.WatchRoomStatusPlaying && !room.WaitingForReady
}

func joinedNames(room *models.WatchRoom) []string {
	names := []string{}
	for _, m := range room.Members {
		if m.Joined {
			names = append(names, firstNonEmpty(m.Name, "Guest"))
		}
	}
	return names
}

func (s *Server) groupInfoFor(m *syncMember, room *models.WatchRoom) groupInfo {
	info := groupInfo{GroupID: m.groupID, GroupName: m.groupName, State: groupState(room), Participants: []string{m.p.Profile.Name}, LastUpdatedAt: m.joinedAt}
	if room != nil {
		info.Participants = joinedNames(room)
	}
	return info
}

func roomGroupName(room *models.WatchRoom) string {
	if room.CreatorName == "" {
		return room.Title
	}
	return room.CreatorName + ": " + room.Title
}

// --- room ↔ item -------------------------------------------------------------

// roomItemID is the room's title or episode as a Jellyfin item ID, when the
// profile may see it.
func (s *Server) roomItemID(ctx context.Context, p *principal, room *models.WatchRoom) (string, bool) {
	param := func(k string) string { return strings.TrimSpace(room.Params[k]) }
	ext := map[string]string{}
	for k, name := range map[string]string{"tmdbId": "tmdb", "imdbId": "imdb", "tvdbId": "tvdb"} {
		if v := param(k); v != "" {
			ext[name] = v
		}
	}
	year, _ := strconv.Atoi(param("year"))
	u := s.newUserState(p.Profile.ID)
	switch strings.ToLower(room.MediaType) {
	case "movie":
		t := titleInfo{MediaType: "movie", ID: room.ItemID, Name: firstNonEmpty(param("title"), room.Title), Year: year, ExternalIDs: ext, Poster: room.PosterURL, Backdrop: room.BackdropURL}
		item := s.titleItem(u, t)
		ref, ok := s.ids.get(item.ID)
		return item.ID, ok && s.kidsAllowsRef(ctx, p.Profile, ref)
	case "episode", "series":
		season, _ := strconv.Atoi(param("seasonNumber"))
		episode, _ := strconv.Atoi(param("episodeNumber"))
		if episode <= 0 {
			return "", false
		}
		t := titleInfo{MediaType: "series", ID: room.ItemID, Name: firstNonEmpty(param("seriesTitle"), param("title"), room.Title), Year: year, ExternalIDs: ext, Poster: room.PosterURL, Backdrop: room.BackdropURL}
		series := s.seriesRefFrom(t)
		item := s.episodeItem(u, series, episodeInfo{Season: season, Episode: episode, Name: param("episodeName")})
		ref, ok := s.ids.get(item.ID)
		return item.ID, ok && s.kidsAllowsRef(ctx, p.Profile, ref)
	}
	return "", false
}

// roomCreateFor describes a Jellyfin movie or episode as a watch room, in the
// form the mediastorm apps create rooms (episodes by series ID plus season
// and episode).
func (s *Server) roomCreateFor(ctx context.Context, p *principal, itemID string) (models.WatchRoomCreate, bool) {
	ref, ok := s.ids.get(itemID)
	if !ok || !s.kidsAllowsRef(ctx, p.Profile, ref) {
		return models.WatchRoomCreate{}, false
	}
	// Marks rooms made from a Jellyfin group (see roomFromJellyfin).
	params := map[string]string{roomOriginParam: roomOriginJellyfin}
	setIDs := func(ext map[string]string) {
		for name, k := range map[string]string{"tmdb": "tmdbId", "imdb": "imdbId", "tvdb": "tvdbId"} {
			if v := ext[name]; v != "" {
				params[k] = v
			}
		}
	}
	switch ref.Kind {
	case refMovie:
		t := s.trustedTitle(ctx, "movie", ref.Source, titleFromRef(ref))
		params["mediaType"], params["title"], params["titleId"] = "movie", t.Name, ref.Source
		if t.Year > 0 {
			params["year"] = strconv.Itoa(t.Year)
		}
		setIDs(t.ExternalIDs)
		return models.WatchRoomCreate{Title: t.Name, MediaType: "movie", ItemID: ref.Source, PosterURL: t.Poster, BackdropURL: t.Backdrop, Params: params}, t.Name != ""
	case refEpisode:
		series := seriesInfoFromSeasonRef(ref)
		series.MediaType = "series"
		seriesID := series.source()
		name := firstNonEmpty(series.Name, ref.Ctx.SeriesName)
		params["mediaType"], params["title"], params["seriesTitle"], params["titleId"] = "episode", name, name, seriesID
		params["seasonNumber"], params["episodeNumber"] = strconv.Itoa(ref.Ctx.Season), strconv.Itoa(ref.Ctx.Episode)
		if ref.Ctx.Name != "" {
			params["episodeName"] = ref.Ctx.Name
		}
		setIDs(series.ExternalIDs)
		return models.WatchRoomCreate{Title: name, MediaType: "episode", ItemID: seriesID, PosterURL: firstNonEmpty(ref.Ctx.SeriesPoster, series.Poster), Params: params}, name != "" && ref.Ctx.Episode > 0
	}
	return models.WatchRoomCreate{}, false
}

// Rooms made from a Jellyfin group carry roomOriginParam, so their creator
// leaving the group ends them even after a restart or from another device.
const (
	roomOriginParam    = "createdBy"
	roomOriginJellyfin = "jellyfin"
)

func roomFromJellyfin(room *models.WatchRoom, profileID string) bool {
	return room != nil && room.CreatorProfileID == profileID && room.Params[roomOriginParam] == roomOriginJellyfin
}

// --- pushing to sessions -----------------------------------------------------

func (s *Server) pushGroup(m *syncMember, kind string, data any) {
	s.sockets.sendToDevice(m.p.Profile.ID, m.p.Client.DeviceID, m.p.Session.Token, "SyncPlayGroupUpdate", groupUpdate{GroupID: m.groupID, Type: kind, Data: data})
}

// pushQueue sends the room's single entry as a new playlist; the client
// loads it and reports Ready. jellyfin-web stops following the group when
// playback has not started 30 s after the queue arrives, and a cold start
// (search, pick, stream start) can take longer: the stream is resolved
// first, then the queue goes out with the room's position at that time.
//
// Called with sp.op held; the wait runs outside it.
func (s *Server) pushQueue(m *syncMember, room *models.WatchRoom) {
	m.queueGen++
	gen, roomID, itemID, p := m.queueGen, m.roomID, m.itemID, m.p
	ref, ok := s.ids.get(itemID)
	if !ok || (ref.Kind != refMovie && ref.Kind != refEpisode) || s.deps.Handlers.Prequeue == nil {
		s.sendQueue(m, room)
		return
	}
	sp := s.syncPlayState()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), syncPlayResolveWait+5*time.Second)
		defer cancel()
		if prequeueID, err := s.startPrequeue(ctx, p, ref, ""); err == nil {
			scratch := &playSession{ItemID: itemID, ProfileID: p.Profile.ID, prequeueID: prequeueID}
			s.awaitPrequeue(ctx, p, scratch, syncPlayResolveWait)
		}
		sp.op.Lock()
		defer sp.op.Unlock()
		// The session may have left, moved on or rejoined meanwhile: a late
		// queue would start the old title (jellyfin-web plays a queue even
		// outside a group).
		if sp.member(p) != m || m.queueGen != gen || m.roomID != roomID {
			return
		}
		if fresh, err := s.deps.WatchRooms.Get(ctx, roomID, p.Profile.ID); err == nil {
			room = fresh
		}
		if room == nil || room.Status == models.WatchRoomStatusEnded {
			return
		}
		s.sendQueue(m, room)
	}()
}

func (s *Server) sendQueue(m *syncMember, room *models.WatchRoom) {
	if room == nil {
		return
	}
	now := time.Now().UTC()
	s.pushGroup(m, "PlayQueue", playQueueUpdate{
		Reason: "NewPlaylist", LastUpdate: now, Playlist: []syncQueueItem{{ItemID: m.itemID, PlaylistItemID: m.playlist}},
		StartPositionTicks: secondsToTicks(roomPosition(room, now)), IsPlaying: roomPlaying(room),
		ShuffleMode: "Sorted", RepeatMode: "RepeatNone",
	})
}

// roomPosition is the room's position at a moment (rooms come back with
// the position at read time).
func roomPosition(room *models.WatchRoom, at time.Time) float64 {
	if room == nil {
		return 0
	}
	pos := room.Position
	if roomPlaying(room) {
		pos += at.Sub(time.Now()).Seconds()
		if room.Duration > 0 && pos > room.Duration {
			pos = room.Duration
		}
	}
	if pos < 0 {
		return 0
	}
	return pos
}

// pushCommand tells a loaded member what to do now: play from where the
// room will be shortly, or hold at its position.
func (s *Server) pushCommand(m *syncMember, room *models.WatchRoom) {
	if !m.loaded || room == nil || room.Status == models.WatchRoomStatusEnded {
		return
	}
	now := time.Now().UTC()
	cmd := syncCommand{GroupID: m.groupID, PlaylistItemID: m.playlist, EmittedAt: now}
	if roomPlaying(room) {
		cmd.Command, cmd.When = "Unpause", now.Add(syncPlayLead)
	} else {
		cmd.Command, cmd.When = "Pause", now
	}
	cmd.PositionTicks = secondsToTicks(roomPosition(room, cmd.When))
	m.lastCmd = now
	s.sockets.sendToDevice(m.p.Profile.ID, m.p.Client.DeviceID, m.p.Session.Token, "SyncPlayCommand", cmd)
}

// pushSeek sends a member slightly ahead of a playing room; it pauses there
// and reports Ready, and alignMember then starts it when the room arrives.
func (s *Server) pushSeek(m *syncMember, room *models.WatchRoom) {
	if !m.loaded {
		return
	}
	now := time.Now().UTC()
	// Each further try aims further ahead: a member that keeps arriving
	// late has a slow seek, and a bigger lead absorbs it.
	lead := syncPlaySeekLead * time.Duration(1+m.seekTries)
	m.seekTries++
	m.lastCmd = now
	cmd := syncCommand{GroupID: m.groupID, PlaylistItemID: m.playlist, When: now, Command: "Seek", EmittedAt: now,
		PositionTicks: secondsToTicks(roomPosition(room, now.Add(lead)))}
	s.sockets.sendToDevice(m.p.Profile.ID, m.p.Client.DeviceID, m.p.Session.Token, "SyncPlayCommand", cmd)
}
