package handlers

import (
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"novastream/internal/requestsecurity"
)

// PlaybackSlotStats returns transfer totals keyed by playback slot
// (trackedStreamSlotKey) for every playback with an open request or one that
// ended within the teardown grace. Throughput is the smoothed rate of the
// slot's cumulative bytes, so idle gaps between range requests don't read as 0.
func (t *StreamTracker) PlaybackSlotStats() map[string]PlaybackSlotStats {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	openBytes := make(map[string]int64, len(t.streams))
	for _, s := range t.streams {
		key := trackedStreamSlotKey(s)
		if key == "" {
			continue
		}
		t.slotTotalsLocked(key, now)
		if s.bytesCounter != nil {
			openBytes[key] += atomic.LoadInt64(s.bytesCounter)
		}
	}
	stats := make(map[string]PlaybackSlotStats, len(t.slotTotals))
	for key, totals := range t.slotTotals {
		if now.Sub(totals.lastSeen) > dashboardLingerGrace {
			delete(t.slotTotals, key)
			continue
		}
		bytes := totals.endedBytes + openBytes[key]
		stats[key] = PlaybackSlotStats{
			BytesStreamed: bytes,
			ThroughputBps: sampleThroughput(bytes, &totals.lastSampleBytes, &totals.lastSampleNanos, &totals.throughputBps),
		}
	}
	return stats
}

// pruneRecentlyEndedLocked drops ended requests past the teardown grace,
// except the latest of each playback slot, which stays for the dashboard
// linger window.
func (t *StreamTracker) pruneRecentlyEndedLocked(now time.Time) {
	latest := make(map[string]string)
	for id, ended := range t.recentlyEnded {
		if ended.stream == nil {
			continue
		}
		key := trackedStreamSlotKey(ended.stream)
		if key == "" {
			continue
		}
		if prevID, ok := latest[key]; !ok || ended.endedAt.After(t.recentlyEnded[prevID].endedAt) {
			latest[key] = id
		}
	}
	keep := make(map[string]struct{}, len(latest))
	for _, id := range latest {
		keep[id] = struct{}{}
	}
	for id, ended := range t.recentlyEnded {
		age := now.Sub(ended.endedAt)
		if ended.stream == nil || age > dashboardLingerGrace {
			delete(t.recentlyEnded, id)
			continue
		}
		if _, ok := keep[id]; !ok && age > playbackNotificationTeardownGrace {
			delete(t.recentlyEnded, id)
		}
	}
}

// GetActiveStreams returns all currently active streams
func (t *StreamTracker) GetActiveStreams() []*TrackedStream {
	t.mu.RLock()
	defer t.mu.RUnlock()

	streams := make([]*TrackedStream, 0, len(t.streams))
	for _, s := range t.streams {
		streams = append(streams, snapshotTrackedStream(s, true))
	}
	return streams
}

// GetLingeringStreams returns streams whose request ended within the dashboard
// linger grace and whose playback has no open request. Native players read the file
// in short range requests with idle gaps between them; the dashboard keeps
// such a playback listed through the gaps while its heartbeat stays fresh.
// At most one stream (the latest to end) is returned per playback slot.
func (t *StreamTracker) GetLingeringStreams() []*TrackedStream {
	t.mu.RLock()
	defer t.mu.RUnlock()

	now := time.Now()
	active := make(map[string]struct{}, len(t.streams))
	for _, s := range t.streams {
		active[trackedStreamSlotKey(s)] = struct{}{}
	}
	latest := make(map[string]recentlyEndedStream)
	for _, ended := range t.recentlyEnded {
		if ended.stream == nil || ended.terminated || now.Sub(ended.endedAt) > dashboardLingerGrace {
			continue
		}
		key := trackedStreamSlotKey(ended.stream)
		if key == "" {
			continue
		}
		if _, ok := active[key]; ok {
			continue
		}
		if prev, ok := latest[key]; !ok || ended.endedAt.After(prev.endedAt) {
			latest[key] = ended
		}
	}
	streams := make([]*TrackedStream, 0, len(latest))
	for _, ended := range latest {
		streams = append(streams, snapshotTrackedStream(ended.stream, false))
	}
	return streams
}

