package handlers

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"novastream/services/castcaps"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// deleteOldSegments removes old VOD segment files to save disk space, only deleting
// segments the player no longer needs (buffer-aware).
func (m *HLSManager) deleteOldSegments(session *HLSSession, justServedSegment string) {
	session.mu.RLock()
	// Cast timelines keep everything for backward seeks. Copy timelines are
	// cheap to regenerate (a seek back restarts FFmpeg at that keyframe) and
	// would otherwise keep a full-bitrate copy of the title on disk.
	stableCastMode := session.usesStableCastTimeline()
	stableCopyMode := session.usesStableCopyTimeline()
	outputDir := session.OutputDir
	// TESTING: hasDV/hasHDR unused since we always use .m4s
	_ = session.HasDV
	_ = session.HasHDR
	sessionID := session.ID
	earliestBuffered := session.EarliestBufferedSegment
	lastServedSegment := session.LastSegmentServed
	growingSource := session.GrowingSource
	session.mu.RUnlock()
	if growingSource {
		// Watch-while-recording lists every segment from the start in its
		// EVENT playlist so the whole recording stays seekable.
		return
	}
	if stableCastMode {
		// consulting the sender first, so every generated logical segment must
		// remain available for backward seeking.
		return
	}

	// Use the minimum of EarliestBufferedSegment (from frontend) and LastSegmentServed (from backend)
	// This ensures we don't delete segments that:
	// 1. Haven't been delivered yet (LastSegmentServed protects pending requests)
	// 2. Are still in the player's buffer (EarliestBufferedSegment protects buffered content)
	var safeSegment int
	if earliestBuffered >= 0 && lastServedSegment >= 0 {
		// Use minimum of both for maximum safety
		if earliestBuffered < lastServedSegment {
			safeSegment = earliestBuffered
		} else {
			safeSegment = lastServedSegment
		}
	} else if earliestBuffered >= 0 {
		safeSegment = earliestBuffered
	} else if lastServedSegment >= 0 {
		safeSegment = lastServedSegment
	} else {
		// No info yet, don't delete anything
		return
	}

	// Keep recent segments behind the safe point for startup re-reads and short seeks.
	cutoff := safeSegment - hlsSegmentCleanupRetainBehind
	if cutoff < 0 {
		return
	}

	// Delete segments older than cutoff (segments the player has already watched)
	// Try both .m4s (fMP4) and .ts (MPEG-TS) extensions
	deletedCount := 0
	newMinAvailable := cutoff + 1
	for i := 0; i <= cutoff; i++ {
		oldSegment := filepath.Join(outputDir, fmt.Sprintf("segment%d.m4s", i))
		if _, err := os.Stat(oldSegment); os.IsNotExist(err) {
			oldSegment = filepath.Join(outputDir, fmt.Sprintf("segment%d.ts", i))
		}
		if _, err := os.Stat(oldSegment); os.IsNotExist(err) {
			oldSegment = filepath.Join(outputDir, fmt.Sprintf("segment%d.mp4", i)) // stable copy fMP4
		}
		if err := os.Remove(oldSegment); err == nil {
			deletedCount++
		}
	}
	if stableCopyMode && deletedCount > 0 {
		session.mu.Lock()
		for n := range session.copyCompleted {
			if n <= cutoff {
				delete(session.copyCompleted, n)
			}
		}
		session.mu.Unlock()
	}

	if deletedCount > 0 {
		// Update MinSegmentAvailable to track what's still on disk
		session.mu.Lock()
		if newMinAvailable > session.MinSegmentAvailable {
			session.MinSegmentAvailable = newMinAvailable
		}
		session.mu.Unlock()
		log.Printf("[hls] session %s: deleted %d old segments (earliestBuffered=%d, lastServed=%d, safeSegment=%d, keeping %d behind, minAvailable=%d)",
			sessionID, deletedCount, earliestBuffered, lastServedSegment, safeSegment, hlsSegmentCleanupRetainBehind, newMinAvailable)
	}
}

