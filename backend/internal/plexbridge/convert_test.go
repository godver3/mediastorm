package plexbridge

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"novastream/internal/jellyfinbridge/dto"
)

// films is a core that gives every question about the film a play session of
// its own (as it does for local files) or, shared, one for all.
type films struct {
	mu     sync.Mutex
	shared bool
	n      int
	ended  []string
}

func newFilms(s *testServer, shared bool) *films {
	f := &films{shared: shared}
	s.film(0, "aac")
	s.core.handle("POST /items/"+filmGUID+"/playbackinfo", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.n == 0 || !f.shared {
			f.n++
		}
		id := fmt.Sprintf("play%d", f.n)
		_ = json.NewEncoder(w).Encode(dto.PlaybackInfoResponse{PlaySessionID: id, MediaSources: []dto.MediaSourceInfo{{ID: filmGUID, Container: "mkv",
			MediaStreams:   []dto.MediaStream{{Type: "Video", Codec: "h264"}, {Type: "Audio", Index: 1, Codec: "aac"}},
			TranscodingURL: "/videos/" + filmGUID + "/master.m3u8?PlaySessionId=" + id}}})
	})
	s.core.handle("GET /videos/"+filmGUID+"/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/videos/"+filmGUID+"/hls/"+r.URL.Query().Get("PlaySessionId")+"/stream.m3u8", http.StatusFound)
	})
	for i := 1; i < 9; i++ {
		base := fmt.Sprintf("GET /videos/%s/hls/play%d/", filmGUID, i)
		s.core.handle(base+"stream.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\nsegment0.ts\n#EXT-X-ENDLIST\n")
		})
		s.core.handle(base+"segment0.ts", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "play%d", i) })
	}
	s.core.handle("DELETE /videos/activeencodings", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.ended = append(f.ended, r.URL.Query().Get("PlaySessionId"))
		w.WriteHeader(http.StatusNoContent)
	})
	return f
}

func (f *films) stopped() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.ended, " ")
}

// start starts the film and returns the address of its first segment.
func (s *testServer) start(t *testing.T, more string) string {
	t.Helper()
	w := s.get("GET", universal+"start.m3u8?path=%2Flibrary%2Fmetadata%2F"+text(s.ids.num(filmGUID))+"&protocol=hls&directPlay=0&"+more)
	files := listed(w.Body.Bytes())
	if w.Code != http.StatusOK || len(files) != 1 {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	return universal + strings.Replace(files[0], "stream.m3u8", "segment0.ts", 1)
}

func TestADecisionLeavesTheStreamAlone(t *testing.T) {
	s := newTestServer(t)
	core := newFilms(s, false)
	segment := s.start(t, "session=a")
	playing := s.get("GET", segment).Body.String()
	s.tree("GET", universal+"decision?path=%2Flibrary%2Fmetadata%2F"+text(s.ids.num(filmGUID))+"&protocol=hls&directPlay=0&session=a")
	if got := s.get("GET", segment).Body.String(); got != playing || core.stopped() != "" {
		t.Fatalf("after a decision: %q, ended %q", got, core.stopped())
	}
	s.start(t, "session=a")
	if got := s.get("GET", segment).Body.String(); got == playing || core.stopped() != playing {
		t.Fatalf("after the next start: %q, ended %q", got, core.stopped())
	}
	s.get("GET", universal+"stop?session=a")
	if w := s.get("GET", segment); w.Code != http.StatusNotFound {
		t.Fatalf("after the stop: %d", w.Code)
	}
}

// What an app reports is about the stream it plays, not about the last answer.
func TestReportsAreAboutTheStream(t *testing.T) {
	s := newTestServer(t)
	core := newFilms(s, false)
	var told []string
	for _, path := range []string{"/sessions/playing", "/sessions/playing/ping", "/sessions/playing/stopped"} {
		s.core.handle("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			var body struct{ PlaySessionId string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			told = append(told, body.PlaySessionId+r.URL.Query().Get("PlaySessionId"))
			w.WriteHeader(http.StatusNoContent)
		})
	}
	playing := s.get("GET", s.start(t, "session=a")).Body.String()
	num := text(s.ids.num(filmGUID))
	s.tree("GET", universal+"decision?path=%2Flibrary%2Fmetadata%2F"+num+"&protocol=hls&directPlay=0&session=a")
	s.get("GET", universal+"ping?session=a")
	for _, state := range []string{"playing", "stopped"} {
		s.get("GET", "/:/timeline?ratingKey="+num+"&key=%2Flibrary%2Fmetadata%2F"+num+"&time=1000&session=a&state="+state)
	}
	if got := strings.Join(told, " "); got != playing+" "+playing+" "+playing {
		t.Errorf("reported about %q, played %q (ended %q)", got, playing, core.stopped())
	}
}

