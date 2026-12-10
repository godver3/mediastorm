package jellyfinbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/services/playback"
)

// migrationFixture plays a release that breaks (/webdav/bad.mkv) and offers
// another one (/webdav/good.mkv) of the same length whose audio tracks are
// in another order. Like mediastorm, it drops the prequeue (pq1) of a path
// that failed; a new prequeue (pq2) then picks the good release.
type migrationFixture struct {
	h *harness

	mu           sync.Mutex
	broken       map[string]string // stream path -> confirmed failure
	prequeueGone bool
	resolveGate  chan struct{} // resolves wait for it (nil: no wait)
	resolves     []map[string]any
	started      []string // HLS starts: path|audioTrack
	startCaps    []string // HLS starts: clientCaps
	stopped      []string
	adopted      []map[string]any
	goodDur      float64
	health       SourceHealth
	tracker      []models.PlaybackProgressUpdate
	trackerSays  string // the stream tracker's recommendation ("" none)
	streamCtx    chan context.Context
}

func newMigrationFixture(t *testing.T, client string) *migrationFixture {
	t.Helper()
	h := newHarness(t, config.JellyfinBridgeSettings{})
	installFakePlayback(t, h)
	f := &migrationFixture{h: h, broken: map[string]string{}, goodDur: 5400, streamCtx: make(chan context.Context, 4)}
	hd := &h.srv.deps.Handlers
	hd.Prequeue = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		id := "pq1"
		if f.prequeueGone {
			id = "pq2"
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, playback.PrequeueResponse{PrequeueID: id, Status: playback.PrequeueStatusQueued})
	}
	hd.PrequeueStatus = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		gone := f.prequeueGone
		f.mu.Unlock()
		switch id := pathVar(r, "prequeueID"); {
		case id == "pq2": // searched after the bad release was marked
			writeJSON(w, http.StatusOK, playback.PrequeueStatusResponse{
				PrequeueID: "pq2", Status: playback.PrequeueStatusReady, StreamPath: "/webdav/good.mkv",
				SelectedResult: &models.NZBResult{Title: "Movie.2024.1080p.BluRay-GOOD"}, Duration: 5400, SelectedAudioTrack: 1, SelectedSubtitleTrack: -1,
			})
		case gone:
			http.Error(w, "prequeue not found", http.StatusNotFound)
		default:
			writeJSON(w, http.StatusOK, playback.PrequeueStatusResponse{
				PrequeueID: "pq1", Status: playback.PrequeueStatusReady, StreamPath: "/webdav/bad.mkv",
				SelectedResult: &models.NZBResult{Title: "Movie.2024.1080p.WEB-DL-BAD"}, Duration: 5400,
				SelectedAudioTrack: 1, SelectedSubtitleTrack: -1,
				AudioTracks:    []playback.AudioTrackInfo{{Index: 1, Codec: "aac", Language: "eng"}, {Index: 2, Codec: "ac3", Language: "ger"}},
				SubtitleTracks: []playback.SubtitleTrackInfo{{Index: 3, AbsoluteIndex: 3, Codec: "subrip", Language: "ger", Forced: true}},
			})
		}
	}
	hd.IndexerSearch = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []map[string]any{
			{"title": "Movie.2024.1080p.WEB-DL-BAD", "guid": "bad", "sizeBytes": int64(8) << 30, "serviceType": "usenet"},
			{"title": "Movie.2024.1080p.BluRay-GOOD", "guid": "good", "sizeBytes": int64(10) << 30, "serviceType": "usenet"},
		})
	}
	hd.PlaybackResolve = func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.resolves = append(f.resolves, body)
		gate := f.resolveGate
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
		writeJSON(w, http.StatusOK, map[string]any{"webdavPath": "/webdav/good.mkv", "fileSize": int64(10) << 30})
	}
	hd.ProbeVideo = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") != "/webdav/good.mkv" {
			writeJSON(w, http.StatusOK, map[string]any{"durationSeconds": 5400})
			return
		}
		f.mu.Lock()
		dur := f.goodDur
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"durationSeconds": dur,
			"videoStreams":    []map[string]any{{"index": 0, "codecName": "h264"}},
			"audioStreams":    []map[string]any{{"index": 1, "codecName": "eac3", "language": "ger", "channels": 6}, {"index": 2, "codecName": "aac", "language": "eng", "channels": 2}},
			"subtitleStreams": []map[string]any{{"index": 3, "codecName": "subrip", "language": "ger"}, {"index": 4, "codecName": "subrip", "language": "ger", "disposition": map[string]int{"forced": 1}}},
		})
	}
	hd.HLSStart = func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("path")
		f.mu.Lock()
		f.started = append(f.started, path+"|"+r.URL.Query().Get("audioTrack"))
		f.startCaps = append(f.startCaps, r.URL.Query().Get("clientCaps"))
		n := len(f.started)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"sessionId": strings.TrimSuffix(strings.TrimPrefix(path, "/webdav/"), ".mkv") + strconv.Itoa(n), "playlistUrl": "/video/hls/x/stream.m3u8", "duration": 5400.0})
	}
	hd.HLSStop = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.stopped = append(f.stopped, pathVar(r, "sessionID"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}
	hd.Stream = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case f.streamCtx <- r.Context():
		default:
		}
		<-r.Context().Done() // a long direct stream
	}
	hd.AdoptMigration = func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["prequeueID"] = pathVar(r, "prequeueID")
		f.mu.Lock()
		f.adopted = append(f.adopted, body)
		gone := f.prequeueGone && body["prequeueID"] == "pq1"
		f.mu.Unlock()
		if gone {
			http.Error(w, "prequeue not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	h.srv.deps.SourceFailure = func(path string) (string, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		reason, ok := f.broken[path]
		return reason, ok
	}
	h.srv.deps.HLSSourceHealth = func(string) (SourceHealth, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.health, true
	}
	h.srv.deps.MigrationRequested = func(profileID string, update models.PlaybackProgressUpdate) (string, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tracker = append(f.tracker, update)
		reason := f.trackerSays
		f.trackerSays = "" // consumed
		return reason, reason != ""
	}
	return f
}

// breakRelease confirms a content failure of path; mediastorm drops the
// prequeue that resolved it.
func (f *migrationFixture) breakRelease(path string) {
	f.mu.Lock()
	f.broken[path] = "missing-articles"
	f.prequeueGone = true
	f.mu.Unlock()
}

func (f *migrationFixture) setHealth(health SourceHealth) {
	f.mu.Lock()
	f.health = health
	f.mu.Unlock()
}

func (f *migrationFixture) report(tok, client, kind string, body map[string]any) {
	f.h.t.Helper()
	path := "/Sessions/Playing/Progress"
	switch kind {
	case "start":
		path = "/Sessions/Playing"
	case "stopped":
		path = "/Sessions/Playing/Stopped"
	}
	if rec := f.h.doWithClient(http.MethodPost, path, tok, client, body); rec.Code != http.StatusNoContent {
		f.h.t.Fatalf("%s report = %d", kind, rec.Code)
	}
}

// playing is one client playing the fixture's item.
type playing struct {
	f        *migrationFixture
	client   string
	tok      string
	item     string
	info     dto.PlaybackInfoResponse
	location string // the HLS playlist (HLS clients)
	sess     *playSession
}