// cleanupOrphanedDirectories removes any leftover session directories from previous runs
func (m *HLSManager) cleanupOrphanedDirectories() {
	entries, err := os.ReadDir(m.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return // Base dir doesn't exist yet, nothing to clean
		}
		log.Printf("[hls] failed to read base directory for cleanup: %v", err)
		return
	}

	cleaned := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		// Remove any session directory found at startup (they're all orphaned)
		dirPath := filepath.Join(m.baseDir, entry.Name())
		if err := os.RemoveAll(dirPath); err != nil {
			log.Printf("[hls] failed to remove orphaned directory %q: %v", dirPath, err)
		} else {
			cleaned++
		}
	}

	if cleaned > 0 {
		log.Printf("[hls] cleaned up %d orphaned session directories from previous runs", cleaned)
	}
}

// ============================================================================
// fMP4 Box Parsing for Actual Start Offset Detection
// ============================================================================
//
// When HLS seeks using FFmpeg's input seeking (-ss before -i), FFmpeg seeks to
// the nearest keyframe, not the exact requested time. This causes VTT subtitles
// (which have absolute timestamps) to desync because the frontend uses the
// *requested* time for subtitle offset, not the *actual* keyframe time.
//
// The solution is to parse the tfdt (Track Fragment Decode Time) box from the
// first fMP4 segment to get the actual start time, then use that for subtitles.
//
// fMP4 box structure:
//   init.mp4: ftyp -> moov -> trak -> mdia -> mdhd (contains timescale)
//   segment.m4s: moof -> traf -> tfdt (contains baseMediaDecodeTime)
//
// actualStartSeconds = baseMediaDecodeTime / timescale

func (m *HLSManager) SetCastCapabilities(store *castcaps.Store) {
	if m == nil {
		return
	}
	m.castCapsMu.Lock()
	defer m.castCapsMu.Unlock()
	m.castCaps = store
}

// lookupCastCapabilities answers from cache for a receiver address. Session
// creation needs this before an HLSSession exists.
func (m *HLSManager) lookupCastCapabilities(host string) *castcaps.Capabilities {
	if m == nil || strings.TrimSpace(host) == "" {
		return nil
	}
	m.castCapsMu.RLock()
	store := m.castCaps
	m.castCapsMu.RUnlock()
	if store == nil {
		return nil
	}
	return store.Lookup(host)
}

func (m *HLSManager) castCapabilities(session *HLSSession) *castcaps.Capabilities {
	if session == nil {
		return nil
	}
	return m.lookupCastCapabilities(session.CastReceiverHost)
}

// castVariantFingerprint is what a Cast session actually asks its receiver to
// play. It is derived from the ffmpeg arg plan rather than from the source
// file, so it describes the bytes the receiver really has to decode.
type castVariantFingerprint struct {
	// Primary is the variant this session is direct evidence for. A stall is
	// blamed on it and on nothing else.
	Primary castcaps.Variant
	// Implied are variants that sustained playback also proves, because Primary
	// strictly contains them. They are never blamed for a stall.
	Implied []castcaps.Variant
}

func (f castVariantFingerprint) empty() bool { return f.Primary == "" }

// castVariantPlan is the receiver-facing shape of one ffmpeg output.
type castVariantPlan struct {
	Fmp4          bool   // container: fMP4 when true, MPEG-TS when false
	VideoCodec    string // codec the receiver decodes, after any transcode
	AudioCodec    string // codec the receiver decodes, after any transcode
	AudioChannels int    // 0 when audio is copied and the count is unknown
}

// castVariantsForPlan maps an output plan onto the capability matrix. Each
// container has exactly one interesting axis: an fMP4 output is decided by its
// video codec (a receiver that plays fMP4 at all plays H.264 in it), and an
// MPEG-TS output is decided by its audio codec (H.264 in TS is the universal
// Cast baseline). A plan whose deciding axis is unknown - copied audio, whose
// channel count nothing in the probe reports - maps to no variant at all: a
// guess here becomes a cached verdict that silently steers every later session
// against this receiver.
func castVariantsForPlan(plan castVariantPlan) castVariantFingerprint {
	if plan.Fmp4 {
		switch strings.ToLower(strings.TrimSpace(plan.VideoCodec)) {
		case "hevc", "h265", "hev1", "hvc1":
			return castVariantFingerprint{
				Primary: castcaps.VariantHEVCFMP4,
				Implied: []castcaps.Variant{castcaps.VariantFMP4},
			}
		case "h264", "avc", "avc1":
			return castVariantFingerprint{Primary: castcaps.VariantFMP4}
		}
		return castVariantFingerprint{}
	}
	switch strings.ToLower(strings.TrimSpace(plan.AudioCodec)) {
	case "ac3", "ac-3", "eac3", "eac-3":
		return castVariantFingerprint{Primary: castcaps.VariantTSAC3}
	case "aac":
		if plan.AudioChannels > 2 {
			return castVariantFingerprint{
				Primary: castcaps.VariantTSAACMultichannel,
				Implied: []castcaps.Variant{castcaps.VariantTSAACStereo},
			}
		}
		if plan.AudioChannels > 0 {
			return castVariantFingerprint{Primary: castcaps.VariantTSAACStereo}
		}
	}
	return castVariantFingerprint{}
}

