package jellyfinbridge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
)

func subtitlesByIndex(src dto.MediaSourceInfo) map[int]dto.MediaStream {
	out := map[int]dto.MediaStream{}
	for _, st := range src.MediaStreams {
		if st.Type == "Subtitle" {
			out[st.Index] = st
		}
	}
	return out
}

// A direct-playing client reads the tracks its profile embeds from the file
// itself; nothing is extracted. Picture tracks are never promised as Encode
// (mediastorm cannot burn them in): without an Embed or External profile
// they are dropped, also when the stream is HLS.
func TestSubtitlesEmbeddedForDirectPlay(t *testing.T) {
	const client = "Android TV"
	probe := hevc4K()
	probe["videoStreams"] = []map[string]any{{"index": 0, "codecName": "hevc", "width": 1920, "height": 1080, "profile": "Main", "pixFmt": "yuv420p"}}
	f := newOptsFixture(t, probe)
	f.subs = []playback.SubtitleTrackInfo{
		{Index: 0, AbsoluteIndex: 3, Language: "eng", Codec: "ass"},
		{Index: 1, AbsoluteIndex: 4, Language: "ger", Codec: "subrip"},
		{Index: 2, AbsoluteIndex: 5, Language: "ger", Codec: "hdmv_pgs_subtitle", IsBitmap: true},
		{Index: 3, AbsoluteIndex: 6, Language: "fre", Codec: "dvd_subtitle", IsBitmap: true},
	}
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	profile := androidTVProfile()
	profile["SubtitleProfiles"] = []map[string]string{
		{"Format": "srt", "Method": "Embed"}, {"Format": "srt", "Method": "External"},
		{"Format": "ass", "Method": "Embed"}, {"Format": "ass", "Method": "External"},
		{"Format": "pgssub", "Method": "Embed"},
	}
	info := func(query string) dto.MediaSourceInfo {
		t.Helper()
		h.srv.plays = newPlaySessions()
		resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo"+query, tok, client, map[string]any{"DeviceProfile": profile}))
		return resp.MediaSources[0]
	}

	src := info("")
	if !src.SupportsDirectPlay {
		t.Fatalf("1080p HEVC Main not direct played: %s", src.TranscodingURL)
	}
	subs := subtitlesByIndex(src)
	for _, idx := range []int{3, 4, 5} {
		if st := subs[idx]; st.DeliveryMethod != "Embed" || st.DeliveryURL != "" {
			t.Errorf("track %d (%s) on direct play = %s %q, want embedded", idx, st.Codec, st.DeliveryMethod, st.DeliveryURL)
		}
	}
	if st := subs[6]; st.DeliveryMethod != "Drop" {
		t.Errorf("VobSub without a profile = %s, want dropped", st.DeliveryMethod)
	}

	src = info("?MaxStreamingBitrate=1000000")
	if src.SupportsDirectPlay {
		t.Fatal("direct play over the bitrate limit")
	}
	subs = subtitlesByIndex(src)
	if st := subs[4]; st.DeliveryMethod != "External" || !strings.Contains(st.DeliveryURL, "/Stream.vtt?") {
		t.Errorf("SubRip on HLS = %s %q", st.DeliveryMethod, st.DeliveryURL)
	}
	if st := subs[3]; st.DeliveryMethod != "External" || !strings.Contains(st.DeliveryURL, "/Stream.ass?") {
		t.Errorf("ASS on HLS = %s %q", st.DeliveryMethod, st.DeliveryURL)
	}
	for _, idx := range []int{5, 6} {
		if st := subs[idx]; st.DeliveryMethod != "Drop" || st.DeliveryURL != "" {
			t.Errorf("picture track %d on HLS = %s %q, want dropped", idx, st.DeliveryMethod, st.DeliveryURL)
		}
	}
}

