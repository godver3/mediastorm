package handlers

import (
	"context"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/models"
)

// StreamTracker tracks active video streams for monitoring
type StreamTracker struct {
	streams       map[string]*TrackedStream
	recentlyEnded map[string]recentlyEndedStream
	// slotTotals accumulates bytes per playback slot across its range requests.
	slotTotals    map[string]*playbackSlotTotals
	stopPlaybacks map[string]time.Time
	// blockedPlaybacks refuses new stream requests for a stopped playback for a
	// short window. Unlike stopPlaybacks it is not consumed by a heartbeat, so a
	// player that ignores the heartbeat signal still loses its stream.
	blockedPlaybacks map[string]time.Time
	migrationSignals map[string]playbackMigrationSignal
	// Direct-link playbacks bypass the backend transport; see direct_link_playback.go.
	directLinkGrants    map[string]directLinkGrant
	directLinkPlaybacks map[string]*DirectLinkPlayback
	mu                  sync.RWMutex
	counter             uint64
	playbackObserver    PlaybackActivityObserver
	// externalSlots lists playbacks the tracker never sees transport for
	// (VOD HLS sessions); see SetExternalSlotSource.
	externalSlots func() []ExternalPlaybackSlot
}

// ExternalPlaybackSlot is a VOD playback served outside the tracked transport
// (an HLS session), counted toward the VOD stream limits.
type ExternalPlaybackSlot struct {
	SlotKey   string
	ProfileID string
	AccountID string
}

// SetExternalSlotSource registers the playbacks counted in addition to the
// tracked streams. It is called without the tracker's lock held.
func (t *StreamTracker) SetExternalSlotSource(source func() []ExternalPlaybackSlot) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.externalSlots = source
}

func (t *StreamTracker) externalSlotSnapshot() []ExternalPlaybackSlot {
	t.mu.RLock()
	source := t.externalSlots
	t.mu.RUnlock()
	if source == nil {
		return nil
	}
	return source()
}

// slotFilter selects the playbacks one limit scope counts.
type slotFilter struct {
	stream   func(*TrackedStream) bool
	direct   func(*DirectLinkPlayback) bool
	external func(ExternalPlaybackSlot) bool
}

// countsTowardVODSlots leaves out Live TV relays (they have their own provider
// limit) and the server's own loopback reads, which are not playbacks.
func countsTowardVODSlots(s *TrackedStream) bool {
	if s.IsLive {
		return false
	}
	if strings.TrimSpace(s.ProfileID) == "" && strings.TrimSpace(s.ProfileName) == "" {
		if ip := net.ParseIP(strings.TrimSpace(s.ClientIP)); ip != nil && ip.IsLoopback() {
			return false
		}
	}
	return true
}

// playbackSlotTotals carries one playback's transfer across the many short
// range requests a native player makes, so the dashboard can report the
// playback's bytes and sustained throughput rather than one request's.
type playbackSlotTotals struct {
	endedBytes      int64
	lastSeen        time.Time
	lastSampleBytes int64
	lastSampleNanos int64
	throughputBps   int64
}

// PlaybackSlotStats is one playback's transfer totals across its requests.
type PlaybackSlotStats struct {
	BytesStreamed int64
	ThroughputBps int64
}

type recentlyEndedStream struct {
	stream  *TrackedStream
	endedAt time.Time
	// terminated marks a stream an admin cut off; it never lingers on the dashboard.
	terminated bool
}

type playbackMigrationSignal struct {
	reason    string
	expiresAt time.Time
}

func playbackMigrationSignalPriority(reason string) int {
	switch strings.TrimSpace(reason) {
	case "backend-source-failure":
		return 5
	case "backend-provider-unavailable":
		return 4
	case "backend-starvation":
		return 3
	case "backend-low-throughput":
		return 2
	case "backend-delivery-starvation":
		return 1
	default:
		return 0
	}
}

