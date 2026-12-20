package jellyfinbridge

import (
	"context"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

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
			s.noteStreamFailure(sess)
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
	if health.ContentFailure != "" || health.UpstreamStatus != 0 || health.FatalError != "" || health.RecoveryExhausted ||
		health.SourceBlockedFor >= sourceBlockedStall {
		// Also while settling, where it is no stall yet (failedStreamRetry).
		s.noteStreamFailure(sess)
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
	if status >= 400 {
		// Also while settling, where it is no stall (failedStreamRetry).
		s.noteStreamFailure(sess)
	}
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

// sourceTroubleRetry says whether the item's stream on the caller's device
// is in trouble the bridge knows of: a replacement being prepared or ready,
// a failure it injected, a source broken for good. A client retrying then
// (jellyfin-web disallows stream copy, then audio copy, then gives up) reacts
// to that, not to a copy it cannot play, and keeps getting copied streams,
// as long as a switch can still come: a broken source with no release or
// switch left keeps the client's fallback, so it can give up.
func (s *Server) sourceTroubleRetry(p *principal, itemID string) bool {
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	rec := s.migrationLocked(migrationKey(p.Profile.ID, p.Client.DeviceID, itemID))
	return rec != nil && (rec.preparing || rec.next != nil || rec.injected || (rec.terminal && rec.switchesLeft()))
}

// switchesLeft says whether the record may switch again: below the switch
// limit and not out of releases. Callers hold migrationMu.
func (rec *migration) switchesLeft() bool {
	return rec.switches < maxMigrationSwitches && !(rec.exhausted && time.Since(rec.exhaustedAt) <= migrationRetryAfter)
}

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
			req.ignoreCopyFallback()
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
		sess.caps, sess.profile = old.caps, old.profile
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
	req.ignoreCopyFallback()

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