// play starts the item on client at position (seconds) and reports it
// playing; an HLS client also loads the playlist, whose start is backdated
// past the start-up grace.
func (f *migrationFixture) play(t *testing.T, client string, position int64) *playing {
	t.Helper()
	h := f.h
	pl := &playing{f: f, client: client, tok: webLogin(t, h, client)}
	pl.item = movieID(t, h, pl.tok)
	pl.info = decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+pl.item+"/PlaybackInfo", pl.tok, client, map[string]any{"AudioStreamIndex": 1}))
	pl.sess, _ = h.srv.plays.get(pl.info.PlaySessionID)
	if src := pl.info.MediaSources[0]; !src.SupportsDirectPlay {
		master := h.doWithClient(http.MethodGet, src.TranscodingURL, "", client, nil)
		if master.Code != http.StatusFound {
			t.Fatalf("master = %d", master.Code)
		}
		pl.location = master.Header().Get("Location")
		pl.settle()
	}
	pl.progress(position, false)
	return pl
}

// settle backdates the HLS sessions' start past the start-up grace.
func (pl *playing) settle() {
	pl.sess.mu.Lock()
	for id := range pl.sess.hlsCreated {
		pl.sess.hlsCreated[id] = time.Now().Add(-time.Minute)
	}
	pl.sess.seekAt = time.Time{}
	pl.sess.mu.Unlock()
}

func (pl *playing) progress(position int64, paused bool) {
	pl.f.report(pl.tok, pl.client, "progress", map[string]any{"ItemId": pl.item, "PlaySessionId": pl.info.PlaySessionID, "MediaSourceId": pl.info.MediaSources[0].ID,
		"PositionTicks": position * ticksPerSecond, "IsPaused": paused, "AudioStreamIndex": 1})
}

func (pl *playing) segment(n int) int {
	return pl.f.h.doWithClient(http.MethodGet, segmentURL(pl.location, n, pl.tok), "", pl.client, nil).Code
}

func (pl *playing) playbackInfo(t *testing.T, body map[string]any) dto.PlaybackInfoResponse {
	t.Helper()
	return decode[dto.PlaybackInfoResponse](t, pl.f.h.doWithClient(http.MethodPost, "/Items/"+pl.item+"/PlaybackInfo", pl.tok, pl.client, body))
}

func webLogin(t *testing.T, h *harness, client string) string {
	t.Helper()
	return decode[dto.AuthenticationResult](t, h.doWithClient(http.MethodPost, "/Users/AuthenticateByName", "", client, map[string]string{"Username": "Living Room", "Pw": "alice-pass"})).AccessToken
}

// segmentURL turns the master playlist's redirect into a segment URL.
func segmentURL(location string, n int, tok string) string {
	return strings.Replace(strings.Split(location, "?")[0], "stream.m3u8", "segment"+strconv.Itoa(n)+".ts", 1) + "?token=" + url.QueryEscape(tok)
}

func fmtTicks(seconds int64) string {
	return strconv.FormatInt(seconds*ticksPerSecond, 10)
}

// recordOf returns a copy of the migration record of sess's item and device
// (ok false without one).
func recordOf(h *harness, sess *playSession) (migration, bool) {
	h.srv.migrationMu.Lock()
	defer h.srv.migrationMu.Unlock()
	rec := h.srv.migrations[migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID)]
	if rec == nil {
		return migration{}, false
	}
	return *rec, true
}

func forgetMigrations(h *harness) {
	h.srv.migrationMu.Lock()
	h.srv.migrations = nil
	h.srv.migrationMu.Unlock()
}

func waitMigration(t *testing.T, h *harness, sess *playSession, ok func(*migration) bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		h.srv.migrationMu.Lock()
		rec := h.srv.migrations[migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID)]
		done := rec != nil && ok(rec)
		h.srv.migrationMu.Unlock()
		if done {
			return
		}
	}
	t.Fatal("migration did not reach the expected state")
}

func ready(rec *migration) bool    { return rec.next != nil }
func prepared(rec *migration) bool { return !rec.preparing }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// The release an HLS client plays breaks: the bridge prepares the next one,
// fails the old stream's segments once it is ready, and the client's next
// PlaybackInfo (jellyfin-web's changeStream) gets it under a new play
// session, at the same position, with the viewer's audio language.
func TestReleaseSwitchDuringHLSPlayback(t *testing.T) {
	const client = "Jellyfin Web"
	f := newMigrationFixture(t, client)
	h := f.h
	pl := f.play(t, client, 1800)
	info, item, tok := pl.info, pl.item, pl.tok
	src := info.MediaSources[0]
	if code := pl.segment(0); code != http.StatusOK {
		t.Fatalf("healthy segment = %d", code)
	}
	f.report(tok, client, "progress", map[string]any{"ItemId": item, "PlaySessionId": info.PlaySessionID, "MediaSourceId": src.ID, "PositionTicks": int64(1800) * ticksPerSecond, "AudioStreamIndex": 1, "SubtitleStreamIndex": 3})

	// The release breaks. Until the replacement is ready the old stream
	// keeps going (it may still have data); then its segments fail.
	f.breakRelease("/webdav/bad.mkv")
	var code int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if code = pl.segment(1); code == http.StatusServiceUnavailable {
			break
		}
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("segment after the replacement got ready = %d, want 503", code)
	}

	// jellyfin-web asks again for the same source with its position and
	// tracks, without stream copy.
	again := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo?StartTimeTicks="+fmtTicks(1830)+"&AudioStreamIndex=1&SubtitleStreamIndex=3&MediaSourceId="+src.ID, tok, client,
		map[string]any{"MediaSourceId": src.ID, "StartTimeTicks": int64(1830) * ticksPerSecond, "AudioStreamIndex": 1, "SubtitleStreamIndex": 3, "EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false}))
	if again.PlaySessionID == info.PlaySessionID || len(again.MediaSources) != 1 || again.MediaSources[0].ID != src.ID {
		t.Fatalf("after the failure: session %q (was %q), sources %+v", again.PlaySessionID, info.PlaySessionID, again.MediaSources)
	}
	next := again.MediaSources[0]
	// eng was audio 1 on the old release and is audio 2 on the new one; the
	// forced German subtitle is 4 there.
	if !strings.Contains(next.TranscodingURL, "AudioStreamIndex=2") || !strings.Contains(next.TranscodingURL, "SubtitleStreamIndex=4") || !strings.Contains(next.TranscodingURL, "StartTimeTicks="+fmtTicks(1830)) {
		t.Fatalf("replacement URL = %q", next.TranscodingURL)
	}
	if rec := h.doWithClient(http.MethodGet, next.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("replacement master = %d", rec.Code)
	}
	// jellyfin-web stops the old session's encodings before and after
	// starting the new URL; that must not touch the new stream.
	h.doWithClient(http.MethodDelete, "/Videos/ActiveEncodings?deviceId=dev-"+url.QueryEscape(client)+"&PlaySessionId="+info.PlaySessionID, tok, client, nil)
	// The old session's failure report is not a failed stream copy.
	f.report(tok, client, "stopped", map[string]any{"ItemId": item, "PlaySessionId": info.PlaySessionID, "MediaSourceId": src.ID, "PositionTicks": int64(1830) * ticksPerSecond, "Failed": true})

	eventually(t, "the old HLS session was not stopped", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.stopped) > 0
	})
	f.mu.Lock()
	started, stopped, resolves := append([]string(nil), f.started...), append([]string(nil), f.stopped...), append([]map[string]any(nil), f.resolves...)
	f.mu.Unlock()
	if len(started) != 2 || started[0] != "/webdav/bad.mkv|1" || started[1] != "/webdav/good.mkv|2" {
		t.Fatalf("HLS starts = %v", started)
	}
	if stopped[0] != "bad1" || slicesContains(stopped, "good2") {
		t.Fatalf("HLS stops = %v, want the old session stopped and the new one kept", stopped)
	}
	if len(resolves) != 1 || resolves[0]["releaseTrial"] != true {
		t.Fatalf("resolves = %v, want one trial of the next release (the broken one skipped)", resolves)
	}
	cs, ok := h.srv.plays.get(again.PlaySessionID)
	if !ok {
		t.Fatal("the replacement's play session is gone")
	}
	if _, failed := h.srv.copyFailures.Load(cs.ProfileID + "|" + cs.DeviceID + "|" + item); failed {
		t.Fatal("the injected failure counted as a failed stream copy")
	}
	// The prequeue stays the session's, so a later switch adopts into it
	// too. mediastorm dropped it for the failed path: the adoption finds
	// nothing, and nothing breaks.
	if cs.prequeueID != "pq1" {
		t.Fatalf("replacement prequeue = %q", cs.prequeueID)
	}
	eventually(t, "the switch was not offered to the prequeue", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.adopted) == 1 && f.adopted[0]["prequeueID"] == "pq1" && f.adopted[0]["streamPath"] == "/webdav/good.mkv"
	})
	// Playing again searches anew; mediastorm marked the release bad.
	h.srv.plays.remove(again.PlaySessionID)
	forgetMigrations(h)
	fresh := pl.playbackInfo(t, map[string]any{})
	if path := streamPathOf(h, fresh.PlaySessionID); path != "/webdav/good.mkv" {
		t.Fatalf("playing again plays %q", path)
	}
}

