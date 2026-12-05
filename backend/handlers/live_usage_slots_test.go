package handlers

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/liveusage"
	"novastream/models"
)

func resetLiveDirectStreams(t *testing.T) {
	t.Helper()
	liveDirectStreams.mu.Lock()
	liveDirectStreams.entries = map[string]liveDirectEntry{}
	liveDirectStreams.mu.Unlock()
	t.Cleanup(func() {
		liveDirectStreams.mu.Lock()
		liveDirectStreams.entries = map[string]liveDirectEntry{}
		liveDirectStreams.mu.Unlock()
	})
}

func liveTestHLSManager(sessions ...*HLSSession) *HLSManager {
	m := &HLSManager{sessions: map[string]*HLSSession{}}
	for _, s := range sessions {
		m.sessions[s.ID] = s
	}
	return m
}

func TestAdmitLiveConnectionEnforcesBucketLimit(t *testing.T) {
	resetLiveDirectStreams(t)
	target := liveStreamTarget{Provider: "xtream", BucketKey: "xtream:a", MaxStreams: 1}
	entry := liveDirectEntry{Provider: "xtream", BucketKey: "xtream:a", UpstreamKey: "chan-1", ProfileID: "p1"}

	first, _, ok := admitLiveConnection(nil, nil, target, entry, "", false)
	if !ok {
		t.Fatal("first connection refused below the limit")
	}
	other := entry
	other.UpstreamKey = "chan-2"
	if _, usage, ok := admitLiveConnection(nil, nil, target, other, "", false); ok || usage.CurrentStreams != 1 {
		t.Fatalf("second channel admitted at the limit (ok=%v usage=%+v)", ok, usage)
	}
	// Another viewer of the open channel shares its provider connection.
	if _, _, ok := admitLiveConnection(nil, nil, target, entry, "", false); !ok {
		t.Fatal("same-channel connection refused although it takes no new slot")
	}
	// A different bucket is limited separately.
	elsewhere := liveStreamTarget{Provider: "xtream", BucketKey: "xtream:b", MaxStreams: 1}
	if _, _, ok := admitLiveConnection(nil, nil, elsewhere, liveDirectEntry{Provider: "xtream", BucketKey: "xtream:b", UpstreamKey: "chan-2"}, "", false); !ok {
		t.Fatal("other bucket refused")
	}
	liveDirectStreams.remove(first)
}

func TestLiveReservationHoldsSlotUntilStreamTakesItOver(t *testing.T) {
	resetLiveDirectStreams(t)
	target := liveStreamTarget{Provider: "m3u", BucketKey: "m3u:a", MaxStreams: 1}
	handler := NewVideoHandler(false, "", "")
	_, ok, reservation := handler.admitLiveTune(target, "chan-1", false, "p1", "One")
	if !ok || reservation == "" {
		t.Fatal("tune refused below the limit")
	}
	// A racing tune for another channel sees the reservation.
	if _, ok, _ := handler.admitLiveTune(target, "chan-2", false, "p2", "Two"); ok {
		t.Fatal("racing tune admitted while the slot is reserved")
	}
	// Another profile can't claim the reservation.
	if _, _, ok := admitLiveConnection(nil, nil, target, liveDirectEntry{Provider: "m3u", BucketKey: "m3u:a", UpstreamKey: "chan-2", ProfileID: "p2"}, reservation, false); ok {
		t.Fatal("stream admitted on someone else's reservation")
	}
	// The tune's own stream takes the reservation over without a second slot.
	id, _, ok := admitLiveConnection(nil, nil, target, liveDirectEntry{Provider: "m3u", BucketKey: "m3u:a", UpstreamKey: "chan-1-resolved", ProfileID: "p1"}, reservation, false)
	if !ok {
		t.Fatal("reserved stream refused")
	}
	if current, _ := liveBucketUsage(collectLiveSlots(nil, nil), target, ""); current != 1 {
		t.Fatalf("slots after takeover = %d, want 1", current)
	}
	liveDirectStreams.remove(id)
	if current, _ := liveBucketUsage(collectLiveSlots(nil, nil), target, ""); current != 0 {
		t.Fatalf("slots after close = %d, want 0", current)
	}
}

