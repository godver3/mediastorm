package handlers

import (
	"context"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/playback"
)

func TestVideoCopyPolicy(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	h := &PrequeueHandler{configManager: mgr}
	set := func(disable, avoid bool) {
		t.Helper()
		settings := config.DefaultSettings()
		settings.Transmux.DisableVideoTranscoding = disable
		settings.Transmux.AvoidVideoTranscoding = avoid
		if err := mgr.Save(settings); err != nil {
			t.Fatal(err)
		}
	}
	declared := []string{"HEVC", "h264", "vp9", "h264"}

	// Video transcoding disabled: strictly the declared video.
	set(true, false)
	if p := h.videoCopyPolicy(declared, true); !reflect.DeepEqual(p.codecs, []string{"h264", "hevc"}) || !p.strict || !p.hdr {
		t.Fatalf("disabled: %+v", p)
	}
	// Avoid Video Transcoding: preferred, not strict.
	set(false, true)
	if p := h.videoCopyPolicy(declared, false); !reflect.DeepEqual(p.codecs, []string{"h264", "hevc"}) || p.strict || p.hdr {
		t.Fatalf("avoid: %+v", p)
	}
	// Neither: no restriction.
	set(false, false)
	if p := h.videoCopyPolicy(declared, true); p.active() {
		t.Fatalf("neither: %+v", p)
	}
	set(true, true)
	if p := h.videoCopyPolicy(nil, true); p.active() {
		t.Fatalf("undeclared codecs: %+v", p)
	}
	if p := h.videoCopyPolicy([]string{"vp9"}, true); p.active() {
		t.Fatalf("no known codec: %+v", p)
	}
}

func TestCopyVideoScope(t *testing.T) {
	strict := copyVideoScope("scope_abc", copyVideoPolicy{codecs: []string{"h264", "hevc"}, hdr: true, strict: true})
	soft := copyVideoScope("scope_abc", copyVideoPolicy{codecs: []string{"h264"}})
	if strict != "scope_abc|copyvideo:h264,hevc+hdr" || soft != "scope_abc|prefervideo:h264" || copyVideoScope("scope_abc", copyVideoPolicy{}) != "scope_abc" {
		t.Fatalf("scopes = %q %q", strict, soft)
	}
	for _, tc := range []struct {
		scope string
		want  copyVideoPolicy
	}{
		{strict, copyVideoPolicy{codecs: []string{"h264", "hevc"}, hdr: true, strict: true}},
		{strict + "|preset:p1", copyVideoPolicy{codecs: []string{"h264", "hevc"}, hdr: true, strict: true}},
		{soft + "|preset:p1", copyVideoPolicy{codecs: []string{"h264"}}},
		{"scope_abc", copyVideoPolicy{}},
		{"scope_abc|preset:p1", copyVideoPolicy{}},
	} {
		if got := copyVideoPolicyInScope(tc.scope); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("copyVideoPolicyInScope(%q) = %+v, want %+v", tc.scope, got, tc.want)
		}
		// Without the restriction the scope is the client's own one again.
		if base := playback.WithoutCopyVideoScope(tc.scope); base != "scope_abc" && base != "scope_abc|preset:p1" {
			t.Errorf("WithoutCopyVideoScope(%q) = %q", tc.scope, base)
		}
	}
}

