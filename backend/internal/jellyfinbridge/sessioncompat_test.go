package jellyfinbridge

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// Capabilities a client reports show in its session, and the DeviceProfile
// it reported is used for a PlaybackInfo that carries none.
func TestSessionCapabilitiesStored(t *testing.T) {
	const client = "Swiftfin"
	f := newOptsFixture(t, hevc4K())
	h := f.h
	tok := webLogin(t, h, client)
	item := movieID(t, h, tok)

	if rec := h.doWithClient(http.MethodPost, "/Sessions/Capabilities?PlayableMediaTypes=Video,Audio&SupportedCommands=Play&SupportedCommands=Seek&SupportsMediaControl=true", tok, client, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("capabilities: %d", rec.Code)
	}
	sessions := decode[[]dto.SessionInfoDto](t, h.doWithClient(http.MethodGet, "/Sessions", tok, client, nil))
	if len(sessions) != 1 || strings.Join(sessions[0].PlayableMediaTypes, ",") != "Video,Audio" || strings.Join(sessions[0].SupportedCommands, ",") != "Play,Seek" || !sessions[0].SupportsMediaControl {
		t.Fatalf("session = %+v", sessions)
	}

	full := map[string]any{"PlayableMediaTypes": []string{"Video"}, "SupportedCommands": []string{}, "DeviceProfile": map[string]any{"MaxStreamingBitrate": 1_000_000}}
	if rec := h.doWithClient(http.MethodPost, "/Sessions/Capabilities/Full", tok, client, full); rec.Code != http.StatusNoContent {
		t.Fatalf("capabilities/full: %d", rec.Code)
	}
	sessions = decode[[]dto.SessionInfoDto](t, h.doWithClient(http.MethodGet, "/Sessions", tok, client, nil))
	if strings.Join(sessions[0].PlayableMediaTypes, ",") != "Video" || len(sessions[0].SupportedCommands) != 0 || sessions[0].SupportsMediaControl {
		t.Fatalf("session after Full = %+v", sessions[0])
	}
	info := decode[dto.PlaybackInfoResponse](t, h.doWithClient(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, client, map[string]any{}))
	if u := info.MediaSources[0].TranscodingURL; !strings.Contains(u, "MaxStreamingBitrate=1000000") || !strings.Contains(u, "ContainerBitrateExceedsLimit") {
		t.Errorf("PlaybackInfo without a profile ignored the reported one: %s", u)
	}
	// Another token (another device) has its own.
	other := webLogin(t, h, "Other")
	sessions = decode[[]dto.SessionInfoDto](t, h.doWithClient(http.MethodGet, "/Sessions", other, "Other", nil))
	if sessions[0].SupportsMediaControl || strings.Join(sessions[0].PlayableMediaTypes, ",") != "Video" {
		t.Errorf("other token's session = %+v", sessions[0])
	}
}

func TestCapabilityStoreBounded(t *testing.T) {
	var c capabilityStore
	for i := 0; i < maxStoredCapabilities+10; i++ {
		c.put(strings.Repeat("x", i+1), &clientCapabilities{})
	}
	if len(c.byDevice) != maxStoredCapabilities {
		t.Fatalf("stored %d", len(c.byDevice))
	}
	if c.get("x") != nil || c.get(strings.Repeat("x", maxStoredCapabilities+10)) == nil {
		t.Error("the oldest entries must go first")
	}
	// An oversized DeviceProfile is not kept; the rest of the report is.
	c.put("big", &clientCapabilities{SupportsMediaControl: true, DeviceProfile: json.RawMessage(`{"Name":"` + strings.Repeat("x", maxStoredDeviceProfile) + `"}`)})
	if caps := c.get("big"); caps == nil || !caps.SupportsMediaControl || caps.DeviceProfile != nil {
		t.Errorf("oversized profile stored: %+v", caps != nil && caps.DeviceProfile != nil)
	}
}