func TestAStartKeepsTheQualityDecided(t *testing.T) {
	s := newTestServer(t)
	newFilms(s, false)
	path := "path=%2Flibrary%2Fmetadata%2F" + text(s.ids.num(filmGUID)) + "&protocol=hls&session=a"
	s.tree("GET", universal+"decision?"+path+"&maxVideoBitrate=2000&videoResolution=1280x720")
	limit := func() int64 { _, w, _ := s.plays.all[0].chosen(); return w.maxBitrate*10000 + int64(w.height) }
	if s.get("GET", universal+"start.m3u8?"+path); limit() != 2000*10000+720 {
		t.Errorf("a start that does not name it: %d", limit())
	}
	if s.tree("GET", universal+"decision?"+path); limit() != 0 {
		t.Errorf("a new decision without one: %d", limit())
	}
}

func TestAStopDuringAStart(t *testing.T) {
	s := newTestServer(t)
	newFilms(s, false)
	s.start(t, "session=a")
	p := s.plays.all[0]
	p.mu.Lock()
	p.halt()
	p.mu.Unlock()
	if _, code := s.fetch(httptestRequest(s, "/"), p, "segment0.ts"); code != http.StatusNotFound {
		t.Errorf("a file of a stream that was ended: %d", code)
	}
}

// The core has one play session for all of a device's playbacks of a title.
func TestAStopSparesTheNextPlayback(t *testing.T) {
	s := newTestServer(t)
	core := newFilms(s, true)
	s.start(t, "session=a")
	segment := s.start(t, "session=b")
	s.get("GET", universal+"stop?session=a")
	if core.stopped() != "" || s.get("GET", segment).Code != http.StatusOK {
		t.Fatalf("ended %q", core.stopped())
	}
	s.get("GET", universal+"stop?session=b")
	if core.stopped() != "play1" {
		t.Fatalf("ended %q", core.stopped())
	}
}

