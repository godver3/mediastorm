package jellyfinbridge

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
	"novastream/utils/parsett"
)

// Switching to another release during playback.
//
// mediastorm's own players move to the next ranked release when the one they
// play breaks (missing articles, a stalled provider). Jellyfin clients have no
// such step, but both handle a failed stream by asking PlaybackInfo again for
// the same media source at their current position: jellyfin-web after any
// HTTP error on an HLS fragment (changeStream, without a retry limit),
// Android TV after a player error (up to two retries within 30 s). Until now
// the bridge answered that with the same broken release, over and over.
//
// The bridge now notices trouble with the release a play session streams,
// prepares a replacement in the background (the next ranked release that
// resolves and matches the title's length), and only once it is ready makes
// the old stream fail: segments of its HLS sessions answer 503 and direct
// streams are cut. The client's next PlaybackInfo then gets the replacement
// under a new PlaySessionId, with the same media source ID, the same
// position, and the audio and subtitle tracks mapped onto the new release.
// A stall (as opposed to a broken source) only fails the stream while it
// lasts. Nothing is injected while the viewer is paused, for a release the
// viewer picked as a version, for Live TV, recordings and library files, or
// for other clients (they retry the same URL or stop; they get the
// replacement when playback is started again while the trouble lasts).

const (
	migrationTTL = 3 * time.Minute // a record without news is forgotten
	// migrationSwitchMemory keeps the switch count of an item on a device
	// (a server too slow for any release must not loop through them).
	migrationSwitchMemory = 30 * time.Minute
	// migrationBudget bounds a preparation; migrationAttempts the releases
	// it resolves.
	migrationBudget   = 90 * time.Second
	migrationAttempts = 5
	// migrationRetryAfter: a preparation that found nothing is tried again
	// this long after, if the trouble goes on.
	migrationRetryAfter = 2 * time.Minute
	// maxMigrationSwitches bounds the switches per item and device; then the
	// current release plays on.
	maxMigrationSwitches = 3
	// migrationCooldown keeps stalls right after a switch (the new stream
	// starting) from preparing the next one.
	migrationCooldown = 30 * time.Second
	// migrationMinRemaining: near the end, switching costs more than it saves.
	migrationMinRemaining = 60 * time.Second
	// migrationTroubleFresh: a stall (not a broken source) only switches
	// while it is this recent and nothing played well since.
	migrationTroubleFresh = time.Minute
	// handoverRepeatWindow: a PlaybackInfo this soon after a switch (clients
	// send duplicates) gets the replacement again, tracks mapped the same.
	handoverRepeatWindow = 5 * time.Second
	// migrationInjectLimit: a client that has not asked for the replacement
	// this long after its stream was made to fail is not going to; the old
	// stream plays on (the replacement stays for a manual restart).
	migrationInjectLimit = time.Minute

	// Segment stalls: a segment answered with an error or after this long.
	segmentStallTTFB = 10 * time.Second
	// segmentStallGrace ignores stalls right after an HLS session started or
	// the client seeked (FFmpeg starts or restarts).
	segmentStallGrace  = 20 * time.Second
	segmentStallWindow = 2 * time.Minute
	segmentStallsToAct = 2
	// sourceBlockedStall: a source read waiting this long is a stall.
	sourceBlockedStall = 20 * time.Second
	// segmentTimeoutFresh: two of mediastorm's SEGMENT_TIMEOUTs within this
	// long are a stall.
	segmentTimeoutFresh = time.Minute

	// A client reporting the same position twice this far apart while not
	// paused is stalled.
	reportedStallGap = 8 * time.Second
	// Android TV reports every 3 s, but only while playing: this long
	// without a report while not paused means it is buffering. Other clients
	// report less often or not in the background, so their silence means
	// nothing.
	directReportSilence = 15 * time.Second
)

// migrationHandoverWait is how long PlaybackInfo waits for a replacement
// still being prepared after the stream broke for good (capped for clients
// with short timeouts). A variable for tests.
var migrationHandoverWait = 20 * time.Second

// directWatchInterval is how often a direct stream is checked (a variable
// for tests).
var directWatchInterval = 2 * time.Second

// migration is one item's release switch on one device. It lives on the
// server, not on the play session: the client's stop report for the failed
// session (Android TV sends it before asking PlaybackInfo again) removes the
// session.
type migration struct {
	sess     *playSession // the play session whose release is being replaced (kept after the client stopped it)
	presetID string
	failed   *playback.PrequeueStatusResponse
	duration float64 // the failed release's length (0 unknown)
	reason   string
	terminal bool // the source is broken for good, not just stalling

	// names and paths are the releases tried and failed (never picked again).
	names, paths []string

	preparing   bool
	done        chan struct{} // closed when a preparation ends
	next        *playback.PrequeueStatusResponse
	nextProbe   *mediaProbe
	nextRel     release
	exhausted   bool // no replacement found: keep the current release for now
	exhaustedAt time.Time

	switches   int
	lastSwitch time.Time
	handover   *migrationHandover // the last switch, for repeated PlaybackInfo
	injected   bool               // the bridge made the old stream fail
	injectedAt time.Time          // since when
	gaveUp     bool               // the client never asked: stop failing the stream
	troubleAt  time.Time          // last trouble seen
	at         time.Time
}

