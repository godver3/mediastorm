package handlers

import (
	"bufio"
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Live timeshift backlog: a timeshift session normally lists only what it has played since the
// tune-in, because FFmpeg reads the channel from its live edge. Many channels are HLS with a DVR
// window of their own (public broadcasters keep hours of segments listed). For those, the session
// starts out listing the part of the source window its timeshift window covers, so a player can
// rewind to before the tune-in:
//
//   - at tune-in the source playlist is read once; its older segments (all but the newest
//     liveBacklogEdgeOverlap, which FFmpeg's HLS demuxer starts with) become the session's first
//     media sequences, segment0.ts … segment(B-1).ts, listed with the source's durations and
//     discontinuities;
//   - FFmpeg writes the live part from segment B on (-start_number B, discont_start), so the
//     stitched playlist has one discontinuity where the backlog meets the live encode;
//   - a backlog segment is made only when a player asks for it (and a few ahead): the source's
//     video segment, and its audio rendition's segment of the same media sequence when audio comes
//     separately, are muxed into one MPEG-TS segment with the source timestamps (-copyts), so the
//     backlog plays as one timeline. Nothing is fetched for a player that stays at the live edge,
//     and work queued for a position the player has seeked away from is dropped;
//   - the segment's URL is looked up in a fresh copy of the source playlist (by media sequence),
//     resolved again from the channel URL when its playlist URL stops working, so sources with
//     expiring tokens keep working;
//   - each backlog entry leaves the session's playlist before the source drops it (the source
//     keeps a segment listed until it is about its window old), however long the timeshift window.
//
// Only native timeshift sessions (video copied) on a plain HLS source qualify: no proxy, tuner,
// relay or video encode, unencrypted whole MPEG-TS video segments (no byte ranges or gaps) over
// http(s), with audio muxed in or as a separate rendition of MPEG-TS or packed audio segments
// (hls_live_backlog_packed.go) matched by media sequence. The audio is the one FFmpeg picks for the live
// encode (most channels); it is copied when it is stereo AAC already, else encoded like the
// timeshift's live audio. Both are decided with the first backlog segment, which also checks that
// a separate audio rendition lines up with the video; the backlog is withdrawn when it does not.

const (
	// liveBacklogEdgeOverlap is how many of the source's newest segments FFmpeg's HLS demuxer starts
	// with (its default live_start_index of -3); the backlog ends before them.
	liveBacklogEdgeOverlap = 3
	// liveBacklogPrefetch backlog segments are made ahead of the one a player asks for.
	liveBacklogPrefetch = 3
	// liveBacklogMuxTimeout bounds making one backlog segment.
	liveBacklogMuxTimeout = 45 * time.Second
	// liveBacklogParallel bounds the backlog segments made at once per session.
	liveBacklogParallel = 3
	// liveBacklogPlaylistLimit bounds how much of a source playlist is read.
	liveBacklogPlaylistLimit = 8 << 20
	// liveBacklogPlaylistMaxAge is how long a fetched source playlist is used to look up segments.
	liveBacklogPlaylistMaxAge = 5 * time.Second
	// liveBacklogExpiryMargin: a backlog entry leaves the session's playlist this long before the
	// source drops it. The backlog's length leaves room for it (liveBacklogMargin).
	liveBacklogExpiryMargin = 10 * time.Second
	// liveBacklogMinListed: a backlog entry that would leave the playlist sooner is left out; a
	// player could hardly rewind into it.
	liveBacklogMinListed = 30 * time.Second
	// liveBacklogMinDuration is the shortest backlog worth its costs (the tune-in requests, the
	// probe, the raised target duration); shorter timeshift windows need half of theirs.
	liveBacklogMinDuration = 60 * time.Second
	// liveBacklogMPEGTSSync is the first byte of every MPEG-TS packet.
	liveBacklogMPEGTSSync = 0x47
	// liveBacklogProtocols are what FFmpeg may open for a backlog segment.
	liveBacklogProtocols = "http,https,tcp,tls,crypto"
	// liveBacklogReadTimeout (µs) ends a probe or mux whose source connection stalls.
	liveBacklogReadTimeout = "15000000"
	// liveBacklogAutoAudio as liveBacklogAudio.stream leaves the streams to FFmpeg's own pick.
	liveBacklogAutoAudio = -2
)

var (
	// errLiveBacklogGone reports a backlog segment the source no longer lists.
	errLiveBacklogGone = errors.New("the source no longer lists this segment")
	// errLiveBacklogStale reports queued work for a position the player has left.
	errLiveBacklogStale = errors.New("the player has moved on")
	// errLiveBacklogStopped reports a stopped session or withdrawn backlog.
	errLiveBacklogStopped = errors.New("backlog stopped")
	// errLiveBacklogMisaligned reports a separate audio rendition that does not line up with the video.
	errLiveBacklogMisaligned = errors.New("the audio rendition does not line up with the video")
)

// liveBacklogSegment is one source segment of the backlog.
type liveBacklogSegment struct {
	Sequence      int    // the source's media sequence (video and audio alike)
	VideoURL      string // as listed at tune-in; looked up again when muxing
	AudioURL      string // "" when the video segment carries the audio
	Duration      float64
	Discontinuity bool
	// Expires is when the source drops it (less a margin); it leaves the session's playlist then.
	Expires time.Time
}

// liveBacklog is a session's backlog: segment i is media sequence i.
type liveBacklog struct {
	segments  []liveBacklogSegment
	sourceURL string // the channel URL, to resolve the playlists again
	headers   map[string]string

	ctx       context.Context
	cancel    context.CancelFunc
	withdrawn atomic.Bool // its entries leave the playlist (withdrawLiveBacklog)

	mu            sync.Mutex
	videoPlaylist string
	audioPlaylist string // "" when the video segments carry the audio
	// audioPacked: the audio rendition's segments are packed audio (hls_live_backlog_packed.go).
	// Set before the backlog is published, read-only after.
	audioPacked bool
	inflight    map[int]*liveBacklogJob
	playlists   map[string]liveBacklogPlaylist
	audio       liveBacklogAudio
	latest      int // the backlog segment a player asked for last
	// slots bound the muxes; playerSlot is one more that only a player's own request takes, so
	// it never waits behind its own prefetches.
	slots      chan struct{}
	playerSlot chan struct{}
	// audioTurn makes deciding the audio single-flight (liveBacklogAudio); waiting for it respects
	// the caller's deadline.
	audioTurn chan struct{}
}

// liveBacklogAudio is how the backlog takes its audio, decided with the first segment made.
type liveBacklogAudio struct {
	decided bool
	stream  int  // the audio stream of the audio input (the live encode's pick)
	copy    bool // stereo AAC: copied
}

// liveBacklogJob is one backlog segment being made.
type liveBacklogJob struct {
	done   chan struct{}
	err    error
	ctx    context.Context
	cancel context.CancelFunc
	player bool // started by a player's request (may take playerSlot)
	// waiters are player requests waiting for it: a job they wait on is not cancelled as stale.
	waiters int
}

// liveBacklogPlaylist is a fetched source playlist: segment URL by media sequence.
type liveBacklogPlaylist struct {
	fetched time.Time
	uris    map[int]string
}

func newLiveBacklog(segments []liveBacklogSegment, sourceURL, videoPlaylist, audioPlaylist string, headers map[string]string) *liveBacklog {
	ctx, cancel := context.WithCancel(context.Background())
	return &liveBacklog{
		segments:      segments,
		sourceURL:     sourceURL,
		headers:       headers,
		ctx:           ctx,
		cancel:        cancel,
		videoPlaylist: videoPlaylist,
		audioPlaylist: audioPlaylist,
		inflight:      map[int]*liveBacklogJob{},
		playlists:     map[string]liveBacklogPlaylist{},
		latest:        -1,
		slots:         make(chan struct{}, liveBacklogParallel),
		playerSlot:    make(chan struct{}, 1),
		audioTurn:     make(chan struct{}, 1),
	}
}

// liveBacklogEnd is the first media sequence after the session's backlog (0 without one).
func (s *HLSSession) liveBacklogEnd() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.liveBacklog == nil {
		return 0
	}
	return len(s.liveBacklog.segments)
}

