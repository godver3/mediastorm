package history

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"novastream/models"
)

// awaitStaleProgressRemoval observes the completed asynchronous persistence
// through the service lock before a regression removes its temporary storage.
func awaitStaleProgressRemoval(t *testing.T, svc *Service, userID, itemID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		progress, err := svc.GetPlaybackProgress(userID, "episode", itemID)
		if err != nil {
			t.Fatal(err)
		}
		if progress == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("stale playback progress was not removed")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNormalizeSeriesName(t *testing.T) {
	tests := map[string]string{
		"Legion • S02E01 – Chapter 9": "Legion",
		"One Piece • S23E1162 – A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph": "One Piece",
		"IT: Welcome to Derry": "IT: Welcome to Derry",
	}

	for input, want := range tests {
		if got := normalizeSeriesName(input); got != want {
			t.Errorf("normalizeSeriesName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestClearWatchHistoryAndPlaybackProgress(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	svc.watchHistory = map[string]map[string]models.WatchHistoryItem{
		"profile-1": {"movie:1": {ID: "movie:1"}},
		"profile-2": {"movie:2": {ID: "movie:2"}},
	}
	svc.playbackProgress = map[string]map[string]models.PlaybackProgress{
		"profile-1": {"movie:1": {ID: "movie:1"}},
	}
	svc.activePlaybackProgress = map[string]map[string]models.PlaybackProgress{
		"profile-1": {"movie:1": {ID: "movie:1"}},
	}

	deleted, err := svc.ClearWatchHistory()
	if err != nil {
		t.Fatalf("ClearWatchHistory() error = %v", err)
	}
	if deleted != 2 || len(svc.watchHistory) != 0 {
		t.Fatalf("ClearWatchHistory() deleted %d, remaining users %d", deleted, len(svc.watchHistory))
	}

	deleted, err = svc.ClearPlaybackProgress()
	if err != nil {
		t.Fatalf("ClearPlaybackProgress() error = %v", err)
	}
	if deleted != 1 || len(svc.playbackProgress) != 0 || len(svc.activePlaybackProgress) != 0 {
		t.Fatalf("ClearPlaybackProgress() deleted %d, progress users %d, active users %d", deleted, len(svc.playbackProgress), len(svc.activePlaybackProgress))
	}
}

// Mock metadata service for testing
type mockMetadataService struct {
	seriesDetails *models.SeriesDetails
	seriesByID    map[string]*models.SeriesDetails
	movieDetails  *models.Title
	err           error
}

type liteFailingMetadataService struct {
	*mockMetadataService
	liteErr       error
	liteCalls     int
	fullCalls     int
	lastFullQuery models.SeriesDetailsQuery
}

type captureRealTimeScrobbler struct {
	handleCalls chan models.PlaybackProgressUpdate
	stopCalls   chan models.PlaybackProgressUpdate
	clearCalls  chan models.PlaybackProgressUpdate
}

func newCaptureRealTimeScrobbler() *captureRealTimeScrobbler {
	return &captureRealTimeScrobbler{
		handleCalls: make(chan models.PlaybackProgressUpdate, 1),
		stopCalls:   make(chan models.PlaybackProgressUpdate, 1),
		clearCalls:  make(chan models.PlaybackProgressUpdate, 1),
	}
}

func (c *captureRealTimeScrobbler) HandleProgressUpdate(_ string, update models.PlaybackProgressUpdate, _ float64) {
	c.handleCalls <- update
}

func (c *captureRealTimeScrobbler) StopSession(_ string, update models.PlaybackProgressUpdate, _ float64) {
	c.stopCalls <- update
}

func (c *captureRealTimeScrobbler) ClearSession(_ string, update models.PlaybackProgressUpdate) {
	c.clearCalls <- update
}

func (m *mockMetadataService) SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.seriesByID != nil {
		if req.TitleID != "" {
			if details, ok := m.seriesByID[req.TitleID]; ok {
				return details, nil
			}
		}
		if req.TVDBID > 0 {
			for _, details := range m.seriesByID {
				if details != nil && details.Title.TVDBID == req.TVDBID {
					return details, nil
				}
			}
		}
	}
	return m.seriesDetails, nil
}

func (m *mockMetadataService) SeriesDetailsLite(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	return m.SeriesDetails(ctx, req)
}

func (m *liteFailingMetadataService) SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	m.fullCalls++
	m.lastFullQuery = req
	return m.mockMetadataService.SeriesDetails(ctx, req)
}

func (m *liteFailingMetadataService) SeriesDetailsLite(context.Context, models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	m.liteCalls++
	return nil, m.liteErr
}

func TestListContinueWatchingFallsBackToFullDetailsForTMDBOnlySeries(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	mockMeta := &liteFailingMetadataService{
		liteErr: fmt.Errorf("tmdb series 107124 has no tvdb external id"),
		mockMetadataService: &mockMetadataService{
			seriesDetails: &models.SeriesDetails{
				Title: models.Title{
					ID:       "tmdb:tv:107124",
					Name:     "Animaniacs",
					Year:     2020,
					TMDBID:   107124,
					IMDBID:   "tt6951546",
					Overview: "The Warner siblings return.",
					Poster:   &models.Image{URL: "https://image.tmdb.org/poster.jpg"},
					Backdrop: &models.Image{URL: "https://image.tmdb.org/backdrop.jpg"},
				},
				Seasons: []models.SeriesSeason{
					{
						Number: 1,
						Episodes: []models.SeriesEpisode{
							{
								ID:            "tmdb:episode:1984128",
								Name:          "Jurassic Lark",
								SeasonNumber:  1,
								EpisodeNumber: 1,
								Image:         &models.Image{URL: "https://image.tmdb.org/episode.jpg"},
							},
						},
					},
				},
			},
		},
	}
	svc.SetMetadataService(mockMeta)

	_, err = svc.UpdatePlaybackProgress("default", models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:107124:S01E01",
		Position:      300,
		Duration:      1200,
		SeriesID:      "tmdb:tv:107124",
		SeriesName:    "Animaniacs",
		Year:          2020,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		EpisodeName:   "Jurassic Lark",
		ExternalIDs:   map[string]string{"titleId": "tmdb:tv:107124"},
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	items, err := svc.ListContinueWatching("default")
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue-watching item, got %d", len(items))
	}

	item := items[0]
	if item.PosterURL == "" || item.BackdropURL == "" {
		t.Fatalf("expected full-details artwork, got poster=%q backdrop=%q", item.PosterURL, item.BackdropURL)
	}
	if item.NextEpisode == nil || item.NextEpisode.Image == nil || item.NextEpisode.Image.URL == "" {
		t.Fatalf("expected full-details episode artwork, got nextEpisode=%+v", item.NextEpisode)
	}
	if item.ExternalIDs["tmdb"] != "107124" || item.ExternalIDs["imdb"] != "tt6951546" {
		t.Fatalf("expected enriched external IDs, got %+v", item.ExternalIDs)
	}
	if mockMeta.liteCalls != 1 || mockMeta.fullCalls != 1 {
		t.Fatalf("expected one lite call and one full fallback, got lite=%d full=%d", mockMeta.liteCalls, mockMeta.fullCalls)
	}
	if mockMeta.lastFullQuery.TitleID != "tmdb:tv:107124" || mockMeta.lastFullQuery.TMDBID != 107124 {
		t.Fatalf("full fallback query lost TMDB identity: %+v", mockMeta.lastFullQuery)
	}
}

func (m *mockMetadataService) SeriesInfo(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.seriesDetails != nil {
		return &m.seriesDetails.Title, nil
	}
	return nil, nil
}

func (m *mockMetadataService) MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.movieDetails, nil
}

func (m *mockMetadataService) MovieInfo(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error) {
	// MovieInfo is lightweight version, same as MovieDetails for testing
	return m.MovieDetails(ctx, req)
}

func TestRecordEpisodeAndList(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Set up mock metadata service with series details
	mockMeta := &mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:       "series-1",
				Name:     "Example Show",
				Overview: "A test show",
				Year:     2024,
				Poster: &models.Image{
					URL: "poster.jpg",
				},
				Backdrop: &models.Image{
					URL: "backdrop.jpg",
				},
			},
			Seasons: []models.SeriesSeason{
				{
					ID:     "season-1",
					Name:   "Season 1",
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{
							ID:            "ep-1",
							Name:          "Pilot",
							SeasonNumber:  1,
							EpisodeNumber: 1,
							Overview:      "First episode",
						},
						{
							ID:            "ep-2",
							Name:          "Second",
							SeasonNumber:  1,
							EpisodeNumber: 2,
							Overview:      "Second episode",
						},
						{
							ID:            "ep-3",
							Name:          "Third",
							SeasonNumber:  1,
							EpisodeNumber: 3,
							Overview:      "Third episode",
						},
					},
				},
			},
		},
	}
	svc.SetMetadataService(mockMeta)

	// Record watching episode 1
	watched := true
	update := models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "series-1",
		Name:          "Pilot",
		Year:          2024,
		Watched:       &watched,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "series-1",
		SeriesName:    "Example Show",
		ExternalIDs:   map[string]string{"tvdb": "123456"},
	}

	_, err = svc.UpdateWatchHistory("user-1", update)
	if err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	// List continue watching - should show episode 2 as next
	items, err := svc.ListContinueWatching("user-1")
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue item, got %d", len(items))
	}
	if items[0].SeriesTitle != "Example Show" {
		t.Fatalf("unexpected title %q", items[0].SeriesTitle)
	}
	if items[0].NextEpisode == nil {
		t.Fatalf("expected next episode to be set")
	}
	if items[0].NextEpisode.EpisodeNumber != 2 {
		t.Fatalf("expected next episode to be 2, got %d", items[0].NextEpisode.EpisodeNumber)
	}
	if items[0].NextEpisode.Title != "Second" {
		t.Fatalf("expected next episode title to be 'Second', got %q", items[0].NextEpisode.Title)
	}

	// Record episode 2
	update.EpisodeNumber = 2
	update.Name = "Second"
	_, err = svc.UpdateWatchHistory("user-1", update)
	if err != nil {
		t.Fatalf("UpdateWatchHistory() second error = %v", err)
	}

	// Should now show episode 3 as next
	items, err = svc.ListContinueWatching("user-1")
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue item, got %d", len(items))
	}
	if items[0].NextEpisode == nil || items[0].NextEpisode.EpisodeNumber != 3 {
		t.Fatalf("expected next episode to be 3, got %#v", items[0].NextEpisode)
	}

	// Record episode 3 (last episode)
	update.EpisodeNumber = 3
	update.Name = "Third"
	_, err = svc.UpdateWatchHistory("user-1", update)
	if err != nil {
		t.Fatalf("UpdateWatchHistory() third error = %v", err)
	}

	// Should now have no continue watching items (series complete)
	items, err = svc.ListContinueWatching("user-1")
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected continue list to be empty after watching all episodes, got %d", len(items))
	}
}

func TestSkippedEpisodes(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Set up mock metadata service
	mockMeta := &mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:   "series-2",
				Name: "Test Series",
			},
			Seasons: []models.SeriesSeason{
				{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "e1", SeasonNumber: 1, EpisodeNumber: 1, Name: "E1"},
						{ID: "e2", SeasonNumber: 1, EpisodeNumber: 2, Name: "E2"},
						{ID: "e3", SeasonNumber: 1, EpisodeNumber: 3, Name: "E3"},
						{ID: "e4", SeasonNumber: 1, EpisodeNumber: 4, Name: "E4"},
					},
				},
			},
		},
	}
	svc.SetMetadataService(mockMeta)

	// Watch episode 1 and 3 (skip episode 2)
	watched := true
	for _, ep := range []int{1, 3} {
		update := models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        "series-2",
			Name:          "Episode",
			Watched:       &watched,
			SeasonNumber:  1,
			EpisodeNumber: ep,
			SeriesID:      "series-2",
			SeriesName:    "Test Series",
			ExternalIDs:   map[string]string{"tvdb": "999"},
		}
		if _, err := svc.UpdateWatchHistory("user-1", update); err != nil {
			t.Fatalf("UpdateWatchHistory() error = %v", err)
		}
	}

	// Should show episode 2 as next (the skipped one)
	items, err := svc.ListContinueWatching("user-1")
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue item, got %d", len(items))
	}
	// Most recent is episode 3, so next unwatched after that is episode 4
	if items[0].NextEpisode == nil || items[0].NextEpisode.EpisodeNumber != 4 {
		t.Fatalf("expected next episode to be 4 (after most recent episode 3), got %#v", items[0].NextEpisode)
	}
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Record an episode via watch history
	watched := true
	update := models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "show",
		Name:          "Pilot",
		Watched:       &watched,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "show",
		SeriesName:    "Show",
	}

	if _, err := svc.UpdateWatchHistory("user", update); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	// Check that watch history file exists
	path := filepath.Join(dir, "watched_items.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected watch history file to exist: %v", err)
	}

	// Reload service to ensure persisted data is read back
	reloaded, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() reload error = %v", err)
	}

	// Verify watch history was persisted
	history, err := reloaded.ListWatchHistory("user")
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("expected 1 watch history item, got %d", len(history))
	}
	if history[0].Name != "Pilot" {
		t.Fatalf("unexpected episode name %q", history[0].Name)
	}
	if history[0].SeasonNumber != 1 || history[0].EpisodeNumber != 1 {
		t.Fatalf("unexpected episode numbers: S%dE%d", history[0].SeasonNumber, history[0].EpisodeNumber)
	}
}

// TestListAllPlaybackProgressKeepsActivePositionPast90 verifies that the
// active-stream dashboard feed keeps reporting an advancing position after the
// 90% auto-watched marking clears the underlying playback_progress row.
func TestListAllPlaybackProgressKeepsActivePositionPast90(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	movie := func(position float64) models.PlaybackProgressUpdate {
		return models.PlaybackProgressUpdate{
			MediaType: "movie",
			ItemID:    "tmdb:1234",
			Position:  position,
			Duration:  7200,
			MovieName: "The Matrix",
			Year:      1999,
		}
	}

	// Below the threshold: stored progress is present as usual.
	if _, err := svc.UpdatePlaybackProgress("user", movie(3600)); err != nil { // 50%
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Cross 90%: this marks the movie watched and clears the stored row.
	if _, err := svc.UpdatePlaybackProgress("user", movie(6552)); err != nil { // 91%
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// The stored row is gone (so continue-watching won't surface it)...
	if got, _ := svc.GetPlaybackProgress("user", "movie", "tmdb:1234"); got != nil {
		t.Fatalf("expected stored progress to be cleared at 90%%, got %+v", got)
	}

	// ...but the dashboard feed still reports the latest position past 90%.
	all := svc.ListAllPlaybackProgress()
	items := all["user"]
	if len(items) != 1 {
		t.Fatalf("expected dashboard feed to keep 1 active item, got %d", len(items))
	}
	if items[0].PercentWatched < 90 {
		t.Fatalf("expected active position past 90%%, got %.1f%%", items[0].PercentWatched)
	}
	if items[0].Position != 6552 {
		t.Fatalf("expected active position 6552, got %.0f", items[0].Position)
	}

	// A further heartbeat keeps advancing the dashboard position.
	if _, err := svc.UpdatePlaybackProgress("user", movie(6840)); err != nil { // 95%
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}
	all = svc.ListAllPlaybackProgress()
	if got := all["user"][0].Position; got != 6840 {
		t.Fatalf("expected advanced active position 6840, got %.0f", got)
	}
}

func TestUpdatePlaybackProgressAccumulatesWatchedSeconds(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	movie := func(position float64) models.PlaybackProgressUpdate {
		return models.PlaybackProgressUpdate{
			MediaType: "movie",
			ItemID:    "tmdb:5678",
			Position:  position,
			Duration:  200,
			MovieName: "Short Film",
			Year:      2026,
		}
	}

	for _, position := range []float64{10, 70, 130} {
		progress, err := svc.UpdatePlaybackProgress("user", movie(position))
		if err != nil {
			t.Fatalf("UpdatePlaybackProgress(%.0f) error = %v", position, err)
		}
		if progress.WatchedSeconds != position {
			t.Fatalf("WatchedSeconds after %.0f = %.0f, want %.0f", position, progress.WatchedSeconds, position)
		}
	}

	if _, err := svc.UpdatePlaybackProgress("user", movie(185)); err != nil {
		t.Fatalf("UpdatePlaybackProgress(185) error = %v", err)
	}

	historyItems, err := svc.ListWatchHistory("user")
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(historyItems) != 1 {
		t.Fatalf("expected 1 watched item, got %d", len(historyItems))
	}
	if historyItems[0].WatchedSeconds != 185 {
		t.Fatalf("history WatchedSeconds = %.0f, want 185", historyItems[0].WatchedSeconds)
	}
}

func TestUpdatePlaybackProgressLiveAccumulatesWithoutWatchedHistoryOrScrobble(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	scrobbler := newCaptureRealTimeScrobbler()
	svc.SetTraktRealTimeScrobbler(scrobbler)

	start := time.Now().UTC().Add(-time.Minute)
	live := func(position float64) models.PlaybackProgressUpdate {
		return models.PlaybackProgressUpdate{
			Timestamp:   start.Add(time.Duration(position) * time.Second),
			MediaType:   "live",
			ItemID:      "channel:news",
			MovieName:   "News Channel",
			Position:    position,
			Duration:    position + 86400,
			ExternalIDs: map[string]string{"tvgId": "news"},
		}
	}

	if _, err := svc.UpdatePlaybackProgress("user", live(30)); err != nil {
		t.Fatalf("UpdatePlaybackProgress(30) error = %v", err)
	}
	progress, err := svc.UpdatePlaybackProgress("user", live(85))
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress(85) error = %v", err)
	}
	if progress.MediaType != "live" {
		t.Fatalf("MediaType = %q, want live", progress.MediaType)
	}
	// Live time is the wall clock between heartbeats (30 s → 55 s apart, under the gap limit).
	if progress.WatchedSeconds != 55 {
		t.Fatalf("WatchedSeconds = %.0f, want 55", progress.WatchedSeconds)
	}

	historyItems, err := svc.ListWatchHistory("user")
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(historyItems) != 0 {
		t.Fatalf("watch history length = %d, want 0", len(historyItems))
	}

	select {
	case update := <-scrobbler.handleCalls:
		t.Fatalf("unexpected realtime scrobble for live update: %#v", update)
	case update := <-scrobbler.clearCalls:
		t.Fatalf("unexpected realtime clear for live update: %#v", update)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestUpdatePlaybackProgressEndedStopsRealtimeSession(t *testing.T) {
	for _, position := range []float64{50, 95} {
		svc, err := NewService(t.TempDir())
		if err != nil {
			t.Fatalf("NewService() error = %v", err)
		}
		scrobbler := newCaptureRealTimeScrobbler()
		svc.SetTraktRealTimeScrobbler(scrobbler)

		_, err = svc.UpdatePlaybackProgress("user", models.PlaybackProgressUpdate{
			MediaType:     "movie",
			ItemID:        "tmdb:movie:550",
			MovieName:     "Movie",
			Position:      position,
			Duration:      100,
			PlaybackEnded: true,
			ExternalIDs:   map[string]string{"tmdb": "550", "imdb": "tt0137523"},
		})
		if err != nil {
			t.Fatalf("UpdatePlaybackProgress(%.0f) error = %v", position, err)
		}
		select {
		case update := <-scrobbler.stopCalls:
			if !update.PlaybackEnded {
				t.Fatalf("stop update missing PlaybackEnded at %.0f%%", position)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for stop at %.0f%%", position)
		}
	}
}

func TestUpdatePlaybackProgressEnrichesRealtimeIdentityFromWatchHistory(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	userID := "user-one-piece"
	svc.watchHistory[userID] = map[string]models.WatchHistoryItem{
		"episode:tmdb:tv:37854:s23e18": {
			ID:            "episode:tmdb:tv:37854:s23e18",
			MediaType:     "episode",
			ItemID:        "tmdb:tv:37854:s23e18",
			SeriesID:      "tmdb:tv:37854",
			SeasonNumber:  23,
			EpisodeNumber: 18,
			Watched:       true,
			ExternalIDs: map[string]string{
				"imdb":        "tt0388629",
				"tmdb":        "37854",
				"tvdb":        "81797",
				"episodeTvdb": "11908333",
			},
		},
	}

	scrobbler := newCaptureRealTimeScrobbler()
	svc.SetTraktRealTimeScrobbler(scrobbler)
	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:81797:s23e18",
		SeriesID:      "tvdb:series:81797",
		SeriesName:    "One Piece",
		EpisodeName:   "A Nightmarish Game",
		SeasonNumber:  23,
		EpisodeNumber: 18,
		Position:      140,
		Duration:      1400,
		ExternalIDs: map[string]string{
			"imdb": "tt0388629",
			"tvdb": "81797",
		},
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	select {
	case update := <-scrobbler.handleCalls:
		if update.ExternalIDs["tmdb"] != "37854" {
			t.Fatalf("realtime update was not enriched with TMDB identity: %+v", update.ExternalIDs)
		}
		if update.SeriesID != "tmdb:tv:37854" {
			t.Fatalf("realtime update kept non-canonical series ID %q", update.SeriesID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for realtime progress update")
	}
}

func TestContinueWatchingWithoutMetadata(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Don't set metadata service

	// Record an episode
	watched := true
	update := models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "series-1",
		Name:          "Pilot",
		Watched:       &watched,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "series-1",
		SeriesName:    "Example Show",
	}

	if _, err := svc.UpdateWatchHistory("user-1", update); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	// Should return empty list when metadata service is not available
	items, err := svc.ListContinueWatching("user-1")
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected empty continue watching list without metadata service, got %d", len(items))
	}
}

func TestOldEpisodesNotIncluded(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	mockMeta := &mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{ID: "series-1", Name: "Old Show"},
			Seasons: []models.SeriesSeason{
				{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{SeasonNumber: 1, EpisodeNumber: 1, Name: "E1"},
						{SeasonNumber: 1, EpisodeNumber: 2, Name: "E2"},
					},
				},
			},
		},
	}
	svc.SetMetadataService(mockMeta)

	// Directly insert old watch history item (watched 2 years ago)
	svc.mu.Lock()
	perUser := svc.ensureWatchHistoryUserLocked("user-1")
	perUser["episode:series-1"] = models.WatchHistoryItem{
		ID:            "episode:series-1",
		MediaType:     "episode",
		ItemID:        "series-1",
		Name:          "Old Episode",
		Watched:       true,
		WatchedAt:     time.Now().UTC().AddDate(-2, 0, 0), // 2 years ago
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesID:      "series-1",
		SeriesName:    "Old Show",
		ExternalIDs:   map[string]string{"tvdb": "123"},
	}
	svc.mu.Unlock()

	// Should not appear in continue watching (older than 365 days)
	items, err := svc.ListContinueWatching("user-1")
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected old episodes to be filtered out, got %d items", len(items))
	}
}

func TestToggleWatchedClearsMovieProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	itemID := "tvdb:movie:36417"
	if _, err := svc.UpdatePlaybackProgress("user-1", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    itemID,
		Position:  120,
		Duration:  400,
		MovieName: "FernGully 2",
		Year:      1998,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress("user-1")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 in-progress item before toggle, got %d", len(progressItems))
	}

	if _, err := svc.ToggleWatched("user-1", models.WatchHistoryUpdate{
		MediaType: "movie",
		ItemID:    itemID,
		Name:      "FernGully 2",
		Year:      1998,
	}); err != nil {
		t.Fatalf("ToggleWatched() error = %v", err)
	}

	progressItems, err = svc.ListPlaybackProgress("user-1")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected playback progress to be cleared after marking watched, got %d items", len(progressItems))
	}
}

func TestListPlaybackProgressOverlaysActiveMovieProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "matrix-user"
	itemID := "tmdb:movie:603"
	key := makeWatchKey("movie", itemID)
	stale := models.PlaybackProgress{
		ID:             key,
		MediaType:      "movie",
		ItemID:         itemID,
		Position:       0,
		Duration:       8178.671,
		PercentWatched: 0,
		UpdatedAt:      time.Now().UTC().Add(-30 * time.Second),
		MovieName:      "The Matrix",
		Year:           1999,
		ExternalIDs:    map[string]string{"tmdb": "603", "imdb": "tt0133093"},
	}
	active := stale
	active.Position = 6975
	active.PercentWatched = active.Position / active.Duration * 100
	active.UpdatedAt = time.Now().UTC()

	svc.mu.Lock()
	svc.playbackProgress[userID] = map[string]models.PlaybackProgress{key: stale}
	svc.recordActiveProgressLocked(userID, active)
	svc.mu.Unlock()

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 progress item, got %d", len(progressItems))
	}
	if got := progressItems[0].PercentWatched; got < 85 || got > 86 {
		t.Fatalf("PercentWatched = %v, want active Matrix progress around 85%%", got)
	}
}

func TestUpdatePlaybackProgressNotifiesWatchStateChangedHookOnlyForMeaningfulChanges(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	var changedUsers []string
	svc.SetWatchStateChangedHook(func(userID string) {
		changedUsers = append(changedUsers, userID)
	})

	if _, err := svc.UpdatePlaybackProgress("secondary-profile", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "tmdb:movie:12345",
		Position:  60,
		Duration:  300,
		MovieName: "Test Movie",
		Year:      2024,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if len(changedUsers) != 1 || changedUsers[0] != "secondary-profile" {
		t.Fatalf("expected hook to be called for secondary-profile, got %#v", changedUsers)
	}

	if _, err := svc.UpdatePlaybackProgress("secondary-profile", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "tmdb:movie:12345",
		Position:  90,
		Duration:  300,
		MovieName: "Test Movie",
		Year:      2024,
	}); err != nil {
		t.Fatalf("second UpdatePlaybackProgress() error = %v", err)
	}
	if len(changedUsers) != 1 {
		t.Fatalf("position-only heartbeat notified hook; got %#v", changedUsers)
	}

	if _, err := svc.UpdatePlaybackProgress("secondary-profile", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "tmdb:movie:67890",
		Position:  30,
		Duration:  300,
		MovieName: "Another Movie",
		Year:      2025,
	}); err != nil {
		t.Fatalf("new-item UpdatePlaybackProgress() error = %v", err)
	}
	if len(changedUsers) != 2 || changedUsers[1] != "secondary-profile" {
		t.Fatalf("expected new item to notify hook; got %#v", changedUsers)
	}

	if _, err := svc.UpdatePlaybackProgress("secondary-profile", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "tmdb:movie:12345",
		Position:  275,
		Duration:  300,
		MovieName: "Test Movie",
		Year:      2024,
	}); err != nil {
		t.Fatalf("threshold UpdatePlaybackProgress() error = %v", err)
	}
	if len(changedUsers) != 3 || changedUsers[2] != "secondary-profile" {
		t.Fatalf("expected watched threshold to notify hook once; got %#v", changedUsers)
	}
}

func TestUpdateWatchHistoryClearsProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	itemID := "tmdb:movie:12345"
	if _, err := svc.UpdatePlaybackProgress("user-2", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    itemID,
		Position:  60,
		Duration:  300,
		MovieName: "Test Movie",
		Year:      2024,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	watched := true
	if _, err := svc.UpdateWatchHistory("user-2", models.WatchHistoryUpdate{
		MediaType: "movie",
		ItemID:    itemID,
		Name:      "Test Movie",
		Year:      2024,
		Watched:   &watched,
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress("user-2")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected playback progress to be cleared after UpdateWatchHistory, got %d items", len(progressItems))
	}
}

func TestBulkUpdateWatchHistoryClearsEpisodeProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	itemID := "tvdb:series:42:S01E01"
	if _, err := svc.UpdatePlaybackProgress("user-3", models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        itemID,
		Position:      30,
		Duration:      100,
		SeriesID:      "tvdb:series:42",
		SeriesName:    "Example Series",
		EpisodeName:   "Pilot",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	watched := true
	if _, err := svc.BulkUpdateWatchHistory("user-3", []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        itemID,
			Name:          "Pilot",
			Watched:       &watched,
			SeasonNumber:  1,
			EpisodeNumber: 1,
			SeriesID:      "tvdb:series:42",
			SeriesName:    "Example Series",
		},
	}); err != nil {
		t.Fatalf("BulkUpdateWatchHistory() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress("user-3")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected playback progress to be cleared after bulk update, got %d items", len(progressItems))
	}
}

func TestProgressClearingIgnoresItemIDCasing(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	progressID := "tmdb:tv:200875:S01E01"
	if _, err := svc.UpdatePlaybackProgress("user-4", models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        progressID,
		Position:      100,
		Duration:      1200,
		SeriesID:      "tmdb:tv:200875",
		SeriesName:    "IT: Welcome to Derry",
		EpisodeName:   "Pilot",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	watched := true
	lowerID := strings.ToLower(progressID)
	if _, err := svc.UpdateWatchHistory("user-4", models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        lowerID,
		Name:          "Pilot",
		SeriesID:      "tmdb:tv:200875",
		SeriesName:    "IT: Welcome to Derry",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Watched:       &watched,
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress("user-4")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected playback progress to be cleared despite casing differences, got %d items", len(progressItems))
	}
}

func TestToggleWatchedClearsProgressWhenMarkingUnwatched(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	itemID := "tmdb:movie:98765"

	// First, mark movie as watched (toggle from unwatched to watched)
	if _, err := svc.ToggleWatched("user-5", models.WatchHistoryUpdate{
		MediaType: "movie",
		ItemID:    itemID,
		Name:      "Test Movie",
		Year:      2024,
	}); err != nil {
		t.Fatalf("ToggleWatched() error = %v", err)
	}

	// Verify it's marked as watched
	item, err := svc.GetWatchHistoryItem("user-5", "movie", itemID)
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if item == nil || !item.Watched {
		t.Fatalf("expected item to be watched after first toggle")
	}

	// Add playback progress
	if _, err := svc.UpdatePlaybackProgress("user-5", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    itemID,
		Position:  500,
		Duration:  1200,
		MovieName: "Test Movie",
		Year:      2024,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Verify progress exists
	progressItems, err := svc.ListPlaybackProgress("user-5")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 progress item before marking unwatched, got %d", len(progressItems))
	}

	// Toggle to mark as unwatched (this should clear progress)
	if _, err := svc.ToggleWatched("user-5", models.WatchHistoryUpdate{
		MediaType: "movie",
		ItemID:    itemID,
		Name:      "Test Movie",
		Year:      2024,
	}); err != nil {
		t.Fatalf("ToggleWatched() error = %v", err)
	}

	// Verify it's now unwatched
	item, err = svc.GetWatchHistoryItem("user-5", "movie", itemID)
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if item == nil || item.Watched {
		t.Fatalf("expected item to be unwatched after second toggle")
	}

	// Verify progress is cleared when marking as unwatched
	progressItems, err = svc.ListPlaybackProgress("user-5")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected playback progress to be cleared when marking as unwatched, got %d items", len(progressItems))
	}
}

func TestBulkUpdateWatchHistoryClearsProgressWhenMarkingUnwatched(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tmdb:tv:12345"
	ep1ID := seriesID + ":S01E01"
	ep2ID := seriesID + ":S01E02"

	// Mark episodes as watched
	watched := true
	if _, err := svc.BulkUpdateWatchHistory("user-6", []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        ep1ID,
			Name:          "Episode 1",
			SeriesID:      seriesID,
			SeriesName:    "Test Series",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			Watched:       &watched,
		},
		{
			MediaType:     "episode",
			ItemID:        ep2ID,
			Name:          "Episode 2",
			SeriesID:      seriesID,
			SeriesName:    "Test Series",
			SeasonNumber:  1,
			EpisodeNumber: 2,
			Watched:       &watched,
		},
	}); err != nil {
		t.Fatalf("BulkUpdateWatchHistory() error = %v", err)
	}

	// Add playback progress to both episodes
	if _, err := svc.UpdatePlaybackProgress("user-6", models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        ep1ID,
		Position:      200,
		Duration:      1200,
		SeriesID:      seriesID,
		SeriesName:    "Test Series",
		EpisodeName:   "Episode 1",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if _, err := svc.UpdatePlaybackProgress("user-6", models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        ep2ID,
		Position:      300,
		Duration:      1200,
		SeriesID:      seriesID,
		SeriesName:    "Test Series",
		EpisodeName:   "Episode 2",
		SeasonNumber:  1,
		EpisodeNumber: 2,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Verify progress exists for both episodes
	progressItems, err := svc.ListPlaybackProgress("user-6")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 2 {
		t.Fatalf("expected 2 progress items before marking unwatched, got %d", len(progressItems))
	}

	// Mark episodes as unwatched (this should clear progress)
	unwatched := false
	if _, err := svc.BulkUpdateWatchHistory("user-6", []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        ep1ID,
			Name:          "Episode 1",
			SeriesID:      seriesID,
			SeriesName:    "Test Series",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			Watched:       &unwatched,
		},
		{
			MediaType:     "episode",
			ItemID:        ep2ID,
			Name:          "Episode 2",
			SeriesID:      seriesID,
			SeriesName:    "Test Series",
			SeasonNumber:  1,
			EpisodeNumber: 2,
			Watched:       &unwatched,
		},
	}); err != nil {
		t.Fatalf("BulkUpdateWatchHistory() error = %v", err)
	}

	// Verify progress is cleared when marking as unwatched
	progressItems, err = svc.ListPlaybackProgress("user-6")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected playback progress to be cleared when marking as unwatched, got %d items", len(progressItems))
	}
}

func TestBulkUpdateWatchHistory_UnwatchedClearsSparseCrossProviderProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-sparse-cross-progress"
	watched := false

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:124364:s04e03",
		Position:      600,
		Duration:      1200,
		SeriesID:      "tmdb:tv:124364",
		SeriesName:    "FROM",
		SeasonNumber:  4,
		EpisodeNumber: 3,
		EpisodeName:   "Episode 3",
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if _, err := svc.BulkUpdateWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        "tvdb:series:401003:s04e03",
		Name:          "Episode 3",
		Watched:       &watched,
		SeriesID:      "tvdb:series:401003",
		SeriesName:    "FROM",
		SeasonNumber:  4,
		EpisodeNumber: 3,
		ExternalIDs: map[string]string{
			"tmdb": "124364",
			"tvdb": "401003",
			"imdb": "tt9813792",
		},
	}}); err != nil {
		t.Fatalf("BulkUpdateWatchHistory() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected sparse cross-provider progress to be cleared on bulk unwatch, got %d items: %+v", len(progressItems), progressItems)
	}
}

func TestCrossIDFormatProgressClearing(t *testing.T) {
	// Simulates the scenario where:
	// 1. Player records progress with tmdb:tv:224372 as seriesID
	// 2. Trakt import marks the episode as watched using tvdb:series:433631
	// 3. The progress entry should be cleared via external ID matching (shared tvdb ID)
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Step 1: Player records progress with tmdb-based IDs
	tmdbSeriesID := "tmdb:tv:224372"
	tmdbEpID := tmdbSeriesID + ":s01e01"
	if _, err := svc.UpdatePlaybackProgress("user-cross-id", models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        tmdbEpID,
		Position:      587,
		Duration:      2512,
		SeriesID:      tmdbSeriesID,
		SeriesName:    "A Knight of the Seven Kingdoms",
		EpisodeName:   "The Hedge Knight",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ExternalIDs:   map[string]string{"imdb": "tt27497448", "tvdb": "433631"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Verify progress exists
	progressItems, err := svc.ListPlaybackProgress("user-cross-id")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 progress item, got %d", len(progressItems))
	}

	// Step 2: Trakt import marks episode as watched with tvdb-based IDs
	watched := true
	tvdbSeriesID := "tvdb:series:433631"
	tvdbEpID := tvdbSeriesID + ":s01e01"
	if _, err := svc.ImportWatchHistory("user-cross-id", []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        tvdbEpID,
			Name:          "The Hedge Knight",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			ExternalIDs:   map[string]string{"tmdb": "224372", "tvdb": "433631", "imdb": "tt23974790"},
			SeasonNumber:  1,
			EpisodeNumber: 1,
			SeriesID:      tvdbSeriesID,
			SeriesName:    "A Knight of the Seven Kingdoms",
		},
	}); err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	// Step 3: Verify progress was cleared despite different ID formats
	progressItems, err = svc.ListPlaybackProgress("user-cross-id")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected progress to be cleared via cross-ID matching, got %d items: %+v", len(progressItems), progressItems)
	}
}

func TestRecordEpisodeAlwaysBumpsWatchedAt(t *testing.T) {
	// Verifies that RecordEpisode always sets WatchedAt to current time,
	// even if the episode was previously marked as watched with an old timestamp.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:   "tmdb:tv:99999",
				Name: "Test Show",
			},
			Seasons: []models.SeriesSeason{
				{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "ep-1", Name: "Pilot", SeasonNumber: 1, EpisodeNumber: 1},
						{ID: "ep-2", Name: "Second", SeasonNumber: 1, EpisodeNumber: 2},
					},
				},
			},
		},
	})

	// Pre-mark episode as watched with an old timestamp (simulating Trakt import)
	watched := true
	oldTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := svc.UpdateWatchHistory("user-bump", models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:99999:s01e01",
		Name:          "Pilot",
		Watched:       &watched,
		WatchedAt:     oldTime,
		SeriesID:      "tmdb:tv:99999",
		SeriesName:    "Test Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	// Now RecordEpisode (active user watch) should bump WatchedAt
	beforeRecord := time.Now().UTC().Add(-1 * time.Second)
	if _, err := svc.RecordEpisode("user-bump", models.EpisodeWatchPayload{
		SeriesID:    "tmdb:tv:99999",
		SeriesTitle: "Test Show",
		Episode: models.EpisodeReference{
			SeasonNumber:  1,
			EpisodeNumber: 1,
			Title:         "Pilot",
		},
	}); err != nil {
		t.Fatalf("RecordEpisode() error = %v", err)
	}

	// Check that WatchedAt was bumped past the old timestamp
	items, err := svc.ListWatchHistory("user-bump")
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}

	var found bool
	for _, item := range items {
		if item.SeasonNumber == 1 && item.EpisodeNumber == 1 {
			found = true
			if item.WatchedAt.Before(beforeRecord) {
				t.Errorf("WatchedAt was not bumped: got %v, expected after %v", item.WatchedAt, beforeRecord)
			}
			break
		}
	}
	if !found {
		t.Fatal("episode not found in watch history")
	}
}

// Mock TraktScrobbler that records calls
type mockTraktScrobbler struct {
	movieCalls   int
	episodeCalls int
}

type watchedStateSyncCall struct {
	action    string
	mediaType string
	season    int
	episode   int
}

type watchedStateSyncScrobbler struct {
	calls chan watchedStateSyncCall
}

func (s *watchedStateSyncScrobbler) ScrobbleMovie(string, int, int, string, time.Time) error {
	s.calls <- watchedStateSyncCall{action: "watched", mediaType: "movie"}
	return nil
}

func (s *watchedStateSyncScrobbler) ScrobbleEpisode(_ string, _ int, season, episode int, _ time.Time, _ map[string]string) error {
	s.calls <- watchedStateSyncCall{action: "watched", mediaType: "episode", season: season, episode: episode}
	return nil
}

func (s *watchedStateSyncScrobbler) UnscrobbleMovie(string, int, int, string) error {
	s.calls <- watchedStateSyncCall{action: "unwatched", mediaType: "movie"}
	return nil
}

func (s *watchedStateSyncScrobbler) UnscrobbleEpisode(_ string, _ int, season, episode int, _ map[string]string) error {
	s.calls <- watchedStateSyncCall{action: "unwatched", mediaType: "episode", season: season, episode: episode}
	return nil
}

func (s *watchedStateSyncScrobbler) IsEnabled() bool              { return true }
func (s *watchedStateSyncScrobbler) IsEnabledForUser(string) bool { return true }

func waitForWatchedStateSyncCall(t *testing.T, calls <-chan watchedStateSyncCall) watchedStateSyncCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for watched-state sync")
		return watchedStateSyncCall{}
	}
}

func TestManualUnwatchSyncsProvidersOnRealTransitions(t *testing.T) {
	newService := func(t *testing.T) (*Service, *watchedStateSyncScrobbler) {
		t.Helper()
		svc, err := NewService(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		scrobbler := &watchedStateSyncScrobbler{calls: make(chan watchedStateSyncCall, 10)}
		svc.SetTraktScrobbler(scrobbler)
		return svc, scrobbler
	}

	t.Run("direct update", func(t *testing.T) {
		svc, scrobbler := newService(t)
		watched, unwatched := true, false
		update := models.WatchHistoryUpdate{MediaType: "movie", ItemID: "tmdb:movie:550", Watched: &watched, ExternalIDs: map[string]string{"tmdb": "550"}}
		if _, err := svc.UpdateWatchHistory("user-1", update); err != nil {
			t.Fatal(err)
		}
		_ = waitForWatchedStateSyncCall(t, scrobbler.calls)

		update.Watched = &unwatched
		if _, err := svc.UpdateWatchHistory("user-1", update); err != nil {
			t.Fatal(err)
		}
		if call := waitForWatchedStateSyncCall(t, scrobbler.calls); call.action != "unwatched" || call.mediaType != "movie" {
			t.Fatalf("call=%+v", call)
		}

		if _, err := svc.UpdateWatchHistory("user-1", update); err != nil {
			t.Fatal(err)
		}
		select {
		case call := <-scrobbler.calls:
			t.Fatalf("redundant unwatch unexpectedly synced: %+v", call)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("toggle", func(t *testing.T) {
		svc, scrobbler := newService(t)
		watched := true
		update := models.WatchHistoryUpdate{MediaType: "movie", ItemID: "tmdb:movie:105", Watched: &watched, ExternalIDs: map[string]string{"tmdb": "105"}}
		if _, err := svc.UpdateWatchHistory("user-1", update); err != nil {
			t.Fatal(err)
		}
		_ = waitForWatchedStateSyncCall(t, scrobbler.calls)
		if _, err := svc.ToggleWatched("user-1", update); err != nil {
			t.Fatal(err)
		}
		if call := waitForWatchedStateSyncCall(t, scrobbler.calls); call.action != "unwatched" {
			t.Fatalf("call=%+v", call)
		}
	})

	t.Run("bulk episodes", func(t *testing.T) {
		svc, scrobbler := newService(t)
		watched, unwatched := true, false
		updates := []models.WatchHistoryUpdate{
			{MediaType: "episode", ItemID: "tvdb:series:121361:s01e01", Watched: &watched, SeriesID: "tvdb:series:121361", SeasonNumber: 1, EpisodeNumber: 1, ExternalIDs: map[string]string{"tvdb": "121361"}},
			{MediaType: "episode", ItemID: "tvdb:series:121361:s01e02", Watched: &watched, SeriesID: "tvdb:series:121361", SeasonNumber: 1, EpisodeNumber: 2, ExternalIDs: map[string]string{"tvdb": "121361"}},
		}
		if _, err := svc.BulkUpdateWatchHistory("user-1", updates); err != nil {
			t.Fatal(err)
		}
		_ = waitForWatchedStateSyncCall(t, scrobbler.calls)
		_ = waitForWatchedStateSyncCall(t, scrobbler.calls)
		for i := range updates {
			updates[i].Watched = &unwatched
		}
		if _, err := svc.BulkUpdateWatchHistory("user-1", updates); err != nil {
			t.Fatal(err)
		}
		seen := map[int]bool{}
		for range updates {
			call := waitForWatchedStateSyncCall(t, scrobbler.calls)
			if call.action != "unwatched" || call.mediaType != "episode" || call.season != 1 {
				t.Fatalf("call=%+v", call)
			}
			seen[call.episode] = true
		}
		if !seen[1] || !seen[2] {
			t.Fatalf("episodes=%v", seen)
		}
	})
}

func (m *mockTraktScrobbler) ScrobbleMovie(userID string, tmdbID, tvdbID int, imdbID string, watchedAt time.Time) error {
	m.movieCalls++
	return nil
}

func (m *mockTraktScrobbler) ScrobbleEpisode(userID string, showTVDBID, season, episode int, watchedAt time.Time, externalIDs map[string]string) error {
	m.episodeCalls++
	return nil
}

func (m *mockTraktScrobbler) UnscrobbleMovie(string, int, int, string) error { return nil }

func (m *mockTraktScrobbler) UnscrobbleEpisode(string, int, int, int, map[string]string) error {
	return nil
}

func (m *mockTraktScrobbler) IsEnabled() bool {
	return true
}

func (m *mockTraktScrobbler) IsEnabledForUser(userID string) bool {
	return true
}

func TestImportWatchHistory_NoScrobble(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	scrobbler := &mockTraktScrobbler{}
	svc.SetTraktScrobbler(scrobbler)

	watched := true
	updates := []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tmdb:movie:550",
			Name:        "Fight Club",
			Year:        1999,
			Watched:     &watched,
			WatchedAt:   time.Now().UTC(),
			ExternalIDs: map[string]string{"tmdb": "550", "imdb": "tt0137523"},
		},
		{
			MediaType:     "episode",
			ItemID:        "tmdb:tv:1399:s01e01",
			Name:          "Winter Is Coming",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeasonNumber:  1,
			EpisodeNumber: 1,
			SeriesID:      "tmdb:tv:1399",
			SeriesName:    "Game of Thrones",
			ExternalIDs:   map[string]string{"tvdb": "121361"},
		},
	}

	imported, err := svc.ImportWatchHistory("user-1", updates)
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}
	if imported != 2 {
		t.Fatalf("expected 2 imported, got %d", imported)
	}

	// Verify scrobbler was never called
	if scrobbler.movieCalls != 0 {
		t.Fatalf("expected 0 movie scrobble calls, got %d", scrobbler.movieCalls)
	}
	if scrobbler.episodeCalls != 0 {
		t.Fatalf("expected 0 episode scrobble calls, got %d", scrobbler.episodeCalls)
	}

	// Verify items were actually recorded
	history, err := svc.ListWatchHistory("user-1")
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("expected 2 history items, got %d", len(history))
	}
}

func TestImportWatchHistory_MostRecentWins(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	watched := true
	newerTime := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	olderTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	// Import with newer timestamp first
	_, err = svc.ImportWatchHistory("user-1", []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tmdb:movie:550",
			Name:        "Fight Club (Newer)",
			Year:        1999,
			Watched:     &watched,
			WatchedAt:   newerTime,
			ExternalIDs: map[string]string{"tmdb": "550"},
		},
	})
	if err != nil {
		t.Fatalf("ImportWatchHistory() first error = %v", err)
	}

	// Try to import with older timestamp — should be skipped
	imported, err := svc.ImportWatchHistory("user-1", []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tmdb:movie:550",
			Name:        "Fight Club (Older)",
			Year:        1999,
			Watched:     &watched,
			WatchedAt:   olderTime,
			ExternalIDs: map[string]string{"tmdb": "550"},
		},
	})
	if err != nil {
		t.Fatalf("ImportWatchHistory() second error = %v", err)
	}
	if imported != 0 {
		t.Fatalf("expected 0 imported (older item should be skipped), got %d", imported)
	}

	// Verify the newer name is still there
	history, err := svc.ListWatchHistory("user-1")
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("expected 1 history item, got %d", len(history))
	}
	if history[0].Name != "Fight Club (Newer)" {
		t.Fatalf("expected name 'Fight Club (Newer)', got %q", history[0].Name)
	}
}

func TestImportWatchHistory_PreservesManualUnwatchAgainstOlderOrEqualImport(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	unwatched := false
	watchedAt := time.Now().UTC().Add(-48 * time.Hour)

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:100:s03e11",
		Name:          "S03E11",
		Watched:       &watched,
		WatchedAt:     watchedAt,
		SeriesID:      "tmdb:tv:100",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() watched error = %v", err)
	}

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:100:s03e11",
		Name:          "S03E11",
		Watched:       &unwatched,
		SeriesID:      "tmdb:tv:100",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() unwatched error = %v", err)
	}

	imported, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:100:s03e11",
		Name:          "S03E11 Imported",
		Watched:       &watched,
		WatchedAt:     watchedAt,
		SeriesID:      "tmdb:tv:100",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100"},
	}})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}
	if imported != 0 {
		t.Fatalf("expected 0 imported for equal watchedAt after manual unwatch, got %d", imported)
	}

	item, err := svc.GetWatchHistoryItem(userID, "episode", "tmdb:tv:100:s03e11")
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if item == nil {
		t.Fatal("expected watch history item to exist")
	}
	if item.Watched {
		t.Fatal("expected manual unwatch to be preserved")
	}
}

func TestImportWatchHistory_PreservesManualUnwatchFromEquivalentRow(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-spider-noir"
	watched := true
	canonicalItemID := "tmdb:tv:220102:s01e05"
	legacyItemID := "tmdb:tv:4629:s01e05"
	canonicalKey := makeWatchKey("episode", canonicalItemID)
	legacyKey := makeWatchKey("episode", legacyItemID)
	staleWatchedAt := time.Date(2026, 6, 10, 21, 3, 0, 0, time.UTC)
	importWatchedAt := time.Date(2026, 6, 12, 8, 52, 0, 0, time.UTC)
	manualUnwatchAt := time.Date(2026, 6, 12, 8, 52, 15, 0, time.UTC)
	externalIDs := map[string]string{
		"tmdb":            "220102",
		"tvdb":            "450033",
		"imdb":            "tt30460310",
		"episodeTvdb":     "11610260",
		"episodeTmdb":     "6540113",
		"episodeTrakt":    "13527583",
		"absoluteEpisode": "5",
		"titleId":         "tmdb:tv:220102",
	}

	svc.mu.Lock()
	perUser := svc.ensureWatchHistoryUserLocked(userID)
	perUser[canonicalKey] = models.WatchHistoryItem{
		ID:            canonicalKey,
		MediaType:     "episode",
		ItemID:        canonicalItemID,
		Name:          "Betrayal",
		Watched:       true,
		WatchedAt:     staleWatchedAt,
		UpdatedAt:     staleWatchedAt,
		SeriesID:      "tmdb:tv:220102",
		SeriesName:    "Spider-Noir",
		SeasonNumber:  1,
		EpisodeNumber: 5,
		ExternalIDs:   externalIDs,
	}
	perUser[legacyKey] = models.WatchHistoryItem{
		ID:            legacyKey,
		MediaType:     "episode",
		ItemID:        legacyItemID,
		Name:          "Betrayal",
		Watched:       false,
		WatchedAt:     importWatchedAt,
		UpdatedAt:     manualUnwatchAt,
		SeriesID:      "tmdb:tv:4629",
		SeriesName:    "Spider-Noir",
		SeasonNumber:  1,
		EpisodeNumber: 5,
		ExternalIDs:   externalIDs,
	}
	svc.mu.Unlock()

	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        canonicalItemID,
		Name:          "Betrayal",
		Watched:       &watched,
		WatchedAt:     importWatchedAt,
		SeriesID:      "tmdb:tv:220102",
		SeriesName:    "Spider-Noir",
		SeasonNumber:  1,
		EpisodeNumber: 5,
		ExternalIDs:   externalIDs,
	}}); err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	item, err := svc.GetWatchHistoryItem(userID, "episode", canonicalItemID)
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if item == nil {
		t.Fatal("expected canonical history item")
	}
	if item.Watched {
		t.Fatalf("expected newer equivalent manual unwatch to be preserved: %+v", item)
	}
	if !item.UpdatedAt.Equal(manualUnwatchAt) {
		t.Fatalf("expected updatedAt %s, got %s", manualUnwatchAt.Format(time.RFC3339), item.UpdatedAt.Format(time.RFC3339))
	}

	svc.mu.RLock()
	_, legacyExists := svc.watchHistory[userID][legacyKey]
	svc.mu.RUnlock()
	if legacyExists {
		t.Fatal("expected legacy equivalent row to be rekeyed away")
	}
}

func TestImportWatchHistory_AllowsNewerExternalRewatchAfterManualUnwatch(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	unwatched := false
	initialWatchedAt := time.Now().UTC().Add(-48 * time.Hour)
	rewatchAt := time.Now().UTC().Add(1 * time.Hour)

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:100:s03e11",
		Name:          "S03E11",
		Watched:       &watched,
		WatchedAt:     initialWatchedAt,
		SeriesID:      "tmdb:tv:100",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() watched error = %v", err)
	}

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:100:s03e11",
		Name:          "S03E11",
		Watched:       &unwatched,
		SeriesID:      "tmdb:tv:100",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() unwatched error = %v", err)
	}

	imported, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:100:s03e11",
		Name:          "S03E11 Imported",
		Watched:       &watched,
		WatchedAt:     rewatchAt,
		SeriesID:      "tmdb:tv:100",
		SeriesName:    "Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs:   map[string]string{"tmdb": "100"},
	}})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}
	if imported != 1 {
		t.Fatalf("expected 1 imported for newer external rewatch, got %d", imported)
	}

	item, err := svc.GetWatchHistoryItem(userID, "episode", "tmdb:tv:100:s03e11")
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if item == nil {
		t.Fatal("expected watch history item to exist")
	}
	if !item.Watched {
		t.Fatal("expected newer external rewatch to restore watched state")
	}
	if !item.WatchedAt.Equal(rewatchAt) {
		t.Fatalf("expected watchedAt %s, got %s", rewatchAt.Format(time.RFC3339), item.WatchedAt.Format(time.RFC3339))
	}
}

