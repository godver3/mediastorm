package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestCuesOutput(t *testing.T) {
	run := func(caps *HLSClientCaps, cast bool, segment int) string {
		tr := &transcodeRun{session: &HLSSession{ID: "s", OutputDir: "out", ClientCaps: caps}, stableCastMode: cast, castSegmentStartNumber: segment,
			subtitleStreams: []subtitleStreamInfo{{Index: 2, Codec: "subrip"}, {Index: 3, Codec: "ass", Map: "0:i:0x1003"}, {Index: 4, Codec: "mov_text"}, {Index: 5, Codec: "hdmv_pgs_subtitle", IsBitmap: true}, {Index: 6, Codec: "ttml"}}}
		args := tr.cuesOutputArgs()
		if len(args) == 0 {
			return ""
		}
		file := filepath.Base(args[len(args)-1])
		return strings.Join(args[:len(args)-1], " ") + " " + file[:len("cues-")] + filepath.Ext(file)
	}
	for _, c := range []struct {
		name    string
		caps    *HLSClientCaps
		cast    bool
		segment int
		want    string
	}{
		{"no wishes", nil, false, 0, ""},
		{"none", &HLSClientCaps{}, false, 0, ""},
		{"SubRip", &HLSClientCaps{TextSubtitle: 2}, false, 7, "-avoid_negative_ts disabled -map 0:2 -c:s copy -flush_packets 1 -f srt cues-.srt"},
		{"ASS", &HLSClientCaps{TextSubtitle: 3}, false, 0, "-avoid_negative_ts disabled -map 0:i:0x1003 -c:s copy -flush_packets 1 -f ass -ignore_readorder 1 cues-.ass"},
		{"MP4 text, an encode from segment 5", &HLSClientCaps{TextSubtitle: 4}, true, 5, "-avoid_negative_ts disabled -output_ts_offset 10.000 -map 0:4 -c:s subrip -flush_packets 1 -f srt cues-.srt"},
		{"TTML", &HLSClientCaps{TextSubtitle: 6}, false, 0, ""},
		{"a picture subtitle", &HLSClientCaps{TextSubtitle: 5}, false, 0, ""},
		{"not in the file", &HLSClientCaps{TextSubtitle: 9}, false, 0, ""},
	} {
		if got := run(c.caps, c.cast, c.segment); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// TestCuesEndToEnd plays a film with a SubRip and an ASS track, copied and
// encoded: next to a segment are the lines shown in it, at the title's times,
// from the start and after a jump, which starts another run.
func TestCuesEndToEnd(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	dir := t.TempDir()
	var srt strings.Builder
	for i := 0; i < 600; i += 2 {
		at := func(s float64) string {
			return fmt.Sprintf("%02d:%02d:%02d,%03d", int(s)/3600, int(s)/60%60, int(s)%60, int(s*1000+0.5)%1000)
		}
		fmt.Fprintf(&srt, "%d\n%s --> %s\nline %d\n\n", i/2+1, at(float64(i)+0.5), at(float64(i)+1.5), i)
	}
	if err := os.WriteFile(filepath.Join(dir, "lines.srt"), []byte(srt.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, x264 := range map[string]string{"src.mkv": "bframes=0", "open.mkv": "open-gop=1:bframes=2:b-adapt=0"} {
		gen := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-i", filepath.Join(dir, "lines.srt"),
			"-t", "600", "-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "2:s", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-x264-params", x264, "-c:a", "aac",
			"-c:s:0", "srt", "-c:s:1", "ass", filepath.Join(dir, name))
		if out, err := gen.CombinedOutput(); err != nil {
			t.Fatalf("generate: %v %s", err, out)
		}
	}
	files := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer files.Close()
	m := NewHLSManager(filepath.Join(dir, "hls"), "ffmpeg", "ffprobe", nil)
	for _, c := range []struct {
		name     string
		file     string
		subtitle int
		encode   bool
		line     string // the times of a line and its number, half a second in; ffmpeg moves all tracks alike by up to 23 ms
	}{
		{"SubRip, copied", "src.mkv", 2, false, `(?m)^%02d:%02d:%02d,5[0-2]\d --> %02d:%02d:%02d,5[0-2]\d\nline %d$`},
		{"SubRip, copied, open GOPs", "open.mkv", 2, false, `(?m)^%02d:%02d:%02d,5[0-2]\d --> %02d:%02d:%02d,5[0-2]\d\nline %d$`},
		{"SubRip, encoded", "src.mkv", 2, true, `(?m)^%02d:%02d:%02d,5[0-2]\d --> %02d:%02d:%02d,5[0-2]\d\nline %d$`},
		{"ASS, copied", "src.mkv", 3, false, `(?m)^Dialogue: 0,%d:%02d:%02d\.5[0-2],%d:%02d:%02d\.5[0-2],Default,,0,0,0,,line %d$`},
		{"ASS, encoded", "src.mkv", 3, true, `(?m)^Dialogue: 0,%d:%02d:%02d\.5[0-2],%d:%02d:%02d\.5[0-2],Default,,0,0,0,,line %d$`},
	} {
		t.Run(c.name, func(t *testing.T) {
			source := files.URL + "/" + c.file
			caps := &HLSClientCaps{TSVideo: []string{"h264"}, TSAudio: []string{"aac"}, NoVideoCopy: c.encode, TextSubtitle: c.subtitle, RepeatConfig: true}
			session, err := m.CreateSession(withHLSClientCaps(context.Background(), caps), source, source, false, "", false, false, 0, 0, -1, -1, "p", "p", "127.0.0.1", false, "", "web-stable", 600, "")
			if err != nil {
				t.Fatal(err)
			}
			defer m.CleanupSession(session.ID)
			if session.usesStableCopyTimeline() == c.encode {
				t.Fatalf("copied: %v", session.usesStableCopyTimeline())
			}
			get := func(name string) string {
				t.Helper()
				rec := httptest.NewRecorder()
				m.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/"+name, nil), session.ID, name)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: %d", name, rec.Code)
				}
				return rec.Body.String()
			}
			starts := make([]float64, 300)
			for i := range starts {
				starts[i] = float64(i) * hlsSegmentDuration
			}
			if !c.encode {
				starts = session.copyStarts()
			}
			for _, n := range []int{0, 1, len(starts) - 5, len(starts) - 4} {
				// The client repacks each segment on its own.
				repack := exec.Command("ffmpeg", "-v", "error", "-i", "pipe:0", "-map", "0:v:0", "-c", "copy", "-f", "matroska", "-y", filepath.Join(dir, "segment.mkv"))
				repack.Stdin = strings.NewReader(get(fmt.Sprintf("segment%d.ts", n)))
				if out, err := repack.CombinedOutput(); err != nil {
					t.Errorf("segment %d cannot be repacked: %v %s", n, err, out)
				}
				cues := strings.ReplaceAll(get(hlsCuesFile), "\r", "")
				for s := int(starts[n]+1.999) / 2 * 2; float64(s)+0.5 < starts[n+1]; s += 2 {
					h, min, sec := s/3600, s/60%60, s%60
					if want := fmt.Sprintf(c.line, h, min, sec, h, min, sec+1, s); !regexp.MustCompile(want).MatchString(cues) {
						t.Errorf("segment %d (from %.3f): %q is missing; the end is\n%s", n, starts[n], want, cues[max(0, len(cues)-300):])
					}
				}
			}
			if files, _ := filepath.Glob(filepath.Join(session.OutputDir, "cues-*")); len(files) != 2 {
				t.Errorf("runs with cues: %d, want the first and one after the jump", len(files))
			}
		})
	}
}
