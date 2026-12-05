package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/liveusage"
)

// Live TV provider slots.
//
// A provider limit (LiveSettings.MaxStreams, or a source's own) caps the
// connections the server holds open to one provider bucket. Every kind of live
// playback takes a slot: HLS sessions, direct relays (/live/stream and the
// Stalker ticket relay), a direct tune the client has been handed but not yet
// opened (a reservation), and recordings. Viewers on the same channel share
// one provider connection, so they share one slot (keyed by upstream key).
//
// collectLiveSlots is the single counter: the tune-in check and the admin
// dashboard both read it, so the two can't disagree.

// liveDirectReservationTTL is how long a direct tune holds its slot before the
// client opens the stream it was handed.
const liveDirectReservationTTL = 30 * time.Second

// liveAdmissionMu makes "count the bucket, then take a slot" atomic, so two
// tunes at the same moment can't both pass at max-1.
var liveAdmissionMu sync.Mutex

type liveDirectEntry struct {
	Provider    string
	BucketKey   string
	UpstreamKey string
	ProfileID   string
	ProfileName string
	// ExpiresAt is set on a reservation; an open connection has none.
	ExpiresAt time.Time
}

type liveDirectRegistry struct {
	mu      sync.Mutex
	seq     uint64
	entries map[string]liveDirectEntry
}

var liveDirectStreams = &liveDirectRegistry{entries: map[string]liveDirectEntry{}}

func (r *liveDirectRegistry) add(entry liveDirectEntry) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := "ld" + strconv.FormatUint(r.seq, 10)
	entry.Provider = normalizeLiveProvider(entry.Provider)
	r.entries[id] = entry
	return id
}

// reserve holds a slot for a direct tune until the client opens it.
func (r *liveDirectRegistry) reserve(entry liveDirectEntry) string {
	entry.ExpiresAt = time.Now().Add(liveDirectReservationTTL)
	return r.add(entry)
}

// takeOver replaces a reservation (if any) with the open connection's entry,
// returning the new entry's ID.
func (r *liveDirectRegistry) takeOver(reservation string, entry liveDirectEntry) string {
	r.remove(reservation)
	entry.ExpiresAt = time.Time{}
	return r.add(entry)
}

// claimReservation removes a live reservation made for profileID and reports
// whether there was one: the tune was already admitted.
func (r *liveDirectRegistry) claimReservation(id, profileID string) bool {
	if id == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[id]
	if !ok || entry.ExpiresAt.IsZero() || time.Now().After(entry.ExpiresAt) || entry.ProfileID != strings.TrimSpace(profileID) {
		return false
	}
	delete(r.entries, id)
	return true
}

func (r *liveDirectRegistry) remove(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	delete(r.entries, id)
	r.mu.Unlock()
}

func (r *liveDirectRegistry) snapshot() map[string]liveDirectEntry {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]liveDirectEntry, len(r.entries))
	for id, entry := range r.entries {
		if !entry.ExpiresAt.IsZero() && now.After(entry.ExpiresAt) {
			delete(r.entries, id)
			continue
		}
		out[id] = entry
	}
	return out
}

// liveSlot is one provider connection in use.
type liveSlot struct {
	Key         string // connections with the same key share a slot
	Provider    string
	BucketKey   string
	ProfileID   string
	ProfileName string
}

// liveRecordingResolver maps an active recording to the target it records from.
type liveRecordingResolver func(rec liveusage.ActiveRecording) (liveStreamTarget, bool)

// collectLiveSlots lists every provider slot in use, one entry per slot.
func collectLiveSlots(hls *HLSManager, resolveRecording liveRecordingResolver) []liveSlot {
	byKey := map[string]liveSlot{}
	put := func(slot liveSlot) {
		if existing, ok := byKey[slot.Key]; ok && existing.ProfileID != "" {
			return
		}
		byKey[slot.Key] = slot
	}

	if hls != nil {
		hls.mu.RLock()
		for _, session := range hls.sessions {
			session.mu.RLock()
			if session.IsLive && !session.Completed {
				provider := normalizeLiveProvider(session.LiveProvider)
				bucket := strings.TrimSpace(session.LiveBucket)
				if bucket == "" {
					bucket = provider + ":default"
				}
				key := session.LiveUpstreamKey
				if key == "" {
					key = "hls:" + session.ID
				}
				put(liveSlot{Key: key, Provider: provider, BucketKey: bucket,
					ProfileID: strings.TrimSpace(session.ProfileID), ProfileName: strings.TrimSpace(session.ProfileName)})
			}
			session.mu.RUnlock()
		}
		hls.mu.RUnlock()
	}

	for id, entry := range liveDirectStreams.snapshot() {
		key := entry.UpstreamKey
		if key == "" {
			key = "direct:" + id
		}
		bucket := strings.TrimSpace(entry.BucketKey)
		if bucket == "" {
			bucket = entry.Provider + ":default"
		}
		put(liveSlot{Key: key, Provider: entry.Provider, BucketKey: bucket,
			ProfileID: entry.ProfileID, ProfileName: entry.ProfileName})
	}

	if resolveRecording != nil {
		for _, rec := range liveusage.GetTracker().ListRecordings() {
			target, ok := resolveRecording(rec)
			if !ok {
				continue
			}
			put(liveSlot{Key: "recording:" + rec.ID, Provider: normalizeLiveProvider(target.Provider),
				BucketKey: strings.TrimSpace(target.BucketKey), ProfileID: rec.ProfileID})
		}
	}

	slots := make([]liveSlot, 0, len(byKey))
	for _, slot := range byKey {
		slots = append(slots, slot)
	}
	return slots
}

