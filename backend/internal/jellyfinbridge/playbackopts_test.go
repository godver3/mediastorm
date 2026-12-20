package jellyfinbridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
)

// optsFixture plays the fake movie and records the clientCaps of every HLS
// start; probe is what /api/video/metadata answers (nil: no probe).
type optsFixture struct {
	h     *harness
	mu    sync.Mutex
	caps  []string
	probe map[string]any
	path  string
	subs  []playback.SubtitleTrackInfo
}

func newOptsFixture(t *testing.T, probe map[string]any) *optsFixture {
	t.Helper()
	h := newHarness(t, config.JellyfinBridgeSettings{})
	installFakePlayback(t, h)
	f := &optsFixture{h: h, probe: probe, path: "/webdav/movie.mkv"}
	hd := &h.srv.deps.Handlers
	start := hd.HLSStart
	hd.HLSStart = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.caps = append(f.caps, r.URL.Query().Get("clientCaps"))
		f.mu.Unlock()
		start(w, r)
	}
	hd.PrequeueStatus = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, playback.PrequeueStatusResponse{
			PrequeueID: "pq1", Status: playback.PrequeueStatusReady, StreamPath: f.path,
			Duration: 120, SelectedAudioTrack: 1, SelectedSubtitleTrack: -1,
			AudioTracks:    []playback.AudioTrackInfo{{Index: 1, Codec: "aac", Language: "eng"}},
			SubtitleTracks: f.subs,
		})
	}
	if probe != nil {
		hd.ProbeVideo = func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, f.probe) }
	}
	return f
}

func (f *optsFixture) startedCaps(t *testing.T) []hlsClientCaps {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []hlsClientCaps
	for _, raw := range f.caps {
		var caps hlsClientCaps
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &caps); err != nil {
				t.Fatalf("clientCaps %q: %v", raw, err)
			}
		}
		out = append(out, caps)
	}
	return out
}

// hevc4K is a probe of a 4K HEVC Main 10 HDR10 file at 60 Mbit/s.
func hevc4K() map[string]any {
	return map[string]any{
		"durationSeconds": 120, "formatBitRate": 60_000_000, "formatName": "matroska,webm",
		"videoStreams": []map[string]any{{"index": 0, "codecName": "hevc", "width": 3840, "height": 2160, "profile": "Main 10", "level": 153, "pixFmt": "yuv420p10le", "colorTransfer": "smpte2084"}},
		"audioStreams": []map[string]any{{"index": 1, "codecName": "aac", "channels": 2}},
	}
}

// androidTVProfile is shaped like Android TV's: HEVC is always listed as
// direct playable; the codec profile restricts it to Main and 1080p.
func androidTVProfile() map[string]any {
	return map[string]any{
		"MaxStreamingBitrate": 100_000_000,
		"DirectPlayProfiles":  []map[string]any{{"Type": "Video", "Container": "mkv,mp4", "VideoCodec": "h264,hevc,av1", "AudioCodec": "aac,ac3,eac3"}},
		"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "hevc,h264", "AudioCodec": "aac,ac3"}},
		"CodecProfiles": []map[string]any{
			{"Type": "Video", "Codec": "hevc", "Conditions": []map[string]any{
				{"Condition": "EqualsAny", "Property": "VideoProfile", "Value": "main", "IsRequired": false},
				{"Condition": "LessThanEqual", "Property": "Width", "Value": "1920", "IsRequired": false},
			}},
		},
	}
}