// jellyfin-web with PGS rendering on takes PGS as an external .sup file; the
// track is copied out of the file, not converted.
func TestPGSDeliveredAsSup(t *testing.T) {
	h, item, format := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	webProfile := map[string]any{"SubtitleProfiles": []map[string]string{
		{"Format": "vtt", "Method": "External"}, {"Format": "pgssub", "Method": "External"}, {"Format": "vobsub", "Method": "External", "Container": "mks"},
	}}
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{"DeviceProfile": webProfile}))
	subs := subtitleStreams(t, info)
	pgs := subs[5]
	if pgs.DeliveryMethod != "External" || pgs.Codec != "pgssub" || !strings.Contains(pgs.DeliveryURL, "/5/0/Stream.sup?") || !pgs.SupportsExternalStream {
		t.Fatalf("PGS = %q %s %q", pgs.Codec, pgs.DeliveryMethod, pgs.DeliveryURL)
	}
	if rec := h.do(http.MethodGet, pgs.DeliveryURL, "", nil); rec.Code != http.StatusOK || *format != "sup" {
		t.Errorf("Stream.sup: %d, extracted %q", rec.Code, *format)
	}
	// A picture track has no text form, and a text track no .sup.
	*format = ""
	if rec := h.do(http.MethodGet, strings.Replace(pgs.DeliveryURL, ".sup", ".vtt", 1), "", nil); rec.Code != http.StatusNotFound || *format != "" {
		t.Errorf("PGS as WebVTT: %d, extracted %q", rec.Code, *format)
	}
	if rec := h.do(http.MethodGet, strings.Replace(subs[4].DeliveryURL, ".vtt", ".sup", 1), "", nil); rec.Code != http.StatusNotFound || *format != "" {
		t.Errorf("SubRip as .sup: %d, extracted %q", rec.Code, *format)
	}
	// Nor another picture format: a .sup file holds PGS only.
	sess, _ := h.srv.plays.get(info.PlaySessionID)
	sess.mu.Lock()
	withVobSub := *sess.status
	withVobSub.SubtitleTracks = append(append([]playback.SubtitleTrackInfo(nil), withVobSub.SubtitleTracks...),
		playback.SubtitleTrackInfo{Index: 4, AbsoluteIndex: 7, Language: "fre", Codec: "dvd_subtitle", IsBitmap: true})
	sess.status = &withVobSub
	sess.mu.Unlock()
	if rec := h.do(http.MethodGet, strings.Replace(pgs.DeliveryURL, "/5/0/", "/7/0/", 1), "", nil); rec.Code != http.StatusNotFound || *format != "" {
		t.Errorf("VobSub as .sup: %d, extracted %q", rec.Code, *format)
	}
}

// Stream.srt is the WebVTT extraction converted to SubRip.
func TestSubtitleStreamSRT(t *testing.T) {
	h, item, format := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{}))
	srt := strings.Replace(subtitleStreams(t, info)[4].DeliveryURL, ".vtt", ".srt", 1)
	rec := h.do(http.MethodGet, srt, "", nil)
	want := "1\n00:00:01,500 --> 00:00:03,000\nHello\n<i>there</i>\n\n2\n01:02:03,004 --> 01:02:04,000\nBye\n\n"
	if rec.Code != http.StatusOK || rec.Body.String() != want || *format != "vtt" {
		t.Errorf("Stream.srt: %d %q, extracted %q", rec.Code, rec.Body.String(), *format)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/x-subrip") {
		t.Errorf("Stream.srt content type %q", ct)
	}
}

