package handlers

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Pluto TV's stitcher splices programme and ad clips that use different MPEG-TS layouts: the
// programme has its PMT on PID 0x100 with audio 0x101 and video 0x102, the ad slate its PMT on
// 0x1000 with video 0x100 and audio 0x101. FFmpeg announces the ad's video as a new stream it never
// maps, so the live session must restart FFmpeg rather than carry on with audio only.
func TestLiveTranscodingRestartsWhenInputStreamLayoutChanges(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dir := t.TempDir()

	generate := func(name, size string, pmtPID, startPID string, videoFirst bool) []byte {
		t.Helper()
		path := filepath.Join(dir, name)
		args := []string{"-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=25",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-t", "4", "-c:v", "libx264", "-g", "25", "-c:a", "aac"}
		if videoFirst {
			args = append(args, "-map", "0:v", "-map", "1:a")
		} else {
			args = append(args, "-map", "1:a", "-map", "0:v")
		}
		args = append(args, "-mpegts_pmt_start_pid", pmtPID, "-mpegts_start_pid", startPID, "-f", "mpegts", path)
		if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
			t.Skipf("FFmpeg cannot generate the fixture (%v): %s", err, output)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	programme := generate("programme.ts", "320x180", "0x100", "0x101", false)
	ad := generate("ad.ts", "256x144", "0x1000", "0x100", true)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			w.Header().Set("Content-Type", "application/x-mpegurl; charset=utf-8")
			io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n"+
				"#EXTINF:4,\nprogramme0.ts\n#EXTINF:4,\nprogramme1.ts\n"+
				"#EXT-X-DISCONTINUITY\n#EXTINF:4,\nad0.ts\n#EXTINF:4,\nad1.ts\n#EXTINF:4,\nad2.ts\n#EXT-X-ENDLIST\n")
		case "/programme0.ts", "/programme1.ts":
			w.Write(programme)
		case "/ad0.ts", "/ad1.ts", "/ad2.ts":
			w.Write(ad)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	session := &HLSSession{
		ID: "layout-live", Path: upstream.URL + "/master.m3u8", LiveProvider: "m3u",
		OutputDir: filepath.Join(dir, "output"), PlaybackTarget: "native", IsLive: true,
		LastSegmentRequest: time.Now(),
	}
	m := &HLSManager{ffmpegPath: ffmpeg}
	err = m.startLiveTranscoding(ctx, session, 0)
	if !session.liveLayout.take() {
		t.Fatalf("FFmpeg was not restarted for the ad's new stream layout (run ended with %v)", err)
	}
	if err == nil {
		t.Fatal("the run stopped for the layout change reported a normal completion")
	}
}

// localMediaPlaylist is a channel URL that answers at once. Every live run reads its URL before it
// starts FFmpeg; a made-up host name would have it wait for the machine's DNS, for seconds on some.
func localMediaPlaylist(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nsegment.ts\n")
	}))
	t.Cleanup(server.Close)
	return server.URL + "/live.m3u8"
}

// A layout-change restart is not an upstream failure: the supervisor rebuilds at once and does not
// spend liveMaxRestarts, so a long ad break of differently muxed clips cannot end the session.
func TestSuperviseLiveTranscodingRebuildsLayoutChangesWithoutFailureBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake ffmpeg shell script is POSIX-only")
	}
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	script := filepath.Join(dir, "ffmpeg")
	body := fmt.Sprintf("#!/bin/sh\necho run >> %q\necho '[in#0/hls @ 0x1] New video stream with index 2 at pos:1 and DTS:1.4s' >&2\nexec sleep 30\n", runs)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &HLSSession{
		ID: "layout-supervisor", Path: localMediaPlaylist(t), LiveProvider: "m3u",
		OutputDir: filepath.Join(dir, "output"), PlaybackTarget: "native", IsLive: true,
		LastSegmentRequest: time.Now(), SegmentRequestCount: 1,
	}
	stubHLSDemuxerOptions(t, script)
	m := &HLSManager{ffmpegPath: script}
	var finished atomic.Bool
	go func() {
		_ = m.superviseLiveTranscoding(ctx, session)
		finished.Store(true)
	}()

	// liveLayoutRestartLimit restarts, then one more run the cap leaves alone. With the failure
	// budget's growing delays this would take well over a minute, and it would give up after five.
	want := liveLayoutRestartLimit + 1
	deadline := time.Now().Add(20 * time.Second)
	for {
		count := 0
		if data, err := os.ReadFile(runs); err == nil {
			count = strings.Count(string(data), "run")
		}
		if count >= want {
			break
		}
		if finished.Load() {
			t.Fatalf("supervisor gave up after %d runs", count)
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d FFmpeg runs in 20s, want %d immediate layout rebuilds", count, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Past the cap the run is left going rather than cycled again.
	time.Sleep(time.Second)
	data, _ := os.ReadFile(runs)
	if count := strings.Count(string(data), "run"); count != want {
		t.Fatalf("FFmpeg runs = %d after the cap, want %d", count, want)
	}
	if finished.Load() {
		t.Fatal("supervisor ended while the capped run was still going")
	}
}

// A live run that gets going only after its session was cleaned up neither brings the session's
// directory back, which nothing would remove, nor starts FFmpeg.
func TestLiveTranscodingOfACleanedUpSessionLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	script := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\necho run >> %q\n", started)), 0o755); err != nil {
		t.Fatal(err)
	}
	session := &HLSSession{ID: "stopped", Path: localMediaPlaylist(t), OutputDir: filepath.Join(dir, "output"),
		PlaybackTarget: "native", IsLive: true, Cancel: func() {}}
	m := &HLSManager{ffmpegPath: script, sessions: map[string]*HLSSession{session.ID: session}}
	m.CleanupSession(session.ID)

	if err := m.startLiveTranscoding(t.Context(), session, 0); err != nil {
		t.Fatalf("start after the cleanup: %v", err)
	}
	if _, err := os.Stat(session.OutputDir); !os.IsNotExist(err) {
		t.Fatalf("session directory is back after its cleanup (err=%v)", err)
	}

	// Cleaned up while the run was prepared: FFmpeg is not started either.
	run := &liveTranscodeRun{m: m, ctx: t.Context(), session: session, cmd: exec.Command(script)}
	if done := run.runLiveFFmpeg(); !done || run.ret0 != nil {
		t.Fatalf("run after the cleanup: done=%v err=%v", done, run.ret0)
	}
	if _, err := os.Stat(started); session.FFmpegCmd != nil || !os.IsNotExist(err) {
		t.Fatalf("FFmpeg was started for a cleaned up session (err=%v)", err)
	}
}