func TestVideoPlayableAsCopy(t *testing.T) {
	sdr := copyVideoPolicy{codecs: []string{"h264", "hevc"}}
	hdr := copyVideoPolicy{codecs: []string{"h264", "hevc"}, hdr: true}
	for _, tc := range []struct {
		probe   models.VideoFullResult
		sdr, hd bool
	}{
		{models.VideoFullResult{VideoCodec: "h264", VideoPixFmt: "yuv420p", VideoProfile: "High"}, true, true},
		{models.VideoFullResult{VideoCodec: "hevc", VideoPixFmt: "yuv420p10le", VideoProfile: "Main 10"}, true, true},
		{models.VideoFullResult{VideoCodec: "hevc", VideoPixFmt: "yuv420p10le", HasHDR10: true}, false, true},
		{models.VideoFullResult{VideoCodec: "hevc", VideoPixFmt: "yuv420p10le", HasDolbyVision: true, HasHDR10: true}, false, true},
		{models.VideoFullResult{VideoCodec: "hevc", VideoPixFmt: "yuv420p10le", HasDolbyVision: true}, false, false}, // profile 5
		{models.VideoFullResult{VideoCodec: "vc1", VideoPixFmt: "yuv420p", VideoProfile: "Advanced"}, false, false},
		{models.VideoFullResult{VideoCodec: "mpeg2video", VideoPixFmt: "yuv420p"}, false, false},
		{models.VideoFullResult{VideoCodec: "av1", VideoPixFmt: "yuv420p10le"}, false, false}, // not declared
		{models.VideoFullResult{VideoCodec: "h264", VideoPixFmt: "yuv420p10le", VideoProfile: "High 10"}, false, false},
		{models.VideoFullResult{VideoCodec: "hevc", VideoPixFmt: "yuv422p10le", VideoProfile: "Rext"}, false, false},
	} {
		for _, c := range []struct {
			policy copyVideoPolicy
			want   bool
		}{{sdr, tc.sdr}, {hdr, tc.hd}} {
			if err := videoPlayableAsCopy(&tc.probe, c.policy); (err == nil) != c.want {
				t.Errorf("videoPlayableAsCopy(%+v, hdr=%v) = %v, want ok=%v", tc.probe, c.policy.hdr, err, c.want)
			}
		}
	}
	if videoPlayableAsCopy(nil, sdr) == nil {
		t.Error("nil probe passed")
	}
}

type codecByPathProber map[string]string

func (p codecByPathProber) ProbeVideoFull(_ context.Context, path string) (*VideoFullResult, error) {
	return &VideoFullResult{VideoCodec: p[path], VideoPixFmt: "yuv420p", Duration: 100}, nil
}

// Avoid Video Transcoding puts a VC-1 release back behind one the browser
// plays, and still plays it when nothing else does; with video transcoding
// disabled it is skipped.
func TestResolveCandidatesKeepsToBrowserVideo(t *testing.T) {
	resolve := func(_ context.Context, candidate models.NZBResult) (*models.PlaybackResolution, error) {
		return &models.PlaybackResolution{WebDAVPath: "/webdav/" + candidate.Title + ".mkv", HealthStatus: "healthy"}, nil
	}
	handler := &PrequeueHandler{
		store:       playback.NewPrequeueStore(time.Minute),
		playbackSvc: &stubPlaybackService{resolve: resolve},
		fullProber:  codecByPathProber{"/webdav/remux.mkv": "vc1", "/webdav/web.mkv": "h264", "/webdav/other-remux.mkv": "vc1"},
	}
	run := func(strict bool, titles ...string) (int, error) {
		var candidates []models.NZBResult
		for _, title := range titles {
			candidates = append(candidates, models.NZBResult{Title: title, ServiceType: models.ServiceTypeUsenet})
		}
		choice, err := handler.resolveCandidates(context.Background(), "pq-copy", newSliceCandidateSource(candidates), prequeueResolutionOptions{
			mediaType: "movie", hdrDVPolicy: models.HDRDVPolicyIncludeHDRDV, unknownTrackPolicy: "none",
			copyVideo: copyVideoPolicy{codecs: []string{"h264"}, strict: strict},
		})
		if err != nil {
			return -1, err
		}
		return choice.selectedResultIndex, nil
	}
	if idx, err := run(false, "remux", "web"); err != nil || idx != 1 {
		t.Fatalf("prefer: picked %d (%v), want the H.264 release", idx, err)
	}
	if idx, err := run(false, "remux", "other-remux"); err != nil || idx != 0 {
		t.Fatalf("prefer without a fit: picked %d (%v), want the best VC-1 release", idx, err)
	}
	if idx, err := run(true, "remux", "web"); err != nil || idx != 1 {
		t.Fatalf("strict: picked %d (%v), want the H.264 release", idx, err)
	}
	if _, err := run(true, "remux", "other-remux"); err == nil {
		t.Fatal("strict without a fit played a release the browser cannot")
	}
}

