package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/transcodepolicy"
)

// transcodingSettings is a configuration with the server-wide switches set.
func transcodingSettings(noVideo, noAudio bool) staticVideoConfigProvider {
	settings := config.DefaultSettings()
	settings.Transmux.DisableVideoTranscoding = noVideo
	settings.Transmux.DisableAudioTranscoding = noAudio
	return staticVideoConfigProvider{settings: settings}
}

func TestLiveCopyAudio(t *testing.T) {
	encode := []string{"-c:v", "libx264", "-c:a", "aac", "-ac", "2", "-b:a", "128k", "-ar", "48000", "-f", "hls", "out.m3u8"}
	if got, want := liveCopyAudio(encode), []string{"-c:v", "libx264", "-c:a", "copy", "-f", "hls", "out.m3u8"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("liveCopyAudio(encode) = %q, want %q", got, want)
	}
	copied := []string{"-c:v", "copy", "-c:a", "copy", "-f", "hls"}
	if got := liveCopyAudio(copied); !reflect.DeepEqual(got, copied) {
		t.Fatalf("liveCopyAudio(copy) = %q, want it unchanged", got)
	}
}

// With video transcoding disabled server-wide, a web live session that copies has nothing to
// switch to when the browser cannot decode it.
func TestForceLiveVideoEncodeWhenVideoTranscodingIsDisabled(t *testing.T) {
	m := NewHLSManager(t.TempDir(), "ffmpeg", "ffprobe", nil)
	defer m.Shutdown()
	m.SetConfigManager(transcodingSettings(true, false))
	web := &HLSSession{ID: "web", IsLive: true, PlaybackTarget: "web", OutputDir: t.TempDir()}
	web.LiveTuning.WebVideoCopy = true
	web.webVideoCopy, web.webVideoCopyDecided = true, true
	m.mu.Lock()
	m.sessions[web.ID] = web
	m.mu.Unlock()
	if switched, _, err := m.ForceLiveVideoEncode(web.ID); err != nil || switched || web.webEncodePending {
		t.Fatalf("switched=%v err=%v pending=%v, want no switch", switched, err, web.webEncodePending)
	}
}

