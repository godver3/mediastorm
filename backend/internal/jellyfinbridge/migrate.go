package jellyfinbridge

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"slices"
	"strings"
	"time"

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
