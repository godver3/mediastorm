package handlers

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBurnSubtitlePlan(t *testing.T) {
	probe := &UnifiedProbeResult{VideoWidth: 1920, VideoHeight: 800, SubtitleStreams: []subtitleStreamInfo{
		{Index: 2, Codec: "subrip"},
		{Index: 3, Codec: "hdmv_pgs_subtitle", IsBitmap: true},
		{Index: 4, Codec: "dvd_subtitle", IsBitmap: true, Width: 720, Height: 576},
		{Index: 5, Codec: "dvb_subtitle", IsBitmap: true, Map: "0:i:0x1234"},
	}}
	for _, tc := range []struct {
		caps       *HLSClientCaps
		boxW, boxH int
		want       burnPlan
	}{
		{nil, 0, 0, burnPlan{}},
		{&HLSClientCaps{}, 0, 0, burnPlan{}},
		{&HLSClientCaps{BurnSubtitle: 2}, 0, 0, burnPlan{}}, // text: delivered as text, never burned
		{&HLSClientCaps{BurnSubtitle: 9}, 0, 0, burnPlan{}}, // not in the file
		// PGS without a size in the file: Blu-ray's canvas, not the cropped video's.
		{&HLSClientCaps{BurnSubtitle: 3}, 0, 0, burnPlan{input: "[0:3]", canvas: "1920x1080", width: 1920, height: 800}},
		{&HLSClientCaps{BurnSubtitle: 4}, 1280, 720, burnPlan{input: "[0:4]", canvas: "720x576", width: 1280, height: 532}},
		{&HLSClientCaps{BurnSubtitle: 5}, 0, 0, burnPlan{input: "[0:i:0x1234]", width: 1920, height: 800}},
	} {
		if got := burnSubtitlePlan(probe, tc.caps, tc.boxW, tc.boxH); got != tc.want {
			t.Errorf("caps %+v box %dx%d: %+v, want %+v", tc.caps, tc.boxW, tc.boxH, got, tc.want)
		}
	}
	if got := burnSubtitlePlan(nil, &HLSClientCaps{BurnSubtitle: 3}, 0, 0); got != (burnPlan{}) {
		t.Errorf("without a probe: %+v", got)
	}
	small := &UnifiedProbeResult{VideoWidth: 1280, VideoHeight: 534, SubtitleStreams: probe.SubtitleStreams}
	if got := burnSubtitlePlan(small, &HLSClientCaps{BurnSubtitle: 3}, 0, 0); got.canvas != "1920x1080" {
		t.Errorf("PGS of a 720p encode: canvas %q", got.canvas)
	}
	probe.SubtitleStreams[1].Width, probe.SubtitleStreams[1].Height = 1280, 720
	if got := burnSubtitlePlan(probe, &HLSClientCaps{BurnSubtitle: 3}, 0, 0); got.canvas != "1280x720" {
		t.Errorf("PGS that says its size: canvas %q", got.canvas)
	}
}

func TestFitInBox(t *testing.T) {
	for _, c := range [][6]int{
		{1920, 1080, 0, 0, 1920, 1080},
		{1920, 1080, 1280, 720, 1280, 720},
		{1920, 800, 1280, 720, 1280, 532},
		{1440, 1080, 1280, 720, 960, 720},
		{1280, 720, 1920, 1080, 1280, 720}, // never larger
		{0, 0, 1280, 720, 0, 0},
	} {
		if w, h := fitInBox(c[0], c[1], c[2], c[3]); w != c[4] || h != c[5] {
			t.Errorf("%dx%d in %dx%d: %dx%d, want %dx%d", c[0], c[1], c[2], c[3], w, h, c[4], c[5])
		}
	}
}