func streamPathOf(h *harness, playSessionID string) string {
	sess, ok := h.srv.plays.get(playSessionID)
	if !ok {
		return ""
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.status == nil {
		return ""
	}
	return sess.status.StreamPath
}

func slicesContains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// Without a replacement nothing fails: a release whose alternatives run
// another length (another cut) keeps playing, paused viewers are never
// interrupted, and a release the user picked is never switched.
func TestReleaseSwitchOnlyWithAMatchingReplacement(t *testing.T) {
	const client = "Jellyfin Web"
	f := newMigrationFixture(t, client)
	f.goodDur = 6600 // the extended cut
	h := f.h
	pl := f.play(t, client, 600)
	f.breakRelease("/webdav/bad.mkv")
	h.srv.checkSourceTrouble(pl.sess, "")
	waitMigration(t, h, pl.sess, prepared)
	if code := pl.segment(1); code != http.StatusOK {
		t.Fatalf("segment without a replacement = %d, want the old stream untouched", code)
	}
	if again := pl.playbackInfo(t, map[string]any{}); again.PlaySessionID != pl.info.PlaySessionID {
		t.Fatal("PlaybackInfo handed out a release of another length")
	}

	// A ready replacement waits while the viewer is paused.
	f.mu.Lock()
	f.goodDur = 5410
	f.mu.Unlock()
	forgetMigrations(h)
	pl.progress(600, true)
	h.srv.checkSourceTrouble(pl.sess, "")
	waitMigration(t, h, pl.sess, ready)
	if code := pl.segment(2); code != http.StatusOK {
		t.Fatalf("segment while paused = %d", code)
	}
	pl.progress(600, false)
	if code := pl.segment(3); code != http.StatusServiceUnavailable {
		t.Fatalf("segment after resuming = %d, want 503", code)
	}

	// Pinned releases, Live TV, recordings and library files stay.
	sess := pl.sess
	for name, s := range map[string]*playSession{
		"pinned":    {ReleaseKey: "k", Ref: itemRef{Kind: refMovie}, status: sess.status, owner: sess.owner},
		"live":      {Live: true, Ref: itemRef{Kind: refMovie}, status: sess.status, owner: sess.owner},
		"recording": {Ref: itemRef{Kind: refRecording}, status: sess.status, owner: sess.owner},
		"library":   {Ref: itemRef{Kind: refMovie}, status: &playback.PrequeueStatusResponse{Status: playback.PrequeueStatusReady, StreamPath: "localmedia:42"}, owner: sess.owner},
	} {
		if h.srv.migratable(s) {
			t.Errorf("%s: switchable", name)
		}
	}
	if !h.srv.migratable(sess) {
		t.Error("the automatic version is not switchable")
	}
}

// Only clients that answer a failed stream with a new PlaybackInfo get it
// failed, and one that does not ask within migrationInjectLimit gets its old
// stream back; a restart still gets the replacement.
func TestCutoverOnlyForClientsThatAskAgain(t *testing.T) {
	broken := func(client string) (*migrationFixture, *playing) {
		f := newMigrationFixture(t, client)
		pl := f.play(t, client, 600)
		f.breakRelease("/webdav/bad.mkv")
		f.h.srv.checkSourceTrouble(pl.sess, "")
		waitMigration(t, f.h, pl.sess, ready)
		return f, pl
	}
	for client, want := range map[string]bool{"Jellyfin Web": true, "Jellyfin Android TV": true, "Findroid": false, "Swiftfin iOS": false} {
		f, pl := broken(client)
		if got := f.h.srv.cutoverReady(pl.sess); got != want {
			t.Errorf("%s: stream failed = %v, want %v", client, got, want)
		}
	}

	f, pl := broken("Jellyfin Web")
	h := f.h
	if !h.srv.cutoverReady(pl.sess) {
		t.Fatal("the stream was not failed")
	}
	h.srv.migrationMu.Lock()
	h.srv.migrations[migrationKey(pl.sess.ProfileID, pl.sess.DeviceID, pl.sess.ItemID)].injectedAt = time.Now().Add(-2 * migrationInjectLimit)
	h.srv.migrationMu.Unlock()
	if h.srv.cutoverReady(pl.sess) || h.srv.cutoverReady(pl.sess) {
		t.Fatal("the stream still fails although the client never asked for the replacement")
	}
	if code := pl.segment(4); code != http.StatusOK {
		t.Fatalf("segment after giving up = %d, want the old stream", code)
	}
	if again := pl.playbackInfo(t, map[string]any{}); again.PlaySessionID == pl.info.PlaySessionID || streamPathOf(h, again.PlaySessionID) != "/webdav/good.mkv" {
		t.Fatal("a restart did not get the replacement")
	}
}

// A direct-playing client (Android TV) has its stream cut once the
// replacement is ready; its stop report for the old session comes before it
// asks PlaybackInfo again, and the switch survives that.
func TestReleaseSwitchDuringDirectPlay(t *testing.T) {
	saved := directWatchInterval
	directWatchInterval = 50 * time.Millisecond
	t.Cleanup(func() { directWatchInterval = saved })
	const client = "Android TV"
	f := newMigrationFixture(t, client)
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)
	info := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{}))
	src := info.MediaSources[0]
	if !src.SupportsDirectPlay {
		t.Fatal("no direct play")
	}
	f.report(tok, client, "progress", map[string]any{"ItemId": item, "PlaySessionId": info.PlaySessionID, "MediaSourceId": src.ID, "PositionTicks": int64(900) * ticksPerSecond, "AudioStreamIndex": 2})

	streamDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/Videos/"+item+"/stream?static=true&mediaSourceId="+src.ID, nil)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		streamDone <- rec.Code
	}()
	var streamCtx context.Context
	select {
	case streamCtx = <-f.streamCtx:
	case <-time.After(2 * time.Second):
		t.Fatal("the direct stream did not start")
	}
	f.breakRelease("/webdav/bad.mkv")
	select {
	case <-streamCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the direct stream was not cut once the replacement was ready")
	}
	<-streamDone
	// A reconnect of the old stream fails too.
	req := httptest.NewRequest(http.MethodGet, "/Videos/"+item+"/stream?static=true&mediaSourceId="+src.ID, nil)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("old stream after the cut = %d", rec.Code)
	}

	f.report(tok, client, "stopped", map[string]any{"ItemId": item, "PlaySessionId": info.PlaySessionID, "MediaSourceId": src.ID, "PositionTicks": int64(905) * ticksPerSecond, "Failed": true})
	again := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client,
		map[string]any{"MediaSourceId": src.ID, "StartTimeTicks": int64(905) * ticksPerSecond, "AudioStreamIndex": 2, "EnableDirectPlay": false}))
	if again.PlaySessionID == info.PlaySessionID || again.MediaSources[0].ID != src.ID {
		t.Fatalf("after the cut: %+v", again)
	}
	sess, ok := h.srv.plays.get(again.PlaySessionID)
	if !ok || streamPathOf(h, again.PlaySessionID) != "/webdav/good.mkv" {
		t.Fatal("the retry did not get the replacement")
	}
	// German was audio 2 on the old release and is audio 1 on the new one.
	if u := again.MediaSources[0].TranscodingURL; !strings.Contains(u, "AudioStreamIndex=1") {
		t.Fatalf("replacement URL = %q", u)
	}
	if _, failed := h.srv.copyFailures.Load(sess.ProfileID + "|" + sess.DeviceID + "|" + item); failed {
		t.Fatal("the cut counted as a failed stream copy")
	}
}

