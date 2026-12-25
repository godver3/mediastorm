package scheduler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/history"
	"novastream/services/jellyfin"
	"novastream/services/localmedia"
	"novastream/services/plex"
	"novastream/services/simkl"
	"novastream/services/trakt"
	"novastream/services/watchlist"
)

type fakeSchedulerUsersProvider struct {
	users map[string]models.User
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type fakeLocalMediaScanner struct {
	libraries []models.LocalMediaLibrary
	summaries map[string]models.LocalMediaScanSummary
	scanned   []string
	busy      string // the library being scanned already
	watched   []string
}

type fakeLivePlaylistWarmer struct {
	calls int
	count int
}

func (f *fakeLivePlaylistWarmer) WarmPlaylistCache(ctx context.Context) (int, error) {
	f.calls++
	return f.count, nil
}

func (f *fakeLocalMediaScanner) ListLibraries(ctx context.Context) ([]models.LocalMediaLibrary, error) {
	return append([]models.LocalMediaLibrary(nil), f.libraries...), nil
}

func (f *fakeLocalMediaScanner) RunScan(ctx context.Context, libraryID string) (models.LocalMediaScanSummary, error) {
	if libraryID == f.busy {
		return models.LocalMediaScanSummary{}, localmedia.ErrLibraryScanning
	}
	f.scanned = append(f.scanned, libraryID)
	return f.summaries[libraryID], nil
}

func (f *fakeLocalMediaScanner) WatchLibraries(_ context.Context, libraries []models.LocalMediaLibrary) {
	f.watched = nil
	for _, library := range libraries {
		f.watched = append(f.watched, library.ID)
	}
}

func (f *fakeSchedulerUsersProvider) Exists(id string) bool {
	_, ok := f.users[id]
	return ok
}

func (f *fakeSchedulerUsersProvider) ListAll() []models.User {
	result := make([]models.User, 0, len(f.users))
	for _, user := range f.users {
		result = append(result, user)
	}
	return result
}

type fakeSchedulerMetadataService struct {
	details   *models.SeriesDetails
	lastQuery models.SeriesDetailsQuery
}

func (f *fakeSchedulerMetadataService) SeriesDetailsLite(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	f.lastQuery = req
	return f.details, nil
}

func (f *fakeSchedulerMetadataService) GetTextPosterURL(string, int64, int64) string { return "" }

func (f *fakeSchedulerMetadataService) MovieDetails(context.Context, models.MovieDetailsQuery) (*models.Title, error) {
	return nil, nil
}

func (f *fakeSchedulerMetadataService) SeriesDetails(context.Context, models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	return f.details, nil
}

func TestExecutePlaylistRefreshClearsAndWarmsCache(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("cache/live", 0755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile("cache/live/source.m3u", []byte("#EXTM3U\n"), 0644); err != nil {
		t.Fatalf("WriteFile(m3u) error = %v", err)
	}
	if err := os.WriteFile("cache/live/source.meta", []byte("{}"), 0644); err != nil {
		t.Fatalf("WriteFile(meta) error = %v", err)
	}
	if err := os.WriteFile("cache/live/keep.txt", []byte("keep"), 0644); err != nil {
		t.Fatalf("WriteFile(txt) error = %v", err)
	}

	warmer := &fakeLivePlaylistWarmer{count: 42}
	svc := &Service{livePlaylistWarmer: warmer}

	result, err := svc.executePlaylistRefresh(config.ScheduledTask{Type: config.ScheduledTaskTypePlaylistRefresh})
	if err != nil {
		t.Fatalf("executePlaylistRefresh() error = %v", err)
	}
	if result.Count != 42 {
		t.Fatalf("result.Count = %d, want warmed channel count 42", result.Count)
	}
	if warmer.calls != 1 {
		t.Fatalf("warmer.calls = %d, want 1", warmer.calls)
	}
	if _, err := os.Stat("cache/live/source.m3u"); !os.IsNotExist(err) {
		t.Fatalf("source.m3u still exists or unexpected stat error: %v", err)
	}
	if _, err := os.Stat("cache/live/source.meta"); !os.IsNotExist(err) {
		t.Fatalf("source.meta still exists or unexpected stat error: %v", err)
	}
	if _, err := os.Stat("cache/live/keep.txt"); err != nil {
		t.Fatalf("keep.txt stat error = %v", err)
	}
}

func TestSimklAllItemsToWatchHistoryParsesMoviesAndEpisodes(t *testing.T) {
	watched := true
	resp := &simkl.AllItemsResponse{
		Movies: []json.RawMessage{
			json.RawMessage(`{"status":"completed","movie":{"title":"Inception","year":2010,"ids":{"imdb":"tt1375666","tmdb":27205}},"last_watched_at":"2026-05-15T12:00:00Z"}`),
		},
		Shows: []json.RawMessage{
			json.RawMessage(`{"status":"watching","show":{"title":"The Show","year":2020,"ids":{"tvdb":12345}},"seasons":[{"number":1,"episodes":[{"number":2,"title":"Pilot","watched_at":"2026-05-15T13:00:00Z"}]}]}`),
		},
	}

	updates := simklAllItemsToWatchHistory(resp, &watched)
	if len(updates) != 2 {
		t.Fatalf("updates len = %d, want 2", len(updates))
	}
	if updates[0].MediaType != "movie" || updates[0].ItemID != "tmdb:movie:27205" {
		t.Fatalf("movie update = %+v", updates[0])
	}
	if updates[1].MediaType != "episode" || updates[1].ItemID != "tvdb:series:12345:s01e02" {
		t.Fatalf("episode update = %+v", updates[1])
	}
}

func TestSimklAllItemsToWatchHistorySkipsWatchingEpisodeWithoutEpisodeWatchedAt(t *testing.T) {
	watched := true
	resp := &simkl.AllItemsResponse{
		Shows: []json.RawMessage{
			json.RawMessage(`{"status":"watching","show":{"title":"Half Man","year":2026,"ids":{"tmdb":257994,"tvdb":446817}},"last_watched_at":"2026-06-26T03:22:48Z","seasons":[{"number":1,"episodes":[{"number":4,"title":"Episode 4"}]}]}`),
		},
	}

	updates := simklAllItemsToWatchHistory(resp, &watched)
	if len(updates) != 0 {
		t.Fatalf("expected in-progress Simkl watching episode to be skipped, got %+v", updates)
	}
}

func TestSimklAllItemsToWatchHistoryKeepsWatchingEpisodeWithEpisodeWatchedAt(t *testing.T) {
	watched := true
	resp := &simkl.AllItemsResponse{
		Shows: []json.RawMessage{
			json.RawMessage(`{"status":"watching","show":{"title":"Half Man","year":2026,"ids":{"tmdb":257994,"tvdb":446817}},"last_watched_at":"2026-06-26T03:22:48Z","seasons":[{"number":1,"episodes":[{"number":3,"title":"Episode 3","watched_at":"2026-06-25T04:38:39Z"}]}]}`),
		},
	}

	updates := simklAllItemsToWatchHistory(resp, &watched)
	if len(updates) != 1 {
		t.Fatalf("updates len = %d, want 1", len(updates))
	}
	if updates[0].ItemID != "tvdb:series:446817:s01e03" {
		t.Fatalf("episode itemID = %q", updates[0].ItemID)
	}
	if updates[0].WatchedAt.Format(time.RFC3339) != "2026-06-25T04:38:39Z" {
		t.Fatalf("watchedAt = %s", updates[0].WatchedAt.Format(time.RFC3339))
	}
}

func TestTraktAbsoluteEpisodeNumberUsesAbsoluteEpisode(t *testing.T) {
	episode := traktAbsoluteEpisodeNumber(7, map[string]string{
		"absoluteEpisode": "1162",
	})

	if episode != 1162 {
		t.Fatalf("expected absolute episode 1162, got %d", episode)
	}
}

func TestEpisodeIDsToSyncIDsUsesEpisodeScopedIDs(t *testing.T) {
	ids := episodeIDsToSyncIDs(map[string]string{
		"tvdb":         "81797",
		"episodeTvdb":  "11700059",
		"episodeTmdb":  "7124432",
		"episodeTrakt": "14100237",
	})

	if ids.TVDB != 11700059 || ids.TMDB != 7124432 || ids.Trakt != 14100237 {
		t.Fatalf("unexpected episode ids: %+v", ids)
	}
}

func TestTraktHistoryItemToUpdateCanonicalizesAbsoluteAnimeEpisode(t *testing.T) {
	watchedAt := time.Date(2026, 5, 23, 3, 45, 0, 0, time.UTC)
	watched := true
	svc := &Service{
		metadataService: &fakeSchedulerMetadataService{
			details: &models.SeriesDetails{
				Seasons: []models.SeriesSeason{
					{
						Number: 23,
						Episodes: []models.SeriesEpisode{
							{
								TVDBID:                11700059,
								Name:                  "A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph",
								SeasonNumber:          23,
								EpisodeNumber:         7,
								AbsoluteEpisodeNumber: 1162,
							},
						},
					},
				},
			},
		},
	}

	update := svc.traktHistoryItemToUpdate(trakt.HistoryItem{
		WatchedAt: watchedAt,
		Type:      "episode",
		Show: &trakt.Show{
			Title: "One Piece",
			Year:  1999,
			IDs: trakt.IDs{
				TVDB: 81797,
				IMDB: "tt0388629",
				TMDB: 37854,
			},
		},
		Episode: &trakt.Episode{
			Season:    23,
			Number:    1162,
			NumberAbs: 1162,
			Title:     "A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph",
			IDs: trakt.IDs{
				TVDB:  11700059,
				TMDB:  7124432,
				Trakt: 14100237,
			},
		},
	}, &watched)

	if update == nil {
		t.Fatal("expected update")
	}
	if update.ItemID != "tvdb:series:81797:s23e07" {
		t.Fatalf("expected canonical item ID, got %q", update.ItemID)
	}
	if update.SeasonNumber != 23 || update.EpisodeNumber != 7 {
		t.Fatalf("expected canonical S23E07, got S%02dE%02d", update.SeasonNumber, update.EpisodeNumber)
	}
	if update.ExternalIDs["absoluteEpisode"] != "1162" {
		t.Fatalf("expected absoluteEpisode to be preserved, got %q", update.ExternalIDs["absoluteEpisode"])
	}
	if update.ExternalIDs["episodeTvdb"] != "11700059" {
		t.Fatalf("expected episodeTvdb to be preserved, got %q", update.ExternalIDs["episodeTvdb"])
	}
}

func TestSimklAllItemsToWatchHistoryCanonicalizesAbsoluteAnimeEpisode(t *testing.T) {
	watched := true
	svc := &Service{
		metadataService: &fakeSchedulerMetadataService{
			details: &models.SeriesDetails{
				Seasons: []models.SeriesSeason{
					{
						Number: 23,
						Episodes: []models.SeriesEpisode{
							{
								TVDBID:                11700059,
								Name:                  "A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph",
								SeasonNumber:          23,
								EpisodeNumber:         7,
								AbsoluteEpisodeNumber: 1162,
							},
						},
					},
				},
			},
		},
	}

	updates := svc.simklAllItemsToWatchHistory(&simkl.AllItemsResponse{
		Anime: []json.RawMessage{
			json.RawMessage(`{"status":"completed","anime":{"title":"One Piece","year":1999,"ids":{"simkl":38636,"imdb":"tt0388629","tmdb":37854,"tvdb":81797}},"seasons":[{"number":1,"episodes":[{"number":1162,"title":"A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph","watched_at":"2026-05-21T18:15:05Z"}]}]}`),
		},
	}, &watched)

	if len(updates) != 1 {
		t.Fatalf("updates len = %d, want 1", len(updates))
	}
	update := updates[0]
	if update.ItemID != "tvdb:series:81797:s23e07" {
		t.Fatalf("expected canonical item ID, got %q", update.ItemID)
	}
	if update.SeasonNumber != 23 || update.EpisodeNumber != 7 {
		t.Fatalf("expected canonical S23E07, got S%02dE%02d", update.SeasonNumber, update.EpisodeNumber)
	}
	if update.ExternalIDs["absoluteEpisode"] != "1162" {
		t.Fatalf("expected absoluteEpisode to be preserved, got %q", update.ExternalIDs["absoluteEpisode"])
	}
	if update.ExternalIDs["simkl"] != "38636" {
		t.Fatalf("expected simkl show id to be preserved, got %q", update.ExternalIDs["simkl"])
	}
}

func TestResolveProfileID(t *testing.T) {
	t.Run("existing profile passes through", func(t *testing.T) {
		svc := &Service{
			usersService: &fakeSchedulerUsersProvider{
				users: map[string]models.User{
					"prof-1": {ID: "prof-1", Name: "Primary Profile"},
				},
			},
		}

		got, err := svc.resolveProfileID("prof-1")
		if err != nil {
			t.Fatalf("resolveProfileID() error = %v", err)
		}
		if got != "prof-1" {
			t.Fatalf("resolveProfileID() = %q, want %q", got, "prof-1")
		}
	})

	t.Run("missing legacy default fails closed at runtime", func(t *testing.T) {
		svc := &Service{
			usersService: &fakeSchedulerUsersProvider{
				users: map[string]models.User{
					"uuid-1": {ID: "uuid-1", Name: "Only Profile"},
				},
			},
		}

		_, err := svc.resolveProfileID(models.DefaultUserID)
		if err == nil || !strings.Contains(err.Error(), `profile "default" not found`) {
			t.Fatalf("resolveProfileID() error = %v, want missing profile error", err)
		}
	})

	t.Run("missing legacy default with named primary still fails at runtime", func(t *testing.T) {
		svc := &Service{
			usersService: &fakeSchedulerUsersProvider{
				users: map[string]models.User{
					"uuid-1": {ID: "uuid-1", Name: "Kids"},
					"uuid-2": {ID: "uuid-2", Name: models.DefaultUserName},
				},
			},
		}

		_, err := svc.resolveProfileID(models.DefaultUserID)
		if err == nil || !strings.Contains(err.Error(), `profile "default" not found`) {
			t.Fatalf("resolveProfileID() error = %v, want missing profile error", err)
		}
	})

	t.Run("unknown non-legacy profile fails", func(t *testing.T) {
		svc := &Service{
			usersService: &fakeSchedulerUsersProvider{
				users: map[string]models.User{
					"uuid-1": {ID: "uuid-1", Name: models.DefaultUserName},
				},
			},
		}

		_, err := svc.resolveProfileID("missing")
		if err == nil {
			t.Fatal("resolveProfileID() error = nil, want error")
		}
		if !strings.Contains(err.Error(), `profile "missing" not found`) {
			t.Fatalf("resolveProfileID() error = %v, want missing profile error", err)
		}
	})
}

func TestMigrateLegacyDefaultTaskProfiles(t *testing.T) {
	path := t.TempDir() + "/settings.json"
	manager := config.NewManager(path)
	settings := config.DefaultSettings()
	settings.ScheduledTasks.Tasks = []config.ScheduledTask{{
		ID:   "task-1",
		Name: "Trakt History",
		Type: config.ScheduledTaskTypeTraktHistorySync,
		Config: map[string]string{
			"profileId":      models.DefaultUserID,
			"traktAccountId": "acct-1",
		},
	}}
	if err := manager.Save(settings); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	svc := NewService(manager, nil, nil, nil)
	svc.SetUsersService(&fakeSchedulerUsersProvider{users: map[string]models.User{
		"uuid-1": {ID: "uuid-1", Name: "Mom"},
	}})

	loaded, err := manager.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got := loaded.ScheduledTasks.Tasks[0].Config["profileId"]; got != "uuid-1" {
		t.Fatalf("migrated profileId = %q, want uuid-1", got)
	}
	if got, err := svc.resolveProfileID("uuid-1"); err != nil || got != "uuid-1" {
		t.Fatalf("resolveProfileID(uuid-1) = %q, %v", got, err)
	}
}

func TestIsNewerWatchState_PrefersExplicitUnwatchedOnTimestampTie(t *testing.T) {
	ts := time.Date(2026, 3, 25, 12, 0, 0, 0, time.UTC)
	watched := &models.WatchHistoryItem{
		ID:        "episode:show:s01e01",
		Watched:   true,
		WatchedAt: ts,
		UpdatedAt: ts,
	}
	unwatched := &models.WatchHistoryItem{
		ID:        "episode:show:s01e01:manual",
		Watched:   false,
		WatchedAt: ts,
		UpdatedAt: ts,
	}

	if !isNewerWatchState(unwatched, watched) {
		t.Fatal("expected explicit unwatched state to win on equal timestamps")
	}
	if isNewerWatchState(watched, unwatched) {
		t.Fatal("expected watched state to lose on equal timestamps against explicit unwatched state")
	}
}

func TestIsNewerWatchState_PrefersNewerTimestamp(t *testing.T) {
	older := &models.WatchHistoryItem{
		ID:        "episode:show:s01e01",
		Watched:   false,
		WatchedAt: time.Date(2026, 3, 24, 12, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 3, 24, 12, 0, 0, 0, time.UTC),
	}
	newer := &models.WatchHistoryItem{
		ID:        "episode:show:s01e01",
		Watched:   true,
		WatchedAt: time.Date(2026, 3, 25, 12, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 3, 25, 12, 0, 0, 0, time.UTC),
	}

	if !isNewerWatchState(newer, older) {
		t.Fatal("expected newer timestamp to win")
	}
	if isNewerWatchState(older, newer) {
		t.Fatal("expected older timestamp to lose")
	}
}

func TestLatestWatchStateForItem_PrefersNewestStateAcrossIDVariants(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	svc := &Service{historyService: historySvc}
	userID := "user-1"
	watched := true
	unwatched := false
	ts := time.Now().UTC().Add(-2 * time.Hour)

	if _, err := historySvc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:100:s03e11",
		Watched:       &watched,
		WatchedAt:     ts,
		SeriesID:      "tmdb:tv:100",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100", "tvdb": "393810"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() watched error = %v", err)
	}

	if _, err := historySvc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:393810:s03e11",
		Watched:       &unwatched,
		SeriesID:      "tvdb:series:393810",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100", "tvdb": "393810"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() unwatched error = %v", err)
	}

	item, err := svc.latestWatchStateForItem(userID, "episode", []string{
		"tmdb:tv:100:s03e11",
		"tvdb:series:393810:s03e11",
	})
	if err != nil {
		t.Fatalf("latestWatchStateForItem() error = %v", err)
	}
	if item == nil {
		t.Fatal("expected a watch state")
	}
	if item.Watched {
		t.Fatal("expected newer explicit unwatched state to win across ID variants")
	}
}