// The subtitle is drawn after the encoder's scaling and tone mapping and
// before the upload to a hardware encoder and the timeline reset.
func TestBurnSubtitleFilter(t *testing.T) {
	probe := &UnifiedProbeResult{VideoMap: "0:1"}
	burn := burnPlan{input: "[0:3]", width: 1280, height: 532}
	hdrVAAPI := buildVideoEncodePlanWithLimits(HWAccelCaps{Encode: HWVAAPI, EncodeDevice: "/dev/dri/renderD128", Zscale: true}, true, 1280, 720, 0)
	if hdrVAAPI.Upload != "format=nv12,hwupload" || !strings.HasSuffix(hdrVAAPI.Filter, ","+hdrVAAPI.Upload) {
		t.Fatalf("VAAPI plan: filter %q, upload %q", hdrVAAPI.Filter, hdrVAAPI.Upload)
	}
	picture := hdrVAAPI.pictureFilter()
	got := burnSubtitleFilter(probe, burn, picture, withWebSeekVideoPTSReset(hdrVAAPI.Upload))
	want := "[0:1]" + picture + "[pic];[0:3]scale=1280:532:force_original_aspect_ratio=decrease[sub];" +
		"[pic][sub]overlay=x=(W-w)/2:y=H-h:eof_action=pass:format=auto,setpts=PTS-STARTPTS,format=nv12,hwupload[vburned]"
	if got != want {
		t.Errorf("HDR on VAAPI:\n got %s\nwant %s", got, want)
	}
	if !strings.Contains(picture, "tonemap") || !strings.HasPrefix(picture, "scale=") {
		t.Errorf("picture filters %q: want the scaling and the tone mapping", picture)
	}

	qsv := buildVideoEncodePlanWithLimits(HWAccelCaps{Encode: HWQSV}, false, 0, 0, 0)
	if qsv.pictureFilter() != "" || qsv.Upload != qsv.Filter {
		t.Errorf("QSV plan: picture %q, upload %q, filter %q", qsv.pictureFilter(), qsv.Upload, qsv.Filter)
	}
	got = burnSubtitleFilter(&UnifiedProbeResult{}, burnPlan{input: "[0:3]"}, qsv.pictureFilter(), qsv.Upload)
	if want := "[0:v:0][0:3]overlay=x=(W-w)/2:y=H-h:eof_action=pass:format=auto,format=nv12,hwupload=extra_hw_frames=64,format=qsv[vburned]"; got != want {
		t.Errorf("QSV without a size:\n got %s\nwant %s", got, want)
	}

	cpu := buildVideoEncodePlanWithLimits(HWAccelCaps{}, false, 0, 0, 0)
	if cpu.pictureFilter() != cpu.Filter || cpu.Upload != "" {
		t.Errorf("libx264 plan: picture %q, filter %q", cpu.pictureFilter(), cpu.Filter)
	}
	got = burnSubtitleFilter(&UnifiedProbeResult{}, burnPlan{input: "[0:3]"}, "", "")
	if want := "[0:v:0][0:3]overlay=x=(W-w)/2:y=H-h:eof_action=pass:format=auto,null[vburned]"; got != want {
		t.Errorf("no filters:\n got %s\nwant %s", got, want)
	}
}

// TestBurnedPictureSubtitleEndToEnd plays a black film with a PGS track for
// 1920x1080 that shows a white box in the lower third from its fourth second,
// asking for the track burned in: the box is part of the picture.
// The film may have lost its black bars (the canvas is then fitted into the
// picture), be scaled down for a bitrate limit, or start a second in.
func TestBurnedPictureSubtitleEndToEnd(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	for _, tc := range []struct {
		name       string
		size       string
		maxBitrate int64
		offset     float64
		boxTop     string // a patch inside the box, as part of the picture height
	}{
		{"full frame", "1920x1080", 0, 0, "ih*83/100"},
		{"black bars cut off", "1920x800", 0, 0, "ih*81/100"},
		{"bitrate limit", "1920x1080", 1_500_000, 0, "ih*83/100"},
		{"a second in", "1920x1080", 0, 1, "ih*83/100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testBurnedPictureSubtitle(t, tc.size, tc.maxBitrate, tc.offset, tc.boxTop)
		})
	}
}

// pgsBoxStart is when the film shows testPGSBox: later than ffmpeg's probe of
// the input reads, as in a film, so the subtitle's size is not known then.
const pgsBoxStart = 4.0

