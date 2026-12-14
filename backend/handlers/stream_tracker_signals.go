package handlers

import (
	"log"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// terminateEndedSlotLocked hides every ended request of a stream's playback
// slot, so an older range request of a stopped playback does not take the
// stopped one's place on the dashboard.
func (t *StreamTracker) terminateEndedSlotLocked(stream *TrackedStream) {
	key := trackedStreamSlotKey(stream)
	for id, ended := range t.recentlyEnded {
		if id == stream.ID || (key != "" && ended.stream != nil && trackedStreamSlotKey(ended.stream) == key) {
			ended.terminated = true
			t.recentlyEnded[id] = ended
		}
	}
}

// GetEndedStream returns a stream whose request ended within the dashboard
// linger grace, as the dashboard still lists it.
func (t *StreamTracker) GetEndedStream(id string) (*TrackedStream, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	ended, ok := t.recentlyEnded[id]
	if !ok || ended.stream == nil || ended.terminated || time.Since(ended.endedAt) > dashboardLingerGrace {
		return nil, false
	}
	return snapshotTrackedStream(ended.stream, false), true
}

// ShouldStopPlayback reports whether the player should stop on its progress heartbeat.
func (t *StreamTracker) ShouldStopPlayback(userID string, update models.PlaybackProgressUpdate) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneStopSignalsLocked()

	key := playbackControlKey(userID, update.MediaType, update.ItemID)
	expiresAt, ok := t.stopPlaybacks[key]
	if !ok || !expiresAt.After(time.Now()) {
		return false
	}
	delete(t.stopPlaybacks, key)
	return true
}

// MarkPlaybackMigration records a short-lived recommendation for the player
// associated with an active stream to switch to its next ranked candidate.
// The recommendation is delivered through the next playback-progress response
// once the player is buffering or reports critically low buffer runway.
func (t *StreamTracker) MarkPlaybackMigration(id, reason string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneMigrationSignalsLocked()

	stream, ok := t.streams[id]
	if !ok {
		return false
	}
	keys := streamPlaybackControlKeys(stream)
	if len(keys) == 0 {
		return false
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "backend-starvation"
	}
	signal := playbackMigrationSignal{reason: reason, expiresAt: time.Now().Add(playbackMigrationSignalDuration)}
	for _, key := range keys {
		t.recordPlaybackMigrationSignalLocked(playbackMigrationKey(key, stream.Path), signal)
	}
	return true
}

// MarkPlaybackMigrationForPath applies a recommendation to every active stream
// reading the normalized path. This lets shared stream-pool readers notify the
// correct player without coupling pool slots to individual HTTP requests.
func (t *StreamTracker) MarkPlaybackMigrationForPath(path, reason string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneMigrationSignalsLocked()

	normalized := normalizeStreamFailurePath(path)
	if normalized == "" {
		return 0
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "backend-starvation"
	}
	signal := playbackMigrationSignal{reason: reason, expiresAt: time.Now().Add(playbackMigrationSignalDuration)}
	marked := 0
	for _, stream := range t.streams {
		if !stream.matchesSourcePath(normalized) {
			continue
		}
		keys := streamPlaybackControlKeys(stream)
		if len(keys) == 0 {
			continue
		}
		for _, key := range keys {
			t.recordPlaybackMigrationSignalLocked(playbackMigrationKey(key, stream.Path), signal)
		}
		marked++
	}
	return marked
}

// ObservePlaybackBandwidth binds the active release's estimated average bitrate
// to matching direct streams. SourcePath keeps an older range request from
// inheriting the replacement source's requirement during a handoff.
func (t *StreamTracker) ObservePlaybackBandwidth(userID string, update models.PlaybackProgressUpdate) int {
	if update.RequiredMbps == nil || *update.RequiredMbps <= 0 || math.IsNaN(*update.RequiredMbps) || math.IsInf(*update.RequiredMbps, 0) {
		return 0
	}
	required := int64(*update.RequiredMbps * 1_000_000)
	if required < upstreamHealthMinRequiredBps {
		return 0
	}
	targetKey := playbackControlKey(userID, update.MediaType, update.ItemID)

	t.mu.RLock()
	defer t.mu.RUnlock()
	matched := 0
	for _, stream := range t.streams {
		matchesPlayback := false
		for _, key := range streamPlaybackControlKeys(stream) {
			if key == targetKey {
				matchesPlayback = true
				break
			}
		}
		if !matchesPlayback {
			continue
		}
		if update.SourcePath != "" && !stream.matchesSourcePath(update.SourcePath) {
			continue
		}

		previous := atomic.SwapInt64(&stream.requiredBps, required)
		materialChange := previous <= 0 || math.Abs(float64(previous-required))/float64(required) > 0.10
		if materialChange {
			atomic.StoreInt32(&stream.upstreamHealthLowSamples, 0)
			atomic.StoreInt64(&stream.upstreamHealthLastSignalNanos, 0)
		}
		matched++
	}
	return matched
}

