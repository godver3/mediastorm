package jellyfinbridge

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
)

// subtitleHarness serves an episode with an ASS, a SubRip, a PGS and an SSA
// track,
// and a fake subtitle extractor that records the format asked for.
func subtitleHarness(t *testing.T) (*harness, string, *string) {
	t.Helper()
	h := newHarness(t, config.JellyfinBridgeSettings{})
	installFakePlayback(t, h)
	h.srv.deps.Handlers.PrequeueStatus = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, playback.PrequeueStatusResponse{
			PrequeueID: "pq1", Status: playback.PrequeueStatusReady, StreamPath: "/webdav/episode.mkv",
			SelectedAudioTrack: 1, SelectedSubtitleTrack: -1,
			SubtitleTracks: []playback.SubtitleTrackInfo{
				{Index: 0, AbsoluteIndex: 3, Language: "eng", Codec: "ass"},
				{Index: 1, AbsoluteIndex: 4, Language: "ger", Codec: "subrip"},
				{Index: 2, AbsoluteIndex: 5, Language: "ger", Codec: "hdmv_pgs_subtitle", IsBitmap: true},
				{Index: 3, AbsoluteIndex: 6, Language: "jpn", Codec: "ssa"},
			},
			AudioTracks: []playback.AudioTrackInfo{{Index: 1, Codec: "aac", Language: "eng"}},
		})
	}
	format := new(string)
	h.srv.deps.Handlers.SubtitleStart = func(w http.ResponseWriter, r *http.Request) {
		*format = r.URL.Query().Get("format")
		writeJSON(w, http.StatusOK, map[string]string{"sessionId": "sub1"})
	}
	h.srv.deps.Handlers.SubtitleServe = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/subtitles.ass") {
			_, _ = io.WriteString(w, "[Script Info]\nScriptType: v4.00+\n")
			return
		}
		_, _ = io.WriteString(w, "WEBVTT\n\nNOTE made by a test\n\n1\n00:00:01.500 --> 00:00:03.000 align:start\nHello\n<i>there</i>\n\n01:02:03.004 --> 01:02:04.000\nBye\n")
	}
	tok := h.login("Living Room", "alice-pass")
	next := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/NextUp", tok, nil))
	return h, next.Items[0].ID, format
}

func subtitleStreams(t *testing.T, info dto.PlaybackInfoResponse) map[int]dto.MediaStream {
	t.Helper()
	out := map[int]dto.MediaStream{}
	for _, st := range info.MediaSources[0].MediaStreams {
		if st.Type == "Subtitle" {
			out[st.Index] = st
		}
	}
	if len(out) != 4 {
		t.Fatalf("subtitle streams = %+v", out)
	}
	return out
}

// Like the server, the URL's extension is the delivered format. ASS goes out
// as ASS to a client whose profile renders it (jellyfin-web picks libass from
// the codec); a client without that gets WebVTT and, unlike on the server, a
// webvtt codec, so jellyfin-web doesn't hand VTT to libass.
func TestTextSubtitleDeliveryFollowsDeviceProfile(t *testing.T) {
	h, item, _ := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	webProfile := map[string]any{"SubtitleProfiles": []map[string]string{
		{"Format": "vtt", "Method": "External"}, {"Format": "ass", "Method": "External"}, {"Format": "ssa", "Method": "External"},
	}}
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{"DeviceProfile": webProfile}))
	subs := subtitleStreams(t, info)
	if ass := subs[3]; ass.Codec != "ass" || ass.DeliveryMethod != "External" || !strings.Contains(ass.DeliveryURL, "/Stream.ass?") {
		t.Errorf("ASS for an ASS-capable client = %q %s %q", ass.Codec, ass.DeliveryMethod, ass.DeliveryURL)
	}
	if srt := subs[4]; srt.Codec != "subrip" || !strings.Contains(srt.DeliveryURL, "/Stream.vtt?") {
		t.Errorf("SubRip = %q %q", srt.Codec, srt.DeliveryURL)
	}
	// mediastorm cannot burn PGS in: a client that does not take it gets
	// it dropped, not promised as Encode.
	if pgs := subs[5]; pgs.DeliveryMethod != "Drop" || pgs.DeliveryURL != "" {
		t.Errorf("PGS = %s %q, want dropped", pgs.DeliveryMethod, pgs.DeliveryURL)
	}

	h.srv.plays = newPlaySessions()
	info = decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{}))
	ass := subtitleStreams(t, info)[3]
	if ass.Codec != "webvtt" || !strings.Contains(ass.DeliveryURL, "/Stream.vtt?") || !strings.Contains(ass.DisplayTitle, "ASS") {
		t.Errorf("ASS for a client without ASS = %q %q %q", ass.Codec, ass.DeliveryURL, ass.DisplayTitle)
	}
}