func testBurnedPictureSubtitle(t *testing.T, size string, maxBitrate int64, offset float64, boxTop string) {
	dir := t.TempDir()
	sup := filepath.Join(dir, "box.sup")
	if err := os.WriteFile(sup, testPGSBox(), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src.mkv")
	gen := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=black:size="+size+":rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-itsoffset", fmt.Sprint(pgsBoxStart), "-i", sup,
		"-t", "10", "-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
		"-c:a", "aac", "-c:s", "copy", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate: %v %s", err, out)
	}
	files := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer files.Close()
	sourceURL := files.URL + "/src.mkv"
	m := NewHLSManager(filepath.Join(dir, "hls"), "ffmpeg", "ffprobe", nil)
	caps := &HLSClientCaps{TSVideo: []string{"h264"}, TSAudio: []string{"aac"}, NoVideoCopy: true, BurnSubtitle: 2, MaxVideoBitrate: maxBitrate}
	session, err := m.CreateSession(withHLSClientCaps(context.Background(), caps), sourceURL, sourceURL, false, "", false, false, offset, offset, -1, -1, "p", "p", "127.0.0.1", false, "", "web-stable", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.CleanupSession(session.ID)
	rec := httptest.NewRecorder()
	// Half a second into the box, in the output's timeline.
	at := pgsBoxStart + 0.5 - offset
	index := int(at / hlsSegmentDuration)
	name := fmt.Sprintf("segment%d.ts", index)
	m.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/"+name, nil), session.ID, name)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d", name, rec.Code)
	}
	seg := filepath.Join(dir, name)
	writeConcat(t, seg, rec.Body.Bytes())
	// One grey pixel averaged over a patch inside the box (it spans the
	// middle third across), and one above it.
	luma := func(top string) int {
		t.Helper()
		cmd := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-i", seg, "-ss", fmt.Sprintf("%.3f", at-float64(index)*hlsSegmentDuration), "-frames:v", "1",
			"-vf", "crop=iw/48:ih/54:iw*49/100:"+top+",scale=1:1", "-f", "rawvideo", "-pix_fmt", "gray", "-")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || len(out) != 1 {
			t.Fatalf("frame: %v (%d bytes) %s; segment: %s", err, len(out), stderr.String(), ffprobeOut(t, "-show_entries", "format=start_time,duration:stream=codec_name,width,height", "-of", "csv=p=0", seg))
		}
		return int(out[0])
	}
	if in, above := luma(boxTop), luma("ih*50/100"); in < 180 || above > 40 {
		t.Fatalf("luma in the box %d, above it %d: subtitle not burned in; segment: %s", in, above,
			ffprobeOut(t, "-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", seg))
	}
	if maxBitrate > 0 {
		if dims := ffprobeOut(t, "-select_streams", "v", "-show_entries", "stream=width,height", "-of", "csv=p=0", seg); strings.TrimSpace(dims) == "1920,1080" {
			t.Errorf("bitrate limit: the picture kept its size (%s)", dims)
		}
	}
}

// testPGSBox is a Blu-ray subtitle stream (.sup) for 1920x1080 that shows a
// white 640x80 box at 640,860 from 0 to 2 seconds. ffmpeg cannot make
// bitmap subtitles from text, so it is written here.
func testPGSBox() []byte {
	const (
		videoW, videoH = 1920, 1080
		w, h           = 640, 80
		x, y           = (videoW - w) / 2, 860
	)
	var out []byte
	seg := func(pts uint32, kind byte, body []byte) {
		out = append(out, 'P', 'G')
		out = binary.BigEndian.AppendUint32(out, pts)
		out = binary.BigEndian.AppendUint32(out, 0)
		out = append(out, kind)
		out = binary.BigEndian.AppendUint16(out, uint16(len(body)))
		out = append(out, body...)
	}
	u16 := func(v ...int) []byte {
		var b []byte
		for _, n := range v {
			b = binary.BigEndian.AppendUint16(b, uint16(n))
		}
		return b
	}
	line := []byte{0x00, 0xC0 | byte(w>>8), byte(w & 0xFF), 0x01, 0x00, 0x00} // w pixels of colour 1, end of line
	var rle []byte
	for i := 0; i < h; i++ {
		rle = append(rle, line...)
	}
	window := append([]byte{1, 0}, u16(x, y, w, h)...)
	palette := []byte{0, 0, 1, 235, 128, 128, 255} // colour 1: opaque white
	size := len(rle) + 4
	object := append([]byte{0, 0, 0, 0xC0, byte(size >> 16), byte(size >> 8), byte(size)}, u16(w, h)...)
	object = append(object, rle...)

	show := append(u16(videoW, videoH), 0x10)
	show = append(show, u16(0)...)
	show = append(show, 0x80, 0, 0, 1, 0, 0, 0, 0)
	show = append(show, u16(x, y)...)
	seg(0, 0x16, show)
	seg(0, 0x17, window)
	seg(0, 0x14, palette)
	seg(0, 0x15, object)
	seg(0, 0x80, nil)

	hide := append(u16(videoW, videoH), 0x10)
	hide = append(hide, u16(1)...)
	hide = append(hide, 0, 0, 0, 0)
	seg(2*90000, 0x16, hide)
	seg(2*90000, 0x17, window)
	seg(2*90000, 0x80, nil)
	return out
}