func TestPlaybackInfoRequestFlags(t *testing.T) {
	req := decodePlaybackInfoRequest([]byte(`{"AllowVideoStreamCopy":false,"allowAudioStreamCopy":"false","IsPlayback":true,"MaxStreamingBitrate":"8000000","EnableTranscoding":true}`))
	if req.AllowVideoCopy == nil || *req.AllowVideoCopy || req.AllowAudioCopy == nil || *req.AllowAudioCopy || req.IsPlayback == nil || !*req.IsPlayback {
		t.Fatalf("body flags = %+v", req)
	}
	// The query wins over the body; the bitrate is the lower one.
	r := httptest.NewRequest(http.MethodPost, "/Items/x/PlaybackInfo?allowVideoStreamCopy=true&EnableTranscoding=false&MaxStreamingBitrate=4000000&enableDirectStream=false", nil)
	applyPlaybackInfoQuery(r, &req)
	if !*req.AllowVideoCopy || *req.EnableTranscoding || req.EnableDirectStream == nil || *req.EnableDirectStream || *req.MaxStreamingBitrate != 4_000_000 {
		t.Fatalf("query flags = %+v", req)
	}
	r = httptest.NewRequest(http.MethodPost, "/Items/x/PlaybackInfo?MaxStreamingBitrate=9000000", nil)
	applyPlaybackInfoQuery(r, &req)
	if *req.MaxStreamingBitrate != 4_000_000 {
		t.Fatalf("a higher query bitrate replaced a lower one: %d", *req.MaxStreamingBitrate)
	}
	if limit := req.bitrateLimit(parseClientProfile(json.RawMessage(`{"MaxStreamingBitrate":3000000}`))); limit != 3_000_000 {
		t.Fatalf("limit with a lower profile bitrate = %d", limit)
	}
}

