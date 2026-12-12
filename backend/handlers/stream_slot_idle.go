package handlers

import (
	"context"
	"log"
	"sync/atomic"
	"time"
)

// streamSlotIdleTimeout is how long an open transport request keeps its
// stream-limit slot without moving bytes or receiving a player heartbeat.
// A paused player keeps its slot through its (paused) progress heartbeats; a
// connection whose player went away (app killed, remote link dropped) stops
// both, and must not hold a slot until the TCP connection finally dies, which
// can take days. Before this, such connections were hidden from the dashboard
// after 60 s yet still counted, so the server reported "at limit" with one
// visible stream and refused every new playback.
const streamSlotIdleTimeout = 3 * time.Minute

// streamReapIdleTimeout is how long an idle, heartbeat-less transport is left
// open before the reaper cancels it and drops it from the tracker.
const streamReapIdleTimeout = 30 * time.Minute

const streamReapInterval = time.Minute

// lastSlotActivity is the latest sign of life for a tracked stream: its start,
// a byte transfer, or a player heartbeat matched to it.
func (s *TrackedStream) lastSlotActivity() time.Time {
	latest := s.StartTime
	if s.LastActivity.After(latest) {
		latest = s.LastActivity
	}
	if s.activityCounter != nil {
		if nanos := atomic.LoadInt64(s.activityCounter); nanos > 0 {
			if t := time.Unix(0, nanos); t.After(latest) {
				latest = t
			}
		}
	}
	if nanos := atomic.LoadInt64(&s.heartbeatNanos); nanos > 0 {
		if t := time.Unix(0, nanos); t.After(latest) {
			latest = t
		}
	}
	return latest
}

// holdsSlot reports whether the stream still counts toward the VOD limits.
func (s *TrackedStream) holdsSlot(now time.Time) bool {
	return now.Sub(s.lastSlotActivity()) <= streamSlotIdleTimeout
}

// markHeartbeat records a player heartbeat for the stream (safe under RLock).
func (s *TrackedStream) markHeartbeat(now time.Time) {
	atomic.StoreInt64(&s.heartbeatNanos, now.UnixNano())
}

// ReapIdleStreams cancels and drops VOD transports with no bytes and no
// heartbeat for streamReapIdleTimeout. It returns how many it removed.
func (t *StreamTracker) ReapIdleStreams(now time.Time) int {
	if t == nil {
		return 0
	}
	var cancels []context.CancelFunc
	reaped := 0
	t.mu.Lock()
	for id, s := range t.streams {
		if s.IsLive || now.Sub(s.lastSlotActivity()) <= streamReapIdleTimeout {
			continue
		}
		log.Printf("[stream-tracker] reaping idle stream id=%s profile=%q client=%s file=%q idle=%s",
			id, s.ProfileName, s.ClientIP, s.Filename, now.Sub(s.lastSlotActivity()).Round(time.Second))
		if s.cancel != nil {
			cancels = append(cancels, s.cancel)
		}
		t.rememberEndedStreamLocked(s, now)
		delete(t.streams, id)
		reaped++
	}
	t.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return reaped
}

// StartIdleStreamReaper runs ReapIdleStreams until ctx is done.
func (t *StreamTracker) StartIdleStreamReaper(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(streamReapInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				t.ReapIdleStreams(now)
			}
		}
	}()
}
