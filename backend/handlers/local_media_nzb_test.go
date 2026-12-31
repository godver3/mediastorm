package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/libraryaccess"
	"novastream/services/localmedia"
	"novastream/services/playback"

	"github.com/gorilla/mux"
)

type fakeNZBResolver struct {
	lacks     string // the episode code the release does not have
	path      string // what it resolves to
	candidate models.NZBResult
	fileName  string
	nzb       string
	err       error
}

func (f *fakeNZBResolver) ResolveNZBFile(_ context.Context, candidate models.NZBResult, fileName string, nzb []byte) (*models.PlaybackResolution, error) {
	f.candidate, f.fileName, f.nzb = candidate, fileName, string(nzb)
	if f.err != nil {
		return nil, f.err
	}
	if f.lacks != "" && candidate.Attributes["targetEpisodeCode"] == f.lacks {
		return nil, playback.ErrEpisodeNotInRelease
	}
	return &models.PlaybackResolution{WebDAVPath: cmp.Or(f.path, "/webdav/pack/e2.mkv"), FileSize: 5, HealthStatus: "healthy"}, nil
}

type fixedFullProber struct{}

func (fixedFullProber) ProbeVideoFull(_ context.Context, path string) (*VideoFullResult, error) {
	if path != "/webdav/pack/e2.mkv" {
		return nil, errors.New("unexpected path " + path)
	}
	return &VideoFullResult{VideoCodec: "hevc", Duration: 2700}, nil
}

func nzbEpisodeItem(t *testing.T) models.LocalMediaItem {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Dark.Harbor.S02.1080p-GRP.nzb")
	if err := os.WriteFile(path, []byte("<nzb/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	return models.LocalMediaItem{ID: "nzb1", LibraryType: models.LocalMediaLibraryTypeShow, FilePath: path, FileName: "Dark.Harbor.S02E02.1080p-GRP.nzb",
		SeasonNumber: 2, EpisodeNumber: 2, SizeBytes: 1000, MatchedTitleID: "tvdb:series:1", MatchedName: "Dark Harbor"}
}

// TestGetPlaybackResolvesNZBFile: an NZB in a library plays the release it
// names, of a pack the item's episode, under the profile's own settings.
func TestGetPlaybackResolvesNZBFile(t *testing.T) {
	item := nzbEpisodeItem(t)
	resolver := &fakeNZBResolver{}
	h := NewLocalMediaHandler(&fakeLocalMediaPlaybackService{item: &item, probeErr: errors.New("the NZB itself was probed")}, fakeLocalMediaUsersProvider{allowed: true}, true)
	h.SetNZBFiles(resolver, fixedFullProber{})
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.GetPlayback(rec, mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/api/library/items/nzb1/playback", nil), map[string]string{"itemID": "nzb1"}))
		return rec
	}
	rec := get()
	var resp models.LocalMediaPlaybackResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%d %v", rec.Code, err)
	}
	if resp.StreamPath != "/webdav/pack/e2.mkv" || resp.DurationSeconds != 2700 || !strings.Contains(resp.StreamURL, "path=%2Fwebdav%2Fpack%2Fe2.mkv") {
		t.Errorf("response %+v", resp)
	}
	c := resolver.candidate
	if c.Title != "Dark.Harbor.S02.1080p-GRP" || c.ServiceType != models.ServiceTypeUsenet || c.DownloadURL != "" || c.Attributes["targetEpisodeCode"] != "S02E02" ||
		c.Attributes["targetSeason"] != "2" || c.Attributes["targetEpisode"] != "2" || resolver.nzb != "<nzb/>" || resolver.fileName != "Dark.Harbor.S02.1080p-GRP.nzb" {
		t.Errorf("resolved %q %+v", resolver.fileName, c)
	}

	// A release that is gone, or holds no video: the client learns neither the
	// server's paths nor the engine's errors.
	resolver.path = "/webdav/fake.mkv"
	if rec := get(); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("no video: %d %s", rec.Code, rec.Body)
	}
	resolver.err = errors.New("open /srv/secret: articles missing")
	if rec := get(); rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("dead release: %d %s", rec.Code, rec.Body)
	}
	if err := os.Remove(item.FilePath); err != nil {
		t.Fatal(err)
	}
	if rec := get(); rec.Code != http.StatusNotFound {
		t.Errorf("deleted NZB: %d", rec.Code)
	}
}