func TestLiveReservationExpires(t *testing.T) {
	resetLiveDirectStreams(t)
	id := liveDirectStreams.reserve(liveDirectEntry{Provider: "m3u", BucketKey: "m3u:a", UpstreamKey: "k"})
	liveDirectStreams.mu.Lock()
	entry := liveDirectStreams.entries[id]
	entry.ExpiresAt = time.Now().Add(-time.Second)
	liveDirectStreams.entries[id] = entry
	liveDirectStreams.mu.Unlock()
	if slots := collectLiveSlots(nil, nil); len(slots) != 0 {
		t.Fatalf("expired reservation still counted: %+v", slots)
	}
}

func TestCollectLiveSlotsSharesConnectionsAndKeepsProfilelessSessions(t *testing.T) {
	resetLiveDirectStreams(t)
	hls := liveTestHLSManager(
		&HLSSession{ID: "s1", IsLive: true, LiveProvider: "m3u", LiveBucket: "m3u:a", LiveUpstreamKey: "chan-1", ProfileID: "p1"},
		// No profile: still a provider connection.
		&HLSSession{ID: "s2", IsLive: true, LiveProvider: "m3u", LiveBucket: "m3u:a", LiveUpstreamKey: "chan-2"},
		&HLSSession{ID: "s3", IsLive: true, LiveProvider: "m3u", LiveBucket: "m3u:a", Completed: true},
		&HLSSession{ID: "vod", LiveBucket: "m3u:a"},
	)
	// A direct viewer riding s1's connection shares its slot.
	liveDirectStreams.add(liveDirectEntry{Provider: "m3u", BucketKey: "m3u:a", UpstreamKey: "chan-1", ProfileID: "p2"})
	liveDirectStreams.add(liveDirectEntry{Provider: "m3u", BucketKey: "m3u:a", UpstreamKey: "chan-3", ProfileID: "p2"})

	current, held := liveBucketUsage(collectLiveSlots(hls, nil), liveStreamTarget{Provider: "m3u", BucketKey: "m3u:a"}, "chan-3")
	if current != 3 || !held {
		t.Fatalf("current=%d held=%v, want 3 slots with chan-3 held", current, held)
	}
}

func TestRecordingSlotUsesItsOwnSource(t *testing.T) {
	resetLiveDirectStreams(t)
	settings := config.Settings{Live: config.LiveSettings{Sources: []config.LivePlaylistSource{
		{ID: "news", Name: "News", Mode: "m3u", PlaylistURL: "http://news.example.com/list.m3u", MaxStreams: 1},
		{ID: "sports", Name: "Sports", Mode: "m3u", PlaylistURL: "http://sports.example.com/list.m3u", MaxStreams: 1},
	}}}
	resolver := newLiveRecordingResolver(fakeLiveUsageConfigProvider{settings: settings}, nil, nil)
	targets := liveTargetsForProfile(settings, nil, nil, "p1")
	sports := pickLiveStreamTarget(targets, "sports")
	news := pickLiveStreamTarget(targets, "news")

	tracker := liveusage.GetTracker()
	tracker.StartRecordingFrom("rec-by-channel", "p1", "sports:espn", "")
	tracker.StartRecordingFrom("rec-by-host", "p1", "espn2", "http://sports.example.com/live/2.ts")
	defer tracker.EndRecording("rec-by-channel")
	defer tracker.EndRecording("rec-by-host")

	slots := collectLiveSlots(nil, resolver)
	if got, _ := liveBucketUsage(slots, sports, ""); got != 2 {
		t.Fatalf("sports slots = %d, want 2", got)
	}
	if got, _ := liveBucketUsage(slots, news, ""); got != 0 {
		t.Fatalf("news slots = %d, want 0 (recordings were charged to the first source)", got)
	}
}