func TestSyncPlaybackFromTrakt_SkipsAlreadyWatchedEpisodeAcrossProviderIDs(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	watchedAt := time.Date(2026, 4, 9, 4, 0, 0, 0, time.UTC)

	if _, err := historySvc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:114868:s01e01",
		Watched:       &watched,
		WatchedAt:     watchedAt,
		SeriesID:      "tmdb:tv:114868",
		SeriesName:    "Record of Ragnarok",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ExternalIDs:   map[string]string{"imdb": "tt13676344", "tmdb": "114868", "tvdb": "393810"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			switch req.URL.Path {
			case "/sync/playback/movies":
				body = `[]`
			case "/sync/playback/episodes":
				body = `[{"id":99,"progress":18.3,"paused_at":"` + watchedAt.Add(10*time.Minute).Format(time.RFC3339) + `","type":"episode","show":{"title":"Record of Ragnarok","ids":{"tvdb":393810,"tmdb":114868,"imdb":"tt13676344"}},"episode":{"season":1,"number":1,"title":"Thor's Hammer"}}]`
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	})
	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	if _, err := svc.syncPlaybackFromTrakt(&config.TraktAccount{AccessToken: "token"}, userID, nil); err != nil {
		t.Fatalf("syncPlaybackFromTrakt() error = %v", err)
	}

	progress, err := historySvc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 0 {
		t.Fatalf("expected stale Trakt playback import to be skipped, got %d progress rows", len(progress))
	}
}

