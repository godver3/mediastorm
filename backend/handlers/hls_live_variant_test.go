package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

// The shape of a Pluto TV stitcher master: relative variant URIs with long queries, no CODECS or
// RESOLUTION, a WebVTT rendition, and muxed audio in every variant.
const plutoStyleMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",DEFAULT=NO,FORCED=NO,URI="subtitle/en/playlist.m3u8?terminate=false&sid=abc&jwt=x",LANGUAGE="en"
#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=1042180,SUBTITLES="subs"
1042180/playlist.m3u8?terminate=false&sid=abc&jwt=x
#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=3321280,SUBTITLES="subs"
3321280/playlist.m3u8?terminate=false&sid=abc&jwt=x
#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=640930,SUBTITLES="subs"
640930/playlist.m3u8?terminate=false&sid=abc&jwt=x
`

func TestPickLiveHLSVariant(t *testing.T) {
	base, _ := url.Parse("https://stitcher.example/v2/stitch/hls/channel/42/master.m3u8?sid=abc")
	cases := []struct {
		name     string
		playlist string
		want     string
	}{
		{
			name:     "highest bandwidth muxed variant",
			playlist: plutoStyleMaster,
			want:     "https://stitcher.example/v2/stitch/hls/channel/42/3321280/playlist.m3u8?terminate=false&sid=abc&jwt=x",
		},
		{
			name: "absolute variant URI",
			playlist: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100,RESOLUTION=640x360,CODECS=\"avc1.64001f,mp4a.40.2\"\n" +
				"https://cdn.example/low.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=900\nhttps://cdn.example/high.m3u8\n",
			want: "https://cdn.example/high.m3u8",
		},
		{
			name: "separate audio renditions keep the master",
			playlist: "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"en\",URI=\"audio.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=900,AUDIO=\"aud\"\nvideo.m3u8\n",
			want: "",
		},
		{
			name:     "media playlist is left alone",
			playlist: "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXT-X-MEDIA-SEQUENCE:7\n#EXTINF:5,\nseg7.ts\n",
			want:     "",
		},
		{
			name:     "not a playlist",
			playlist: "G@\x00\x10 transport stream bytes",
			want:     "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, _ := pickLiveHLSVariant(tc.playlist, base); got != tc.want {
				t.Fatalf("variant = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseHLSAttributesHandlesQuotedCommas(t *testing.T) {
	attrs := parseHLSAttributes(`BANDWIDTH=3321280,CODECS="avc1.64001f,mp4a.40.2",AUDIO="aud",RESOLUTION=1216x684`)
	want := map[string]string{"BANDWIDTH": "3321280", "CODECS": "avc1.64001f,mp4a.40.2", "AUDIO": "aud", "RESOLUTION": "1216x684"}
	for key, value := range want {
		if attrs[key] != value {
			t.Fatalf("%s = %q, want %q (all: %v)", key, attrs[key], value, attrs)
		}
	}
}

// pluto-for-channels answers /watch/<id> with a 302 to the stitcher master; the variant must be
// resolved against the stitcher, not against the redirector.
func TestResolveLiveHLSVariantFollowsRedirectToMaster(t *testing.T) {
	stitcher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/stitch/hls/channel/42/master.m3u8" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-mpegurl; charset=utf-8")
		io.WriteString(w, plutoStyleMaster)
	}))
	defer stitcher.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, stitcher.URL+"/v2/stitch/hls/channel/42/master.m3u8?sid=abc", http.StatusFound)
	}))
	defer redirector.Close()

	got, _ := resolveLiveHLSVariant(context.Background(), redirector.URL+"/pluto/us/watch/42", nil)
	want := stitcher.URL + "/v2/stitch/hls/channel/42/3321280/playlist.m3u8?terminate=false&sid=abc&jwt=x"
	if got != want {
		t.Fatalf("variant = %q, want %q", got, want)
	}

	var forbiddenRequests atomic.Int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forbiddenRequests.Add(1)
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer failing.Close()
	got, reason := resolveLiveHLSVariant(context.Background(), failing.URL+"/master.m3u8?jwt=secret", nil)
	if got != "" || reason != "status 403" {
		t.Fatalf("failing source = (%q, %q), want (\"\", \"status 403\")", got, reason)
	}
	// A refusal is not retried.
	if n := forbiddenRequests.Load(); n != 1 {
		t.Fatalf("403 requested %d times, want 1", n)
	}
}

// A transient 5xx is retried once: falling back to the master freezes Pluto at its first ad.
func TestResolveLiveHLSVariantRetriesTransientFailure(t *testing.T) {
	var requests atomic.Int32
	stitcher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, plutoStyleMaster)
	}))
	defer stitcher.Close()
	got, reason := resolveLiveHLSVariant(context.Background(), stitcher.URL+"/master.m3u8", nil)
	if want := stitcher.URL + "/3321280/playlist.m3u8?terminate=false&sid=abc&jwt=x"; got != want {
		t.Fatalf("variant = %q (reason %q), want %q", got, reason, want)
	}
	if n := requests.Load(); n != 2 {
		t.Fatalf("requested %d times, want 2", n)
	}

	var down atomic.Int32
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		down.Add(1)
		http.Error(w, "busy", http.StatusBadGateway)
	}))
	defer dead.Close()
	if got, reason := resolveLiveHLSVariant(context.Background(), dead.URL+"/master.m3u8", nil); got != "" || reason != "status 502" {
		t.Fatalf("dead source = (%q, %q)", got, reason)
	}
	if n := down.Load(); n != liveHLSVariantAttempts {
		t.Fatalf("dead source requested %d times, want %d", n, liveHLSVariantAttempts)
	}
}

// Declines say why, without the URL (its query carries the provider's session token).
func TestPickLiveHLSVariantReasons(t *testing.T) {
	base, _ := url.Parse("https://stitcher.example/v2/master.m3u8?jwt=secret")
	cases := map[string]struct{ playlist, want string }{
		"bom":         {"\ufeff" + plutoStyleMaster, ""},
		"media":       {"#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\nseg.ts\n", "already a media playlist"},
		"audio group": {"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=9,AUDIO=\"a\"\nv.m3u8\n", "variants use separate AUDIO renditions"},
		"html":        {"<html><body>Service Unavailable</body></html>", `not an HLS playlist (starts "<html><body>Service Unav")`},
		"empty":       {"", "empty response"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, reason := pickLiveHLSVariant(tc.playlist, base)
			if reason != tc.want {
				t.Fatalf("reason = %q, want %q (variant %q)", reason, tc.want, got)
			}
			if tc.want == "" && got == "" {
				t.Fatalf("no variant picked")
			}
		})
	}
}