// stopLiveBacklog cancels the session's backlog muxes (session cleanup).
func (s *HLSSession) stopLiveBacklog() {
	s.mu.RLock()
	backlog := s.liveBacklog
	s.mu.RUnlock()
	if backlog != nil {
		backlog.cancel()
	}
}

// withdrawLiveBacklog stops listing the session's backlog: its entries leave the playlist at the
// next refresh (they are its oldest, so the media sequence only moves forward).
func (s *HLSSession) withdrawLiveBacklog() {
	s.mu.RLock()
	backlog := s.liveBacklog
	s.mu.RUnlock()
	if backlog != nil {
		backlog.withdrawn.Store(true)
		backlog.cancel()
	}
}

// expiredLiveBacklogEntries counts the leading entries of a stitched window that are backlog
// segments the source is about to drop. Caller holds session.mu.
func expiredLiveBacklogEntries(session *HLSSession, now time.Time) int {
	backlog := session.liveBacklog
	if backlog == nil {
		return 0
	}
	withdrawn := backlog.withdrawn.Load()
	n := 0
	for _, entry := range session.livePlaylistWindow {
		if entry.MediaSequence < 0 || entry.MediaSequence >= len(backlog.segments) || (!withdrawn && now.Before(backlog.segments[entry.MediaSequence].Expires)) {
			break
		}
		n++
	}
	return n
}