func TestSyncPlaybackFromTrakt_HiddenProgressSameResumePointStaysHidden(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	seriesID := "tvdb:series:75545"
	pausedAt := time.Date(2026, 3, 20, 14, 50, 20, 0, time.UTC)

	if _, err := historySvc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         seriesID + ":s01e12",
		PercentWatched: 8.062,
		Timestamp:      pausedAt,
		IsPaused:       true,
		SeriesID:       seriesID,
		SeriesName:     "Invader ZIM",
		SeasonNumber:   1,
		EpisodeNumber:  12,
		ExternalIDs:    map[string]string{"imdb": "tt0235923", "tmdb": "3793", "tvdb": "75545"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}
	if err := historySvc.HideFromContinueWatching(userID, seriesID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	deletedPlaybackItems := 0
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			statusCode := http.StatusOK
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/movies":
				body = `[]`
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/episodes":
				body = `[{"id":99,"progress":8.1,"paused_at":"2026-04-09T11:44:11Z","type":"episode","show":{"title":"Invader ZIM","ids":{"tvdb":75545,"tmdb":3793,"imdb":"tt0235923"}},"episode":{"season":1,"number":12,"title":"A Room with a Moose"}}]`
			case req.Method == http.MethodDelete && req.URL.Path == "/sync/playback/99":
				deletedPlaybackItems++
				statusCode = http.StatusNoContent
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	if _, err := svc.syncPlaybackFromTrakt(&config.TraktAccount{AccessToken: "token"}, userID, nil); err != nil {
		t.Fatalf("syncPlaybackFromTrakt() error = %v", err)
	}

	progress, err := historySvc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	hiddenCount := 0
	for _, p := range progress {
		if p.HiddenFromContinueWatching {
			hiddenCount++
		}
	}
	if hiddenCount == 0 {
		t.Fatalf("expected hidden progress rows to stay hidden, got %+v", progress)
	}
	if deletedPlaybackItems != 1 {
		t.Fatalf("expected stale hidden Trakt playback item to be deleted, got %d deletes", deletedPlaybackItems)
	}
}

func TestSyncPlaybackFromTrakt_HiddenMarkerBlocksOlderResumeImport(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	seriesID := "tvdb:series:81189"
	if err := historySvc.HideFromContinueWatching(userID, seriesID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	deletedPlaybackItems := 0
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			statusCode := http.StatusOK
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/movies":
				body = `[]`
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/episodes":
				body = `[{"id":99,"progress":45.0,"paused_at":"2026-02-28T18:15:47Z","type":"episode","show":{"title":"Breaking Bad","ids":{"tvdb":81189,"tmdb":1396,"imdb":"tt0903747"}},"episode":{"season":1,"number":1,"title":"Pilot"}}]`
			case req.Method == http.MethodDelete && req.URL.Path == "/sync/playback/99":
				deletedPlaybackItems++
				statusCode = http.StatusNoContent
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	if _, err := svc.syncPlaybackFromTrakt(&config.TraktAccount{AccessToken: "token"}, userID, nil); err != nil {
		t.Fatalf("syncPlaybackFromTrakt() error = %v", err)
	}

	progress, err := historySvc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 1 {
		t.Fatalf("expected hidden marker to remain as the only row, got %d rows", len(progress))
	}
	if progress[0].ItemID != seriesID || !progress[0].HiddenFromContinueWatching {
		t.Fatalf("expected hidden marker for %s to remain, got %+v", seriesID, progress[0])
	}
	if deletedPlaybackItems != 1 {
		t.Fatalf("expected stale hidden Trakt playback item to be deleted, got %d deletes", deletedPlaybackItems)
	}
}

func TestSyncPlaybackFromTrakt_HiddenCrossProviderSeriesMarkerDeletesOlderResume(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	progressAt := time.Date(2026, 6, 12, 17, 30, 0, 0, time.UTC)
	if _, err := historySvc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         "tvdb:series:401003:s01e02",
		SeriesID:       "tmdb:tv:124364",
		SeasonNumber:   1,
		EpisodeNumber:  2,
		PercentWatched: 12,
		Timestamp:      progressAt,
		IsPaused:       true,
		ExternalIDs:    map[string]string{"imdb": "tt9813792", "tmdb": "124364", "tvdb": "401003"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}
	if err := historySvc.HideFromContinueWatching(userID, "tmdb:tv:124364"); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	deletedPlaybackItems := 0
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			statusCode := http.StatusOK
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/movies":
				body = `[]`
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/episodes":
				body = `[{"id":99,"progress":18.0,"paused_at":"2026-06-12T17:31:00Z","type":"episode","show":{"title":"FROM","ids":{"tvdb":401003,"tmdb":124364,"imdb":"tt9813792"}},"episode":{"season":1,"number":2,"title":"The Way Things Are Now","ids":{"tvdb":8808274}}}]`
			case req.Method == http.MethodDelete && req.URL.Path == "/sync/playback/99":
				deletedPlaybackItems++
				statusCode = http.StatusNoContent
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	if _, err := svc.syncPlaybackFromTrakt(&config.TraktAccount{AccessToken: "token"}, userID, nil); err != nil {
		t.Fatalf("syncPlaybackFromTrakt() error = %v", err)
	}

	progress, err := historySvc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	foundMarker := false
	for _, p := range progress {
		if p.ItemID == "tmdb:tv:124364" && p.SeriesID == "tmdb:tv:124364" && p.HiddenFromContinueWatching {
			foundMarker = true
			break
		}
	}
	if !foundMarker {
		t.Fatalf("expected cross-provider hidden marker to remain, got %+v", progress)
	}
	if deletedPlaybackItems != 1 {
		t.Fatalf("expected hidden Trakt playback item to be deleted, got %d deletes", deletedPlaybackItems)
	}
}

func TestSyncPlaybackFromTrakt_HiddenMovieMarkerDeletesOlderTraktPlayback(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	movieID := "tvdb:movie:674"
	if err := historySvc.HideFromContinueWatching(userID, movieID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	deletedPlaybackItems := 0
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			statusCode := http.StatusOK
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/movies":
				body = `[{"id":99,"progress":80.0,"paused_at":"2026-02-28T18:15:47Z","type":"movie","movie":{"title":"Sing","year":2016,"ids":{"tvdb":674,"tmdb":335797,"imdb":"tt3470600","trakt":216570}}}]`
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/episodes":
				body = `[]`
			case req.Method == http.MethodDelete && req.URL.Path == "/sync/playback/99":
				deletedPlaybackItems++
				statusCode = http.StatusNoContent
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	if _, err := svc.syncPlaybackFromTrakt(&config.TraktAccount{AccessToken: "token"}, userID, nil); err != nil {
		t.Fatalf("syncPlaybackFromTrakt() error = %v", err)
	}

	progress, err := historySvc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 1 {
		t.Fatalf("expected hidden marker to remain as the only row, got %d rows", len(progress))
	}
	if progress[0].ItemID != movieID || !progress[0].HiddenFromContinueWatching {
		t.Fatalf("expected hidden movie marker for %s to remain, got %+v", movieID, progress[0])
	}
	if deletedPlaybackItems != 1 {
		t.Fatalf("expected stale hidden movie playback item to be deleted from Trakt, got %d deletes", deletedPlaybackItems)
	}
}

func TestBidirectionalPlaybackPullSkipsSameCycleExport(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	localTime := time.Date(2026, 5, 21, 16, 50, 17, 0, time.UTC)
	remoteTime := localTime.Add(10 * time.Minute)

	if _, err := historySvc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "tvdb:movie:674",
		MovieName:      "Sing",
		Position:       300,
		Duration:       6000,
		PercentWatched: 5.0,
		Timestamp:      localTime,
		IsPaused:       true,
		ExternalIDs:    map[string]string{"imdb": "tt3470600", "tvdb": "674"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	scrobblePosts := 0
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/movies":
				body = `[{"id":99,"progress":80.0,"paused_at":"` + remoteTime.Format(time.RFC3339) + `","type":"movie","movie":{"title":"Sing","year":2016,"ids":{"tvdb":674,"tmdb":335797,"imdb":"tt3470600","trakt":216570}}}]`
			case req.Method == http.MethodGet && req.URL.Path == "/sync/playback/episodes":
				body = `[]`
			case req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/scrobble/"):
				scrobblePosts++
				body = `{"action":"pause"}`
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	importedKeys, err := svc.syncPlaybackFromTrakt(&config.TraktAccount{AccessToken: "token"}, userID, nil)
	if err != nil {
		t.Fatalf("syncPlaybackFromTrakt() error = %v", err)
	}
	if !importedKeys["movie:tvdb:movie:674"] || !importedKeys["movie:tt3470600"] {
		t.Fatalf("expected imported keys to include local and imdb variants, got %+v", importedKeys)
	}

	progress, err := historySvc.GetPlaybackProgress(userID, "movie", "tvdb:movie:674")
	if err != nil {
		t.Fatalf("GetPlaybackProgress() error = %v", err)
	}
	if progress == nil || progress.PercentWatched != 80.0 {
		t.Fatalf("expected Trakt progress to update local row to 80%%, got %+v", progress)
	}

	if _, err := svc.syncPlaybackToTrakt(&config.TraktAccount{AccessToken: "token"}, userID, importedKeys); err != nil {
		t.Fatalf("syncPlaybackToTrakt() error = %v", err)
	}
	if scrobblePosts != 0 {
		t.Fatalf("expected same-cycle imported progress not to be exported, got %d scrobble posts", scrobblePosts)
	}
}

func TestSyncPlaybackToTrakt_HighIncompleteProgressUsesPause(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	if _, err := historySvc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         "tvdb:series:78419:s56e05",
		SeriesID:       "tvdb:series:78419",
		SeriesName:     "Sesame Street",
		EpisodeName:    "Elmo's Toy Swap",
		SeasonNumber:   56,
		EpisodeNumber:  5,
		Position:       1577,
		Duration:       1800,
		PercentWatched: 87.6,
		Timestamp:      time.Date(2026, 5, 21, 17, 35, 0, 0, time.UTC),
		IsPaused:       true,
		ExternalIDs: map[string]string{
			"tvdb": "78419",
			"imdb": "tt0063951",
		},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	pausePosts := 0
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost {
				t.Fatalf("unexpected method %s", req.Method)
			}
			switch req.URL.Path {
			case "/scrobble/pause":
				pausePosts++
				return jsonResponse(http.StatusOK, `{"action":"pause"}`), nil
			case "/scrobble/stop":
				t.Fatal("scheduled playback sync must not scrobble stop for incomplete progress")
			case "/sync/history":
				t.Fatal("incomplete progress must not be exported as watched history")
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return nil, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	if _, err := svc.syncPlaybackToTrakt(&config.TraktAccount{AccessToken: "token"}, userID, nil); err != nil {
		t.Fatalf("syncPlaybackToTrakt() error = %v", err)
	}
	if pausePosts != 1 {
		t.Fatalf("expected one scrobble/pause call, got %d", pausePosts)
	}
}

func TestSyncLocalHistoryToTrakt_SkipsCrossProviderMovieAlreadyOnTrakt(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	watchedAt := time.Date(2026, 4, 9, 11, 44, 0, 0, time.UTC)

	if _, err := historySvc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:   "movie",
		ItemID:      "tvdb:movie:370",
		Name:        "Ponyo",
		Watched:     &watched,
		WatchedAt:   watchedAt,
		ExternalIDs: map[string]string{"tvdb": "370", "imdb": "tt0876563"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	addToHistoryCalled := false
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/users/me/history" {
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected method %s", req.Method)
				}
				resp := jsonResponse(http.StatusOK, `[{"id":1,"watched_at":"2026-04-09T11:44:00Z","type":"movie","movie":{"title":"Ponyo","year":2008,"ids":{"trakt":7217,"tmdb":12429,"imdb":"tt0876563"}}}]`)
				resp.Header.Set("X-Pagination-Item-Count", "1")
				return resp, nil
			}
			if req.URL.Path != "/sync/history" {
				t.Fatalf("unexpected path %s", req.URL.Path)
				return nil, nil
			}
			if req.Method == http.MethodPost {
				addToHistoryCalled = true
				return jsonResponse(http.StatusOK, `{"added":{"movies":0,"episodes":0}}`), nil
			}
			t.Fatalf("unexpected method %s", req.Method)
			return nil, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	result, err := svc.syncLocalHistoryToTrakt(config.ScheduledTask{}, &config.TraktAccount{AccessToken: "token"}, userID, false)
	if err != nil {
		t.Fatalf("syncLocalHistoryToTrakt() error = %v", err)
	}

	if result.Count != 0 {
		t.Fatalf("expected no export for cross-provider duplicate movie, got Count=%d", result.Count)
	}
	if addToHistoryCalled {
		t.Fatal("expected AddToHistory to be skipped when Trakt already has the same movie under another provider ID")
	}
}

func TestSyncLocalHistoryToTrakt_RemovesNewerLocalUnwatchFromTrakt(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	unwatched := false
	watchedAt := time.Date(2026, 6, 12, 17, 40, 0, 0, time.UTC)
	unwatchedAt := time.Date(2026, 6, 12, 17, 40, 35, 0, time.UTC)

	if _, err := historySvc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:124364:s01e01",
		Name:          "Long Day's Journey Into Night",
		Watched:       &watched,
		WatchedAt:     watchedAt,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "tmdb:tv:124364",
		SeriesName:    "FROM",
		ExternalIDs: map[string]string{
			"tmdb":        "124364",
			"tvdb":        "401003",
			"imdb":        "tt9813792",
			"episodeTvdb": "8808273",
		},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory(watched) error = %v", err)
	}
	if _, err := historySvc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:124364:s01e01",
		Name:          "Long Day's Journey Into Night",
		Watched:       &unwatched,
		WatchedAt:     unwatchedAt,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "tmdb:tv:124364",
		SeriesName:    "FROM",
		ExternalIDs: map[string]string{
			"tmdb":        "124364",
			"tvdb":        "401003",
			"imdb":        "tt9813792",
			"episodeTvdb": "8808273",
		},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory(unwatched) error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	removeCalled := false
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/users/me/history":
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected method %s", req.Method)
				}
				resp := jsonResponse(http.StatusOK, `[{"id":1,"watched_at":"2026-06-12T17:40:00Z","type":"episode","episode":{"season":1,"number":1,"title":"Long Day's Journey Into Night","ids":{"tvdb":8808273}},"show":{"title":"FROM","year":2022,"ids":{"tmdb":124364,"tvdb":401003,"imdb":"tt9813792"}}}]`)
				resp.Header.Set("X-Pagination-Item-Count", "1")
				return resp, nil
			case "/sync/history/remove":
				if req.Method != http.MethodPost {
					t.Fatalf("unexpected method %s", req.Method)
				}
				removeCalled = true
				var body trakt.SyncHistoryRequest
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatalf("decode remove body: %v", err)
				}
				if len(body.Shows) != 1 || body.Shows[0].IDs.TVDB != 401003 {
					t.Fatalf("unexpected remove shows: %+v", body.Shows)
				}
				if len(body.Shows[0].Seasons) != 1 || body.Shows[0].Seasons[0].Number != 1 {
					t.Fatalf("unexpected remove seasons: %+v", body.Shows[0].Seasons)
				}
				episodes := body.Shows[0].Seasons[0].Episodes
				if len(episodes) != 1 || episodes[0].Number != 1 || episodes[0].IDs.TVDB != 8808273 {
					t.Fatalf("unexpected remove episodes: %+v", episodes)
				}
				return jsonResponse(http.StatusOK, `{"deleted":{"movies":0,"episodes":1},"not_found":{"movies":[],"shows":[]}}`), nil
			case "/sync/history":
				t.Fatal("unwatched item must not be re-added to Trakt history")
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return nil, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	result, err := svc.syncLocalHistoryToTrakt(config.ScheduledTask{}, &config.TraktAccount{AccessToken: "token"}, userID, false)
	if err != nil {
		t.Fatalf("syncLocalHistoryToTrakt() error = %v", err)
	}
	if result.Count != 1 {
		t.Fatalf("result.Count = %d, want 1", result.Count)
	}
	if !removeCalled {
		t.Fatal("expected Trakt history removal for newer local unwatch")
	}
}

func TestSyncLocalHistoryToTrakt_DoesNotRemoveNewerTraktRewatch(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	unwatched := false
	watchedAt := time.Date(2026, 6, 12, 17, 40, 0, 0, time.UTC)
	unwatchedAt := time.Date(2026, 6, 12, 17, 40, 35, 0, time.UTC)

	update := models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:124364:s01e01",
		Name:          "Long Day's Journey Into Night",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "tmdb:tv:124364",
		SeriesName:    "FROM",
		ExternalIDs: map[string]string{
			"tmdb":        "124364",
			"tvdb":        "401003",
			"imdb":        "tt9813792",
			"episodeTvdb": "8808273",
		},
	}
	update.Watched = &watched
	update.WatchedAt = watchedAt
	if _, err := historySvc.UpdateWatchHistory(userID, update); err != nil {
		t.Fatalf("UpdateWatchHistory(watched) error = %v", err)
	}
	update.Watched = &unwatched
	update.WatchedAt = unwatchedAt
	if _, err := historySvc.UpdateWatchHistory(userID, update); err != nil {
		t.Fatalf("UpdateWatchHistory(unwatched) error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/users/me/history":
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected method %s", req.Method)
				}
				resp := jsonResponse(http.StatusOK, `[{"id":1,"watched_at":"2026-06-12T17:41:00Z","type":"episode","episode":{"season":1,"number":1,"title":"Long Day's Journey Into Night","ids":{"tvdb":8808273}},"show":{"title":"FROM","year":2022,"ids":{"tmdb":124364,"tvdb":401003,"imdb":"tt9813792"}}}]`)
				resp.Header.Set("X-Pagination-Item-Count", "1")
				return resp, nil
			case "/sync/history/remove":
				t.Fatal("newer Trakt rewatch must not be removed")
			case "/sync/history":
				t.Fatal("unwatched item must not be re-added to Trakt history")
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return nil, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	result, err := svc.syncLocalHistoryToTrakt(config.ScheduledTask{}, &config.TraktAccount{AccessToken: "token"}, userID, false)
	if err != nil {
		t.Fatalf("syncLocalHistoryToTrakt() error = %v", err)
	}
	if result.Count != 0 {
		t.Fatalf("result.Count = %d, want 0", result.Count)
	}
}

func TestSyncLocalHistoryToTrakt_ExportsTMDBOnlyEpisode(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	watchedAt := time.Date(2026, 6, 12, 18, 15, 0, 0, time.UTC)
	if _, err := historySvc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:124364:s01e01",
		Name:          "Long Day's Journey Into Night",
		Watched:       &watched,
		WatchedAt:     watchedAt,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "tmdb:tv:124364",
		SeriesName:    "FROM",
		ExternalIDs: map[string]string{
			"tmdb":        "124364",
			"imdb":        "tt9813792",
			"episodeTmdb": "4244886",
		},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	addCalled := false
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/users/me/history":
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected method %s", req.Method)
				}
				resp := jsonResponse(http.StatusOK, `[]`)
				resp.Header.Set("X-Pagination-Item-Count", "0")
				return resp, nil
			case "/sync/history":
				if req.Method != http.MethodPost {
					t.Fatalf("unexpected method %s", req.Method)
				}
				addCalled = true
				var body trakt.SyncHistoryRequest
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatalf("decode add body: %v", err)
				}
				if len(body.Shows) != 1 {
					t.Fatalf("expected one show in add body, got %+v", body.Shows)
				}
				if body.Shows[0].IDs.TMDB != 124364 || body.Shows[0].IDs.TVDB != 0 || body.Shows[0].IDs.IMDB != "tt9813792" {
					t.Fatalf("unexpected show IDs in add body: %+v", body.Shows[0].IDs)
				}
				if len(body.Shows[0].Seasons) != 1 || body.Shows[0].Seasons[0].Number != 1 {
					t.Fatalf("unexpected seasons in add body: %+v", body.Shows[0].Seasons)
				}
				episodes := body.Shows[0].Seasons[0].Episodes
				if len(episodes) != 1 || episodes[0].Number != 1 || episodes[0].IDs.TMDB != 4244886 {
					t.Fatalf("unexpected episodes in add body: %+v", episodes)
				}
				return jsonResponse(http.StatusCreated, `{"added":{"movies":0,"episodes":1}}`), nil
			case "/sync/history/remove":
				t.Fatal("watched tmdb-only episode must not be removed from Trakt")
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return nil, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	result, err := svc.syncLocalHistoryToTrakt(config.ScheduledTask{}, &config.TraktAccount{AccessToken: "token"}, userID, false)
	if err != nil {
		t.Fatalf("syncLocalHistoryToTrakt() error = %v", err)
	}
	if result.Count != 1 {
		t.Fatalf("result.Count = %d, want 1", result.Count)
	}
	if !addCalled {
		t.Fatal("expected tmdb-only episode to be exported to Trakt")
	}
}