// Put-back candidates are bounded like the Jellyfin bridge's Auto: after
// three, no further candidates start and the best put-back one plays.
func TestRacePutBackBudget(t *testing.T) {
	var candidates []models.NZBResult
	for _, title := range []string{"vc1-a", "vc1-b", "vc1-c", "vc1-d", "h264"} {
		candidates = append(candidates, models.NZBResult{Title: title})
	}
	var mu sync.Mutex
	var started []string
	process := func(_ context.Context, i int, c models.NZBResult) (*candidateResolution, *candidateResolution, error) {
		mu.Lock()
		started = append(started, c.Title)
		mu.Unlock()
		if c.Title == "h264" {
			return &candidateResolution{result: c, index: i}, nil, nil
		}
		return nil, &candidateResolution{result: c, index: i, putBack: true}, nil
	}
	winner, usedFallback, err := racePrequeueResolutions(context.Background(), newSliceCandidateSource(candidates), 1, process, nil, 0, true, withPutBackBudget(3, time.Minute))
	if err != nil || winner == nil || winner.index != 0 || !usedFallback {
		t.Fatalf("winner %+v fallback=%v err=%v, want the best put-back candidate", winner, usedFallback, err)
	}
	if want := []string{"vc1-a", "vc1-b", "vc1-c"}; !reflect.DeepEqual(started, want) {
		t.Fatalf("started %v, want %v", started, want)
	}

	// Without a budget every candidate is tried and the H.264 one wins.
	started = nil
	winner, _, err = racePrequeueResolutions(context.Background(), newSliceCandidateSource(candidates), 1, process, nil, 0, true)
	if err != nil || winner == nil || winner.index != 4 {
		t.Fatalf("unbounded winner %+v err=%v", winner, err)
	}

	// The time budget stops starting new candidates as well.
	started = nil
	slow := func(ctx context.Context, i int, c models.NZBResult) (*candidateResolution, *candidateResolution, error) {
		if i > 0 {
			time.Sleep(30 * time.Millisecond)
		}
		return process(ctx, i, c)
	}
	winner, _, err = racePrequeueResolutions(context.Background(), newSliceCandidateSource(candidates), 1, slow, nil, 0, true, withPutBackBudget(0, 10*time.Millisecond))
	if err != nil || winner == nil || winner.index != 0 {
		t.Fatalf("timed winner %+v err=%v", winner, err)
	}
	if len(started) >= len(candidates) {
		t.Fatalf("time budget did not stop the race: started %v", started)
	}
}

// A ready stream prepared without the restriction serves a restricted
// request only when its video plays as it is; the worker reads the
// restriction back from its entry's scope.
func TestCopyVideoReuseAndWorkerPolicy(t *testing.T) {
	store := playback.NewPrequeueStore(time.Minute)
	h := &PrequeueHandler{store: store}
	browser := copyVideoPolicy{codecs: []string{"h264", "hevc"}}
	ready := func(title, codec string, hdr bool) {
		entry, _ := store.CreateScoped(title, title, "u1", "movie", 2007, nil, "details", "scope_abc")
		store.Update(entry.ID, func(e *playback.PrequeueEntry) {
			e.Status = playback.PrequeueStatusReady
			e.StreamPath = "/webdav/" + title + ".mkv"
			e.VideoCodec, e.VideoPixFmt, e.HasHDR10 = codec, "yuv420p10le", hdr
		})
	}
	ready("web", "hevc", false)
	ready("remux", "vc1", false)
	ready("hdr", "hevc", true)
	if !h.readyEntryPlaysAsCopy("web", "u1", "scope_abc", nil, browser) {
		t.Error("an HEVC stream the browser plays was not reused")
	}
	if h.readyEntryPlaysAsCopy("remux", "u1", "scope_abc", nil, browser) {
		t.Error("a VC-1 stream was reused for a browser")
	}
	if h.readyEntryPlaysAsCopy("hdr", "u1", "scope_abc", nil, browser) {
		t.Error("an HDR stream was reused for an SDR browser")
	}
	if !h.readyEntryPlaysAsCopy("hdr", "u1", "scope_abc", nil, copyVideoPolicy{codecs: browser.codecs, hdr: true}) {
		t.Error("an HDR stream was not reused for an HDR browser")
	}

	scope := copyVideoScope("scope_abc", copyVideoPolicy{codecs: []string{"h264"}, strict: true})
	entry, _ := store.CreateScoped("t", "t", "u1", "movie", 2007, nil, "details", scope)
	if got := h.copyVideoPolicyFor(entry.ID); !reflect.DeepEqual(got, copyVideoPolicy{codecs: []string{"h264"}, strict: true}) {
		t.Fatalf("worker policy = %+v", got)
	}
}