func TestUpdateWatchHistory_UnwatchedClearsCrossProviderProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-cross-progress"
	watched := false

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:114868:s03e11",
		Position:      600,
		Duration:      2400,
		SeriesID:      "tmdb:tv:114868",
		SeriesName:    "Record of Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		EpisodeName:   "Episode 11",
		ExternalIDs: map[string]string{
			"tvdb": "393810",
			"tmdb": "114868",
			"imdb": "tt13676344",
		},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:393810:s03e11",
		Name:          "Episode 11",
		Watched:       &watched,
		SeriesID:      "tvdb:series:393810",
		SeriesName:    "Record of Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		ExternalIDs: map[string]string{
			"tvdb": "393810",
			"tmdb": "114868",
			"imdb": "tt13676344",
		},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected cross-provider progress to be cleared on manual unwatch, got %d items: %+v", len(progressItems), progressItems)
	}
}

func TestUpdateWatchHistory_UnwatchedClearsAbsoluteEpisodeProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-absolute-progress"
	watched := false
	episodeIDs := map[string]string{
		"imdb":            "tt0388629",
		"tmdb":            "37854",
		"tvdb":            "81797",
		"episodeTvdb":     "11700062",
		"absoluteEpisode": "1165",
	}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         "tvdb:series:81797:s23e1165",
		Position:       0,
		Duration:       0,
		PercentWatched: 17.5,
		SeriesID:       "tvdb:series:81797",
		SeriesName:     "One Piece",
		SeasonNumber:   23,
		EpisodeNumber:  1165,
		EpisodeName:    "S23E10",
		ExternalIDs:    episodeIDs,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:81797:s23e10",
		Name:          "S23E10",
		Watched:       &watched,
		SeriesID:      "tvdb:series:81797",
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 10,
		ExternalIDs:   episodeIDs,
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 0 {
		t.Fatalf("expected absolute-numbered progress to be cleared on manual unwatch, got %d items: %+v", len(progressItems), progressItems)
	}
}

func TestUpdateWatchHistory_UnwatchedSyncsAbsoluteEpisodeDuplicate(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-absolute-duplicate"
	watched := true
	unwatched := false

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:37854:s23e1164",
		Name:          "One Piece",
		Watched:       &watched,
		SeriesID:      "tmdb:tv:37854",
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 1164,
		ExternalIDs: map[string]string{
			"imdb": "tt0388629",
			"tmdb": "37854",
		},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() watched duplicate error = %v", err)
	}

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:81797:s23e09",
		Name:          "One Piece",
		Watched:       &unwatched,
		SeriesID:      "tvdb:series:81797",
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 9,
		ExternalIDs: map[string]string{
			"imdb":            "tt0388629",
			"tmdb":            "37854",
			"tvdb":            "81797",
			"episodeTvdb":     "11700061",
			"absoluteEpisode": "1164",
		},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() unwatched canonical error = %v", err)
	}

	duplicate, err := svc.GetWatchHistoryItem(userID, "episode", "tmdb:tv:37854:s23e1164")
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if duplicate == nil {
		t.Fatal("expected duplicate history row to remain for compatibility")
	}
	if duplicate.Watched {
		t.Fatalf("expected absolute duplicate to be synced to unwatched: %+v", duplicate)
	}
}

func TestImportWatchHistory_UnwatchedSyncsCrossProviderEpisodeDuplicate(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-cross-provider-unwatch"
	watched := true
	unwatched := false

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:81797:s23e10",
		Name:          "A Welcome with Friends' Cups and Intruders Seeking Loki",
		Watched:       &watched,
		WatchedAt:     time.Date(2026, 6, 11, 1, 2, 55, 0, time.UTC),
		SeriesID:      "tvdb:series:81797",
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 10,
		ExternalIDs: map[string]string{
			"imdb":            "tt0388629",
			"tmdb":            "37854",
			"tvdb":            "81797",
			"episodeTvdb":     "11700062",
			"absoluteEpisode": "1165",
		},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() watched duplicate error = %v", err)
	}

	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:37854:s23e10",
		Name:          "A Welcome with Friends' Cups and Intruders Seeking Loki",
		Watched:       &unwatched,
		WatchedAt:     time.Date(2026, 6, 11, 1, 19, 45, 0, time.UTC),
		SeriesID:      "tmdb:tv:37854",
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 10,
		ExternalIDs: map[string]string{
			"imdb":            "tt0388629",
			"tmdb":            "37854",
			"tvdb":            "81797",
			"episodeTvdb":     "11700062",
			"absoluteEpisode": "1165",
		},
	}}); err != nil {
		t.Fatalf("ImportWatchHistory() unwatched duplicate error = %v", err)
	}

	duplicate, err := svc.GetWatchHistoryItem(userID, "episode", "tmdb:tv:37854:s23e10")
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if duplicate == nil {
		t.Fatal("expected TMDB survivor history row")
	}
	if duplicate.Watched {
		t.Fatalf("expected TMDB survivor to be unwatched: %+v", duplicate)
	}
	svc.mu.RLock()
	_, oldKeyExists := svc.watchHistory[userID][makeWatchKey("episode", "tvdb:series:81797:s23e10")]
	svc.mu.RUnlock()
	if oldKeyExists {
		t.Fatal("expected TVDB duplicate storage row to be rekeyed away")
	}
	alias, err := svc.GetWatchHistoryItem(userID, "episode", "tvdb:series:81797:s23e10")
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() alias lookup error = %v", err)
	}
	if alias == nil || alias.ItemID != "tmdb:tv:37854:s23e10" {
		t.Fatalf("expected TVDB alias lookup to resolve to TMDB survivor, got %+v", alias)
	}
}

func TestReconcileEquivalentEpisodeWatchHistoryNewestStateWins(t *testing.T) {
	older := time.Date(2026, 6, 11, 1, 2, 55, 0, time.UTC)
	newer := time.Date(2026, 6, 11, 1, 19, 45, 0, time.UTC)
	perUser := map[string]models.WatchHistoryItem{
		"episode:tvdb:series:81797:s23e10": {
			ID:            "episode:tvdb:series:81797:s23e10",
			MediaType:     "episode",
			ItemID:        "tvdb:series:81797:s23e10",
			SeriesID:      "tvdb:series:81797",
			SeriesName:    "One Piece",
			SeasonNumber:  23,
			EpisodeNumber: 10,
			Watched:       true,
			WatchedAt:     older,
			UpdatedAt:     older,
			ExternalIDs: map[string]string{
				"imdb":            "tt0388629",
				"tmdb":            "37854",
				"tvdb":            "81797",
				"episodeTvdb":     "11700062",
				"absoluteEpisode": "1165",
			},
		},
		"episode:tmdb:tv:37854:s23e10": {
			ID:            "episode:tmdb:tv:37854:s23e10",
			MediaType:     "episode",
			ItemID:        "tmdb:tv:37854:s23e10",
			SeriesID:      "tmdb:tv:37854",
			SeriesName:    "One Piece",
			SeasonNumber:  23,
			EpisodeNumber: 10,
			Watched:       false,
			WatchedAt:     newer,
			UpdatedAt:     newer,
			ExternalIDs: map[string]string{
				"imdb":            "tt0388629",
				"tmdb":            "37854",
				"tvdb":            "81797",
				"episodeTvdb":     "11700062",
				"absoluteEpisode": "1165",
			},
		},
	}

	if !reconcileEquivalentEpisodeWatchHistoryLocked(perUser) {
		t.Fatal("expected reconciliation to update stale duplicate")
	}
	if perUser["episode:tvdb:series:81797:s23e10"].Watched {
		t.Fatalf("expected newest unwatched state to win: %+v", perUser["episode:tvdb:series:81797:s23e10"])
	}
	if perUser["episode:tmdb:tv:37854:s23e10"].Watched {
		t.Fatalf("expected canonical row to keep newest unwatched state: %+v", perUser["episode:tmdb:tv:37854:s23e10"])
	}
}

func TestReconcileEquivalentEpisodeWatchHistoryFindsLegacyAbsoluteAlias(t *testing.T) {
	older := time.Date(2026, 6, 11, 1, 2, 55, 0, time.UTC)
	newer := older.Add(time.Hour)
	legacyKey := "episode:tvdb:series:81797:s23e1165"
	canonicalKey := "episode:tmdb:tv:37854:s23e10"
	perUser := map[string]models.WatchHistoryItem{
		legacyKey: {
			ID: legacyKey, MediaType: "episode", ItemID: "tvdb:series:81797:s23e1165",
			SeriesID: "tvdb:series:81797", SeasonNumber: 23, EpisodeNumber: 1165,
			Watched: false, WatchedAt: older, UpdatedAt: older,
			ExternalIDs: map[string]string{"tmdb": "37854", "tvdb": "81797"},
		},
		canonicalKey: {
			ID: canonicalKey, MediaType: "episode", ItemID: "tmdb:tv:37854:s23e10",
			SeriesID: "tmdb:tv:37854", SeasonNumber: 23, EpisodeNumber: 10,
			Watched: true, WatchedAt: newer, UpdatedAt: newer,
			ExternalIDs: map[string]string{
				"tmdb": "37854", "tvdb": "81797", "episodeTvdb": "11700062", "absoluteEpisode": "1165",
			},
		},
	}

	if !reconcileEquivalentEpisodeWatchHistoryLocked(perUser) {
		t.Fatal("expected legacy absolute alias reconciliation to change history")
	}
	if got := perUser[legacyKey]; !got.Watched || !got.UpdatedAt.Equal(newer) {
		t.Fatalf("legacy alias did not receive canonical state: %+v", got)
	}
}

func TestReconcileEquivalentEpisodeWatchHistoryScalesToLargeHistory(t *testing.T) {
	const (
		seriesCount     = 70
		episodesPerShow = 50
	)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	perUser := make(map[string]models.WatchHistoryItem, seriesCount*episodesPerShow*2)
	for series := 1; series <= seriesCount; series++ {
		for episode := 1; episode <= episodesPerShow; episode++ {
			olderKey := fmt.Sprintf("episode:tvdb:series:%d:s01e%02d", series, episode)
			newerKey := fmt.Sprintf("episode:tmdb:tv:%d:s01e%02d", series, episode)
			externalIDs := map[string]string{
				"tmdb":        strconv.Itoa(series),
				"tvdb":        strconv.Itoa(series),
				"episodeTvdb": fmt.Sprintf("%d-%d", series, episode),
			}
			perUser[olderKey] = models.WatchHistoryItem{
				ID: olderKey, MediaType: "episode", ItemID: strings.TrimPrefix(olderKey, "episode:"),
				SeriesID: fmt.Sprintf("tvdb:series:%d", series), SeasonNumber: 1, EpisodeNumber: episode,
				Watched: false, UpdatedAt: base, ExternalIDs: maps.Clone(externalIDs),
			}
			perUser[newerKey] = models.WatchHistoryItem{
				ID: newerKey, MediaType: "episode", ItemID: strings.TrimPrefix(newerKey, "episode:"),
				SeriesID: fmt.Sprintf("tmdb:tv:%d", series), SeasonNumber: 1, EpisodeNumber: episode,
				Watched: true, WatchedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour), ExternalIDs: maps.Clone(externalIDs),
			}
		}
	}

	started := time.Now()
	if !reconcileEquivalentEpisodeWatchHistoryLocked(perUser) {
		t.Fatal("expected large history reconciliation to update provider aliases")
	}
	elapsed := time.Since(started)
	if elapsed > 5*time.Second {
		t.Fatalf("indexed reconciliation took %s for %d rows", elapsed, len(perUser))
	}
	if got := perUser["episode:tvdb:series:1:s01e01"]; !got.Watched {
		t.Fatalf("older provider alias was not reconciled: %+v", got)
	}
	t.Logf("reconciled %d history rows in %s", len(perUser), elapsed)
}

func TestSyncEquivalentEpisodeWatchHistoryPreservesNewerManualUnwatch(t *testing.T) {
	watchedAt := time.Date(2026, 6, 12, 8, 52, 12, 0, time.UTC)
	manualUnwatchAt := time.Date(2026, 6, 12, 16, 43, 5, 0, time.UTC)
	sourceKey := "episode:tmdb:tv:220102:s01e04"
	targetKey := "episode:tmdb:tv:220102:s01e05"
	perUser := map[string]models.WatchHistoryItem{
		sourceKey: {
			ID:            sourceKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:220102:s01e04",
			Name:          "A Mistake I'll Never Make Again",
			SeriesID:      "tmdb:tv:220102",
			SeriesName:    "Spider-Noir",
			SeasonNumber:  1,
			EpisodeNumber: 4,
			Watched:       true,
			WatchedAt:     watchedAt,
			UpdatedAt:     watchedAt,
			ExternalIDs: map[string]string{
				"imdb":            "tt30460310",
				"tmdb":            "220102",
				"tvdb":            "450033",
				"episodeTvdb":     "11610259",
				"absoluteEpisode": "4",
			},
		},
		targetKey: {
			ID:            targetKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:220102:s01e05",
			Name:          "Betrayal",
			SeriesID:      "tmdb:tv:220102",
			SeriesName:    "Spider-Noir",
			SeasonNumber:  1,
			EpisodeNumber: 5,
			Watched:       false,
			WatchedAt:     watchedAt,
			UpdatedAt:     manualUnwatchAt,
			ExternalIDs: map[string]string{
				"imdb":            "tt30460310",
				"tmdb":            "220102",
				"tvdb":            "450033",
				"episodeTvdb":     "11610259",
				"absoluteEpisode": "4",
			},
		},
	}

	syncEquivalentEpisodeWatchHistoryLocked(perUser, sourceKey, perUser[sourceKey])

	target := perUser[targetKey]
	if target.Watched {
		t.Fatalf("expected newer manual unwatch to survive equivalent sync: %+v", target)
	}
	if !target.UpdatedAt.Equal(manualUnwatchAt) {
		t.Fatalf("expected target updatedAt %s, got %s", manualUnwatchAt, target.UpdatedAt)
	}
}

func TestSyncEquivalentEpisodeWatchHistorySkipsConflictingSeriesIdentity(t *testing.T) {
	watchedAt := time.Date(2026, 6, 10, 23, 30, 0, 0, time.UTC)
	manualUnwatchAt := time.Date(2026, 6, 12, 17, 2, 34, 0, time.UTC)
	sourceKey := "episode:tmdb:tv:220102:s01e05"
	targetKey := "episode:tmdb:tv:4629:s01e06"
	perUser := map[string]models.WatchHistoryItem{
		sourceKey: {
			ID:            sourceKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:220102:s01e05",
			Name:          "Betrayal",
			SeriesID:      "tmdb:tv:220102",
			SeriesName:    "Spider-Noir",
			SeasonNumber:  1,
			EpisodeNumber: 5,
			Watched:       false,
			WatchedAt:     watchedAt,
			UpdatedAt:     manualUnwatchAt,
			ExternalIDs: map[string]string{
				"imdb":            "tt30460310",
				"tmdb":            "220102",
				"tvdb":            "450033",
				"episodeTvdb":     "11610260",
				"absoluteEpisode": "5",
			},
		},
		targetKey: {
			ID:            targetKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:4629:s01e06",
			Name:          "The First Commandment",
			SeriesID:      "tmdb:tv:4629",
			SeriesName:    "Stargate SG-1",
			SeasonNumber:  1,
			EpisodeNumber: 6,
			Watched:       true,
			WatchedAt:     watchedAt,
			UpdatedAt:     watchedAt,
			ExternalIDs: map[string]string{
				"imdb":            "tt0118480",
				"tmdb":            "4629",
				"tvdb":            "72449",
				"trakt":           "4605",
				"episodeImdb":     "tt0709188",
				"episodeTmdb":     "336047",
				"episodeTvdb":     "11610260",
				"episodeTrakt":    "344116",
				"absoluteEpisode": "5",
			},
		},
	}

	syncEquivalentEpisodeWatchHistoryLocked(perUser, sourceKey, perUser[sourceKey])

	target := perUser[targetKey]
	if !target.Watched {
		t.Fatalf("expected conflicting Stargate row to keep its watched state: %+v", target)
	}
	if target.ExternalIDs["tmdb"] != "4629" || target.ExternalIDs["tvdb"] != "72449" {
		t.Fatalf("expected conflicting Stargate row to keep series IDs, got %#v", target.ExternalIDs)
	}
	if !target.UpdatedAt.Equal(watchedAt) {
		t.Fatalf("expected target updatedAt %s, got %s", watchedAt, target.UpdatedAt)
	}
}

func TestSyncEquivalentEpisodeWatchHistorySkipsAdjacentAbsoluteEpisodeInSameSeries(t *testing.T) {
	watchedAt := time.Date(2026, 6, 10, 23, 30, 0, 0, time.UTC)
	manualUnwatchAt := time.Date(2026, 6, 12, 17, 2, 34, 0, time.UTC)
	sourceKey := "episode:tmdb:tv:4629:s01e06"
	targetKey := "episode:tmdb:tv:4629:s01e05"
	perUser := map[string]models.WatchHistoryItem{
		sourceKey: {
			ID:            sourceKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:4629:s01e06",
			Name:          "The First Commandment",
			SeriesID:      "tmdb:tv:4629",
			SeriesName:    "Stargate SG-1",
			SeasonNumber:  1,
			EpisodeNumber: 6,
			Watched:       false,
			WatchedAt:     watchedAt,
			UpdatedAt:     manualUnwatchAt,
			ExternalIDs: map[string]string{
				"imdb":            "tt0118480",
				"tmdb":            "4629",
				"tvdb":            "72449",
				"trakt":           "4605",
				"episodeImdb":     "tt0709188",
				"episodeTmdb":     "336047",
				"episodeTvdb":     "85755",
				"episodeTrakt":    "344116",
				"absoluteEpisode": "5",
			},
		},
		targetKey: {
			ID:            targetKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:4629:s01e05",
			Name:          "The Broca Divide",
			SeriesID:      "tmdb:tv:4629",
			SeriesName:    "Stargate SG-1",
			SeasonNumber:  1,
			EpisodeNumber: 5,
			Watched:       true,
			WatchedAt:     watchedAt,
			UpdatedAt:     watchedAt,
			ExternalIDs: map[string]string{
				"imdb":            "tt0118480",
				"tmdb":            "4629",
				"tvdb":            "72449",
				"trakt":           "4605",
				"episodeImdb":     "tt0709181",
				"episodeTmdb":     "336045",
				"episodeTvdb":     "85754",
				"episodeTrakt":    "344115",
				"absoluteEpisode": "4",
			},
		},
	}

	syncEquivalentEpisodeWatchHistoryLocked(perUser, sourceKey, perUser[sourceKey])

	target := perUser[targetKey]
	if !target.Watched {
		t.Fatalf("expected adjacent episode to keep its watched state: %+v", target)
	}
	if target.ExternalIDs["episodeTvdb"] != "85754" {
		t.Fatalf("expected adjacent episode to keep its episode IDs, got %#v", target.ExternalIDs)
	}
}

func TestSyncEquivalentEpisodeWatchHistorySkipsStaleAbsoluteCollisionInSameSeries(t *testing.T) {
	older := time.Date(2026, 8, 11, 21, 0, 0, 0, time.UTC)
	completedAt := time.Date(2026, 8, 11, 22, 2, 12, 0, time.UTC)
	sourceKey := "episode:tmdb:tv:4629:s04e11"
	targetKey := "episode:tmdb:tv:4629:s04e12"
	perUser := map[string]models.WatchHistoryItem{
		sourceKey: {
			ID:            sourceKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:4629:s04e11",
			Name:          "Point of No Return",
			SeriesID:      "tmdb:tv:4629",
			SeriesName:    "Stargate SG-1",
			SeasonNumber:  4,
			EpisodeNumber: 11,
			Watched:       true,
			WatchedAt:     completedAt,
			UpdatedAt:     completedAt,
			ExternalIDs: map[string]string{
				"imdb":            "tt0118480",
				"tmdb":            "4629",
				"tvdb":            "72449",
				"episodeTvdb":     "85827",
				"absoluteEpisode": "77",
			},
		},
		targetKey: {
			ID:            targetKey,
			MediaType:     "episode",
			ItemID:        "tmdb:tv:4629:s04e12",
			Name:          "Tangent",
			SeriesID:      "tmdb:tv:4629",
			SeriesName:    "Stargate SG-1",
			SeasonNumber:  4,
			EpisodeNumber: 12,
			Watched:       false,
			WatchedAt:     older,
			UpdatedAt:     older,
			ExternalIDs: map[string]string{
				"imdb":        "tt0118480",
				"tmdb":        "4629",
				"tvdb":        "72449",
				"episodeTvdb": "85828",
				// Stale metadata collides with the freshly resolved E11 absolute number.
				"absoluteEpisode": "77",
			},
		},
	}

	syncEquivalentEpisodeWatchHistoryLocked(perUser, sourceKey, perUser[sourceKey])

	target := perUser[targetKey]
	if target.Watched {
		t.Fatalf("expected adjacent episode with a different episode ID to remain unwatched: %+v", target)
	}
	if !target.UpdatedAt.Equal(older) {
		t.Fatalf("expected adjacent episode updatedAt %s, got %s", older, target.UpdatedAt)
	}
	if target.ExternalIDs["episodeTvdb"] != "85828" {
		t.Fatalf("expected adjacent episode to keep its episode ID, got %#v", target.ExternalIDs)
	}
}

func TestUpdateWatchHistoryDoesNotPropagateStaleAbsoluteCollision(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-stale-absolute-collision"
	older := time.Date(2026, 8, 11, 21, 0, 0, 0, time.UTC)
	completedAt := time.Date(2026, 8, 11, 22, 2, 12, 0, time.UTC)
	unwatched := false
	watched := true
	showIDs := map[string]string{
		"imdb": "tt0118480",
		"tmdb": "4629",
		"tvdb": "72449",
	}

	episode12IDs := maps.Clone(showIDs)
	episode12IDs["episodeTvdb"] = "85828"
	episode12IDs["absoluteEpisode"] = "77"
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:4629:s04e12",
		Name:          "Tangent",
		Watched:       &unwatched,
		WatchedAt:     older,
		SeriesID:      "tmdb:tv:4629",
		SeriesName:    "Stargate SG-1",
		SeasonNumber:  4,
		EpisodeNumber: 12,
		ExternalIDs:   episode12IDs,
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() E12 error = %v", err)
	}

	episode11IDs := maps.Clone(showIDs)
	episode11IDs["episodeTvdb"] = "85827"
	episode11IDs["absoluteEpisode"] = "77"
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:4629:s04e11",
		Name:          "Point of No Return",
		Watched:       &watched,
		WatchedAt:     completedAt,
		SeriesID:      "tmdb:tv:4629",
		SeriesName:    "Stargate SG-1",
		SeasonNumber:  4,
		EpisodeNumber: 11,
		ExternalIDs:   episode11IDs,
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() E11 error = %v", err)
	}

	episode12, err := svc.GetWatchHistoryItem(userID, "episode", "tmdb:tv:4629:s04e12")
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() E12 error = %v", err)
	}
	if episode12 == nil {
		t.Fatal("expected E12 history row")
	}
	if episode12.Watched {
		t.Fatalf("expected E12 to remain unwatched after E11 completion: %+v", episode12)
	}
	if !episode12.UpdatedAt.Equal(older) {
		t.Fatalf("expected E12 updatedAt %s, got %s", older, episode12.UpdatedAt)
	}
}

func TestSyncEquivalentEpisodeWatchHistorySkipsAbsoluteCollisionWithMissingEpisodeID(t *testing.T) {
	older := time.Date(2026, 6, 10, 23, 30, 26, 0, time.UTC)
	completedAt := time.Date(2026, 8, 8, 14, 24, 29, 0, time.UTC)
	sourceKey := "episode:tmdb:tv:4629:s01e09"
	targetKey := "episode:tmdb:tv:4629:s01e10"
	perUser := map[string]models.WatchHistoryItem{
		sourceKey: {
			ID: sourceKey, MediaType: "episode", ItemID: "tmdb:tv:4629:s01e09",
			SeriesID: "tmdb:tv:4629", SeriesName: "Stargate SG-1",
			SeasonNumber: 1, EpisodeNumber: 9, Watched: true, WatchedAt: completedAt, UpdatedAt: completedAt,
			ExternalIDs: map[string]string{
				"imdb": "tt0118480", "tmdb": "4629", "tvdb": "72449",
				"episodeTvdb": "85758", "absoluteEpisode": "9",
			},
		},
		targetKey: {
			ID: targetKey, MediaType: "episode", ItemID: "tmdb:tv:4629:s01e10",
			SeriesID: "tmdb:tv:4629", SeriesName: "Stargate SG-1",
			SeasonNumber: 1, EpisodeNumber: 10, Watched: false, WatchedAt: older, UpdatedAt: older,
			ExternalIDs: map[string]string{
				"imdb": "tt0118480", "tmdb": "4629", "tvdb": "72449", "absoluteEpisode": "9",
			},
		},
	}

	syncEquivalentEpisodeWatchHistoryLocked(perUser, sourceKey, perUser[sourceKey])

	if target := perUser[targetKey]; target.Watched || !target.UpdatedAt.Equal(older) {
		t.Fatalf("expected incomplete adjacent row to remain unchanged: %+v", target)
	}
}

// TestUpdatePlaybackProgress_CanonicalKeyIsOrderIndependent verifies that the
// surviving key is the canonical TMDB one regardless of which provider scheme
// wrote last — i.e. a TVDB-first sync followed by a native TMDB play converges
// to the same single TMDB-keyed entry as the reverse order.
func TestUpdatePlaybackProgress_CanonicalKeyIsOrderIndependent(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-order-independent"
	externalIDs := map[string]string{"tvdb": "450033", "tmdb": "220102", "imdb": "tt30460310"}

	// TVDB-keyed sync writes first (the importers prefer TVDB)...
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType: "episode", ItemID: "tvdb:series:450033:s01e03",
		Position: 600, Duration: 2400, SeriesID: "tvdb:series:450033",
		SeasonNumber: 1, EpisodeNumber: 3, ExternalIDs: externalIDs,
	}); err != nil {
		t.Fatalf("tvdb UpdatePlaybackProgress() error = %v", err)
	}

	// ...then a native TMDB-keyed play resumes the same episode.
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType: "episode", ItemID: "tmdb:tv:220102:s01e03",
		Position: 1500, Duration: 2400, SeriesID: "tmdb:tv:220102",
		SeasonNumber: 1, EpisodeNumber: 3, ExternalIDs: externalIDs,
	}); err != nil {
		t.Fatalf("tmdb UpdatePlaybackProgress() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 consolidated progress item, got %d: %+v", len(progressItems), progressItems)
	}
	if progressItems[0].ItemID != "tmdb:tv:220102:s01e03" {
		t.Fatalf("expected canonical TMDB key, got %q", progressItems[0].ItemID)
	}
	if progressItems[0].Position != 1500 {
		t.Fatalf("expected latest position 1500 retained, got %v", progressItems[0].Position)
	}
}