// hlsMediaSegment is one entry of a source media playlist.
type hlsMediaSegment struct {
	Sequence      int
	Duration      float64
	URI           string
	Discontinuity bool
}

// hlsMediaPlaylist is a parsed live media playlist; ok is false for one the backlog cannot use
// (encrypted, fMP4, byte ranges, gaps, ended, non-http(s) segments or none, or without the
// EXT-X-MEDIA-SEQUENCE its segments are looked up again by).
type hlsMediaPlaylist struct {
	Segments []hlsMediaSegment
	ok       bool
}

func (p hlsMediaPlaylist) duration() float64 {
	total := 0.0
	for _, seg := range p.Segments {
		total += seg.Duration
	}
	return total
}

// parseHLSMediaPlaylist parses a media playlist, resolving segment URIs against base.
func parseHLSMediaPlaylist(body string, base *url.URL) hlsMediaPlaylist {
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), liveBacklogPlaylistLimit)
	var out hlsMediaPlaylist
	sequence := 0
	hasSequence := false
	pendingDuration := -1.0
	pendingDiscontinuity := false
	first := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if first {
			if !strings.HasPrefix(line, "#EXTM3U") {
				return hlsMediaPlaylist{}
			}
			first = false
			continue
		}
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			var err error
			sequence, err = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")))
			hasSequence = err == nil
		case strings.HasPrefix(line, "#EXTINF:"):
			value := strings.TrimPrefix(line, "#EXTINF:")
			if i := strings.IndexByte(value, ','); i >= 0 {
				value = value[:i]
			}
			d, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || d <= 0 {
				return hlsMediaPlaylist{}
			}
			pendingDuration = d
		case line == "#EXT-X-DISCONTINUITY":
			pendingDiscontinuity = true
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			if attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-KEY:")); !strings.EqualFold(attrs["METHOD"], "NONE") {
				return hlsMediaPlaylist{}
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"), strings.HasPrefix(line, "#EXT-X-BYTERANGE:"), line == "#EXT-X-GAP",
			line == "#EXT-X-ENDLIST", strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			// fMP4, parts of a resource, missing segments, a finished playlist or a master: not a
			// live playlist of whole MPEG-TS segments.
			return hlsMediaPlaylist{}
		case strings.HasPrefix(line, "#"):
		default:
			uri := resolveHLSURI(base, line)
			if pendingDuration <= 0 || !isHTTPURL(uri) {
				return hlsMediaPlaylist{}
			}
			out.Segments = append(out.Segments, hlsMediaSegment{
				Sequence:      sequence,
				Duration:      pendingDuration,
				URI:           uri,
				Discontinuity: pendingDiscontinuity,
			})
			sequence++
			pendingDuration, pendingDiscontinuity = -1, false
		}
	}
	out.ok = scanner.Err() == nil && len(out.Segments) > 0 && hasSequence
	return out
}