const (
	// A receiver that has pulled this much media over this long a wall-clock
	// window is playing it. Anything shorter is indistinguishable from the
	// buffer burst a receiver performs before deciding it cannot decode.
	castProvenMediaSeconds = 20.0
	castProvenElapsed      = 15 * time.Second

	// Accept-then-stall, as measured on real hardware: the receiver takes the
	// playlist and a handful of segments, then goes silent forever with no
	// error while the sender keeps the session alive.
	castStallMaxSegments = 6
	castStallSilence     = 20 * time.Second

	// Without a recent keepalive the sender is gone too, so receiver silence
	// says nothing about what the receiver can decode.
	castStallKeepaliveWindow = 30 * time.Second
)

// castPlaybackObservation is the receiver-side fetch timeline of one cast
// session: what the device pulled, and when.
type castPlaybackObservation struct {
	Now       time.Time
	Alive     bool      // session still running: not stopped, completed, or failed
	Keepalive time.Time // last sender keepalive; zero when none has arrived
	Playlist  bool      // the receiver fetched a media playlist
	First     time.Time // receiver's first segment fetch
	Last      time.Time // receiver's most recent segment fetch
	Segments  int       // distinct segments the receiver fetched
}

// gradeCastPlayback turns a fetch timeline into a capability verdict. It
// answers VerdictUnknown whenever the evidence is ambiguous: a verdict is
// cached and then silently steers every later session on that receiver, so
// saying nothing is always the cheaper mistake.
func gradeCastPlayback(obs castPlaybackObservation) (castcaps.Verdict, string) {
	if obs.Segments <= 0 || obs.First.IsZero() || obs.Last.IsZero() {
		return castcaps.VerdictUnknown, ""
	}

	mediaSeconds := float64(obs.Segments) * hlsSegmentDuration
	elapsed := obs.Last.Sub(obs.First)
	if mediaSeconds >= castProvenMediaSeconds && elapsed > castProvenElapsed {
		return castcaps.VerdictSupported, fmt.Sprintf(
			"receiver fetched %d segments (%.0fs of media) spread over %s",
			obs.Segments, mediaSeconds, elapsed.Round(time.Second))
	}

	if !obs.Alive || !obs.Playlist || obs.Segments >= castStallMaxSegments {
		return castcaps.VerdictUnknown, ""
	}
	if obs.Keepalive.IsZero() || obs.Now.Sub(obs.Keepalive) > castStallKeepaliveWindow {
		return castcaps.VerdictUnknown, ""
	}
	silence := obs.Now.Sub(obs.Last)
	if silence < castStallSilence {
		return castcaps.VerdictUnknown, ""
	}
	return castcaps.VerdictRejected, fmt.Sprintf(
		"receiver took the playlist and %d segment(s) then fetched nothing for %s while the session stayed alive",
		obs.Segments, silence.Round(time.Second))
}

// castRequestIsFromReceiver reports whether an HTTP request came from the Cast
// receiver itself rather than the sender app warming the backlog. Only the
// receiver's own fetches say anything about what it can decode.
func castRequestIsFromReceiver(session *HLSSession, r *http.Request) bool {
	if session == nil || r == nil {
		return false
	}
	session.mu.RLock()
	host := strings.TrimSpace(session.CastReceiverHost)
	castMode := session.CastMode
	session.mu.RUnlock()
	if host == "" || !castMode {
		return false
	}
	remote := strings.TrimSpace(r.RemoteAddr)
	if hostOnly, _, err := net.SplitHostPort(remote); err == nil {
		remote = hostOnly
	}
	return remote == host
}

