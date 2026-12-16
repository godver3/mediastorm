package jellyfinbridge

import (
	"net/http"
	"strings"
	"testing"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
)

// A stream URL with TextSubtitle asks for the cues of that text subtitle next
// to the segments, which costs no encode. A picture subtitle or one the file
// does not have has no cues.
func TestTextSubtitleAsksForCues(t *testing.T) {
	const client = "Jellyfin Web"
	f := newOptsFixture(t, nil)
	f.subs = []playback.SubtitleTrackInfo{
		{Index: 0, AbsoluteIndex: 3, Language: "ger", Codec: "hdmv_pgs_subtitle", IsBitmap: true},
		{Index: 1, AbsoluteIndex: 4, Language: "eng", Codec: "subrip"},
	}
	var asked []string
	segment := f.h.srv.deps.Handlers.HLSSegment
	f.h.srv.deps.Handlers.HLSSegment = func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if segment != nil {
			segment(w, r)
		}
	}
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	webProfile := map[string]any{"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac"}}}
	src := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"IsPlayback": true, "DeviceProfile": webProfile})).MediaSources[0]
	for _, url := range []string{src.TranscodingURL, src.TranscodingURL + "&TextSubtitle=4", src.TranscodingURL + "&TextSubtitle=4", src.TranscodingURL + "&TextSubtitle=3", src.TranscodingURL + "&TextSubtitle=9"} {
		if rec := h.doWithClient(http.MethodGet, url, "", client, nil); rec.Code != http.StatusFound {
			t.Fatalf("master %s = %d", url, rec.Code)
		}
	}
	caps := f.startedCaps(t)
	if len(caps) != 4 {
		t.Fatalf("HLS starts = %d, want one without cues, one with them and two that have none", len(caps))
	}
	for i, want := range []int{0, 4, 0, 0} {
		if caps[i].TextSubtitle != want || caps[i].NoVideoCopy || len(caps[i].TSVideo) == 0 {
			t.Errorf("stream %d: cues of %d, want %d; %+v", i, caps[i].TextSubtitle, want, caps[i])
		}
	}
	rec := h.doWithClient(http.MethodGet, src.TranscodingURL+"&TextSubtitle=4", "", client, nil)
	at, _, _ := strings.Cut(rec.Header().Get("Location"), "?")
	h.doWithClient(http.MethodGet, at[:strings.LastIndexByte(at, '/')]+"/cues?ApiKey="+tok, "", client, nil)
	if len(asked) != 1 {
		t.Errorf("the cues were asked of %q", asked)
	}

	// Parameter sets in every segment are a wish of their own.
	h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil)
	before := f.startedCaps(t)
	h.doWithClient(http.MethodGet, src.TranscodingURL+"&RepeatConfig=true", "", client, nil)
	if caps = f.startedCaps(t); len(caps) != len(before)+1 || !caps[len(caps)-1].RepeatConfig || before[len(before)-1].RepeatConfig {
		t.Errorf("parameter sets: %+v after %+v", caps, before)
	}

	// After a change of the release the index is from a new PlaybackInfo.
	resp := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{"IsPlayback": true, "DeviceProfile": webProfile}))
	sess, _ := h.srv.plays.get(resp.PlaySessionID)
	sess.mu.Lock()
	sess.swaps = 1
	sess.mu.Unlock()
	h.doWithClient(http.MethodGet, resp.MediaSources[0].TranscodingURL+"&TextSubtitle=4&MaxStreamingBitrate=3000000", "", client, nil)
	if caps = f.startedCaps(t); caps[len(caps)-1].TextSubtitle != 4 || caps[len(caps)-1].MaxVideoBitrate == 0 {
		t.Errorf("after a change of the release: %+v", caps[len(caps)-1])
	}
}