func TestAManifestOnceMore(t *testing.T) {
	s := newTestServer(t)
	newFilms(s, false)
	segment := s.start(t, "session=a")
	s.anonymous = true
	ask := func(query, address string) int {
		r := httptest.NewRequest("GET", universal+"start.m3u8?"+query, nil)
		if address != "" {
			r.RemoteAddr = address
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code == http.StatusOK && !strings.Contains(segment, strings.TrimSuffix(listed(w.Body.Bytes())[0], "stream.m3u8")) {
			t.Errorf("%s: another stream", query)
		}
		return w.Code
	}
	for what, c := range map[string]struct {
		query, address string
		code           int
	}{
		"the same player":       {"session=a", "", 200},
		"from elsewhere":        {"session=a", "203.0.113.9:1", 401},
		"another session":       {"session=b", "", 401},
		"no session":            {"", "", 401},
		"a title of its choice": {"session=a&path=%2Flibrary%2Fmetadata%2F1", "", 401},
	} {
		if got := ask(c.query, c.address); got != c.code {
			t.Errorf("%s: %d, want %d", what, got, c.code)
		}
	}
	s.anonymous = false
	s.get("GET", universal+"stop?session=a")
	s.anonymous = true
	if got := ask("session=a", ""); got != 401 {
		t.Errorf("after the stop: %d", got)
	}
	s.anonymous = false
	segment = s.start(t, "session=a")
	s.anonymous = true
	s.plays.all[0].by.session = "gone"
	if got := ask("session=a", ""); got != 401 {
		t.Errorf("signed out: %d", got)
	}
}

// The core ends a stream that nobody loads for a while, such as a pause.
func TestAStreamTheCoreHasEnded(t *testing.T) {
	s := newTestServer(t)
	newFilms(s, true)
	s.start(t, "session=a")
	runs := 1
	s.core.handle("GET /videos/"+filmGUID+"/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("/videos/%s/hls/play%d/stream.m3u8", filmGUID, runs), http.StatusFound)
	})
	if got := s.get("GET", s.start(t, "session=a")).Body.String(); got != "play1" {
		t.Fatalf("a stream that runs: %q", got)
	}
	runs = 2
	if got := s.get("GET", s.start(t, "session=a")).Body.String(); got != "play2" {
		t.Fatalf("started again by the app: %q", got)
	}
	runs = 3
	s.anonymous = true // the player itself asks once more
	r := httptest.NewRequest("GET", universal+"start.m3u8?session=a", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	files := listed(w.Body.Bytes())
	if w.Code != http.StatusOK || len(files) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := s.get("GET", universal+strings.Replace(files[0], "stream.m3u8", "segment0.ts", 1)).Body.String(); got != "play3" {
		t.Fatalf("loaded again by the player: %q", got)
	}
}

// Another release than the known one has the chosen language elsewhere.
func TestTheChosenLanguageIsAskedFor(t *testing.T) {
	s := newTestServer(t)
	ask := s.film(0, "aac")
	known := []dto.MediaStream{{Type: "Video"}, {Type: "Audio", Index: 1, Codec: "aac", Language: "ger"}, {Type: "Audio", Index: 2, Codec: "aac", Language: "eng"}}
	other := []dto.MediaStream{{Type: "Video"}, {Type: "Audio", Index: 1, Codec: "aac", Language: "eng"}, {Type: "Audio", Index: 2, Codec: "aac", Language: "rus"}}
	s.core.answer("GET /items/"+filmGUID, dto.BaseItemDto{ID: filmGUID, Name: "Film", Type: dto.KindMovie, MediaSources: []dto.MediaSourceInfo{{ID: filmGUID, MediaStreams: known}}})
	var asked []int
	s.core.handle("POST /items/"+filmGUID+"/playbackinfo", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ AudioStreamIndex *int }
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := 0
		if body.AudioStreamIndex != nil {
			n = *body.AudioStreamIndex
		}
		asked = append(asked, n)
		_ = json.NewEncoder(w).Encode(dto.PlaybackInfoResponse{PlaySessionID: "c1", MediaSources: []dto.MediaSourceInfo{{ID: filmGUID, Container: "mkv", MediaStreams: other,
			DefaultAudioStreamIndex: body.AudioStreamIndex, TranscodingURL: "/videos/" + filmGUID + "/master.m3u8"}}})
	})
	key := filmGUID + "#v"
	two := 2
	s.store.change(func(d *storeData) { d.Tracks["p1|"+key] = choice{Audio: &two, Sound: trackAt(known, "Audio", 2)} })
	s.tree("GET", universal+"decision?"+ask("session=a"))
	if len(asked) < 2 || asked[0] != 2 || asked[len(asked)-1] != 1 {
		t.Fatalf("asked for the tracks %v", asked)
	}
	p := s.plays.all[0]
	if n := p.source.DefaultAudioStreamIndex; n == nil || *n != 1 {
		t.Fatalf("plays track %v", n)
	}
}

// An app uses one session for all it plays.
func TestReportsAreAboutTheirTitle(t *testing.T) {
	s := newTestServer(t)
	newFilms(s, false)
	s.start(t, "session=a")
	p := s.plays.all[0]
	p.item.ID, p.state, p.offset = "another", "stopped", 5000
	s.start(t, "session=a")
	if len(s.plays.all) != 1 || p.itemID() != filmGUID || p.state != "" || p.offset != 0 {
		t.Fatalf("%d playbacks, %q at %v", len(s.plays.all), p.state, p.offset)
	}
	// A late report of a title played before.
	const before = "f0000000000000000000000000000002"
	s.core.answer("GET /items/"+before, dto.BaseItemDto{ID: before, Name: "Before", Type: dto.KindMovie})
	num := text(s.ids.num(before))
	s.plays.ids[playID(p.caller, "device-session")] = p
	s.get("GET", "/:/timeline?ratingKey="+num+"&key=%2Flibrary%2Fmetadata%2F"+num+"&time=1000&state=stopped&X-Plex-Session-Identifier=device-session")
	if p.itemID() != filmGUID {
		t.Fatalf("the playback is about %s now", p.itemID())
	}
}