// After a source broke for good, a retrying client waits for the
// replacement still being prepared, but no longer than it waits for an
// answer: Android TV gives up after about 10 s.
func TestHandoverWaitsForAReplacementInTheClientsTime(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	gate := make(chan struct{})
	f.resolveGate = gate
	pl := f.play(t, "Jellyfin Web", 600)
	f.breakRelease("/webdav/bad.mkv")
	f.h.srv.checkSourceTrouble(pl.sess, "")
	answered := make(chan dto.PlaybackInfoResponse, 1)
	go func() { answered <- pl.playbackInfo(t, map[string]any{"StartTimeTicks": int64(600) * ticksPerSecond}) }()
	time.Sleep(200 * time.Millisecond)
	select {
	case <-answered:
		t.Fatal("PlaybackInfo handed out the broken release instead of waiting")
	default:
	}
	close(gate)
	var again dto.PlaybackInfoResponse
	select {
	case again = <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("PlaybackInfo did not answer after the replacement got ready")
	}
	if again.PlaySessionID == pl.info.PlaySessionID || streamPathOf(f.h, again.PlaySessionID) != "/webdav/good.mkv" {
		t.Fatal("the waiting PlaybackInfo did not get the replacement")
	}

	// Android TV: the wait and the PlaybackInfo together stay under its
	// timeout; the replacement follows with its retry.
	tv := newMigrationFixture(t, "Android TV")
	tvGate := make(chan struct{})
	t.Cleanup(func() { close(tvGate) })
	tv.resolveGate = tvGate
	tpl := tv.play(t, "Android TV", 600)
	tv.breakRelease("/webdav/bad.mkv")
	tv.h.srv.checkSourceTrouble(tpl.sess, "")
	start := time.Now()
	tpl.playbackInfo(t, map[string]any{"StartTimeTicks": int64(600) * ticksPerSecond})
	if took := time.Since(start); took > 9*time.Second {
		t.Fatalf("PlaybackInfo took %v; Android TV gives up after about 10 s", took)
	}
}

// A stall that passed does not fail a stream that plays again; one still
// going on does. Slow source reads right after FFmpeg (re)started do not
// count.
func TestPassedStallDoesNotCutOver(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	pl := f.play(t, "Jellyfin Web", 600)
	f.setHealth(SourceHealth{SourceBlockedFor: 25 * time.Second})

	// Just started: a slow first read is expected.
	pl.sess.mu.Lock()
	for id := range pl.sess.hlsCreated {
		pl.sess.hlsCreated[id] = time.Now()
	}
	pl.sess.mu.Unlock()
	pl.segment(1)
	if _, ok := recordOf(h, pl.sess); ok {
		t.Fatal("a slow read right after the start counted as a stall")
	}
	pl.settle()
	// A seek restarts FFmpeg there: the same.
	pl.segment(400)
	if _, ok := recordOf(h, pl.sess); ok {
		t.Fatal("a slow read right after a seek counted as a stall")
	}
	pl.settle()

	pl.segment(401) // the source stalls; the segment still comes in time
	waitMigration(t, h, pl.sess, ready)
	f.setHealth(SourceHealth{}) // the source recovered
	if code := pl.segment(402); code != http.StatusOK {
		t.Fatalf("segment after the stall passed = %d, want the stream untouched", code)
	}
	if again := pl.playbackInfo(t, map[string]any{}); again.PlaySessionID != pl.info.PlaySessionID {
		t.Fatal("a passed stall switched the release on the next PlaybackInfo")
	}
	f.setHealth(SourceHealth{SourceBlockedFor: 25 * time.Second}) // stalled again
	if code := pl.segment(403); code != http.StatusServiceUnavailable {
		t.Fatalf("segment while the source is still stalled = %d, want 503", code)
	}
	// Once failed, the stream keeps failing until the client asks again.
	f.setHealth(SourceHealth{})
	if code := pl.segment(404); code != http.StatusServiceUnavailable {
		t.Fatalf("segment after the cut = %d, want 503", code)
	}
}

// A ready replacement for a stall the bridge has not acted on is not handed
// to a PlaybackInfo the playing client sends for another reason (an audio or
// subtitle switch, a seek, another tab on the same device): that would stop
// the old stream, even while paused. Once the bridge failed the stream, the
// client's retry gets it.
func TestReplacementNotHandedToAnUnrelatedPlaybackInfo(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	pl := f.play(t, "Jellyfin Web", 600)
	pl.settle()
	f.setHealth(SourceHealth{SourceBlockedFor: 25 * time.Second})
	pl.segment(401) // the source stalls; a replacement is prepared
	waitMigration(t, h, pl.sess, ready)

	pl.progress(610, true) // the viewer pauses and switches the audio track
	if again := pl.playbackInfo(t, map[string]any{}); again.PlaySessionID != pl.info.PlaySessionID {
		t.Fatal("a track switch while playing took the replacement")
	}
	pl.progress(610, false)
	if code := pl.segment(402); code != http.StatusServiceUnavailable {
		t.Fatalf("segment while the source is still stalled = %d, want 503", code)
	}
	if again := pl.playbackInfo(t, map[string]any{}); again.PlaySessionID == pl.info.PlaySessionID || streamPathOf(h, again.PlaySessionID) != "/webdav/good.mkv" {
		t.Fatal("the retry after the failed stream did not get the replacement")
	}
}