func TestSyncLocalHistoryToTrakt_RemovesTMDBOnlyEpisodeUnwatch(t *testing.T) {
	dir := t.TempDir()
	historySvc, err := history.NewService(dir)
	if err != nil {
		t.Fatalf("history.NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	unwatched := false
	watchedAt := time.Date(2026, 6, 12, 18, 15, 0, 0, time.UTC)
	unwatchedAt := time.Date(2026, 6, 12, 18, 20, 0, 0, time.UTC)
	update := models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:124364:s01e01",
		Name:          "Long Day's Journey Into Night",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "tmdb:tv:124364",
		SeriesName:    "FROM",
		ExternalIDs: map[string]string{
			"tmdb":        "124364",
			"imdb":        "tt9813792",
			"episodeTmdb": "4244886",
		},
	}
	update.Watched = &watched
	update.WatchedAt = watchedAt
	if _, err := historySvc.UpdateWatchHistory(userID, update); err != nil {
		t.Fatalf("UpdateWatchHistory(watched) error = %v", err)
	}
	update.Watched = &unwatched
	update.WatchedAt = unwatchedAt
	if _, err := historySvc.UpdateWatchHistory(userID, update); err != nil {
		t.Fatalf("UpdateWatchHistory(unwatched) error = %v", err)
	}

	origURL := trakt.GetBaseURLForTest()
	trakt.SetBaseURLForTest("https://trakt.example")
	defer trakt.SetBaseURLForTest(origURL)

	removeCalled := false
	traktClient := trakt.NewClient("id", "secret")
	traktClient.SetHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/users/me/history":
				if req.Method != http.MethodGet {
					t.Fatalf("unexpected method %s", req.Method)
				}
				resp := jsonResponse(http.StatusOK, `[{"id":1,"watched_at":"2026-06-12T18:15:00Z","type":"episode","episode":{"season":1,"number":1,"title":"Long Day's Journey Into Night","ids":{"tmdb":4244886}},"show":{"title":"FROM","year":2022,"ids":{"tmdb":124364,"imdb":"tt9813792"}}}]`)
				resp.Header.Set("X-Pagination-Item-Count", "1")
				return resp, nil
			case "/sync/history/remove":
				if req.Method != http.MethodPost {
					t.Fatalf("unexpected method %s", req.Method)
				}
				removeCalled = true
				var body trakt.SyncHistoryRequest
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatalf("decode remove body: %v", err)
				}
				if len(body.Shows) != 1 {
					t.Fatalf("expected one show in remove body, got %+v", body.Shows)
				}
				if body.Shows[0].IDs.TMDB != 124364 || body.Shows[0].IDs.TVDB != 0 || body.Shows[0].IDs.IMDB != "tt9813792" {
					t.Fatalf("unexpected show IDs in remove body: %+v", body.Shows[0].IDs)
				}
				if len(body.Shows[0].Seasons) != 1 || body.Shows[0].Seasons[0].Number != 1 {
					t.Fatalf("unexpected seasons in remove body: %+v", body.Shows[0].Seasons)
				}
				episodes := body.Shows[0].Seasons[0].Episodes
				if len(episodes) != 1 || episodes[0].Number != 1 || episodes[0].IDs.TMDB != 4244886 {
					t.Fatalf("unexpected episodes in remove body: %+v", episodes)
				}
				return jsonResponse(http.StatusOK, `{"deleted":{"movies":0,"episodes":1},"not_found":{"movies":[],"shows":[]}}`), nil
			case "/sync/history":
				t.Fatal("unwatched tmdb-only episode must not be re-added to Trakt")
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return nil, nil
		}),
	})

	svc := &Service{
		historyService: historySvc,
		traktClient:    traktClient,
	}

	result, err := svc.syncLocalHistoryToTrakt(config.ScheduledTask{}, &config.TraktAccount{AccessToken: "token"}, userID, false)
	if err != nil {
		t.Fatalf("syncLocalHistoryToTrakt() error = %v", err)
	}
	if result.Count != 1 {
		t.Fatalf("result.Count = %d, want 1", result.Count)
	}
	if !removeCalled {
		t.Fatal("expected tmdb-only episode unwatch to remove Trakt history")
	}
}