// TestFindLibraryCopyNZBFile: the copy of a title that is only there as an NZB
// brings the way to resolve it for the profile asking.
func TestFindLibraryCopyNZBFile(t *testing.T) {
	item := nzbEpisodeItem(t)
	svc := &fakeLocalMediaPlaybackService{item: &item, copies: []localmedia.LibraryCopy{{Item: item, LibraryID: "lib", LibraryName: "Series"}}}
	resolver := &fakeNZBResolver{}
	h := NewLocalMediaHandler(svc, fakeLocalMediaUsersProvider{allowed: true}, false)
	h.SetNZBFiles(resolver, nil)
	found, err := h.FindLibraryCopy(nil, "u1", LibraryCopyQuery{MediaType: "series", TitleID: "tvdb:series:1", Season: 2, Episode: 2})
	if err != nil || found == nil || found.Resolve == nil {
		t.Fatalf("%+v, %v", found, err)
	}
	if res, err := found.Resolve(context.Background()); err != nil || res.WebDAVPath != "/webdav/pack/e2.mkv" || resolver.candidate.Attributes["profileId"] != "u1" {
		t.Errorf("resolve %+v, %v, %+v", res, err, resolver.candidate.Attributes)
	}

	// Of a file with two episodes the one asked for plays; when the release has
	// them in one file, that one.
	for lacks, want := range map[string]string{"": "S02E03", "S02E03": "S02E02"} {
		resolver.lacks = lacks
		found, err := h.FindLibraryCopy(nil, "u1", LibraryCopyQuery{MediaType: "series", TitleID: "tvdb:series:1", Season: 2, Episode: 3, Absolute: 15})
		if err != nil || found == nil {
			t.Fatalf("%+v, %v", found, err)
		}
		if _, err := found.Resolve(context.Background()); err != nil || resolver.candidate.Attributes["targetEpisodeCode"] != want || resolver.candidate.Attributes["absoluteEpisodeNumber"] != "15" {
			t.Errorf("without %q: %v, %+v", lacks, err, resolver.candidate.Attributes)
		}
	}

	// "Show - 1071" is numbered through its series: its name tells the episode.
	item.SeasonNumber, item.EpisodeNumber = 0, 1071
	if _, err := h.resolveNZBItem(context.Background(), "u1", item, LibraryCopyQuery{Season: 21, Episode: 3, Absolute: 1071}); err != nil || resolver.candidate.Attributes["absoluteEpisodeNumber"] != "" || resolver.candidate.Attributes["targetEpisode"] != "" {
		t.Errorf("absolute number: %v, %+v", err, resolver.candidate.Attributes)
	}
}

// TestNZBResolveIsBounded: an engine that never finishes does not hold a
// request for good.
func TestNZBResolveIsBounded(t *testing.T) {
	old := nzbResolveTimeout
	nzbResolveTimeout = 20 * time.Millisecond
	t.Cleanup(func() { nzbResolveTimeout = old })
	h := NewLocalMediaHandler(&fakeLocalMediaPlaybackService{}, fakeLocalMediaUsersProvider{allowed: true}, false)
	h.SetNZBFiles(stuckNZBResolver{}, nil)
	if _, err := h.resolveNZBItem(context.Background(), "u1", nzbEpisodeItem(t), LibraryCopyQuery{}); !errors.Is(err, localmedia.ErrLocalMediaNotPlayable) {
		t.Errorf("error %v", err)
	}
}

type stuckNZBResolver struct{}