// What mediastorm's HLS session reports about its source: a source that is
// gone or unplayable is terminal, a stall is not, segments past the end of
// a finished output and a single timeout are nothing.
func TestHLSSourceHealthSignals(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	pl := f.play(t, "Jellyfin Web", 600)
	now := time.Now()
	for _, tc := range []struct {
		name     string
		health   SourceHealth
		trouble  bool
		terminal bool
	}{
		{"healthy", SourceHealth{}, false, false},
		{"content failure", SourceHealth{ContentFailure: "article_not_found"}, true, true},
		{"gone upstream", SourceHealth{UpstreamStatus: http.StatusNotFound}, true, true},
		{"unplayable", SourceHealth{FatalError: "invalid data"}, true, true},
		{"recoveries used up", SourceHealth{RecoveryExhausted: true}, true, true},
		{"blocked read", SourceHealth{SourceBlockedFor: 21 * time.Second}, true, false},
		{"short wait", SourceHealth{SourceBlockedFor: 5 * time.Second}, false, false},
		{"one timeout", SourceHealth{SegmentTimeouts: 1, LastSegmentTimeout: now}, false, false},
		{"two timeouts", SourceHealth{SegmentTimeouts: 2, LastSegmentTimeout: now, PreviousSegmentTimeout: now.Add(-20 * time.Second)}, true, false},
		{"old timeouts", SourceHealth{SegmentTimeouts: 2, LastSegmentTimeout: now.Add(-2 * time.Minute), PreviousSegmentTimeout: now.Add(-3 * time.Minute)}, false, false},
		{"past the end", SourceHealth{Completed: true, SegmentTimeouts: 2, LastSegmentTimeout: now, PreviousSegmentTimeout: now}, false, false},
	} {
		forgetMigrations(h)
		f.setHealth(tc.health)
		h.srv.checkSourceTrouble(pl.sess, pl.sess.currentHLS)
		rec, ok := recordOf(h, pl.sess)
		if ok != tc.trouble || rec.terminal != tc.terminal {
			t.Errorf("%s: trouble=%v terminal=%v, want %v %v", tc.name, ok, rec.terminal, tc.trouble, tc.terminal)
		}
	}
}

// The stream tracker's recommendation for a direct stream: a failed source
// is terminal, a slow one a stall.
func TestStreamTrackerRecommendation(t *testing.T) {
	f := newMigrationFixture(t, "Android TV")
	h := f.h
	pl := f.play(t, "Android TV", 600)
	for _, tc := range []struct {
		says     string
		trouble  bool
		terminal bool
	}{
		{"", false, false},
		{"backend-source-failure", true, true},
		{"backend-provider-unavailable", true, true},
		{"backend-low-throughput", true, false},
	} {
		forgetMigrations(h)
		f.mu.Lock()
		f.trackerSays = tc.says
		f.mu.Unlock()
		h.srv.askTracker(pl.sess, pl.sess.status, 600, false, true)
		rec, ok := recordOf(h, pl.sess)
		if ok != tc.trouble || rec.terminal != tc.terminal {
			t.Errorf("%q: trouble=%v terminal=%v", tc.says, ok, rec.terminal)
		}
		if ok {
			waitMigration(t, h, pl.sess, prepared)
		}
	}
	f.mu.Lock()
	last := f.tracker[len(f.tracker)-1]
	f.mu.Unlock()
	if last.MediaType != "movie" || last.SourcePath != "/webdav/bad.mkv" || !last.IsBuffering {
		t.Fatalf("tracker asked with %+v", last)
	}
}

// Only a client that reports while (and only while) it plays has its
// silence taken for buffering.
func TestDirectStreamSilenceMeansBufferingOnlyForAndroidTV(t *testing.T) {
	saved := directWatchInterval
	directWatchInterval = 20 * time.Millisecond
	t.Cleanup(func() { directWatchInterval = saved })
	for client, want := range map[string]bool{"Android TV": true, "Findroid": false} {
		f := newMigrationFixture(t, client)
		pl := f.play(t, client, 600)
		pl.sess.mu.Lock()
		pl.sess.state.At = time.Now().Add(-time.Minute) // last report a minute ago
		pl.sess.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		f.h.srv.watchDirectStream(ctx, pl.sess, pl.sess.status)
		cancel()
		f.mu.Lock()
		asked := len(f.tracker) > 0 && f.tracker[len(f.tracker)-1].IsBuffering
		f.mu.Unlock()
		if asked != want {
			t.Errorf("%s: buffering assumed = %v, want %v", client, asked, want)
		}
	}
}

// A progressive direct stream is often one long request: progress reports
// still reach the stream tracker long after it started, and stop doing so
// a while after it ended.
func TestLongDirectStreamStillAsksTheTracker(t *testing.T) {
	const client = "Findroid"
	f := newMigrationFixture(t, client)
	pl := f.play(t, client, 600)
	asked := func(position int64) bool {
		f.mu.Lock()
		before := len(f.tracker)
		f.mu.Unlock()
		pl.progress(position, false)
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.tracker) > before
	}
	backdate := func() {
		pl.sess.mu.Lock()
		pl.sess.directAt = time.Now().Add(-2 * playingReportWindow)
		pl.sess.mu.Unlock()
	}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := pl.sess.trackDirectStream(cancel)
	backdate()
	if !asked(610) {
		t.Fatal("a direct stream running for minutes did not reach the tracker")
	}
	done()
	backdate()
	if asked(620) {
		t.Fatal("reports long after the direct stream ended reached the tracker")
	}
}

// Segment stalls: one slow segment is not trouble, two are; the first
// segments after a start or a seek do not count.
func TestSegmentStallsStartAPreparation(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	tok := webLogin(t, h, "Jellyfin Web")
	item := movieID(t, h, tok)
	info := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, "Jellyfin Web", map[string]any{}))
	sess, _ := h.srv.plays.get(info.PlaySessionID)
	sess.mu.Lock()
	sess.hlsCreated = map[string]time.Time{"h1": time.Now().Add(-time.Minute)}
	sess.mu.Unlock()
	pending := func() bool {
		_, ok := recordOf(h, sess)
		return ok
	}
	dropped := false
	segment := func(file string, status int, wait time.Duration) {
		h.srv.segmentRequested(sess, file)
		h.srv.noteSegmentResult(sess, "h1", file, status, wait, dropped)
	}
	// Requests the client dropped quickly (a small seek, an aborted
	// prefetch) get an error from mediastorm: not a stall.
	dropped = true
	segment("segment8.ts", http.StatusNotFound, time.Second)
	segment("segment9.ts", http.StatusNotFound, time.Second)
	dropped = false
	if pending() {
		t.Fatal("requests the client dropped counted as stalls")
	}
	segment("segment10.ts", http.StatusOK, time.Second)
	segment("segment11.ts", http.StatusOK, 12*time.Second)
	if pending() {
		t.Fatal("one slow segment started a switch")
	}
	// A seek: FFmpeg restarts, slow segments there are expected.
	segment("segment400.ts", http.StatusNotFound, 30*time.Second)
	if pending() {
		t.Fatal("a slow segment after a seek counted")
	}
	sess.mu.Lock()
	sess.seekAt = time.Now().Add(-time.Minute)
	sess.mu.Unlock()
	segment("segment401.ts", http.StatusNotFound, 30*time.Second)
	if !pending() {
		t.Fatal("two stalled segments did not start a switch")
	}
	// A request the client dropped early says nothing.
	sess.mu.Lock()
	healthy := sess.healthyAt
	sess.mu.Unlock()
	segment("segment402.ts", 0, time.Second)
	sess.mu.Lock()
	unchanged := sess.healthyAt.Equal(healthy)
	sess.mu.Unlock()
	if !unchanged {
		t.Fatal("a dropped request counted as a segment served in time")
	}
	if n, ok := segmentNumber("segment12.m4s"); !ok || n != 12 {
		t.Fatal("segmentNumber")
	}
	if _, ok := segmentNumber("init.mp4"); ok {
		t.Fatal("segmentNumber init")
	}
}