// migrationHandover remembers a switch so a duplicate PlaybackInfo (sent
// right after with the old release's track indexes) gets the same answer.
type migrationHandover struct {
	sess      *playSession
	from      *playback.PrequeueStatusResponse
	fromProbe *mediaProbe
	at        time.Time
}

func migrationKey(profileID, deviceID, itemID string) string {
	return profileID + "|" + deviceID + "|" + itemID
}

// migrationLocked returns the live record for key. Callers hold migrationMu.
func (s *Server) migrationLocked(key string) *migration {
	if s.migrations == nil {
		s.migrations = map[string]*migration{}
	}
	now := time.Now()
	for k, rec := range s.migrations {
		recentSwitch := rec.switches > 0 && now.Sub(rec.lastSwitch) < migrationSwitchMemory
		if !rec.preparing && !recentSwitch && now.Sub(rec.at) > migrationTTL {
			delete(s.migrations, k)
		}
	}
	return s.migrations[key]
}

// migratable says whether the bridge may switch a play session's release.
func (s *Server) migratable(sess *playSession) bool {
	if sess == nil || sess.Live || sess.ReleaseKey != "" || (sess.Ref.Kind != refMovie && sess.Ref.Kind != refEpisode) {
		return false // a release the user picked stays that release
	}
	if s.deps.Handlers.PlaybackResolve == nil || s.deps.Handlers.IndexerSearch == nil {
		return false
	}
	sess.mu.Lock()
	status, owner := sess.status, sess.owner
	sess.mu.Unlock()
	if status == nil || status.Status != playback.PrequeueStatusReady || status.StreamPath == "" || strings.HasPrefix(status.StreamPath, "localmedia:") || owner == nil {
		return false
	}
	return !s.inSyncPlay(owner)
}

// inSyncPlay: a SyncPlay group plays in step; one member must not jump.
func (s *Server) inSyncPlay(p *principal) bool {
	return s.syncPlayState().member(p) != nil
}

// noteSourceTrouble records trouble with the release sess streams and starts
// preparing a replacement. terminal marks a source that is broken for good.
func (s *Server) noteSourceTrouble(sess *playSession, reason string, terminal bool) {
	if !s.migratable(sess) {
		return
	}
	sess.mu.Lock()
	status, owner, duration, caps := sess.status, sess.owner, sess.duration, sess.caps
	sess.mu.Unlock()
	if status.Duration > 0 {
		duration = status.Duration
	}
	if caps == nil {
		// The caps the device declared last (a PlaybackInfo without a
		// device profile): the copy-only setting still applies.
		s.autoPicks.mu.Lock()
		caps = s.autoPicks.device[deviceKey(owner)]
		s.autoPicks.mu.Unlock()
	}
	key := migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID)
	now := time.Now()

	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	rec := s.migrationLocked(key)
	if rec != nil && rec.sess != sess {
		if !s.mayTakeOver(rec, sess) {
			return
		}
		// Another play session of the item on this device (playback started
		// again) takes over the record, keeping what failed before and, for
		// the same release, the replacement.
		if rec.failed == nil || rec.failed.StreamPath != status.StreamPath || rec.presetID != sess.PresetID {
			rec.next, rec.nextProbe, rec.nextRel = nil, nil, release{}
			rec.terminal, rec.exhausted, rec.reason = false, false, ""
		}
		rec.sess, rec.presetID, rec.injected, rec.gaveUp = sess, sess.PresetID, false, false
		rec.failed, rec.duration = status, duration
	}
	if rec == nil {
		rec = &migration{sess: sess, presetID: sess.PresetID, failed: status, duration: duration}
		s.migrations[key] = rec
	}
	rec.at, rec.troubleAt = now, now
	if (terminal && !rec.terminal) || rec.reason == "" {
		rec.reason = reason
	}
	rec.terminal = rec.terminal || terminal
	if rec.exhausted && now.Sub(rec.exhaustedAt) > migrationRetryAfter {
		rec.exhausted = false // releases may have become available since
	}
	if rec.preparing || rec.next != nil || rec.exhausted {
		return
	}
	if rec.switches >= maxMigrationSwitches {
		if rec.reason == reason {
			log.Printf("[jellyfin-bridge] %s: %s on %s, but %d releases were switched to already; keeping this one", sess.ItemID, reason, sess.DeviceID, rec.switches)
		}
		rec.reason = "switch limit reached"
		return
	}
	if !rec.terminal && now.Sub(rec.lastSwitch) < migrationCooldown {
		return
	}
	if name := uncopyableReleaseName(status); name != "" && !skipsRelease(rec.names, name) {
		rec.names = append(rec.names, name)
	}
	if !slices.Contains(rec.paths, status.StreamPath) {
		rec.paths = append(rec.paths, status.StreamPath)
	}
	rec.preparing, rec.done = true, make(chan struct{})
	log.Printf("[jellyfin-bridge] %s: %s (%s); preparing another release for %s", sess.ItemID, reason, map[bool]string{true: "source broken", false: "stalling"}[rec.terminal], sess.DeviceID)
	go s.prepareMigration(owner, sess.ItemID, sess.Ref, sess.PresetID, caps, rec)
}