// jellyfin-web's fallback chain: after an error it asks again without video
// copy, then without audio copy too, and gives up once the URL says both.
// The URL must say what was disallowed, and each step gets its own stream.
func TestStreamCopyFallbackMarkers(t *testing.T) {
	const client = "Jellyfin Web"
	f := newOptsFixture(t, nil)
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	webProfile := map[string]any{"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac,ac3"}}}
	info := func(body map[string]any) dto.MediaSourceInfo {
		t.Helper()
		body["DeviceProfile"] = webProfile
		resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, body))
		return resp.MediaSources[0]
	}
	master := func(src dto.MediaSourceInfo) {
		t.Helper()
		if rec := h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
			t.Fatalf("master = %d", rec.Code)
		}
	}

	first := info(map[string]any{"IsPlayback": true})
	lower := strings.ToLower(first.TranscodingURL)
	if strings.Contains(lower, "allowvideostreamcopy") || strings.Contains(lower, "allowaudiostreamcopy") {
		t.Fatalf("first URL = %q", first.TranscodingURL)
	}
	master(first)

	retry := info(map[string]any{"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false})
	lower = strings.ToLower(retry.TranscodingURL)
	if !strings.Contains(lower, "allowvideostreamcopy=false") || strings.Contains(lower, "allowaudiostreamcopy=false") {
		t.Fatalf("retry URL = %q", retry.TranscodingURL)
	}
	master(retry)

	last := info(map[string]any{"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false, "AllowAudioStreamCopy": false})
	lower = strings.ToLower(last.TranscodingURL)
	if !strings.Contains(lower, "allowvideostreamcopy=false") || !strings.Contains(lower, "allowaudiostreamcopy=false") {
		t.Fatalf("second retry URL = %q", last.TranscodingURL)
	}
	master(last)

	caps := f.startedCaps(t)
	if len(caps) != 3 {
		t.Fatalf("HLS starts = %d, want one per step", len(caps))
	}
	if caps[0].NoVideoCopy || !caps[1].NoVideoCopy || !caps[2].NoVideoCopy {
		t.Errorf("noVideoCopy per step = %v %v %v", caps[0].NoVideoCopy, caps[1].NoVideoCopy, caps[2].NoVideoCopy)
	}
	if caps[1].NoAudioCopy || !caps[2].NoAudioCopy {
		t.Errorf("noAudioCopy per step = %v %v", caps[1].NoAudioCopy, caps[2].NoAudioCopy)
	}
	// The disallowed copy is the URL's, not the session's: switching tracks
	// afterwards copies again.
	again := info(map[string]any{"IsPlayback": true})
	if strings.Contains(strings.ToLower(again.TranscodingURL), "allowvideostreamcopy") {
		t.Fatalf("a later request without the flags = %q", again.TranscodingURL)
	}
}

func TestDeviceProfileConditions(t *testing.T) {
	f := streamFacts{container: "mkv", videoCodec: "hevc", width: intPtr(3840), height: intPtr(2160), bitDepth: intPtr(10),
		videoProfile: "Main 10", videoLevel: floatPtr(153), rangeType: "DOVI", audioCodec: "truehd", audioChannels: intPtr(8)}
	profile := func(raw string) *clientProfile {
		t.Helper()
		cp := parseClientProfile(json.RawMessage(raw))
		if cp == nil {
			t.Fatalf("profile %s did not parse", raw)
		}
		return cp
	}
	cases := []struct {
		name    string
		profile string
		want    []string
	}{
		{"no restrictions", `{}`, nil},
		{"direct play list", `{"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"h264","AudioCodec":"aac"}]}`,
			[]string{"ContainerNotSupported", "VideoCodecNotSupported", "AudioCodecNotSupported"}},
		{"excluded container", `{"DirectPlayProfiles":[{"Type":"Video","Container":"-mkv"}]}`, []string{"ContainerNotSupported"}},
		{"profile and level", `{"CodecProfiles":[{"Type":"Video","Codec":"hevc","Conditions":[
			{"Condition":"EqualsAny","Property":"VideoProfile","Value":"main"},
			{"Condition":"LessThanEqual","Property":"VideoLevel","Value":"150"},
			{"Condition":"LessThanEqual","Property":"VideoBitDepth","Value":"8"}]}]}`,
			[]string{"VideoProfileNotSupported", "VideoLevelNotSupported", "VideoBitDepthNotSupported"}},
		{"another codec's profile", `{"CodecProfiles":[{"Type":"Video","Codec":"h264","Conditions":[{"Condition":"Equals","Property":"VideoProfile","Value":"none"}]}]}`, nil},
		// Android TV: NotEquals with a "|" list never holds; ApplyConditions
		// limit it to the range types listed.
		{"excluded range", `{"CodecProfiles":[{"Type":"Video","Codec":"hevc",
			"Conditions":[{"Condition":"NotEquals","Property":"VideoRangeType","Value":"DOVI|DOVIWithEL","IsRequired":false}],
			"ApplyConditions":[{"Condition":"EqualsAny","Property":"VideoRangeType","Value":"DOVI|DOVIWithEL","IsRequired":false}]}]}`,
			[]string{"VideoRangeTypeNotSupported"}},
		{"range not excluded", `{"CodecProfiles":[{"Type":"Video","Codec":"hevc",
			"Conditions":[{"Condition":"NotEquals","Property":"VideoRangeType","Value":"HDR10Plus|DOVIWithEL","IsRequired":false}],
			"ApplyConditions":[{"Condition":"EqualsAny","Property":"VideoRangeType","Value":"HDR10Plus|DOVIWithEL","IsRequired":false}]}]}`, nil},
		{"audio channels", `{"CodecProfiles":[{"Type":"VideoAudio","Conditions":[{"Condition":"LessThanEqual","Property":"AudioChannels","Value":"6"}]}]}`,
			[]string{"AudioChannelsNotSupported"}},
		// An unknown value fails a required condition (the default) only.
		{"unknown, required", `{"CodecProfiles":[{"Type":"Video","Codec":"hevc","Conditions":[{"Condition":"LessThanEqual","Property":"VideoFramerate","Value":"30"}]}]}`,
			[]string{"VideoFramerateNotSupported"}},
		{"unknown, optional", `{"CodecProfiles":[{"Type":"Video","Codec":"hevc","Conditions":[{"Condition":"LessThanEqual","Property":"VideoFramerate","Value":"30","IsRequired":false}]}]}`, nil},
		{"container profile", `{"ContainerProfiles":[{"Type":"Video","Container":"mkv","Conditions":[{"Condition":"LessThanEqual","Property":"Height","Value":"1080"}]}]}`,
			[]string{"VideoResolutionNotSupported"}},
	}
	for _, tc := range cases {
		got := profile(tc.profile).directPlayReasons(f)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: reasons = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !rangeCondition(profileCondition{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10"}, "HDR10Plus") {
		t.Error("HDR10+ does not satisfy an HDR10 condition")
	}
	if parseClientProfile(nil).directPlayReasons(f) != nil {
		t.Error("no profile restricted direct play")
	}
}

// Android TV lists HEVC for direct play on every device; its codec profile
// rules out Main 10 and 4K on this one. The file then plays through HLS,
// transcoded, and the URL names why.
func TestCodecProfileRulesOutDirectPlay(t *testing.T) {
	const client = "Android TV"
	f := newOptsFixture(t, hevc4K())
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"DeviceProfile": androidTVProfile()}))
	src := resp.MediaSources[0]
	if src.SupportsDirectPlay || src.SupportsDirectStream {
		t.Fatalf("direct play offered for a profile that rules it out: %+v", src)
	}
	if !strings.Contains(src.TranscodingURL, "TranscodeReasons=VideoProfileNotSupported%2CVideoResolutionNotSupported") {
		t.Fatalf("TranscodingUrl = %q", src.TranscodingURL)
	}
	if rec := h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("master = %d", rec.Code)
	}
	if caps := f.startedCaps(t); len(caps) != 1 || !caps[0].NoVideoCopy {
		t.Fatalf("HLS caps = %+v, want no video copy", caps)
	}

	// A device whose profile takes the file plays it directly.
	f.probe["videoStreams"] = []map[string]any{{"index": 0, "codecName": "hevc", "width": 1920, "height": 1080, "profile": "Main", "pixFmt": "yuv420p"}}
	f.probe["formatBitRate"] = 8_000_000
	h.srv.plays = newPlaySessions()
	resp = decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"DeviceProfile": androidTVProfile()}))
	if src := resp.MediaSources[0]; !src.SupportsDirectPlay || !src.SupportsDirectStream || strings.Contains(src.TranscodingURL, "TranscodeReasons") {
		t.Fatalf("1080p Main: %+v", src)
	}
}

