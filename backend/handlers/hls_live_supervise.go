package handlers

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// superviseLiveTranscoding keeps one live session running across upstream failures.
//
// A channel is not a file: the provider drops, the connection resets, FFmpeg falls behind realtime
// or exits, and none of that means the viewer asked to stop. Every consumer of a live session — the
// player, a Cast receiver, a DLNA renderer, the web app — sees the same frozen picture and cannot
// fix it, because only this process owns the FFmpeg and knows the source. So the session is rebuilt
// here, in place: same session ID, same playlist path, appended playlist with a discontinuity at
// the seam, so nothing downstream has to be told anything.
//
// Bounded on purpose. A channel that is simply gone would otherwise restart forever and hold an
// FFmpeg slot; after liveMaxRestarts inside liveRestartWindow the session is left to fail, which is
// what surfaces a dead channel to the user instead of an eternal spinner.
func (m *HLSManager) superviseLiveTranscoding(ctx context.Context, session *HLSSession) error {
	var restarts int
	windowStart := time.Now()
	rebuilding := false
	for {
		resumeFrom := 0
		if rebuilding {
			session.mu.Lock()
			session.Completed = false
			session.FatalError = ""
			session.IdleTimeoutTriggered = false
			session.mu.Unlock()
			// Never into the backlog's media sequences, even before the live part wrote any.
			resumeFrom = max(nextLiveSegmentNumber(session.OutputDir), session.liveBacklogEnd())
		}
		err := m.startLiveTranscoding(ctx, session, resumeFrom)
		if ctx.Err() != nil {
			return nil
		}
		rebuilding = true
		session.mu.RLock()
		idleStopped := session.IdleTimeoutTriggered
		consumed := session.SegmentRequestCount > 0
		stopped := session.Stopped
		session.mu.RUnlock()
		if stopped {
			return nil // CleanupSession, which is about to cancel ctx
		}
		layoutChanged := session.liveLayout.take()
		session.mu.Lock()
		// A copying web run that ended after the session switched to the encode (hls_live_web_copy.go).
		// Read once: a later run that fails before it starts FFmpeg is an ordinary failure.
		switchedToEncode := session.liveRunCopiedWeb && session.webVideoCopyDecided && !session.webVideoCopy
		session.liveRunCopiedWeb = false
		session.mu.Unlock()
		if idleStopped && consumed {
			// The idle timeout stopped it deliberately after playback started; viewer stopped watching.
			return err
		}
		if (layoutChanged || switchedToEncode) && !idleStopped {
			// Stopped on purpose for a new stream layout (hls_live_layout.go) or for the encode: not
			// a failure, so rebuild at once without spending the failure budget.
			if switchedToEncode {
				log.Printf("[hls] live session %s: rebuilding with the video encode", session.ID)
			} else {
				log.Printf("[hls] live session %s: rebuilding for the new input stream layout", session.ID)
			}
			continue
		}
		if !consumed && restarts >= 3 {
			// Failed 3 startup attempts without any segment being consumed.
			return err
		}
		if time.Since(windowStart) > liveRestartWindow {
			restarts = 0
			windowStart = time.Now()
		}
		if restarts >= liveMaxRestarts {
			log.Printf("[hls] live session %s: giving up after %d restarts in %v (last: %v)",
				session.ID, restarts, time.Since(windowStart), err)
			return err
		}
		restarts++
		// Short, growing pause: a provider that just dropped is often back within seconds, and
		// hammering it is what gets an IPTV account rate-limited.
		delay := time.Duration(restarts) * time.Second
		if delay > 5*time.Second {
			delay = 5 * time.Second
		}
		log.Printf("[hls] live session %s: rebuilding after upstream failure (attempt %d, in %v): %v",
			session.ID, restarts, delay, err)
		if m.liveRestartWait != nil {
			m.liveRestartWait(ctx, delay)
		} else {
			select {
			case <-ctx.Done():
			case <-time.After(delay):
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

func isNativeLivePlaybackTarget(playbackTarget string) bool {
	switch strings.ToLower(strings.TrimSpace(playbackTarget)) {
	case "native", "android", "ios", "tvos", "mpv", "ksplayer", "exoplayer":
		return true
	default:
		return false
	}
}

// liveNativeHLSListSize is the sliding playlist window for every live target: FFmpeg's
// on-disk window and therefore also the largest stitched playlist that can safely
// advertise every URI. No live path uses FFmpeg delete_segments — production is unpaced
// and can advance the window faster than players fetch — so retention is consumption-paced
// (deleteOldLiveTransmuxSegments) and the window must cover a lagging player's backlog.
// Named for the native transmux path it was introduced for; compatibility live matches it.
const liveNativeHLSListSize = 30

// liveNativeSegmentKeepBehind is how many completed segment files to retain on disk
// behind the highest served/requested index when cleaning up live sessions.
// ~2 minutes at 2s segments; covers playlist re-poll and player retry windows.
const liveNativeSegmentKeepBehind = 60

// The watchdog must be derived from the media playlist, not -hls_time. Stream-copy can only cut
// at source keyframes: Toonami advertises TARGETDURATION 14 even though our requested HLS time is
// two seconds. Three target durations (42s) is the safe live-edge distance RFC 8216 recommends,
// so the floor is 45s to avoid false restarts when local FFmpeg outputs small segments.
const liveStallTimeoutFloor = 45 * time.Second

const liveStallTargetDurations = 3

func liveStallTimeoutForOutputDir(outputDir string) time.Duration {
	targetDuration := readLivePlaylistTargetDuration(filepath.Join(outputDir, "stream.m3u8"))
	derived := time.Duration(targetDuration*liveStallTargetDurations) * time.Second
	if derived > liveStallTimeoutFloor {
		return derived
	}
	return liveStallTimeoutFloor
}

func readLivePlaylistTargetDuration(playlistPath string) int {
	content, err := os.ReadFile(playlistPath)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#EXT-X-TARGETDURATION:") {
			continue
		}
		value, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:")))
		if err == nil && value > 0 {
			return value
		}
		return 0
	}
	return 0
}

// liveMaxRestarts caps how many times one session is rebuilt inside liveRestartWindow. Normal
// upstream EOFs every few minutes stay below this; a dead channel cannot hold an FFmpeg slot.
const liveMaxRestarts = 5

const liveRestartWindow = 5 * time.Minute

// nextLiveSegmentNumber is the number a restarted FFmpeg should continue from: one past the highest
// segment already on disk. Read from the directory rather than tracked in memory so it stays true
// across a restart that happened while nobody was counting.
func nextLiveSegmentNumber(outputDir string) int {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return 0
	}
	highest := -1
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".ts") {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(name, "segment%d.ts", &n); err != nil {
			continue
		}
		if n > highest {
			highest = n
		}
	}
	return highest + 1
}