// mayTakeOver says whether sess may take over the record of another play
// session of the item on the device (two browser tabs, a stale session).
// Callers hold migrationMu.
func (s *Server) mayTakeOver(rec *migration, sess *playSession) bool {
	if rec.preparing {
		return false
	}
	old := rec.sess
	if !s.plays.contains(old.ID) || !old.playing() {
		return true // the old session is gone or idle
	}
	// Both play: the old one keeps a replacement ready for it, and only a
	// newer session that plays takes over.
	if rec.next != nil {
		return false
	}
	// Each session's created time is read under its own lock: add rewrites
	// it when PlaybackInfo hands a session out again.
	old.mu.Lock()
	oldCreated := old.created
	old.mu.Unlock()
	sess.mu.Lock()
	newer := sess.created.After(oldCreated)
	sess.mu.Unlock()
	return newer && sess.playing()
}

// prepareMigration resolves the next ranked release that is not known to
// fail and has the failed release's length.
func (s *Server) prepareMigration(p *principal, itemID string, ref itemRef, presetID string, caps *hlsClientCaps, rec *migration) {
	ctx, cancel := context.WithTimeout(context.Background(), migrationBudget)
	defer cancel()
	s.migrationMu.Lock()
	failed, duration := rec.failed, rec.duration
	skipNames, skipPaths := slices.Clone(rec.names), slices.Clone(rec.paths)
	s.migrationMu.Unlock()

	titleID := ""
	if req, err := s.prequeueRequest(ctx, p, ref); err == nil {
		titleID = req.TitleID
	}
	copyCaps := s.copyOnlyCaps(caps)
	refused := s.uncopyableEntry(p.Profile.ID, itemID)
	var found *playback.PrequeueStatusResponse
	var foundProbe *mediaProbe
	var foundRel release
	var failedNames []string
	attempts := 0
	for _, r := range s.migrationCandidates(p, itemID, ref, presetID, failed) {
		if attempts == migrationAttempts || ctx.Err() != nil {
			break
		}
		if skipsRelease(skipNames, r.Title) || skipsRelease(failedNames, r.Title) || skipsRelease(refused.names, r.Title) || sameRelease(r.Title, failed) {
			continue
		}
		if copyCaps != nil && !titleMayCopy(copyCaps, r.Title, r.Parsed) {
			continue
		}
		attempts++
		try := &playSession{ItemID: itemID, ProfileID: p.Profile.ID}
		st, err := s.resolveReleaseStatus(ctx, p, try, r, titleID, true)
		if err != nil {
			log.Printf("[jellyfin-bridge] switch: release %q for %s: %v", r.Title, itemID, err)
			failedNames = append(failedNames, r.Title)
			continue
		}
		try.mu.Lock()
		probe := try.probe
		try.mu.Unlock()
		switch {
		case slices.Contains(skipPaths, st.StreamPath) || slices.Contains(refused.paths, st.StreamPath):
			continue // a failed release under another name
		case s.sourceFailed(st.StreamPath):
			failedNames = append(failedNames, r.Title)
			continue
		case !durationMatches(duration, st.Duration):
			log.Printf("[jellyfin-bridge] switch: %q for %s runs %.0fs, the playing release %.0fs; skipped", r.Title, itemID, st.Duration, duration)
			failedNames = append(failedNames, r.Title)
			continue
		case copyCaps != nil && !videoCopyable(copyCaps, st, probe):
			failedNames = append(failedNames, r.Title)
			continue
		}
		found, foundProbe, foundRel = st, probe, r
		break
	}

	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	rec.preparing = false
	rec.at = time.Now()
	for _, name := range failedNames {
		if !skipsRelease(rec.names, name) {
			rec.names = append(rec.names, name)
		}
	}
	if found == nil {
		rec.exhausted, rec.exhaustedAt = true, time.Now()
		log.Printf("[jellyfin-bridge] switch: no other release of %s plays; keeping the current one", itemID)
	} else {
		rec.next, rec.nextProbe, rec.nextRel = found, foundProbe, foundRel
		log.Printf("[jellyfin-bridge] switch: %q ready for %s (replacing %q)", foundRel.Title, itemID, uncopyableReleaseName(failed))
	}
	close(rec.done)
}

// migrationCandidates lists the releases to try: the ranked alternatives the
// prequeue kept, then the item's ranked release list.
func (s *Server) migrationCandidates(p *principal, itemID string, ref itemRef, presetID string, failed *playback.PrequeueStatusResponse) []release {
	var out []release
	seen := map[string]bool{}
	for _, nzb := range failed.MigrationCandidates {
		title := strings.TrimSpace(nzb.Title)
		raw, err := json.Marshal(nzb)
		key := releaseKey(nzb)
		if err != nil || title == "" || seen[key] {
			continue
		}
		seen[key] = true
		parsed, _ := parsett.ParseTitle(title)
		out = append(out, release{Key: key, Title: title, Result: raw, Parsed: parsed})
	}
	for _, r := range s.releasesWait(p, itemID, ref, autoReleaseWait, presetID) {
		if !seen[r.Key] {
			seen[r.Key] = true
			out = append(out, r)
		}
	}
	return out
}

// durationMatches says whether a release of length got plays the same cut as
// one of length want (unknown: no check).
func durationMatches(want, got float64) bool {
	if want <= 0 {
		return true
	}
	if got <= 0 {
		return false
	}
	return math.Abs(want-got) <= math.Max(want*0.02, 90)
}