// The lowest bitrate limit of request, query and profile applies: a file
// above it is neither played directly nor copied, and the encode is capped.
func TestMaxStreamingBitrate(t *testing.T) {
	const client = "Android TV"
	probe := hevc4K()
	probe["videoStreams"] = []map[string]any{{"index": 0, "codecName": "hevc", "width": 1920, "height": 1080, "profile": "Main", "pixFmt": "yuv420p"}}
	f := newOptsFixture(t, probe)
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo?MaxStreamingBitrate=20000000", tok, client,
		map[string]any{"DeviceProfile": androidTVProfile(), "MaxStreamingBitrate": 40_000_000}))
	src := resp.MediaSources[0]
	if src.SupportsDirectPlay {
		t.Fatal("a 60 Mbit/s file is played directly with a 20 Mbit/s limit")
	}
	if !strings.Contains(src.TranscodingURL, "MaxStreamingBitrate=20000000") || !strings.Contains(src.TranscodingURL, "ContainerBitrateExceedsLimit") {
		t.Fatalf("TranscodingUrl = %q", src.TranscodingURL)
	}
	if rec := h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("master = %d", rec.Code)
	}
	caps := f.startedCaps(t)
	if len(caps) != 1 || !caps[0].NoVideoCopy || caps[0].MaxVideoBitrate != videoBitrateCap(20_000_000) {
		t.Fatalf("HLS caps = %+v", caps)
	}

	// Under the limit the file plays directly.
	h.srv.plays = newPlaySessions()
	resp = decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"DeviceProfile": androidTVProfile()}))
	if !resp.MediaSources[0].SupportsDirectPlay {
		t.Fatalf("60 Mbit/s under the profile's 100 Mbit/s: %+v", resp.MediaSources[0])
	}
}

func TestEnableDirectStreamAndTranscoding(t *testing.T) {
	const client = "Android TV"
	probe := hevc4K()
	probe["videoStreams"] = []map[string]any{{"index": 0, "codecName": "hevc", "width": 1920, "height": 1080, "profile": "Main", "pixFmt": "yuv420p"}}
	probe["formatBitRate"] = 8_000_000
	f := newOptsFixture(t, probe)
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo?EnableTranscoding=false", tok, client,
		map[string]any{"DeviceProfile": androidTVProfile(), "EnableDirectStream": false}))
	src := resp.MediaSources[0]
	if !src.SupportsDirectPlay || src.SupportsDirectStream || src.SupportsTranscoding || src.TranscodingURL != "" {
		t.Fatalf("source = %+v", src)
	}
}

