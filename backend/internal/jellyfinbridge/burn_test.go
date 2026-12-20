package jellyfinbridge

import (
	"net/http"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
)

// A stream URL with BurnSubtitle asks for that picture subtitle drawn into
// the video: an encode of its own, beside the copy of the same play session.
// A text subtitle or one the file does not have is not drawn.
func TestBurnSubtitleAsksForAnEncode(t *testing.T) {
	const client = "Jellyfin Web"
	f := newOptsFixture(t, nil)
	f.subs = []playback.SubtitleTrackInfo{
		{Index: 0, AbsoluteIndex: 3, Language: "ger", Codec: "hdmv_pgs_subtitle", IsBitmap: true},
		{Index: 1, AbsoluteIndex: 4, Language: "eng", Codec: "subrip"},
	}
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	webProfile := map[string]any{"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac"}}}
	src := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"IsPlayback": true, "DeviceProfile": webProfile})).MediaSources[0]
	for _, url := range []string{src.TranscodingURL, src.TranscodingURL + "&BurnSubtitle=3", src.TranscodingURL + "&BurnSubtitle=3", src.TranscodingURL + "&BurnSubtitle=4", src.TranscodingURL + "&BurnSubtitle=9"} {
		if rec := h.doWithClient(http.MethodGet, url, "", client, nil); rec.Code != http.StatusFound {
			t.Fatalf("master %s = %d", url, rec.Code)
		}
	}
	caps := f.startedCaps(t)
	if len(caps) != 4 {
		t.Fatalf("HLS starts = %d, want the copy, one burned encode and two without a subtitle to draw", len(caps))
	}
	if caps[0].BurnSubtitle != 0 || caps[0].NoVideoCopy {
		t.Errorf("plain stream caps = %+v", caps[0])
	}
	if caps[1].BurnSubtitle != 3 || !caps[1].NoVideoCopy {
		t.Errorf("burned stream caps: burn %d, noVideoCopy %v", caps[1].BurnSubtitle, caps[1].NoVideoCopy)
	}
	for _, c := range caps[2:] {
		if c.BurnSubtitle != 0 {
			t.Errorf("a text or unknown subtitle is drawn: %+v", c)
		}
	}
}

// With video transcoding disabled nothing can be drawn into the video.
func TestBurnSubtitleNeedsTranscoding(t *testing.T) {
	const client = "Jellyfin Web"
	f := newOptsFixture(t, nil)
	f.subs = []playback.SubtitleTrackInfo{{Index: 0, AbsoluteIndex: 3, Codec: "hdmv_pgs_subtitle", IsBitmap: true}}
	h := f.h
	cfg := config.JellyfinBridgeSettings{DisableVideoTranscoding: config.TranscodingOn}
	h.srv.deps.Settings = func() (config.JellyfinBridgeSettings, error) { return cfg, nil }
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	src := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"IsPlayback": true})).MediaSources[0]
	url := firstNonEmpty(src.TranscodingURL, "/videos/"+item+"/master.m3u8?MediaSourceId="+src.ID+"&PlaySessionId=x")
	h.doWithClient(http.MethodGet, url+"&BurnSubtitle=3", "", client, nil)
	caps := f.startedCaps(t)
	if len(caps) == 0 {
		t.Fatal("no HLS start")
	}
	for _, c := range caps {
		if c.BurnSubtitle != 0 || !c.ForceVideoCopy {
			t.Errorf("caps with transcoding disabled = %+v", c)
		}
	}
}

func TestBurnSubtitleOption(t *testing.T) {
	for _, tc := range []struct {
		query string
		burn  int
	}{{"", 0}, {"BurnSubtitle=0", 0}, {"BurnSubtitle=-2", 0}, {"BurnSubtitle=x", 0}, {"BurnSubtitle=4", 4}, {"burnsubtitle=5", 5}} {
		r, _ := http.NewRequest(http.MethodGet, "/videos/x/master.m3u8?"+tc.query, nil)
		o := hlsOptionsFrom(r)
		if o.burn != tc.burn || o.noVideoCopy != (tc.burn > 0) {
			t.Errorf("%q: burn %d noVideoCopy %v", tc.query, o.burn, o.noVideoCopy)
		}
		if plain := (hlsOptions{noVideoCopy: o.noVideoCopy}).key(1); (o.key(1) != plain) != (tc.burn > 0) {
			t.Errorf("%q: key %q, without the subtitle %q", tc.query, o.key(1), plain)
		}
	}
}