// copyOnlyCaps returns the caps a replacement's video must be copyable for
// when video transcoding is disabled (nil otherwise).
func (s *Server) copyOnlyCaps(profile *hlsClientCaps) *hlsClientCaps {
	cfg := s.settings()
	if profile == nil || !cfg.VideoCopyOnly() {
		return nil
	}
	caps := *profile
	caps.VideoRanges = map[string][]string{}
	for codec, ranges := range profile.VideoRanges {
		caps.VideoRanges[codec] = append([]string(nil), ranges...)
	}
	caps.restrict(cfg.CopyHEVC, cfg.CopyHDR, cfg.CopyDolbyVision, 0)
	return &caps
}

func (s *Server) sourceFailed(path string) bool {
	if s.deps.SourceFailure == nil || path == "" {
		return false
	}
	_, failed := s.deps.SourceFailure(path)
	return failed
}

// --- detection ---------------------------------------------------------------

// checkSourceTrouble looks at what mediastorm knows about the session's
// source (and HLS session hlsID, if any).
func (s *Server) checkSourceTrouble(sess *playSession, hlsID string) {
	sess.mu.Lock()
	status := sess.status
	settling := false
	if hlsID != "" {
		now := time.Now()
		settling = now.Sub(sess.hlsCreated[hlsID]) < segmentStallGrace || now.Sub(sess.seekAt) < segmentStallGrace
	}
	sess.mu.Unlock()
	if status == nil || status.StreamPath == "" {
		return
	}
	if s.deps.SourceFailure != nil {
		if reason, failed := s.deps.SourceFailure(status.StreamPath); failed {
			s.noteSourceTrouble(sess, "source failure: "+reason, true)
			return
		}
	}
	if hlsID == "" || s.deps.HLSSourceHealth == nil {
		return
	}
	health, ok := s.deps.HLSSourceHealth(hlsID)
	if !ok {
		return
	}
	switch {
	case health.ContentFailure != "":
		s.noteSourceTrouble(sess, "source failure: "+health.ContentFailure, true)
	case health.UpstreamStatus != 0:
		s.noteSourceTrouble(sess, "source answered "+strconv.Itoa(health.UpstreamStatus), true)
	case health.FatalError != "":
		s.noteSourceTrouble(sess, "stream unplayable: "+health.FatalError, true)
	case health.RecoveryExhausted:
		s.noteSourceTrouble(sess, "source keeps failing", true)
	case settling:
		// FFmpeg (re)starts: a slow first read or a missing first segment is
		// expected.
	case health.SourceBlockedFor >= sourceBlockedStall:
		s.noteSourceTrouble(sess, "source stalled for "+health.SourceBlockedFor.Round(time.Second).String(), false)
	case !health.Completed && time.Since(health.LastSegmentTimeout) < segmentTimeoutFresh && time.Since(health.PreviousSegmentTimeout) < segmentTimeoutFresh:
		s.noteSourceTrouble(sess, "segments timed out", false)
	}
}

// segmentRequested notes a segment request of an HLS session the client was
// handed: a jump in segment numbers is a seek (FFmpeg restarts there).
func (s *Server) segmentRequested(sess *playSession, file string) {
	n, ok := segmentNumber(file)
	if !ok {
		return
	}
	sess.mu.Lock()
	if sess.lastSegment > 0 && (n+1 < sess.lastSegment || n+1 > sess.lastSegment+3) {
		sess.seekAt = time.Now()
	}
	sess.lastSegment = n + 1
	sess.mu.Unlock()
}

// noteSegmentResult judges one segment response: an error, or a first byte
// only after segmentStallTTFB (wait is the time to the first byte, or until
// the client gave up; status 0 when nothing was sent), is a stall, two
// within segmentStallWindow are trouble. A segment served in time shows the
// stream plays (a stall that passed does not switch). dropped: the client
// gave up on the request (a seek, an aborted prefetch); mediastorm answers
// those with an error, so only the wait counts.
func (s *Server) noteSegmentResult(sess *playSession, hlsID, file string, status int, wait time.Duration, dropped bool) {
	if _, ok := segmentNumber(file); !ok {
		return
	}
	now := time.Now()
	sess.mu.Lock()
	settling := now.Sub(sess.hlsCreated[hlsID]) < segmentStallGrace || now.Sub(sess.seekAt) < segmentStallGrace
	failed := (status >= 400 && !dropped) || wait >= segmentStallTTFB
	if !failed && status != 0 && !dropped {
		sess.healthyAt = now
	}
	stalls := 0
	if failed && !settling {
		kept := sess.stalls[:0]
		for _, at := range sess.stalls {
			if now.Sub(at) < segmentStallWindow {
				kept = append(kept, at)
			}
		}
		sess.stalls = append(kept, now)
		stalls = len(sess.stalls)
	}
	sess.mu.Unlock()
	if stalls >= segmentStallsToAct {
		s.noteSourceTrouble(sess, strconv.Itoa(stalls)+" segments stalled", false)
	}
}