// Unknown is left out: no guessed codec before the probe, and the
// container comes from the probe when the file name has no extension (mkv,
// Jellyfin's usual, when neither tells: clients expect one).
func TestUnknownStreamDetailsLeftOut(t *testing.T) {
	f := newOptsFixture(t, nil)
	f.path = "/webdav/movie"
	h := f.h
	tok := webLogin(t, h, "Jellyfin Web")
	item := movieID(t, h, tok)
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, "Jellyfin Web", map[string]any{}))
	src := resp.MediaSources[0]
	if src.Container != "mkv" || src.MediaStreams[0].Type != "Video" || src.MediaStreams[0].Codec != "" {
		t.Fatalf("unprobed source: container %q, video %+v", src.Container, src.MediaStreams[0])
	}

	probe := hevc4K()
	probe["formatName"] = "mov,mp4,m4a,3gp,3g2,mj2"
	f2 := newOptsFixture(t, probe)
	f2.path = "/webdav/movie"
	tok = webLogin(t, f2.h, "Jellyfin Web")
	item = movieID(t, f2.h, tok)
	resp = decode[dto.PlaybackInfoResponse](t, f2.h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, "Jellyfin Web", map[string]any{}))
	if src := resp.MediaSources[0]; src.Container != "mp4" || src.MediaStreams[0].Codec != "hevc" {
		t.Fatalf("probed source: container %q, video codec %q", src.Container, src.MediaStreams[0].Codec)
	}
}

func TestBitrateTestSendsIncompressibleBytes(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	rec := h.do(http.MethodGet, "/Playback/BitrateTest?size=200000", tok, nil)
	body := rec.Body.Bytes()
	if rec.Code != http.StatusOK || len(body) != 200000 {
		t.Fatalf("bitrate test: %d, %d bytes", rec.Code, len(body))
	}
	zeros := 0
	for _, b := range body {
		if b == 0 {
			zeros++
		}
	}
	if zeros > len(body)/100 {
		t.Fatalf("%d of %d bytes are zero", zeros, len(body))
	}
}

// Stream copy is decided like Jellyfin decides it: the codec profiles for
// the transcoding container, an unknown property passing. Safari's profile
// requires the HEVC codec tag hvc1/dvh1, which a probe does not report: that
// costs direct play, not the copy.
func TestCopyReasonsLeaveUnknownsAndDirectPlayOnlyRules(t *testing.T) {
	f := streamFacts{container: "mkv", videoCodec: "hevc", width: intPtr(3840), height: intPtr(2160), videoProfile: "Main 10", videoLevel: floatPtr(153),
		audioCodec: "aac", audioChannels: intPtr(2), secondaryAudio: boolPtr(true)}
	profile := parseClientProfile(json.RawMessage(`{
		"TranscodingProfiles":[{"Type":"Video","Container":"mp4","Protocol":"hls","VideoCodec":"hevc,h264"}],
		"CodecProfiles":[
			{"Type":"Video","Codec":"hevc","Conditions":[
				{"Condition":"EqualsAny","Property":"VideoCodecTag","Value":"hvc1|dvh1","IsRequired":true},
				{"Condition":"Equals","Property":"IsAnamorphic","Value":"false","IsRequired":true},
				{"Condition":"LessThanEqual","Property":"RefFrames","Value":"16","IsRequired":true},
				{"Condition":"LessThanEqual","Property":"VideoBitrate","Value":"80000000","IsRequired":true}]},
			{"Type":"VideoAudio","Codec":"aac","Conditions":[{"Condition":"Equals","Property":"IsSecondaryAudio","Value":"false"}]},
			{"Type":"Video","Codec":"hevc","Container":"mkv","Conditions":[{"Condition":"LessThanEqual","Property":"Width","Value":"1920"}]}]}`))
	direct := profile.directPlayReasons(f)
	for _, want := range []string{"VideoCodecTagNotSupported", "AnamorphicVideoNotSupported", "RefFramesNotSupported", "VideoBitrateNotSupported", "SecondaryAudioNotSupported", "VideoResolutionNotSupported"} {
		if !slicesContains(direct, want) {
			t.Errorf("direct play reasons %v lack %s", direct, want)
		}
	}
	if video, audio := profile.copyReasons(f); len(video) > 0 || len(audio) > 0 {
		t.Fatalf("copy reasons = %v %v, want none (unknowns, secondary audio, an mkv-only rule)", video, audio)
	}
	// A known value that breaks a condition rules the copy out.
	level := parseClientProfile(json.RawMessage(`{"CodecProfiles":[
		{"Type":"Video","Codec":"hevc","Conditions":[{"Condition":"LessThanEqual","Property":"VideoLevel","Value":"150"}]},
		{"Type":"VideoAudio","Codec":"aac","Conditions":[{"Condition":"LessThanEqual","Property":"AudioChannels","Value":"1"}]}]}`))
	if video, audio := level.copyReasons(f); strings.Join(video, ",") != "VideoLevelNotSupported" || strings.Join(audio, ",") != "AudioChannelsNotSupported" {
		t.Fatalf("copy reasons = %v %v", video, audio)
	}
	if c := parseClientProfile(json.RawMessage(`{}`)).transcodingContainer(); c != "ts" {
		t.Errorf("transcoding container without a profile = %q", c)
	}
}

