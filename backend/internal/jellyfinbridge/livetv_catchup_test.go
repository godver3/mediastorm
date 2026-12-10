package jellyfinbridge

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// A programme that has ended plays from the provider's archive on a
// catch-up channel; one on air, and channels without an archive, tune the
// channel.
func TestPastProgrammePlaysFromArchive(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	pastStart, pastStop := now.Add(-3*time.Hour), now.Add(-2*time.Hour)
	h, tok := guideHarness(t, []map[string]any{
		{"id": "ch-1", "name": "One", "url": "http://tv.example/1.ts", "tvgId": "one", "sourceId": "src-1", "catchup": map[string]any{"days": 7, "mode": "xc"}},
		{"id": "ch-2", "name": "Two", "url": "http://tv.example/2.ts", "tvgId": "two"},
	}, listEPG{
		"one": {
			{Title: "Earlier", Start: pastStart, Stop: pastStop},
			{Title: "Now", Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)},
		},
		"two": {{Title: "Earlier on two", Start: pastStart, Stop: pastStop}},
	})
	var catchupQuery url.Values
	h.srv.deps.Handlers.LiveCatchup = func(w http.ResponseWriter, r *http.Request) {
		catchupQuery = r.URL.Query()
		writeJSON(w, http.StatusOK, map[string]any{"url": "http://tv.example/timeshift/1.ts", "offsetSeconds": 0, "durationSeconds": 3900})
	}
	var startQuery url.Values
	h.srv.deps.Handlers.LiveHLSStart = func(w http.ResponseWriter, r *http.Request) {
		startQuery = r.URL.Query()
		writeJSON(w, http.StatusOK, map[string]any{"sessionId": "live1", "playlistUrl": "/video/hls/live1/stream.m3u8"})
	}
	progs := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs?MinEndDate="+url.QueryEscape(now.Add(-4*time.Hour).UTC().Format(time.RFC3339)), tok, nil))
	byName := map[string]dto.BaseItemDto{}
	for _, it := range progs.Items {
		byName[it.Name] = it
	}
	play := func(item dto.BaseItemDto) dto.MediaSourceInfo {
		t.Helper()
		info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item.ID+"/PlaybackInfo", tok, map[string]any{}))
		if len(info.MediaSources) != 1 {
			t.Fatalf("%s: playback info = %+v", item.Name, info)
		}
		startQuery = nil
		if rec := h.do(http.MethodGet, info.MediaSources[0].TranscodingURL, "", nil); rec.Code != http.StatusFound {
			t.Fatalf("%s: master playlist = %d", item.Name, rec.Code)
		}
		return info.MediaSources[0]
	}

	source := play(byName["Earlier"])
	// A live stream from the programme's start, as mediastorm's own player
	// plays it: the stream is a rolling window with nothing to seek in.
	if !source.IsInfiniteStream || source.RunTimeTicks != nil {
		t.Fatalf("archive source = %+v", source)
	}
	if catchupQuery.Get("channelId") != "ch-1" || catchupQuery.Get("sourceId") != "src-1" || catchupQuery.Get("start") != pastStart.UTC().Format(time.RFC3339) || catchupQuery.Get("stop") != pastStop.UTC().Format(time.RFC3339) {
		t.Fatalf("catch-up query = %v", catchupQuery)
	}
	// The archive URL is tuned like a channel, from the programme's start:
	// no timeshift window.
	if startQuery.Get("url") != "http://tv.example/timeshift/1.ts" || startQuery.Get("timeshift") != "" || startQuery.Get("title") != "Earlier" {
		t.Fatalf("archive start query = %v", startQuery)
	}
	// With a guide correction the archive is asked for the corrected times.
	h.srv.deps.EPGTimeOffset = func(string) time.Duration { return 30 * time.Minute }
	play(byName["Earlier"])
	if catchupQuery.Get("start") != pastStart.Add(30*time.Minute).UTC().Format(time.RFC3339) || catchupQuery.Get("stop") != pastStop.Add(30*time.Minute).UTC().Format(time.RFC3339) {
		t.Fatalf("catch-up query with a guide offset = %v", catchupQuery)
	}
	h.srv.deps.EPGTimeOffset = nil

	catchupQuery = nil
	if source := play(byName["Now"]); !source.IsInfiniteStream || startQuery.Get("url") != "http://tv.example/1.ts" || catchupQuery != nil {
		t.Fatalf("programme on air: %+v %v", source, startQuery)
	}
	if source := play(byName["Earlier on two"]); !source.IsInfiniteStream || startQuery.Get("url") != "http://tv.example/2.ts" || catchupQuery != nil {
		t.Fatalf("channel without archive: %+v %v", source, startQuery)
	}
	// The provider no longer has it: the channel instead.
	h.srv.deps.Handlers.LiveCatchup = func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusUnprocessableEntity, "the provider keeps 7 days of this channel")
	}
	if source := play(byName["Earlier"]); !source.IsInfiniteStream || startQuery.Get("url") != "http://tv.example/1.ts" {
		t.Fatalf("archive refused: %+v %v", source, startQuery)
	}
}