// segmentNumber parses "segment12.ts" / "segment12.m4s".
func segmentNumber(file string) (int, bool) {
	rest, ok := strings.CutPrefix(file, "segment")
	if !ok {
		return 0, false
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(rest[:end])
	return n, err == nil && end > 0
}

// noteReportedTrouble checks a progress report: mediastorm's view of the
// source, and for direct streams the stream tracker's recommendation (the
// signals mediastorm's own players act on). prev is the state before this
// report.
func (s *Server) noteReportedTrouble(p *principal, sess *playSession, rep playbackReport, prev *playState) {
	if !s.migratable(sess) {
		return
	}
	sess.mu.Lock()
	hlsID, direct, status := sess.currentHLS, sess.directAt, sess.status
	// A progressive direct stream is often one long request: running counts
	// as recent.
	directRunning := len(sess.direct) > 0
	moved := prev != nil && prev.PositionTicks != nil && rep.PositionTicks != nil && *prev.PositionTicks != *rep.PositionTicks
	if moved && !rep.IsPaused && hlsID == "" {
		sess.healthyAt = time.Now() // a direct stream that plays
	}
	sess.mu.Unlock()
	s.checkSourceTrouble(sess, hlsID)
	if s.deps.MigrationRequested == nil || rep.PositionTicks == nil ||
		(!directRunning && (direct.IsZero() || time.Since(direct) > playingReportWindow)) {
		return
	}
	// Clients do not report buffering: a position that did not move while
	// playing is a stall.
	buffering := prev != nil && !prev.Paused && !rep.IsPaused && prev.PositionTicks != nil &&
		*prev.PositionTicks == *rep.PositionTicks && time.Since(prev.At) >= reportedStallGap
	s.askTracker(sess, status, ticksToSeconds(*rep.PositionTicks), rep.IsPaused, buffering)
}

// askTracker consumes the stream tracker's recommendation for a direct stream.
func (s *Server) askTracker(sess *playSession, status *playback.PrequeueStatusResponse, position float64, paused, buffering bool) {
	mediaType, itemID := s.trackerIdentity(sess)
	if mediaType == "" || status == nil {
		return
	}
	reason, migrate := s.deps.MigrationRequested(sess.ProfileID, models.PlaybackProgressUpdate{
		MediaType: mediaType, ItemID: itemID, SourcePath: status.StreamPath,
		Position: position, IsPaused: paused, IsBuffering: buffering,
	})
	if migrate {
		terminal := reason == "backend-source-failure" || reason == "backend-provider-unavailable"
		s.noteSourceTrouble(sess, "mediastorm: "+reason, terminal)
	}
}

// trackerIdentity is the media type and item ID the bridge's streams carry
// (addMediaMetadata), which the stream tracker keys playbacks by.
func (s *Server) trackerIdentity(sess *playSession) (string, string) {
	switch sess.Ref.Kind {
	case refMovie:
		return "movie", titleFromRef(sess.Ref).source()
	case refEpisode:
		return "episode", sess.Ref.Source
	}
	return "", ""
}

// --- cutting over --------------------------------------------------------------

// cutoverReady says whether the session's stream should now fail so the
// client asks for the replacement: one is ready, the viewer is not paused,
// enough of the title is left, and a stall (unlike a broken source) still
// goes on: seen within migrationTroubleFresh and nothing played well since.
// Once the stream was made to fail, it keeps failing until the client asks
// again, for at most migrationInjectLimit. Only clients that answer a failed
// stream with a new PlaybackInfo get it failed.
func (s *Server) cutoverReady(sess *playSession) bool {
	if sess == nil || !s.migratable(sess) {
		return false
	}
	sess.mu.Lock()
	state, owner := sess.state, sess.owner
	duration := sess.duration
	sess.mu.Unlock()
	if state == nil || state.Paused {
		return false // not playing (yet), or paused: never interrupt
	}
	if !retriesViaPlaybackInfo(owner) {
		return false
	}
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	if s.migrations == nil {
		return false
	}
	rec := s.migrations[migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID)]
	if rec == nil || rec.sess != sess || rec.next == nil || rec.exhausted || rec.gaveUp {
		return false
	}
	if rec.stallPassed() {
		return false // the stall passed
	}
	if rec.duration > 0 {
		duration = rec.duration
	}
	if duration > 0 && state.PositionTicks != nil && duration-ticksToSeconds(*state.PositionTicks) < migrationMinRemaining.Seconds() {
		return false
	}
	now := time.Now()
	if !rec.injected {
		log.Printf("[jellyfin-bridge] switch: failing the stream of %s so the client picks up %q (%s)", sess.ItemID, rec.nextRel.Title, rec.reason)
		rec.injectedAt = now
	} else if now.Sub(rec.injectedAt) > migrationInjectLimit {
		log.Printf("[jellyfin-bridge] switch: %s did not ask for %q within %s; letting the stream of %s play on", sess.DeviceID, rec.nextRel.Title, migrationInjectLimit, sess.ItemID)
		rec.injected, rec.gaveUp = false, true
		return false
	}
	rec.injected, rec.at = true, now
	return true
}

// stallPassed says whether the trouble was a stall that is over: not seen
// within migrationTroubleFresh, or the stream played well since. Callers
// hold migrationMu.
func (rec *migration) stallPassed() bool {
	if rec.terminal || rec.injected {
		return false
	}
	var healthyAt time.Time
	if rec.sess != nil {
		rec.sess.mu.Lock()
		healthyAt = rec.sess.healthyAt
		rec.sess.mu.Unlock()
	}
	return time.Since(rec.troubleAt) > migrationTroubleFresh || !rec.troubleAt.After(healthyAt)
}

// switchingFrom says whether the bridge is replacing the session's release:
// a failure the client reports for it is not the client's fault.
func (s *Server) switchingFrom(sess *playSession) bool {
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	if s.migrations == nil {
		return false
	}
	rec := s.migrations[migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID)]
	return rec != nil && rec.sess == sess && (rec.injected || rec.terminal)
}

// --- handing over -----------------------------------------------------------

