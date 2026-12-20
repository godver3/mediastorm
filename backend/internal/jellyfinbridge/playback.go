package jellyfinbridge

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/localmedia"
	"novastream/services/playback"
)

// playSession ties a Jellyfin PlaySessionId to a resolved mediastorm stream.
type playSession struct {
	ID            string
	MediaSourceID string
	ItemID        string
	ProfileID     string
	DeviceID      string // client device; play sessions are never shared across devices
	Ref           itemRef
	Live          bool
	ReleaseKey    string // a release the user picked as version ("" = automatic)
	PresetID      string // a quality preset the user picked as version ("" = the profile's)
	// localFile is the file of a local title that plays (one of its
	// versions); alsoHeldMarked: the later episodes it holds were marked
	// watched.
	localFile      string
	alsoHeldMarked bool
	// rankGen is mediastorm's ranking generation the stream was chosen
	// under; after a ranking settings or preset change it is not reused.
	rankGen uint64

	mu                sync.Mutex
	createMu          sync.Mutex // serializes HLS session creation for this play session
	prequeueID        string
	status            *playback.PrequeueStatusResponse
	liveURL           string
	live              *liveChannel
	owner             *principal                      // principal that created the session; authorizes token-less media requests
	hls               map[string]string               // option key -> mediastorm HLS session ID
	hlsFiles          map[string]string               // HLS session ID -> playlist file (stream/master)
	hlsOwners         map[string]bool                 // HLS session IDs created for this play session
	subtitleFiles     map[int]localmedia.SubtitleFile // by stream index
	lastSeen          time.Time
	created           time.Time
	duration          float64
	currentHLS        string                // HLS session the client was last handed
	probe             *mediaProbe           // technical details of the resolved stream
	segments          []dto.MediaSegmentDto // resolved skip segments
	thumbnailsStarted bool
	caps              *hlsClientCaps // what the client plays inside HLS (DeviceProfile)
	copyFailed        bool           // a stream copy failed or was refused: transcode
	swapping          bool           // looking for a release to replace an uncopyable one
	swaps             int            // releases replaced because they could not be copied
	segmentsDone      bool
	state             *playState // last playback report; nil until playback starts
	reissued          time.Time  // last time PlaybackInfo handed this session out again
	// reissueStop is the first stop of the encodings since the last
	// reissue; reissueSpared: a second stop spared the HLS sessions started
	// after it (once: a later stop is a stop).
	reissueStop   time.Time
	reissueSpared bool
	// audioPick and subtitlePick tell the viewer's picks from the defaults
	// PlaybackInfo handed out; only picks are remembered per series.
	audioPick    pickState
	subtitlePick pickState
	// profile is the DeviceProfile the session was last handed out with: the
	// copy restrictions are worked out from it when an HLS stream starts.
	profile json.RawMessage

	// Release switching (migrate.go): when each HLS session was created, the
	// running direct streams (cut when switching), and the segment stalls
	// seen.
	hlsCreated  map[string]time.Time
	direct      map[int]context.CancelFunc
	directSeq   int
	directAt    time.Time // a direct stream started or ended
	stalls      []time.Time
	lastSegment int // last segment number requested + 1 (0: none yet)
	seekAt      time.Time
	healthyAt   time.Time // a segment served in time, or a report of a direct stream that moved on
}

// playState is the client's last playback report, for GET /Sessions.
type playState struct {
	PlayMethod    string
	MediaSourceID string
	PositionTicks *int64
	Paused        bool
	Muted         bool
	CanSeek       bool
	Audio         *int
	Subtitle      *int
	At            time.Time
}

type playSessions struct {
	mu   sync.Mutex
	byID map[string]*playSession
}

const playSessionTTL = 8 * time.Hour

func newPlaySessions() *playSessions { return &playSessions{byID: map[string]*playSession{}} }

func (ps *playSessions) add(sess *playSession) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	now := time.Now()
	for id, old := range ps.byID {
		old.mu.Lock()
		stale := now.Sub(old.lastSeen) > playSessionTTL
		old.mu.Unlock()
		if stale {
			delete(ps.byID, id)
		}
	}
	sess.mu.Lock() // a session handed out again may be in use already
	sess.created, sess.lastSeen = now, now
	sess.mu.Unlock()
	ps.byID[sess.ID] = sess
}

// contains reports whether the session is still known, without counting
// as a use of it.
func (ps *playSessions) contains(id string) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	_, ok := ps.byID[strings.ToLower(strings.TrimSpace(id))]
	return ok
}

func (ps *playSessions) get(id string) (*playSession, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	sess, ok := ps.byID[strings.ToLower(strings.TrimSpace(id))]
	if ok {
		sess.mu.Lock()
		sess.lastSeen = time.Now()
		sess.mu.Unlock()
	}
	return sess, ok
}

