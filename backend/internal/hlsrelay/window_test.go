package hlsrelay

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// dvrPlaylist is a live media playlist of count two-second segments, with one program date at
// its top like many channels have.
func dvrPlaylist(prefix string, first, count int, extra string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:4\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n%s#EXT-X-PROGRAM-DATE-TIME:2026-12-19T11:00:00.000+01:00\n", first, extra)
	for i := first; i < first+count; i++ {
		if i == first+10 {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&b, "#EXTINF:2,\n%s%d.ts\n", prefix, i)
	}
	return b.String()
}

func uris(lines []string) (out []string) {
	for _, line := range lines {
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

func TestTrimLivePlaylistKeepsTheNewestWindow(t *testing.T) {
	in := strings.Split(dvrPlaylist("seg", 1000, 600, "#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n"), "\n")
	out := trimLivePlaylist(in)
	kept := uris(out)
	if len(kept) != LiveWindowSegments || kept[0] != "seg1472.ts" || kept[len(kept)-1] != "seg1599.ts" {
		t.Fatalf("kept %d segments, %v … %v", len(kept), kept[0], kept[len(kept)-1])
	}
	head := strings.Join(out[:8], "\n")
	for _, want := range []string{"#EXTM3U", "#EXT-X-VERSION:4", "#EXT-X-TARGETDURATION:2", "#EXT-X-MEDIA-SEQUENCE:1472",
		"#EXT-X-DISCONTINUITY-SEQUENCE:1", `#EXT-X-KEY:METHOD=AES-128,URI="key"`, "#EXT-X-PROGRAM-DATE-TIME:2026-12-19T11:15:44.000+01:00"} {
		if !slices.Contains(out[:8], want) {
			t.Errorf("the trimmed playlist lacks %s:\n%s", want, head)
		}
	}
	if out[0] != "#EXTM3U" {
		t.Fatalf("the playlist begins with %q", out[0])
	}
	if strings.Count(strings.Join(out, "\n"), "#EXT-X-DISCONTINUITY\n") != 0 {
		t.Fatal("a dropped discontinuity is still listed")
	}
}

func TestTrimLivePlaylistLeavesOtherPlaylists(t *testing.T) {
	for name, body := range map[string]string{
		"short live":  dvrPlaylist("seg", 0, LiveWindowSegments, ""),
		"ended":       dvrPlaylist("seg", 0, 600, "") + "#EXT-X-ENDLIST\n",
		"byte ranges": strings.Replace(dvrPlaylist("seg", 0, 600, ""), "#EXTINF:2,\n", "#EXTINF:2,\n#EXT-X-BYTERANGE:1000\n", 1),
		"master":      "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv.m3u8\n",
		"low latency": strings.Replace(dvrPlaylist("seg", 0, 600, ""), "#EXTINF:2,\n", "#EXT-X-PART:DURATION=1,URI=\"p.ts\"\n#EXTINF:2,\n", 1),
	} {
		in := strings.Split(body, "\n")
		if out := trimLivePlaylist(slices.Clone(in)); !slices.Equal(in, out) {
			t.Errorf("%s: changed", name)
		}
	}
}

// A channel with a long DVR window and several audio renditions: all of its media playlists play.
func TestRelayListsLongPlaylistsWithAudioRendition(t *testing.T) {
	const audioRenditions = 7
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			fmt.Fprint(w, "#EXTM3U\n")
			for i := range audioRenditions {
				fmt.Fprintf(w, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"a%d\",URI=\"audio%d.m3u8\"\n", i, i)
			}
			fmt.Fprint(w, "#EXT-X-STREAM-INF:BANDWIDTH=5000000,AUDIO=\"a\"\nvideo.m3u8\n")
		case "/video.m3u8":
			fmt.Fprint(w, dvrPlaylist("video/", 1641, 3600, ""))
		case "/audio0.m3u8", "/audio1.m3u8", "/audio2.m3u8", "/audio3.m3u8", "/audio4.m3u8", "/audio5.m3u8", "/audio6.m3u8":
			fmt.Fprint(w, dvrPlaylist(strings.TrimSuffix(r.URL.Path[1:], ".m3u8")+"/", 1641, 3600, ""))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	relay, err := StartNormalized(context.Background(), upstream.URL+"/master.m3u8", nil, &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	master, _ := readURL(t, relay.URL)
	var bodies []string
	for _, line := range strings.Split(string(master), "\n") {
		address := line
		if uri := uriAttribute.FindStringSubmatch(line); uri != nil {
			address = uri[1]
		} else if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		body, _ := readURL(t, address) // fails the test unless 200
		bodies = append(bodies, string(body))
	}
	if len(bodies) != 1+audioRenditions {
		t.Fatalf("%d media playlists", len(bodies))
	}
	for _, body := range bodies {
		if n := len(uris(strings.Split(body, "\n"))); n != LiveWindowSegments {
			t.Fatalf("a media playlist lists %d segments", n)
		}
	}
}

// trimmed trims a playlist of count two-second segments built by build(i) and returns the lines.
func trimmed(header string, count int, build func(i int) string) []string {
	var b strings.Builder
	b.WriteString(header)
	for i := range count {
		b.WriteString(build(i))
	}
	return trimLivePlaylist(strings.Split(b.String(), "\n"))
}

func TestTrimLivePlaylistRepeatsKeysOfEachFormatAndTheMap(t *testing.T) {
	out := trimmed("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-DISCONTINUITY-SEQUENCE:5\n"+
		"#EXT-X-MAP:URI=\"init.mp4\"\n"+
		"#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://a\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n"+
		"#EXT-X-KEY:METHOD=AES-128,URI=\"k1\"\n", LiveWindowSegments+3, func(i int) string {
		s := fmt.Sprintf("#EXTINF:2,\nseg%d.ts\n", i)
		if i == 1 {
			s = "#EXT-X-DISCONTINUITY\n#EXT-X-KEY:METHOD=AES-128,URI=\"k2\"\n" + s
		}
		return s
	})
	head := out[:len(out)-2*LiveWindowSegments]
	for _, want := range []string{"#EXT-X-MEDIA-SEQUENCE:10", "#EXT-X-DISCONTINUITY-SEQUENCE:6", `#EXT-X-MAP:URI="init.mp4"`,
		`#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://a",KEYFORMAT="com.apple.streamingkeydelivery"`, `#EXT-X-KEY:METHOD=AES-128,URI="k2"`} {
		if !slices.Contains(head, want) {
			t.Errorf("the trimmed playlist lacks %s:\n%s", want, strings.Join(head, "\n"))
		}
	}
	for _, gone := range []string{`#EXT-X-KEY:METHOD=AES-128,URI="k1"`, "#EXT-X-PLAYLIST-TYPE:EVENT"} {
		if slices.Contains(out, gone) {
			t.Errorf("the trimmed playlist still lists %s", gone)
		}
	}
}

// The first kept segment's own discontinuity and key stay with it and are not counted.
func TestTrimLivePlaylistKeepsTheFirstSegmentsTags(t *testing.T) {
	out := trimmed("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n", LiveWindowSegments+2, func(i int) string {
		s := fmt.Sprintf("#EXTINF:2,\nseg%d.ts\n", i)
		if i == 2 {
			s = "#EXT-X-DISCONTINUITY\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n" + s
		}
		return s
	})
	if slices.ContainsFunc(out, func(l string) bool { return strings.HasPrefix(l, "#EXT-X-DISCONTINUITY-SEQUENCE") }) {
		t.Fatal("the kept discontinuity was counted")
	}
	i := slices.Index(out, "seg2.ts")
	if i < 3 || out[i-3] != "#EXT-X-DISCONTINUITY" || out[i-2] != `#EXT-X-KEY:METHOD=AES-128,URI="k"` ||
		slices.Index(out, `#EXT-X-KEY:METHOD=AES-128,URI="k"`) != i-2 {
		t.Fatalf("the first segment's tags moved:\n%s", strings.Join(out[:i+1], "\n"))
	}
}

// A program date between a segment's EXTINF and its URI dates that segment.
func TestTrimLivePlaylistProgramDateAfterExtinf(t *testing.T) {
	out := trimmed("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n", LiveWindowSegments+2, func(i int) string {
		if i == 0 {
			return "#EXTINF:2,\n#EXT-X-PROGRAM-DATE-TIME:2026-12-19T11:00:00.000Z\nseg0.ts\n"
		}
		return fmt.Sprintf("#EXTINF:2,\nseg%d.ts\n", i)
	})
	if !slices.Contains(out, "#EXT-X-PROGRAM-DATE-TIME:2026-12-19T11:00:04.000Z") {
		t.Fatalf("program date:\n%s", strings.Join(out[:6], "\n"))
	}
}

func TestTrimLivePlaylistCRLF(t *testing.T) {
	body := strings.ReplaceAll(dvrPlaylist("seg", 0, LiveWindowSegments+10, ""), "\n", "\r\n")
	out := trimLivePlaylist(strings.Split(body, "\n"))
	var kept []string
	for _, line := range out {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			kept = append(kept, line)
		}
	}
	if len(kept) != LiveWindowSegments || kept[0] != "seg10.ts" || !slices.Contains(out, "#EXT-X-MEDIA-SEQUENCE:10") {
		t.Fatalf("kept %d from %v", len(kept), kept[:1])
	}
}