// A second play session of the item on the device (another browser tab, a
// stale session) must not take the replacement from the one playing.
func TestTroubleOfAnotherSessionKeepsTheReplacement(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	pl := f.play(t, "Jellyfin Web", 600)
	sess := pl.sess
	f.breakRelease("/webdav/bad.mkv")
	h.srv.checkSourceTrouble(sess, "")
	waitMigration(t, h, sess, ready)

	other := &playSession{ID: "other", ItemID: sess.ItemID, ProfileID: sess.ProfileID, DeviceID: sess.DeviceID, Ref: sess.Ref, status: sess.status, owner: sess.owner,
		hls: map[string]string{}, hlsFiles: map[string]string{}, hlsOwners: map[string]bool{}}
	h.srv.plays.add(other)
	other.recordState(playbackReport{PositionTicks: int64Ptr(100 * ticksPerSecond)})
	h.srv.noteSourceTrouble(other, "segments stalled", false)
	if rec, _ := recordOf(h, sess); rec.sess != sess || rec.next == nil {
		t.Fatal("another session took the ready replacement from the one playing")
	}

	// The first session went away: the other one, playing the same broken
	// release, takes over with the replacement.
	h.srv.plays.remove(sess.ID)
	h.srv.noteSourceTrouble(other, "source failure", true)
	if rec, _ := recordOf(h, sess); rec.sess != other || rec.next == nil {
		t.Fatalf("takeover: sess=%v next=%v", rec.sess == other, rec.next != nil)
	}
}

// Two PlaybackInfo at once after the failure get the same replacement; none
// gets the old session that is being stopped.
func TestConcurrentPlaybackInfoGetsTheReplacement(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	pl := f.play(t, "Jellyfin Web", 600)
	f.breakRelease("/webdav/bad.mkv")
	h.srv.checkSourceTrouble(pl.sess, "")
	waitMigration(t, h, pl.sess, ready)
	var wg sync.WaitGroup
	answers := make([]dto.PlaybackInfoResponse, 3)
	for i := range answers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			answers[i] = pl.playbackInfo(t, map[string]any{"AudioStreamIndex": 1, "StartTimeTicks": int64(600) * ticksPerSecond})
		}(i)
	}
	wg.Wait()
	for _, a := range answers {
		if a.PlaySessionID == pl.info.PlaySessionID || a.PlaySessionID != answers[0].PlaySessionID {
			t.Fatalf("sessions %q %q %q (old %q)", answers[0].PlaySessionID, answers[1].PlaySessionID, answers[2].PlaySessionID, pl.info.PlaySessionID)
		}
		if !strings.Contains(a.MediaSources[0].TranscodingURL, "AudioStreamIndex=2") {
			t.Fatalf("a duplicate got the old release's track index: %q", a.MediaSources[0].TranscodingURL)
		}
	}
	if rec, _ := recordOf(h, pl.sess); rec.switches != 1 {
		t.Fatalf("switches = %d", rec.switches)
	}
}

// A preparation that found nothing is retried after a while; switches are
// limited per item and device and remembered past the record's quiet
// expiry; stalls right after a switch wait for the cooldown.
func TestSwitchRetriesAndLimits(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	f.goodDur = 6600
	h := f.h
	pl := f.play(t, "Jellyfin Web", 600)
	sess := pl.sess
	key := migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID)
	resolves := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.resolves)
	}
	h.srv.noteSourceTrouble(sess, "source failure", true)
	waitMigration(t, h, sess, prepared)
	if rec, _ := recordOf(h, sess); !rec.exhausted {
		t.Fatal("no replacement, yet not exhausted")
	}
	before := resolves()
	h.srv.noteSourceTrouble(sess, "source failure", true)
	if rec, _ := recordOf(h, sess); rec.preparing || resolves() != before {
		t.Fatal("an exhausted search ran again right away")
	}
	// Later, a release that plays turned up.
	f.mu.Lock()
	f.goodDur = 5400
	f.mu.Unlock()
	h.srv.migrationMu.Lock()
	h.srv.migrations[key].exhaustedAt = time.Now().Add(-3 * time.Minute)
	h.srv.migrations[key].names = nil
	h.srv.migrationMu.Unlock()
	h.srv.noteSourceTrouble(sess, "source failure", true)
	waitMigration(t, h, sess, ready)

	// The limit.
	h.srv.migrationMu.Lock()
	rec := h.srv.migrations[key]
	rec.next, rec.switches, rec.lastSwitch = nil, maxMigrationSwitches, time.Now().Add(-time.Hour)
	h.srv.migrationMu.Unlock()
	h.srv.noteSourceTrouble(sess, "source failure", true)
	if rec, _ := recordOf(h, sess); rec.preparing || rec.next != nil {
		t.Fatal("switched past the limit")
	}

	// The count outlives a quiet record.
	h.srv.migrationMu.Lock()
	rec.switches, rec.lastSwitch, rec.at = 1, time.Now().Add(-5*time.Minute), time.Now().Add(-4*time.Minute)
	h.srv.migrationLocked("other")
	_, kept := h.srv.migrations[key]
	h.srv.migrationMu.Unlock()
	if !kept {
		t.Fatal("the switch count was forgotten with the quiet record")
	}

	// The cooldown after a switch holds back stalls, not a broken source.
	h.srv.migrationMu.Lock()
	rec.lastSwitch, rec.terminal, rec.exhausted, rec.next = time.Now(), false, false, nil
	h.srv.migrationMu.Unlock()
	h.srv.noteSourceTrouble(sess, "segments stalled", false)
	if rec, _ := recordOf(h, sess); rec.preparing {
		t.Fatal("a stall right after a switch prepared the next one")
	}
	h.srv.noteSourceTrouble(sess, "source failure", true)
	if rec, _ := recordOf(h, sess); !rec.preparing && rec.next == nil {
		t.Fatal("a broken source right after a switch was not acted on")
	}
}

// Conditions at the switch itself: not in the last minute, only for the
// version that broke, not in a SyncPlay group, not to a replacement that
// broke meanwhile.
func TestSwitchConditions(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	pl := f.play(t, "Jellyfin Web", 600)
	sess, p := pl.sess, pl.sess.owner
	f.breakRelease("/webdav/bad.mkv")
	h.srv.checkSourceTrouble(sess, "")
	waitMigration(t, h, sess, ready)
	handover := func(presetID string, at int64) *playSession {
		req := &playbackInfoRequest{StartTimeTicks: int64Ptr(at * ticksPerSecond)}
		got, _ := h.srv.migrateOnPlaybackInfo(context.Background(), p, sess.ItemID, sess.Ref, sess.MediaSourceID, presetID, req)
		return got
	}

	pl.progress(5380, false)
	if h.srv.cutoverReady(sess) {
		t.Error("the stream was failed 20 s before the end")
	}
	if handover("", 5380) != nil {
		t.Error("switched 20 s before the end")
	}
	pl.progress(600, false)
	if handover("some-preset", 600) != nil {
		t.Error("another version got the replacement")
	}

	sp := h.srv.syncPlayState()
	sp.mu.Lock()
	sp.members[memberKey(p)] = &syncMember{p: p}
	sp.mu.Unlock()
	if h.srv.cutoverReady(sess) || handover("", 600) != nil {
		t.Error("switched a member of a SyncPlay group")
	}
	sp.mu.Lock()
	delete(sp.members, memberKey(p))
	sp.mu.Unlock()

	f.mu.Lock()
	f.broken["/webdav/good.mkv"] = "missing-articles"
	f.mu.Unlock()
	if handover("", 600) != nil {
		t.Error("handed out a replacement that broke meanwhile")
	}
	if rec, _ := recordOf(h, sess); rec.next != nil || !slicesContains(rec.paths, "/webdav/good.mkv") {
		t.Error("the broken replacement was kept")
	}
}

