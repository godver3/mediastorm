package handlers

import (
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// summarizeLiveSegmentDir reports which segmentN.ts files currently exist under a
// session output dir. Used on SEGMENT_TIMEOUT to distinguish "never generated"
// from "generated then deleted / live edge advanced" without listing every file.
func summarizeLiveSegmentDir(outputDir string) string {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return fmt.Sprintf("onDisk=err:%v", err)
	}
	var nums []int
	var otherTS int
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if m := segmentNumRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			nums = append(nums, n)
			continue
		}
		if strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".m4s") {
			otherTS++
		}
	}
	if len(nums) == 0 {
		if otherTS > 0 {
			return fmt.Sprintf("onDisk=0 otherMediaFiles=%d", otherTS)
		}
		return "onDisk=0"
	}
	sort.Ints(nums)
	minN, maxN := nums[0], nums[len(nums)-1]
	// Compact range check: contiguous min..max vs sparse holes.
	expected := maxN - minN + 1
	holes := expected - len(nums)
	return fmt.Sprintf("onDisk=%d min=segment%d max=segment%d holes=%d otherMediaFiles=%d",
		len(nums), minN, maxN, holes, otherTS)
}

// summarizeLivePlaylistState reports media-sequence and the first/last segment
// names currently advertised in stream.m3u8 (if present).
func summarizeLivePlaylistState(outputDir string) string {
	content, err := os.ReadFile(filepath.Join(outputDir, "stream.m3u8"))
	if err != nil {
		return fmt.Sprintf("playlist=err:%v", err)
	}
	mediaSeq := ""
	var segs []string
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
			mediaSeq = strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")
			continue
		}
		if strings.HasPrefix(line, "segment") && (strings.HasSuffix(line, ".ts") || strings.HasSuffix(line, ".m4s")) {
			// Strip query params if any were written into the on-disk playlist
			if idx := strings.IndexByte(line, '?'); idx >= 0 {
				line = line[:idx]
			}
			segs = append(segs, line)
		}
	}
	if mediaSeq == "" {
		mediaSeq = "?"
	}
	switch len(segs) {
	case 0:
		return fmt.Sprintf("playlistBytes=%d mediaSeq=%s segs=0", len(content), mediaSeq)
	case 1:
		return fmt.Sprintf("playlistBytes=%d mediaSeq=%s segs=1 first=%s", len(content), mediaSeq, segs[0])
	default:
		return fmt.Sprintf("playlistBytes=%d mediaSeq=%s segs=%d first=%s last=%s",
			len(content), mediaSeq, len(segs), segs[0], segs[len(segs)-1])
	}
}

type livePlaylistEntry struct {
	MediaSequence int
	URI           string
	ExtInf        string
	Duration      float64
	Discontinuity bool
}

type livePlaylistSnapshot struct {
	Entries               []livePlaylistEntry
	TargetDuration        int
	MediaSequence         int
	DiscontinuitySequence int
	IndependentSegments   bool
}

func parseLivePlaylist(content string) livePlaylistSnapshot {
	lines := strings.Split(content, "\n")
	snapshot := livePlaylistSnapshot{}
	pendingDiscontinuity := false
	pendingExtInf := ""
	pendingDuration := 0.0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#EXT-X-TARGETDURATION:") {
			if td, err := strconv.Atoi(strings.TrimPrefix(trimmed, "#EXT-X-TARGETDURATION:")); err == nil && td > 0 {
				snapshot.TargetDuration = td
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:") {
			if sequence, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:"))); err == nil && sequence >= 0 {
				snapshot.MediaSequence = sequence
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#EXT-X-DISCONTINUITY-SEQUENCE:") {
			if sequence, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-DISCONTINUITY-SEQUENCE:"))); err == nil && sequence >= 0 {
				snapshot.DiscontinuitySequence = sequence
			}
			continue
		}
		if trimmed == "#EXT-X-INDEPENDENT-SEGMENTS" {
			snapshot.IndependentSegments = true
			continue
		}
		if trimmed == "#EXT-X-DISCONTINUITY" {
			pendingDiscontinuity = true
			continue
		}
		if strings.HasPrefix(trimmed, "#EXTINF:") {
			pendingExtInf = strings.TrimPrefix(trimmed, "#EXTINF:")
			durStr := pendingExtInf
			if idx := strings.IndexByte(durStr, ','); idx >= 0 {
				durStr = durStr[:idx]
			}
			if d, err := strconv.ParseFloat(durStr, 64); err == nil && d > 0 {
				pendingDuration = d
			}
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || pendingExtInf == "" || pendingDuration <= 0 {
			continue
		}
		snapshot.Entries = append(snapshot.Entries, livePlaylistEntry{
			MediaSequence: snapshot.MediaSequence + len(snapshot.Entries),
			URI:           trimmed,
			ExtInf:        pendingExtInf,
			Duration:      pendingDuration,
			Discontinuity: pendingDiscontinuity,
		})
		pendingDiscontinuity = false
		pendingExtInf = ""
		pendingDuration = 0
	}
	if snapshot.TargetDuration <= 0 {
		for _, entry := range snapshot.Entries {
			snapshot.TargetDuration = max(snapshot.TargetDuration, int(math.Ceil(entry.Duration)))
		}
	}
	return snapshot
}