func TestBuildCanonicalSeriesIDMap_UsesExternalProviderAliases(t *testing.T) {
	items := []models.WatchHistoryItem{
		{
			MediaType:   "episode",
			ItemID:      "tvdb:series:450033:s01e04",
			SeriesID:    "tvdb:series:450033",
			SeriesName:  "Spider-Noir",
			ExternalIDs: map[string]string{"tvdb": "450033", "tmdb": "220102", "imdb": "tt30460310"},
		},
	}
	progressItems := []models.PlaybackProgress{
		{
			MediaType:     "episode",
			ItemID:        "tvdb:series:360261:s01e01",
			SeriesID:      "tvdb:series:360261",
			SeriesName:    "Spider-Noir",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			ExternalIDs:   map[string]string{"tvdb": "450033", "tmdb": "220102", "imdb": "tt30460310"},
		},
	}

	canonical := buildCanonicalSeriesIDMap(items, progressItems)
	if got := canonical["tvdb:series:360261"]; got != "tvdb:series:360261" {
		t.Fatalf("expected contradictory stale TVDB series ID to stay isolated, got %q", got)
	}
	if got := canonical["tvdb:series:450033"]; got != "tmdb:tv:220102" {
		t.Fatalf("expected TVDB alias to resolve to TMDB alias, got %q", got)
	}
	if got := canonical["tmdb:tv:220102"]; got != "tmdb:tv:220102" {
		t.Fatalf("expected TMDB alias to resolve to itself, got %q", got)
	}
}

func TestBuildCanonicalSeriesIDMap_UsesProviderIDsForContradictoryRows(t *testing.T) {
	items := []models.WatchHistoryItem{
		{
			MediaType:  "episode",
			ItemID:     "tmdb:tv:220102:s01e02",
			SeriesID:   "tmdb:tv:220102",
			SeriesName: "Spider-Noir",
			ExternalIDs: map[string]string{
				"tmdb":    "4629",
				"tvdb":    "72449",
				"imdb":    "tt0118480",
				"titleId": "tmdb:tv:220102",
			},
		},
		{
			MediaType:  "episode",
			ItemID:     "tvdb:series:72449:s01e01",
			SeriesID:   "tvdb:series:72449",
			SeriesName: "Stargate SG-1",
			ExternalIDs: map[string]string{
				"tmdb": "4629",
				"tvdb": "72449",
				"imdb": "tt0118480",
			},
		},
	}
	progressItems := []models.PlaybackProgress{
		{
			MediaType:     "episode",
			ItemID:        "tvdb:series:450033:s01e05",
			SeriesID:      "tvdb:series:450033",
			SeriesName:    "Spider-Noir",
			SeasonNumber:  1,
			EpisodeNumber: 5,
			ExternalIDs: map[string]string{
				"tvdb":    "450033",
				"imdb":    "tt30460310",
				"titleId": "tvdb:series:450033",
			},
		},
	}

	canonical := buildCanonicalSeriesIDMap(items, progressItems)
	if got := canonical["tmdb:tv:220102"]; got != "tmdb:tv:220102" {
		t.Fatalf("expected contradictory Spider-Noir TMDB row to stay on reliable series ID, got %q", got)
	}
	if got := canonical["tvdb:series:72449"]; got != "tmdb:tv:4629" {
		t.Fatalf("expected Stargate row to resolve within its own clean external IDs, got %q", got)
	}
	if got := canonical["tvdb:series:450033"]; got != "tvdb:series:450033" {
		t.Fatalf("expected Spider-Noir TVDB progress without TMDB ID to stay on TVDB key, got %q", got)
	}
}

func TestBuildCanonicalSeriesIDMap_ProviderIDsWinOverItemIDBridgeForPollutedRows(t *testing.T) {
	items := []models.WatchHistoryItem{
		{
			MediaType:   "episode",
			ItemID:      "tvdb:series:450033:s01e04",
			SeriesID:    "tvdb:series:450033",
			SeriesName:  "Spider-Noir",
			ExternalIDs: map[string]string{"tvdb": "450033", "imdb": "tt30460310"},
		},
		{
			MediaType:   "episode",
			ItemID:      "tvdb:series:450033:s01e02",
			SeriesID:    "tmdb:tv:220102",
			SeriesName:  "Spider-Noir",
			ExternalIDs: map[string]string{"tmdb": "4629", "tvdb": "72449", "imdb": "tt0118480"},
		},
	}

	canonical := buildCanonicalSeriesIDMap(items, nil)
	if got := resolveCanonicalID(canonical, "tvdb:series:450033"); got != "tmdb:tv:220102" {
		t.Fatalf("expected clean TVDB row to merge through reliable itemID bridge, got %q", got)
	}
	if got := resolveCanonicalID(canonical, "tmdb:tv:220102"); got != "tmdb:tv:220102" {
		t.Fatalf("expected contradictory TMDB row to stay on reliable series ID, got %q", got)
	}
}

func TestContinueWatching_IgnoresContradictoryExternalIDGapsBeforeLaterWatchedEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "cw-corrupt-gaps"
	watched := true
	unwatched := false
	now := time.Now().UTC()
	svc.SetMetadataService(&mockMetadataService{
		seriesByID: map[string]*models.SeriesDetails{
			"tmdb:tv:220102": {
				Title: models.Title{ID: "tmdb:tv:220102", Name: "Spider-Noir", TMDBID: 220102, TVDBID: 450033},
				Seasons: []models.SeriesSeason{{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "spider-1", Name: "Step Into My Office", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2026-05-01"},
						{ID: "spider-2", Name: "Tread Lightly", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2026-05-08"},
						{ID: "spider-3", Name: "Double Cross", SeasonNumber: 1, EpisodeNumber: 3, AiredDate: "2026-05-15"},
						{ID: "spider-4", Name: "A Mistake I'll Never Make Again", SeasonNumber: 1, EpisodeNumber: 4, AiredDate: "2026-05-22"},
						{ID: "spider-5", Name: "Betrayal", SeasonNumber: 1, EpisodeNumber: 5, AiredDate: "2026-05-29"},
					},
				}},
			},
		},
	})

	updates := []models.WatchHistoryUpdate{
		{MediaType: "episode", ItemID: "tvdb:series:450033:s01e01", SeriesID: "tvdb:series:450033", SeriesName: "Spider-Noir", Name: "Step Into My Office", SeasonNumber: 1, EpisodeNumber: 1, Watched: &watched, WatchedAt: now.Add(-4 * time.Hour), ExternalIDs: map[string]string{"tvdb": "450033", "imdb": "tt30460310"}},
		{MediaType: "episode", ItemID: "tvdb:series:450033:s01e02", SeriesID: "tmdb:tv:220102", SeriesName: "Spider-Noir", Name: "Tread Lightly", SeasonNumber: 1, EpisodeNumber: 2, Watched: &unwatched, WatchedAt: now.Add(-3 * time.Hour), ExternalIDs: map[string]string{"tmdb": "4629", "tvdb": "72449", "imdb": "tt0118480"}},
		{MediaType: "episode", ItemID: "tmdb:tv:220102:s01e03", SeriesID: "tmdb:tv:220102", SeriesName: "Spider-Noir", Name: "Double Cross", SeasonNumber: 1, EpisodeNumber: 3, Watched: &unwatched, WatchedAt: now.Add(-2 * time.Hour), ExternalIDs: map[string]string{"tmdb": "4629", "tvdb": "72449", "imdb": "tt0118480"}},
		{MediaType: "episode", ItemID: "tvdb:series:450033:s01e04", SeriesID: "tvdb:series:450033", SeriesName: "Spider-Noir", Name: "A Mistake I'll Never Make Again", SeasonNumber: 1, EpisodeNumber: 4, Watched: &watched, WatchedAt: now.Add(-1 * time.Hour), ExternalIDs: map[string]string{"tvdb": "450033", "imdb": "tt30460310"}},
	}
	for _, update := range updates {
		if _, err := svc.UpdateWatchHistory(userID, update); err != nil {
			t.Fatalf("UpdateWatchHistory(%s) error = %v", update.ItemID, err)
		}
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one Spider-Noir item, got %d: %+v", len(items), items)
	}
	if items[0].WatchedEpisodeCount != 2 {
		t.Fatalf("expected contradictory E2/E3 gaps not to count as watched, got %d", items[0].WatchedEpisodeCount)
	}
	if items[0].NextEpisode == nil || items[0].NextEpisode.EpisodeNumber != 5 {
		t.Fatalf("expected next episode S01E05, got %+v", items[0].NextEpisode)
	}
}

func TestContinueWatching_CorruptedFutureRowsDoNotRewindNextEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "cw-corrupt-future"
	watched := true
	unwatched := false
	now := time.Now().UTC()
	episodes := make([]models.SeriesEpisode, 0, 15)
	for i := 1; i <= 15; i++ {
		episodes = append(episodes, models.SeriesEpisode{
			ID:            fmt.Sprintf("pitt-%d", i),
			Name:          fmt.Sprintf("%d:00", i+6),
			SeasonNumber:  2,
			EpisodeNumber: i,
			AiredDate:     "2026-05-01",
		})
	}
	svc.SetMetadataService(&mockMetadataService{
		seriesByID: map[string]*models.SeriesDetails{
			"tmdb:tv:250307": {
				Title: models.Title{ID: "tmdb:tv:250307", Name: "The Pitt", TMDBID: 250307, TVDBID: 448176},
				Seasons: []models.SeriesSeason{{
					Number:   2,
					Episodes: episodes,
				}},
			},
		},
	})

	for ep := 1; ep <= 9; ep++ {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType: "episode", ItemID: fmt.Sprintf("tvdb:series:448176:s02e%02d", ep),
			SeriesID: "tvdb:series:448176", SeriesName: "The Pitt", Name: fmt.Sprintf("%d:00", ep+6),
			SeasonNumber: 2, EpisodeNumber: ep, Watched: &watched, WatchedAt: now.Add(time.Duration(ep) * time.Minute),
			ExternalIDs: map[string]string{"tmdb": "250307", "tvdb": "448176", "imdb": "tt31938062"},
		}); err != nil {
			t.Fatalf("watched S02E%02d error = %v", ep, err)
		}
	}
	for ep := 10; ep <= 12; ep++ {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType: "episode", ItemID: fmt.Sprintf("tvdb:series:448176:s02e%02d", ep),
			SeriesID: "tvdb:series:448176", SeriesName: "The Pitt", Name: fmt.Sprintf("%d:00", ep+6),
			SeasonNumber: 2, EpisodeNumber: ep, Watched: &unwatched, WatchedAt: now.Add(time.Duration(ep) * time.Minute),
			ExternalIDs: map[string]string{"tmdb": "4629", "tvdb": "72449", "imdb": "tt0118480", "titleId": "tvdb:series:448176"},
		}); err != nil {
			t.Fatalf("corrupt S02E%02d error = %v", ep, err)
		}
	}
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType: "episode", ItemID: "tvdb:series:448176:s02e13",
		SeriesID: "tvdb:series:448176", SeriesName: "The Pitt", Name: "7:00 P.M.",
		SeasonNumber: 2, EpisodeNumber: 13, Watched: &watched, WatchedAt: now.Add(13 * time.Minute),
		ExternalIDs: map[string]string{"tmdb": "250307", "tvdb": "448176", "imdb": "tt31938062"},
	}); err != nil {
		t.Fatalf("watched S02E13 error = %v", err)
	}
	for ep := 14; ep <= 15; ep++ {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType: "episode", ItemID: fmt.Sprintf("tvdb:series:448176:s02e%02d", ep),
			SeriesID: "tvdb:series:448176", SeriesName: "The Pitt", Name: fmt.Sprintf("%d:00", ep+6),
			SeasonNumber: 2, EpisodeNumber: ep, Watched: &unwatched, WatchedAt: now.Add(time.Duration(ep) * time.Minute),
			ExternalIDs: map[string]string{"tmdb": "4629", "tvdb": "72449", "imdb": "tt0118480", "titleId": "tvdb:series:448176"},
		}); err != nil {
			t.Fatalf("corrupt future S02E%02d error = %v", ep, err)
		}
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one Pitt item, got %d: %+v", len(items), items)
	}
	if items[0].WatchedEpisodeCount != 10 {
		t.Fatalf("expected corrupted S02E10-S02E12 gaps not to count as watched, got %d", items[0].WatchedEpisodeCount)
	}
	if items[0].NextEpisode == nil || items[0].NextEpisode.EpisodeNumber != 14 {
		t.Fatalf("expected next episode to advance to S02E14, got %+v", items[0].NextEpisode)
	}
}

func TestUpdatePlaybackProgress_DedupesCrossProviderEpisodeProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-progress-dedupe"
	externalIDs := map[string]string{
		"tvdb": "393810",
		"tmdb": "114868",
		"imdb": "tt13676344",
	}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:114868:s03e11",
		Position:      600,
		Duration:      2400,
		SeriesID:      "tmdb:tv:114868",
		SeriesName:    "Record of Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		EpisodeName:   "Episode 11",
		ExternalIDs:   externalIDs,
	}); err != nil {
		t.Fatalf("first UpdatePlaybackProgress() error = %v", err)
	}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:393810:s03e11",
		Position:      900,
		Duration:      2400,
		SeriesID:      "tvdb:series:393810",
		SeriesName:    "Record of Ragnarok",
		SeasonNumber:  3,
		EpisodeNumber: 11,
		EpisodeName:   "Episode 11",
		ExternalIDs:   externalIDs,
	}); err != nil {
		t.Fatalf("second UpdatePlaybackProgress() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 deduped progress item, got %d: %+v", len(progressItems), progressItems)
	}
	// The canonical TMDB key wins deterministically (not the last writer),
	// while the latest playback data is still retained under it.
	if progressItems[0].ItemID != "tmdb:tv:114868:s03e11" {
		t.Fatalf("expected canonical TMDB key to win, got %q", progressItems[0].ItemID)
	}
	if progressItems[0].Position != 900 {
		t.Fatalf("expected latest position 900 retained, got %v", progressItems[0].Position)
	}
}

func TestUpdatePlaybackProgress_DoesNotDedupeDifferentSeriesWithSameAbsoluteEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-progress-absolute-collision"
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:125988:s02e01",
		Position:      300,
		Duration:      3600,
		SeriesID:      "tmdb:tv:125988",
		SeriesName:    "Silo",
		SeasonNumber:  2,
		EpisodeNumber: 1,
		EpisodeName:   "The Engineer",
		ExternalIDs: map[string]string{
			"imdb":            "tt14688458",
			"tmdb":            "125988",
			"tvdb":            "403245",
			"episodeTvdb":     "10232256",
			"absoluteEpisode": "11",
		},
	}); err != nil {
		t.Fatalf("Silo UpdatePlaybackProgress() error = %v", err)
	}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:138502:s02e01",
		Position:      600,
		Duration:      1800,
		SeriesID:      "tmdb:tv:138502",
		SeriesName:    "X-Men '97",
		SeasonNumber:  2,
		EpisodeNumber: 1,
		EpisodeName:   "Days of Past Future",
		ExternalIDs: map[string]string{
			"imdb":            "tt16026746",
			"tmdb":            "138502",
			"tvdb":            "412432",
			"episodeTvdb":     "11755858",
			"absoluteEpisode": "11",
		},
	}); err != nil {
		t.Fatalf("X-Men UpdatePlaybackProgress() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 2 {
		t.Fatalf("expected unrelated series to remain separate, got %d: %+v", len(progressItems), progressItems)
	}
}

func TestUpdatePlaybackProgress_DedupesCrossProviderMovieProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-movie-progress-dedupe"
	externalIDs := map[string]string{
		"tvdb": "77",
		"tmdb": "269149",
		"imdb": "tt2948356",
	}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "tmdb:movie:269149",
		MovieName:      "Zootopia",
		Position:       1200,
		Duration:       4000,
		ExternalIDs:    externalIDs,
		PercentWatched: 30,
	}); err != nil {
		t.Fatalf("first UpdatePlaybackProgress() error = %v", err)
	}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "tvdb:movie:77",
		MovieName:      "Zootopia",
		Position:       2200,
		Duration:       4000,
		ExternalIDs:    externalIDs,
		PercentWatched: 55,
	}); err != nil {
		t.Fatalf("second UpdatePlaybackProgress() error = %v", err)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 deduped movie progress item, got %d: %+v", len(progressItems), progressItems)
	}
	// The canonical TMDB key wins deterministically (not the last writer),
	// while the latest playback data is still retained under it.
	if progressItems[0].ItemID != "tmdb:movie:269149" {
		t.Fatalf("expected canonical TMDB key to win, got %q", progressItems[0].ItemID)
	}
	if progressItems[0].Position != 2200 {
		t.Fatalf("expected latest position 2200 retained, got %v", progressItems[0].Position)
	}
}

func TestUpdatePlaybackProgress_IgnoresZeroMovieOverwrite(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-zero-movie-overwrite"
	externalIDs := map[string]string{
		"tmdb": "603",
		"tvdb": "169",
		"imdb": "tt0133093",
	}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "tmdb:movie:603",
		MovieName:      "The Matrix",
		Position:       6917,
		Duration:       8178.671,
		ExternalIDs:    externalIDs,
		PercentWatched: 84.57,
	}); err != nil {
		t.Fatalf("first UpdatePlaybackProgress() error = %v", err)
	}

	progress, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:   "movie",
		ItemID:      "tvdb:movie:169",
		MovieName:   "The Matrix",
		Position:    0,
		Duration:    8178.671,
		ExternalIDs: externalIDs,
	})
	if err != nil {
		t.Fatalf("zero UpdatePlaybackProgress() error = %v", err)
	}
	if progress.Position != 6917 {
		t.Fatalf("expected zero overwrite to return existing position 6917, got %v", progress.Position)
	}

	progressItems, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progressItems) != 1 {
		t.Fatalf("expected 1 progress item, got %d: %+v", len(progressItems), progressItems)
	}
	if progressItems[0].Position != 6917 {
		t.Fatalf("expected stored position to remain 6917, got %v", progressItems[0].Position)
	}
	if progressItems[0].PercentWatched < 84 {
		t.Fatalf("expected stored percent to remain meaningful, got %v", progressItems[0].PercentWatched)
	}
}

func TestImportWatchHistory_Dedup(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	watched := true
	watchedAt := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)

	updates := []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tmdb:movie:550",
			Name:        "Fight Club",
			Year:        1999,
			Watched:     &watched,
			WatchedAt:   watchedAt,
			ExternalIDs: map[string]string{"tmdb": "550"},
		},
	}

	// First import
	imported, err := svc.ImportWatchHistory("user-1", updates)
	if err != nil {
		t.Fatalf("ImportWatchHistory() first error = %v", err)
	}
	if imported != 1 {
		t.Fatalf("expected 1 imported on first run, got %d", imported)
	}

	// Second import with same data — should return 0 (equal timestamps skipped)
	imported, err = svc.ImportWatchHistory("user-1", updates)
	if err != nil {
		t.Fatalf("ImportWatchHistory() second error = %v", err)
	}
	if imported != 0 {
		t.Fatalf("expected 0 imported on re-run (dedup), got %d", imported)
	}

	// Verify still only 1 item
	history, err := svc.ListWatchHistory("user-1")
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("expected 1 history item after dedup, got %d", len(history))
	}
}

func TestHideFromContinueWatching_SurvivesProgressClear(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	seriesID := "tvdb:series:73562"

	// Step 1: Create playback progress for an episode (simulates partially watching)
	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":S01E01",
		Position:      30,
		Duration:      1200,
		SeriesID:      seriesID,
		SeriesName:    "Beast Wars: Transformers",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Verify progress exists
	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 1 {
		t.Fatalf("expected 1 progress item, got %d", len(progress))
	}

	// Step 2: Hide series from continue watching
	err = svc.HideFromContinueWatching(userID, seriesID)
	if err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	// Verify the entry is hidden
	progress, _ = svc.ListPlaybackProgress(userID)
	hiddenCount := 0
	for _, p := range progress {
		if p.HiddenFromContinueWatching && (p.SeriesID == seriesID || p.ItemID == seriesID) {
			hiddenCount++
		}
	}
	if hiddenCount == 0 {
		t.Fatal("expected at least one hidden progress entry for the series")
	}

	// Step 3: Mark the episode as watched (simulates Trakt sync importing it)
	// This calls clearPlaybackProgressEntryLocked internally
	watched := true
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        seriesID + ":s01e01",
			Name:          "Beast Wars Pilot",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeriesID:      seriesID,
			SeriesName:    "Beast Wars: Transformers",
			SeasonNumber:  1,
			EpisodeNumber: 1,
		},
	})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	// Step 4: Verify the hidden state is preserved via a series-level marker
	progress, _ = svc.ListPlaybackProgress(userID)
	hiddenCount = 0
	for _, p := range progress {
		if p.HiddenFromContinueWatching && (p.SeriesID == seriesID || p.ItemID == seriesID) {
			hiddenCount++
		}
	}
	if hiddenCount == 0 {
		t.Fatal("hidden state was lost after progress clear — series-level marker should have been preserved")
	}
}

func TestHideFromContinueWatching_ResetProgressPreservesIdentityAcrossReload(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	seriesID := "tvdb:series:371980"
	episodeID := seriesID + ":S01E01"
	externalIDs := map[string]string{"imdb": "tt9817258", "tmdb": "91363", "tvdb": "371980"}

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         episodeID,
		Position:       300,
		Duration:       1200,
		SeriesID:       seriesID,
		SeriesName:     "MF Ghost",
		SeasonNumber:   1,
		EpisodeNumber:  1,
		ExternalIDs:    externalIDs,
		PercentWatched: 25,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if err := svc.HideFromContinueWatching(userID, seriesID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}
	if err := svc.DeletePlaybackProgress(userID, "episode", episodeID); err != nil {
		t.Fatalf("DeletePlaybackProgress() error = %v", err)
	}

	reloaded, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() reload error = %v", err)
	}
	progress, err := reloaded.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}

	var marker *models.PlaybackProgress
	for i := range progress {
		if progress[i].HiddenFromContinueWatching &&
			progress[i].SeasonNumber == 0 &&
			progress[i].EpisodeNumber == 0 &&
			progress[i].ItemID == progress[i].SeriesID {
			marker = &progress[i]
			break
		}
	}
	if marker == nil {
		t.Fatalf("expected persisted hidden series marker after reset, got %+v", progress)
	}
	for key, want := range externalIDs {
		if got := marker.ExternalIDs[key]; got != want {
			t.Fatalf("marker externalIDs[%q] = %q, want %q (marker=%+v)", key, got, want, *marker)
		}
	}
}

func TestHideFromContinueWatching_ExistingEpisodeProgressCreatesSeriesMarker(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	seriesID := "tmdb:tv:60625"

	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         seriesID + ":s09e01",
		Position:       0,
		Duration:       0,
		PercentWatched: 5.6,
		SeriesID:       seriesID,
		SeriesName:     "Rick and Morty",
		SeasonNumber:   9,
		EpisodeNumber:  1,
		ExternalIDs:    map[string]string{"imdb": "tt2861424", "tmdb": "60625", "tvdb": "275274"},
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if err := svc.HideFromContinueWatching(userID, seriesID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}

	var hiddenEpisode, seriesMarker *models.PlaybackProgress
	for i := range progress {
		p := progress[i]
		if p.ItemID == seriesID+":s09e01" {
			hiddenEpisode = &p
		}
		if p.ItemID == seriesID && p.SeriesID == seriesID && p.SeasonNumber == 0 && p.EpisodeNumber == 0 {
			seriesMarker = &p
		}
	}

	if hiddenEpisode == nil || !hiddenEpisode.HiddenFromContinueWatching {
		t.Fatalf("expected existing episode progress to be hidden, got %+v", hiddenEpisode)
	}
	if seriesMarker == nil || !seriesMarker.HiddenFromContinueWatching {
		t.Fatalf("expected series-level hidden marker, got %+v", seriesMarker)
	}
	if seriesMarker.ExternalIDs["tvdb"] != "275274" || seriesMarker.ExternalIDs["tmdb"] != "60625" {
		t.Fatalf("expected marker external IDs to be preserved, got %+v", seriesMarker.ExternalIDs)
	}
}

func TestHideFromContinueWatching_CanonicalIDMismatch(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Set up mock metadata service so buildContinueWatchingFromHistory can resolve series
	mockMeta := &mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				Name:   "Beast Wars: Transformers",
				Year:   1996,
				IMDBID: "tt0115108",
				TVDBID: 73562,
				TMDBID: 958,
			},
			Seasons: []models.SeriesSeason{
				{Number: 1, Episodes: []models.SeriesEpisode{
					{Name: "Ep1", SeasonNumber: 1, EpisodeNumber: 1},
					{Name: "Ep2", SeasonNumber: 1, EpisodeNumber: 2},
				}},
			},
		},
	}
	svc.SetMetadataService(mockMeta)

	userID := "user-1"
	tvdbSeriesID := "tvdb:series:73562"
	tmdbSeriesID := "tmdb:tv:958"

	// Create playback progress with tvdb series ID and shared IMDB external ID
	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        tvdbSeriesID + ":S01E01",
		Position:      30,
		Duration:      1200,
		SeriesID:      tvdbSeriesID,
		SeriesName:    "Beast Wars: Transformers",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ExternalIDs:   map[string]string{"imdb": "tt0115108", "tvdb": "73562"},
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Also add a watched episode via Trakt-style tmdb ID (this creates the canonical link)
	watched := true
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        tmdbSeriesID + ":s01e01",
			Name:          "Beast Wars Pilot",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeriesID:      tmdbSeriesID,
			SeriesName:    "Beast Wars: Transformers",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			ExternalIDs:   map[string]string{"imdb": "tt0115108", "tmdb": "958"},
		},
	})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	// Verify Beast Wars appears in continue watching before hiding
	cwItems, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	foundBefore := false
	var cwSeriesID string
	for _, item := range cwItems {
		if strings.Contains(item.SeriesTitle, "Beast Wars") {
			foundBefore = true
			cwSeriesID = item.SeriesID
		}
	}
	if !foundBefore {
		t.Fatal("expected Beast Wars in continue watching before hide")
	}

	// Hide using the seriesID from the CW response (could be canonical tmdb ID)
	err = svc.HideFromContinueWatching(userID, cwSeriesID)
	if err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	// Verify Beast Wars is gone from continue watching
	cwItems, err = svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() after hide error = %v", err)
	}
	for _, item := range cwItems {
		if strings.Contains(item.SeriesTitle, "Beast Wars") {
			t.Fatalf("Beast Wars (seriesID=%q) still in continue watching after hiding with %q", item.SeriesID, cwSeriesID)
		}
	}

	// Now play an episode using the tvdb ID (as the player would) — should unhide
	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        tvdbSeriesID + ":S01E02",
		Position:      60,
		Duration:      1200,
		SeriesID:      tvdbSeriesID,
		SeriesName:    "Beast Wars: Transformers",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		ExternalIDs:   map[string]string{"imdb": "tt0115108", "tvdb": "73562"},
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() after hide error = %v", err)
	}

	// Verify the hidden marker was cleared
	progress, _ := svc.ListPlaybackProgress(userID)
	for _, p := range progress {
		if p.HiddenFromContinueWatching && (p.SeriesID == tmdbSeriesID || p.SeriesID == tvdbSeriesID) {
			t.Fatalf("hidden marker still present after playing episode: key=%q seriesID=%q", p.ID, p.SeriesID)
		}
	}
}