func TestTraktShowKeyForItemGroupsByStrongestProvider(t *testing.T) {
	tvdbOnlyKey, tvdbOnlyIDs, ok := traktShowKeyForItem(models.WatchHistoryItem{
		MediaType:   "episode",
		ExternalIDs: map[string]string{"tvdb": "401003"},
	})
	if !ok {
		t.Fatal("expected tvdb-only item to be addressable")
	}
	withTMDBKey, withTMDBIDs, ok := traktShowKeyForItem(models.WatchHistoryItem{
		MediaType:   "episode",
		ExternalIDs: map[string]string{"tvdb": "401003", "tmdb": "124364", "imdb": "tt9813792"},
	})
	if !ok {
		t.Fatal("expected tvdb+tmdb item to be addressable")
	}
	if tvdbOnlyKey != withTMDBKey {
		t.Fatalf("expected same grouping key for tvdb aliases, got %+v and %+v", tvdbOnlyKey, withTMDBKey)
	}
	if tvdbOnlyIDs.TVDB != 401003 || tvdbOnlyIDs.TMDB != 0 {
		t.Fatalf("unexpected tvdb-only sync IDs: %+v", tvdbOnlyIDs)
	}
	if withTMDBIDs.TVDB != 401003 || withTMDBIDs.TMDB != 124364 || withTMDBIDs.IMDB != "tt9813792" {
		t.Fatalf("unexpected tvdb+tmdb sync IDs: %+v", withTMDBIDs)
	}

	tmdbOnlyKey, tmdbOnlyIDs, ok := traktShowKeyForItem(models.WatchHistoryItem{
		MediaType:   "episode",
		ExternalIDs: map[string]string{"tmdb": "124364", "imdb": "tt9813792"},
	})
	if !ok {
		t.Fatal("expected tmdb-only item to be addressable")
	}
	if tmdbOnlyKey != (showKey{tmdbID: 124364}) {
		t.Fatalf("unexpected tmdb-only grouping key: %+v", tmdbOnlyKey)
	}
	if tmdbOnlyIDs.TVDB != 0 || tmdbOnlyIDs.TMDB != 124364 || tmdbOnlyIDs.IMDB != "tt9813792" {
		t.Fatalf("unexpected tmdb-only sync IDs: %+v", tmdbOnlyIDs)
	}
}