func TestMapTrack(t *testing.T) {
	from := []trackDesc{
		{index: 1, lang: "eng", codec: "truehd", channels: 8},
		{index: 2, lang: "eng", codec: "ac3", channels: 2, commentary: true},
		{index: 3, lang: "ger", codec: "ac3", channels: 6},
		{index: 4, lang: "jpn"},
	}
	to := []trackDesc{
		{index: 1, lang: "ger", codec: "eac3", channels: 6},
		{index: 2, lang: "eng", codec: "aac", channels: 2, commentary: true},
		{index: 3, lang: "eng", codec: "eac3", channels: 6},
		{index: 4, lang: "eng", codec: "aac", channels: 2},
	}
	for _, tc := range []struct {
		idx  int
		want int
		ok   bool
	}{
		{1, 3, true},  // eng 7.1 -> eng 5.1, not the stereo or the commentary
		{2, 2, true},  // the commentary stays the commentary
		{3, 1, true},  // ger
		{4, 0, false}, // no Japanese: the new release's default
		{9, 0, false}, // unknown index
		{-1, -1, true},
	} {
		if got, ok := mapTrack(from, to, tc.idx); got != tc.want || ok != tc.ok {
			t.Errorf("mapTrack(%d) = %d,%t want %d,%t", tc.idx, got, ok, tc.want, tc.ok)
		}
	}
	subsFrom := []trackDesc{{index: 5, lang: "ger", forced: true}, {index: 6, lang: "eng", bitmap: true}}
	subsTo := []trackDesc{{index: 3, lang: "ger"}, {index: 4, lang: "ger", forced: true}, {index: 7, lang: "eng"}, {index: 8, lang: "eng", bitmap: true}}
	if got, _ := mapTrack(subsFrom, subsTo, 5); got != 4 {
		t.Errorf("forced subtitle -> %d", got)
	}
	if got, _ := mapTrack(subsFrom, subsTo, 6); got != 8 {
		t.Errorf("bitmap subtitle -> %d", got)
	}
	if !durationMatches(5400, 5460) || durationMatches(5400, 6600) || !durationMatches(0, 10) || durationMatches(5400, 0) {
		t.Error("durationMatches")
	}
}

// With video transcoding disabled, the replacement must be copyable for the
// device, also when the play session has no caps of its own (a
// PlaybackInfo without a device profile): the device's last declared caps
// apply.
func TestReplacementCopyableForTheDevice(t *testing.T) {
	f := newMigrationFixture(t, "Jellyfin Web")
	h := f.h
	h.srv.deps.Handlers.IndexerSearch = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []map[string]any{
			{"title": "Movie.2024.1080p.WEB-DL-BAD", "guid": "bad", "sizeBytes": int64(8) << 30, "serviceType": "usenet"},
			{"title": "Movie.2024.1080p.BluRay.x265-HEVC", "guid": "hevc", "sizeBytes": int64(10) << 30, "serviceType": "usenet"},
		})
	}
	pl := f.play(t, "Jellyfin Web", 600)
	pl.sess.mu.Lock()
	pl.sess.caps = nil
	owner := pl.sess.owner
	pl.sess.mu.Unlock()
	h.srv.autoPicks.mu.Lock()
	if h.srv.autoPicks.device == nil {
		h.srv.autoPicks.device = map[string]*hlsClientCaps{}
	}
	h.srv.autoPicks.device[deviceKey(owner)] = &hlsClientCaps{TSVideo: []string{"h264"}, FMP4Video: []string{"h264"}}
	h.srv.autoPicks.mu.Unlock()

	// Transcoding allowed: the HEVC release is fine.
	h.srv.noteSourceTrouble(pl.sess, "source failure", true)
	waitMigration(t, h, pl.sess, prepared)
	if rec, _ := recordOf(h, pl.sess); rec.next == nil {
		t.Fatal("no replacement with transcoding allowed")
	}

	forgetMigrations(h)
	h.srv.deps.Settings = func() (config.JellyfinBridgeSettings, error) {
		return config.JellyfinBridgeSettings{DisableVideoTranscoding: config.TranscodingOn}, nil
	}
	h.srv.live.loaded = time.Time{}
	h.srv.noteSourceTrouble(pl.sess, "source failure", true)
	waitMigration(t, h, pl.sess, prepared)
	if rec, _ := recordOf(h, pl.sess); rec.next != nil {
		t.Fatalf("copy only: switched to %q, which the device cannot play without transcoding", rec.nextRel.Title)
	}
}

// jellyfin-web answers any playback error, the segment failure the bridge
// injects for a switch included, by asking again without video copy, then
// without audio copy as well, and gives up once the URL says both. Those
// retries are about the source, not the copy: while a replacement is being
// prepared the release keeps being copied, the replacement is copied too and
// its URL leaves the client all its retries. A copy that then fails on the
// replacement is the client's: its retry transcodes.
func TestReleaseSwitchKeepsStreamCopy(t *testing.T) {
	const client = "Jellyfin Web"
	f := newMigrationFixture(t, client)
	h := f.h
	pl := f.play(t, client, 1800)
	info, item, tok := pl.info, pl.item, pl.tok
	src := info.MediaSources[0]
	if code := pl.segment(0); code != http.StatusOK {
		t.Fatalf("healthy segment = %d", code)
	}
	retry := func(audio int, audioCopy bool) dto.PlaybackInfoResponse {
		t.Helper()
		body := map[string]any{"MediaSourceId": src.ID, "StartTimeTicks": int64(1830) * ticksPerSecond, "AudioStreamIndex": audio, "IsPlayback": true,
			"EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false}
		if !audioCopy {
			body["AllowAudioStreamCopy"] = false
		}
		return decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, body))
	}
	markers := func(u string) bool {
		u = strings.ToLower(u)
		return strings.Contains(u, "allowvideostreamcopy=false") || strings.Contains(u, "allowaudiostreamcopy=false")
	}

	// A replacement is being prepared: the release stays, copied.
	key := migrationKey(pl.sess.ProfileID, pl.sess.DeviceID, pl.sess.ItemID)
	h.srv.migrationMu.Lock()
	h.srv.migrationLocked(key)
	h.srv.migrations[key] = &migration{sess: pl.sess, preparing: true, done: make(chan struct{}), at: time.Now()}
	h.srv.migrationMu.Unlock()
	during := retry(1, false)
	if during.PlaySessionID != info.PlaySessionID || markers(during.MediaSources[0].TranscodingURL) {
		t.Fatalf("retry while preparing: session %q (was %q), URL %q", during.PlaySessionID, info.PlaySessionID, during.MediaSources[0].TranscodingURL)
	}
	forgetMigrations(h)

	// The release breaks and the replacement is ready: its segments fail,
	// and the retry gets the replacement, copied.
	f.breakRelease("/webdav/bad.mkv")
	var code int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if code = pl.segment(1); code == http.StatusServiceUnavailable {
			break
		}
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("segment after the replacement got ready = %d, want 503", code)
	}
	switched := retry(1, false)
	next := switched.MediaSources[0]
	if switched.PlaySessionID == info.PlaySessionID || markers(next.TranscodingURL) {
		t.Fatalf("replacement: session %q, URL %q", switched.PlaySessionID, next.TranscodingURL)
	}
	if rec := h.doWithClient(http.MethodGet, next.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("replacement master = %d", rec.Code)
	}
	f.mu.Lock()
	started, caps := append([]string(nil), f.started...), append([]string(nil), f.startCaps...)
	f.mu.Unlock()
	if len(started) != 2 || started[1] != "/webdav/good.mkv|2" || strings.Contains(caps[1], "noVideoCopy") {
		t.Fatalf("HLS starts %v with caps %q, want the replacement copied", started, caps)
	}

	// Later, the replacement's copy fails on the client: that retry is the
	// copy's, and transcodes.
	h.srv.migrationMu.Lock()
	if rec := h.srv.migrations[key]; rec != nil {
		rec.handover = nil
	}
	h.srv.migrationMu.Unlock()
	fallback := retry(2, true) // the replacement's English track
	if fallback.PlaySessionID != switched.PlaySessionID || !strings.Contains(strings.ToLower(fallback.MediaSources[0].TranscodingURL), "allowvideostreamcopy=false") {
		t.Fatalf("retry on the replacement: session %q (replacement %q), URL %q", fallback.PlaySessionID, switched.PlaySessionID, fallback.MediaSources[0].TranscodingURL)
	}
	if rec := h.doWithClient(http.MethodGet, fallback.MediaSources[0].TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("fallback master = %d", rec.Code)
	}
	f.mu.Lock()
	started, caps = append([]string(nil), f.started...), append([]string(nil), f.startCaps...)
	f.mu.Unlock()
	if len(started) != 3 || started[2] != "/webdav/good.mkv|2" || !strings.Contains(caps[2], `"noVideoCopy":true`) {
		t.Fatalf("HLS starts %v with caps %q, want the replacement transcoded", started, caps)
	}
}