func TestDashboardLiveUsageMatchesEnforcement(t *testing.T) {
	resetLiveDirectStreams(t)
	manager := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := manager.Save(config.Settings{Live: config.LiveSettings{Sources: []config.LivePlaylistSource{
		{ID: "news", Name: "News", Mode: "m3u", PlaylistURL: "http://news.example.com/list.m3u", MaxStreams: 3},
		{ID: "sports", Name: "Sports", Mode: "m3u", PlaylistURL: "http://sports.example.com/list.m3u", MaxStreams: 1},
	}}}); err != nil {
		t.Fatal(err)
	}
	settings, _ := manager.Load()
	targets := liveTargetsForProfile(settings, nil, nil, "mine")
	news := pickLiveStreamTarget(targets, "news")
	sports := pickLiveStreamTarget(targets, "sports")

	// Another account's HLS session, a direct stream, and a profileless session.
	hls := liveTestHLSManager(
		&HLSSession{ID: "theirs", IsLive: true, LiveProvider: "m3u", LiveBucket: news.BucketKey, LiveUpstreamKey: "n1", ProfileID: "theirs"},
		&HLSSession{ID: "anon", IsLive: true, LiveProvider: "m3u", LiveBucket: news.BucketKey, LiveUpstreamKey: "n2"},
	)
	liveDirectStreams.add(liveDirectEntry{Provider: "m3u", BucketKey: sports.BucketKey, UpstreamKey: "s1", ProfileID: "mine"})
	liveDirectStreams.add(liveDirectEntry{Provider: "m3u", BucketKey: news.BucketKey, UpstreamKey: "n3", ProfileID: "mine"})

	handler := &AdminUIHandler{configManager: manager, hlsManager: hls}
	summary, _, buckets := handler.buildDashboardLiveUsage(false,
		[]models.User{{ID: "mine", Name: "Mine"}}, map[string]bool{"mine": true})

	got := map[string]liveUsageBucketRow{}
	for _, b := range buckets {
		got[b.Label] = b
	}
	if b := got["News"]; b.Current != 3 || !b.AtLimit {
		t.Fatalf("News = %+v, want 3/3 at limit (all accounts, direct and profileless counted)", b)
	}
	if b := got["Sports"]; b.Current != 1 || !b.AtLimit {
		t.Fatalf("Sports = %+v, want 1/1", b)
	}
	slots := collectLiveSlots(hls, nil)
	for _, target := range []liveStreamTarget{news, sports} {
		enforced, _ := liveBucketUsage(slots, target, "")
		if got[target.BucketName].Current != enforced {
			t.Fatalf("%s dashboard %d != enforced %d", target.BucketName, got[target.BucketName].Current, enforced)
		}
	}
	if !summary.AtLimit || len(summary.Providers) != 2 {
		t.Fatalf("summary = %+v, want a bucket at its limit headlined and both listed", summary)
	}
}

func TestStreamChannelRefusesAtProviderLimit(t *testing.T) {
	resetLiveDirectStreams(t)
	settings := config.Settings{Live: config.LiveSettings{Sources: []config.LivePlaylistSource{
		{ID: "news", Name: "News", Mode: "m3u", PlaylistURL: "http://news.example.com/list.m3u", MaxStreams: 1},
	}}}
	manager := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := manager.Save(settings); err != nil {
		t.Fatal(err)
	}
	h := &LiveHandler{cfgManager: manager}
	target := h.liveTargetForStreamRequest(httptest.NewRequest(http.MethodGet, "/live/stream?profileId=p1", nil), "http://news.example.com/live/1.ts")
	if target.SourceID != "news" || target.MaxStreams != 1 {
		t.Fatalf("target = %+v, want the news source by stream host", target)
	}
	liveDirectStreams.add(liveDirectEntry{Provider: "m3u", BucketKey: target.BucketKey, UpstreamKey: "other"})
	if _, _, ok := admitLiveConnection(nil, nil, target, liveDirectEntry{Provider: "m3u", BucketKey: target.BucketKey, UpstreamKey: "mine"}, "", false); ok {
		t.Fatal("direct stream admitted beyond the provider limit")
	}
}