// TrackedStream represents an active direct video stream
type TrackedStream struct {
	ID   string
	Path string
	// clientPath is the source path as the player names it, when that differs
	// from Path (an external URL is tracked after its query is re-encoded).
	// Player heartbeats report this form, so matching must accept it too.
	clientPath  string
	Filename    string
	ClientIP    string
	ClientID    string
	ProfileID   string
	ProfileName string
	AccountID   string
	// IsLive marks a Live TV relay. It counts against the provider's live limit
	// (live_usage_slots.go), not the VOD stream limits.
	IsLive          bool
	StartTime       time.Time
	LastActivity    time.Time
	BytesStreamed   int64
	ContentLength   int64
	RangeStart      int64
	RangeEnd        int64
	Method          string
	UserAgent       string
	ViaShareLink    bool // stream authenticated by a one-time share link
	MediaMetadata   StreamMediaMetadata
	SharePosition   float64
	ShareDuration   float64
	SharePercent    float64
	ShareUpdatedAt  time.Time
	SharePaused     bool
	ShareBuffering  bool
	ThroughputBps   int64 // instantaneous transfer rate in bits/sec (snapshot on read)
	cancel          context.CancelFunc
	bytesCounter    *int64
	activityCounter *int64 // unix nanos of last byte transfer, updated atomically
	// heartbeatNanos is the unix nanos of the last player heartbeat matched to
	// this stream (atomic); it keeps a paused playback's slot (stream_slot_idle.go).
	heartbeatNanos int64
	// Rolling throughput sample state, updated atomically (independent of mu).
	lastSampleBytes int64
	lastSampleNanos int64
	throughputBps   int64
	// Upstream health is kept separate from dashboard/client throughput. The
	// proxy handlers feed only time spent inside provider Read calls, so native
	// player backpressure cannot manufacture a low-throughput signal.
	requiredBps                   int64
	upstreamHealthLowSamples      int32
	upstreamHealthLastSignalNanos int64
}

// throughputSampleInterval is the minimum window between throughput samples.
// A guard plus CAS makes sampling safe regardless of how many callers
// (REST + multiple SSE connections) read the tracker concurrently.
const throughputSampleInterval = 2 * time.Second

// throughputSmoothingTau is the time constant for the exponentially-weighted
// moving average of transfer rate. Byte delivery is bursty (a window may catch a
// full burst or an idle gap), so a raw per-window rate bounces between ~0 and the
// peak. Smoothing over ~this many seconds of observed data yields a steady,
// representative speed instead. Larger = smoother but slower to react.
const throughputSmoothingTau = 20 * time.Second

// sampleThroughput updates an exponentially-weighted moving average of the
// bits/sec transfer rate from a cumulative byte counter, and returns the smoothed
// rate. It mutates the provided sample-state pointers atomically, so callers may
// hold an RLock (or no lock) — all access here is via atomics, not the mutex.
//
// The EWMA averages over the observed transfer period rather than reporting a
// single window's delta, so steady playback reads a stable number even though the
// underlying delivery arrives in bursts.
func sampleThroughput(bytesNow int64, lastBytes, lastNanos, outBps *int64) int64 {
	nowNanos := time.Now().UnixNano()
	prevNanos := atomic.LoadInt64(lastNanos)
	if prevNanos == 0 {
		// Seed the baseline on first observation; no rate yet.
		if atomic.CompareAndSwapInt64(lastNanos, 0, nowNanos) {
			atomic.StoreInt64(lastBytes, bytesNow)
		}
		return atomic.LoadInt64(outBps)
	}
	elapsed := nowNanos - prevNanos
	if elapsed < int64(throughputSampleInterval) {
		return atomic.LoadInt64(outBps)
	}
	// Claim this window so concurrent callers don't double-sample. The winner is
	// the sole writer of lastBytes/outBps for this window.
	if !atomic.CompareAndSwapInt64(lastNanos, prevNanos, nowNanos) {
		return atomic.LoadInt64(outBps)
	}
	prevBytes := atomic.SwapInt64(lastBytes, bytesNow)
	deltaBytes := bytesNow - prevBytes
	if deltaBytes < 0 {
		deltaBytes = 0
	}
	// Instantaneous rate over this window (float to avoid overflow at Gbps rates).
	windowBps := float64(deltaBytes) * 8 * float64(time.Second) / float64(elapsed)

	prev := atomic.LoadInt64(outBps)
	if prev <= 0 {
		// First real measurement: seed directly so the display converges quickly
		// instead of ramping up from zero.
		smoothed := int64(windowBps)
		atomic.StoreInt64(outBps, smoothed)
		return smoothed
	}
	// Time-based EWMA so the smoothing is consistent regardless of how long the
	// gap between samples was: alpha = 1 - e^(-elapsed/tau).
	alpha := 1 - math.Exp(-float64(elapsed)/float64(throughputSmoothingTau))
	smoothed := int64(float64(prev) + alpha*(windowBps-float64(prev)))
	if smoothed < 0 {
		smoothed = 0
	}
	atomic.StoreInt64(outBps, smoothed)
	return smoothed
}