func (stuckNZBResolver) ResolveNZBFile(ctx context.Context, _ models.NZBResult, _ string, _ []byte) (*models.PlaybackResolution, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestPrequeueLibraryNZB: a title the library has as an NZB plays its release
// without a search and is shared while ready; one gone from Usenet searches.
func TestPrequeueLibraryNZB(t *testing.T) {
	h, _, _, _ := newLibraryPrequeueHandler(t)
	var resolves atomic.Int32
	var fail atomic.Bool
	h.SetLibraryCopies(func(_ *http.Request, _ string, _ LibraryCopyQuery) (*LibraryCopy, error) {
		return &LibraryCopy{ItemID: "nzb1", Version: "nzb1|1", StreamPath: "localmedia:nzb1/x.nzb", Name: "x.nzb", SizeBytes: 1000, Resolve: func(context.Context) (*models.PlaybackResolution, error) {
			resolves.Add(1)
			if fail.Load() {
				return nil, errors.New("articles missing")
			}
			return &models.PlaybackResolution{WebDAVPath: "/webdav/pack/e2.mkv", FileSize: 5}, nil
		}}, nil
	})

	entry := waitPrequeue(t, h, postPrequeue(t, h, episodeRequest(2, "")).ID)
	if entry.Status != playback.PrequeueStatusReady || entry.StreamPath != "/webdav/pack/e2.mkv" || entry.FileSize != 1000 || !entry.ToResponse().LibraryCopy {
		t.Fatalf("entry %+v", entry)
	}
	if again := postPrequeue(t, h, episodeRequest(2, "")); again.ID != entry.ID || resolves.Load() != 1 {
		t.Errorf("second request: entry %s after %d resolves, want %s", again.ID, resolves.Load(), entry.ID)
	}

	fail.Store(true)
	dead := waitPrequeue(t, h, postPrequeue(t, h, episodeRequest(3, "")).ID)
	// This handler has no indexers: the search it fell back to is what fails.
	if dead.Status != playback.PrequeueStatusFailed || strings.Contains(dead.Error, "articles missing") || dead.ToResponse().LibraryCopy || dead.StreamPath != "" {
		t.Errorf("dead release: %+v", dead)
	}
}

// TestLibraryNZBFallsBackToSearch: the search takes over when the release does
// not resolve or holds no video, not when the entry was given up.
func TestLibraryNZBFallsBackToSearch(t *testing.T) {
	h, _, _, _ := newLibraryPrequeueHandler(t)
	h.fullProber = fixedFullProber{}
	episode := &models.EpisodeReference{SeasonNumber: 2, EpisodeNumber: 2}
	run := func(name string, resolve func(context.Context) (*models.PlaybackResolution, error)) (searched bool, entry *playback.PrequeueEntry) {
		t.Helper()
		done := make(chan bool, 1)
		rec := httptest.NewRecorder()
		h.startLibraryPrequeue(rec, episodeRequest(2, ""), "c1", "series", name, episode, name, &LibraryCopy{ItemID: name, Version: name, SizeBytes: 1000, Resolve: resolve}, func(id string) {
			h.failPrequeue(id, "searched")
			done <- true
		})
		var resp playback.PrequeueResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		entry = waitPrequeue(t, h, resp.PrequeueID)
		select {
		case <-done:
			return true, entry
		case <-time.After(50 * time.Millisecond):
			return false, entry
		}
	}
	to := func(path string) func(context.Context) (*models.PlaybackResolution, error) {
		return func(context.Context) (*models.PlaybackResolution, error) {
			return &models.PlaybackResolution{WebDAVPath: path}, nil
		}
	}
	if searched, entry := run("plays", to("/webdav/pack/e2.mkv")); searched || entry.Status != playback.PrequeueStatusReady || !entry.LibraryCopy {
		t.Errorf("a release that plays: searched %v, %+v", searched, entry)
	}
	for name, path := range map[string]string{"no video": "/webdav/fake.mkv", "blu-ray": "/webdav/BDMV/STREAM/00001.m2ts"} {
		if searched, entry := run(name, to(path)); !searched || entry.LibraryCopy {
			t.Errorf("%s: searched %v, %+v", name, searched, entry)
		}
	}
	episode.RuntimeMinutes = 100 // the prober says 45 minutes
	if searched, _ := run("cut short", to("/webdav/pack/e2.mkv")); !searched {
		t.Error("a truncated release plays")
	}
	episode.RuntimeMinutes = 0
	started := make(chan struct{})
	go func() {
		<-started
		for _, e := range h.store.ListAll() {
			if e.TitleName == "given up" {
				h.store.CancelWork(e.ID)
			}
		}
	}()
	if searched, _ := run("given up", func(ctx context.Context) (*models.PlaybackResolution, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}); searched {
		t.Error("searched for an entry that was given up")
	}
}

// TestGetPlaybackForAnyProfileOfAMaster: the admin page plays for the profile
// picked there, which may be another account's; other accounts only for theirs.
func TestGetPlaybackForAnyProfileOfAMaster(t *testing.T) {
	item := nzbEpisodeItem(t)
	h := NewLocalMediaHandler(&fakeLocalMediaPlaybackService{item: &item}, fakeLocalMediaUsersProvider{allowed: false}, true)
	h.SetNZBFiles(&fakeNZBResolver{}, fixedFullProber{})
	for master, want := range map[bool]int{true: http.StatusOK, false: http.StatusNotFound} {
		r := httptest.NewRequest(http.MethodGet, "/admin/api/library/items/nzb1/playback?profileId=other", nil)
		ctx := context.WithValue(r.Context(), auth.ContextKeyAccountID, "acc")
		ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, master)
		rec := httptest.NewRecorder()
		h.GetPlayback(rec, mux.SetURLVars(r.WithContext(ctx), map[string]string{"itemID": "nzb1"}))
		if rec.Code != want {
			t.Errorf("master %v: HTTP %d, want %d", master, rec.Code, want)
		}
	}
}

// TestMasterSeesLibrariesLikeTheProfile: for a profile of another account, a
// master gets what that account may see.
func TestMasterSeesLibrariesLikeTheProfile(t *testing.T) {
	h := NewLocalMediaHandler(&fakeLocalMediaPlaybackService{}, fakeLocalMediaUsersProvider{user: models.User{ID: "p", AccountID: "other"}, userOK: true}, true)
	h.SetLibraryAccessService(libraryaccess.New(&fakeLibraryAccessRepo{policies: map[string]models.LibraryAccessPolicy{
		"theirs":     {LibraryID: "theirs", AccessMode: models.LibraryAccessModeRestricted, AllowedAccountIDs: []string{"other"}},
		"masterOnly": {LibraryID: "masterOnly", AccessMode: models.LibraryAccessModeRestricted},
	}}, nil, nil))
	for _, tc := range []struct {
		library, query string
		want           bool
	}{{"theirs", "?profileId=p", true}, {"masterOnly", "?profileId=p", false}, {"masterOnly", "", true}} {
		r := httptest.NewRequest(http.MethodGet, "/"+tc.query, nil)
		ctx := context.WithValue(r.Context(), auth.ContextKeyAccountID, "master")
		r = r.WithContext(context.WithValue(ctx, auth.ContextKeyIsMaster, true))
		if got := h.requireLibraryAccess(httptest.NewRecorder(), r, tc.library); got != tc.want {
			t.Errorf("%s%s: access %v", tc.library, tc.query, got)
		}
	}
}