func TestLiveRelaysDoNotTakeVODSlots(t *testing.T) {
	tracker := newTestTracker()
	req := httptest.NewRequest(http.MethodGet, "/live/stream?profileId=p1", nil)
	id, _, _ := tracker.StartStreamWithAccount(req, "http://provider/live/1.ts", 0, 0, 0, "acct")
	tracker.MarkStreamLive(id)
	if got := tracker.CountForAccount("acct"); got != 0 {
		t.Fatalf("account VOD slots = %d, want 0 for a live relay", got)
	}
	if _, exceeds := tracker.WouldExceedAccountLimit(httptest.NewRequest(http.MethodGet, "/video/stream?profileId=p1", nil), "/movie.mkv", "acct", 1); exceeds {
		t.Fatal("VOD playback refused because of a live relay")
	}
}

func TestVODHLSSessionsTakeSlots(t *testing.T) {
	tracker := newTestTracker()
	tracker.SetExternalSlotSource(func() []ExternalPlaybackSlot {
		return []ExternalPlaybackSlot{{SlotKey: streamSlotKey("p1", "", "", "movie", "tmdb:1", "/a.mkv"), ProfileID: "p1", AccountID: "acct"}}
	})
	if got := tracker.CountForAccount("acct"); got != 1 {
		t.Fatalf("account slots = %d, want the HLS session counted", got)
	}
	if got := tracker.CountForAccount("other"); got != 0 {
		t.Fatalf("other account slots = %d, want 0", got)
	}
	other := httptest.NewRequest(http.MethodGet, "/video/hls/start?profileId=p1&mediaType=movie&itemId=tmdb:2", nil)
	if _, exceeds := tracker.WouldExceedAccountLimit(other, "/b.mkv", "acct", 1); !exceeds {
		t.Fatal("second playback admitted beyond the account limit")
	}
	same := httptest.NewRequest(http.MethodGet, "/video/hls/start?profileId=p1&mediaType=movie&itemId=tmdb:1", nil)
	if _, exceeds := tracker.WouldExceedAccountLimit(same, "/a.mkv", "acct", 1); exceeds {
		t.Fatal("restart of the same playback refused")
	}
}

func TestLoopbackInternalReadsTakeNoVODSlot(t *testing.T) {
	tracker := newTestTracker()
	req := httptest.NewRequest(http.MethodGet, "/webdav/a.mkv", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	tracker.StartStream(req, "/a.mkv", 0, 0, 0)
	if got := tracker.CountPlaybackSlots(); got != 0 {
		t.Fatalf("slots = %d, want 0 for the server's own loopback read", got)
	}
}

func TestHLSVODPlaybackSlots(t *testing.T) {
	handler := NewVideoHandler(false, "", "")
	handler.hlsManager = liveTestHLSManager(
		&HLSSession{ID: "active", ProfileID: "p1", OriginalPath: "/webdav/a.mkv", LastAccess: time.Now()},
		&HLSSession{ID: "idle", ProfileID: "p1", OriginalPath: "/b.mkv", LastAccess: time.Now().Add(-time.Hour)},
		&HLSSession{ID: "live", ProfileID: "p1", IsLive: true, LastAccess: time.Now()},
	)
	handler.usersSvc = fakeLiveUsageUsersProvider{users: map[string]models.User{"p1": {ID: "p1", AccountID: "acct"}}}
	slots := handler.hlsVODPlaybackSlots()
	if len(slots) != 1 || slots[0].AccountID != "acct" || slots[0].SlotKey != streamSlotKey("p1", "", "", "", "", "/a.mkv") {
		t.Fatalf("slots = %+v, want only the active VOD session, keyed like its limit check", slots)
	}
}