// The source fails while the stream starts (within the start-up grace, so
// no stall counts and nothing is prepared). jellyfin-web retries without
// video copy, then without audio copy, then gives up. The retry switches the
// release instead: the client gets the replacement, copied, and the URL has
// no markers, so the client keeps its retries for it. With no switch left,
// the markers stay and the client can give up.
func TestFailureWhileStartingSwitchesOnRetry(t *testing.T) {
	const client = "Jellyfin Web"
	f := newMigrationFixture(t, client)
	h := f.h
	pl := f.play(t, client, 1800)
	info, item, tok := pl.info, pl.item, pl.tok
	src := info.MediaSources[0]
	var failSegments atomic.Bool
	segment := h.srv.deps.Handlers.HLSSegment
	h.srv.deps.Handlers.HLSSegment = func(w http.ResponseWriter, r *http.Request) {
		if failSegments.Load() {
			http.Error(w, "ffmpeg exited", http.StatusInternalServerError)
			return
		}
		segment(w, r)
	}
	// A seek restarts FFmpeg; its segments fail right away.
	pl.sess.mu.Lock()
	pl.sess.seekAt = time.Now()
	pl.sess.mu.Unlock()
	failSegments.Store(true)
	if code := pl.segment(900); code != http.StatusInternalServerError {
		t.Fatalf("failing segment = %d", code)
	}
	if code := pl.segment(900); code != http.StatusInternalServerError {
		t.Fatalf("failing segment = %d", code)
	}
	if _, ok := recordOf(h, pl.sess); ok {
		t.Fatal("a failure while settling started a preparation by itself")
	}
	markers := func(u string) bool {
		u = strings.ToLower(u)
		return strings.Contains(u, "allowvideostreamcopy=false") || strings.Contains(u, "allowaudiostreamcopy=false")
	}
	retry := func() dto.PlaybackInfoResponse {
		t.Helper()
		return decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{
			"MediaSourceId": src.ID, "StartTimeTicks": int64(1800) * ticksPerSecond, "AudioStreamIndex": 1, "IsPlayback": true,
			"EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false}))
	}
	switched := retry()
	next := switched.MediaSources[0]
	if switched.PlaySessionID == info.PlaySessionID || markers(next.TranscodingURL) {
		t.Fatalf("retry: session %q (was %q), URL %q; want the replacement without markers", switched.PlaySessionID, info.PlaySessionID, next.TranscodingURL)
	}
	failSegments.Store(false)
	if rec := h.doWithClient(http.MethodGet, next.TranscodingURL, "", client, nil); rec.Code != http.StatusFound {
		t.Fatalf("replacement master = %d", rec.Code)
	}
	f.mu.Lock()
	started, caps := append([]string(nil), f.started...), append([]string(nil), f.startCaps...)
	f.mu.Unlock()
	if len(started) != 2 || !strings.HasPrefix(started[1], "/webdav/good.mkv|") || strings.Contains(caps[1], "noVideoCopy") {
		t.Fatalf("HLS starts %v with caps %q, want the replacement copied", started, caps)
	}

	// The replacement fails the same way, but no switch is left: the retry
	// keeps the client's fallback.
	next2, _ := h.srv.plays.get(switched.PlaySessionID)
	h.srv.migrationMu.Lock()
	if rec := h.srv.migrations[migrationKey(next2.ProfileID, next2.DeviceID, next2.ItemID)]; rec != nil {
		rec.switches, rec.handover = maxMigrationSwitches, nil
	}
	h.srv.migrationMu.Unlock()
	failSegments.Store(true)
	location := h.doWithClient(http.MethodGet, next.TranscodingURL, "", client, nil).Header().Get("Location")
	if code := h.doWithClient(http.MethodGet, segmentURL(location, 0, tok), "", client, nil).Code; code != http.StatusInternalServerError {
		t.Fatalf("failing segment = %d", code)
	}
	last := retry()
	if last.PlaySessionID != switched.PlaySessionID || !markers(last.MediaSources[0].TranscodingURL) {
		t.Fatalf("retry without switches left: session %q (replacement %q), URL %q", last.PlaySessionID, switched.PlaySessionID, last.MediaSources[0].TranscodingURL)
	}
}

// A client reporting its stream failed after the bridge saw the source fail
// (here while the stream started) is not held against the copy while a
// switch can still come; a failure the bridge did not see is.
func TestSourceFailureIsNoCopyFailure(t *testing.T) {
	const client = "Jellyfin Web"
	f := newMigrationFixture(t, client)
	h := f.h
	h.srv.deps.StreamPlan = func(string) (StreamPlan, bool) { return StreamPlan{VideoCopied: true}, true }
	stop := func(pl *playing) {
		t.Helper()
		f.report(pl.tok, client, "stopped", map[string]any{"ItemId": pl.item, "PlaySessionId": pl.info.PlaySessionID, "MediaSourceId": pl.info.MediaSources[0].ID,
			"PositionTicks": int64(60) * ticksPerSecond, "Failed": true})
	}
	pl := f.play(t, client, 60)
	h.srv.noteStreamFailure(pl.sess)
	stop(pl)
	if _, failed := h.srv.copyFailures.Load(copyFailureKey(pl.sess.owner, pl.sess)); failed {
		t.Fatal("a source failure was taken for a copy failure")
	}

	pl = f.play(t, client, 60)
	stop(pl)
	if _, failed := h.srv.copyFailures.Load(copyFailureKey(pl.sess.owner, pl.sess)); !failed {
		t.Fatal("a failed copy was not remembered")
	}
}
