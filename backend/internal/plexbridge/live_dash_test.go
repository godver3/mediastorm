package plexbridge

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLiveManifestListsTheRecording(t *testing.T) {
	p := &play{session: "c1", secret: "s3cret"}
	began := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	// The third segment follows a new stream of the core, two seconds later.
	list := []piece{{number: 4, start: 0, dur: 2}, {number: 5, start: 2, dur: 2}, {number: 6, start: 6, dur: 2.5}}
	body := string(liveManifest(p, list, began, 0, [2]string{"avc1.64001f", "mp4a.40.2"}, began.Add(10*time.Second)))
	for _, want := range []string{
		`type="dynamic"`,
		`availabilityStartTime="2026-12-19T12:00:00.000Z"`,
		`publishTime="2026-12-19T12:00:10.000Z"`,
		`timeShiftBufferDepth="PT8.500S"`,
		`<Location>/video/:/transcode/universal/session/c1/s3cret/live.mpd</Location>`,
		`media="/video/:/transcode/universal/session/c1/s3cret/$RepresentationID$/$Time$.m4s"`,
		`<S t="0" d="2000"/>`, `<S t="2000" d="4000"/>`, `<S t="6000" d="2500"/>`,
		`codecs="avc1.64001f"`, `codecs="mp4a.40.2"`,
		`<UTCTiming schemeIdUri="urn:mpeg:dash:utc:direct:2014" value="2026-12-19T12:00:10.000Z"/>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("manifest lacks %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "mediaPresentationDuration") {
		t.Error("a live manifest has no duration")
	}
	// A conversion that begins later in the recording counts from there.
	body = string(liveManifest(p, list[2:], began.Add(6*time.Second), 6, [2]string{"avc1.64001f", "mp4a.40.2"}, began.Add(10*time.Second)))
	if !strings.Contains(body, `availabilityStartTime="2026-12-19T12:00:06.000Z"`) || !strings.Contains(body, `<S t="0" d="2500"/>`) || strings.Count(body, "<S ") != 2 {
		t.Errorf("a later beginning:\n%s", body)
	}

	// Hours of a source's DVR window are mostly segments of one length: those
	// are one entry each run.
	list = []piece{{number: 1, start: 0, dur: 2}, {number: 2, start: 2, dur: 2}, {number: 3, start: 4, dur: 2}, {number: 4, start: 6, dur: 2}, {number: 5, start: 8, dur: 3}}
	body = string(liveManifest(p, list, began, 0, [2]string{"avc1.64001f", "mp4a.40.2"}, began.Add(time.Minute)))
	if !strings.Contains(body, `<S t="0" d="2000" r="3"/>`) || !strings.Contains(body, `<S t="8000" d="3000"/>`) || strings.Count(body, "<S ") != 4 {
		t.Errorf("runs of equal segments:\n%s", body)
	}
}

// segmentTimes lists the times of the first track's segments in a manifest.
func segmentTimes(manifest string) []string {
	track, _, _ := strings.Cut(manifest, "</SegmentTimeline>")
	var out []string
	for _, m := range regexp.MustCompile(`<S t="(\d+)" d="(\d+)"(?: r="(\d+)")?/>`).FindAllStringSubmatch(track, -1) {
		t, _ := strconv.ParseInt(m[1], 10, 64)
		d, _ := strconv.ParseInt(m[2], 10, 64)
		r, _ := strconv.Atoi(m[3])
		for i := 0; i <= r; i++ {
			out = append(out, strconv.FormatInt(t+int64(i)*d, 10))
		}
	}
	return out
}

// pes is a transport packet that starts a PES packet with the given times.
func pes(stream byte, pts, dts int64) []byte {
	stamp := func(prefix byte, v int64) []byte {
		return []byte{prefix<<4 | byte(v>>29)&0x0E | 1, byte(v >> 22), byte(v>>14) | 1, byte(v >> 7), byte(v<<1) | 1}
	}
	pkt := bytes.Repeat([]byte{0xFF}, 188)
	copy(pkt, []byte{0x47, 0x41, 0x00, 0x10, 0, 0, 1, stream, 0, 0, 0x80})
	if dts < 0 {
		pkt[11], pkt[12] = 0x80, 5
		copy(pkt[13:], stamp(2, pts))
	} else {
		pkt[11], pkt[12] = 0xC0, 10
		copy(pkt[13:], stamp(3, pts))
		copy(pkt[18:], stamp(1, dts))
	}
	return pkt
}

func TestFirstTimeTakesTheEarliestDecodeTime(t *testing.T) {
	const second = 90000
	ts := append(append(pes(0xE0, 1001*second, 1000*second), pes(0xC0, 1000*second+4500, -1)...), pes(0xE0, 1003*second, 1002*second)...)
	if got, ok := firstTime(ts); !ok || got != 1000 {
		t.Fatalf("first time %v %v, want 1000", got, ok)
	}
	if _, ok := firstTime(bytes.Repeat([]byte{0x47}, 188)); ok {
		t.Fatal("a segment without times has one")
	}
}

// tfdt returns a fragment's base decode time.
func tfdt(t *testing.T, media []byte) uint64 {
	i := bytes.Index(media, []byte("tfdt"))
	if i < 0 {
		t.Fatal("the fragment has no tfdt")
	}
	if media[i+4] == 1 {
		return binary.BigEndian.Uint64(media[i+8:])
	}
	return uint64(binary.BigEndian.Uint32(media[i+8:]))
}

// Plex Web asks for live TV as DASH. The manifest lists the recording on its
// own clock; the segments are the channel's, split into picture and sound.
func TestLiveDash(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	dir := t.TempDir()
	// A channel whose clock is far from 0, as a real one's is.
	gen := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "12", "-c:v", "libx264", "-g", "50", "-c:a", "aac", "-output_ts_offset", "5000",
		"-f", "hls", "-hls_time", "2", "-hls_list_size", "0", "-hls_segment_filename", filepath.Join(dir, "segment%d.ts"), filepath.Join(dir, "stream.m3u8"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	s := newTestServer(t)
	liveCore(t, s)
	playlist, _ := os.ReadFile(filepath.Join(dir, "stream.m3u8"))
	s.core.handle("GET /videos/"+channelGUID+"/hls/h1/stream.m3u8", func(w http.ResponseWriter, _ *http.Request) { w.Write(playlist) })
	for i := 0; i < 6; i++ {
		data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("segment%d.ts", i)))
		if err != nil {
			t.Fatal(err)
		}
		s.core.handle(fmt.Sprintf("GET /videos/%s/hls/h1/segment%d.ts", channelGUID, i), func(w http.ResponseWriter, _ *http.Request) { w.Write(data) })
	}
	const session = "X-Plex-Session-Identifier=tv1"
	item := s.tree("POST", "/livetv/dvrs/1/channels/"+text(s.ids.num(channelGUID))+"/tune?"+session).child("MediaSubscription").child("MediaGrabOperation").child("Metadata")
	// The tune's answer says how far back the recording reaches: here, as with
	// a source's DVR window, to before the tune.
	if to, _ := strconv.ParseFloat(item.child("Media").child("TranscodeSession").str("maxOffsetAvailable"), 64); to < 11.9 {
		t.Fatalf("the tune reports %v s recorded", to)
	}
	q := "path=" + url.QueryEscape(item.str("key")) + "&protocol=dash&hasMDE=1&directPlay=0&directStream=1&session=c1&" + session
	if d := s.tree("GET", "/video/:/transcode/universal/decision?"+q); d.str("generalDecisionCode") != "1001" {
		t.Fatalf("decision: %v", d.attrs)
	}
	start := s.get("GET", "/video/:/transcode/universal/start.mpd?"+q)
	manifest := start.Body.String()
	if start.Code != http.StatusOK || start.Header().Get("Content-Type") != "application/dash+xml" || !strings.Contains(manifest, `type="dynamic"`) {
		t.Fatalf("start.mpd: %d %s %s", start.Code, start.Header().Get("Content-Type"), manifest)
	}
	if !regexp.MustCompile(`codecs="avc1\.[0-9a-fA-F]{6}"`).MatchString(manifest) || !strings.Contains(manifest, `codecs="mp4a.40.2"`) {
		t.Fatalf("codecs:\n%s", manifest)
	}
	// It begins at the present: the last six seconds, counted from there.
	times := segmentTimes(manifest)
	if len(times) != 3 || times[0] != "0" {
		t.Fatalf("segments: %v\n%s", times, manifest)
	}
	// With an offset it begins there.
	past := strings.Replace(q, "session=c1", "session=c2", 1) + "&offset=1"
	s.tree("GET", "/video/:/transcode/universal/decision?"+past)
	if all := segmentTimes(s.get("GET", "/video/:/transcode/universal/start.mpd?"+past).Body.String()); len(all) != 6 || all[0] != "0" {
		t.Fatalf("from the offset: %v", all)
	}
	base := regexp.MustCompile(`<Location>(.*)/live\.mpd</Location>`).FindStringSubmatch(manifest)
	if base == nil {
		t.Fatalf("no location:\n%s", manifest)
	}

	s.anonymous = true // players send no token
	if again := s.get("GET", base[1]+"/live.mpd"); again.Code != http.StatusOK || !strings.Contains(again.Body.String(), `type="dynamic"`) {
		t.Fatalf("live.mpd: %d", again.Code)
	}
	for track, scale := range []float64{90000, 48000} {
		header := s.get("GET", fmt.Sprintf("%s/%d/header", base[1], track))
		if header.Code != http.StatusOK || !bytes.Contains(header.Body.Bytes(), []byte("moov")) {
			t.Fatalf("header %d: %d", track, header.Code)
		}
		for _, at := range times[:2] {
			seg := s.get("GET", fmt.Sprintf("%s/%d/%s.m4s", base[1], track, at))
			if seg.Code != http.StatusOK || !bytes.Contains(seg.Body.Bytes(), []byte("moof")) {
				t.Fatalf("segment %d/%s: %d", track, at, seg.Code)
			}
			want, _ := strconv.ParseFloat(at, 64)
			// Sound may begin a little after the picture.
			if got := float64(tfdt(t, seg.Body.Bytes())) / scale * 1000; got < want-50 || got > want+200 {
				t.Errorf("segment %d/%s begins at %.0f ms", track, at, got)
			}
		}
	}
	if got := s.get("GET", base[1]+"/0/1234.m4s"); got.Code != http.StatusNotFound {
		t.Fatalf("a time that is no segment's answers %d", got.Code)
	}
}