// throughputSamplerInterval is how often the background sampler refreshes each
// active stream's throughput EWMA so the dashboard shows live speeds immediately
// on open, even when no dashboard was connected to drive sampling.
const throughputSamplerInterval = 5 * time.Second

const (
	// Client-write throughput is deliberately dashboard-only. HTTP writes are
	// paced by the native player's demand and buffer backpressure. Provider Read
	// service rate, by contrast, directly measures whether the source can keep up.
	upstreamHealthMinRequiredBps     = int64(1_000_000)
	upstreamHealthHeadroom           = 1.25
	upstreamHealthLowSamples         = int32(2)
	upstreamHealthSignalCooldown     = 30 * time.Second
	migrationPreparationBufferRunway = 15.0
)

// SampleThroughput refreshes the throughput EWMA for every active direct stream.
// Work is proportional to the number of active streams (a few atomics + one
// exp() each), so it is effectively free when there are none.
func (t *StreamTracker) SampleThroughput() {
	t.mu.RLock()
	for _, s := range t.streams {
		if s.bytesCounter == nil {
			continue
		}
		sampleThroughput(atomic.LoadInt64(s.bytesCounter), &s.lastSampleBytes, &s.lastSampleNanos, &s.throughputBps)
	}
	t.mu.RUnlock()
}

// StartThroughputSampler launches a background goroutine that keeps each active
// stream's throughput EWMA warm regardless of whether a dashboard is connected.
// It samples both direct streams (this tracker) and HLS sessions every
// throughputSamplerInterval. Because the per-tick cost scales with the number of
// active streams and is negligible (microseconds even for dozens of streams), the
// ticker simply no-ops when nothing is streaming.
func StartThroughputSampler(ctx context.Context, hls *HLSManager) {
	go func() {
		ticker := time.NewTicker(throughputSamplerInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				globalStreamTracker.SampleThroughput()
				if hls != nil {
					hls.SampleThroughput()
				}
			}
		}
	}()
}

// StreamUsageSummary represents the current stream usage for an account or profile.
type StreamUsageSummary struct {
	CurrentStreams   int  `json:"currentStreams"`
	MaxStreams       int  `json:"maxStreams"`
	AvailableStreams int  `json:"availableStreams"`
	AtLimit          bool `json:"atLimit"`
}

// Global stream tracker instance
var globalStreamTracker = &StreamTracker{
	streams:          make(map[string]*TrackedStream),
	stopPlaybacks:    make(map[string]time.Time),
	migrationSignals: make(map[string]playbackMigrationSignal),
}

const playbackStopSignalDuration = 2 * time.Minute

// playbackStreamBlockDuration is how long stream requests for a stopped
// playback are refused. Short, so the user can start the title again soon after.
const playbackStreamBlockDuration = 45 * time.Second
const playbackMigrationSignalDuration = 30 * time.Second
const playbackNotificationTeardownGrace = 30 * time.Second

// dashboardLingerGrace is how long the latest ended request of a playback slot
// is kept so the dashboard can list it between range requests. Players with
// large read-ahead buffers (low-bitrate files especially) can go minutes
// between requests; the dashboard only shows a lingering stream while the
// playback heartbeat is fresh, so this just bounds memory.
const dashboardLingerGrace = 15 * time.Minute