// jellyfin-web loads text cues from the delivery URL with .js instead of
// .vtt (Jellyfin's JSON track info); libass gets the .ass file; the encoding
// configuration it reads first must answer.
func TestSubtitleStreamFormats(t *testing.T) {
	h, item, format := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{}))
	srt := subtitleStreams(t, info)[4]

	rec := h.do(http.MethodGet, strings.Replace(srt.DeliveryURL, ".vtt", ".js", 1), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("Stream.js: %d %s", rec.Code, rec.Body.String())
	}
	if *format != "vtt" {
		t.Errorf("Stream.js extracted %q, want vtt", *format)
	}
	cues := decode[subtitleTrackInfo](t, rec)
	if len(cues.TrackEvents) != 2 {
		t.Fatalf("track events = %+v", cues.TrackEvents)
	}
	first, second := cues.TrackEvents[0], cues.TrackEvents[1]
	if first.Text != "Hello\n<i>there</i>" || first.StartPositionTicks != 15_000_000 || first.EndPositionTicks != 30_000_000 || first.ID == "" {
		t.Errorf("first cue = %+v", first)
	}
	if second.StartPositionTicks != (3723*1000+4)*10_000 || second.Text != "Bye" {
		t.Errorf("second cue = %+v", second)
	}

	rec = h.do(http.MethodGet, srt.DeliveryURL, "", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "WEBVTT") {
		t.Errorf("Stream.vtt: %d %.40q", rec.Code, rec.Body.String())
	}

	rec = h.do(http.MethodGet, strings.Replace(srt.DeliveryURL, "/4/0/Stream.vtt", "/3/0/Stream.ass", 1), "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[Script Info]") || *format != "ass" {
		t.Errorf("Stream.ass: %d %q, extracted %q", rec.Code, rec.Body.String(), *format)
	}

	if rec := h.do(http.MethodGet, "/System/Configuration/encoding", tok, nil); rec.Code != http.StatusOK {
		t.Errorf("encoding configuration: %d", rec.Code)
	}
}