func (m *HLSManager) buildSeamlessLivePlaylist(session *HLSSession, onDiskContent string) string {
	snapshot := parseLivePlaylist(onDiskContent)
	if len(snapshot.Entries) == 0 || snapshot.TargetDuration <= 0 {
		return onDiskContent
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	// Until the encode after a switch writes its first segment, the copy run's playlist is still
	// on disk: its entries are not taken in again (nor their discontinuities counted again).
	if session.liveEncodedFrom > 0 {
		kept := snapshot.Entries[:0]
		for _, entry := range snapshot.Entries {
			if entry.MediaSequence >= session.liveEncodedFrom {
				kept = append(kept, entry)
			}
		}
		snapshot.Entries = kept
	}

	// Nothing to take in when the snapshot listed only segments copied before a switch.
	isStaleSnapshot := len(snapshot.Entries) == 0
	switch {
	case isStaleSnapshot:
	case len(session.livePlaylistWindow) == 0 && session.livePlaylistTargetDuration == 0:
		// The first snapshot (a window emptied by a switch to the encode keeps its counters).
		session.livePlaylistTargetDuration = snapshot.TargetDuration
		session.liveDiscontinuitySequence = snapshot.DiscontinuitySequence
	case len(session.livePlaylistWindow) > 0:
		// Ignore stale concurrent reads whose highest segment is below what we already stitched.
		highestInWindow := session.livePlaylistWindow[len(session.livePlaylistWindow)-1].MediaSequence
		highestInSnapshot := snapshot.Entries[len(snapshot.Entries)-1].MediaSequence
		if highestInSnapshot < highestInWindow {
			isStaleSnapshot = true
		}
	}

	if !isStaleSnapshot {
		// Ensure target duration satisfies RFC 8216: must be >= ceil(duration) of every retained segment.
		session.livePlaylistTargetDuration = max(session.livePlaylistTargetDuration, snapshot.TargetDuration)
		for _, entry := range snapshot.Entries {
			session.livePlaylistTargetDuration = max(session.livePlaylistTargetDuration, int(math.Ceil(entry.Duration)))
		}
		session.livePlaylistIndependentSegments = session.livePlaylistIndependentSegments || snapshot.IndependentSegments

		bySequence := make(map[int]int, len(session.livePlaylistWindow))
		for index, entry := range session.livePlaylistWindow {
			bySequence[entry.MediaSequence] = index
		}
		for _, entry := range snapshot.Entries {
			if index, exists := bySequence[entry.MediaSequence]; exists {
				entry.Discontinuity = entry.Discontinuity || session.livePlaylistWindow[index].Discontinuity
				session.livePlaylistWindow[index] = entry
				continue
			}
			bySequence[entry.MediaSequence] = len(session.livePlaylistWindow)
			session.livePlaylistWindow = append(session.livePlaylistWindow, entry)
		}
		sort.Slice(session.livePlaylistWindow, func(i, j int) bool {
			return session.livePlaylistWindow[i].MediaSequence < session.livePlaylistWindow[j].MediaSequence
		})
	}
	// One window for every live target, matching what FFmpeg retains on disk; a timeshift
	// session's is its duration instead (hls_live_timeshift.go).
	trimLivePlaylistWindow(session)
	if len(session.livePlaylistWindow) == 0 {
		// Every listed segment was copied before a switch to the encode, which has not written one
		// yet: an empty live playlist makes players reload rather than play them.
		return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-DISCONTINUITY-SEQUENCE:%d\n",
			max(1, session.livePlaylistTargetDuration), session.liveEncodedFrom, session.liveDiscontinuitySequence)
	}

	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXT-X-VERSION:3\n")
	sb.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", session.livePlaylistTargetDuration))
	sb.WriteString(fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", session.livePlaylistWindow[0].MediaSequence))
	if session.liveDiscontinuitySequence > 0 {
		sb.WriteString(fmt.Sprintf("#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", session.liveDiscontinuitySequence))
	}
	if session.livePlaylistIndependentSegments {
		sb.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	}

	for _, entry := range session.livePlaylistWindow {
		if entry.Discontinuity {
			sb.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		sb.WriteString("#EXTINF:")
		sb.WriteString(entry.ExtInf)
		sb.WriteByte('\n')
		sb.WriteString(entry.URI)
		sb.WriteByte('\n')
	}

	return sb.String()
}

const liveMinimumStartOffsetSeconds = 14

// livePlaylistStartTagAfterBacklog is livePlaylistStartTag for a playlist whose media sequences
// below backlogEnd are a timeshift backlog (hls_live_backlog.go): a player starts in the live
// encode, at its first segment while it is still shorter than the usual start offset, never in the
// backlog (which players would otherwise reach counting back from the edge).
func livePlaylistStartTagAfterBacklog(content string, backlogEnd int) string {
	if backlogEnd <= 0 {
		return livePlaylistStartTag(content)
	}
	snapshot := parseLivePlaylist(content)
	if len(snapshot.Entries) == 0 || snapshot.TargetDuration <= 0 {
		return ""
	}
	// The live encode's own target duration: the backlog's longer source segments raise the
	// playlist's, which would push the start deep into the backlog.
	live, liveTarget, firstLive := 0.0, 0, 0.0
	for _, entry := range snapshot.Entries {
		if entry.MediaSequence >= backlogEnd {
			if live == 0 {
				firstLive = entry.Duration
			}
			live += entry.Duration
			liveTarget = max(liveTarget, int(math.Ceil(entry.Duration)))
		}
	}
	if live <= 0 {
		return ""
	}
	offset := max(liveMinimumStartOffsetSeconds, liveTarget*liveStallTargetDurations)
	if live >= float64(offset) {
		return fmt.Sprintf("#EXT-X-START:TIME-OFFSET=-%d,PRECISE=YES", offset)
	}
	// Inside the first live segment, never on its boundary: rounded up, the offset would pick the
	// last backlog segment.
	start := math.Floor((live-min(0.1, firstLive/2))*1000) / 1000
	return fmt.Sprintf("#EXT-X-START:TIME-OFFSET=-%.3f,PRECISE=YES", start)
}

// RFC 8216 recommends starting an open live playlist at least three target durations behind its
// edge. Keep the historical 14-second latency for two-second Cast transcodes, but derive a deeper
// start for stream-copy sources with long GOPs. Omit the tag until that point exists in the window.
func livePlaylistStartTag(content string) string {
	snapshot := parseLivePlaylist(content)
	if len(snapshot.Entries) == 0 || snapshot.TargetDuration <= 0 {
		return ""
	}
	offset := max(liveMinimumStartOffsetSeconds, snapshot.TargetDuration*liveStallTargetDurations)
	playlistDuration := 0.0
	for _, entry := range snapshot.Entries {
		playlistDuration += entry.Duration
	}
	if playlistDuration < float64(offset) {
		return ""
	}
	return fmt.Sprintf("#EXT-X-START:TIME-OFFSET=-%d,PRECISE=YES", offset)
}

// deleteOldLiveTransmuxSegments removes live .ts segment files that are far behind
// what the player has consumed. Live output omits FFmpeg delete_segments so segments
// stay available for a lagging player's pending fetches; without this cleanup a long
// session would accumulate every segment file ever written.
func (m *HLSManager) deleteOldLiveTransmuxSegments(session *HLSSession, justServedSegment int) {
	if session == nil || justServedSegment < 0 {
		return
	}

	session.mu.RLock()
	outputDir := session.OutputDir
	sessionID := session.ID
	maxRequested := session.MaxSegmentRequested
	lastServed := session.LastSegmentServed
	session.mu.RUnlock()

	highWater := justServedSegment
	if lastServed > highWater {
		highWater = lastServed
	}
	if maxRequested > highWater {
		highWater = maxRequested
	}

	cutoff := highWater - liveNativeSegmentKeepBehind
	if cutoff < 0 {
		return
	}

	deletedCount := 0
	// Enumerate what is actually on disk so a producer that races far ahead before
	// the player's first request cannot strand segments below a bounded numeric scan.
	// Once cleanup has run, this directory remains limited to the retained window.
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "segment") || !strings.HasSuffix(entry.Name(), ".ts") {
			continue
		}
		var segmentNumber int
		if _, err := fmt.Sscanf(entry.Name(), "segment%d.ts", &segmentNumber); err != nil || segmentNumber > cutoff {
			continue
		}
		path := filepath.Join(outputDir, entry.Name())
		if err := os.Remove(path); err == nil {
			deletedCount++
		}
	}
	if deletedCount > 0 {
		log.Printf("[hls] session %s: deleted %d old live transmux segments (highWater=%d, keepBehind=%d, cutoff=%d)",
			sessionID, deletedCount, highWater, liveNativeSegmentKeepBehind, cutoff)
	}
}