func TestUpdatePlaybackProgress_StaleWatchedEpisodeKeepsHiddenMarker(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	seriesID := "tvdb:series:393810"
	watched := true

	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        seriesID + ":s01e01",
			Name:          "Thor's Hammer",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeriesID:      seriesID,
			SeriesName:    "Record of Ragnarok",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			ExternalIDs:   map[string]string{"imdb": "tt13676344", "tvdb": "393810", "tmdb": "114868"},
		},
	})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	if err := svc.HideFromContinueWatching(userID, seriesID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         seriesID + ":s01e01",
		PercentWatched: 18.3,
		Timestamp:      time.Now().UTC(),
		IsPaused:       true,
		SeriesID:       seriesID,
		SeriesName:     "Record of Ragnarok",
		SeasonNumber:   1,
		EpisodeNumber:  1,
		ExternalIDs:    map[string]string{"imdb": "tt13676344", "tvdb": "393810", "tmdb": "114868"},
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}

	hiddenMarkerFound := false
	for _, p := range progress {
		if p.HiddenFromContinueWatching &&
			p.SeasonNumber == 0 &&
			p.EpisodeNumber == 0 &&
			p.ItemID == p.SeriesID &&
			p.ExternalIDs["tvdb"] == "393810" {
			hiddenMarkerFound = true
		}
	}
	if !hiddenMarkerFound {
		t.Fatal("expected hidden series marker to remain hidden after stale watched-episode progress update")
	}
}

func TestUpdatePlaybackProgress_NewEpisodeClearsHiddenMarker(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	seriesID := "tvdb:series:393810"
	watched := true

	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        seriesID + ":s01e01",
			Name:          "Thor's Hammer",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeriesID:      seriesID,
			SeriesName:    "Record of Ragnarok",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			ExternalIDs: map[string]string{
				"imdb":            "tt13676344",
				"tvdb":            "393810",
				"tmdb":            "114868",
				"episodeTvdb":     "100001",
				"absoluteEpisode": "1",
			},
		},
	})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	if err := svc.HideFromContinueWatching(userID, seriesID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         seriesID + ":s01e02",
		PercentWatched: 18.3,
		Timestamp:      time.Now().UTC(),
		IsPaused:       true,
		SeriesID:       seriesID,
		SeriesName:     "Record of Ragnarok",
		SeasonNumber:   1,
		EpisodeNumber:  2,
		ExternalIDs: map[string]string{
			"imdb":            "tt13676344",
			"tvdb":            "393810",
			"tmdb":            "114868",
			"episodeTvdb":     "100002",
			"absoluteEpisode": "2",
		},
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}

	for _, p := range progress {
		if p.ItemID == seriesID && p.SeriesID == seriesID {
			t.Fatal("expected hidden series marker to be removed when a genuinely new episode gets progress")
		}
	}
}

func TestUpdatePlaybackProgress_CompletedEpisodeThenNextEpisodeClearsHiddenMarker(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	const (
		userID   = "user-1"
		seriesID = "tmdb:tv:91249"
		duration = 498.048
	)
	episodeIDs := func(episode int) map[string]string {
		return map[string]string{
			"imdb":            "tt10659366",
			"tvdb":            "367015",
			"tmdb":            "91249",
			"titleId":         seriesID,
			"episodeTvdb":     map[int]string{1: "7362761", 2: "7429165"}[episode],
			"absoluteEpisode": strconv.Itoa(episode),
		}
	}
	updateEpisode := func(episode int, position float64, ended bool) {
		t.Helper()
		_, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
			MediaType:     "episode",
			ItemID:        fmt.Sprintf("%s:s01e%02d", seriesID, episode),
			Position:      position,
			Duration:      duration,
			PlaybackEnded: ended,
			SeriesID:      seriesID,
			SeriesName:    "Snoopy in Space",
			SeasonNumber:  1,
			EpisodeNumber: episode,
			EpisodeName:   fmt.Sprintf("Mission %d", episode),
			ExternalIDs:   episodeIDs(episode),
		})
		if err != nil {
			t.Fatalf("UpdatePlaybackProgress(S01E%02d) error = %v", episode, err)
		}
	}

	updateEpisode(1, 28, false)
	if err := svc.HideFromContinueWatching(userID, seriesID); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}
	updateEpisode(1, 250, false)
	updateEpisode(1, 497.8, true)
	updateEpisode(2, 54.054, false)

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	for _, p := range progress {
		if p.HiddenFromContinueWatching && p.ItemID == seriesID && p.SeriesID == seriesID {
			t.Fatal("expected stale Snoopy series marker to be removed after S01E02 progress")
		}
	}
}

func TestClearSupersededSeriesHiddenMarkersFromStoredProgress(t *testing.T) {
	hiddenAt := time.Date(2026, 8, 28, 20, 38, 2, 0, time.UTC)
	progressAt := time.Date(2026, 8, 28, 23, 55, 51, 0, time.UTC)
	seriesID := "tmdb:tv:91249"
	perUser := map[string]models.PlaybackProgress{
		"episode:" + seriesID: {
			ID:                         "episode:" + seriesID,
			MediaType:                  "episode",
			ItemID:                     seriesID,
			SeriesID:                   seriesID,
			ExternalIDs:                map[string]string{"imdb": "tt10659366", "tmdb": "91249", "tvdb": "367015"},
			UpdatedAt:                  hiddenAt,
			HiddenFromContinueWatching: true,
		},
		"episode:" + seriesID + ":s01e02": {
			ID:             "episode:" + seriesID + ":s01e02",
			MediaType:      "episode",
			ItemID:         seriesID + ":s01e02",
			SeriesID:       seriesID,
			SeasonNumber:   1,
			EpisodeNumber:  2,
			Position:       54.054,
			Duration:       498.048,
			PercentWatched: 10.85,
			ExternalIDs:    map[string]string{"episodeTvdb": "7429165", "imdb": "tt10659366", "tmdb": "91249", "tvdb": "367015"},
			UpdatedAt:      progressAt,
		},
	}

	if removed := clearSupersededSeriesHiddenMarkersFromStoredProgress(perUser); removed != 1 {
		t.Fatalf("removed %d stale markers, want 1", removed)
	}
	if _, exists := perUser["episode:"+seriesID]; exists {
		t.Fatal("stale series-level hidden marker still exists")
	}
	if _, exists := perUser["episode:"+seriesID+":s01e02"]; !exists {
		t.Fatal("newer episode progress was removed")
	}
}

func TestContinueWatching_IgnoresVisibleSeriesMarkerRows(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     "tvdb:series:75545",
				Name:   "Invader ZIM",
				Year:   2001,
				TVDBID: 75545,
			},
			Seasons: []models.SeriesSeason{
				{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "ep-11", SeasonNumber: 1, EpisodeNumber: 11, Name: "Bestest Friend"},
						{ID: "ep-12", SeasonNumber: 1, EpisodeNumber: 12, Name: "Bad, Bad Rubber Piggy"},
					},
				},
			},
		},
	})

	userID := "user-1"
	seriesID := "tvdb:series:75545"
	watched := true
	watchedAt := time.Date(2026, 3, 19, 13, 54, 16, 0, time.UTC)

	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        seriesID + ":s01e11",
			Name:          "Bestest Friend",
			Watched:       &watched,
			WatchedAt:     watchedAt,
			SeriesID:      seriesID,
			SeriesName:    "Invader ZIM",
			SeasonNumber:  1,
			EpisodeNumber: 11,
			ExternalIDs:   map[string]string{"imdb": "tt0235923", "tmdb": "3793", "tvdb": "75545"},
		},
	}); err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	progressTS := watchedAt.Add(2 * time.Minute)
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         seriesID + ":s01e12",
		PercentWatched: 8.1,
		Timestamp:      progressTS,
		IsPaused:       true,
		SeriesID:       seriesID,
		SeriesName:     "Invader ZIM",
		SeasonNumber:   1,
		EpisodeNumber:  12,
		ExternalIDs:    map[string]string{"imdb": "tt0235923", "tmdb": "3793", "tvdb": "75545"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	svc.mu.Lock()
	perUser := svc.ensurePlaybackProgressUserLocked(userID)
	perUser[makeWatchKey("episode", seriesID)] = models.PlaybackProgress{
		ID:             makeWatchKey("episode", seriesID),
		MediaType:      "episode",
		ItemID:         seriesID,
		SeriesID:       seriesID,
		UpdatedAt:      progressTS,
		ExternalIDs:    map[string]string{"imdb": "tt0235923", "tmdb": "3793", "tvdb": "75545"},
		PercentWatched: 0,
	}
	svc.mu.Unlock()

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue watching item, got %d", len(items))
	}
	if items[0].SeriesTitle != "Invader ZIM" {
		t.Fatalf("expected series title to come from the real episode progress, got %q", items[0].SeriesTitle)
	}
	if items[0].LastWatched.SeasonNumber != 1 || items[0].LastWatched.EpisodeNumber != 12 {
		t.Fatalf("expected visible marker row to be ignored, got lastWatched S%02dE%02d", items[0].LastWatched.SeasonNumber, items[0].LastWatched.EpisodeNumber)
	}
	if items[0].PercentWatched != 8.1 || items[0].ResumePercent != 8.1 {
		t.Fatalf("expected in-progress percent to survive, got percent=%.2f resume=%.2f", items[0].PercentWatched, items[0].ResumePercent)
	}
}

// =============================================================================
// Episode state invariant tests
//
// Progress that predates a watched event is stale and must be cleaned up when
// an episode is marked watched, regardless of ID format mismatches. Progress
// created after that event represents a resumable rewatch only above 5%.
// =============================================================================

func TestEpisodeState_ImportClearsProgressSameIDs(t *testing.T) {
	// Simplest case: player and Trakt use the same ID format.
	// Progress should be cleared when the episode is imported as watched.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-state"
	seriesID := "tvdb:series:100"
	epID := seriesID + ":s01e01"

	// Record playback progress (watching state)
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        epID,
		Position:      300,
		Duration:      2400,
		SeriesID:      seriesID,
		SeriesName:    "Test Series",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ExternalIDs:   map[string]string{"tvdb": "100"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Verify progress exists
	progress, _ := svc.ListPlaybackProgress(userID)
	if len(progress) != 1 {
		t.Fatalf("expected 1 progress, got %d", len(progress))
	}

	// Import as watched with the same IDs
	watched := true
	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        epID,
		Name:          "Pilot",
		Watched:       &watched,
		WatchedAt:     time.Now().UTC(),
		SeriesID:      seriesID,
		SeriesName:    "Test Series",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ExternalIDs:   map[string]string{"tvdb": "100"},
	}}); err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	// Progress must be gone
	progress, _ = svc.ListPlaybackProgress(userID)
	if len(progress) != 0 {
		t.Fatalf("expected progress cleared after import, got %d items: %+v", len(progress), progress)
	}
}

func TestEpisodeState_ImportClearsProgressCrossIDs(t *testing.T) {
	// Grey's Anatomy scenario: player uses numeric ID "1416", Trakt uses "tvdb:series:73762".
	// Progress has externalIDs with tvdb:"73762", so clearEarlierEpisodesProgressLocked
	// should match via external ID fallback.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-cross"
	playerSeriesID := "1416"
	traktSeriesID := "tvdb:series:73762"

	// Player records progress with numeric seriesID
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        playerSeriesID + ":s22e08",
		Position:      134,
		Duration:      2548,
		SeriesID:      playerSeriesID,
		SeriesName:    "Grey's Anatomy",
		SeasonNumber:  22,
		EpisodeNumber: 8,
		ExternalIDs:   map[string]string{"imdb": "tt0413573", "tvdb": "73762"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// Trakt imports S22E10 as watched — should clear S22E08 progress (earlier episode)
	watched := true
	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        traktSeriesID + ":s22e10",
		Name:          "Strip That Down",
		Watched:       &watched,
		WatchedAt:     time.Now().UTC(),
		SeriesID:      traktSeriesID,
		SeriesName:    "Grey's Anatomy",
		SeasonNumber:  22,
		EpisodeNumber: 10,
	}}); err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	// S22E08 progress (earlier than S22E10) should be cleaned up
	progress, _ := svc.ListPlaybackProgress(userID)
	for _, p := range progress {
		if p.SeasonNumber == 22 && p.EpisodeNumber == 8 {
			t.Fatalf("S22E08 progress should have been cleared by import of S22E10 (cross-ID match)")
		}
	}
}

func TestEpisodeState_ImportDedupStillCleansProgress(t *testing.T) {
	// When a Trakt sync re-imports an already-recorded episode (dedup skip),
	// it should still clean up stale progress under a different ID format.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-dedup"
	playerSeriesID := "1416"
	traktSeriesID := "tvdb:series:73762"

	// Player records progress with numeric ID
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        playerSeriesID + ":s01e05",
		Position:      600,
		Duration:      2400,
		SeriesID:      playerSeriesID,
		SeriesName:    "Grey's Anatomy",
		SeasonNumber:  1,
		EpisodeNumber: 5,
		ExternalIDs:   map[string]string{"tvdb": "73762"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	// First import: Trakt marks S01E05 watched
	watched := true
	watchedAt := time.Now().UTC()
	update := models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        traktSeriesID + ":s01e05",
		Name:          "Episode 5",
		Watched:       &watched,
		WatchedAt:     watchedAt,
		SeriesID:      traktSeriesID,
		SeriesName:    "Grey's Anatomy",
		SeasonNumber:  1,
		EpisodeNumber: 5,
	}
	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{update}); err != nil {
		t.Fatalf("first ImportWatchHistory() error = %v", err)
	}

	// Re-add the progress (simulating a stale entry that wasn't cleaned)
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        playerSeriesID + ":s01e05",
		Position:      600,
		Duration:      2400,
		SeriesID:      playerSeriesID,
		SeriesName:    "Grey's Anatomy",
		SeasonNumber:  1,
		EpisodeNumber: 5,
		ExternalIDs:   map[string]string{"tvdb": "73762"},
	}); err != nil {
		t.Fatalf("re-add progress error = %v", err)
	}

	// Second import: same data (dedup). Should still clean stale progress.
	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{update}); err != nil {
		t.Fatalf("second ImportWatchHistory() error = %v", err)
	}

	progress, _ := svc.ListPlaybackProgress(userID)
	for _, p := range progress {
		if p.SeasonNumber == 1 && p.EpisodeNumber == 5 {
			t.Fatalf("stale progress should be cleaned even on dedup import, got: %+v", p)
		}
	}
}

func TestEpisodeState_ContinueWatchingSkipsWatchedInProgress(t *testing.T) {
	// When an in-progress episode is also in watch history (watched),
	// continue watching should use the next unwatched episode instead.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:12345"
	userID := "user-cw"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "Test Show",
				TVDBID: 12345,
			},
			Seasons: []models.SeriesSeason{{
				Number: 1,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
					{ID: "ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2025-01-08"},
					{ID: "ep-3", Name: "Ep 3", SeasonNumber: 1, EpisodeNumber: 3, AiredDate: "2025-01-15"},
				},
			}},
		},
	})

	// Create stale in-progress for S01E01 (should have been cleaned)
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s01e01",
		Position:      300,
		Duration:      2400,
		SeriesID:      seriesID,
		SeriesName:    "Test Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ExternalIDs:   map[string]string{"tvdb": "12345"},
	}); err != nil {
		t.Fatal(err)
	}

	// Mark S01E01 and S01E02 as watched in history
	watched := true
	for _, ep := range []int{1, 2} {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        seriesID + ":s01e0" + string(rune('0'+ep)),
			Name:          "Ep",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeriesID:      seriesID,
			SeriesName:    "Test Show",
			SeasonNumber:  1,
			EpisodeNumber: ep,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Continue watching should show S01E03 (next unwatched), NOT S01E01 (stale progress)
	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}

	for _, item := range items {
		if item.SeriesTitle == "Test Show" {
			if item.NextEpisode == nil {
				t.Fatal("expected a next episode for Test Show")
			}
			if item.NextEpisode.SeasonNumber == 1 && item.NextEpisode.EpisodeNumber == 1 {
				t.Fatal("continue watching should not show S01E01 (already watched) as next episode")
			}
			if item.NextEpisode.SeasonNumber != 1 || item.NextEpisode.EpisodeNumber != 3 {
				t.Fatalf("expected next episode S01E03, got S%02dE%02d",
					item.NextEpisode.SeasonNumber, item.NextEpisode.EpisodeNumber)
			}
			return
		}
	}
	t.Fatal("Test Show not found in continue watching")
}

func TestEpisodeState_ContinueWatchingResumesNewerPartialRewatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		percent float64
		episode int
	}{
		{"below threshold", 4.1, 8},
		{"exact threshold", 5, 8},
		{"above threshold", 5.01, 7},
		{"established rewatch", 50, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc, err := NewService(dir)
			if err != nil {
				t.Fatalf("NewService() error = %v", err)
			}

			seriesID := "tvdb:series:12345"
			userID := "user-cw-rewatch"
			watchedAt := time.Now().UTC().Add(-time.Hour)
			progressAt := watchedAt.Add(30 * time.Minute)

			svc.SetMetadataService(&mockMetadataService{
				seriesDetails: &models.SeriesDetails{
					Title: models.Title{ID: seriesID, Name: "Test Show", TVDBID: 12345},
					Seasons: []models.SeriesSeason{{
						Number: 1,
						Episodes: []models.SeriesEpisode{
							{ID: "ep-7", Name: "Ep 7", SeasonNumber: 1, EpisodeNumber: 7, AiredDate: "2025-02-12"},
							{ID: "ep-8", Name: "Ep 8", SeasonNumber: 1, EpisodeNumber: 8, AiredDate: "2025-02-19"},
						},
					}},
				},
			})

			watched := true
			if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
				MediaType: "episode", ItemID: seriesID + ":s01e07", Name: "Ep 7",
				Watched: &watched, WatchedAt: watchedAt, SeriesID: seriesID,
				SeriesName: "Test Show", SeasonNumber: 1, EpisodeNumber: 7,
				ExternalIDs: map[string]string{"tvdb": "12345"},
			}); err != nil {
				t.Fatalf("UpdateWatchHistory() error = %v", err)
			}

			if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
				MediaType: "episode", ItemID: seriesID + ":s01e07", Position: tc.percent * 24, Duration: 2400,
				Timestamp: progressAt, SeriesID: seriesID, SeriesName: "Test Show",
				EpisodeName: "Ep 7", SeasonNumber: 1, EpisodeNumber: 7,
				ExternalIDs: map[string]string{"tvdb": "12345"},
			}); err != nil {
				t.Fatalf("UpdatePlaybackProgress() error = %v", err)
			}

			items, err := svc.ListContinueWatching(userID)
			if err != nil {
				t.Fatalf("ListContinueWatching() error = %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("expected 1 continue watching item, got %d: %+v", len(items), items)
			}
			if items[0].NextEpisode == nil || items[0].NextEpisode.SeasonNumber != 1 || items[0].NextEpisode.EpisodeNumber != tc.episode {
				t.Fatalf("expected episode %d at %.2f%% progress, got %+v", tc.episode, tc.percent, items[0].NextEpisode)
			}
			if tc.episode == 7 {
				if math.Abs(items[0].PercentWatched-tc.percent) > 0.001 || math.Abs(items[0].ResumePercent-tc.percent) > 0.001 {
					t.Fatalf("unexpected rewatch progress, got percent=%.2f resume=%.2f", items[0].PercentWatched, items[0].ResumePercent)
				}
				if !items[0].UpdatedAt.Equal(progressAt) {
					t.Fatalf("expected ordering timestamp %s, got %s", progressAt, items[0].UpdatedAt)
				}
			}
		})
	}
}

func TestContinueWatchingNormalizesLegacyAbsoluteNextEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:81797"
	userID := "user-one-piece"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "One Piece",
				TVDBID: 81797,
				Year:   1999,
			},
			Seasons: []models.SeriesSeason{{
				Number: 23,
				Episodes: []models.SeriesEpisode{
					{
						ID:                    "tvdb:episode:11700059",
						TVDBID:                11700059,
						Name:                  "A Gargantuan Wave of Emotion",
						SeasonNumber:          23,
						EpisodeNumber:         7,
						AbsoluteEpisodeNumber: 1162,
						AiredDate:             "2026-05-24",
						Runtime:               24,
					},
				},
			}},
		},
	})

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s23e1162",
		Position:      600,
		Duration:      1200,
		SeriesID:      seriesID,
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 1162,
		ExternalIDs:   map[string]string{"tvdb": "81797"},
	}); err != nil {
		t.Fatal(err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue watching item, got %d", len(items))
	}
	next := items[0].NextEpisode
	if next == nil {
		t.Fatal("expected next episode")
	}
	if next.SeasonNumber != 23 || next.EpisodeNumber != 7 {
		t.Fatalf("NextEpisode = S%02dE%02d, want S23E07", next.SeasonNumber, next.EpisodeNumber)
	}
	if next.AbsoluteEpisodeNumber != 1162 {
		t.Fatalf("AbsoluteEpisodeNumber = %d, want 1162", next.AbsoluteEpisodeNumber)
	}
	if next.Title != "A Gargantuan Wave of Emotion" {
		t.Fatalf("Title = %q, want metadata title", next.Title)
	}
	if items[0].LastWatched.SeasonNumber != 23 || items[0].LastWatched.EpisodeNumber != 7 {
		t.Fatalf("LastWatched = S%02dE%02d, want S23E07", items[0].LastWatched.SeasonNumber, items[0].LastWatched.EpisodeNumber)
	}
}

func TestFindNextUnwatchedEpisodeCanonicalizesAbsoluteHistoryRows(t *testing.T) {
	svc := &Service{}
	details := &models.SeriesDetails{
		Title: models.Title{ID: "tmdb:tv:37854", Name: "One Piece", TMDBID: 37854},
		Seasons: []models.SeriesSeason{{
			Number: 23,
			Episodes: []models.SeriesEpisode{
				{ID: "ep-1173", Name: "A Nightmarish Game", SeasonNumber: 23, EpisodeNumber: 18, AbsoluteEpisodeNumber: 1173, AiredDate: "2020-08-16"},
				{ID: "ep-1174", Name: "The Next Adventure", SeasonNumber: 23, EpisodeNumber: 19, AbsoluteEpisodeNumber: 1174, AiredDate: "2020-08-23"},
			},
		}},
	}
	watchedAt := time.Date(2026, 8, 11, 22, 21, 29, 0, time.UTC)
	seasonal := models.WatchHistoryItem{
		MediaType: "episode", SeriesName: "One Piece", Name: "A Nightmarish Game",
		SeasonNumber: 23, EpisodeNumber: 18, Watched: true, WatchedAt: watchedAt,
	}
	absolute := seasonal
	absolute.EpisodeNumber = 1173

	next := svc.findNextUnwatchedEpisode(details, absolute, []models.WatchHistoryItem{seasonal, absolute})
	if next == nil {
		t.Fatal("expected an on-deck episode after an absolute-numbered latest history row")
	}
	if next.SeasonNumber != 23 || next.EpisodeNumber != 19 || next.AbsoluteEpisodeNumber != 1174 {
		t.Fatalf("next episode = %+v, want S23E19 (absolute 1174)", next)
	}
}

func TestContinueWatching_AbsoluteNumberedInProgressTreatedAsWatched(t *testing.T) {
	// Regression for One Piece: an episode finished and recorded in watch history
	// under its season-relative number (S23E08) still has a stale playback-progress
	// row keyed by the absolute episode number (S23E1163). The in-progress guard
	// must reconcile the absolute number so the finished episode is not resurfaced
	// as "next up" — the next unwatched episode (S23E09) should be shown instead.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:81797"
	userID := "user-one-piece-resume"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{ID: seriesID, Name: "One Piece", TVDBID: 81797, Year: 1999},
			Seasons: []models.SeriesSeason{{
				Number: 23,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1162", TVDBID: 1162, Name: "A Gargantuan Wave of Emotion", SeasonNumber: 23, EpisodeNumber: 7, AbsoluteEpisodeNumber: 1162, AiredDate: "2026-05-24", Runtime: 24},
					{ID: "ep-1163", TVDBID: 1163, Name: "I Want You to Praise Me", SeasonNumber: 23, EpisodeNumber: 8, AbsoluteEpisodeNumber: 1163, AiredDate: "2026-05-31", Runtime: 24},
					{ID: "ep-1164", TVDBID: 1164, Name: "Saul's Resolve", SeasonNumber: 23, EpisodeNumber: 9, AbsoluteEpisodeNumber: 1164, AiredDate: "2026-06-07", Runtime: 24},
				},
			}},
		},
	})

	// Stale in-progress recorded under the ABSOLUTE number for the finished S23E08,
	// with the most recent timestamp so it wins the per-series in-progress slot.
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s23e1163",
		Position:      900,
		Duration:      1200,
		Timestamp:     time.Date(2026, 6, 4, 1, 40, 20, 0, time.UTC),
		SeriesID:      seriesID,
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 1163,
		ExternalIDs:   map[string]string{"tvdb": "81797"},
	}); err != nil {
		t.Fatal(err)
	}

	// S23E07 and S23E08 watched (season-relative), S23E08 most recent.
	watched := true
	for _, ep := range []struct {
		episode   int
		watchedAt time.Time
	}{
		{episode: 7, watchedAt: time.Date(2026, 6, 3, 1, 43, 36, 0, time.UTC)},
		{episode: 8, watchedAt: time.Date(2026, 6, 4, 1, 49, 35, 0, time.UTC)},
	} {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        fmt.Sprintf("%s:s23e%02d", seriesID, ep.episode),
			Name:          "One Piece",
			Watched:       &watched,
			WatchedAt:     ep.watchedAt,
			SeriesID:      seriesID,
			SeriesName:    "One Piece",
			SeasonNumber:  23,
			EpisodeNumber: ep.episode,
			ExternalIDs:   map[string]string{"tvdb": "81797"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue watching item, got %d", len(items))
	}
	next := items[0].NextEpisode
	if next == nil {
		t.Fatal("expected a next episode")
	}
	if next.SeasonNumber == 23 && next.EpisodeNumber == 8 {
		t.Fatal("continue watching should not show S23E08 (already watched) as next episode")
	}
	if next.SeasonNumber != 23 || next.EpisodeNumber != 9 {
		t.Fatalf("NextEpisode = S%02dE%02d, want S23E09", next.SeasonNumber, next.EpisodeNumber)
	}
	awaitStaleProgressRemoval(t, svc, userID, seriesID+":s23e1163")
}