func TestExecuteLocalMediaScan_AllLibraries(t *testing.T) {
	scanner := &fakeLocalMediaScanner{
		libraries: []models.LocalMediaLibrary{
			{ID: "lib-1", Name: "Movies"},
			{ID: "lib-2", Name: "Shows"},
		},
		summaries: map[string]models.LocalMediaScanSummary{
			"lib-1": {Discovered: 10, Matched: 8, LowConfidence: 1, Unmatched: 1},
			"lib-2": {Discovered: 20, Matched: 18, LowConfidence: 1, Unmatched: 1},
		},
	}
	svc := &Service{localMediaService: scanner}

	result, err := svc.executeLocalMediaScan(config.ScheduledTask{
		Config: map[string]string{
			"libraryId": config.ScheduledTaskLocalMediaAllLibraries,
		},
	})
	if err != nil {
		t.Fatalf("executeLocalMediaScan() error = %v", err)
	}
	if got, want := len(scanner.scanned), 2; got != want {
		t.Fatalf("scanned %d libraries, want %d", got, want)
	}
	if scanner.scanned[0] != "lib-1" || scanner.scanned[1] != "lib-2" {
		t.Fatalf("scan order = %v, want [lib-1 lib-2]", scanner.scanned)
	}
	if result.Count != 30 {
		t.Fatalf("result.Count = %d, want 30", result.Count)
	}
	if !strings.Contains(result.Message, "completed for 2 of 2 libraries") {
		t.Fatalf("result.Message = %q, want aggregated all-libraries summary", result.Message)
	}
}

func TestCheckAndRunTasks_PeriodicPlexWatchlistSync(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := tmpDir + "/settings.json"
	manager := config.NewManager(configPath)

	lastRunAt := time.Now().UTC().Add(-10 * time.Minute)
	settings := config.DefaultSettings()
	settings.Plex.Accounts = []config.PlexAccount{
		{
			ID:        "plex-account-1",
			Name:      "Test Plex",
			AuthToken: "plex-token",
		},
	}
	settings.ScheduledTasks.Tasks = []config.ScheduledTask{
		{
			ID:        "plex-task-1",
			Type:      config.ScheduledTaskTypePlexWatchlistSync,
			Name:      "Plex Watchlist",
			Enabled:   true,
			Frequency: config.ScheduledTaskFrequency5Min,
			Config: map[string]string{
				"plexAccountId":  "plex-account-1",
				"profileId":      "profile-1",
				"syncDirection":  "source_to_target",
				"deleteBehavior": "additive",
			},
			LastRunAt:  &lastRunAt,
			LastStatus: config.ScheduledTaskStatusPending,
			CreatedAt:  time.Now().UTC().Add(-time.Hour),
		},
	}
	if err := manager.Save(settings); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	watchlistSvc, err := watchlist.NewService(tmpDir)
	if err != nil {
		t.Fatalf("watchlist.NewService() error = %v", err)
	}

	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/sections/watchlist/all":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"size": 1,
					"totalSize": 1,
					"offset": 0,
					"Metadata": [
						{
							"ratingKey": "rk-1",
							"guid": "plex://movie/abc123",
							"type": "movie",
							"title": "The Test Movie",
							"year": 2024,
							"thumb": "/thumb/1",
							"art": "/art/1"
						}
					]
				}
			}`), nil
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/metadata/rk-1":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"Metadata": [
						{
							"guid": "plex://movie/abc123",
							"Guid": [
								{"id": "tmdb://12345"},
								{"id": "imdb://tt1234567"}
							]
						}
					]
				}
			}`), nil
		default:
			return nil, io.EOF
		}
	})
	defer func() {
		http.DefaultTransport = origTransport
	}()

	svc := NewService(manager, plex.NewClient("test-client"), trakt.NewClient("", ""), watchlistSvc)
	svc.checkAndRunTasks()
	svc.wg.Wait()

	updated, err := manager.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	task := updated.ScheduledTasks.Tasks[0]
	if task.LastRunAt == nil {
		t.Fatal("expected LastRunAt to be updated")
	}
	if task.LastStatus != config.ScheduledTaskStatusSuccess {
		t.Fatalf("LastStatus = %q, want %q", task.LastStatus, config.ScheduledTaskStatusSuccess)
	}
	if task.ItemsImported != 1 {
		t.Fatalf("ItemsImported = %d, want 1", task.ItemsImported)
	}

	items, err := watchlistSvc.List("profile-1")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	if items[0].ID != "tmdb:movie:12345" {
		t.Fatalf("item ID = %q, want %q", items[0].ID, "tmdb:movie:12345")
	}
	if items[0].SyncSource != "plex:plex-account-1:plex-task-1" {
		t.Fatalf("SyncSource = %q, want %q", items[0].SyncSource, "plex:plex-account-1:plex-task-1")
	}
}