// GetStreamTracker returns the global stream tracker
func GetStreamTracker() *StreamTracker {
	return globalStreamTracker
}

// AddPlaybackActivityObserver registers one more consumer of matched playback
// activity. See playbackObserverFanout for why there is more than one.
func (t *StreamTracker) AddPlaybackActivityObserver(observer PlaybackActivityObserver) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.playbackObserver = addPlaybackObserver(t.playbackObserver, observer)
	t.mu.Unlock()
}

// AssociateClientWithPlayback binds the authenticated app client sending a
// playback heartbeat to its active direct transport connections. Older native
// app bundles did not include clientId in the media URL, even though their API
// heartbeats carry X-Client-ID, so the dashboard could not resolve a device.
func (t *StreamTracker) AssociateClientWithPlayback(userID string, update models.PlaybackProgressUpdate, clientID string) int {
	if t == nil || strings.TrimSpace(clientID) == "" {
		return 0
	}
	targetKey := playbackControlKey(userID, update.MediaType, update.ItemID)
	if targetKey == "" {
		return 0
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	matched := 0
	for _, stream := range t.streams {
		matches := false
		for _, key := range streamPlaybackControlKeys(stream) {
			if key == targetKey {
				matches = true
				break
			}
		}
		if !matches {
			continue
		}
		if update.SourcePath != "" && !stream.matchesSourcePath(update.SourcePath) {
			continue
		}
		stream.ClientID = strings.TrimSpace(clientID)
		matched++
	}
	return matched
}

// ObservePlaybackActivity matches a player heartbeat to the most recently
// active direct stream before forwarding it to the notification observer.
func (t *StreamTracker) ObservePlaybackActivity(userID string, update models.PlaybackProgressUpdate, percentWatched float64) int {
	if t == nil {
		return 0
	}
	targetKey := playbackControlKey(userID, update.MediaType, update.ItemID)

	t.mu.RLock()
	observer := t.playbackObserver
	var best *TrackedStream
	heartbeatAt := time.Now()
	for _, stream := range t.streams {
		matches := false
		for _, key := range streamPlaybackControlKeys(stream) {
			if key == targetKey {
				matches = true
				break
			}
		}
		if !matches {
			continue
		}
		if update.SourcePath != "" && !stream.matchesSourcePath(update.SourcePath) {
			continue
		}
		stream.markHeartbeat(heartbeatAt)
		if best == nil || stream.LastActivity.After(best.LastActivity) {
			best = stream
		}
	}
	if best == nil {
		now := time.Now()
		var bestEndedAt time.Time
		for _, ended := range t.recentlyEnded {
			if ended.stream == nil || now.Sub(ended.endedAt) > playbackNotificationTeardownGrace {
				continue
			}
			matches := false
			for _, key := range streamPlaybackControlKeys(ended.stream) {
				if key == targetKey {
					matches = true
					break
				}
			}
			if !matches {
				continue
			}
			if update.SourcePath != "" && !ended.stream.matchesSourcePath(update.SourcePath) {
				continue
			}
			if best == nil || ended.endedAt.After(bestEndedAt) {
				best = ended.stream
				bestEndedAt = ended.endedAt
			}
		}
	}
	if best != nil {
		// Native players open multiple short-lived byte-range connections for a
		// single playback. Key notifications like the consolidated Active
		// Streams row, not by an individual transport connection.
		update.PlaybackSessionID = "direct:" + trackedStreamSlotKey(best)
		update.ClientID = best.ClientID
		// A player that reported no source path still has one: the request this
		// heartbeat was matched to names it. Consumers that must reach the source
		// again, rather than merely name it, depend on that.
		if strings.TrimSpace(update.SourcePath) == "" {
			update.SourcePath = best.Path
		}
		update = enrichPlaybackUpdateFromStream(update, best.MediaMetadata)
	}
	t.mu.RUnlock()
	if observer == nil || best == nil {
		return 0
	}
	go observer.HandlePlaybackUpdate(userID, update, percentWatched)
	return 1
}