func TestContinueWatching_ManualUnwatchSuppressesAbsoluteWatchedDuplicate(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:81797"
	userID := "user-one-piece-unwatch"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{ID: seriesID, Name: "One Piece", TVDBID: 81797, Year: 1999},
			Seasons: []models.SeriesSeason{{
				Number: 23,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1162", TVDBID: 1162, Name: "A Gargantuan Wave of Emotion", SeasonNumber: 23, EpisodeNumber: 7, AbsoluteEpisodeNumber: 1162, AiredDate: "2026-05-24", Runtime: 24},
					{ID: "ep-1163", TVDBID: 1163, Name: "I Want You to Praise Me", SeasonNumber: 23, EpisodeNumber: 8, AbsoluteEpisodeNumber: 1163, AiredDate: "2026-05-31", Runtime: 24},
					{ID: "ep-1164", TVDBID: 1164, Name: "Saul's Resolve", SeasonNumber: 23, EpisodeNumber: 9, AbsoluteEpisodeNumber: 1164, AiredDate: "2026-06-07", Runtime: 24},
					{ID: "ep-1165", TVDBID: 1165, Name: "Robin and Saul", SeasonNumber: 23, EpisodeNumber: 10, AbsoluteEpisodeNumber: 1165, AiredDate: "2026-06-14", Runtime: 24},
				},
			}},
		},
	})

	watched := true
	unwatched := false
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s23e08",
		Name:          "One Piece",
		Watched:       &watched,
		WatchedAt:     time.Date(2026, 6, 4, 1, 49, 35, 0, time.UTC),
		SeriesID:      seriesID,
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 8,
		ExternalIDs:   map[string]string{"imdb": "tt0388629", "tvdb": "81797", "absoluteEpisode": "1163"},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:37854:s23e1164",
		Name:          "One Piece",
		Watched:       &watched,
		WatchedAt:     time.Date(2026, 6, 6, 17, 32, 0, 0, time.UTC),
		SeriesID:      "tmdb:tv:37854",
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 1164,
		ExternalIDs:   map[string]string{"imdb": "tt0388629", "tmdb": "37854"},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s23e09",
		Name:          "One Piece",
		Watched:       &unwatched,
		WatchedAt:     time.Date(2026, 6, 10, 23, 11, 43, 0, time.UTC),
		SeriesID:      seriesID,
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 9,
		ExternalIDs:   map[string]string{"imdb": "tt0388629", "tmdb": "37854", "tvdb": "81797", "episodeTvdb": "11700061", "absoluteEpisode": "1164"},
	}); err != nil {
		t.Fatal(err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue watching item, got %d", len(items))
	}
	next := items[0].NextEpisode
	if next == nil {
		t.Fatal("expected a next episode")
	}
	if next.SeasonNumber != 23 || next.EpisodeNumber != 9 {
		t.Fatalf("NextEpisode = S%02dE%02d, want S23E09", next.SeasonNumber, next.EpisodeNumber)
	}
	if items[0].UpdatedAt.Before(time.Date(2026, 6, 10, 23, 11, 43, 0, time.UTC)) {
		t.Fatalf("expected manual unwatch to refresh continue-watching activity, got %s", items[0].UpdatedAt)
	}
}

func TestEpisodeState_ContinueWatchingSkipsStaleBehindLatestWatchedInProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:76177"
	userID := "user-snl-stale"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "Saturday Night Live",
				TVDBID: 76177,
			},
			Seasons: []models.SeriesSeason{
				{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "ep-101", Name: "October 11 - George Carlin", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "1975-10-11"},
					},
				},
				{
					Number: 51,
					Episodes: []models.SeriesEpisode{
						{ID: "ep-5114", Name: "S51E14", SeasonNumber: 51, EpisodeNumber: 14, AiredDate: "2026-03-08"},
						{ID: "ep-5115", Name: "S51E15", SeasonNumber: 51, EpisodeNumber: 15, AiredDate: "2026-03-15"},
						{ID: "ep-5116", Name: "S51E16", SeasonNumber: 51, EpisodeNumber: 16, AiredDate: "2026-03-22"},
					},
				},
			},
		},
	})

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s01e01",
		Position:      90,
		Duration:      3600,
		Timestamp:     time.Date(2026, 3, 2, 3, 7, 30, 0, time.UTC),
		SeriesID:      seriesID,
		SeriesName:    "Saturday Night Live",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ExternalIDs:   map[string]string{"tvdb": "76177"},
	}); err != nil {
		t.Fatal(err)
	}

	watched := true
	for _, watchedEpisode := range []struct {
		season    int
		episode   int
		watchedAt time.Time
	}{
		{season: 51, episode: 14, watchedAt: time.Date(2026, 3, 9, 2, 49, 58, 0, time.UTC)},
		{season: 51, episode: 15, watchedAt: time.Date(2026, 3, 18, 2, 28, 57, 0, time.UTC)},
	} {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        fmt.Sprintf("%s:s%02de%02d", seriesID, watchedEpisode.season, watchedEpisode.episode),
			Name:          "SNL",
			Watched:       &watched,
			WatchedAt:     watchedEpisode.watchedAt,
			SeriesID:      seriesID,
			SeriesName:    "Saturday Night Live",
			SeasonNumber:  watchedEpisode.season,
			EpisodeNumber: watchedEpisode.episode,
			ExternalIDs:   map[string]string{"tvdb": "76177"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}

	for _, item := range items {
		if item.SeriesTitle == "Saturday Night Live" {
			if item.NextEpisode == nil {
				t.Fatal("expected next episode for Saturday Night Live")
			}
			if item.NextEpisode.SeasonNumber != 51 || item.NextEpisode.EpisodeNumber != 16 {
				t.Fatalf("expected next episode S51E16, got S%02dE%02d", item.NextEpisode.SeasonNumber, item.NextEpisode.EpisodeNumber)
			}
			return
		}
	}

	t.Fatal("Saturday Night Live not found in continue watching")
}

func TestEpisodeState_ContinueWatchingUpdatedAtUsesLatestTimestamp(t *testing.T) {
	// When an in-progress episode is present, the continue watching updatedAt
	// should reflect the most recent activity (watch history or progress).
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:55555"
	userID := "user-ts"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "Timestamp Show",
				TVDBID: 55555,
			},
			Seasons: []models.SeriesSeason{{
				Number: 1,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
					{ID: "ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2025-01-08"},
				},
			}},
		},
	})

	oldTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	recentTime := time.Now().UTC()

	// Create in-progress entry with old timestamp
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s01e02",
		Position:      100,
		Duration:      2400,
		Timestamp:     oldTime,
		SeriesID:      seriesID,
		SeriesName:    "Timestamp Show",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		ExternalIDs:   map[string]string{"tvdb": "55555"},
	}); err != nil {
		t.Fatal(err)
	}

	// Manually set the progress updatedAt to old time
	svc.mu.Lock()
	if perUser, ok := svc.playbackProgress[userID]; ok {
		for key, prog := range perUser {
			if prog.SeasonNumber == 1 && prog.EpisodeNumber == 2 {
				prog.UpdatedAt = oldTime
				perUser[key] = prog
			}
		}
	}
	svc.mu.Unlock()

	// Add watched episode with recent timestamp
	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s01e01",
		Name:          "Ep 1",
		Watched:       &watched,
		WatchedAt:     recentTime,
		SeriesID:      seriesID,
		SeriesName:    "Timestamp Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}

	for _, item := range items {
		if item.SeriesTitle == "Timestamp Show" {
			// UpdatedAt should be the recent watch history time, not the old progress time
			if item.UpdatedAt.Before(recentTime.Add(-2 * time.Second)) {
				t.Fatalf("updatedAt should reflect recent watch history (%v), got %v",
					recentTime, item.UpdatedAt)
			}
			return
		}
	}
	t.Fatal("Timestamp Show not found in continue watching")
}

func TestEpisodeState_ShortRewatchProgressSurvivesContinueWatchingBuild(t *testing.T) {
	// A rewatch too short to take over Continue Watching keeps its progress, so
	// the episode still resumes from details; only progress no newer than the
	// watched event is stale.
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	seriesID := "tvdb:series:12345"
	userID := "user-short-rewatch"
	watchedAt := time.Now().UTC().Add(-time.Hour)
	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{ID: seriesID, Name: "Test Show", TVDBID: 12345},
			Seasons: []models.SeriesSeason{{
				Number: 1,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-7", Name: "Ep 7", SeasonNumber: 1, EpisodeNumber: 7, AiredDate: "2025-02-12"},
					{ID: "ep-8", Name: "Ep 8", SeasonNumber: 1, EpisodeNumber: 8, AiredDate: "2025-02-19"},
				},
			}},
		},
	})
	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType: "episode", ItemID: seriesID + ":s01e07", Name: "Ep 7",
		Watched: &watched, WatchedAt: watchedAt, SeriesID: seriesID,
		SeriesName: "Test Show", SeasonNumber: 1, EpisodeNumber: 7,
		ExternalIDs: map[string]string{"tvdb": "12345"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType: "episode", ItemID: seriesID + ":s01e07", Position: 60, Duration: 2400,
		Timestamp: watchedAt.Add(30 * time.Minute), SeriesID: seriesID, SeriesName: "Test Show",
		EpisodeName: "Ep 7", SeasonNumber: 1, EpisodeNumber: 7,
		ExternalIDs: map[string]string{"tvdb": "12345"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 || items[0].NextEpisode == nil || items[0].NextEpisode.EpisodeNumber != 8 {
		t.Fatalf("expected Continue Watching to stay on episode 8, got %+v", items)
	}
	time.Sleep(200 * time.Millisecond) // the async stale-progress cleanup

	progress, _ := svc.ListPlaybackProgress(userID)
	for _, p := range progress {
		if p.SeasonNumber == 1 && p.EpisodeNumber == 7 && p.Position == 60 {
			return
		}
	}
	t.Fatalf("expected the rewatch progress on episode 7 to remain, got %+v", progress)
}

func TestEpisodeState_MultipleStaleProgressCleanedOnBuild(t *testing.T) {
	// When multiple stale progress entries exist for the same series,
	// building continue watching should clean them all up.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:99999"
	userID := "user-multi"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "Multi Stale Show",
				TVDBID: 99999,
			},
			Seasons: []models.SeriesSeason{{
				Number: 1,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
					{ID: "ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2025-01-08"},
					{ID: "ep-3", Name: "Ep 3", SeasonNumber: 1, EpisodeNumber: 3, AiredDate: "2025-01-15"},
					{ID: "ep-4", Name: "Ep 4", SeasonNumber: 1, EpisodeNumber: 4, AiredDate: "2025-01-22"},
				},
			}},
		},
	})

	// Create stale progress for S01E01, S01E02, S01E03
	for _, ep := range []int{1, 2, 3} {
		if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
			MediaType:     "episode",
			ItemID:        seriesID + ":s01e0" + string(rune('0'+ep)),
			Position:      float64(ep * 100),
			Duration:      2400,
			SeriesID:      seriesID,
			SeriesName:    "Multi Stale Show",
			SeasonNumber:  1,
			EpisodeNumber: ep,
			ExternalIDs:   map[string]string{"tvdb": "99999"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Mark all 3 as watched in history
	watched := true
	for _, ep := range []int{1, 2, 3} {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        seriesID + ":s01e0" + string(rune('0'+ep)),
			Name:          "Ep",
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeriesID:      seriesID,
			SeriesName:    "Multi Stale Show",
			SeasonNumber:  1,
			EpisodeNumber: ep,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Build continue watching — this should detect and clean stale entries
	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}

	// Verify the show appears with S01E04 as next (not any stale episode)
	for _, item := range items {
		if item.SeriesTitle == "Multi Stale Show" {
			if item.NextEpisode == nil {
				t.Fatal("expected next episode S01E04")
			}
			if item.NextEpisode.EpisodeNumber != 4 {
				t.Fatalf("expected next episode E04, got E%02d", item.NextEpisode.EpisodeNumber)
			}
		}
	}

	// Wait for async cleanup goroutine
	time.Sleep(200 * time.Millisecond)

	// All 3 stale progress entries should be cleaned
	progress, _ := svc.ListPlaybackProgress(userID)
	staleCount := 0
	for _, p := range progress {
		if p.SeriesID == seriesID && p.SeasonNumber > 0 {
			staleCount++
		}
	}
	if staleCount != 0 {
		t.Fatalf("expected all stale progress entries cleaned, got %d remaining", staleCount)
	}
}

func TestEpisodeState_ClearEarlierProgressCrossIDFormat(t *testing.T) {
	// clearEarlierEpisodesProgressLocked should clear progress for earlier
	// episodes even when the seriesIDs use different formats, via external ID fallback.
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-earlier"

	// Create progress entries for S01E01, S01E02, S01E03 under numeric ID
	for _, ep := range []int{1, 2, 3} {
		if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
			MediaType:     "episode",
			ItemID:        "1416:s01e0" + string(rune('0'+ep)),
			Position:      float64(ep * 100),
			Duration:      2400,
			SeriesID:      "1416",
			SeriesName:    "Grey's Anatomy",
			SeasonNumber:  1,
			EpisodeNumber: ep,
			ExternalIDs:   map[string]string{"tvdb": "73762", "imdb": "tt0413573"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Verify 3 progress entries exist
	progress, _ := svc.ListPlaybackProgress(userID)
	if len(progress) != 3 {
		t.Fatalf("expected 3 progress entries, got %d", len(progress))
	}

	// Import S01E03 as watched using tvdb format (different from numeric "1416")
	watched := true
	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        "tvdb:series:73762:s01e03",
		Name:          "Winning a Battle",
		Watched:       &watched,
		WatchedAt:     time.Now().UTC(),
		SeriesID:      "tvdb:series:73762",
		SeriesName:    "Grey's Anatomy",
		SeasonNumber:  1,
		EpisodeNumber: 3,
	}}); err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	// All 3 progress entries should be cleared (E01, E02 are earlier; E03 is the current)
	progress, _ = svc.ListPlaybackProgress(userID)
	for _, p := range progress {
		if p.SeriesName == "Grey's Anatomy" {
			t.Fatalf("progress entry for S01E%02d should have been cleared (cross-ID), got: %+v",
				p.EpisodeNumber, p)
		}
	}
}

func TestEpisodeState_UnreleasedEpisodeFallback(t *testing.T) {
	// When all remaining episodes are unreleased, findNextUnwatchedEpisode
	// should return the first unreleased one (for "coming soon" display).
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:77777"
	userID := "user-unrel"

	futureDate := time.Now().AddDate(0, 0, 3).Format("2006-01-02")
	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "Future Show",
				TVDBID: 77777,
			},
			Seasons: []models.SeriesSeason{{
				Number: 1,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
					{ID: "ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: futureDate},
				},
			}},
		},
	})

	// Mark S01E01 as watched
	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s01e01",
		Name:          "Ep 1",
		Watched:       &watched,
		WatchedAt:     time.Now().UTC(),
		SeriesID:      seriesID,
		SeriesName:    "Future Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}

	// Should include Future Show with S01E02 as next (unreleased fallback)
	for _, item := range items {
		if item.SeriesTitle == "Future Show" {
			if item.NextEpisode == nil {
				t.Fatal("expected unreleased S01E02 as fallback next episode")
			}
			if item.NextEpisode.EpisodeNumber != 2 {
				t.Fatalf("expected next episode E02, got E%02d", item.NextEpisode.EpisodeNumber)
			}
			if item.NextEpisode.AirDate != futureDate {
				t.Fatalf("expected air date %s, got %s", futureDate, item.NextEpisode.AirDate)
			}
			return
		}
	}
	t.Fatal("Future Show not found in continue watching — unreleased fallback should prevent exclusion")
}

func TestEpisodeState_FarFutureEpisodeExcludedFromContinueWatching(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:77778"
	userID := "user-far-future"

	futureDate := time.Now().AddDate(0, 5, 0).Format("2006-01-02")
	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "Far Future Show",
				TVDBID: 77778,
			},
			Seasons: []models.SeriesSeason{{
				Number: 1,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
					{ID: "ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: futureDate},
				},
			}},
		},
	})

	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        seriesID + ":s01e01",
		Name:          "Ep 1",
		Watched:       &watched,
		WatchedAt:     time.Now().UTC(),
		SeriesID:      seriesID,
		SeriesName:    "Far Future Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}

	for _, item := range items {
		if item.SeriesTitle == "Far Future Show" {
			t.Fatalf("expected Far Future Show to be excluded from continue watching, got %+v", item.NextEpisode)
		}
	}
}

func TestEpisodeState_UndatedPlaceholderSeasonExcludedFromContinueWatching(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	seriesID := "tvdb:series:415089"
	userID := "user-placeholder-season"

	svc.SetMetadataService(&mockMetadataService{
		seriesDetails: &models.SeriesDetails{
			Title: models.Title{
				ID:     seriesID,
				Name:   "The Ark",
				TVDBID: 415089,
			},
			Seasons: []models.SeriesSeason{
				{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "s1e1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2023-01-01"},
					},
				},
				{
					Number: 2,
					Episodes: []models.SeriesEpisode{
						{ID: "s2e1", Name: "Ep 1", SeasonNumber: 2, EpisodeNumber: 1, AiredDate: "2024-01-01"},
						{ID: "s2e2", Name: "Ep 2", SeasonNumber: 2, EpisodeNumber: 2, AiredDate: "2024-01-08"},
					},
				},
				{
					Number: 3,
					Episodes: []models.SeriesEpisode{
						{ID: "s3e1", Name: "It All Happened So Fast", SeasonNumber: 3, EpisodeNumber: 1},
						{ID: "s3e2", Name: "The Lucky Ones", SeasonNumber: 3, EpisodeNumber: 2},
					},
				},
			},
		},
	})

	watched := true
	for _, ep := range []struct {
		season int
		number int
		name   string
	}{
		{1, 1, "Ep 1"},
		{2, 1, "Ep 1"},
		{2, 2, "Ep 2"},
	} {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        fmt.Sprintf("%s:s%02de%02d", seriesID, ep.season, ep.number),
			Name:          ep.name,
			Watched:       &watched,
			WatchedAt:     time.Now().UTC(),
			SeriesID:      seriesID,
			SeriesName:    "The Ark",
			SeasonNumber:  ep.season,
			EpisodeNumber: ep.number,
		}); err != nil {
			t.Fatal(err)
		}
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}

	for _, item := range items {
		if item.SeriesTitle == "The Ark" {
			t.Fatalf("expected The Ark placeholder season to be excluded, got %+v", item.NextEpisode)
		}
	}
}

func TestContinueWatching_RecentlyReleasedNextEpisodePromotesItem(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-promote"
	watched := true
	now := time.Now().UTC()
	releaseTime := now.Add(-2 * time.Hour)
	svc.SetMetadataService(&mockMetadataService{
		seriesByID: map[string]*models.SeriesDetails{
			"tvdb:series:90001": {
				Title: models.Title{
					ID:           "tvdb:series:90001",
					Name:         "Promoted Show",
					TVDBID:       90001,
					AirsTime:     releaseTime.Format("15:04"),
					AirsTimezone: "UTC",
				},
				Seasons: []models.SeriesSeason{{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "promote-ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
						{ID: "promote-ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: releaseTime.Format("2006-01-02")},
					},
				}},
			},
			"tvdb:series:90002": {
				Title: models.Title{
					ID:     "tvdb:series:90002",
					Name:   "Recent Watch Show",
					TVDBID: 90002,
				},
				Seasons: []models.SeriesSeason{{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "recent-ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
						{ID: "recent-ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2025-01-08"},
					},
				}},
			},
		},
	})

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:90001:s01e01",
		Name:          "Ep 1",
		Watched:       &watched,
		WatchedAt:     now.Add(-48 * time.Hour),
		SeriesID:      "tvdb:series:90001",
		SeriesName:    "Promoted Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:90002:s01e01",
		Name:          "Ep 1",
		Watched:       &watched,
		WatchedAt:     now.Add(-4 * time.Hour),
		SeriesID:      "tvdb:series:90002",
		SeriesName:    "Recent Watch Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) < 2 {
		t.Fatalf("expected at least 2 continue watching items, got %d", len(items))
	}

	if items[0].SeriesTitle != "Promoted Show" {
		t.Fatalf("expected Promoted Show to sort first after recent release promotion, got %q", items[0].SeriesTitle)
	}
	if items[0].NextEpisode == nil || items[0].NextEpisode.EpisodeNumber != 2 {
		t.Fatalf("expected promoted item to keep immediate next episode E02, got %+v", items[0].NextEpisode)
	}
	if !items[0].UpdatedAt.Equal(now.Add(-48 * time.Hour)) {
		t.Fatalf("expected promotion not to change genuine activity timestamp, got %s", items[0].UpdatedAt)
	}
	if items[0].SortAt.IsZero() || items[0].SortAt.Before(releaseTime.Add(-time.Minute)) || items[0].SortAt.After(releaseTime.Add(time.Minute)) {
		t.Fatalf("expected release ordering timestamp near %s, got %s", releaseTime, items[0].SortAt)
	}
}

func TestContinueWatching_ReleaseOrderingPersistsBeyondNewBadgeWindow(t *testing.T) {
	now := time.Now().UTC()
	releaseTime := now.Add(-7 * 24 * time.Hour)
	nextEpisode := &models.EpisodeReference{AirDateTimeUTC: releaseTime.Format(time.RFC3339)}

	sortAt, ok := continueWatchingReleaseTime(nextEpisode)
	if !ok {
		t.Fatal("expected an already released next episode to retain a release ordering timestamp")
	}
	if !sortAt.Equal(releaseTime.Truncate(time.Second)) {
		t.Fatalf("expected sort timestamp %s, got %s", releaseTime.Truncate(time.Second), sortAt)
	}

	state := models.SeriesWatchState{
		UpdatedAt: now.Add(-14 * 24 * time.Hour),
		SortAt:    sortAt,
	}
	if got := continueWatchingSortTime(state); !got.Equal(sortAt) {
		t.Fatalf("expected durable release ordering timestamp %s, got %s", sortAt, got)
	}
	if !state.UpdatedAt.Equal(now.Add(-14 * 24 * time.Hour)) {
		t.Fatalf("expected genuine activity timestamp to remain unchanged, got %s", state.UpdatedAt)
	}
}

func TestContinueWatching_BehindOnBacklogDoesNotPromoteLaterRecentAiredEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-backlog"
	watched := true
	now := time.Now().UTC()
	releaseTime := now.Add(-2 * time.Hour)
	svc.SetMetadataService(&mockMetadataService{
		seriesByID: map[string]*models.SeriesDetails{
			"tvdb:series:91001": {
				Title: models.Title{
					ID:           "tvdb:series:91001",
					Name:         "Behind Show",
					TVDBID:       91001,
					AirsTime:     releaseTime.Format("15:04"),
					AirsTimezone: "UTC",
				},
				Seasons: []models.SeriesSeason{{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "behind-ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
						{ID: "behind-ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2025-01-02"},
						{ID: "behind-ep-3", Name: "Ep 3", SeasonNumber: 1, EpisodeNumber: 3, AiredDate: releaseTime.Format("2006-01-02")},
					},
				}},
			},
			"tvdb:series:91002": {
				Title: models.Title{
					ID:     "tvdb:series:91002",
					Name:   "Recent Watch Show",
					TVDBID: 91002,
				},
				Seasons: []models.SeriesSeason{{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "recent-ep-1", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2025-01-01"},
						{ID: "recent-ep-2", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2025-01-08"},
					},
				}},
			},
		},
	})

	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:91001:s01e01",
		Name:          "Ep 1",
		Watched:       &watched,
		WatchedAt:     now.Add(-48 * time.Hour),
		SeriesID:      "tvdb:series:91001",
		SeriesName:    "Behind Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:91002:s01e01",
		Name:          "Ep 1",
		Watched:       &watched,
		WatchedAt:     now.Add(-4 * time.Hour),
		SeriesID:      "tvdb:series:91002",
		SeriesName:    "Recent Watch Show",
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) < 2 {
		t.Fatalf("expected at least 2 continue watching items, got %d", len(items))
	}
	if items[0].SeriesTitle != "Recent Watch Show" {
		t.Fatalf("expected backlog show not to be promoted ahead of more recently watched content, got %q first", items[0].SeriesTitle)
	}

	for _, item := range items {
		if item.SeriesTitle == "Behind Show" {
			if item.NextEpisode == nil || item.NextEpisode.EpisodeNumber != 2 {
				t.Fatalf("expected immediate next episode to remain episode 2, got %+v", item.NextEpisode)
			}
			return
		}
	}
	t.Fatal("Behind Show not found in continue watching")
}

func TestImportWatchHistory_CrossProviderEpisodeDedup(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true

	// Import episode via TMDB ID (like Plex would)
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        "tmdb:tv:12345:s01e01",
			Name:          "Pilot",
			Watched:       &watched,
			WatchedAt:     time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			SeriesID:      "tmdb:tv:12345",
			SeriesName:    "Test Show",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			ExternalIDs:   map[string]string{"tmdb": "12345", "imdb": "tt9999"},
		},
	})
	if err != nil {
		t.Fatalf("first import error: %v", err)
	}

	// Import same episode via TVDB ID (like Trakt would), sharing the IMDB external ID
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        "tvdb:series:67890:s01e01",
			Name:          "Pilot",
			Watched:       &watched,
			WatchedAt:     time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
			SeriesID:      "tvdb:series:67890",
			SeriesName:    "Test Show",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			ExternalIDs:   map[string]string{"tvdb": "67890", "imdb": "tt9999"},
		},
	})
	if err != nil {
		t.Fatalf("second import error: %v", err)
	}

	// Should have only 1 episode entry, not 2
	items, _ := svc.ListWatchHistory(userID)
	episodeCount := 0
	for _, item := range items {
		if item.MediaType == "episode" && item.SeasonNumber == 1 && item.EpisodeNumber == 1 {
			episodeCount++
			// Should have merged external IDs from both sources
			if item.ExternalIDs["tmdb"] != "12345" {
				t.Errorf("expected tmdb=12345, got %s", item.ExternalIDs["tmdb"])
			}
			if item.ExternalIDs["tvdb"] != "67890" {
				t.Errorf("expected tvdb=67890, got %s", item.ExternalIDs["tvdb"])
			}
			if item.ExternalIDs["imdb"] != "tt9999" {
				t.Errorf("expected imdb=tt9999, got %s", item.ExternalIDs["imdb"])
			}
		}
	}
	if episodeCount != 1 {
		t.Fatalf("expected 1 episode entry after cross-provider dedup, got %d", episodeCount)
	}
}