// snapshotTrackedStream copies a stream with its live byte and activity
// counters. sample advances the throughput sampler; an ended stream reports
// its last sampled rate instead.
func snapshotTrackedStream(s *TrackedStream, sample bool) *TrackedStream {
	// Read last activity from atomic counter
	lastActivity := s.StartTime
	if s.activityCounter != nil {
		if nanos := atomic.LoadInt64(s.activityCounter); nanos > 0 {
			lastActivity = time.Unix(0, nanos)
		}
	}
	var bytesNow int64
	if s.bytesCounter != nil {
		bytesNow = atomic.LoadInt64(s.bytesCounter)
	}
	throughput := atomic.LoadInt64(&s.throughputBps)
	if sample {
		throughput = sampleThroughput(bytesNow, &s.lastSampleBytes, &s.lastSampleNanos, &s.throughputBps)
	}
	// Create a copy with current bytes count and activity time
	return &TrackedStream{
		ID:             s.ID,
		Path:           s.Path,
		Filename:       s.Filename,
		ClientIP:       s.ClientIP,
		ClientID:       s.ClientID,
		ProfileID:      s.ProfileID,
		ProfileName:    s.ProfileName,
		AccountID:      s.AccountID,
		StartTime:      s.StartTime,
		LastActivity:   lastActivity,
		BytesStreamed:  bytesNow,
		ContentLength:  s.ContentLength,
		RangeStart:     s.RangeStart,
		RangeEnd:       s.RangeEnd,
		Method:         s.Method,
		UserAgent:      s.UserAgent,
		ViaShareLink:   s.ViaShareLink,
		MediaMetadata:  s.MediaMetadata,
		SharePosition:  s.SharePosition,
		ShareDuration:  s.ShareDuration,
		SharePercent:   s.SharePercent,
		ShareUpdatedAt: s.ShareUpdatedAt,
		SharePaused:    s.SharePaused,
		ShareBuffering: s.ShareBuffering,
		ThroughputBps:  throughput,
	}
}

// Count returns the number of active streams
func (t *StreamTracker) Count() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.streams)
}

// CountPlaybackSlots returns the number of distinct playbacks represented by
// the active stream requests. A single player often opens multiple byte-range
// requests for one media item; those should consume one stream-limit slot.
func (t *StreamTracker) CountPlaybackSlots() int {
	return t.countSlots(slotFilter{})
}

// CountForAccount returns the number of active streams for the given account.
func (t *StreamTracker) CountForAccount(accountID string) int {
	return t.countSlots(accountSlotFilters(accountID))
}

// CountForProfile returns the number of active streams for the given profile.
func (t *StreamTracker) CountForProfile(profileID string) int {
	return t.countSlots(profileSlotFilters(profileID))
}

func (t *StreamTracker) countSlots(filter slotFilter) int {
	external := t.externalSlotSnapshot()
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.countSlotsLocked(filter, external)
}

func accountSlotFilters(accountID string) slotFilter {
	return slotFilter{
		stream:   func(s *TrackedStream) bool { return s.AccountID == accountID },
		direct:   func(d *DirectLinkPlayback) bool { return d.AccountID == accountID },
		external: func(e ExternalPlaybackSlot) bool { return e.AccountID == accountID },
	}
}

func profileSlotFilters(profileID string) slotFilter {
	return slotFilter{
		stream:   func(s *TrackedStream) bool { return s.ProfileID == profileID },
		direct:   func(d *DirectLinkPlayback) bool { return d.ProfileID == profileID },
		external: func(e ExternalPlaybackSlot) bool { return e.ProfileID == profileID },
	}
}

// countSlotsLocked counts distinct playback slots across backend-served
// transport streams, direct-link playbacks and HLS sessions. All share one
// slot key space, so a playback is never counted twice.
func (t *StreamTracker) countSlotsLocked(filter slotFilter, external []ExternalPlaybackSlot) int {
	seen := make(map[string]struct{})
	now := time.Now()
	for _, s := range t.streams {
		if !countsTowardVODSlots(s) || !s.holdsSlot(now) || (filter.stream != nil && !filter.stream(s)) {
			continue
		}
		key := trackedStreamSlotKey(s)
		if key == "" {
			key = s.ID
		}
		seen[key] = struct{}{}
	}
	for _, d := range t.activeDirectLinksLocked(filter.direct) {
		seen[d.SlotKey] = struct{}{}
	}
	for _, e := range external {
		if e.SlotKey == "" || (filter.external != nil && !filter.external(e)) {
			continue
		}
		seen[e.SlotKey] = struct{}{}
	}
	return len(seen)
}