// A file without per-stream bitrates: the video's is the overall bitrate
// minus the audio's known ones.
func TestEstimateVideoBitrate(t *testing.T) {
	streams := []dto.MediaStream{{Type: "Video", Codec: "hevc"}, {Type: "Audio", Codec: "eac3", BitRate: intPtr(640_000)}, {Type: "Audio", Codec: "aac"}}
	f := factsFromStreams(streams, "mkv", -1)
	f.estimateVideoBitrate(streams, 20_640_000)
	if f.videoBitrate == nil || *f.videoBitrate != 20_000_000 {
		t.Fatalf("estimated video bitrate = %v", f.videoBitrate)
	}
	known := streamFacts{videoCodec: "h264", videoBitrate: intPtr(5)}
	known.estimateVideoBitrate(streams, 20_640_000)
	if *known.videoBitrate != 5 {
		t.Fatal("a known video bitrate was replaced")
	}
	unknown := factsFromStreams(streams, "mkv", -1)
	if unknown.estimateVideoBitrate(streams, 0); unknown.videoBitrate != nil {
		t.Fatal("estimated without an overall bitrate")
	}
}

// Safari: its HEVC codec profile requires a codec tag the probe does not
// know. The HEVC file is not played directly but copied into HLS.
func TestUnknownCodecTagKeepsStreamCopy(t *testing.T) {
	const client = "Jellyfin Web"
	probe := hevc4K()
	probe["formatBitRate"] = 20_000_000
	f := newOptsFixture(t, probe)
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	safari := map[string]any{
		"DirectPlayProfiles":  []map[string]any{{"Type": "Video", "Container": "mp4,mkv", "VideoCodec": "hevc,h264", "AudioCodec": "aac"}},
		"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "mp4", "Protocol": "hls", "VideoCodec": "hevc,h264", "AudioCodec": "aac"}},
		"CodecProfiles": []map[string]any{{"Type": "Video", "Codec": "hevc", "Conditions": []map[string]any{
			{"Condition": "EqualsAny", "Property": "VideoCodecTag", "Value": "hvc1|dvh1", "IsRequired": true}}}},
	}
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"DeviceProfile": safari, "IsPlayback": true}))
	src := resp.MediaSources[0]
	if src.SupportsDirectPlay || !strings.Contains(src.TranscodingURL, "VideoCodecTagNotSupported") {
		t.Fatalf("source: direct play %v, URL %q", src.SupportsDirectPlay, src.TranscodingURL)
	}
	if rec := h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("master = %d", rec.Code)
	}
	if caps := f.startedCaps(t); len(caps) != 1 || caps[0].NoVideoCopy {
		t.Fatalf("HLS caps = %+v, want the video copied", caps)
	}
}