// A slow extraction (a text track interleaved with a remote file's video)
// starts the response early and keeps it alive; the finished file must
// still parse as one WebVTT file, SubRip file or JSON document.
func TestSlowSubtitleExtractionKeepsResponseAlive(t *testing.T) {
	h, item, _ := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{}))
	vtt := subtitleStreams(t, info)[4].DeliveryURL

	old := subtitleTrickleAfter
	subtitleTrickleAfter = 0
	t.Cleanup(func() { subtitleTrickleAfter = old })
	polls := 0
	h.srv.deps.SubtitleDone = func(string) bool {
		polls++
		return polls%3 == 0
	}

	start := time.Now()
	rec := h.do(http.MethodGet, vtt, "", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.HasPrefix(body, "WEBVTT\n\n") || strings.Count(body, "WEBVTT") != 1 || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("trickled Stream.vtt: %d %q", rec.Code, body)
	}
	if events := vttTrackEvents(body); len(events) != 2 || events[0].Text != "Hello\n<i>there</i>" {
		t.Errorf("trickled WebVTT cues = %+v", events)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("waited %v", time.Since(start))
	}

	rec = h.do(http.MethodGet, strings.Replace(vtt, ".vtt", ".js", 1), "", nil)
	var cues subtitleTrackInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &cues); err != nil || len(cues.TrackEvents) != 2 {
		t.Errorf("trickled Stream.js: %v %q", err, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("trickled Stream.js content type %q", ct)
	}

	rec = h.do(http.MethodGet, strings.Replace(vtt, ".vtt", ".srt", 1), "", nil)
	if body := strings.TrimLeft(rec.Body.String(), "\n"); !strings.HasPrefix(body, "1\n00:00:01,500 --> ") {
		t.Errorf("trickled Stream.srt: %q", rec.Body.String())
	}

	// ASS is served as the extractor writes it, without filler.
	rec = h.do(http.MethodGet, strings.Replace(vtt, "/4/0/Stream.vtt", "/3/0/Stream.ass", 1), "", nil)
	if !strings.HasPrefix(rec.Body.String(), "[Script Info]") {
		t.Errorf("Stream.ass after a slow extraction: %q", rec.Body.String())
	}

	// The extraction fails after the response started: the connection is cut,
	// so the client sees a failed load, not a valid empty subtitle.
	h.srv.deps.Handlers.SubtitleServe = func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "extraction failed", http.StatusInternalServerError)
	}
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+vtt, nil)
	req.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Web", Device="Firefox", DeviceId="dev1", Version="10.11.0"`)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	partial, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || readErr == nil {
		t.Errorf("failed extraction after the start: %d %q read error %v, want a cut connection", resp.StatusCode, partial, readErr)
	}

	// The extraction is still running when the wait ends: also cut, not a
	// partial track that looks complete.
	oldWait := subtitleExtractWait
	subtitleExtractWait = 300 * time.Millisecond
	t.Cleanup(func() { subtitleExtractWait = oldWait })
	h.srv.deps.SubtitleDone = func(string) bool { return false }
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	partial, readErr = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || readErr == nil {
		t.Errorf("unfinished extraction after the start: %d %q read error %v, want a cut connection", resp.StatusCode, partial, readErr)
	}
}

// jellyfin-web's item details page sends its subtitle select's value as a
// string: "-1" as the item lists no tracks, which is no pick. It must not
// turn off the subtitles mediastorm chose, also after PlaybackInfo handed
// the tracks out (the details page never shows them). A numeric -1 (the
// player's menu) turns them off.
func TestQuotedSubtitleOffWithoutTrackList(t *testing.T) {
	h, item, _ := subtitleHarness(t)
	tok := h.login("Living Room", "alice-pass")
	post := func(body string) dto.MediaSourceInfo {
		t.Helper()
		rec := h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, json.RawMessage(body))
		return decode[dto.PlaybackInfoResponse](t, rec).MediaSources[0]
	}

	if src := post(`{"SubtitleStreamIndex":"-1"}`); src.DefaultSubtitleStreamIndex != nil {
		t.Errorf("quoted -1 before any track list: default subtitle %d, want mediastorm's pick (none)", *src.DefaultSubtitleStreamIndex)
	}
	if src := post(`{"SubtitleStreamIndex":"-1"}`); src.DefaultSubtitleStreamIndex != nil {
		t.Errorf("quoted -1 after the track list: default subtitle %d, want mediastorm's pick (none)", *src.DefaultSubtitleStreamIndex)
	}
	h.srv.plays = newPlaySessions()
	if src := post(`{"SubtitleStreamIndex":-1}`); src.DefaultSubtitleStreamIndex == nil || *src.DefaultSubtitleStreamIndex != -1 {
		t.Errorf("numeric -1: default subtitle %v, want -1", src.DefaultSubtitleStreamIndex)
	}
}

func TestVTTToSRT(t *testing.T) {
	got := vttToSRT("WEBVTT\n\n00:00:00.000 --> 00:00:01.250\nA\n\n10:00:00.999 --> 10:00:01.000 line:0\nB\nC\n")
	want := "1\n00:00:00,000 --> 00:00:01,250\nA\n\n2\n10:00:00,999 --> 10:00:01,000\nB\nC\n\n"
	if got != want {
		t.Errorf("vttToSRT = %q, want %q", got, want)
	}
	if got := vttBody("WEBVTT\nKind: captions\n\n00:00:01.000 --> 00:00:02.000\nX\n"); got != "00:00:01.000 --> 00:00:02.000\nX\n" {
		t.Errorf("vttBody = %q", got)
	}
}