// Some apps describe themselves for the decision only.
func TestAStartGoesByTheDecision(t *testing.T) {
	s := newTestServer(t)
	s.converts4s("/videos/"+filmGUID+"/hls/h1/", "")
	s.tree("GET", universal+"decision?"+s.film(2, "aac")("subtitles=auto&session=a"))
	s.get("GET", universal+"start.m3u8?path=%2Flibrary%2Fmetadata%2F"+text(s.ids.num(filmGUID))+"&protocol=hls&subtitles=auto&session=a")
	p := s.plays.all[0]
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.verdict.embed != "srt" || p.mkv == nil {
		t.Fatalf("%+v", p.verdict)
	}
}

func TestEmptyFragment(t *testing.T) {
	box := func(kind string, body []byte) []byte {
		return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), kind...), body...)
	}
	mdhd := append(make([]byte, 12), 0, 0, 0xbb, 0x80, 0, 0, 0, 0)
	long := append(append([]byte{1}, make([]byte, 19)...), 0, 0, 0xbb, 0x80)
	for _, init := range [][]byte{box("moov", box("mdhd", mdhd)), box("moov", box("mdhd", long))} {
		f := emptyFragment(init, 8, 4)
		if tfdt(t, f) != 8*48000 || !bytes.HasSuffix(f, box("mdat", nil)) || int(binary.BigEndian.Uint32(f)) != len(f)-8 {
			t.Fatalf("%x", f)
		}
		if i := bytes.Index(f, []byte("tfhd")); binary.BigEndian.Uint32(f[i+12:]) != 4*48000 {
			t.Fatalf("%x", f)
		}
	}
	for _, damaged := range [][]byte{nil, []byte("mdhd"), []byte("mdhd\x01\x00")} {
		emptyFragment(damaged, 1, 1)
	}
}

func TestHoldsHEVC(t *testing.T) {
	if holdsHEVC(nil) || holdsHEVC([]byte("....moovavcC")) || !holdsHEVC([]byte("....moovhvcC")) {
		t.Error("MP4")
	}
	pmt := func(kinds ...byte) []byte {
		section := []byte{0x02, 0xb0, 0, 0, 1, 0xc1, 0, 0, 0xe1, 0, 0xf0, 2, 0x0a, 0x00} // with two bytes of descriptors
		for _, k := range kinds {
			section = append(section, k, 0xe1, 0, 0xf0, 1, 0x24)
		}
		section[2] = byte(len(section) - 3 + 4)
		pkt := append([]byte{0x47, 0x50, 0, 0x10, 0}, section...)
		return append(pkt, bytes.Repeat([]byte{0xff}, 188-len(pkt))...)
	}
	pat := append([]byte{0x47, 0x40, 0, 0x10, 0, 0}, make([]byte, 182)...)
	for want, ts := range map[bool][]byte{true: append(pat, pmt(0x0f, 0x24)...), false: append(pat, pmt(0x1b, 0x0f)...)} {
		if holdsHEVC(ts) != want {
			t.Errorf("want %v", want)
		}
	}
	for cut := range 188 { // damaged tables
		b := append(append([]byte{}, pat...), pmt(0x1b)...)
		b[188+cut] = 0xff
		holdsHEVC(b)
	}
}