// A web session that copies its video and is switched to the encode (ForceLiveVideoEncode) is
// rebuilt at once, outside the failure budget, and the rebuild encodes and marks where the encoded
// part starts.
func TestSuperviseLiveTranscodingRebuildsWebSwitchToEncodeAtOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake ffmpeg shell script is POSIX-only")
	}
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	script := filepath.Join(dir, "ffmpeg")
	body := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec sleep 30\n", runs)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	readRuns := func() []string {
		data, _ := os.ReadFile(runs)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	waitRuns := func(n int, within time.Duration) []string {
		deadline := time.Now().Add(within)
		for {
			if lines := readRuns(); len(lines) >= n && lines[0] != "" {
				return lines
			}
			if time.Now().After(deadline) {
				t.Fatalf("only %d FFmpeg runs within %v, want %d", len(readRuns()), within, n)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &HLSSession{
		ID: "web-switch", Path: localMediaPlaylist(t), LiveProvider: "m3u",
		OutputDir: filepath.Join(dir, "output"), PlaybackTarget: "web", IsLive: true,
		LastSegmentRequest: time.Now(), SegmentRequestCount: 1,
		LiveTuning: LiveTuningSettings{WebVideoCopy: true},
		// Decided as on a first run that found browser-safe H.264.
		webVideoCopy: true, webVideoCopyDecided: true,
	}
	stubHLSDemuxerOptions(t, script)
	// The pause before the rebuild after a failure: it lasts until the test ends it.
	pauses, resume := make(chan time.Duration, 1), make(chan struct{})
	m := &HLSManager{ffmpegPath: script, sessions: map[string]*HLSSession{session.ID: session},
		liveRestartWait: func(ctx context.Context, delay time.Duration) {
			pauses <- delay
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}}
	go func() { _ = m.superviseLiveTranscoding(ctx, session) }()

	if first := waitRuns(1, 20*time.Second)[0]; !strings.Contains(first, "-c:v copy") || strings.Contains(first, "libx264") {
		t.Fatalf("first run does not copy the video: %s", first)
	}
	// The run must have started before the switch, so that the switch stops it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		session.mu.RLock()
		started := session.FFmpegPID != 0
		session.mu.RUnlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first run never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if switched, _, err := m.ForceLiveVideoEncode(session.ID); err != nil || !switched {
		t.Fatalf("switch: %v %v", switched, err)
	}
	// A failure would pause before the rebuild (and spend the budget): this comes without one.
	second := waitRuns(2, 20*time.Second)[1]
	if len(pauses) != 0 {
		t.Error("the rebuild waited like one after a failure, want it at once")
	}
	if !strings.Contains(second, "libx264") || strings.Contains(second, "-c:v copy") {
		t.Fatalf("rebuild does not encode the video: %s", second)
	}
	session.mu.RLock()
	pending, from := session.webEncodePending, session.liveEncodedFrom
	session.mu.RUnlock()
	if pending || from != 0 {
		t.Fatalf("after the encoding run started: pending=%v liveEncodedFrom=%d, want false 0", pending, from)
	}
	// The encoding run ending is an ordinary failure again: it pauses before the next run.
	session.mu.RLock()
	cmd := session.FFmpegCmd
	session.mu.RUnlock()
	_ = cmd.Process.Kill()
	select {
	case delay := <-pauses:
		if delay < time.Second {
			t.Errorf("pause of %v after the encoding run failed, want at least a second", delay)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no pause after the encoding run failed")
	}
	if n := len(readRuns()); n != 2 {
		t.Fatalf("%d runs while pausing after the encoding run failed, want 2", n)
	}
	close(resume)
	waitRuns(3, 10*time.Second)
}
