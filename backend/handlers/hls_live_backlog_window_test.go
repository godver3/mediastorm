package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"novastream/internal/hlsrelay"
)

// The seam after a backlog further back than a live input relay lists is not usable: FFmpeg
// would start at the relay's first segment instead.
func TestLiveStartIndexAfterStaysInTheRelayWindow(t *testing.T) {
	const count = 3 * hlsrelay.LiveWindowSegments
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
		for i := range count {
			fmt.Fprintf(&b, "#EXTINF:2,\nseg%d.ts\n", i)
		}
		fmt.Fprint(w, b.String())
	}))
	defer server.Close()
	segment := func(seq int) liveBacklogSegment {
		return liveBacklogSegment{Sequence: seq, VideoURL: fmt.Sprintf("%s/seg%d.ts", server.URL, seq)}
	}
	playlist := server.URL + "/v.m3u8"

	index, consistent := liveStartIndexAfter(t.Context(), server.Client(), playlist, playlist, nil, segment(count-11))
	if !consistent || index != -10 {
		t.Fatalf("near the end: index %d consistent %v, want -10 true", index, consistent)
	}
	if _, consistent := liveStartIndexAfter(t.Context(), server.Client(), playlist, playlist, nil, segment(count-hlsrelay.LiveWindowSegments-2)); consistent {
		t.Fatal("want a seam outside the relay's window refused")
	}
}
