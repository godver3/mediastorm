package handlers

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Live timeshift: a live HLS session that keeps the last LiveTuningSettings.TimeshiftWindow of the
// channel listed and on disk, so a player can pause it or seek back inside that window and return
// to the edge. Clients ask for it with `timeshift=1` on /live/hls/start; the window is the admin's
// Live TV setting (config.LiveSettings.TimeshiftWindow, 30 minutes by default).
//
// An ordinary live session lists a short sliding window and prunes segments just behind what the
// player has fetched (deleteOldLiveTransmuxSegments): a paused player would find its position gone
// within a couple of minutes. A timeshift session instead
//   - has FFmpeg list enough segments to cover the window, so the stitched playlist never misses a
//     segment between two playlist polls, however long the player waits between them;
//   - trims the stitched playlist by duration (the window), not by entry count;
//   - deletes only segments that have left the window, whatever the player has fetched. A player
//     that stops polling leaves the listed window behind; segments older than the window then go
//     by age, so the directory cannot grow without bound.
//
// The session stays up while the player is paused because keepalives count as activity for the
// idle timeout (KeepAlive refreshes LastSegmentRequest).

// timeshiftPruneMarginSegments are kept below the window's first segment for a player's in-flight
// fetch of the segment that has just left the playlist.
const timeshiftPruneMarginSegments = 10

// timeshiftPruneAgeSlack is added to the window before a segment is deleted by age alone.
const timeshiftPruneAgeSlack = 5 * time.Minute

// timeshiftHLSListSize is FFmpeg's -hls_list_size for a timeshift window: every segment of the
// window at the shortest segment FFmpeg cuts (hls_time 2 s), with slack for shorter cuts.
func timeshiftHLSListSize(window time.Duration) int {
	return int(window.Seconds()/2) + liveNativeHLSListSize
}

// applyTimeshiftListSize rewrites the -hls_list_size value of live output args for a timeshift
// window; args are returned unchanged when the window is zero.
func applyTimeshiftListSize(args []string, window time.Duration) []string {
	if window <= 0 {
		return args
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-hls_list_size" {
			args[i+1] = strconv.Itoa(timeshiftHLSListSize(window))
			break
		}
	}
	return args
}

// applyTimeshiftAudio re-encodes a native timeshift session's audio to stereo AAC; video stays
// copied. Timeshift is the Android TV tune path: before it, those clients tuned direct and the
// /live/stream transmux always delivered stereo AAC. Copying the channel's own AC3/E-AC3/MP2
// instead left older Fire TVs silent (passthrough to a TV that can't take it, under the
// player's sub-1x timeshift speed). Args are returned unchanged with no window.
func applyTimeshiftAudio(args []string, window time.Duration) []string {
	if window <= 0 {
		return args
	}
	return liveStereoAACAudio(args)
}

// liveStereoAACAudio swaps an output's audio copy for timeshiftAudioArgs.
func liveStereoAACAudio(args []string) []string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-c:a" && args[i+1] == "copy" {
			out := make([]string, 0, len(args)+6)
			out = append(out, args[:i]...)
			out = append(out, timeshiftAudioArgs...)
			return append(out, args[i+2:]...)
		}
	}
	return args
}