// ObserveUpstreamThroughput compares one provider-read service window with the
// active release bitrate. activeReadDuration excludes time spent writing to a
// backpressured client, so only a source that cannot serve bytes fast enough can
// arm this predictive signal. Two consecutive deficient windows are required.
func (t *StreamTracker) ObserveUpstreamThroughput(streamID string, bytes int64, activeReadDuration time.Duration) bool {
	if bytes <= 0 || activeReadDuration <= 0 {
		return false
	}

	t.mu.RLock()
	stream := t.streams[streamID]
	t.mu.RUnlock()
	if stream == nil {
		return false
	}
	required := atomic.LoadInt64(&stream.requiredBps)
	if required < upstreamHealthMinRequiredBps {
		atomic.StoreInt32(&stream.upstreamHealthLowSamples, 0)
		return false
	}

	actual := int64(float64(bytes) * 8 * float64(time.Second) / float64(activeReadDuration))
	threshold := int64(float64(required) * upstreamHealthHeadroom)
	if actual >= threshold {
		atomic.StoreInt32(&stream.upstreamHealthLowSamples, 0)
		return false
	}
	if atomic.AddInt32(&stream.upstreamHealthLowSamples, 1) < upstreamHealthLowSamples {
		return false
	}

	nowNanos := time.Now().UnixNano()
	lastSignal := atomic.LoadInt64(&stream.upstreamHealthLastSignalNanos)
	if lastSignal > 0 && time.Duration(nowNanos-lastSignal) < upstreamHealthSignalCooldown {
		return false
	}
	if !atomic.CompareAndSwapInt64(&stream.upstreamHealthLastSignalNanos, lastSignal, nowNanos) {
		return false
	}
	atomic.StoreInt32(&stream.upstreamHealthLowSamples, 0)
	if !t.MarkPlaybackMigration(streamID, "backend-low-throughput") {
		return false
	}
	log.Printf("[stream-migration] sustained upstream underflow detected: streamID=%s actual=%.1fMbps required=%.1fMbps threshold=%.0f%% samples=%d",
		streamID, float64(actual)/1_000_000, float64(required)/1_000_000,
		upstreamHealthHeadroom*100, upstreamHealthLowSamples)
	return true
}

// ShouldMigratePlayback consumes transient recommendations only after the player
// confirms buffer pressure. Terminal source/provider failures are immediately
// actionable because the current request cannot recover normally.
func (t *StreamTracker) ShouldMigratePlayback(userID string, update models.PlaybackProgressUpdate) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneMigrationSignalsLocked()

	controlKey := playbackControlKey(userID, update.MediaType, update.ItemID)
	key, signal, ok := t.playbackMigrationSignalLocked(controlKey, update.SourcePath)
	if !ok || !signal.expiresAt.After(time.Now()) {
		return "", false
	}
	if update.IsPaused {
		return "", false
	}
	terminalSourceFailure := signal.reason == "backend-source-failure" || signal.reason == "backend-provider-unavailable"
	// Transient signals (one slow upstream read, a low-throughput window) only
	// switch a player that is actually stalled. Native players keep a small
	// forward buffer (~16 MB, 4–8 s at 4K), so a low runway alone is normal and
	// switching on it turned brief hiccups the buffer absorbed into migrations.
	if !terminalSourceFailure && !update.IsBuffering {
		return "", false
	}
	if signal.reason == "backend-low-throughput" && update.Position <= 3 {
		return "", false
	}
	delete(t.migrationSignals, key)
	return signal.reason, true
}