// liveBucketUsage counts the slots in target's bucket and whether upstreamKey
// already holds one there (a viewer joining it takes no new slot).
func liveBucketUsage(slots []liveSlot, target liveStreamTarget, upstreamKey string) (current int, alreadyHeld bool) {
	provider := normalizeLiveProvider(target.Provider)
	bucket := strings.TrimSpace(target.BucketKey)
	for _, slot := range slots {
		if slot.Provider != provider || (bucket != "" && slot.BucketKey != bucket) {
			continue
		}
		current++
		if upstreamKey != "" && slot.Key == upstreamKey {
			alreadyHeld = true
		}
	}
	return current, alreadyHeld
}

func liveUsageSummaryFor(target liveStreamTarget, current int) LiveUsageSummary {
	provider := normalizeLiveProvider(target.Provider)
	available := 0
	atLimit := false
	if target.MaxStreams > 0 {
		available = max(target.MaxStreams-current, 0)
		atLimit = current >= target.MaxStreams
	}
	return LiveUsageSummary{
		Provider:         provider,
		CurrentStreams:   current,
		MaxStreams:       target.MaxStreams,
		AvailableStreams: available,
		AtLimit:          atLimit,
		Providers: []LiveProviderUsageEntry{{
			Provider: provider, Current: current, Max: target.MaxStreams, Available: available, AtLimit: atLimit,
		}},
	}
}

// pickLiveStreamTargetForStream finds the source a stream comes from: the
// requested source ID, else the channel ID's "source:" prefix, else the
// source whose host serves the stream URL, else the first source.
func pickLiveStreamTargetForStream(targets []liveStreamTarget, sourceID, channelID, streamURL string) liveStreamTarget {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID != "" && sourceID != "all" {
		for _, target := range targets {
			if target.SourceID == sourceID {
				return target
			}
		}
	}
	if channelID = strings.TrimSpace(channelID); channelID != "" {
		for _, target := range targets {
			if target.SourceID != "" && strings.HasPrefix(channelID, target.SourceID+":") {
				return target
			}
		}
	}
	if host := hostnameOf(streamURL); host != "" {
		for _, target := range targets {
			for _, candidate := range target.Hosts {
				if candidate == host {
					return target
				}
			}
		}
	}
	return pickLiveStreamTarget(targets, "")
}

// hostnameOf returns the lower-case host without port (an HDHomeRun lineup
// and its streams use different ports on one host).
func hostnameOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
}

func liveTargetHosts(raw ...string) []string {
	var hosts []string
	seen := map[string]bool{}
	for _, value := range raw {
		if host := hostnameOf(value); host != "" && !seen[host] {
			seen[host] = true
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// admitLiveConnection registers an open direct connection, checking the
// provider limit unless the tune already reserved its slot (reservation) or
// the connection joins one already open (joined). It returns the entry's ID,
// to remove when the connection closes, or ok=false at the limit.
func admitLiveConnection(hls *HLSManager, resolveRecording liveRecordingResolver, target liveStreamTarget, entry liveDirectEntry, reservation string, joined bool) (string, LiveUsageSummary, bool) {
	liveAdmissionMu.Lock()
	defer liveAdmissionMu.Unlock()
	if liveDirectStreams.claimReservation(reservation, entry.ProfileID) || joined || target.MaxStreams <= 0 {
		return liveDirectStreams.takeOver("", entry), LiveUsageSummary{}, true
	}
	current, held := liveBucketUsage(collectLiveSlots(hls, resolveRecording), target, entry.UpstreamKey)
	usage := liveUsageSummaryFor(target, current)
	if usage.AtLimit && !held {
		return "", usage, false
	}
	return liveDirectStreams.takeOver("", entry), usage, true
}

// writeLiveStreamLimitReached answers a tune refused at the provider limit.
func writeLiveStreamLimitReached(w http.ResponseWriter, target liveStreamTarget, usage LiveUsageSummary) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"code":           "LIVE_STREAM_LIMIT_REACHED",
		"message":        fmt.Sprintf("%s stream limit reached (%d/%d)", strings.ToUpper(normalizeLiveProvider(target.Provider)), usage.CurrentStreams, usage.MaxStreams),
		"provider":       usage.Provider,
		"bucket":         target.BucketName,
		"currentStreams": usage.CurrentStreams,
		"maxStreams":     usage.MaxStreams,
		"available":      usage.AvailableStreams,
		"atLimit":        usage.AtLimit,
	})
}