func TestImportWatchHistory_EpisodeScopedDedupPreservesCanonicalLocalNumber(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true
	unwatched := false

	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        "tvdb:series:81797:s23e07",
			Name:          "A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph",
			Watched:       &unwatched,
			WatchedAt:     time.Date(2026, 5, 23, 3, 44, 0, 0, time.UTC),
			SeriesID:      "tvdb:series:81797",
			SeriesName:    "One Piece",
			SeasonNumber:  23,
			EpisodeNumber: 7,
			ExternalIDs: map[string]string{
				"tvdb":            "81797",
				"episodeTvdb":     "11700059",
				"absoluteEpisode": "1162",
			},
		},
	})
	if err != nil {
		t.Fatalf("first import error: %v", err)
	}

	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:     "episode",
			ItemID:        "tvdb:series:81797:s23e1162",
			Name:          "A Gargantuan Wave of Emotion - The Dreamlike Scenery of Elbaph",
			Watched:       &watched,
			WatchedAt:     time.Date(2026, 5, 23, 3, 45, 0, 0, time.UTC),
			SeriesID:      "tvdb:series:81797",
			SeriesName:    "One Piece",
			SeasonNumber:  23,
			EpisodeNumber: 1162,
			ExternalIDs: map[string]string{
				"tvdb":            "81797",
				"episodeTvdb":     "11700059",
				"episodeTrakt":    "14100237",
				"absoluteEpisode": "1162",
			},
		},
	})
	if err != nil {
		t.Fatalf("second import error: %v", err)
	}

	items, err := svc.ListWatchHistory(userID)
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 episode entry, got %d: %+v", len(items), items)
	}
	item := items[0]
	if item.ItemID != "tvdb:series:81797:s23e07" || item.SeasonNumber != 23 || item.EpisodeNumber != 7 {
		t.Fatalf("expected canonical S23E07 item to be preserved, got itemID=%q S%02dE%02d", item.ItemID, item.SeasonNumber, item.EpisodeNumber)
	}
	if !item.Watched {
		t.Fatal("expected newer Trakt watch to update watched state")
	}
	if item.ExternalIDs["episodeTrakt"] != "14100237" {
		t.Fatalf("expected episodeTrakt to be merged, got %q", item.ExternalIDs["episodeTrakt"])
	}
}

func TestBuildCanonicalSeriesIDMap_TMDBMerge(t *testing.T) {
	items := []models.WatchHistoryItem{
		{
			MediaType:   "episode",
			SeriesID:    "tmdb:tv:12345",
			ExternalIDs: map[string]string{"tmdb": "12345"},
		},
		{
			MediaType:   "episode",
			SeriesID:    "tvdb:series:67890",
			ExternalIDs: map[string]string{"tmdb": "12345", "tvdb": "67890"},
		},
	}

	canonical := buildCanonicalSeriesIDMap(items, nil)

	// Both series IDs should map to the same canonical ID
	resolved1 := resolveCanonicalID(canonical, "tmdb:tv:12345")
	resolved2 := resolveCanonicalID(canonical, "tvdb:series:67890")

	if resolved1 != resolved2 {
		t.Fatalf("expected same canonical ID, got %q and %q", resolved1, resolved2)
	}

	// Provider aliases carry the same external ID richness; prefer the TMDB
	// title key so metadata lookups and display IDs are stable.
	if resolved1 != "tmdb:tv:12345" {
		t.Fatalf("expected canonical to be tmdb:tv:12345, got %q", resolved1)
	}
}

func TestContinueWatching_DedupesSameEpisodeAcrossSeriesIDsWithoutExternalIDs(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "cw-user"
	watched := true
	now := time.Now().UTC()

	svc.SetMetadataService(&mockMetadataService{
		seriesByID: map[string]*models.SeriesDetails{
			"tmdb:tv:1001": {
				Title: models.Title{
					ID:   "tmdb:tv:1001",
					Name: "Psych",
					Year: 2006,
				},
				Seasons: []models.SeriesSeason{{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "psych-tmdb-1", Name: "Pilot", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2006-07-07"},
						{ID: "psych-tmdb-2", Name: "Spellingg Bee", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2006-07-14"},
					},
				}},
			},
			"tvdb:series:2002": {
				Title: models.Title{
					ID:   "tvdb:series:2002",
					Name: "Psych",
					Year: 2006,
				},
				Seasons: []models.SeriesSeason{{
					Number: 1,
					Episodes: []models.SeriesEpisode{
						{ID: "psych-tvdb-1", Name: "Pilot", SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2006-07-07"},
						{ID: "psych-tvdb-2", Name: "Spellingg Bee", SeasonNumber: 1, EpisodeNumber: 2, AiredDate: "2006-07-14"},
					},
				}},
			},
		},
	})

	for i, seriesID := range []string{"tmdb:tv:1001", "tvdb:series:2002"} {
		if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        fmt.Sprintf("%s:s01e01", seriesID),
			Name:          "Pilot",
			Watched:       &watched,
			WatchedAt:     now.Add(time.Duration(i) * time.Minute),
			SeriesID:      seriesID,
			SeriesName:    "Psych",
			Year:          2006,
			SeasonNumber:  1,
			EpisodeNumber: 1,
		}); err != nil {
			t.Fatalf("UpdateWatchHistory(%s) error = %v", seriesID, err)
		}
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 continue watching item after fallback dedupe, got %d", len(items))
	}
	if items[0].SeriesTitle != "Psych" {
		t.Fatalf("expected Psych, got %q", items[0].SeriesTitle)
	}
	if items[0].NextEpisode == nil || items[0].NextEpisode.SeasonNumber != 1 || items[0].NextEpisode.EpisodeNumber != 2 {
		t.Fatalf("expected next episode S01E02, got %+v", items[0].NextEpisode)
	}
}

func TestImportWatchHistory_CrossProviderMovieDedup(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true

	// Import movie via TVDB ID
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tvdb:movie:11111",
			Name:        "Test Movie",
			Watched:     &watched,
			WatchedAt:   time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			ExternalIDs: map[string]string{"tvdb": "11111", "imdb": "tt5555"},
		},
	})
	if err != nil {
		t.Fatalf("first import error: %v", err)
	}

	// Import same movie via TMDB ID, sharing IMDB
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tmdb:movie:22222",
			Name:        "Test Movie",
			Watched:     &watched,
			WatchedAt:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
			ExternalIDs: map[string]string{"tmdb": "22222", "imdb": "tt5555"},
		},
	})
	if err != nil {
		t.Fatalf("second import error: %v", err)
	}

	// Should have only 1 movie entry
	items, _ := svc.ListWatchHistory(userID)
	movieCount := 0
	for _, item := range items {
		if item.MediaType == "movie" {
			movieCount++
			// Should have merged external IDs
			if item.ExternalIDs["tvdb"] != "11111" {
				t.Errorf("expected tvdb=11111, got %s", item.ExternalIDs["tvdb"])
			}
			if item.ExternalIDs["tmdb"] != "22222" {
				t.Errorf("expected tmdb=22222, got %s", item.ExternalIDs["tmdb"])
			}
			if item.ExternalIDs["imdb"] != "tt5555" {
				t.Errorf("expected imdb=tt5555, got %s", item.ExternalIDs["imdb"])
			}
		}
	}
	if movieCount != 1 {
		t.Fatalf("expected 1 movie entry after cross-provider dedup, got %d", movieCount)
	}
}

func TestContinueWatching_DedupesCrossProviderMovieEntries(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	svc.SetMetadataService(&mockMetadataService{
		movieDetails: &models.Title{
			ID:       "tmdb:movie:269149",
			Name:     "Zootopia",
			Overview: "Determined to prove herself, Officer Judy Hopps cracks her first case.",
			Year:     2016,
			IMDBID:   "tt2948356",
			TMDBID:   269149,
			TVDBID:   77,
		},
	})

	userID := "user-cw-movie-dedupe"
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:269149",
		MovieName:   "Zootopia",
		Position:    1000,
		Duration:    4000,
		Timestamp:   time.Date(2026, 2, 28, 4, 36, 13, 0, time.UTC),
		ExternalIDs: map[string]string{"imdb": "tt2948356", "tmdb": "269149", "trakt": "167397"},
	}); err != nil {
		t.Fatalf("first UpdatePlaybackProgress() error = %v", err)
	}

	// Simulate an older sparse legacy row that lacked canonical IDs.
	svc.mu.Lock()
	perUser := svc.ensurePlaybackProgressUserLocked(userID)
	perUser[makeWatchKey("movie", "tvdb:movie:77")] = models.PlaybackProgress{
		ID:             makeWatchKey("movie", "tvdb:movie:77"),
		MediaType:      "movie",
		ItemID:         "tvdb:movie:77",
		MovieName:      "Zootopia",
		Position:       900,
		Duration:       3427,
		PercentWatched: 26.26304612245699,
		UpdatedAt:      time.Date(2026, 3, 22, 17, 49, 38, 0, time.UTC),
		ExternalIDs:    map[string]string{"titleId": "tvdb:movie:77"},
	}
	svc.mu.Unlock()

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 deduped continue-watching movie entry, got %d: %+v", len(items), items)
	}
	if items[0].SeriesTitle != "Zootopia" {
		t.Fatalf("expected Zootopia, got %q", items[0].SeriesTitle)
	}
	if items[0].SeriesID != "tvdb:movie:77" {
		t.Fatalf("expected newer sparse row to win after dedupe, got %q", items[0].SeriesID)
	}
	if items[0].ExternalIDs["imdb"] != "tt2948356" {
		t.Fatalf("expected metadata-enriched imdb id to survive dedupe, got %+v", items[0].ExternalIDs)
	}
}

func TestImportWatchHistory_CrossProviderMovieClearsPlaybackProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "tvdb:movie:370",
		MovieName:      "Ponyo",
		PercentWatched: 42.5,
		Position:       2592.93,
		Duration:       6101.02,
		IsPaused:       true,
		ExternalIDs:    map[string]string{"tvdb": "370", "imdb": "tt0876563"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tmdb:movie:12429",
			Name:        "Ponyo",
			Watched:     &watched,
			WatchedAt:   time.Date(2026, 4, 9, 11, 44, 0, 0, time.UTC),
			ExternalIDs: map[string]string{"tmdb": "12429", "imdb": "tt0876563"},
		},
	})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 0 {
		t.Fatalf("expected cross-provider watched movie import to clear playback progress, got %d rows", len(progress))
	}
}

func TestIsWatchedProgressUpdate_MovieCrossProvider(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:12429",
		Name:        "Ponyo",
		Watched:     &watched,
		ExternalIDs: map[string]string{"tmdb": "12429", "imdb": "tt0876563"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	if !svc.IsWatchedProgressUpdate(userID, models.PlaybackProgressUpdate{
		MediaType:   "movie",
		ItemID:      "tvdb:movie:370",
		ExternalIDs: map[string]string{"tvdb": "370", "imdb": "tt0876563"},
	}) {
		t.Fatal("expected cross-provider movie progress to match watched history")
	}
}

func TestIsWatchedProgressUpdate_EpisodeTitleIDContradiction(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true
	if _, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:1187404:s06e09",
		Name:          "Battle of the Bastards",
		Watched:       &watched,
		ExternalIDs:   map[string]string{"tmdb": "1399", "tvdb": "121361", "titleId": "tmdb:tv:1399"},
		SeasonNumber:  6,
		EpisodeNumber: 9,
	}}); err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}

	item, err := svc.GetWatchHistoryItem(userID, "episode", "tmdb:tv:1399:s06e09")
	if err != nil {
		t.Fatalf("GetWatchHistoryItem() error = %v", err)
	}
	if item == nil {
		t.Fatal("expected normalized watched episode")
	}
	if item.ItemID != "tmdb:tv:1399:s06e09" || item.SeriesID != "tmdb:tv:1399" {
		t.Fatalf("expected titleId-backed identity, got itemID=%q seriesID=%q", item.ItemID, item.SeriesID)
	}

	if !svc.IsWatchedProgressUpdate(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:1187404:s06e09",
		ExternalIDs:   map[string]string{"tmdb": "1399", "tvdb": "121361", "titleId": "tmdb:tv:1399"},
		SeasonNumber:  6,
		EpisodeNumber: 9,
	}) {
		t.Fatal("expected legacy-prefixed progress to match normalized watched history")
	}
}

func TestListContinueWatching_ExcludesLiveTVRecordingMovies(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "recording-user"
	recordingURL := "http://localhost:7860/api/live/recordings/rec-123/stream?token=abc"
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         recordingURL,
		MovieName:      "Evening News Recording",
		Position:       600,
		Duration:       3600,
		PercentWatched: 16.6,
		IsPaused:       true,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected live TV recording to be excluded from continue watching, got %+v", items)
	}
}

func TestUpdatePlaybackProgress_SkipsRealtimeScrobbleForLiveTVRecording(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	scrobbler := newCaptureRealTimeScrobbler()
	svc.SetTraktRealTimeScrobbler(scrobbler)

	recordingURL := "http://localhost:7860/api/live/recordings/rec-123/stream?token=abc"
	if _, err := svc.UpdatePlaybackProgress("recording-user", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    recordingURL,
		MovieName: "Sand Dollar Cove",
		Position:  600,
		Duration:  3600,
		IsPaused:  false,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	select {
	case update := <-scrobbler.handleCalls:
		t.Fatalf("expected no real-time scrobble for recording progress, got itemID %q", update.ItemID)
	case update := <-scrobbler.stopCalls:
		t.Fatalf("expected no real-time stop scrobble for recording progress, got itemID %q", update.ItemID)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestUpdatePlaybackProgress_RealtimeScrobblesNormalMovie(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	scrobbler := newCaptureRealTimeScrobbler()
	svc.SetTraktRealTimeScrobbler(scrobbler)

	if _, err := svc.UpdatePlaybackProgress("movie-user", models.PlaybackProgressUpdate{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:809137",
		MovieName:   "Sand Dollar Cove",
		Position:    600,
		Duration:    3600,
		IsPaused:    false,
		ExternalIDs: map[string]string{"imdb": "tt14549712"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	select {
	case update := <-scrobbler.handleCalls:
		if update.ItemID != "tmdb:movie:809137" {
			t.Fatalf("real-time scrobble itemID = %q, want tmdb:movie:809137", update.ItemID)
		}
	case <-time.After(time.Second):
		t.Fatal("expected normal movie progress to trigger real-time scrobble")
	}
}

func TestUpdatePlaybackProgress_AutoWatchedClearsRealtimeSessionWithoutStop(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	scrobbler := newCaptureRealTimeScrobbler()
	svc.SetTraktRealTimeScrobbler(scrobbler)

	if _, err := svc.UpdatePlaybackProgress("movie-user", models.PlaybackProgressUpdate{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:809137",
		MovieName:   "Sand Dollar Cove",
		Position:    3240,
		Duration:    3600,
		IsPaused:    true,
		ExternalIDs: map[string]string{"imdb": "tt14549712"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	select {
	case update := <-scrobbler.clearCalls:
		if update.ItemID != "tmdb:movie:809137" {
			t.Fatalf("clear session itemID = %q, want tmdb:movie:809137", update.ItemID)
		}
	case <-time.After(time.Second):
		t.Fatal("expected auto-watched progress to clear realtime session")
	}

	select {
	case update := <-scrobbler.stopCalls:
		t.Fatalf("expected no realtime stop for auto-watched progress, got itemID %q", update.ItemID)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestListContinueWatching_FiltersCachedLiveTVRecordingItems(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "cached-recording-user"
	svc.mu.Lock()
	svc.continueWatchingCache[userID] = &cachedContinueWatching{
		items: []models.SeriesWatchState{
			{
				SeriesID:    "http://localhost:7860/api/live/recordings/rec-123/stream?token=abc",
				SeriesTitle: "Cached Recording",
				UpdatedAt:   time.Now().UTC(),
				LastWatched: models.EpisodeReference{Title: "Cached Recording"},
			},
		},
		cachedAt:  time.Now().UTC(),
		expiresAt: time.Now().Add(10 * time.Minute),
	}
	svc.mu.Unlock()

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected cached live TV recording to be filtered, got %+v", items)
	}
}

func TestIsLegacyRecordingTitleProgress(t *testing.T) {
	recordingTitles := map[string]struct{}{
		"paid programming": {},
	}

	if !isLegacyRecordingTitleProgress(models.PlaybackProgress{
		MediaType:      "movie",
		ItemID:         "paid programming",
		MovieName:      "Paid Programming",
		PercentWatched: 50,
	}, recordingTitles) {
		t.Fatal("expected title-keyed recording progress to be detected")
	}

	if isLegacyRecordingTitleProgress(models.PlaybackProgress{
		MediaType:   "movie",
		ItemID:      "paid programming",
		MovieName:   "Paid Programming",
		ExternalIDs: map[string]string{"tmdb": "12"},
	}, recordingTitles) {
		t.Fatal("expected metadata-backed movie progress not to be treated as a recording")
	}
}

func TestFilterRecordingContinueWatchingItems_FiltersLegacyTitleMatches(t *testing.T) {
	recordingTitles := map[string]struct{}{
		"paid programming": {},
	}

	items := filterRecordingContinueWatchingItems([]models.SeriesWatchState{
		{
			SeriesID:    "paid programming",
			SeriesTitle: "Paid Programming",
			UpdatedAt:   time.Now().UTC(),
			LastWatched: models.EpisodeReference{Title: "Paid Programming"},
		},
		{
			SeriesID:    "tvdb:movie:256",
			SeriesTitle: "Finding Nemo",
			UpdatedAt:   time.Now().UTC(),
			LastWatched: models.EpisodeReference{Title: "Finding Nemo"},
			ExternalIDs: map[string]string{"tmdb": "12"},
		},
	}, recordingTitles)

	if len(items) != 1 {
		t.Fatalf("expected only non-recording items to remain, got %+v", items)
	}
	if items[0].SeriesTitle != "Finding Nemo" {
		t.Fatalf("expected Finding Nemo to remain, got %+v", items[0])
	}
}

func TestIsUnresolvedTitleOnlyMovieProgress(t *testing.T) {
	if !isUnresolvedTitleOnlyMovieProgress(models.PlaybackProgress{
		MediaType: "movie",
		ItemID:    "paid programming",
		MovieName: "Paid Programming",
	}, nil) {
		t.Fatal("expected unresolved title-only movie progress to be detected")
	}

	if isUnresolvedTitleOnlyMovieProgress(models.PlaybackProgress{
		MediaType:   "movie",
		ItemID:      "paid programming",
		MovieName:   "Paid Programming",
		ExternalIDs: map[string]string{"tmdb": "12"},
	}, nil) {
		t.Fatal("expected metadata-backed movie progress not to be treated as unresolved title-only progress")
	}
}

func TestLacksCatalogIdentity(t *testing.T) {
	if !lacksCatalogIdentity("movie", "264995", "", map[string]string{"titleId": "264995"}) {
		t.Fatal("expected bare Plex rating-key progress to lack catalog identity")
	}
	if !lacksCatalogIdentity("movie", "plexmedia:abc", "", nil) {
		t.Fatal("expected stream-path-only progress to lack catalog identity")
	}
	if lacksCatalogIdentity("movie", "tmdb:movie:123", "", nil) {
		t.Fatal("expected tmdb-prefixed item id to count as catalog identity")
	}
	if lacksCatalogIdentity("movie", "264995", "", map[string]string{"imdb": "tt123"}) {
		t.Fatal("expected imdb external id to count as catalog identity")
	}
	if lacksCatalogIdentity("movie", "x", "", map[string]string{"titleId": "tmdb:movie:9"}) {
		t.Fatal("expected catalog titleId to count as catalog identity")
	}
	if !lacksCatalogIdentity("live", "cnn.us", "", map[string]string{"tvgId": "cnn.us"}) {
		t.Fatal("expected live progress to lack catalog identity")
	}
}

func TestListContinueWatching_ExcludesUntaggedLibraryMedia(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	// Metadata present so continue watching would otherwise try to resolve the
	// bare numeric key as a title id (the Olympic/home-video collision case).
	svc.SetMetadataService(&mockMetadataService{
		movieDetails: &models.Title{
			ID:     "tmdb:movie:348301",
			Name:   "Detectives sin piedad",
			TMDBID: 348301,
			TVDBID: 264995,
			IMDBID: "tt0772780",
		},
	})

	userID := "untagged-user"
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "264995",
		MovieName:      "Olympic Games Basketball QF",
		Position:       600,
		Duration:       3600,
		PercentWatched: 40,
		IsPaused:       true,
		ExternalIDs:    map[string]string{"titleId": "264995"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() untagged error = %v", err)
	}
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "tmdb:movie:550",
		MovieName:      "Fight Club",
		Position:       900,
		Duration:       3600,
		PercentWatched: 25,
		IsPaused:       true,
		ExternalIDs:    map[string]string{"tmdb": "550", "imdb": "tt0137523"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() catalog error = %v", err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected only catalog movie in continue watching, got %+v", items)
	}
	if items[0].SeriesID != "tmdb:movie:550" && items[0].SeriesTitle != "Fight Club" {
		// SeriesID for movies is ItemID; title may be enriched from mock.
		if items[0].SeriesID != "tmdb:movie:550" {
			t.Fatalf("expected Fight Club catalog item, got %+v", items[0])
		}
	}

	// Progress is still stored for resume on the details page.
	progress, err := svc.GetPlaybackProgress(userID, "movie", "264995")
	if err != nil {
		t.Fatalf("GetPlaybackProgress() error = %v", err)
	}
	if progress == nil || progress.Position < 600 {
		t.Fatalf("expected untagged progress retained for resume, got %+v", progress)
	}
}

func TestUpdatePlaybackProgress_DoesNotAutoWatchUntaggedMedia(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	scrobbler := newCaptureRealTimeScrobbler()
	svc.SetTraktRealTimeScrobbler(scrobbler)

	userID := "untagged-auto-watch"
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "plexmedia:home-video-1",
		MovieName: "Home Video Clip",
		Position:  3500,
		Duration:  3600,
		IsPaused:  true,
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	history, err := svc.ListWatchHistory(userID)
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(history) != 0 {
		t.Fatalf("expected untagged media not auto-added to watch history, got %+v", history)
	}

	select {
	case update := <-scrobbler.handleCalls:
		t.Fatalf("expected no real-time scrobble for untagged progress, got itemID %q", update.ItemID)
	case update := <-scrobbler.stopCalls:
		t.Fatalf("expected no real-time stop for untagged progress, got itemID %q", update.ItemID)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestImportWatchHistory_HighProgressMovieStaysInProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true
	progressTS := time.Date(2026, 4, 9, 11, 40, 0, 0, time.UTC)

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "movie",
		ItemID:         "tvdb:movie:370",
		MovieName:      "Ponyo",
		PercentWatched: 85.0,
		Position:       5185.0,
		Duration:       6100.0,
		IsPaused:       true,
		Timestamp:      progressTS,
		ExternalIDs:    map[string]string{"tvdb": "370", "imdb": "tt0876563"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	imported, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:12429",
		Name:        "Ponyo",
		Watched:     &watched,
		WatchedAt:   progressTS.Add(6 * time.Minute),
		ExternalIDs: map[string]string{"tmdb": "12429", "imdb": "tt0876563"},
	}})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}
	if imported != 0 {
		t.Fatalf("expected watched import to be skipped for high-progress movie, got imported=%d", imported)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 1 {
		t.Fatalf("expected playback progress to remain, got %d rows", len(progress))
	}
	if progress[0].PercentWatched != 85.0 {
		t.Fatalf("expected progress to remain at 85%%, got %.2f", progress[0].PercentWatched)
	}

	items, err := svc.ListWatchHistory(userID)
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected no watched history entry to be created, got %d entries", len(items))
	}
}

func TestImportWatchHistory_NewerPausedEpisodeStaysInProgress(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "simkl-conflicting-import-regression"
	seriesID := "tmdb:tv:37854"
	itemID := seriesID + ":s23e19"
	importedWatchedAt := time.Date(2026, 8, 24, 17, 19, 31, 0, time.UTC)
	pausedAt := importedWatchedAt.Add(18 * time.Minute)

	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         itemID,
		Position:       419.46,
		Duration:       1415.829,
		PercentWatched: 29.63,
		Timestamp:      pausedAt,
		IsPaused:       true,
		SeriesID:       seriesID,
		SeriesName:     "One Piece",
		EpisodeName:    "Save the Children! The Elbaph Warriors Rise Up",
		SeasonNumber:   23,
		EpisodeNumber:  19,
		ExternalIDs: map[string]string{
			"imdb":            "tt0388629",
			"tmdb":            "37854",
			"tvdb":            "81797",
			"simkl":           "38636",
			"absoluteEpisode": "1174",
		},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	watched := true
	imported, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        itemID,
		Name:          "Save the Children! The Elbaph Warriors Rise Up",
		Watched:       &watched,
		WatchedAt:     importedWatchedAt,
		SeriesID:      seriesID,
		SeriesName:    "One Piece",
		SeasonNumber:  23,
		EpisodeNumber: 19,
		ExternalIDs: map[string]string{
			"imdb":            "tt0388629",
			"tmdb":            "37854",
			"tvdb":            "81797",
			"simkl":           "38636",
			"absoluteEpisode": "1174",
		},
	}})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}
	if imported != 0 {
		t.Fatalf("expected conflicting older Simkl import to be skipped, got imported=%d", imported)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 1 || !progress[0].IsPaused || progress[0].PercentWatched < 29.62 || progress[0].PercentWatched > 29.64 {
		t.Fatalf("expected paused playback progress to remain, got %+v", progress)
	}

	items, err := svc.ListWatchHistory(userID)
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected no watched history entry, got %+v", items)
	}
}

func TestImportWatchHistory_NewerExternalCompletionOverridesPausedEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "newer-external-completion"
	seriesID := "tmdb:tv:37854"
	itemID := seriesID + ":s23e19"
	pausedAt := time.Date(2026, 8, 24, 17, 37, 0, 0, time.UTC)
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:      "episode",
		ItemID:         itemID,
		PercentWatched: 29.63,
		Timestamp:      pausedAt,
		IsPaused:       true,
		SeriesID:       seriesID,
		SeasonNumber:   23,
		EpisodeNumber:  19,
		ExternalIDs:    map[string]string{"tmdb": "37854", "tvdb": "81797"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	watched := true
	imported, err := svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{{
		MediaType:     "episode",
		ItemID:        itemID,
		Watched:       &watched,
		WatchedAt:     pausedAt.Add(time.Hour),
		SeriesID:      seriesID,
		SeasonNumber:  23,
		EpisodeNumber: 19,
		ExternalIDs:   map[string]string{"tmdb": "37854", "tvdb": "81797"},
	}})
	if err != nil {
		t.Fatalf("ImportWatchHistory() error = %v", err)
	}
	if imported != 1 {
		t.Fatalf("expected newer external completion to import, got imported=%d", imported)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 0 {
		t.Fatalf("expected newer completion to clear progress, got %+v", progress)
	}
}

// TestImportWatchHistory_CrossProviderDedupSkipPreservesItem verifies that when
// cross-provider dedup fires but the local item is newer (SKIP path), the item
// is still saved under the new canonical key and not lost from history.
// Regression test for: Trakt import deletes old key on dedup but skips re-adding
// under new key, causing the item to vanish and triggering a re-scrobble loop.
func TestImportWatchHistory_CrossProviderDedupSkipPreservesItem(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "test-user"
	watched := true

	localTime := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	olderTraktTime := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC) // equal — triggers SKIP

	// Simulate: player watched movie, stored under TMDB key
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tmdb:movie:37797",
			Name:        "Ponyo",
			Watched:     &watched,
			WatchedAt:   localTime,
			ExternalIDs: map[string]string{"tmdb": "37797", "imdb": "tt0876563"},
		},
	})
	if err != nil {
		t.Fatalf("initial import error: %v", err)
	}

	// Simulate: Trakt sync returns same movie under TVDB key (equal timestamp → SKIP)
	_, err = svc.ImportWatchHistory(userID, []models.WatchHistoryUpdate{
		{
			MediaType:   "movie",
			ItemID:      "tvdb:movie:370",
			Name:        "Ponyo",
			Watched:     &watched,
			WatchedAt:   olderTraktTime,
			ExternalIDs: map[string]string{"tvdb": "370", "imdb": "tt0876563"},
		},
	})
	if err != nil {
		t.Fatalf("trakt import error: %v", err)
	}

	// Item must still exist and stay consolidated to the canonical TMDB key:
	// cross-provider dedup now attaches the incoming TVDB-keyed event to the
	// existing TMDB entry (TMDB-preferred) rather than re-keying to TVDB, and the
	// SKIP path must leave that single entry intact.
	items, _ := svc.ListWatchHistory(userID)
	movieCount := 0
	for _, item := range items {
		if item.MediaType == "movie" && item.Name == "Ponyo" {
			movieCount++
			if item.ItemID != "tmdb:movie:37797" {
				t.Errorf("expected item to stay on canonical key tmdb:movie:37797, got %s", item.ItemID)
			}
			if !item.Watched {
				t.Error("expected item to remain watched")
			}
			// WatchedAt must not have changed (local was newer/equal)
			if !item.WatchedAt.Equal(localTime) {
				t.Errorf("expected WatchedAt=%v, got %v", localTime, item.WatchedAt)
			}
		}
	}
	if movieCount != 1 {
		t.Fatalf("expected 1 Ponyo entry after cross-provider dedup+skip, got %d (item lost from history)", movieCount)
	}

	// The incoming TVDB key must not have been created (attached to TMDB instead).
	if _, exists := svc.watchHistory[userID]["movie:tvdb:movie:370"]; exists {
		t.Error("expected no separate TVDB-keyed entry; incoming event should attach to canonical TMDB key")
	}
	// Alias-form reads must resolve the single canonical row after ID enrichment.
	tvdbItem, _ := svc.GetWatchHistoryItem(userID, "movie", "tvdb:movie:370")
	if tvdbItem == nil || tvdbItem.ItemID != "tmdb:movie:37797" {
		t.Errorf("TVDB alias did not resolve canonical movie: %+v", tvdbItem)
	}
}