// firstSegmentCodecs lists the codec names in an HLS session's first segment (behind its init
// segment for an fMP4 copy).
func firstSegmentCodecs(t *testing.T, m *HLSManager, session *HLSSession) string {
	t.Helper()
	get := func(name string) []byte {
		rec := httptest.NewRecorder()
		m.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/"+name, nil), session.ID, name)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	var parts [][]byte
	name := "segment0.ts"
	if session.usesStableCopyTimeline() && session.CopyPlan.FMP4 {
		parts, name = append(parts, get("init.mp4")), "segment0.m4s"
	}
	if !session.usesStableCopyTimeline() {
		// An ordinary session serves what its run has written: wait for the first segment.
		deadline := time.Now().Add(30 * time.Second)
		for {
			session.mu.RLock()
			ext := session.SegmentExt
			session.mu.RUnlock()
			if ext != "" {
				if _, err := os.Stat(filepath.Join(session.OutputDir, "segment1"+ext)); err == nil {
					name = "segment0" + ext
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("no first segment")
			}
			time.Sleep(200 * time.Millisecond)
		}
		if name == "segment0.m4s" {
			parts = append(parts, get("init.mp4"))
		}
	}
	parts = append(parts, get(name))
	file := filepath.Join(t.TempDir(), "first"+filepath.Ext(name))
	if filepath.Ext(name) == ".m4s" {
		file = filepath.Join(t.TempDir(), "first.mp4")
	}
	writeConcat(t, file, parts...)
	return ffprobeOut(t, "-show_entries", "stream=codec_name", "-of", "csv=p=0", file)
}

// TestTranscodingDisabledEndToEnd: with video and audio transcoding disabled server-wide, MPEG-4
// Part 2 video with AC-3 audio (which every target would otherwise encode to H.264/AAC) is copied
// for a browser without capabilities and for a native app, and Cast is refused. Runs only when
// MEDIASTORM_FFMPEG_E2E=1.
func TestTranscodingDisabledEndToEnd(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	gen := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "20", "-map", "0:v", "-map", "1:a",
		"-c:v", "mpeg4", "-g", "50", "-q:v", "5", "-c:a", "ac3", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate source: %v %s", err, out)
	}
	files := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer files.Close()
	sourceURL := files.URL + "/src.mkv"
	m := NewHLSManager(filepath.Join(dir, "hls"), "ffmpeg", "ffprobe", nil)
	m.SetConfigManager(transcodingSettings(true, true))

	create := func(target string, cast bool) (*HLSSession, error) {
		return m.CreateSession(context.Background(), sourceURL, sourceURL, false, "", false, false, 0, 0, -1, -1, "p", "p", "127.0.0.1", cast, "", target, 20, "")
	}
	if _, err := create("", true); !errors.Is(err, errTranscodingDisabled) {
		t.Fatalf("Cast: %v, want transcoding disabled", err)
	}
	for _, target := range []string{"web", ""} {
		session, err := create(target, false)
		if err != nil {
			t.Fatalf("target %q: %v", target, err)
		}
		codecs := firstSegmentCodecs(t, m, session)
		m.CleanupSession(session.ID)
		if !strings.Contains(codecs, "mpeg4") || !strings.Contains(codecs, "ac3") || strings.Contains(codecs, "h264") || strings.Contains(codecs, "aac") {
			t.Fatalf("target %q: segment holds %q, want the source's mpeg4 and ac3 copied", target, codecs)
		}
	}

	// The Jellyfin bridge's own switches set to off allow the encodes (an in-process context
	// value): a native session then gets H.264 and AAC as without the server-wide settings.
	allowed := transcodepolicy.With(context.Background(), transcodepolicy.Allow{Video: true, Audio: true})
	session, err := m.CreateSession(allowed, sourceURL, sourceURL, false, "", false, true, 0, 0, -1, -1, "p", "p", "127.0.0.1", false, "", "", 20, "")
	if err != nil {
		t.Fatal(err)
	}
	codecs := firstSegmentCodecs(t, m, session)
	m.CleanupSession(session.ID)
	if !strings.Contains(codecs, "h264") || !strings.Contains(codecs, "aac") {
		t.Fatalf("allowed by the bridge: segment holds %q, want h264 and aac", codecs)
	}
}

// TestLiveTranscodingDisabledEndToEnd: with video and audio transcoding disabled server-wide, a
// web live session (as the Jellyfin bridge asks for it, no copy check) keeps the channel's H.264
// and MP2; with a timeshift window the audio still becomes AAC. Runs only when
// MEDIASTORM_FFMPEG_E2E=1.
func TestLiveTranscodingDisabledEndToEnd(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	channel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cmd := exec.CommandContext(r.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-re",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0",
			"-c:a", "mp2", "-f", "mpegts", "pipe:1")
		out, err := cmd.StdoutPipe()
		if err != nil || cmd.Start() != nil {
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.Copy(w, out)
		_ = cmd.Wait()
	}))
	defer channel.Close()

	for _, tc := range []struct {
		name      string
		timeshift time.Duration
		audio     string
	}{
		{"no timeshift", 0, "mp2"},
		{"timeshift", time.Minute, "aac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := NewHLSManager(filepath.Join(dir, "hls"), "ffmpeg", "ffprobe", nil)
			m.SetConfigManager(transcodingSettings(true, true))
			session, err := m.CreateLiveSession(context.Background(), channel.URL+"/live.ts", "m3u", "m3u:test", "p", "p",
				"127.0.0.1", "web", LiveTuningSettings{TimeshiftWindow: tc.timeshift}, false)
			if err != nil {
				t.Fatalf("create live session: %v", err)
			}
			defer m.CleanupSession(session.ID)
			segment := filepath.Join(session.OutputDir, "segment1.ts")
			deadline := time.Now().Add(40 * time.Second)
			for {
				if _, err := os.Stat(segment); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no second segment")
				}
				time.Sleep(500 * time.Millisecond)
			}
			codecs := ffprobeOut(t, "-show_entries", "stream=codec_name", "-of", "csv=p=0", filepath.Join(session.OutputDir, "segment0.ts"))
			if !strings.Contains(codecs, "h264") || !strings.Contains(codecs, tc.audio) {
				t.Fatalf("segment holds %q, want h264 and %s", codecs, tc.audio)
			}
			if plan, ok := m.SessionOutputPlan(session.ID); !ok || !plan.VideoCopied {
				t.Fatalf("output plan %+v, want the video copied", plan)
			}
		})
	}
}