// liveCopyAudio swaps an output's audio encode (the compatibility encode's or the stereo AAC of
// timeshiftAudioArgs) back to a copy: audio transcoding is disabled.
func liveCopyAudio(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "-c:a" && i+1 < len(args) && args[i+1] != "copy" {
			out = append(out, "-c:a", "copy")
			i++
			// Drop the encoder's own options that follow it.
			for i+2 < len(args) && (args[i+1] == "-ac" || args[i+1] == "-b:a" || args[i+1] == "-ar") {
				i += 2
			}
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// timeshiftAudioArgs match the /live/stream transmux's audio (liveTransmuxOutput).
var timeshiftAudioArgs = []string{"-c:a", "aac", "-ac", "2", "-b:a", "128k", "-ar", "48000"}

// trimLivePlaylistWindow drops the oldest stitched entries beyond the session's window: a count
// (liveNativeHLSListSize) for an ordinary live session, a duration for a timeshift one. A
// timeshift session never trims below liveNativeHLSListSize entries. Caller holds session.mu.
func trimLivePlaylistWindow(session *HLSSession) {
	window := session.LiveTuning.TimeshiftWindow
	trimCount := 0
	if window <= 0 {
		trimCount = len(session.livePlaylistWindow) - liveNativeHLSListSize
	} else {
		trimCount = timeshiftTrimCount(session.livePlaylistWindow, window)
		// Backlog segments also leave before their source drops them (hls_live_backlog.go).
		trimCount = max(trimCount, expiredLiveBacklogEntries(session, time.Now()))
	}
	// Copied segments a browser could not decode leave once the session encodes (hls_live_web_copy.go).
	trimCount = max(trimCount, liveEntriesBeforeEncode(session))
	if trimCount <= 0 {
		return
	}
	for _, removed := range session.livePlaylistWindow[:trimCount] {
		if removed.Discontinuity {
			session.liveDiscontinuitySequence++
		}
	}
	session.livePlaylistWindow = append([]livePlaylistEntry(nil), session.livePlaylistWindow[trimCount:]...)
}

// timeshiftTrimCount is how many of the oldest entries lie beyond the window. The newest
// liveNativeHLSListSize always stay.
func timeshiftTrimCount(entries []livePlaylistEntry, window time.Duration) int {
	retained := 0.0
	keep := 0
	for i := len(entries) - 1; i >= 0; i-- {
		retained += entries[i].Duration
		if retained > window.Seconds() && keep >= liveNativeHLSListSize {
			break
		}
		keep++
	}
	return len(entries) - keep
}

// liveIdleTimeout is how long a live session may go without requests before it is stopped: longer
// for a paused timeshift session (liveIdleTimeoutPaused) whose player still sends keepalives
// (the last within liveKeepAliveFresh). Caller holds session.mu.
func liveIdleTimeout(session *HLSSession) time.Duration {
	if session.isTimeshiftSession() && session.PlaybackPaused && time.Since(session.lastKeepAlive) <= liveKeepAliveFresh {
		return liveIdleTimeoutPaused
	}
	return hlsIdleTimeout
}

// isTimeshiftSession reports whether the session keeps a timeshift window.
func (s *HLSSession) isTimeshiftSession() bool {
	return s != nil && s.IsLive && s.LiveTuning.TimeshiftWindow > 0
}

// pruneTimeshiftSegments deletes the session's segment files that have left the window: those
// numbered below the stitched playlist's first entry (less a margin), and those a player that no
// longer polls would leave behind: not in the window as it is by now, and older than it plus
// timeshiftPruneAgeSlack. Age alone does not tell: a listed segment gets as old when the source
// pauses, when its segments are long, or when the system clock is set forward.
func (m *HLSManager) pruneTimeshiftSegments(session *HLSSession) {
	if !session.isTimeshiftSession() {
		return
	}
	session.mu.RLock()
	outputDir := session.OutputDir
	sessionID := session.ID
	window := session.LiveTuning.TimeshiftWindow
	entries := append([]livePlaylistEntry(nil), session.livePlaylistWindow...)
	session.mu.RUnlock()

	firstListed := -1
	if len(entries) > 0 {
		firstListed = entries[0].MediaSequence
	}
	// What FFmpeg has listed since the last poll moves the window on. Segments of a run that began
	// and ended in between are in neither list, and no playlist will name them again.
	if content, err := os.ReadFile(filepath.Join(outputDir, "stream.m3u8")); err == nil {
		for _, entry := range parseLivePlaylist(string(content)).Entries {
			if len(entries) == 0 || entry.MediaSequence > entries[len(entries)-1].MediaSequence {
				entries = append(entries, entry)
			}
		}
	}
	newest := -1
	inWindow := make(map[int]bool, len(entries))
	for _, entry := range entries[timeshiftTrimCount(entries, window):] {
		inWindow[entry.MediaSequence] = true
		newest = entry.MediaSequence
	}
	leftWindow := func(number int) bool { return number <= newest && !inWindow[number] }

	cutoff := firstListed - timeshiftPruneMarginSegments
	deleted := pruneTimeshiftSegmentFiles(outputDir, cutoff, leftWindow, time.Now().Add(-(window + timeshiftPruneAgeSlack)))
	if deleted > 0 {
		log.Printf("[hls] session %s: deleted %d timeshift segments (window=%s, first listed=%d)",
			sessionID, deleted, window, firstListed)
	}
}

// pruneTimeshiftSegmentFiles removes segment%d.ts files numbered below `cutoff` (none when cutoff
// is negative), and those that left the window and were last written before `olderThan`, returning
// how many it removed.
func pruneTimeshiftSegmentFiles(outputDir string, cutoff int, leftWindow func(number int) bool, olderThan time.Time) int {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return 0
	}
	deleted := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "segment") || !strings.HasSuffix(name, ".ts") {
			continue
		}
		var number int
		if _, err := fmt.Sscanf(name, "segment%d.ts", &number); err != nil {
			continue
		}
		expired := cutoff >= 0 && number < cutoff
		if !expired && leftWindow(number) {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			expired = info.ModTime().Before(olderThan)
		}
		if expired && os.Remove(filepath.Join(outputDir, name)) == nil {
			deleted++
		}
	}
	return deleted
}