// --- ID cross-pollution regression tests (2026-06 audit) ---

// A narrower update (tmdb-only) must not wipe previously-known external IDs;
// a later alias-form unwatch must toggle the same row instead of forking a
// contradictory tombstone under the alias key.
func TestUpdateWatchHistoryMergesExternalIDsAcrossNarrowUpdates(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:603",
		Name:        "The Matrix",
		Watched:     &watched,
		ExternalIDs: map[string]string{"tmdb": "603", "imdb": "tt0133093"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	// Redundant update from a client that only knows the tmdb id.
	item, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:603",
		Name:        "The Matrix",
		Watched:     &watched,
		ExternalIDs: map[string]string{"tmdb": "603"},
	})
	if err != nil {
		t.Fatalf("UpdateWatchHistory() narrow update error = %v", err)
	}
	if item.ExternalIDs["imdb"] != "tt0133093" {
		t.Fatalf("imdb mapping clobbered by narrow update: %v", item.ExternalIDs)
	}

	// Unwatch via the imdb alias must hit the same row.
	unwatched := false
	tombstone, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:   "movie",
		ItemID:      "tt0133093",
		Watched:     &unwatched,
		ExternalIDs: map[string]string{"imdb": "tt0133093"},
	})
	if err != nil {
		t.Fatalf("UpdateWatchHistory() unwatch error = %v", err)
	}
	if tombstone.ID != "movie:tmdb:movie:603" {
		t.Fatalf("unwatch forked a new row %q instead of matching movie:tmdb:movie:603", tombstone.ID)
	}

	items, err := svc.ListWatchHistory(userID)
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected a single row after alias unwatch, got %d: %+v", len(items), items)
	}
	if items[0].Watched {
		t.Fatalf("row should be unwatched after alias unwatch: %+v", items[0])
	}
}

// When an update matches an existing row through an episode-scoped alias with
// different numbering (absolute vs aired), the stored row must stay coherent:
// map key == item.ID, retrievable and deletable via its own reported ID.
func TestUpdateWatchHistoryRekeyKeepsRowCoherent(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:81797:s02e01",
		SeriesID:      "tvdb:series:81797",
		SeasonNumber:  2,
		EpisodeNumber: 1,
		Watched:       &watched,
		ExternalIDs:   map[string]string{"tvdb": "81797", "episodeTvdb": "999001", "absoluteEpisode": "13"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() seed error = %v", err)
	}

	// Absolute-order client unwatches the same physical episode as S1E13.
	unwatched := false
	item, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:81797:s01e13",
		SeriesID:      "tvdb:series:81797",
		SeasonNumber:  1,
		EpisodeNumber: 13,
		Watched:       &unwatched,
		ExternalIDs:   map[string]string{"tvdb": "81797", "episodeTvdb": "999001", "absoluteEpisode": "13"},
	})
	if err != nil {
		t.Fatalf("UpdateWatchHistory() unwatch error = %v", err)
	}
	if item.ID != "episode:tvdb:series:81797:s02e01" || item.ItemID != "tvdb:series:81797:s02e01" {
		t.Fatalf("expected canonical aired-order identity to survive, got ID=%q ItemID=%q", item.ID, item.ItemID)
	}
	if item.SeasonNumber != 2 || item.EpisodeNumber != 1 {
		t.Fatalf("numbering desynced from key: S%dE%d on %q", item.SeasonNumber, item.EpisodeNumber, item.ID)
	}

	// The row must be retrievable via its own reported ID...
	got, err := svc.GetWatchHistoryItem(userID, "episode", "tvdb:series:81797:s02e01")
	if err != nil || got == nil {
		t.Fatalf("GetWatchHistoryItem() by reported id = %v, %v", got, err)
	}
	if got.Watched {
		t.Fatalf("expected unwatched row, got %+v", got)
	}

	// ...and deletable via it.
	if err := svc.DeleteWatchHistoryItem(userID, "episode", "tvdb:series:81797:s02e01"); err != nil {
		t.Fatalf("DeleteWatchHistoryItem() error = %v", err)
	}
	items, err := svc.ListWatchHistory(userID)
	if err != nil {
		t.Fatalf("ListWatchHistory() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected row deleted via its reported ID, still have %+v", items)
	}
}

type capturedEpisodeScrobble struct {
	userID     string
	showTVDBID int
	season     int
	episode    int
	externalID map[string]string
}

type captureTraktScrobbler struct {
	episodeCalls chan capturedEpisodeScrobble
}

func (c *captureTraktScrobbler) ScrobbleMovie(string, int, int, string, time.Time) error {
	return nil
}

func (c *captureTraktScrobbler) ScrobbleEpisode(userID string, showTVDBID, season, episode int, _ time.Time, externalIDs map[string]string) error {
	cloned := make(map[string]string, len(externalIDs))
	for key, value := range externalIDs {
		cloned[key] = value
	}
	c.episodeCalls <- capturedEpisodeScrobble{
		userID:     userID,
		showTVDBID: showTVDBID,
		season:     season,
		episode:    episode,
		externalID: cloned,
	}
	return nil
}

func (c *captureTraktScrobbler) UnscrobbleMovie(string, int, int, string) error { return nil }

func (c *captureTraktScrobbler) UnscrobbleEpisode(string, int, int, int, map[string]string) error {
	return nil
}

func (c *captureTraktScrobbler) IsEnabled() bool { return true }

func (c *captureTraktScrobbler) IsEnabledForUser(string) bool { return true }

func TestUpdateWatchHistoryScrobblesTMDBOnlyEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	scrobbler := &captureTraktScrobbler{episodeCalls: make(chan capturedEpisodeScrobble, 1)}
	svc.SetTraktScrobbler(scrobbler)

	watched := true
	if _, err := svc.UpdateWatchHistory("user-1", models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:124364:s01e01",
		Name:          "Long Day's Journey Into Night",
		Watched:       &watched,
		WatchedAt:     time.Date(2026, 6, 12, 18, 15, 0, 0, time.UTC),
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

	select {
	case call := <-scrobbler.episodeCalls:
		if call.userID != "user-1" || call.showTVDBID != 0 || call.season != 1 || call.episode != 1 {
			t.Fatalf("unexpected scrobble call: %+v", call)
		}
		if call.externalID["tmdb"] != "124364" || call.externalID["imdb"] != "tt9813792" {
			t.Fatalf("expected tmdb/imdb external IDs to reach scrobbler, got %+v", call.externalID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for tmdb-only episode scrobble")
	}
}

// Hiding a movie via an alias ID form must hide the canonical row, and must
// not fabricate an episode-typed marker for a movie.
func TestHideFromContinueWatchingMovieAliasHidesCanonicalRow(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:   "movie",
		ItemID:      "tmdb:movie:438631",
		MovieName:   "Dune",
		Position:    1200,
		Duration:    9300,
		Timestamp:   time.Now().UTC(),
		ExternalIDs: map[string]string{"tmdb": "438631", "imdb": "tt1160419"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if err := svc.HideFromContinueWatching(userID, "tt1160419"); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	var hiddenCanonical bool
	for _, p := range progress {
		if p.MediaType == "episode" {
			t.Fatalf("movie hide created an episode-typed marker: %+v", p)
		}
		if p.ItemID == "tmdb:movie:438631" && p.HiddenFromContinueWatching {
			hiddenCanonical = true
		}
	}
	if !hiddenCanonical {
		t.Fatalf("canonical movie row was not hidden: %+v", progress)
	}
}

// Pure hidden markers must be explicitly deletable; re-creating them on delete
// made junk markers immortal.
func TestDeletePlaybackProgressRemovesPureHiddenMarker(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	if err := svc.HideFromContinueWatching(userID, "tmdb:tv:124364"); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}
	progress, err := svc.ListPlaybackProgress(userID)
	if err != nil || len(progress) != 1 {
		t.Fatalf("expected exactly one marker row, got %v (err=%v)", progress, err)
	}

	if err := svc.DeletePlaybackProgress(userID, progress[0].MediaType, progress[0].ItemID); err != nil {
		t.Fatalf("DeletePlaybackProgress() error = %v", err)
	}
	progress, err = svc.ListPlaybackProgress(userID)
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(progress) != 0 {
		t.Fatalf("hidden marker resurrected after explicit delete: %+v", progress)
	}
}

// Episode writes that cannot be tied to a concrete episode (no number, no
// sNNeNN suffix, no episode-scoped external ID) are rejected; season-0
// specials with an episode number remain valid.
func TestEpisodeWritesRequireAddressableEpisode(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	watched := true
	_, err = svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:   "episode",
		ItemID:      "Some Anime Title: The Sequel",
		SeriesID:    "tmdb:tv:209867",
		Watched:     &watched,
		ExternalIDs: map[string]string{"imdb": "tt22248376"},
	})
	if err == nil || !strings.Contains(err.Error(), "episode") {
		t.Fatalf("expected ErrEpisodeNotAddressable from UpdateWatchHistory, got %v", err)
	}

	_, err = svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType: "episode",
		ItemID:    "Some Anime Title: The Sequel",
		SeriesID:  "tmdb:tv:209867",
		Position:  10,
		Duration:  100,
		Timestamp: time.Now().UTC(),
	})
	if err == nil || !strings.Contains(err.Error(), "episode") {
		t.Fatalf("expected ErrEpisodeNotAddressable from UpdatePlaybackProgress, got %v", err)
	}

	// Season 0 special with a real episode number must pass.
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:95396:s00e05",
		SeriesID:      "tvdb:series:95396",
		SeasonNumber:  0,
		EpisodeNumber: 5,
		Watched:       &watched,
		ExternalIDs:   map[string]string{"tvdb": "95396"},
	}); err != nil {
		t.Fatalf("season-0 special rejected: %v", err)
	}
}

// URL-shaped item IDs must not persist embedded access tokens, and key-form
// item IDs ("movie:tvdb:movie:N") must lose the redundant media-type prefix.
func TestItemIDSanitizationOnWrite(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	userID := "user-1"
	progress, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "http://192.168.1.100:7777/api/live/recordings/abc/stream?token=SECRET123",
		MovieName: "Some Recording",
		Position:  50,
		Duration:  1000,
		Timestamp: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}
	if strings.Contains(progress.ItemID, "token=") || strings.Contains(progress.ID, "token=") {
		t.Fatalf("access token persisted in item ID: %q / %q", progress.ItemID, progress.ID)
	}

	doublePrefixed, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "movie:tvdb:movie:10702",
		MovieName: "Junk",
		Position:  100,
		Duration:  5000,
		Timestamp: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}
	if doublePrefixed.ID != "movie:tvdb:movie:10702" || doublePrefixed.ItemID != "tvdb:movie:10702" {
		t.Fatalf("double media-type prefix not stripped: ID=%q ItemID=%q", doublePrefixed.ID, doublePrefixed.ItemID)
	}
}

func crossProviderSeriesDetails() *models.SeriesDetails {
	return &models.SeriesDetails{
		Title: models.Title{
			ID:     "tmdb:tv:95396",
			Name:   "Severance",
			TMDBID: 95396,
			TVDBID: 371980,
			IMDBID: "tt11280740",
		},
		Seasons: []models.SeriesSeason{
			{
				ID:     "season-1",
				Name:   "Season 1",
				Number: 1,
				Episodes: []models.SeriesEpisode{
					{ID: "ep-1", Name: "Good News About Hell", SeasonNumber: 1, EpisodeNumber: 1},
					{ID: "ep-2", Name: "Half Loop", SeasonNumber: 1, EpisodeNumber: 2},
					{ID: "ep-3", Name: "In Perpetuity", SeasonNumber: 1, EpisodeNumber: 3},
				},
			},
		},
	}
}

func newCrossProviderService(t *testing.T) *Service {
	t.Helper()
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	details := crossProviderSeriesDetails()
	svc.SetMetadataService(&mockMetadataService{
		seriesByID: map[string]*models.SeriesDetails{
			"tmdb:tv:95396":      details,
			"tvdb:series:371980": details,
		},
	})
	return svc
}

// The same show queried by either provider form must return the same series
// watch state; the state list advertises whichever form the rows carried.
func TestGetSeriesWatchStateMatchesAliasIDForms(t *testing.T) {
	svc := newCrossProviderService(t)

	userID := "user-1"
	watched := true
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:371980:s01e01",
		SeriesID:      "tvdb:series:371980",
		SeriesName:    "Severance",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Watched:       &watched,
		ExternalIDs:   map[string]string{"tvdb": "371980"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}

	byTvdb, err := svc.GetSeriesWatchState(userID, "tvdb:series:371980")
	if err != nil || byTvdb == nil {
		t.Fatalf("GetSeriesWatchState(tvdb form) = %v, %v", byTvdb, err)
	}

	byTmdb, err := svc.GetSeriesWatchState(userID, "tmdb:tv:95396")
	if err != nil {
		t.Fatalf("GetSeriesWatchState(tmdb form) error = %v", err)
	}
	if byTmdb == nil {
		t.Fatalf("GetSeriesWatchState(tmdb form) = nil; alias form not matched")
	}
	if byTmdb.SeriesID != byTvdb.SeriesID {
		t.Fatalf("alias lookups returned different states: %q vs %q", byTmdb.SeriesID, byTvdb.SeriesID)
	}
	if byTmdb.LastWatched.SeasonNumber != 1 || byTmdb.LastWatched.EpisodeNumber != 1 {
		t.Fatalf("unexpected last watched: %+v", byTmdb.LastWatched)
	}
}

// Hiding a show must suppress it in Continue Watching even when an orphaned
// progress row keyed under the other provider (sharing no stored external IDs
// with the hide marker) would otherwise resurrect it.
func TestHideFromContinueWatchingSuppressesCrossProviderGroup(t *testing.T) {
	svc := newCrossProviderService(t)

	userID := "user-1"
	watched := true
	// Watched S1E1 under tvdb-only rows (e.g. Trakt sync without tmdb mapping).
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:371980:s01e01",
		SeriesID:      "tvdb:series:371980",
		SeriesName:    "Severance",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Watched:       &watched,
		ExternalIDs:   map[string]string{"tvdb": "371980"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}
	// Orphan in-progress S1E2 under tmdb-only rows (player metadata).
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:95396:s01e02",
		SeriesID:      "tmdb:tv:95396",
		SeriesName:    "Severance",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Position:      900,
		Duration:      3300,
		Timestamp:     time.Now().UTC(),
		ExternalIDs:   map[string]string{"tmdb": "95396"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	if err := svc.HideFromContinueWatching(userID, "tvdb:series:371980"); err != nil {
		t.Fatalf("HideFromContinueWatching() error = %v", err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	for _, item := range items {
		if strings.Contains(item.SeriesID, "95396") || strings.Contains(item.SeriesID, "371980") {
			t.Fatalf("hidden show resurfaced in continue watching as %q", item.SeriesID)
		}
	}

	// Resuming playback must still unhide: new progress is newer than the marker.
	time.Sleep(10 * time.Millisecond)
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:95396:s01e02",
		SeriesID:      "tmdb:tv:95396",
		SeriesName:    "Severance",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Position:      1200,
		Duration:      3300,
		Timestamp:     time.Now().UTC(),
		ExternalIDs:   map[string]string{"tmdb": "95396"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() resume error = %v", err)
	}
	items, err = svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() after resume error = %v", err)
	}
	found := false
	for _, item := range items {
		if strings.Contains(item.SeriesID, "95396") || strings.Contains(item.SeriesID, "371980") {
			found = true
		}
	}
	if !found {
		t.Fatalf("show did not reappear in continue watching after resuming playback: %+v", items)
	}
}

// An episode marked watched under one provider's rows must not surface as a
// resume point through an orphaned progress row keyed under the other provider.
func TestContinueWatchingReconcilesCrossProviderWatchedProgress(t *testing.T) {
	svc := newCrossProviderService(t)

	userID := "user-1"
	watched := true
	// S1E1 watched via tvdb-only rows.
	if _, err := svc.UpdateWatchHistory(userID, models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        "tvdb:series:371980:s01e01",
		SeriesID:      "tvdb:series:371980",
		SeriesName:    "Severance",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Watched:       &watched,
		ExternalIDs:   map[string]string{"tvdb": "371980"},
	}); err != nil {
		t.Fatalf("UpdateWatchHistory() error = %v", err)
	}
	// Orphaned in-progress row for the SAME episode under tmdb-only keys.
	if _, err := svc.UpdatePlaybackProgress(userID, models.PlaybackProgressUpdate{
		MediaType:     "episode",
		ItemID:        "tmdb:tv:95396:s01e01",
		SeriesID:      "tmdb:tv:95396",
		SeriesName:    "Severance",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Position:      1200,
		Duration:      3400,
		Timestamp:     time.Now().UTC().Add(-time.Hour),
		ExternalIDs:   map[string]string{"tmdb": "95396"},
	}); err != nil {
		t.Fatalf("UpdatePlaybackProgress() error = %v", err)
	}

	items, err := svc.ListContinueWatching(userID)
	if err != nil {
		t.Fatalf("ListContinueWatching() error = %v", err)
	}
	var entries []models.SeriesWatchState
	for _, item := range items {
		if strings.Contains(item.SeriesID, "95396") || strings.Contains(item.SeriesID, "371980") {
			entries = append(entries, item)
		}
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly one continue-watching entry for the show, got %d: %+v", len(entries), entries)
	}
	next := entries[0].NextEpisode
	if next == nil || next.SeasonNumber != 1 || next.EpisodeNumber != 2 {
		t.Fatalf("expected next episode S1E2 (watched S1E1 must not resurface as resume), got %+v", next)
	}
	awaitStaleProgressRemoval(t, svc, userID, "tmdb:tv:95396:s01e01")
}

func TestDedupeWatchHistoryPrefersSeasonalEpisode(t *testing.T) {
	earlier := time.Date(2026, 6, 22, 12, 27, 0, 0, time.UTC)
	// One real watch recorded under both absolute (S23E1167) and seasonal
	// (S23E12) episode numbering. They collapse to a single entry, and the
	// seasonal form is kept regardless of which was seen/most-recent first.
	abs := models.WatchHistoryItem{
		MediaType: "episode", ItemID: "tmdb:tv:37854:s23e1167",
		Name:       "Shamrock Appears - Commander of the Knights of God",
		SeriesName: "One Piece", SeasonNumber: 23, EpisodeNumber: 1167,
		Watched: true, WatchedAt: earlier.Add(time.Second), // absolute is "fresher"
	}
	seasonal := models.WatchHistoryItem{
		MediaType: "episode", ItemID: "tmdb:tv:37854:s23e12",
		Name:       "Shamrock Appears - Commander of the Knights of God",
		SeriesName: "One Piece", SeasonNumber: 23, EpisodeNumber: 12,
		Watched: true, WatchedAt: earlier,
	}
	other := models.WatchHistoryItem{
		MediaType: "episode", ItemID: "tmdb:tv:37854:s23e5",
		Name:       "An Encounter on a Snowfield - Loki, the Accursed Prince",
		SeriesName: "One Piece", SeasonNumber: 23, EpisodeNumber: 5,
		Watched: true, WatchedAt: earlier.Add(-time.Hour),
	}

	got := DedupeWatchHistory([]models.WatchHistoryItem{abs, seasonal, other})
	if len(got) != 2 {
		t.Fatalf("expected 2 deduped items, got %d", len(got))
	}

	var shamrock *models.WatchHistoryItem
	for i := range got {
		if strings.HasPrefix(got[i].Name, "Shamrock") {
			shamrock = &got[i]
		}
	}
	if shamrock == nil {
		t.Fatal("Shamrock episode missing after dedup")
	}
	if shamrock.EpisodeNumber != 12 {
		t.Errorf("expected seasonal episode 12 kept (absolute hidden), got %d", shamrock.EpisodeNumber)
	}

	// Distinct movies stay distinct.
	movieA := models.WatchHistoryItem{MediaType: "movie", Name: "Tickled", Year: 2016}
	movieB := models.WatchHistoryItem{MediaType: "movie", Name: "Pressure", Year: 2015}
	if len(DedupeWatchHistory([]models.WatchHistoryItem{movieA, movieB})) != 2 {
		t.Error("distinct movies should not collapse")
	}
}

func TestUpdatePlaybackProgressContextDropsCanceledQueuedHeartbeat(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Simulate one slow heartbeat already owning the persistence path. Requests
	// behind it wait on the cancellation-aware gate rather than accumulating on
	// the shared history mutex.
	if err := svc.acquirePlaybackProgressGate(context.Background()); err != nil {
		t.Fatalf("acquirePlaybackProgressGate() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	startedAt := time.Now()
	_, updateErr := svc.UpdatePlaybackProgressContext(ctx, "user", models.PlaybackProgressUpdate{
		MediaType: "movie",
		ItemID:    "tmdb:movie:1",
		Position:  30,
		Duration:  120,
	})
	elapsed := time.Since(startedAt)
	svc.releasePlaybackProgressGate()

	if !errors.Is(updateErr, context.DeadlineExceeded) {
		t.Fatalf("UpdatePlaybackProgressContext() error = %v, want context deadline exceeded", updateErr)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("canceled lock wait took %s, want <= 250ms", elapsed)
	}

	items, err := svc.ListPlaybackProgress("user")
	if err != nil {
		t.Fatalf("ListPlaybackProgress() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("canceled update mutated playback progress: %+v", items)
	}
}

func TestIsMovieWatchedMatchesAcrossIDForms(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	// A Trakt-style import stored under the IMDB ID only.
	svc.watchHistory = map[string]map[string]models.WatchHistoryItem{
		"profile-1": {"movie:tt0133093": {
			ID: "movie:tt0133093", MediaType: "movie", ItemID: "tt0133093", Watched: true,
			ExternalIDs: map[string]string{"imdb": "tt0133093"},
		}},
	}

	if !svc.IsMovieWatched("profile-1", "tmdb:movie:603", map[string]string{"tmdb": "603", "imdb": "tt0133093"}) {
		t.Error("expected the IMDB-keyed row to match the TMDB title with its IMDB external ID")
	}
	if svc.IsMovieWatched("profile-1", "tmdb:movie:604", map[string]string{"tmdb": "604", "imdb": "tt0234215"}) {
		t.Error("a different movie matched")
	}
	if svc.IsMovieWatched("profile-2", "tmdb:movie:603", map[string]string{"imdb": "tt0133093"}) {
		t.Error("another profile's history matched")
	}

	svc.watchHistory["profile-1"]["movie:tt0133093"] = models.WatchHistoryItem{
		ID: "movie:tt0133093", MediaType: "movie", ItemID: "tt0133093", Watched: false,
	}
	if svc.IsMovieWatched("profile-1", "tt0133093", nil) {
		t.Error("an unwatched row reported watched")
	}
}
