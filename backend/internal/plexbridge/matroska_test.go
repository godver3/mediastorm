package plexbridge

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

func TestSubRipLines(t *testing.T) {
	// Two files in one, the first with a line that has an empty one in it and
	// one that never shows.
	got := parseSRT("\xef\xbb\xbf1\r\n00:00:01,000 --> 00:00:02,500\r\n<i>Eins</i>\r\nzwei\r\n\r\n2\r\n00:00:03,000 --> 00:00:04,000\r\noben\r\n\r\nunten\r\n\r\n" +
		"3\r\n00:00:05,000 --> 00:00:05,000\r\nnie\r\n\r\n\n\n1\n01:00:00.5 --> 01:00:01.25 X1:0\n1984\n")
	want := []cue{{1000, 2500, "<i>Eins</i>\nzwei"}, {3000, 4000, "oben\n\nunten"}, {3600500, 3601250, "1984"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestStyledLines(t *testing.T) {
	script := "[Script Info]\r\nScriptType: v4.00+\r\n\r\n[Events]\r\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\r\n"
	header, got := parseASS(script + "Comment: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,no\r\nDialogue: 3,0:00:01.50,0:00:02.00,Top,Ann,1,2,3,,Hi, {\\i1}you\r\n\n\n" +
		script + "Dialogue: Marked=0,1:00:00.00,1:00:01.00,Default,,0,0,0,,late\n")
	if want := []cue{{1500, 2000, "3,Top,Ann,1,2,3,,Hi, {\\i1}you"}, {3600000, 3601000, "0,Default,,0,0,0,,late"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("lines %+v", got)
	}
	if want := strings.ReplaceAll(script, "\r", ""); header != want {
		t.Errorf("header %q", header)
	}
	// Fonts in a script are many lines, and it is read for every segment.
	fonts := script + strings.Repeat(strings.Repeat("M", 80)+"\n", 50000)
	begun := time.Now()
	if header, _ = parseASS(fonts + "Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,x\n"); len(header) != len(strings.ReplaceAll(fonts, "\r", "")) {
		t.Errorf("header with fonts: %d bytes", len(header))
	}
	if took := time.Since(begun); took > 3*time.Second {
		t.Errorf("a script with fonts took %s", took)
	}
}

func TestLinesOfASegment(t *testing.T) {
	a, b, long, late := cue{1000, 2000, "a"}, cue{5000, 6000, "b"}, cue{3000, 9000, "long"}, cue{3500, 4500, "late"}
	m := newMatroska(dto.MediaStream{Codec: "srt"})
	check := func(name string, n int, cues, want []cue) {
		t.Helper()
		if got := m.due(n, int64(n)*4000, int64(n+1)*4000, cues); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	check("first", 0, []cue{long, a, b, a}, []cue{a, long})
	check("next, with a line that was written late", 1, []cue{a, b, long, late}, []cue{late, b})
	check("again", 1, []cue{a, b, long, late}, []cue{late, b})
	check("nothing new", 2, []cue{a, b, long, late}, nil)
	check("back: all on screen", 1, []cue{a, b, long, late}, []cue{long, late, b})
	check("far ahead", 20, []cue{a, b, long, late}, nil)
	m.due(0, 0, 4000, []cue{long})
	m.restart()
	check("begun anew", 1, []cue{long}, []cue{long})

	m = newMatroska(dto.MediaStream{Codec: "ass"})
	check("styled", 0, []cue{a}, []cue{{1000, 2000, "0,a"}})
	check("styled, next", 1, []cue{a, b}, []cue{{5000, 6000, "1,b"}})
	check("styled, back: numbers stay", 0, []cue{a, b}, []cue{{1000, 2000, "0,a"}})
}

func TestMatroskaPlaylists(t *testing.T) {
	for in, want := range map[string]string{
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-DISCONTINUITY\n#EXTINF:4,\nsegment0.ts\n#EXTINF:4,\nsegment1.ts\n":          "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"header\"\n#EXTINF:4,\nsegment0.ts\n#EXTINF:4,\nsegment1.ts\n",
		"#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\nsegment0.m4s\n":                           "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"header\"\n#EXTINF:4,\nsegment0.m4s\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1.64001f,mp4a.40.2\",RESOLUTION=1280x720\nx/stream.m3u8\n": "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=1280x720\nx/stream.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:CODECS=\"avc1.64001f\",BANDWIDTH=1\nx/stream.m3u8\n":                               "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nx/stream.m3u8\n",
	} {
		if got := string(matroskaPlaylist([]byte(in))); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestDamagedMatroska(t *testing.T) {
	whole := bytes.Join([][]byte{element(idEBML), elementID(idSegment), {0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		element(idInfo, element(idLength, make([]byte, 8)), uintElement(0x2AD7B1, 1000000)), element(idTracks, uintElement(idTrackUID, 1)), cueCluster(1500, 2500, "x"), element(0xEC, make([]byte, 9))}, nil)
	_, info, tracks, media, err := splitMatroska(whole)
	if err != nil || len(media) != 1 || media[0].from != 1500 || !bytes.Equal(info, uintElement(0x2AD7B1, 1000000)) || !bytes.Equal(tracks, uintElement(idTrackUID, 1)) {
		t.Fatalf("info %x, tracks %x, media %v, %v", info, tracks, media, err)
	}
	for n := range whole { // no cut makes it panic
		_, _, _, _, _ = splitMatroska(whole[:n])
	}
	if _, _, _, _, err := splitMatroska(whole[:len(whole)-1]); err == nil {
		t.Error("cut short: no error")
	}
	for _, b := range [][]byte{{0x00}, {0x1A}, {0x1A, 0x45, 0xDF, 0xA3, 0x00}, {0xEC, 0x08, 1}} {
		if _, _, _, err := nextElement(b); err == nil {
			t.Errorf("%x: no error", b)
		}
	}
}

// phoneProfile is what Plex for Android says it takes from a conversion.
const phoneProfile = "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264,hevc&audioCodec=aac,ac3&subtitleCodec=ass,ssa,srt,mov_text,webvtt,text)"

// film answers the questions about a film with every kind of subtitle:
// SubRip 2, ASS 3, PGS 4, MP4 text 5, and beside the file SubRip 6 and SSA 7.
func (s *testServer) film(subtitle int, audio string) (ask func(more string) string) {
	streams := []dto.MediaStream{{Type: "Video", Codec: "h264"}, {Type: "Audio", Index: 1, Codec: audio},
		{Type: "Subtitle", Index: 2, Codec: "subrip", Language: "eng", IsTextSubtitleStream: true}, {Type: "Subtitle", Index: 3, Codec: "ass", IsTextSubtitleStream: true},
		{Type: "Subtitle", Index: 4, Codec: "pgssub"}, {Type: "Subtitle", Index: 5, Codec: "mov_text", IsTextSubtitleStream: true},
		{Type: "Subtitle", Index: 6, Codec: "subrip", IsTextSubtitleStream: true, IsExternal: true},
		{Type: "Subtitle", Index: 7, Codec: "ssa", IsTextSubtitleStream: true, IsExternal: true}}
	ticks, sound := int64(8*10_000_000), 1
	source := dto.MediaSourceInfo{ID: filmGUID, Container: "mkv", MediaStreams: streams, RunTimeTicks: &ticks, DefaultAudioStreamIndex: &sound, TranscodingURL: "/videos/" + filmGUID + "/master.m3u8?PlaySessionId=c1"}
	if subtitle > 0 {
		source.DefaultSubtitleStreamIndex = &subtitle
	}
	s.core.answer("GET /items/"+filmGUID, dto.BaseItemDto{ID: filmGUID, Name: "Film", Type: dto.KindMovie, MediaSources: []dto.MediaSourceInfo{source}})
	s.core.answer("POST /items/"+filmGUID+"/playbackinfo", dto.PlaybackInfoResponse{PlaySessionID: "c1", MediaSources: []dto.MediaSourceInfo{source}})
	return func(more string) string {
		q := url.Values{"protocol": {"hls"}, "directPlay": {"0"}, "directStream": {"1"}, "directStreamAudio": {"1"}, "hasMDE": {"1"}, "session": {"x"},
			"path": {"/library/metadata/" + text(s.ids.num(filmGUID))}, "X-Plex-Client-Profile-Extra": {phoneProfile}}
		extra, _ := url.ParseQuery(more)
		for name, value := range extra {
			q[name] = value
		}
		return q.Encode()
	}
}

const universal = "/video/:/transcode/universal/"

func TestDecisionForATextSubtitle(t *testing.T) {
	const auto = "subtitles=auto&advancedSubtitles=text"
	for name, c := range map[string]struct {
		subtitle           int
		audio, query       string
		box, stream, sound string // stream: codec decision location
	}{
		"SubRip":                         {2, "ac3", auto, "mkv", "srt copy segments-av", "copy"},
		"ASS":                            {3, "aac", auto, "mkv", "ass copy segments-av", "copy"},
		"MP4 text":                       {5, "aac", auto, "mkv", "srt transcode segments-av", "copy"},
		"beside the file":                {6, "aac", "subtitles=embedded", "mkv", "srt copy segments-av", "copy"},
		"a phone and Dolby":              {2, "ac3", auto + "&X-Plex-Product=Plex+for+Android+(Mobile)", "mkv", "srt copy segments-av", "transcode"},
		"a phone and Dolby, no subtitle": {0, "ac3", auto + "&X-Plex-Product=Plex+for+Android+(Mobile)", "mpegts", "", "copy"},
		"SSA beside the file":            {7, "aac", auto, "mkv", "srt transcode segments-av", "copy"},
		"a picture":                      {4, "aac", auto, "mpegts", "pgs burn segments-av", "copy"},
		"the app shows it itself":        {2, "aac", "subtitles=none", "mpegts", "srt ignore sidecar-subs", "copy"},
		"sent separately":                {2, "aac", "subtitles=sidecar", "mpegts", "ass transcode segments-subs", "copy"},
		"DASH":                           {2, "aac", auto + "&protocol=dash", "mp4", "ass transcode segments-subs", "copy"},
		"DASH, the app shows it itself":  {2, "aac", "subtitles=none&protocol=dash", "mp4", "", "copy"},
		"an app that wants MPEG-TS":      {2, "aac", auto + "&X-Plex-Client-Profile-Extra=" + url.QueryEscape(strings.Replace(phoneProfile, "mkv", "mpegts", 1)), "mpegts", "ass transcode segments-subs", "copy"},
	} {
		s := newTestServer(t)
		media := s.tree("GET", universal+"decision?"+s.film(c.subtitle, c.audio)(c.query)).child("Metadata").child("Media")
		part := media.child("Part")
		stream, sound := "", ""
		for _, st := range part.list("Stream") {
			switch st.str("streamType") {
			case "2":
				sound = st.str("decision")
			case "3":
				stream = strings.Join([]string{st.str("codec"), st.str("decision"), st.str("location")}, " ")
			}
		}
		if media.str("container") != c.box || part.str("container") != c.box || stream != c.stream || sound != c.sound {
			t.Errorf("%s: %s, subtitle %q, sound %s; want %s, %q, %s", name, media.str("container"), stream, sound, c.box, c.stream, c.sound)
		}
	}
}

// A phone cannot play Dolby in Matroska. Where audio is never converted it gets
// MPEG-TS as before.
func TestDolbyThatIsKept(t *testing.T) {
	for _, codec := range []string{"ac3", "truehd"} {
		for kept, want := range map[bool]string{true: "mpegts", false: "mkv"} {
			s := newTestServer(t)
			s.deps.KeepsAudio = func() bool { return kept }
			query := s.film(2, codec)("subtitles=auto&advancedSubtitles=text&X-Plex-Product=Plex+for+Android+(Mobile)")
			if got := s.tree("GET", universal+"decision?"+query).child("Metadata").child("Media").str("container"); got != want {
				t.Errorf("%s is kept: %t: %s, want %s", codec, kept, got, want)
			}
		}
	}
}

// converts4s is a core that converts a film into these segments of 4 s, of six
// in its playlist. It returns the query the stream was asked for with.
func (s *testServer) converts4s(hls, cues string, segments ...string) *string {
	query := new(string)
	s.core.handle("GET /videos/"+filmGUID+"/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		*query = r.URL.RawQuery
		http.Redirect(w, r, hls+"stream.m3u8", http.StatusFound)
	})
	s.core.handle("GET "+hls+"stream.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:6\n")
		for i := range 6 {
			fmt.Fprintf(w, "#EXTINF:4,\nsegment%d.ts?token=t\n", i)
		}
		fmt.Fprint(w, "#EXT-X-ENDLIST\n")
	})
	for i, file := range segments {
		s.core.handle(fmt.Sprintf("GET %ssegment%d.ts", hls, i), func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, file) })
	}
	s.core.handle("GET "+hls+"cues", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, cues) })
	return query
}

// segmentsThatLackATrack makes both.ts, mute.ts and blind.ts, 4 s each, and
// returns where they are.
func segmentsThatLackATrack(t *testing.T) func(name string) string {
	t.Helper()
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=4", "-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", at("both.ts")},
		{"-i", at("both.ts"), "-c", "copy", "-bsf:a", "noise=drop=1", at("mute.ts")},
		{"-i", at("both.ts"), "-c", "copy", "-bsf:v", "noise=drop=1", at("blind.ts")},
	} {
		if out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	return at
}

// TestSegmentsThatLackATrack plays a film whose sound begins after 4 s and
// goes on after the picture has ended: every segment has what there is, under
// the numbers of a header that names both, wherever the playback starts.
func TestSegmentsThatLackATrack(t *testing.T) {
	at := segmentsThatLackATrack(t)
	for _, offset := range []string{"0", "13", "21"} {
		s := newTestServer(t)
		s.converts4s("/videos/"+filmGUID+"/hls/h1/", "1\n00:00:01,000 --> 00:00:23,000\nx\n", at("mute.ts"), at("both.ts"), at("both.ts"), at("both.ts"), at("both.ts"), at("blind.ts"))
		master := strings.TrimSpace(s.get("GET", universal+"start.m3u8?"+s.film(2, "aac")("subtitles=auto&advancedSubtitles=text&offset="+offset)).Body.String())
		base := universal + master[strings.LastIndexByte(master, '\n')+1:]
		base = base[:strings.LastIndexByte(base, '/')+1]
		header := s.get("GET", base+"header")
		for i, want := range []string{"h264,96 aac,0 subrip,1", "h264,96 aac,174 subrip,0", "", "", "", "h264,0 aac,174 subrip,1"} {
			if want == "" {
				continue
			}
			segment := s.get("GET", fmt.Sprintf("%ssegment%d.ts", base, i))
			if header.Code != http.StatusOK || segment.Code != http.StatusOK {
				t.Fatalf("from %s: header %d, segment %d: %d", offset, header.Code, i, segment.Code)
			}
			if err := os.WriteFile(at("x.mkv"), slices.Concat(header.Body.Bytes(), segment.Body.Bytes()), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("ffprobe", "-v", "error", "-of", "csv=p=0", "-count_packets", "-show_entries", "stream=codec_name,nb_read_packets", at("x.mkv")).Output()
			if got := strings.ReplaceAll(strings.Join(strings.Fields(string(out)), " "), "N/A", "0"); err != nil || got != want {
				t.Errorf("from %s, segment %d: %q, want %q (%v)", offset, i, got, want, err)
			}
		}
	}
}

// The header is kept for the whole playback. If the segment it needs cannot be
// had, or the lines cannot be read, the next one must be made anew.
func TestAPoorHeaderIsNotKept(t *testing.T) {
	at := segmentsThatLackATrack(t)
	const hls = "/videos/" + filmGUID + "/hls/h1/"
	start := func(subtitle int, segments ...string) (*testServer, string) {
		s := newTestServer(t)
		s.converts4s(hls, "[Script Info]\n\n[V4+ Styles]\nStyle: Fancy,Comic\n\n[Events]\n", segments...)
		master := strings.TrimSpace(s.get("GET", universal+"start.m3u8?"+s.film(subtitle, "aac")("subtitles=auto&advancedSubtitles=text&offset=0")).Body.String())
		list := universal + master[strings.LastIndexByte(master, '\n')+1:]
		return s, list[:strings.LastIndexByte(list, '/')+1] + "header"
	}
	gone := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }

	s, header := start(2, at("mute.ts"), at("both.ts"), at("both.ts"))
	s.core.handle("GET "+hls+"segment3.ts", gone)
	if w := s.get("GET", header); w.Code == http.StatusOK {
		t.Error("a header although the middle of the title was not to be had")
	}
	s.core.handle("GET "+hls+"segment3.ts", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, at("both.ts")) })
	if w := s.get("GET", header); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("A_AAC")) {
		t.Errorf("asked again: %d, or no sound", w.Code)
	}

	s, header = start(2, at("blind.ts"), at("blind.ts"), at("blind.ts"), at("blind.ts"))
	if w := s.get("GET", header); w.Code == http.StatusOK {
		t.Error("a header for a title without a picture")
	}

	s, header = start(3, at("both.ts"))
	lines := s.core.routes["GET "+hls+"cues"]
	s.core.handle("GET "+hls+"cues", gone)
	if w := s.get("GET", header); w.Code != http.StatusOK || bytes.Contains(w.Body.Bytes(), []byte("Fancy")) {
		t.Errorf("without the lines: %d", w.Code)
	}
	s.core.handle("GET "+hls+"cues", lines)
	if w := s.get("GET", header); !bytes.Contains(w.Body.Bytes(), []byte("Style: Fancy,Comic")) {
		t.Error("the styles stay away")
	}
}

