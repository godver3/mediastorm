package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCapEncoderBitrate(t *testing.T) {
	plan := func(kind HWAccelKind) []string {
		return buildVideoEncodePlan(HWAccelCaps{Encode: kind, EncodeDevice: "/dev/dri/renderD128"}, false).EncoderArgs
	}
	cases := []struct {
		kind      HWAccelKind
		limit     int64
		want      string
		dropped   string
		unchanged bool
	}{
		{HWNone, 4_000_000, "-crf 23 -profile:v high -level 4.1 -pix_fmt yuv420p -maxrate 4000000 -bufsize 8000000", "", false},
		{HWNVENC, 4_000_000, "-cq 23 -profile:v high -pix_fmt yuv420p -b:v 3000000 -maxrate 4000000 -bufsize 8000000", "", false},
		{HWVAAPI, 4_000_000, "-rc_mode VBR -b:v 3000000 -maxrate 4000000 -bufsize 8000000", "-qp", false},
		{HWQSV, 4_000_000, "-b:v 3000000 -maxrate 4000000", "-global_quality", false},
		{HWVideoToolbox, 4_000_000, "-b:v 3000000 -maxrate 4000000", "-q:v", false},
		// Quality-mode encoders stay in that mode under a high limit.
		{HWVAAPI, 120_000_000, "", "", true},
		{HWNone, 0, "", "", true},
	}
	for _, tc := range cases {
		base := plan(tc.kind)
		got := capEncoderBitrate(base, tc.limit)
		joined := strings.Join(got, " ")
		if tc.unchanged {
			if joined != strings.Join(base, " ") {
				t.Errorf("%s at %d: args changed to %q", tc.kind, tc.limit, joined)
			}
			continue
		}
		if !strings.Contains(joined, tc.want) {
			t.Errorf("%s at %d: args %q, want %q", tc.kind, tc.limit, joined, tc.want)
		}
		if tc.dropped != "" && strings.Contains(" "+joined+" ", " "+tc.dropped+" ") {
			t.Errorf("%s at %d: args %q still have %s", tc.kind, tc.limit, joined, tc.dropped)
		}
		if strings.Join(base, " ") == joined {
			t.Errorf("%s at %d: the plan's own args were not copied", tc.kind, tc.limit)
		}
	}
}

func TestFitBitrateBox(t *testing.T) {
	cases := []struct {
		w, h   int
		limit  int64
		ww, wh int
	}{
		{0, 0, 0, 0, 0},
		{0, 0, 30_000_000, 0, 0},
		{0, 0, 20_000_000, 2560, 1440},
		{3840, 2160, 10_000_000, 1920, 1080},
		{0, 0, 2_000_000, 1280, 720},
		{0, 0, 1_000_000, 854, 480},
		{1920, 1080, 5_000_000, 1920, 1080},
		{3840, 2160, 5_000_000, 1920, 1080},
		{1280, 720, 5_000_000, 1280, 720},
	}
	for _, tc := range cases {
		if w, h := fitBitrateBox(tc.w, tc.h, tc.limit); w != tc.ww || h != tc.wh {
			t.Errorf("fitBitrateBox(%d, %d, %d) = %dx%d, want %dx%d", tc.w, tc.h, tc.limit, w, h, tc.ww, tc.wh)
		}
	}
}

func TestClientCapsMaxVideoBitrate(t *testing.T) {
	caps := parseHLSClientCaps(`{"maxVideoBitrate":3000000,"noVideoCopy":true}`)
	if caps.maxVideoBitrate() != 3_000_000 || !caps.NoVideoCopy {
		t.Fatalf("parsed caps = %+v", caps)
	}
	var none *HLSClientCaps
	if none.maxVideoBitrate() != 0 {
		t.Fatal("nil caps have a limit")
	}
}

// TestBitrateCappedTranscodeEndToEnd runs a stable transcode for a client
// with a 1 Mbit/s limit on a noisy 720p source that CRF alone would encode
// far above it: the output is scaled to 480p and stays near the limit.
func TestBitrateCappedTranscodeEndToEnd(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	gen := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24,noise=alls=40:allf=t",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "20", "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "18", "-g", "48",
		"-c:a", "aac", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate: %v %s", err, out)
	}
	files := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer files.Close()
	sourceURL := files.URL + "/src.mkv"
	m := NewHLSManager(filepath.Join(dir, "hls"), "ffmpeg", "ffprobe", nil)
	caps := &HLSClientCaps{TSVideo: []string{"h264"}, TSAudio: []string{"aac"}, NoVideoCopy: true, MaxVideoBitrate: 1_000_000}
	session, err := m.CreateSession(withHLSClientCaps(context.Background(), caps), sourceURL, sourceURL, false, "", false, false, 0, 0, -1, -1, "p", "p", "127.0.0.1", false, "", "web-stable", 20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.CleanupSession(session.ID)
	if session.usesStableCopyTimeline() {
		t.Fatal("a refused copy still planned a stable copy")
	}
	var parts [][]byte
	for n := 0; n < 3; n++ {
		rec := httptest.NewRecorder()
		name := "segment" + strconv.Itoa(n) + ".ts"
		m.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/"+name, nil), session.ID, name)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", name, rec.Code)
		}
		parts = append(parts, rec.Body.Bytes())
	}
	out := filepath.Join(dir, "head.ts")
	writeConcat(t, out, parts...)
	if streams := ffprobeOut(t, "-select_streams", "v:0", "-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", out); !strings.HasPrefix(streams, "h264,") || !strings.HasSuffix(strings.TrimSpace(streams), ",480") {
		t.Fatalf("capped video: %s, want H.264 at 480p", streams)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(ffprobeOut(t, "-show_entries", "format=duration", "-of", "csv=p=0", out)), 64)
	if err != nil || duration <= 0 {
		t.Fatalf("duration: %v", err)
	}
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	if bitrate := float64(total) * 8 / duration; bitrate > 1_800_000 {
		t.Fatalf("capped output runs at %.0f bit/s for a 1 Mbit/s limit", bitrate)
	}
}

// A client that disallowed audio stream copy (the Jellyfin bridge's
// noAudioCopy) gets its AAC re-encoded while the video stays copied.
func TestNoAudioCopyReencodesAACEndToEnd(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	gen := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "20", "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
		"-c:a", "aac", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate: %v %s", err, out)
	}
	files := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer files.Close()
	sourceURL := files.URL + "/src.mkv"
	m := NewHLSManager(filepath.Join(dir, "hls"), "ffmpeg", "ffprobe", nil)
	for _, noAudioCopy := range []bool{false, true} {
		caps := &HLSClientCaps{TSVideo: []string{"h264"}, TSAudio: []string{"aac"}, NoAudioCopy: noAudioCopy}
		session, err := m.CreateSession(withHLSClientCaps(context.Background(), caps), sourceURL, sourceURL, false, "", false, false, 0, 0, -1, -1, "p", "p", "127.0.0.1", false, "", "web-stable", 20, "")
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		m.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/segment0.ts", nil), session.ID, "segment0.ts")
		if rec.Code != http.StatusOK {
			t.Fatalf("noAudioCopy=%v: segment0: %d", noAudioCopy, rec.Code)
		}
		session.mu.Lock()
		plan := session.outputPlan
		session.mu.Unlock()
		m.CleanupSession(session.ID)
		if !plan.VideoCopied || plan.AudioCopied == noAudioCopy || (noAudioCopy && plan.AudioCodec != "aac") {
			t.Errorf("noAudioCopy=%v: plan %+v", noAudioCopy, plan)
		}
	}
}