func TestSyncBidirectional_ResolvesPlexIDFromExternalIDsForLocalExport(t *testing.T) {
	tmpDir := t.TempDir()
	watchlistSvc, err := watchlist.NewService(tmpDir)
	if err != nil {
		t.Fatalf("watchlist.NewService() error = %v", err)
	}

	if _, err := watchlistSvc.AddOrUpdate("profile-1", models.WatchlistUpsert{
		ID:        "tvdb:movie:285",
		MediaType: "movie",
		Name:      "Aladdin",
		Year:      1992,
		ExternalIDs: map[string]string{
			"imdb": "tt0103639",
			"tmdb": "812",
			"tvdb": "285",
		},
	}); err != nil {
		t.Fatalf("AddOrUpdate() error = %v", err)
	}

	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/sections/watchlist/all":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"size": 0,
					"totalSize": 0,
					"offset": 0,
					"Metadata": []
				}
			}`), nil
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/search":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"SearchResults": [
						{
							"id": "external",
							"title": "More Ways To Watch",
							"SearchResult": [
								{
									"score": 0.98,
									"Metadata": {
										"ratingKey": "plex-aladdin-1",
										"guid": "plex://movie/abc123",
										"type": "movie",
										"title": "Aladdin",
										"year": 1992
									}
								}
							]
						}
					]
				}
			}`), nil
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/metadata/plex-aladdin-1":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"Metadata": [
						{
							"guid": "plex://movie/abc123",
							"Guid": [
								{"id": "tmdb://812"},
								{"id": "imdb://tt0103639"},
								{"id": "tvdb://285"}
							]
						}
					]
				}
			}`), nil
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/actions/addToWatchlist":
			if got := req.URL.Query().Get("ratingKey"); got != "plex-aladdin-1" {
				t.Fatalf("ratingKey = %q, want %q", got, "plex-aladdin-1")
			}
			return jsonResponse(http.StatusOK, `{}`), nil
		default:
			return nil, io.EOF
		}
	})
	defer func() {
		http.DefaultTransport = origTransport
	}()

	svc := &Service{
		plexClient:       plex.NewClient("test-client"),
		watchlistService: watchlistSvc,
	}

	result, err := svc.syncBidirectional("plex-token", "profile-1", "plex:test:task", "additive", "source_wins", nil, false)
	if err != nil {
		t.Fatalf("syncBidirectional() error = %v", err)
	}
	if result.Count != 1 {
		t.Fatalf("result.Count = %d, want 1", result.Count)
	}
}

func TestSyncBidirectional_EnrichesPlexOnlyIdentityAndMergesDuplicate(t *testing.T) {
	tmpDir := t.TempDir()
	watchlistSvc, err := watchlist.NewService(tmpDir)
	if err != nil {
		t.Fatalf("watchlist.NewService() error = %v", err)
	}
	if _, err := watchlistSvc.AddOrUpdate("profile-1", models.WatchlistUpsert{
		ID:        "tmdb:tv:196322",
		MediaType: "series",
		Name:      "Dark Matter",
		Year:      2024,
		ExternalIDs: map[string]string{
			"tmdb": "196322",
		},
		Status: "released",
	}); err != nil {
		t.Fatalf("seed canonical item: %v", err)
	}
	if _, err := watchlistSvc.AddOrUpdate("profile-1", models.WatchlistUpsert{
		ID:        "5fd2a1b82de5fd002dd4c7b1",
		MediaType: "series",
		Name:      "Dark Matter (2024)",
		Year:      2024,
		ExternalIDs: map[string]string{
			"plex": "5fd2a1b82de5fd002dd4c7b1",
		},
	}); err != nil {
		t.Fatalf("seed Plex-only duplicate: %v", err)
	}

	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/sections/watchlist/all":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"size": 1,
					"totalSize": 1,
					"Metadata": [{
						"ratingKey": "5fd2a1b82de5fd002dd4c7b1",
						"guid": "plex://show/5fd2a1b82de5fd002dd4c7b1",
						"type": "show",
						"title": "Dark Matter (2024)",
						"year": 2024
					}]
				}
			}`), nil
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/metadata/5fd2a1b82de5fd002dd4c7b1":
			return jsonResponse(http.StatusOK, `{"MediaContainer":{"Metadata":[{"guid":"plex://show/5fd2a1b82de5fd002dd4c7b1"}]}}`), nil
		default:
			t.Fatalf("unexpected Plex request: %s", req.URL)
			return nil, io.EOF
		}
	})
	defer func() { http.DefaultTransport = origTransport }()

	metadataSvc := &fakeSchedulerMetadataService{details: &models.SeriesDetails{Title: models.Title{
		ID:              "tmdb:tv:196322",
		Name:            "Dark Matter",
		Year:            2024,
		MediaType:       "series",
		TMDBID:          196322,
		TVDBID:          393159,
		IMDBID:          "tt19231492",
		Status:          "released",
		LifecycleStatus: "Returning Series",
	}}}
	svc := &Service{
		plexClient:       plex.NewClient("test-client"),
		watchlistService: watchlistSvc,
		metadataService:  metadataSvc,
	}

	if _, err := svc.syncBidirectional("plex-token", "profile-1", "plex:acc:task", "additive", "source_wins", nil, false); err != nil {
		t.Fatalf("syncBidirectional() error = %v", err)
	}
	items, err := watchlistSvc.List("profile-1")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want one merged item: %#v", len(items), items)
	}
	if items[0].ID != "tmdb:tv:196322" {
		t.Fatalf("item ID = %q, want tmdb:tv:196322", items[0].ID)
	}
	if got := items[0].ExternalIDs["plex"]; got != "5fd2a1b82de5fd002dd4c7b1" {
		t.Fatalf("Plex ID = %q, want imported rating key", got)
	}
	if metadataSvc.lastQuery.Name != "Dark Matter (2024)" || metadataSvc.lastQuery.Year != 2024 {
		t.Fatalf("metadata query = %#v", metadataSvc.lastQuery)
	}
}

func TestSyncMDBListWatchlistToLocal_MirrorModeKeepsCanonicalMergedItem(t *testing.T) {
	tmpDir := t.TempDir()
	watchlistSvc, err := watchlist.NewService(tmpDir)
	if err != nil {
		t.Fatalf("watchlist.NewService() error = %v", err)
	}

	now := time.Now().UTC().Add(-time.Hour)
	if _, err := watchlistSvc.AddOrUpdate("profile-1", models.WatchlistUpsert{
		ID:        "tvdb:movie:344109",
		MediaType: "movie",
		Name:      "Zootopia 2",
		Year:      2025,
		ExternalIDs: map[string]string{
			"imdb": "tt26443597",
			"tmdb": "1084242",
			"tvdb": "344109",
			"plex": "63d15b0b38992be08a0efa6f",
		},
		SyncSource: "mdblist:acc-1:task-1",
		SyncedAt:   &now,
	}); err != nil {
		t.Fatalf("seed AddOrUpdate() error = %v", err)
	}

	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "api.mdblist.com" && req.URL.Path == "/watchlist/items" {
			return jsonResponse(http.StatusOK, `{
				"movies": [
					{
						"title": "Zootopia 2",
						"release_year": 2025,
						"ids": {
							"imdb": "tt26443597",
							"tmdb": 1084242
						}
					}
				],
				"shows": []
			}`), nil
		}
		return nil, io.EOF
	})
	defer func() {
		http.DefaultTransport = origTransport
	}()

	svc := &Service{
		watchlistService: watchlistSvc,
	}

	result, err := svc.syncMDBListWatchlistToLocal(&config.MDBListAccount{
		ID:     "acc-1",
		APIKey: "api-key",
	}, "profile-1", "mdblist:acc-1:task-1", "mirror", false)
	if err != nil {
		t.Fatalf("syncMDBListWatchlistToLocal() error = %v", err)
	}
	if result.Count != 1 {
		t.Fatalf("result.Count = %d, want 1", result.Count)
	}

	items, err := watchlistSvc.List("profile-1")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	if items[0].ID != "tmdb:movie:1084242" {
		t.Fatalf("item ID = %q, want %q", items[0].ID, "tmdb:movie:1084242")
	}
	if items[0].SyncSource != "mdblist:acc-1:task-1" {
		t.Fatalf("sync source = %q, want %q", items[0].SyncSource, "mdblist:acc-1:task-1")
	}
	if got := items[0].ExternalIDs["plex"]; got != "63d15b0b38992be08a0efa6f" {
		t.Fatalf("expected plex external ID to survive, got %q", got)
	}
}