func TestCopiesOtherThanHEVC(t *testing.T) {
	copying := &HLSSession{NoVideoEncode: true}
	for codec, want := range map[string]bool{"av1": true, "vp9": true, "hevc": false, "h265": false, "": false} {
		if got := copiesOtherThanHEVC(copying, false, codec); got != want {
			t.Errorf("%q copied: %v, want %v", codec, got, want)
		}
	}
	if copiesOtherThanHEVC(copying, true, "av1") || copiesOtherThanHEVC(&HLSSession{}, false, "av1") {
		t.Error("an encode, or a session with transcoding allowed, keeps its HEVC handling")
	}
}

func TestWithOutputOption(t *testing.T) {
	got := withOutputOption([]string{"-i", "in", "-f", "mp4", "pipe:1"}, "-strict", "experimental")
	if want := []string{"-i", "in", "-f", "mp4", "-strict", "experimental", "pipe:1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("withOutputOption = %q, want %q", got, want)
	}
}

// With audio transcoding disabled, /api/video/stream's transmux copies every audio track. A copy
// plan maps them all, TrueHD included, which the MP4 muxer takes only as experimental: a source
// with TrueHD next to AC-3 must still produce a file. Without a probe the legacy arm copies too.
func TestTransmuxCopiesAudioWhenAudioTranscodingIsDisabled(t *testing.T) {
	h := &VideoHandler{configManager: transcodingSettings(false, true)}
	if args := strings.Join(h.buildTransmuxPlan(nil, "in.mkv", true, "").args, " "); strings.Contains(args, "aac") ||
		!strings.Contains(args, "-c:a copy") || !strings.HasSuffix(args, "-strict experimental pipe:1") {
		t.Fatalf("legacy args: %s", args)
	}

	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil || os.Getenv("MEDIASTORM_FFMPEG_E2E") == "" {
		t.Skip("FFmpeg end-to-end tests need MEDIASTORM_FFMPEG_E2E=1 and ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	gen := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=d=2:s=64x64",
		"-f", "lavfi", "-i", "sine=d=2:sample_rate=48000", "-f", "lavfi", "-i", "sine=d=2:sample_rate=48000",
		"-map", "0", "-map", "1", "-map", "2", "-c:v", "libx264", "-c:a:0", "truehd", "-c:a:1", "ac3", "-strict", "experimental", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("cannot build a TrueHD fixture: %v %s", err, out)
	}
	raw, err := exec.Command("ffprobe", "-v", "error", "-show_streams", "-show_format", "-of", "json", src).Output()
	if err != nil {
		t.Fatal(err)
	}
	var meta ffprobeOutput
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	plan := h.buildTransmuxPlan(&meta, src, true, "")
	args := append(slices.Clone(plan.args[:len(plan.args)-1]), filepath.Join(dir, "out.mp4"))
	if out, err := exec.Command(ffmpeg, append([]string{"-y"}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg rejected %v: %v\n%s", args, err, out)
	}
	codecs, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "stream=codec_name", "-of", "csv=p=0", filepath.Join(dir, "out.mp4")).Output()
	split := func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }
	if got := strings.Join(strings.FieldsFunc(string(codecs), split), ","); got != "truehd,ac3" {
		t.Fatalf("audio %q, want truehd,ac3 copied", got)
	}
}

// A Blu-ray PCM track fits no HLS segment container, so it is converted even with audio
// transcoding disabled; everything else is copied.
func TestAudioUnfitForSegments(t *testing.T) {
	for codec, want := range map[string]bool{"pcm_bluray": true, "PCM_DVD": true, "truehd": false, "dts": false, "aac": false, "": false} {
		if got := audioUnfitForSegments(codec); got != want {
			t.Errorf("audioUnfitForSegments(%q) = %v, want %v", codec, got, want)
		}
	}
}