// byHLS finds the play session that owns a mediastorm HLS session.
func (ps *playSessions) byHLS(hlsID string) (*playSession, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, sess := range ps.byID {
		sess.mu.Lock()
		owned := sess.hlsOwners[hlsID]
		sess.mu.Unlock()
		if owned {
			return sess, true
		}
	}
	return nil, false
}

// latestForProfileItem returns the newest play session of a profile for an
// item, on any device.
func (ps *playSessions) latestForProfileItem(profileID, itemID string) (*playSession, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var best *playSession
	for _, sess := range ps.byID {
		if sess.ProfileID == profileID && sess.ItemID == itemID && (best == nil || sess.created.After(best.created)) {
			best = sess
		}
	}
	return best, best != nil
}

// latestForItem returns the newest play session for (profile, item, device),
// preferring one of mediaSourceID when it is set (Auto and the versions have
// their own sessions). Reports without PlaySessionId are matched this way:
// Plezy leaves the id out, and Jellyfin itself matches such reports by
// device and item.
func (ps *playSessions) latestForItem(profileID, itemID, deviceID, mediaSourceID string) (*playSession, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	mediaSourceID = normalizeID(mediaSourceID)
	var best *playSession
	bestMatches := false
	for _, sess := range ps.byID {
		if sess.ProfileID != profileID || sess.DeviceID != deviceID || sess.ItemID != itemID {
			continue
		}
		matches := mediaSourceID != "" && normalizeID(sess.MediaSourceID) == mediaSourceID
		switch {
		case best == nil, matches && !bestMatches, matches == bestMatches && sess.created.After(best.created):
			best, bestMatches = sess, matches
		}
	}
	return best, best != nil
}

func (ps *playSessions) remove(id string) (*playSession, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	sess, ok := ps.byID[id]
	delete(ps.byID, id)
	return sess, ok
}

func (ps *playSessions) closeAll(s *Server) {
	ps.mu.Lock()
	sessions := make([]*playSession, 0, len(ps.byID))
	for _, sess := range ps.byID {
		sessions = append(sessions, sess)
	}
	ps.byID = map[string]*playSession{}
	ps.mu.Unlock()
	for _, sess := range sessions {
		s.stopHLS(context.Background(), nil, sess)
	}
}

// --- PlaybackInfo --------------------------------------------------------