func TestVTTTicks(t *testing.T) {
	for in, want := range map[string]int64{
		"00:00:01.500":        15_000_000,
		"01:00.250":           602_500_000,
		"1:02:03.4":           (3723*1000 + 400) * 10_000,
		"00:00:02,000":        20_000_000,
		"00:00:05.000 line:0": 50_000_000,
	} {
		if got, ok := vttTicks(in); !ok || got != want {
			t.Errorf("vttTicks(%q) = %d %v, want %d", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "abc", "5", "00:xx:01.000"} {
		if _, ok := vttTicks(bad); ok {
			t.Errorf("vttTicks(%q) accepted", bad)
		}
	}
}

func TestVTTTrackEventsEdgeCases(t *testing.T) {
	bom := string(rune(0xFEFF))
	events := vttTrackEvents(bom + "WEBVTT\r\n\r\n00:00:01.000 --> 00:00:02.000\r\nA &amp; B\r\n")
	if len(events) != 1 || events[0].Text != "A &amp; B" || events[0].StartPositionTicks != 10_000_000 {
		t.Errorf("BOM/CRLF events = %+v", events)
	}
	if events := vttTrackEvents("WEBVTT\n"); events == nil || len(events) != 0 {
		t.Errorf("header-only file = %#v, want an empty, non-nil list", events)
	}
	if events := vttTrackEvents("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\n\n"); len(events) != 0 {
		t.Errorf("cue without text = %+v", events)
	}
}

// An SSA track goes out like ASS; Android TV's profile (ASS/SSA embedded and
// external) gets the .ass/.ssa file, a profile that only embeds ASS gets
// WebVTT; the delivery URL PlaybackInfo hands out serves the ASS file.
func TestSSAAndAndroidTVSubtitleDelivery(t *testing.T) {
	h, item, format := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	androidTV := map[string]any{"SubtitleProfiles": []map[string]string{
		{"Format": "srt", "Method": "Embed"}, {"Format": "srt", "Method": "External"},
		{"Format": "ass", "Method": "Embed"}, {"Format": "ass", "Method": "External"},
		{"Format": "ssa", "Method": "Embed"}, {"Format": "ssa", "Method": "External"},
		{"Format": "pgssub", "Method": "Embed"},
	}}
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{"DeviceProfile": androidTV}))
	subs := subtitleStreams(t, info)
	if ass := subs[3]; ass.Codec != "ass" || ass.DeliveryMethod != "External" || !strings.Contains(ass.DeliveryURL, "/Stream.ass?") {
		t.Errorf("ASS for Android TV = %q %s %q", ass.Codec, ass.DeliveryMethod, ass.DeliveryURL)
	}
	ssa := subs[6]
	if ssa.Codec != "ssa" || ssa.DeliveryMethod != "External" || !strings.Contains(ssa.DeliveryURL, "/Stream.ssa?") {
		t.Errorf("SSA for Android TV = %q %s %q", ssa.Codec, ssa.DeliveryMethod, ssa.DeliveryURL)
	}
	rec := h.do(http.MethodGet, ssa.DeliveryURL, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[Script Info]") || *format != "ass" {
		t.Errorf("SSA delivery URL: %d %q, extracted %q", rec.Code, rec.Body.String(), *format)
	}

	h.srv.plays = newPlaySessions()
	embedOnly := map[string]any{"SubtitleProfiles": []map[string]string{{"Format": "ass", "Method": "Embed"}, {"Format": "vtt", "Method": "External"}}}
	info = decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{"DeviceProfile": embedOnly}))
	subs = subtitleStreams(t, info)
	for _, idx := range []int{3, 6} {
		if st := subs[idx]; st.Codec != "webvtt" || !strings.Contains(st.DeliveryURL, "/Stream.vtt?") {
			t.Errorf("track %d for an embed-only ASS profile = %q %q", idx, st.Codec, st.DeliveryURL)
		}
	}
	rec = h.do(http.MethodGet, subs[3].DeliveryURL, "", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "WEBVTT") || *format != "vtt" {
		t.Errorf("converted ASS delivery URL: %d %.40q, extracted %q", rec.Code, rec.Body.String(), *format)
	}
}

// A failed extraction is an error for Stream.js too, not an empty cue list
// that would look like a track without text.
func TestSubtitleStreamJSExtractionFailure(t *testing.T) {
	h, item, _ := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{}))
	js := strings.Replace(subtitleStreams(t, info)[4].DeliveryURL, ".vtt", ".js", 1)

	h.srv.deps.Handlers.SubtitleStart = func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusInternalServerError, "ffmpeg failed")
	}
	if rec := h.do(http.MethodGet, js, "", nil); rec.Code == http.StatusOK {
		t.Errorf("Stream.js after a failed extraction: %d %s", rec.Code, rec.Body.String())
	}

	h.srv.deps.Handlers.SubtitleStart = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"sessionId": "sub2"})
	}
	h.srv.deps.Handlers.SubtitleServe = func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}
	if rec := h.do(http.MethodGet, js, "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("Stream.js when the extracted file is missing: %d %s", rec.Code, rec.Body.String())
	}
}

// An extraction still running when the wait ends is reported, not served as
// a complete track: jellyfin-web would keep the partial cue list.
func TestSubtitleStreamUnfinishedExtraction(t *testing.T) {
	h, item, _ := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{}))
	vtt := subtitleStreams(t, info)[4].DeliveryURL
	defer func(old time.Duration) { subtitleExtractWait = old }(subtitleExtractWait)
	subtitleExtractWait = 10 * time.Millisecond

	h.srv.deps.SubtitleDone = func(string) bool { return false }
	for _, url := range []string{vtt, strings.Replace(vtt, ".vtt", ".js", 1)} {
		if rec := h.do(http.MethodGet, url, "", nil); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s while extracting: %d %s", url, rec.Code, rec.Body.String())
		}
	}
	h.srv.deps.SubtitleDone = func(string) bool { return true }
	if rec := h.do(http.MethodGet, strings.Replace(vtt, ".vtt", ".js", 1), "", nil); rec.Code != http.StatusOK {
		t.Errorf("Stream.js once extracted: %d %s", rec.Code, rec.Body.String())
	}
}