// migrateOnPlaybackInfo hands out the prepared replacement, if any, as a new
// play session. It is called for the automatic version and preset versions;
// req's track indexes and position are adjusted to the new release. waited
// is how long it waited for a replacement still being prepared.
func (s *Server) migrateOnPlaybackInfo(ctx context.Context, p *principal, itemID string, ref itemRef, sourceID, presetID string, req *playbackInfoRequest) (sess *playSession, waited time.Duration) {
	if s.inSyncPlay(p) {
		return nil, 0
	}
	key := migrationKey(p.Profile.ID, p.Client.DeviceID, itemID)
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	rec := s.migrationLocked(key)
	if rec == nil || rec.presetID != presetID {
		return nil, 0
	}
	if h := rec.handover; h != nil && time.Since(h.at) < handoverRepeatWindow {
		if s.plays.contains(h.sess.ID) {
			h.sess.mu.Lock()
			status, probe := h.sess.status, h.sess.probe
			h.sess.mu.Unlock()
			mapRequestTracks(req, nil, h.from, h.fromProbe, status, probe)
			req.AllowVideoCopy = nil
			return h.sess, 0
		}
	}
	if rec.preparing && rec.terminal {
		// The stream broke for good and the client is retrying: the release
		// being prepared beats handing out the broken one again, as long as
		// the client waits that long.
		done, start := rec.done, time.Now()
		s.migrationMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		case <-time.After(resolveWaitFor(p, migrationHandoverWait)):
		}
		waited = time.Since(start)
		s.migrationMu.Lock()
	}
	if s.migrations[key] != rec || rec.next == nil || rec.exhausted ||
		rec.stallPassed() {
		return nil, waited // nothing ready, or a stall that passed: the release stays
	}
	if s.sourceFailed(rec.next.StreamPath) {
		// The replacement broke while waiting: prepare another one.
		rec.paths = append(rec.paths, rec.next.StreamPath)
		rec.next, rec.nextProbe, rec.nextRel = nil, nil, release{}
		return nil, waited
	}
	old := rec.sess
	if old != nil && !rec.terminal && !rec.injected && s.plays.contains(old.ID) && old.playing() {
		// A stall the bridge has not acted on, and the old session still
		// plays: this PlaybackInfo is not a retry after a failure but an
		// audio/subtitle switch, a seek or another tab on the same device.
		// Switching release here would stop the old stream (even when
		// paused) without the client asking for it.
		return nil, waited
	}
	var oldState *playState
	var oldProbe *mediaProbe
	prequeueID := ""
	if old != nil {
		if !s.migratable(old) {
			return nil, waited
		}
		old.mu.Lock()
		if old.state != nil {
			st := *old.state
			oldState = &st
		}
		oldProbe, prequeueID = old.probe, old.prequeueID
		old.mu.Unlock()
	}
	if req.StartTimeTicks == nil && oldState != nil && oldState.PositionTicks != nil {
		req.StartTimeTicks = oldState.PositionTicks
	}
	if rec.duration > 0 && req.StartTimeTicks != nil && rec.duration-ticksToSeconds(*req.StartTimeTicks) < migrationMinRemaining.Seconds() {
		return nil, waited
	}
	next := *rec.next // the session gets its own copy
	from := rec.failed
	nextProbe, nextRel := rec.nextProbe, rec.nextRel

	// The same media source ID: clients match the answer to the source they
	// asked for. The prequeue stays the session's, so a later switch adopts
	// into it too.
	sess = &playSession{
		ID:            randomHex(16),
		MediaSourceID: sourceID,
		ItemID:        itemID,
		ProfileID:     p.Profile.ID,
		DeviceID:      p.Client.DeviceID,
		Ref:           ref,
		PresetID:      presetID,
		rankGen:       s.rankingGeneration(),
		prequeueID:    prequeueID,
		status:        &next,
		probe:         nextProbe,
		duration:      next.Duration,
		owner:         p,
		hls:           map[string]string{},
		hlsFiles:      map[string]string{},
		hlsOwners:     map[string]bool{},
	}
	if old != nil {
		old.mu.Lock()
		sess.caps = old.caps
		sess.audioPick.picked, sess.subtitlePick.picked = old.audioPick.picked, old.subtitlePick.picked
		old.mu.Unlock()
	}
	if nextProbe != nil && nextProbe.path != next.StreamPath {
		sess.probe = nil
	}
	audioFrom, subtitleFrom := mapRequestTracks(req, oldState, from, oldProbe, &next, nextProbe)
	// A viewer's pick stays a pick on the new release; a default stays a
	// default (and is not remembered for the series).
	if !sess.audioPick.picked && req.AudioStreamIndex != nil {
		sess.audioPick = pickState{server: intPtr(*req.AudioStreamIndex)}
	}
	if !sess.subtitlePick.picked && req.SubtitleStreamIndex != nil {
		sess.subtitlePick = pickState{server: intPtr(*req.SubtitleStreamIndex)}
	}
	// The client disallowing stream copy is its reaction to the failure the
	// bridge injected, not to a copy that failed.
	req.AllowVideoCopy = nil

	now := time.Now()
	rec.switches++
	rec.lastSwitch, rec.at = now, now
	if name := uncopyableReleaseName(from); name != "" && !skipsRelease(rec.names, name) {
		rec.names = append(rec.names, name)
	}
	rec.handover = &migrationHandover{sess: sess, from: from, fromProbe: oldProbe, at: now}
	rec.sess, rec.failed, rec.duration = sess, &next, next.Duration
	if rec.duration <= 0 && nextProbe != nil {
		rec.duration = nextProbe.DurationSeconds
	}
	rec.next, rec.nextProbe, rec.nextRel = nil, nil, release{}
	rec.injected, rec.gaveUp, rec.terminal, rec.reason, rec.troubleAt = false, false, false, "", time.Time{}

	// Swapped under migrationMu: a concurrent PlaybackInfo for the item
	// finds the replacement, never the old session about to be stopped.
	s.plays.add(sess)
	if old != nil {
		s.plays.remove(old.ID)
	}
	go func() {
		if old != nil {
			s.cancelDirectStreams(old)
			s.stopHLS(context.Background(), p, old)
		}
		if prequeueID != "" {
			s.adoptMigration(p, prequeueID, nextRel, &next)
		}
	}()
	s.adoptAutoPick(p, itemID, presetID, &next, nextProbe)
	log.Printf("[jellyfin-bridge] switch %d for %s (%s): %q -> %q at %s, audio %s -> %s, subtitle %s -> %s, session %s",
		rec.switches, itemID, p.Client.Client, uncopyableReleaseName(from), nextRel.Title, ticksOrDash(req.StartTimeTicks),
		intOrDash(audioFrom), intOrDash(req.AudioStreamIndex), intOrDash(subtitleFrom), intOrDash(req.SubtitleStreamIndex), sess.ID)
	return sess, waited
}