type playbackInfoRequest struct {
	UserID              string          `json:"UserId"`
	MaxStreamingBitrate *int64          `json:"MaxStreamingBitrate"`
	StartTimeTicks      *int64          `json:"StartTimeTicks"`
	AudioStreamIndex    *int            `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int            `json:"SubtitleStreamIndex"`
	MediaSourceID       string          `json:"MediaSourceId"`
	LiveStreamID        string          `json:"LiveStreamId"`
	EnableDirectPlay    *bool           `json:"EnableDirectPlay"`
	EnableDirectStream  *bool           `json:"EnableDirectStream"`
	EnableTranscoding   *bool           `json:"EnableTranscoding"`
	AllowVideoCopy      *bool           `json:"AllowVideoStreamCopy"`
	AllowAudioCopy      *bool           `json:"AllowAudioStreamCopy"`
	IsPlayback          *bool           `json:"IsPlayback"`
	DeviceProfile       json.RawMessage `json:"DeviceProfile"`
	// subtitleQuoted: SubtitleStreamIndex came as a string (jellyfin-web's
	// item details page sends its select value that way).
	subtitleQuoted bool
	// readOnly: an informational PlaybackInfo describes the session's source
	// without changing what the session learned (caps, picks, profile).
	readOnly bool
}

func (s *Server) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	var req playbackInfoRequest
	if r.Method == http.MethodPost && r.ContentLength != 0 {
		body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if len(body) > 0 {
			req = decodePlaybackInfoRequest(body)
		}
	}
	// Query-string variants (GET /Items/{id}/PlaybackInfo, older clients).
	if req.StartTimeTicks == nil {
		if v := queryValue(r, "StartTimeTicks"); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				req.StartTimeTicks = &n
			}
		}
	}
	if req.AudioStreamIndex == nil {
		if v := queryValue(r, "AudioStreamIndex"); v != "" {
			req.AudioStreamIndex = intPtr(parseIntDefault(v, -1))
		}
	}
	if req.SubtitleStreamIndex == nil {
		if v := queryValue(r, "SubtitleStreamIndex"); v != "" {
			req.SubtitleStreamIndex = intPtr(parseIntDefault(v, -1))
		}
	}
	if req.MediaSourceID == "" {
		req.MediaSourceID = queryValue(r, "MediaSourceId")
	}
	applyPlaybackInfoQuery(r, &req)
	if len(req.DeviceProfile) == 0 {
		req.DeviceProfile = s.capabilities.deviceProfile(capabilityKey(p))
	}

	itemID := normalizeID(pathVar(r, "id"))
	req.dropQuotedSubtitleOff()
	if req.informational() && s.informationalPlaybackInfo(w, r, p, itemID, req) {
		return
	}
	s.clearStopped(p.Profile.ID, itemID) // started again after a stop
	if v := requestedVersion(r); v != "" && req.MediaSourceID == "" {
		// PlaybackInfo for a version item: the release on its item.
		req.MediaSourceID = v
	}
	ref, ok := s.ids.get(itemID)
	if !ok || !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
		writeError(w, http.StatusNotFound, "Item not found")
		return
	}
	switch ref.Kind {
	case refMovie, refEpisode:
		s.vodPlaybackInfo(w, r, p, itemID, ref, req)
	case refLocal:
		s.localPlaybackInfo(w, r, p, itemID, ref, req)
	case refChannel, refProgram:
		s.livePlaybackInfo(w, r, p, itemID, ref)
	case refRecording:
		s.recordingPlaybackInfo(w, r, p, itemID, ref, req)
	default:
		writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{}, ErrorCode: "NoCompatibleStream"})
	}
}

func (s *Server) vodPlaybackInfo(w http.ResponseWriter, r *http.Request, p *principal, itemID string, ref itemRef, req playbackInfoRequest) {
	// A version picked in the client: a quality preset (the automatic
	// choice, ranked by that preset) or a specific release. Only a version ID
	// names one (Auto and the item itself do not).
	var preset presetChoice
	autoSourceID := s.mediaSourceID(p.Profile.ID, p.Client.DeviceID, itemID)
	requested := normalizeID(req.MediaSourceID)
	versionAsked := requested != "" && requested != normalizeID(itemID) && requested != normalizeID(autoSourceID)
	if versionAsked {
		// A preset version this device was offered is known; otherwise the
		// lookup decides, bounded: it may ask mediastorm.
		found := false
		if c, ok := s.presetVersion(itemID, requested); ok && s.presetMediaSourceID(p, itemID, c.ID) == requested {
			preset, found = c, true
		} else {
			ctx, cancel := context.WithTimeout(r.Context(), presetLookupWait)
			preset, found = s.presetByMediaSource(ctx, p, itemID, ref, req.MediaSourceID)
			cancel()
		}
		if !found {
			// The lookup failed (or timed out): a track switch on a preset
			// version keeps that version's session.
			if prev, ok := s.plays.latestForItem(p.Profile.ID, itemID, p.Client.DeviceID, req.MediaSourceID); ok && prev.PresetID != "" && normalizeID(prev.MediaSourceID) == requested {
				preset = presetChoice{ID: prev.PresetID}
			}
		}
	}
	var rel release
	isRelease := false
	switch {
	case preset.ID != "":
		autoSourceID = s.presetMediaSourceID(p, itemID, preset.ID)
	case versionAsked:
		// A release not (or no longer) known, such as "Find releases…",
		// plays the automatic version.
		rel, isRelease = s.releaseByMediaSource(p, itemID, ref, req.MediaSourceID)
	case s.releaseVersionCount() > 0:
		// Playing is the only request that shows a user wants this item
		// (clients fetch items in bulk while browsing), so the release list
		// for the version picker is searched here and shown on later details
		// requests. A preset version does not search Auto's list.
		s.releasesFor(p, itemID, ref)
	}
	// The release playing broke and a replacement is ready: the client asks
	// again after the failure and gets the replacement (migrate.go). A
	// release picked as version stays that release.
	var sess *playSession
	var handoverWait time.Duration
	if !isRelease {
		s.failedStreamRetry(p, itemID, &req)
		sess, handoverWait = s.migrateOnPlaybackInfo(r.Context(), p, itemID, ref, autoSourceID, preset.ID, &req)
	}
	if s.sourceTroubleRetry(p, itemID) {
		req.ignoreCopyFallback()
	}
	// Reuse a resolved stream for the same item (clients call PlaybackInfo
	// again when switching audio/subtitle tracks or after a seek).
	if prev, ok := s.plays.latestForItem(p.Profile.ID, itemID, p.Client.DeviceID, ""); sess == nil && ok && time.Since(prev.created) < 2*time.Hour && prev.ReleaseKey == rel.Key && prev.PresetID == preset.ID &&
		(prev.ReleaseKey != "" || prev.rankGen == s.rankingGeneration() || prev.playing()) {
		prev.mu.Lock()
		failed := prev.status != nil && prev.status.Status == playback.PrequeueStatusFailed
		prev.mu.Unlock()
		if !failed {
			sess = prev
			// The device may have signed in again since; media requests
			// without a token authenticate as the current owner.
			sess.mu.Lock()
			sess.owner = p
			sess.reissued, sess.reissueStop, sess.reissueSpared = time.Now(), time.Time{}, false
			sess.mu.Unlock()
		}
	}
	if sess == nil && isRelease {
		sess = &playSession{
			ID:            randomHex(16),
			MediaSourceID: s.releaseMediaSourceID(p, itemID, rel.Key),
			ItemID:        itemID,
			ProfileID:     p.Profile.ID,
			DeviceID:      p.Client.DeviceID,
			Ref:           ref,
			ReleaseKey:    rel.Key,
			status:        &playback.PrequeueStatusResponse{Status: playback.PrequeueStatusQueued},
			owner:         p,
			hls:           map[string]string{},
			hlsFiles:      map[string]string{},
			hlsOwners:     map[string]bool{},
		}
		s.plays.add(sess)
		titleID := ""
		if pr, err := s.prequeueRequest(r.Context(), p, ref); err == nil {
			titleID = pr.TitleID
		}
		go s.resolveRelease(p, sess, rel, titleID)
	}
	if sess == nil {
		if caps := s.autoCaps(p, itemID, capsFromProfile(req.DeviceProfile)); caps != nil {
			// Auto, avoiding video transcoding: the pick (prequeue, and if
			// needed further releases) runs on its own; PlaybackInfo waits
			// for it like for a prequeue.
			sess = &playSession{
				ID:            randomHex(16),
				MediaSourceID: autoSourceID,
				ItemID:        itemID,
				ProfileID:     p.Profile.ID,
				DeviceID:      p.Client.DeviceID,
				Ref:           ref,
				PresetID:      preset.ID,
				rankGen:       s.rankingGeneration(),
				status:        &playback.PrequeueStatusResponse{Status: playback.PrequeueStatusSearching},
				owner:         p,
				hls:           map[string]string{},
				hlsFiles:      map[string]string{},
				hlsOwners:     map[string]bool{},
			}
			s.plays.add(sess)
			go s.playAutoPick(p, sess, caps)
		}
	}
	if sess == nil {
		prequeueID, err := s.startPrequeue(r.Context(), p, ref, preset.ID)
		if err != nil {
			log.Printf("[jellyfin-bridge] prequeue for %s failed: %v", ref.Source, err)
			writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{}, ErrorCode: "NoCompatibleStream"})
			return
		}
		sess = &playSession{
			ID:            randomHex(16),
			MediaSourceID: autoSourceID,
			ItemID:        itemID,
			ProfileID:     p.Profile.ID,
			DeviceID:      p.Client.DeviceID,
			Ref:           ref,
			PresetID:      preset.ID,
			rankGen:       s.rankingGeneration(),
			prequeueID:    prequeueID,
			owner:         p,
			hls:           map[string]string{},
			hlsFiles:      map[string]string{},
			hlsOwners:     map[string]bool{},
		}
		s.plays.add(sess)
	}

	budget := time.Duration(s.settings().PlaybackInfoWaitSeconds) * time.Second
	wait := resolveWaitFor(p, budget)
	if wait < budget {
		// A client with a short timeout: waiting for a replacement counts too.
		wait = max(wait-handoverWait, 0)
	}
	status := s.awaitPrequeue(r.Context(), p, sess, wait)
	s.startThumbnails(p, sess, status)
	if status != nil && status.Status == playback.PrequeueStatusFailed {
		msg := status.Error
		if msg == "" {
			msg = "no playable release found"
		}
		log.Printf("[jellyfin-bridge] no stream for %s: %s", ref.Source, msg)
		s.plays.remove(sess.ID)
		writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{}, ErrorCode: "NoCompatibleStream"})
		return
	}

	source := s.vodMediaSource(r, p, sess, status, req)
	if strings.EqualFold(strings.TrimSpace(req.MediaSourceID), itemID) {
		// Clients match the answer to the version they asked for (Plezy
		// drops a source with another ID); the automatic version is the item.
		source.ID = itemID
	}
	log.Printf("[jellyfin-bridge] playback info %s (%s): asked source=%q audio=%s subtitle=%s -> session %s, source %s %q, release=%t preset=%q", itemID, p.Client.Client, req.MediaSourceID, intOrDash(req.AudioStreamIndex), intOrDash(req.SubtitleStreamIndex), sess.ID, source.ID, source.Name, sess.ReleaseKey != "", sess.PresetID)
	writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{source}, PlaySessionID: sess.ID})
}