// Capabilities belong to the device: a new login there replaces them, a
// logout drops them.
func TestCapabilitiesPerDevice(t *testing.T) {
	const client = "Swiftfin"
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := webLogin(t, h, client)
	report := func(tok string) {
		t.Helper()
		if rec := h.doWithClient(http.MethodPost, "/Sessions/Capabilities?PlayableMediaTypes=Video&SupportsMediaControl=true", tok, client, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("capabilities: %d", rec.Code)
		}
	}
	report(tok)
	again := webLogin(t, h, client)
	report(again)
	h.srv.capabilities.mu.Lock()
	stored := len(h.srv.capabilities.byDevice)
	h.srv.capabilities.mu.Unlock()
	if stored != 1 {
		t.Fatalf("entries after a second login on the device = %d", stored)
	}
	if rec := h.doWithClient(http.MethodPost, "/Sessions/Logout", again, client, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("logout: %d", rec.Code)
	}
	h.srv.capabilities.mu.Lock()
	stored = len(h.srv.capabilities.byDevice)
	h.srv.capabilities.mu.Unlock()
	if stored != 0 {
		t.Fatalf("entries after logout = %d", stored)
	}
}

// The legacy report routes carry everything in the path and query.
func TestLegacyPlayingItemsReports(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	fp := installFakePlayback(t, h)
	tok := h.login("Living Room", "alice-pass")
	item := movieID(t, h, tok)
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{}))
	if rec := h.do(http.MethodGet, info.MediaSources[0].TranscodingURL, "", nil); rec.Code != http.StatusFound {
		t.Fatalf("master: %d", rec.Code)
	}
	user := decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/Me", tok, nil)).ID

	if rec := h.do(http.MethodPost, "/Users/"+user+"/PlayingItems/"+item+"?PlaySessionId="+info.PlaySessionID+"&CanSeek=true", tok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("legacy start: %d", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/PlayingItems/"+item+"/Progress?PlaySessionId="+info.PlaySessionID+"&PositionTicks=900000000&IsPaused=true", tok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("legacy progress: %d", rec.Code)
	}
	if got := h.history.progress; len(got) != 1 || got[0].Position != 90 {
		t.Fatalf("progress after the legacy report = %+v", got)
	}
	if rec := h.do(http.MethodDelete, "/PlayingItems/"+item+"?PlaySessionId="+info.PlaySessionID+"&PositionTicks=1200000000", tok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("legacy stop: %d", rec.Code)
	}
	if got := h.history.progress; len(got) != 2 || got[1].Position != 120 {
		t.Fatalf("progress after the legacy stop = %+v", got)
	}
	fp.mu.Lock()
	stops := len(fp.hlsStops)
	fp.mu.Unlock()
	if _, live := h.srv.plays.get(info.PlaySessionID); live || stops == 0 {
		t.Errorf("legacy stop left the play session (live=%v, HLS stops=%d)", live, stops)
	}
	if rec := h.do(http.MethodPost, "/PlayingItems/"+item, "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("legacy report without a token: %d", rec.Code)
	}
}

