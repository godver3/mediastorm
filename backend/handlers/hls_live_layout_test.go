package handlers

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLiveLayoutWatchFiresOnLateAudioOrVideoStream(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   bool
	}{
		{
			// FFmpeg 7+ at a Pluto TV ad break (captured from a real stitcher stream).
			name:   "ffmpeg7 video",
			chunks: []string{"[in#0/hls @ 0x7b4f014000] New video stream with index 2 at pos:3734056 and DTS:1.4s\n"},
			want:   true,
		},
		{
			name:   "ffmpeg6 audio",
			chunks: []string{"New audio stream 0:3 at pos:1880 and DTS:12.5s\n"},
			want:   true,
		},
		{
			name: "line split across reads",
			chunks: []string{
				"[aist#0:0/aac @ 0x1] timestamp discontinuity (stream id=0): 10005334, new offset= -94795245690\n[in#0/hls @ 0x2] New vid",
				"eo stream with index 2 at pos:3734056 and DTS:1.4s\n",
			},
			want: true,
		},
		{
			name:   "subtitle and data streams are ignored",
			chunks: []string{"[in#0/hls @ 0x1] New subtitle stream with index 4 at pos:1 and DTS:2s\n", "New data stream 0:5 at pos:9 and DTS:3s\n"},
			want:   false,
		},
		{
			name: "ordinary live warnings",
			chunks: []string{
				"mime type is not rfc8216 compliant\n",
				"[mpegts @ 0x1] Packet corrupt (stream = 2, dts = 2823000), dropping it.\n",
				"[vist#0:1/h264 @ 0x1] timestamp discontinuity (stream id=0): -94730115022, new offset= -3\n",
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var w liveLayoutWatch
			got := false
			for _, chunk := range tc.chunks {
				if w.observe(chunk) {
					got = true
				}
			}
			if got != tc.want {
				t.Fatalf("fired = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLiveLayoutWatchFiresOncePerRun(t *testing.T) {
	var w liveLayoutWatch
	line := "[in#0/hls @ 0x1] New video stream with index 2 at pos:1 and DTS:1.4s\n"
	if !w.observe(line) {
		t.Fatal("first announcement did not fire")
	}
	if w.observe(line) {
		t.Fatal("second announcement in the same run fired again")
	}
}

func TestLiveLayoutRestartsCapAndHandOff(t *testing.T) {
	var r liveLayoutRestarts
	if r.take() {
		t.Fatal("take before any claim = true")
	}
	start := time.Now()
	for i := 0; i < liveLayoutRestartLimit; i++ {
		if !r.claim(start.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("claim %d refused under the cap", i)
		}
		if !r.take() {
			t.Fatalf("take after claim %d = false", i)
		}
		if r.take() {
			t.Fatalf("take twice after claim %d = true", i)
		}
	}
	if r.claim(start.Add(time.Minute)) {
		t.Fatal("claim past the cap inside the window was allowed")
	}
	if r.take() {
		t.Fatal("a refused claim requested a restart")
	}
	// Once the earliest restarts age out of the window, layout restarts are allowed again.
	if !r.claim(start.Add(liveRestartWindow + time.Second)) {
		t.Fatal("claim after the window refused")
	}

	var nilRestarts *liveLayoutRestarts
	if nilRestarts.claim(start) || nilRestarts.take() {
		t.Fatal("nil restarts claimed or took")
	}
}

func TestLiveLayoutWatchNotesLateDataStream(t *testing.T) {
	var w liveLayoutWatch
	// Captured at a Pluto ad break that froze a web session (FFmpeg 7).
	if w.observe("[in#0/hls @ 0x56249c156e80] New data stream with index 12 at pos:27983236 and DTS:0s\n") {
		t.Fatal("a data stream alone must not restart FFmpeg")
	}
	if !w.takeDataStream() {
		t.Fatal("data stream not noted")
	}
	if w.takeDataStream() {
		t.Fatal("data stream noted twice")
	}
	// Split across reads, FFmpeg <= 6 wording.
	w.observe("[mpegts @ 0x1] Packet corrupt (stream = 2, dts = 447000), dropping it.\nNew data str")
	w.observe("eam 0:5 at pos:9 and DTS:3s\n")
	if !w.takeDataStream() {
		t.Fatal("split data stream line not noted")
	}
	// A later audio/video stream still fires.
	if !w.observe("New video stream with index 2 at pos:1 and DTS:1s\n") {
		t.Fatal("video stream after a data stream did not fire")
	}
}

func TestLiveLayoutStallRestartDue(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 2, 40, 0, time.UTC)
	cases := []struct {
		name                       string
		dataStreamAt, lastProgress time.Time
		want                       bool
	}{
		{"no data stream", time.Time{}, now.Add(-30 * time.Second), false},
		// The user's log: announced 09:02:28 with the last segment that same second, nothing since.
		{"stalled after the ad", now.Add(-12 * time.Second), now.Add(-12 * time.Second), true},
		{"announced just before the last segment", now.Add(-16 * time.Second), now.Add(-13 * time.Second), true},
		{"not stalled long enough", now.Add(-8 * time.Second), now.Add(-8 * time.Second), false},
		{"segments kept coming after it", now.Add(-60 * time.Second), now.Add(-20 * time.Second), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveLayoutStallRestartDue(tc.dataStreamAt, tc.lastProgress, now); got != tc.want {
				t.Fatalf("due = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLiveStallTimeoutForMasterInput(t *testing.T) {
	dir := t.TempDir()
	if got := liveStallTimeout(dir, false); got != liveStallTimeoutFloor {
		t.Fatalf("media input = %v, want %v", got, liveStallTimeoutFloor)
	}
	if got := liveStallTimeout(dir, true); got != liveMasterStallTimeout {
		t.Fatalf("master input = %v, want %v", got, liveMasterStallTimeout)
	}
	// Long source keyframe gaps (TARGETDURATION 16) still get three target durations.
	if err := os.WriteFile(filepath.Join(dir, "stream.m3u8"), []byte(liveTestPlaylist(0, 1, 16, false)), 0o600); err != nil {
		t.Fatalf("write playlist: %v", err)
	}
	if got := liveStallTimeout(dir, true); got != 48*time.Second {
		t.Fatalf("master input with long segments = %v, want 48s", got)
	}
}

func TestLiveHLSMaybeMaster(t *testing.T) {
	for reason, want := range map[string]bool{
		"status 503": true,
		"request failed: context deadline exceeded": true,
		"variants use separate AUDIO renditions":    true,
		liveHLSReasonMediaPlaylist:                  false,
		liveHLSReasonNotPlaylist + ` (starts "G@")`: false,
	} {
		if got := liveHLSMaybeMaster(reason); got != want {
			t.Errorf("liveHLSMaybeMaster(%q) = %v, want %v", reason, got, want)
		}
	}
}