// sameHLSSegment reports whether two URLs name the same segment, ignoring the query (tokens).
func sameHLSSegment(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && ua.Host == ub.Host && ua.Path == ub.Path
}

func resolveHLSURI(base *url.URL, ref string) string {
	parsed, err := url.Parse(ref)
	if err != nil || base == nil {
		return ref
	}
	return base.ResolveReference(parsed).String()
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// hlsBacklogRenditions are the media playlists of a master the backlog reads: the variant with the
// largest picture (FFmpeg's default video pick, like the live session's) and, when its audio comes
// as renditions, the default one of its group.
type hlsBacklogRenditions struct {
	VideoURL string
	AudioURL string // "" when the variant carries its audio
}

// pickHLSBacklogRenditions chooses the renditions of a master playlist; ok is false when body is not
// a master playlist.
func pickHLSBacklogRenditions(body string, base *url.URL) (hlsBacklogRenditions, bool) {
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), liveBacklogPlaylistLimit)
	type audioRendition struct {
		uri       string
		isDefault bool
	}
	audioGroups := map[string][]audioRendition{}
	var (
		pending            map[string]string
		bestArea           int64 = -1
		bestURI, bestAudio string
		// The live encode reads one muxed variant, the highest bandwidth, when no variant names an
		// audio group (pickLiveHLSVariant); the backlog reads the same one.
		muxedBW    int64 = -1
		muxedURI   string
		namesAudio bool
	)
	first := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if first {
			if !strings.HasPrefix(line, "#EXTM3U") {
				return hlsBacklogRenditions{}, false
			}
			first = false
			continue
		}
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if !strings.EqualFold(attrs["TYPE"], "AUDIO") {
				continue
			}
			group := attrs["GROUP-ID"]
			audioGroups[group] = append(audioGroups[group], audioRendition{uri: attrs["URI"], isDefault: strings.EqualFold(attrs["DEFAULT"], "YES")})
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			pending = parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
		case strings.HasPrefix(line, "#"):
		case pending != nil:
			area := int64(0)
			if w, h, found := strings.Cut(pending["RESOLUTION"], "x"); found {
				wi, _ := strconv.ParseInt(w, 10, 64)
				hi, _ := strconv.ParseInt(h, 10, 64)
				area = wi * hi
			}
			bw, _ := strconv.ParseInt(pending["BANDWIDTH"], 10, 64)
			// The largest picture; of equal ones the first listed, as FFmpeg picks.
			if area > bestArea {
				bestArea, bestURI, bestAudio = area, line, pending["AUDIO"]
			}
			if bw > muxedBW {
				muxedBW, muxedURI = bw, line
			}
			namesAudio = namesAudio || strings.TrimSpace(pending["AUDIO"]) != ""
			pending = nil
		}
	}
	if scanner.Err() != nil || bestURI == "" {
		return hlsBacklogRenditions{}, false
	}
	if !namesAudio {
		return hlsBacklogRenditions{VideoURL: resolveHLSURI(base, muxedURI)}, true
	}
	out := hlsBacklogRenditions{VideoURL: resolveHLSURI(base, bestURI)}
	if group := audioGroups[bestAudio]; bestAudio != "" {
		// The default rendition (else the first), like the live encode's pick. One without a URI is
		// the variant's own muxed audio: the backlog then takes the variant's audio too.
		chosen := -1
		for i, rendition := range group {
			if chosen < 0 || (rendition.isDefault && !group[chosen].isDefault) {
				chosen = i
			}
		}
		if chosen >= 0 && group[chosen].uri != "" {
			out.AudioURL = resolveHLSURI(base, group[chosen].uri)
		}
	}
	return out, true
}