func TestSoundInAManifest(t *testing.T) {
	two, rate, six, eight := 2, 44100, 6, 8
	p := &play{source: dto.MediaSourceInfo{DefaultAudioStreamIndex: &two, MediaStreams: []dto.MediaStream{{Type: "Video"},
		{Type: "Audio", Index: 1, Channels: &eight}, {Type: "Audio", Index: 2, Channels: &six, SampleRate: &rate}}}}
	for want, copied := range map[string]bool{`audioSamplingRate="44100"`: true, `value="6"`: true, `audioSamplingRate="48000"`: false, `value="2"`: false} {
		if got := p.soundIn(copied); !strings.Contains(got, want) {
			t.Errorf("copied %v: %s lacks %s", copied, got, want)
		}
	}
	if *p.source.DefaultAudioStreamIndex = 1; !strings.Contains(p.soundIn(true), `value="7"`) {
		t.Errorf("7.1: %s", p.soundIn(true))
	}
}

// TestDashOfWhatThereIs plays, as DASH, a film whose sound begins late and
// ends late, one without any, and HEVC.
func TestDashOfWhatThereIs(t *testing.T) {
	at := segmentsThatLackATrack(t)
	silent, hevc, dolby := filepath.Join(t.TempDir(), "silent.ts"), filepath.Join(t.TempDir(), "hevc.ts"), filepath.Join(t.TempDir(), "dolby.ts")
	for _, args := range [][]string{
		{"-i", at("both.ts"), "-map", "0:v", "-c", "copy", silent},
		{"-i", at("both.ts"), "-c:v", "copy", "-c:a", "ac3", dolby},
		{"-i", at("both.ts"), "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=none", "-c:a", "copy", hevc},
	} {
		if out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	for name, c := range map[string]struct {
		files []string
		video string
		sound bool
	}{
		"the sound begins late": {[]string{at("mute.ts"), at("both.ts"), at("both.ts"), at("both.ts"), at("both.ts"), at("blind.ts")}, "avc1", true},
		"no sound":              {[]string{silent, silent, silent, silent, silent, silent}, "avc1", false},
		"Dolby":                 {[]string{dolby, dolby, dolby, dolby, dolby, dolby}, "avc1", true},
		"HEVC":                  {[]string{hevc, hevc, hevc, hevc, hevc, hevc}, "hvc1", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			s.converts4s("/videos/"+filmGUID+"/hls/h1/", "", c.files...)
			w := s.get("GET", universal+"start.mpd?"+s.film(0, "aac")("protocol=dash&session=a"))
			manifest := w.Body.String()
			if w.Code != http.StatusOK || strings.Contains(manifest, `contentType="audio"`) != c.sound || !strings.Contains(manifest, `codecs="`+c.video+`.`) {
				t.Fatalf("%d %s", w.Code, manifest)
			}
			base := regexp.MustCompile(`media="(session/[^$]*)/\$`).FindStringSubmatch(manifest)[1]
			s.anonymous = true
			for track, scale := range []uint64{90000, 0} {
				if track == 1 && !c.sound {
					continue
				}
				header := s.get("GET", fmt.Sprintf("%s%s/%d/header", universal, base, track)).Body.Bytes()
				if track == 0 && !bytes.Contains(header, []byte(c.video)) || !bytes.Contains(header, []byte("moov")) {
					t.Errorf("header %d", track)
				}
				for n := range c.files {
					seg := s.get("GET", fmt.Sprintf("%s%s/%d/%d.m4s", universal, base, track, n))
					if seg.Code != http.StatusOK || !bytes.Contains(seg.Body.Bytes(), []byte("moof")) {
						t.Errorf("segment %d/%d: %d", track, n, seg.Code)
						continue
					}
					if whole := bytes.Contains(seg.Body.Bytes(), []byte("trun")); whole == strings.Contains(filepath.Base(c.files[n]), []string{"blind", "mute"}[track]) {
						t.Errorf("segment %d/%d: something in it: %v", track, n, whole)
					} else if !whole && scale > 0 && tfdt(t, seg.Body.Bytes()) != uint64(n)*4*scale {
						t.Errorf("segment %d/%d begins at %d", track, n, tfdt(t, seg.Body.Bytes()))
					} else if whole && scale > 0 && tfdt(t, seg.Body.Bytes()) > scale/10 {
						// The test's files all begin with their own clock.
						t.Errorf("segment %d/%d begins late, at %d", track, n, tfdt(t, seg.Body.Bytes()))
					}
				}
			}
		})
	}
}