func TestSyncPlexToLocal_MirrorModeKeepsCanonicalMergedItem(t *testing.T) {
	tmpDir := t.TempDir()
	watchlistSvc, err := watchlist.NewService(tmpDir)
	if err != nil {
		t.Fatalf("watchlist.NewService() error = %v", err)
	}

	now := time.Now().UTC().Add(-time.Hour)
	if _, err := watchlistSvc.AddOrUpdate("profile-1", models.WatchlistUpsert{
		ID:        "tvdb:movie:344109",
		MediaType: "movie",
		Name:      "Zootopia 2",
		Year:      2025,
		ExternalIDs: map[string]string{
			"imdb": "tt26443597",
			"tmdb": "1084242",
			"tvdb": "344109",
		},
		SyncSource: "plex:acc:task",
		SyncedAt:   &now,
	}); err != nil {
		t.Fatalf("seed AddOrUpdate() error = %v", err)
	}

	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/sections/watchlist/all":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"size": 1,
					"totalSize": 1,
					"offset": 0,
					"Metadata": [
						{
							"ratingKey": "plex-zootopia-2",
							"type": "movie",
							"title": "Zootopia 2",
							"year": 2025
						}
					]
				}
			}`), nil
		case req.URL.Host == "discover.provider.plex.tv" && req.URL.Path == "/library/metadata/plex-zootopia-2":
			return jsonResponse(http.StatusOK, `{
				"MediaContainer": {
					"Metadata": [
						{
							"Guid": [
								{"id": "tmdb://1084242"},
								{"id": "imdb://tt26443597"}
							]
						}
					]
				}
			}`), nil
		default:
			return nil, io.EOF
		}
	})
	defer func() {
		http.DefaultTransport = origTransport
	}()

	svc := &Service{
		plexClient:       plex.NewClient("test-client"),
		watchlistService: watchlistSvc,
	}

	result, err := svc.syncPlexToLocal("plex-token", "profile-1", "plex:acc:task", "mirror", false)
	if err != nil {
		t.Fatalf("syncPlexToLocal() error = %v", err)
	}
	if result.Count != 1 {
		t.Fatalf("result.Count = %d, want 1", result.Count)
	}

	items, err := watchlistSvc.List("profile-1")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	if items[0].ID != "tmdb:movie:1084242" {
		t.Fatalf("item ID = %q, want %q", items[0].ID, "tmdb:movie:1084242")
	}
	if got := items[0].ExternalIDs["plex"]; got != "plex-zootopia-2" {
		t.Fatalf("expected plex external ID to be merged, got %q", got)
	}
}

func TestExecuteJellyfinFavoritesSync_MirrorModeKeepsCanonicalMergedItem(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := tmpDir + "/settings.json"
	manager := config.NewManager(configPath)

	settings := config.DefaultSettings()
	settings.Jellyfin.Accounts = []config.JellyfinAccount{
		{
			ID:        "jf-acc-1",
			Name:      "Test Jellyfin",
			ServerURL: "http://placeholder",
			Token:     "jf-token",
			UserID:    "jf-user",
		},
	}
	if err := manager.Save(settings); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	watchlistSvc, err := watchlist.NewService(tmpDir)
	if err != nil {
		t.Fatalf("watchlist.NewService() error = %v", err)
	}

	now := time.Now().UTC().Add(-time.Hour)
	if _, err := watchlistSvc.AddOrUpdate("profile-1", models.WatchlistUpsert{
		ID:        "tvdb:movie:344109",
		MediaType: "movie",
		Name:      "Zootopia 2",
		Year:      2025,
		ExternalIDs: map[string]string{
			"imdb": "tt26443597",
			"tmdb": "1084242",
			"tvdb": "344109",
		},
		SyncSource: "jellyfin:jf-acc-1:jf-task-1",
		SyncedAt:   &now,
	}); err != nil {
		t.Fatalf("seed AddOrUpdate() error = %v", err)
	}

	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "jellyfin.test" && strings.Contains(req.URL.Path, "/Users/jf-user/Items") {
			return jsonResponse(http.StatusOK, `{
				"Items": [
					{
						"Id": "jf-zootopia-2",
						"Name": "Zootopia 2",
						"Type": "Movie",
						"ProductionYear": 2025,
						"ProviderIds": {
							"Tmdb": "1084242",
							"Imdb": "tt26443597"
						}
					}
				]
			}`), nil
		}
		return nil, io.EOF
	})
	defer func() {
		http.DefaultTransport = origTransport
	}()

	settings.Jellyfin.Accounts[0].ServerURL = "http://jellyfin.test"
	if err := manager.Save(settings); err != nil {
		t.Fatalf("Save() updated settings error = %v", err)
	}

	svc := &Service{
		configManager:    manager,
		jellyfinClient:   jellyfin.NewClient(),
		watchlistService: watchlistSvc,
	}

	result, err := svc.executeJellyfinFavoritesSync(config.ScheduledTask{
		ID:   "jf-task-1",
		Type: config.ScheduledTaskTypeJellyfinFavoritesSync,
		Config: map[string]string{
			"jellyfinAccountId": "jf-acc-1",
			"profileId":         "profile-1",
			"syncDirection":     "source_to_target",
			"deleteBehavior":    "mirror",
		},
	})
	if err != nil {
		t.Fatalf("executeJellyfinFavoritesSync() error = %v", err)
	}
	if result.Count != 1 {
		t.Fatalf("result.Count = %d, want 1", result.Count)
	}

	items, err := watchlistSvc.List("profile-1")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	if items[0].ID != "tmdb:movie:1084242" {
		t.Fatalf("item ID = %q, want %q", items[0].ID, "tmdb:movie:1084242")
	}
	if got := items[0].ExternalIDs["jellyfin"]; got != "jf-zootopia-2" {
		t.Fatalf("expected jellyfin external ID to be merged, got %q", got)
	}
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestPlaybackPercentThresholds(t *testing.T) {
	tests := []struct {
		name         string
		percent      float64
		wantProgress bool
		wantWatched  bool
	}{
		{name: "below minimum is ignored", percent: 1, wantProgress: false, wantWatched: false},
		{name: "mid progress stays incomplete", percent: 45, wantProgress: true, wantWatched: false},
		{name: "high incomplete progress stays incomplete", percent: 87, wantProgress: true, wantWatched: false},
		{name: "watched threshold becomes history", percent: 90, wantProgress: false, wantWatched: true},
		{name: "above watched threshold becomes history", percent: 95, wantProgress: false, wantWatched: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := playbackPercentCountsAsProgress(tt.percent); got != tt.wantProgress {
				t.Fatalf("playbackPercentCountsAsProgress(%v) = %v, want %v", tt.percent, got, tt.wantProgress)
			}
			if got := playbackPercentCountsAsWatched(tt.percent); got != tt.wantWatched {
				t.Fatalf("playbackPercentCountsAsWatched(%v) = %v, want %v", tt.percent, got, tt.wantWatched)
			}
		})
	}
}

func TestTraktPlaybackItemToHistoryUpdate_Episode(t *testing.T) {
	svc := &Service{}
	pausedAt := time.Date(2026, 3, 28, 11, 30, 0, 0, time.UTC)

	update := svc.traktPlaybackItemToHistoryUpdate(trakt.PlaybackItem{
		Progress: 95,
		PausedAt: pausedAt,
		Type:     "episode",
		Show: &trakt.Show{
			Title: "Example Show",
			IDs: trakt.IDs{
				TVDB: 73762,
				IMDB: "tt0413573",
			},
		},
		Episode: &trakt.Episode{
			Season: 22,
			Number: 10,
			Title:  "Strip That Down",
		},
	})

	if update == nil {
		t.Fatal("expected watch history update")
	}
	if update.MediaType != "episode" {
		t.Fatalf("MediaType = %q, want episode", update.MediaType)
	}
	if update.ItemID != "tvdb:series:73762:s22e10" {
		t.Fatalf("ItemID = %q", update.ItemID)
	}
	if update.SeriesID != "tvdb:series:73762" {
		t.Fatalf("SeriesID = %q", update.SeriesID)
	}
	if update.SeriesName != "Example Show" {
		t.Fatalf("SeriesName = %q", update.SeriesName)
	}
	if update.Name != "Strip That Down" {
		t.Fatalf("Name = %q", update.Name)
	}
	if update.Watched == nil || !*update.Watched {
		t.Fatal("expected watched=true")
	}
	if !update.WatchedAt.Equal(pausedAt) {
		t.Fatalf("WatchedAt = %v, want %v", update.WatchedAt, pausedAt)
	}
}

func TestTraktPlaybackItemToHistoryUpdate_EpisodePreservesAbsoluteIDs(t *testing.T) {
	svc := &Service{}
	pausedAt := time.Date(2026, 5, 17, 14, 15, 0, 0, time.UTC)

	update := svc.traktPlaybackItemToHistoryUpdate(trakt.PlaybackItem{
		Progress: 95,
		PausedAt: pausedAt,
		Type:     "episode",
		Show: &trakt.Show{
			Title: "One Piece",
			IDs: trakt.IDs{
				TVDB: 81797,
				IMDB: "tt0388629",
				TMDB: 37854,
			},
		},
		Episode: &trakt.Episode{
			Season:    23,
			Number:    1162,
			NumberAbs: 1162,
			Title:     "A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph",
			IDs: trakt.IDs{
				TVDB:  11700059,
				TMDB:  7124432,
				Trakt: 14100237,
			},
		},
	})

	if update == nil {
		t.Fatal("expected watch history update")
	}
	if update.ExternalIDs["episodeTvdb"] != "11700059" {
		t.Fatalf("expected episodeTvdb 11700059, got %q", update.ExternalIDs["episodeTvdb"])
	}
	if update.ExternalIDs["absoluteEpisode"] != "1162" {
		t.Fatalf("expected absoluteEpisode 1162, got %q", update.ExternalIDs["absoluteEpisode"])
	}
}

func TestTraktPlaybackItemToHistoryUpdate_Movie(t *testing.T) {
	svc := &Service{}
	pausedAt := time.Date(2026, 3, 28, 9, 0, 0, 0, time.UTC)

	update := svc.traktPlaybackItemToHistoryUpdate(trakt.PlaybackItem{
		Progress: 92,
		PausedAt: pausedAt,
		Type:     "movie",
		Movie: &trakt.Movie{
			Title: "The Matrix",
			Year:  1999,
			IDs: trakt.IDs{
				TMDB: 603,
				IMDB: "tt0133093",
			},
		},
	})

	if update == nil {
		t.Fatal("expected watch history update")
	}
	if update.MediaType != "movie" {
		t.Fatalf("MediaType = %q, want movie", update.MediaType)
	}
	if update.ItemID != "tmdb:movie:603" {
		t.Fatalf("ItemID = %q", update.ItemID)
	}
	if update.Name != "The Matrix" {
		t.Fatalf("Name = %q", update.Name)
	}
	if update.Year != 1999 {
		t.Fatalf("Year = %d", update.Year)
	}
	if update.Watched == nil || !*update.Watched {
		t.Fatal("expected watched=true")
	}
	if !update.WatchedAt.Equal(pausedAt) {
		t.Fatalf("WatchedAt = %v, want %v", update.WatchedAt, pausedAt)
	}
}