// mapRequestTracks maps the client's track indexes (or, without them, the
// last reported ones) from the old release onto the new one; an index
// without a match is dropped so the new release's default applies. It
// returns the indexes it mapped from.
func mapRequestTracks(req *playbackInfoRequest, reported *playState, from *playback.PrequeueStatusResponse, fromProbe *mediaProbe, to *playback.PrequeueStatusResponse, toProbe *mediaProbe) (audioFrom, subtitleFrom *int) {
	audioFrom, subtitleFrom = req.AudioStreamIndex, req.SubtitleStreamIndex
	if reported != nil {
		if audioFrom == nil {
			audioFrom = reported.Audio
		}
		if subtitleFrom == nil {
			subtitleFrom = reported.Subtitle
		}
	}
	req.AudioStreamIndex, req.SubtitleStreamIndex = nil, nil
	if audioFrom != nil {
		if idx, ok := mapTrack(audioTrackDescs(from, fromProbe), audioTrackDescs(to, toProbe), *audioFrom); ok {
			req.AudioStreamIndex = intPtr(idx)
		}
	}
	if subtitleFrom != nil {
		if idx, ok := mapTrack(subtitleTrackDescs(from), subtitleTrackDescs(to), *subtitleFrom); ok {
			req.SubtitleStreamIndex = intPtr(idx)
		}
	}
	return audioFrom, subtitleFrom
}

func ticksOrDash(v *int64) string {
	if v == nil {
		return "-"
	}
	return strconv.FormatFloat(ticksToSeconds(*v), 'f', 0, 64) + "s"
}

// adoptAutoPick makes the automatic pick of the item (for this device and
// preset) the replacement, so playing it again does not go back to the
// failed release.
func (s *Server) adoptAutoPick(p *principal, itemID, presetID string, status *playback.PrequeueStatusResponse, probe *mediaProbe) {
	key := deviceKey(p) + "|" + itemID + "|" + presetID
	s.autoPicks.mu.Lock()
	defer s.autoPicks.mu.Unlock()
	if _, ok := s.autoPicks.byKey[key]; !ok {
		return
	}
	done := make(chan struct{})
	close(done)
	published := *status
	s.autoPicks.byKey[key] = &autoPick{done: done, status: &published, probe: probe, at: time.Now(), gen: s.rankingGeneration()}
}

// adoptMigration tells mediastorm's prequeue about the switch, as its own
// players do: a later reuse of the prequeue plays the replacement, and the
// switched-to release counts for Prefer Same Release. A prequeue mediastorm
// dropped for the failed path (the usual case for a content failure) has
// nothing to adopt.
func (s *Server) adoptMigration(p *principal, prequeueID string, r release, status *playback.PrequeueStatusResponse) {
	if s.deps.Handlers.AdoptMigration == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var result models.NZBResult
	_ = json.Unmarshal(r.Result, &result)
	body, _ := json.Marshal(map[string]any{"streamPath": status.StreamPath, "result": result, "fileSize": status.FileSize})
	req := internalRequest(ctx, p, http.MethodPost, "/api/playback/prequeue/"+prequeueID+"/adopt-migration", body, map[string]string{"prequeueID": prequeueID})
	code, err := callJSON(s.deps.Handlers.AdoptMigration, req, nil)
	switch {
	case err == nil:
	case code == http.StatusNotFound:
		if trackLogs {
			log.Printf("[jellyfin-bridge] switch: prequeue %s is gone; nothing to adopt %q into", prequeueID, r.Title)
		}
	default:
		log.Printf("[jellyfin-bridge] switch: adopting %q into prequeue %s: %v", r.Title, prequeueID, err)
	}
}

// --- track mapping ------------------------------------------------------------

// trackDesc describes an audio or subtitle track for matching across releases.
type trackDesc struct {
	index      int
	lang       string
	codec      string
	channels   int
	forced     bool
	bitmap     bool
	commentary bool
}