// A PlaybackInfo with IsPlayback=false only asks what would play: it must
// not search or prequeue. Its source resolves the stream when opened. Asked
// while the item plays, it describes the session without changing it.
// Without IsPlayback (also on GET) it is a playback request.
func TestInformationalPlaybackInfo(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	installFakePlayback(t, h)
	var prequeues int32
	prequeue := h.srv.deps.Handlers.Prequeue
	h.srv.deps.Handlers.Prequeue = func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&prequeues, 1)
		prequeue(w, r)
	}
	tok := h.login("Living Room", "alice-pass")
	item := movieID(t, h, tok)

	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodGet, "/Items/"+item+"/PlaybackInfo?UserId=x&IsPlayback=false", tok, nil))
	if n := atomic.LoadInt32(&prequeues); n != 0 || info.PlaySessionID != "" || len(info.MediaSources) != 1 {
		t.Fatalf("informational GET: %d prequeues, session %q, %d sources", n, info.PlaySessionID, len(info.MediaSources))
	}
	src := info.MediaSources[0]
	if src.ID != item || src.Container != "mkv" || src.SupportsDirectPlay || !strings.Contains(src.TranscodingURL, "/master.m3u8?") || strings.Contains(src.TranscodingURL, "PlaySessionId") {
		t.Fatalf("informational source = %+v", src)
	}
	if rec := h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{"IsPlayback": false}); rec.Code != http.StatusOK || atomic.LoadInt32(&prequeues) != 0 {
		t.Fatalf("IsPlayback=false: %d, %d prequeues", rec.Code, atomic.LoadInt32(&prequeues))
	}

	// Opening the source starts the stream.
	if rec := h.do(http.MethodGet, src.TranscodingURL, "", nil); rec.Code != http.StatusFound || atomic.LoadInt32(&prequeues) != 1 {
		t.Fatalf("opening the informational source: %d, %d prequeues", rec.Code, atomic.LoadInt32(&prequeues))
	}
	sess, ok := h.srv.plays.latestForItem(h.alice.ID, item, "dev1", "")
	if !ok {
		t.Fatal("no play session after opening the source")
	}
	// Asked again, it reports the session playing, without touching it: no
	// reissue, and its caps, profile and picks stay as they were, whatever
	// the request carries.
	sess.mu.Lock()
	reissued, caps, profile, audioPick, subtitlePick := sess.reissued, sess.caps, string(sess.profile), sess.audioPick, sess.subtitlePick
	sess.mu.Unlock()
	webProfile := map[string]any{"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac"}}}
	info = decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item+"/PlaybackInfo", tok, map[string]any{
		"IsPlayback": false, "AudioStreamIndex": 2, "SubtitleStreamIndex": -1, "DeviceProfile": webProfile}))
	sess.mu.Lock()
	unchanged := sess.reissued.Equal(reissued) && sess.caps == caps && string(sess.profile) == profile && sess.audioPick == audioPick && sess.subtitlePick == subtitlePick
	sess.mu.Unlock()
	if info.PlaySessionID != sess.ID || !unchanged || atomic.LoadInt32(&prequeues) != 1 {
		t.Errorf("informational PlaybackInfo while playing: session %q (want %q), untouched=%v, %d prequeues", info.PlaySessionID, sess.ID, unchanged, atomic.LoadInt32(&prequeues))
	}
	// Playback itself goes the normal way, also a GET without IsPlayback.
	for _, query := range []string{"?IsPlayback=true", ""} {
		info = decode[dto.PlaybackInfoResponse](t, h.do(http.MethodGet, "/Items/"+item+"/PlaybackInfo"+query, tok, nil))
		if info.PlaySessionID != sess.ID {
			t.Errorf("GET %q: session %q, want %q", query, info.PlaySessionID, sess.ID)
		}
	}
}

// Progress below mediastorm's resume floor (two minutes or five percent)
// starts from the beginning and is no resume.
func TestResumeFloor(t *testing.T) {
	u := &userState{}
	u.once.Do(func() {})
	u.progress = map[string]models.PlaybackProgress{
		"early": {Position: 60, PercentWatched: 0.7},
		"later": {Position: 600, PercentWatched: 7},
		"short": {Position: 30, PercentWatched: 6},
	}
	if d := u.userData("early", "x", 0); d.PlaybackPositionTicks != 0 || d.PlayedPercentage != nil {
		t.Errorf("one minute into a long film = %+v, want no resume point", d)
	}
	for _, key := range []string{"later", "short"} {
		if d := u.userData(key, "x", 0); d.PlaybackPositionTicks == 0 {
			t.Errorf("%s: no resume point", key)
		}
	}

	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	listed := false
	for _, it := range decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/UserItems/Resume", tok, nil)).Items {
		listed = listed || it.Name == "The Matrix"
	}
	if !listed {
		t.Fatal("ten minutes in: not listed")
	}
	h.srv.deps.History = earlyProgress{h.history}
	resume := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/UserItems/Resume", tok, nil))
	for _, it := range resume.Items {
		if it.Name == "The Matrix" {
			t.Errorf("resume lists a film one minute in: %+v", it)
		}
	}
}

type earlyProgress struct{ *fakeHistory }

func (earlyProgress) ListPlaybackProgress(string) ([]models.PlaybackProgress, error) {
	return []models.PlaybackProgress{
		{ID: "movie:tmdb:movie:603", MediaType: "movie", ItemID: "tmdb:movie:603", MovieName: "The Matrix", Position: 60, Duration: 8160, PercentWatched: 0.7, ExternalIDs: map[string]string{"tmdb": "603"}, UpdatedAt: time.Now()},
	}, nil
}