// ShouldPreparePlaybackMigration exposes a pending transient recommendation
// without consuming it once the current buffer runway is shrinking. When a
// native player cannot report runway, confirmed upstream health evidence still
// prepares an alternative; the actual handoff remains gated by buffering.
func (t *StreamTracker) ShouldPreparePlaybackMigration(userID string, update models.PlaybackProgressUpdate) (string, bool) {
	if update.IsPaused || update.Position <= 3 {
		return "", false
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneMigrationSignalsLocked()

	controlKey := playbackControlKey(userID, update.MediaType, update.ItemID)
	_, signal, ok := t.playbackMigrationSignalLocked(controlKey, update.SourcePath)
	if !ok || !signal.expiresAt.After(time.Now()) {
		return "", false
	}
	if !update.IsBuffering && update.BufferAhead != nil && *update.BufferAhead > migrationPreparationBufferRunway {
		return "", false
	}
	return signal.reason, true
}

// GetStream returns a copy of a tracked stream.
func (t *StreamTracker) GetStream(id string) (*TrackedStream, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	stream, ok := t.streams[id]
	if !ok {
		return nil, false
	}

	lastActivity := stream.StartTime
	if stream.activityCounter != nil {
		if nanos := atomic.LoadInt64(stream.activityCounter); nanos > 0 {
			lastActivity = time.Unix(0, nanos)
		}
	}

	return &TrackedStream{
		ID:             stream.ID,
		Path:           stream.Path,
		Filename:       stream.Filename,
		ClientIP:       stream.ClientIP,
		ClientID:       stream.ClientID,
		ProfileID:      stream.ProfileID,
		ProfileName:    stream.ProfileName,
		AccountID:      stream.AccountID,
		StartTime:      stream.StartTime,
		LastActivity:   lastActivity,
		BytesStreamed:  atomic.LoadInt64(stream.bytesCounter),
		ContentLength:  stream.ContentLength,
		RangeStart:     stream.RangeStart,
		RangeEnd:       stream.RangeEnd,
		Method:         stream.Method,
		UserAgent:      stream.UserAgent,
		ViaShareLink:   stream.ViaShareLink,
		MediaMetadata:  stream.MediaMetadata,
		SharePosition:  stream.SharePosition,
		ShareDuration:  stream.ShareDuration,
		SharePercent:   stream.SharePercent,
		ShareUpdatedAt: stream.ShareUpdatedAt,
		SharePaused:    stream.SharePaused,
		ShareBuffering: stream.ShareBuffering,
	}, true
}

// UpdateSharePlaybackProgress records a live, in-memory playback heartbeat for
// share-link streams. It intentionally does not persist to watch history.
func (t *StreamTracker) UpdateSharePlaybackProgress(profileID, profileName string, update models.PlaybackProgressUpdate) int {
	t.mu.Lock()
	defer t.mu.Unlock()

	percent := update.PercentWatched
	if percent <= 0 && update.Duration > 0 {
		percent = (update.Position / update.Duration) * 100
	}
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	when := update.Timestamp
	if when.IsZero() {
		when = time.Now()
	}

	target := streamMediaIdentity(StreamMediaMetadata{
		MediaType:     update.MediaType,
		ItemID:        update.ItemID,
		SeasonNumber:  update.SeasonNumber,
		EpisodeNumber: update.EpisodeNumber,
		SeriesID:      update.SeriesID,
		ExternalIDs:   update.ExternalIDs,
	})
	if target.MediaType == "" || target.ID == "" {
		return 0
	}
	targetKeys := make(map[string]struct{}, len(target.CandidateKeys)+1)
	targetKeys[target.Key] = struct{}{}
	for _, key := range target.CandidateKeys {
		targetKeys[key] = struct{}{}
	}

	matches := 0
	for _, stream := range t.streams {
		if !stream.ViaShareLink {
			continue
		}
		if profileID != "" && stream.ProfileID != "" && stream.ProfileID != profileID {
			continue
		}
		if profileName != "" && stream.ProfileName != "" && !strings.EqualFold(stream.ProfileName, profileName) {
			continue
		}
		if !streamMetadataMatchesIdentity(stream.MediaMetadata, target, targetKeys) {
			continue
		}
		stream.SharePosition = update.Position
		stream.ShareDuration = update.Duration
		stream.SharePercent = percent
		stream.ShareUpdatedAt = when
		stream.SharePaused = update.IsPaused
		stream.ShareBuffering = update.IsBuffering
		matches++
	}
	return matches
}

func streamMetadataMatchesIdentity(meta StreamMediaMetadata, target mediaidentity.Identity, targetKeys map[string]struct{}) bool {
	identity := streamMediaIdentity(meta)
	if identity.MediaType != target.MediaType {
		return false
	}
	if _, ok := targetKeys[identity.Key]; ok {
		return true
	}
	for _, key := range identity.CandidateKeys {
		if _, ok := targetKeys[key]; ok {
			return true
		}
	}
	return false
}

// EndStream removes a stream from tracking
func (t *StreamTracker) EndStream(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if stream, ok := t.streams[id]; ok {
		t.rememberEndedStreamLocked(stream, time.Now())
		delete(t.streams, id)
	}
}

// TerminateStream cancels the stream transport when the handler registered a cancel function.
func (t *StreamTracker) TerminateStream(id string) bool {
	t.mu.Lock()
	stream, ok := t.streams[id]
	if !ok {
		t.mu.Unlock()
		return false
	}
	cancel := stream.cancel
	if cancel == nil {
		t.mu.Unlock()
		return false
	}
	t.rememberEndedStreamLocked(stream, time.Now())
	t.terminateEndedSlotLocked(stream)
	delete(t.streams, id)
	t.mu.Unlock()

	cancel()
	return true
}

func (t *StreamTracker) rememberEndedStreamLocked(stream *TrackedStream, now time.Time) {
	if stream == nil {
		return
	}
	t.pruneRecentlyEndedLocked(now)
	if t.recentlyEnded == nil {
		t.recentlyEnded = make(map[string]recentlyEndedStream)
	}
	t.recentlyEnded[stream.ID] = recentlyEndedStream{stream: stream, endedAt: now}
	if key := trackedStreamSlotKey(stream); key != "" {
		totals := t.slotTotalsLocked(key, now)
		if stream.bytesCounter != nil {
			totals.endedBytes += atomic.LoadInt64(stream.bytesCounter)
		}
	}
}

func (t *StreamTracker) slotTotalsLocked(key string, now time.Time) *playbackSlotTotals {
	if t.slotTotals == nil {
		t.slotTotals = make(map[string]*playbackSlotTotals)
	}
	totals, ok := t.slotTotals[key]
	if !ok {
		totals = &playbackSlotTotals{}
		t.slotTotals[key] = totals
	}
	totals.lastSeen = now
	return totals
}