func isCommentary(title string) bool {
	return strings.Contains(strings.ToLower(title), "commentary")
}

func audioTrackDescs(status *playback.PrequeueStatusResponse, probe *mediaProbe) []trackDesc {
	if status == nil {
		return nil
	}
	out := make([]trackDesc, 0, len(status.AudioTracks))
	for _, a := range status.AudioTracks {
		d := trackDesc{index: a.Index, lang: trackLanguage(a.Language), codec: strings.ToLower(a.Codec), commentary: isCommentary(a.Title)}
		if probe != nil {
			for _, pa := range probe.AudioStreams {
				if pa.Index == a.Index {
					d.channels = pa.Channels
				}
			}
		}
		out = append(out, d)
	}
	return out
}

func subtitleTrackDescs(status *playback.PrequeueStatusResponse) []trackDesc {
	if status == nil {
		return nil
	}
	out := make([]trackDesc, 0, len(status.SubtitleTracks))
	for _, sub := range status.SubtitleTracks {
		out = append(out, trackDesc{index: subtitleTrackIndex(sub), lang: trackLanguage(sub.Language), codec: strings.ToLower(sub.Codec),
			forced: sub.Forced, bitmap: sub.IsBitmap, commentary: isCommentary(sub.Title)})
	}
	return out
}

// mapTrack finds the track of to that matches track idx of from: the same
// language first, then forced and commentary alike, then (audio) the
// closest channel count and the same codec, (subtitles) text or bitmap
// alike. -1 (off) stays -1. false: no match, the new release's default
// applies.
func mapTrack(from, to []trackDesc, idx int) (int, bool) {
	if idx < 0 {
		return -1, true
	}
	var src *trackDesc
	for i := range from {
		if from[i].index == idx {
			src = &from[i]
			break
		}
	}
	if src == nil || len(to) == 0 {
		return 0, false
	}
	best, bestScore := -1, math.MinInt
	for _, c := range to {
		if src.lang != "" && src.lang != "und" && c.lang != src.lang {
			continue
		}
		score := 0
		if c.forced == src.forced {
			score += 1000
		}
		if c.commentary == src.commentary {
			score += 1000
		}
		if c.bitmap == src.bitmap {
			score += 100
		}
		if src.channels > 0 && c.channels > 0 {
			score -= 10 * absInt(c.channels-src.channels)
		}
		if c.codec == src.codec {
			score += 5
		}
		if score > bestScore {
			best, bestScore = c.index, score
		}
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// --- direct streams -------------------------------------------------------------

// trackDirectStream registers a running direct stream of the session so a
// switch can cut it; the returned func unregisters it.
func (sess *playSession) trackDirectStream(cancel context.CancelFunc) func() {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.direct == nil {
		sess.direct = map[int]context.CancelFunc{}
	}
	sess.directSeq++
	id := sess.directSeq
	sess.direct[id] = cancel
	sess.directAt = time.Now()
	return func() {
		sess.mu.Lock()
		delete(sess.direct, id)
		sess.directAt = time.Now()
		sess.mu.Unlock()
	}
}

// cancelDirectStreams cuts the session's running direct streams.
func (s *Server) cancelDirectStreams(sess *playSession) {
	sess.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(sess.direct))
	for _, cancel := range sess.direct {
		cancels = append(cancels, cancel)
	}
	sess.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// reportsWhilePlaying says whether the client reports progress every few
// seconds while (and only while) it plays, so its silence means buffering:
// Android TV.
func reportsWhilePlaying(p *principal) bool {
	return p != nil && strings.Contains(strings.ToLower(p.Client.Client), "android tv")
}

// retriesViaPlaybackInfo says whether the client answers a failed stream by
// asking PlaybackInfo again: jellyfin-web (changeStream) and Android TV.
// Other players retry the same URL or stop, so failing their stream would
// only cut playback.
func retriesViaPlaybackInfo(p *principal) bool {
	if p == nil {
		return false
	}
	c := strings.ToLower(p.Client.Client)
	return strings.Contains(c, "jellyfin web") || strings.Contains(c, "android tv")
}

// watchDirectStream checks a running direct stream every few seconds: for a
// broken source, for the stream tracker's recommendation while a client that
// reports while playing has gone quiet, and cuts the stream once a
// replacement is ready.
func (s *Server) watchDirectStream(ctx context.Context, sess *playSession, status *playback.PrequeueStatusResponse) {
	ticker := time.NewTicker(directWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !s.migratable(sess) {
			continue
		}
		s.checkSourceTrouble(sess, "")
		sess.mu.Lock()
		state, owner := sess.state, sess.owner
		sess.mu.Unlock()
		if s.deps.MigrationRequested != nil && reportsWhilePlaying(owner) && state != nil && !state.Paused && state.PositionTicks != nil && time.Since(state.At) >= directReportSilence {
			s.askTracker(sess, status, ticksToSeconds(*state.PositionTicks), false, true)
		}
		if s.cutoverReady(sess) {
			s.cancelDirectStreams(sess)
			return
		}
	}
}

// timingWriter notes the status and the time of the first byte of a
// forwarded response.
type timingWriter struct {
	http.ResponseWriter
	status    int
	firstByte time.Time
}

func (w *timingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status, w.firstByte = code, time.Now()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *timingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status, w.firstByte = http.StatusOK, time.Now()
	}
	return w.ResponseWriter.Write(b)
}

func (w *timingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