// liveHLSOutputArgs builds the output half of the live FFmpeg command. `resumeFrom` is 0 for a fresh
// session; anything higher continues the segment-number timeline after starvation. The in-memory
// playlist stitcher retains the prior window, while the discontinuity tells clients to reinitialize
// rather than decoding across the seam.
func liveHLSOutputArgs(playbackTarget, segmentPattern, playlistPath string, resume ...int) []string {
	resumeFrom := 0
	if len(resume) > 0 {
		resumeFrom = resume[0]
	}
	return liveHLSOutputArgsFor(isNativeLivePlaybackTarget(playbackTarget), segmentPattern, playlistPath, resumeFrom)
}

// liveHLSOutputArgsFor is liveHLSOutputArgs for a session that copies video (native targets, and
// web sessions on browser-safe H.264: hls_live_web_copy.go) or encodes it (copyVideo false).
func liveHLSOutputArgsFor(copyVideo bool, segmentPattern, playlistPath string, resumeFrom int) []string {
	// Live subtitles are handled separately. Automatic stream selection also picks
	// DVB teletext, which the HLS muxer's default WebVTT encoder cannot encode and
	// aborts playback before any audio/video segments are written, so -sn/-dn drop
	// subtitle and data streams. Video and audio stay on FFmpeg's automatic selection
	// (highest resolution, most audio channels): an explicit -map 0:a:0 takes the
	// first audio PID, which on many IPTV channels is a silent, described-video or
	// secondary-language track, and native targets copy it straight to the player.
	args := []string{"-sn", "-dn"}
	// Compatibility (cast/web) retention is the default; the native branch overrides.
	hlsFlags := "independent_segments+temp_file"
	listSize := strconv.Itoa(liveNativeHLSListSize)
	if copyVideo {
		// Native apps (ExoPlayer / KSPlayer / MPV) demux/decode IPTV codecs themselves.
		// Always transmux (copy) for those targets — never libx264/aac here. Web browser
		// playback copies only browser-safe H.264 (its audio is re-encoded by the caller).
		//
		// Do not use FFmpeg delete_segments for native live: stream-copy produces segments
		// faster than the player can pull the first URI, so delete_segments removes
		// segment0.ts before ExoPlayer's first request finishes (SEGMENT_TIMEOUT → 404).
		// Keep a wider playlist window and clean old files ourselves after serve.
		args = append(args,
			"-c:v", "copy",
			"-c:a", "copy",
			"-max_muxing_queue_size", "1024",
		)
		// temp_file only: atomic segment publish, no independent_segments (copy cannot
		// force keyframes at segment boundaries), no delete_segments (see above).
		hlsFlags = "temp_file"
		listSize = strconv.Itoa(liveNativeHLSListSize)
	} else {
		// Cast, web, and compatibility callers re-encode with controlled keyframes.
		// No FFmpeg delete_segments: production is unpaced, so bursts advance the
		// playlist window faster than the player fetches, and deleting scrolled-out
		// segments 404s a lagging player (Chromecast starts ~14s behind the edge via
		// EXT-X-START) whose pending fetches still need them. Retention is
		// consumption-paced instead: ServeSegment prunes files behind the
		// served/requested high-water mark with a keep-behind window — the same
		// contract native live already runs on.
		args = append(args,
			"-c:v", "libx264",
			"-preset", "veryfast",
			"-tune", "zerolatency",
			"-profile:v", "main",
			"-pix_fmt", "yuv420p",
			"-crf", "23",
			"-max_muxing_queue_size", "1024",
			"-force_key_frames", "expr:gte(t,n_forced*1)",
			"-sc_threshold", "0",
			"-c:a", "aac",
			"-ac", "2",
			"-b:a", "128k",
			"-ar", "48000",
		)
	}

	if resumeFrom > 0 {
		// discont_start marks the timeline cut so players re-initialise their decoders.
		// Do not use append_list: with a rolling live playlist, append_list retains stale,
		// unplayable segments from the failed run and corrupts EXT-X-MEDIA-SEQUENCE.
		hlsFlags += "+discont_start"
		args = append(args, "-start_number", strconv.Itoa(resumeFrom))
	}

	return append(args,
		"-f", "hls",
		"-hls_init_time", "1",
		"-hls_time", "2",
		"-hls_list_size", listSize,
		"-hls_flags", hlsFlags,
		"-hls_segment_filename", segmentPattern,
		playlistPath,
	)
}