// A line goes in front of the stretch of media it begins in.
func TestLinesAmongTheMedia(t *testing.T) {
	m := newMatroska(dto.MediaStream{Codec: "srt"})
	media := []cluster{{0, []byte("<0>")}, {1000, []byte("<1>")}, {2000, []byte("<2>")}}
	got := slices.Concat(m.fill(0, 0, 4000, media, []cue{{from: 1500, to: 1800, text: "late"}, {from: 0, to: 500, text: "early"}})...)
	want := slices.Concat(cueCluster(0, 500, "early"), []byte("<0>"), cueCluster(1500, 1800, "late"), []byte("<1><2>"))
	if !bytes.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

// TestSegmentsWithASubtitle plays 8 s in segments of 4: what the core makes is
// repacked, and the lines of each segment are in it.
func TestSegmentsWithASubtitle(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	dir := t.TempDir()
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=8", "-f", "lavfi", "-i", "sine=duration=8", "-c:v", "libx264", "-preset", "ultrafast", "-g", "96",
		"-c:a", "aac", "-f", "segment", "-segment_format", "mpegts", "-segment_time", "4", filepath.Join(dir, "segment%d.ts")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	const (
		srt    = "1\n00:00:01,000 --> 00:00:02,000\none\n\n2\n00:00:03,000 --> 00:00:07,000\nacross\n\n3\n00:00:05,000 --> 00:00:06,000\ntwo\n"
		script = "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname\nStyle: Fancy,Comic\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
			"Dialogue: 0,0:00:01.00,0:00:02.00,Fancy,,0,0,0,,one\nDialogue: 0,0:00:03.00,0:00:07.00,Fancy,,0,0,0,,across\nDialogue: 0,0:00:05.00,0:00:06.00,Fancy,,0,0,0,,two\n"
	)
	for _, c := range []struct {
		name     string
		subtitle int
		codec    string
		lines    string
	}{{"SubRip", 2, "subrip", srt}, {"ASS", 3, "ass", script}, {"beside the file", 6, "subrip", srt}} {
		t.Run(c.name, func(t *testing.T) {
			s := newTestServer(t)
			query := s.film(c.subtitle, "aac")("subtitles=auto&advancedSubtitles=text&offset=5")
			hls := "/videos/" + filmGUID + "/hls/h1/"
			stream := s.converts4s(hls, c.lines, filepath.Join(dir, "segment0.ts"), filepath.Join(dir, "segment1.ts"))
			s.core.handle("GET /videos/"+filmGUID+"/"+filmGUID+"/subtitles/6/stream.srt", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, c.lines) })

			body := func(path string) []byte {
				t.Helper()
				w := s.get("GET", path)
				if w.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", path, w.Code, w.Body)
				}
				return w.Body.Bytes()
			}
			master := strings.Split(strings.TrimSpace(string(body(universal+"start.m3u8?"+query))), "\n")
			if strings.Contains(strings.Join(master, ""), "CODECS") {
				t.Errorf("master playlist %q names codecs", master)
			}
			list := universal + master[len(master)-1]
			base := list[:strings.LastIndexByte(list, '/')+1]
			if got := string(body(list)); !strings.Contains(got, "#EXT-X-MAP:URI=\"header\"\n#EXTINF:4,\nsegment0.ts\n") {
				t.Errorf("playlist %q", got)
			}
			header := body(base + "header")
			if n := s.core.asked("GET " + hls + "segment0.ts"); n != 0 {
				t.Error("the header was made from a segment before the place playback starts at")
			}
			probe := func(parts ...[]byte) string {
				t.Helper()
				file := filepath.Join(t.TempDir(), "x.mkv")
				if err := os.WriteFile(file, bytes.Join(append([][]byte{header}, parts...), nil), 0o600); err != nil {
					t.Fatal(err)
				}
				var out []byte
				for _, args := range [][]string{{"-show_entries", "stream=codec_name:format=duration"}, {"-select_streams", "s", "-show_entries", "packet=pts_time,duration_time"}, {"-select_streams", "v", "-show_entries", "packet=pts_time", "-read_intervals", "%+#1"}} {
					b, err := exec.Command("ffprobe", append(append([]string{"-v", "error", "-of", "csv=p=0"}, args...), file)...).CombinedOutput()
					if err != nil {
						t.Fatalf("%v %s", err, b)
					}
					out = append(append(out, bytes.ReplaceAll(bytes.TrimSpace(b), []byte("\n"), []byte(" "))...), '|')
				}
				return string(out)
			}
			first, second := body(base+"segment0.ts"), body(base+"segment1.ts")
			near := func(name, got, lines string, from float64) {
				t.Helper()
				f := strings.Split(got, "|")
				var at float64
				fmt.Sscan(strings.Trim(f[2], ","), &at)
				if f[0] != "h264 aac "+c.codec+" N/A" || f[1] != lines || at < from || at > from+0.1 {
					t.Errorf("%s: %q", name, f)
				}
			}
			near("both", probe(first, second), "1.000000,1.000000 3.000000,4.000000 5.000000,1.000000", 0)
			near("the second alone", probe(second), "5.000000,1.000000", 4)
			one, two := "one", "two"
			if c.codec == "ass" {
				one, two = "0,0,Fancy,,0,0,0,,one", "2,0,Fancy,,0,0,0,,two"
				if !bytes.Contains(header, []byte("Style: Fancy,Comic\n")) {
					t.Error("the header lacks the script's styles")
				}
			}
			if !bytes.Contains(first, []byte(one)) || !bytes.Contains(second, []byte(two)) {
				t.Error("the text of a line is missing")
			}
			if asks := strings.Contains(*stream, "TextSubtitle=2") || strings.Contains(*stream, "TextSubtitle=3"); asks != (c.subtitle < 6) || !strings.Contains(*stream, "RepeatConfig=true") {
				t.Errorf("the core was asked with %q", *stream)
			}
			if w := s.get("GET", base+"segment7.ts"); w.Code != http.StatusNotFound {
				t.Errorf("a segment that does not exist: %d", w.Code)
			}
			if again := body(base + "segment1.ts"); !bytes.Contains(again, []byte(two)) {
				t.Error("a segment sent again lacks its line")
			}
			// A player that starts again has none of the lines, also not those
			// that began in the segment before.
			body(universal + "start.m3u8?" + query)
			near("started again", probe(body(base+"segment1.ts")), "3.000000,4.000000 5.000000,1.000000", 4)

			// The core may keep the audio although it was asked to convert it.
			dolby := filepath.Join(dir, "dolby.ts")
			if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y", "-i", filepath.Join(dir, "segment0.ts"), "-c:v", "copy", "-c:a", "ac3", dolby).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			s.core.handle("GET "+hls+"segment0.ts", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, dolby) })
			if w := s.get("GET", base+"segment0.ts"); w.Code != http.StatusOK {
				t.Errorf("a segment with Dolby: %d", w.Code)
			}
		})
	}
}