// The copy restrictions are the current release's: after an in-place swap
// the URL's TranscodeReasons (the old release's) no longer decide.
func TestCopyRestrictionsFollowTheCurrentRelease(t *testing.T) {
	const client = "Android TV"
	f := newOptsFixture(t, hevc4K())
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"DeviceProfile": androidTVProfile()}))
	src := resp.MediaSources[0]
	if !strings.Contains(src.TranscodingURL, "VideoProfileNotSupported") {
		t.Fatalf("TranscodingUrl = %q", src.TranscodingURL)
	}
	// The session swaps to a 1080p Main release before the stream starts.
	sess, _ := h.srv.plays.get(resp.PlaySessionID)
	sess.mu.Lock()
	swapped := *sess.status
	swapped.StreamPath = "/webdav/other.mkv"
	sess.status, sess.probe = &swapped, nil
	sess.mu.Unlock()
	f.mu.Lock()
	f.probe = map[string]any{"durationSeconds": 120, "formatBitRate": 8_000_000, "formatName": "matroska,webm",
		"videoStreams": []map[string]any{{"index": 0, "codecName": "hevc", "width": 1920, "height": 1080, "profile": "Main", "pixFmt": "yuv420p"}},
		"audioStreams": []map[string]any{{"index": 1, "codecName": "aac", "channels": 2}}}
	f.mu.Unlock()
	if rec := h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("master = %d", rec.Code)
	}
	if caps := f.startedCaps(t); len(caps) != 1 || caps[0].NoVideoCopy {
		t.Fatalf("HLS caps = %+v, want the new release copied", caps)
	}
}

// A source of unknown bitrate counts as 40 Mbit/s against a limit: under a
// low one it is transcoded, not copied at whatever rate it has.
func TestUnknownBitrateAgainstALimit(t *testing.T) {
	if got := limitedBitrate(nil, nil); got != unknownSourceBitrate {
		t.Fatalf("limitedBitrate(unknown) = %d", got)
	}
	const client = "Android TV"
	f := newOptsFixture(t, nil)
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"MaxStreamingBitrate": 8_000_000}))
	src := resp.MediaSources[0]
	if src.SupportsDirectPlay || !strings.Contains(src.TranscodingURL, "ContainerBitrateExceedsLimit") {
		t.Fatalf("source: direct play %v, URL %q", src.SupportsDirectPlay, src.TranscodingURL)
	}
	if rec := h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("master = %d", rec.Code)
	}
	if caps := f.startedCaps(t); len(caps) != 1 || !caps[0].NoVideoCopy || caps[0].MaxVideoBitrate != videoBitrateCap(8_000_000) {
		t.Fatalf("HLS caps = %+v", caps)
	}
}

// A play session has one HLS stream: each new one (here: other bitrates)
// stops the earlier ones, and limits are rounded to steps, so close values
// share an encode.
func TestOneHLSStreamPerPlaySession(t *testing.T) {
	const client = "Jellyfin Web"
	f := newMigrationFixture(t, client)
	h := f.h
	pl := f.play(t, client, 60)
	base := pl.info.MediaSources[0].TranscodingURL
	master := func(bitrate int) {
		t.Helper()
		if rec := h.doWithClient(http.MethodGet, base+"&MaxStreamingBitrate="+strconv.Itoa(bitrate), "", client, nil); rec.Code != http.StatusFound {
			t.Fatalf("master at %d = %d", bitrate, rec.Code)
		}
	}
	master(7_000_000)
	master(6_500_000) // the same 6 Mbit/s step
	master(3_100_000)
	f.mu.Lock()
	started, stopped := append([]string(nil), f.started...), append([]string(nil), f.stopped...)
	f.mu.Unlock()
	if len(started) != 3 {
		t.Fatalf("HLS starts = %v, want 3 (one per step)", started)
	}
	if len(stopped) != 2 || !slicesContains(stopped, "bad1") || !slicesContains(stopped, "bad2") {
		t.Fatalf("stopped = %v, want the two earlier streams", stopped)
	}
	pl.sess.mu.Lock()
	owned := len(pl.sess.hlsOwners)
	pl.sess.mu.Unlock()
	if owned != 1 {
		t.Fatalf("play session holds %d HLS streams", owned)
	}
	for in, want := range map[int64]int64{100_000: 100_000, 400_000: 400_000, 6_999_999: 6_000_000, 13_500_000: 12_000_000, 500_000_000: 120_000_000} {
		if got := bitrateStep(in); got != want {
			t.Errorf("bitrateStep(%d) = %d, want %d", in, got, want)
		}
	}
}