// noteCastReceiverPlaylist records that the receiver pulled a media playlist.
// A stall verdict requires this: a receiver that never even read the playlist
// was never given the chance to reject the stream.
func (m *HLSManager) noteCastReceiverPlaylist(session *HLSSession, r *http.Request) {
	if !castRequestIsFromReceiver(session, r) {
		return
	}
	session.mu.Lock()
	session.castPlaylistFetched = true
	session.mu.Unlock()
}

// noteCastReceiverFetch records one segment fetch by the receiver and regrades
// the session. Fetches are counted at request time, not after a successful
// serve: a request the server could not satisfy is still the receiver asking.
func (m *HLSManager) noteCastReceiverFetch(session *HLSSession, r *http.Request, segmentName string) {
	if !castRequestIsFromReceiver(session, r) {
		return
	}
	var segmentNum int
	if _, err := fmt.Sscanf(segmentName, "segment%d.", &segmentNum); err != nil {
		return
	}

	now := time.Now()
	session.mu.Lock()
	if session.castVariantsGraded {
		session.mu.Unlock()
		return
	}
	if session.castFetchedSegments == nil {
		session.castFetchedSegments = make(map[int]struct{})
	}
	session.castFetchedSegments[segmentNum] = struct{}{}
	if session.castFirstFetch.IsZero() {
		session.castFirstFetch = now
	}
	session.castLastFetch = now
	session.mu.Unlock()

	m.gradeCastSession(session, now)
}

// noteCastKeepalive records that the sender still wants this session, then
// regrades. A stall produces no further segment fetches, so the keepalive is
// the only clock that can ever notice it.
func (m *HLSManager) noteCastKeepalive(session *HLSSession, now time.Time) {
	if session == nil {
		return
	}
	session.mu.Lock()
	skip := session.castVariantsGraded || !session.CastMode || strings.TrimSpace(session.CastReceiverHost) == ""
	if !skip {
		session.castLastKeepalive = now
	}
	session.mu.Unlock()
	if skip {
		return
	}
	m.gradeCastSession(session, now)
}

// gradeCastSession records a verdict for the variants this session exercises,
// at most once per session. Sessions with no receiver address, no cast mode, or
// no recognizable variant are never graded.
func (m *HLSManager) gradeCastSession(session *HLSSession, now time.Time) {
	if m == nil || session == nil {
		return
	}
	m.castCapsMu.RLock()
	store := m.castCaps
	m.castCapsMu.RUnlock()
	if store == nil {
		return
	}

	session.mu.Lock()
	host := strings.TrimSpace(session.CastReceiverHost)
	fingerprint := session.castVariants
	if session.castVariantsGraded || host == "" || !session.CastMode || fingerprint.empty() {
		session.mu.Unlock()
		return
	}
	verdict, evidence := gradeCastPlayback(castPlaybackObservation{
		Now:       now,
		Alive:     !session.Stopped && !session.Completed && session.FatalError == "",
		Keepalive: session.castLastKeepalive,
		Playlist:  session.castPlaylistFetched,
		First:     session.castFirstFetch,
		Last:      session.castLastFetch,
		Segments:  len(session.castFetchedSegments),
	})
	if verdict == castcaps.VerdictUnknown {
		session.mu.Unlock()
		return
	}
	session.castVariantsGraded = true
	// The timeline has done its job and the fetch set only grows from here.
	session.castFetchedSegments = nil
	sessionID := session.ID
	session.mu.Unlock()

	variants := []castcaps.Variant{fingerprint.Primary}
	if verdict == castcaps.VerdictSupported {
		variants = append(variants, fingerprint.Implied...)
	}
	for _, variant := range variants {
		store.Record(host, variant, verdict)
		log.Printf("[hls] session %s: receiver %s recorded %s=%s (%s)",
			sessionID, host, variant, verdict, evidence)
	}
}

// isRecordingSessionPath reports whether the session plays a mediastorm
// recording (the recording: provider).
func isRecordingSessionPath(session *HLSSession) bool {
	for _, p := range []string{session.Path, session.OriginalPath} {
		if strings.HasPrefix(strings.TrimSpace(p), "recording:") {
			return true
		}
	}
	return false
}