// hasPlaybackSlotLocked reports whether the request belongs to a playback that
// already holds a slot, so re-requests (range reads, re-resolved direct URLs,
// fallback from a direct link to the proxy, an HLS session restarted on seek)
// are not rejected at the limit.
func (t *StreamTracker) hasPlaybackSlotLocked(filter slotFilter, external []ExternalPlaybackSlot, slotKey, path string) bool {
	if slotKey == "" {
		return false
	}
	now := time.Now()
	for _, s := range t.streams {
		if !countsTowardVODSlots(s) || !s.holdsSlot(now) || (filter.stream != nil && !filter.stream(s)) {
			continue
		}
		if trackedStreamSlotKey(s) == slotKey {
			return true
		}
	}
	for _, e := range external {
		if filter.external != nil && !filter.external(e) {
			continue
		}
		if e.SlotKey == slotKey {
			return true
		}
	}
	pathKey := normalizeStreamFailurePath(path)
	for _, d := range t.activeDirectLinksLocked(filter.direct) {
		if d.SlotKey == slotKey {
			return true
		}
		// Clients resolving a direct URL often omit profile/media query
		// parameters, so their request slot key falls back to client IP + path.
		// Match the same source from the same profile or device instead.
		if pathKey != "" && normalizeStreamFailurePath(d.Path) == pathKey &&
			(strings.HasPrefix(slotKey, strings.ToLower(d.ProfileID)+"|") ||
				strings.HasPrefix(slotKey, "ip:"+strings.ToLower(strings.TrimSpace(d.ClientIP))+"|")) {
			return true
		}
	}
	return false
}

// wouldExceed reports whether starting this request would create a new
// playback slot beyond maxStreams in the filtered scope.
func (t *StreamTracker) wouldExceed(r *http.Request, path string, maxStreams int, filter slotFilter) (StreamUsageSummary, bool) {
	if maxStreams <= 0 {
		return StreamUsageSummary{MaxStreams: maxStreams}, false
	}
	external := t.externalSlotSnapshot()

	t.mu.RLock()
	defer t.mu.RUnlock()

	current := t.countSlotsLocked(filter, external)
	usage := StreamUsageSummary{
		CurrentStreams:   current,
		MaxStreams:       maxStreams,
		AvailableStreams: max(maxStreams-current, 0),
		AtLimit:          current >= maxStreams,
	}
	if current < maxStreams {
		return usage, false
	}
	if t.hasPlaybackSlotLocked(filter, external, requestStreamSlotKey(r, path), path) {
		return usage, false
	}
	log.Printf("[stream-limit] refused new playback: %d/%d slots in use path=%q client=%s",
		current, maxStreams, path, getClientIP(r))
	return usage, true
}

// WouldExceedGlobalLimit reports whether starting this request would create a
// new playback slot beyond the global limit.
func (t *StreamTracker) WouldExceedGlobalLimit(r *http.Request, path string, maxStreams int) (StreamUsageSummary, bool) {
	return t.wouldExceed(r, path, maxStreams, slotFilter{})
}

// WouldExceedAccountLimit reports whether starting this request would create a
// new account playback slot beyond the account limit.
func (t *StreamTracker) WouldExceedAccountLimit(r *http.Request, path, accountID string, maxStreams int) (StreamUsageSummary, bool) {
	return t.wouldExceed(r, path, maxStreams, accountSlotFilters(accountID))
}

// WouldExceedProfileLimit reports whether starting this request would create a
// new profile playback slot beyond the profile limit.
func (t *StreamTracker) WouldExceedProfileLimit(r *http.Request, path, profileID string, maxStreams int) (StreamUsageSummary, bool) {
	return t.wouldExceed(r, path, maxStreams, profileSlotFilters(profileID))
}

// GetAccountStreamUsage returns a usage summary for the given account.
func (t *StreamTracker) GetAccountStreamUsage(accountID string, maxStreams int) StreamUsageSummary {
	current := t.CountForAccount(accountID)
	available := 0
	atLimit := false
	if maxStreams > 0 {
		available = maxStreams - current
		if available < 0 {
			available = 0
		}
		atLimit = current >= maxStreams
	}
	return StreamUsageSummary{
		CurrentStreams:   current,
		MaxStreams:       maxStreams,
		AvailableStreams: available,
		AtLimit:          atLimit,
	}
}

// GetProfileStreamUsage returns a usage summary for the given profile.
func (t *StreamTracker) GetProfileStreamUsage(profileID string, maxStreams int) StreamUsageSummary {
	current := t.CountForProfile(profileID)
	available := 0
	atLimit := false
	if maxStreams > 0 {
		available = maxStreams - current
		if available < 0 {
			available = 0
		}
		atLimit = current >= maxStreams
	}
	return StreamUsageSummary{
		CurrentStreams:   current,
		MaxStreams:       maxStreams,
		AvailableStreams: available,
		AtLimit:          atLimit,
	}
}

func generateStreamID(counter uint64) string {
	return time.Now().Format("20060102150405") + "-" + string(rune('A'+counter%26)) + string(rune('0'+counter%10))
}

func getClientIP(r *http.Request) string {
	return requestsecurity.ClientIP(r)
}

// TrackingResponseWriter wraps http.ResponseWriter to track bytes written
type TrackingResponseWriter struct {
	http.ResponseWriter
	bytesWritten *int64
}

// Write tracks bytes written
func (w *TrackingResponseWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		atomic.AddInt64(w.bytesWritten, int64(n))
	}
	return n, err
}
