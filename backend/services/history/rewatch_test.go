package history

import (
	"fmt"
	"testing"
	"time"

	"novastream/models"
)

const rewatchTestSeries = "tmdb:tv:4608"

// rewatchTestService serves one ended series of two seasons with three episodes each.
func rewatchTestService(t *testing.T, lifecycle string, extra ...models.SeriesEpisode) *Service {
	t.Helper()
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	details := &models.SeriesDetails{Title: models.Title{
		ID: rewatchTestSeries, Name: "30 Rock", TMDBID: 4608, LifecycleStatus: lifecycle,
	}}
	for season := 1; season <= 2; season++ {
		s := models.SeriesSeason{Number: season}
		for episode := 1; episode <= 3; episode++ {
			s.Episodes = append(s.Episodes, models.SeriesEpisode{
				SeasonNumber: season, EpisodeNumber: episode, AiredDate: fmt.Sprintf("2010-%02d-%02d", season, episode),
			})
		}
		details.Seasons = append(details.Seasons, s)
	}
	details.Seasons[1].Episodes = append(details.Seasons[1].Episodes, extra...)
	svc.SetMetadataService(&mockMetadataService{seriesDetails: details})
	return svc
}

// importWatched records episodes 1..count (in series order) as watched, an hour apart from start.
func importWatched(t *testing.T, svc *Service, start time.Time, count int) {
	t.Helper()
	watched := true
	var updates []models.WatchHistoryUpdate
	for i := 0; i < count; i++ {
		updates = append(updates, models.WatchHistoryUpdate{
			MediaType: "episode", ItemID: fmt.Sprintf("%s:s%02de%02d", rewatchTestSeries, i/3+1, i%3+1),
			SeriesID: rewatchTestSeries, SeriesName: "30 Rock", SeasonNumber: i/3 + 1, EpisodeNumber: i%3 + 1,
			Watched: &watched, WatchedAt: start.Add(time.Duration(i) * time.Hour), ExternalIDs: map[string]string{"tmdb": "4608"},
		})
	}
	if _, err := svc.ImportWatchHistory("user", updates); err != nil {
		t.Fatal(err)
	}
}

// playEpisode reports playback of an episode at percent.
func playEpisode(t *testing.T, svc *Service, season, episode int, percent float64) {
	t.Helper()
	if _, err := svc.UpdatePlaybackProgress("user", models.PlaybackProgressUpdate{
		MediaType: "episode", ItemID: fmt.Sprintf("%s:s%02de%02d", rewatchTestSeries, season, episode),
		SeriesID: rewatchTestSeries, SeriesName: "30 Rock", SeasonNumber: season, EpisodeNumber: episode,
		Position: percent * 12, Duration: 1200, ExternalIDs: map[string]string{"tmdb": "4608"},
	}); err != nil {
		t.Fatal(err)
	}
}

// expectNext checks the series' continue watching entry; season 0 means it is not listed.
func expectNext(t *testing.T, svc *Service, season, episode int) {
	t.Helper()
	states, err := svc.ListContinueWatching("user")
	if err != nil {
		t.Fatal(err)
	}
	if season == 0 {
		if len(states) != 0 {
			t.Fatalf("series listed, next = %+v", states[0].NextEpisode)
		}
		return
	}
	if len(states) != 1 || states[0].NextEpisode == nil {
		t.Fatalf("want S%02dE%02d next, got %+v", season, episode, states)
	}
	if next := states[0].NextEpisode; next.SeasonNumber != season || next.EpisodeNumber != episode {
		t.Fatalf("next = S%02dE%02d, want S%02dE%02d", next.SeasonNumber, next.EpisodeNumber, season, episode)
	}
	if time.Since(states[0].UpdatedAt) > time.Hour {
		t.Fatalf("entry sorts by the first viewing (%s), want the rewatch", states[0].UpdatedAt)
	}
}

func TestContinueWatchingRewatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lifecycle string
		age       time.Duration
	}{
		{"watched this year", "Ended", 60 * 24 * time.Hour},
		{"watched outside the recent window, ended", "Ended", 2 * 365 * 24 * time.Hour},
		{"watched outside the recent window, continuing", "Continuing", 2 * 365 * 24 * time.Hour},
		{"watched long ago", "Ended", 6 * 365 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := rewatchTestService(t, tc.lifecycle)
			importWatched(t, svc, time.Now().Add(-tc.age), 6)
			expectNext(t, svc, 0, 0)

			playEpisode(t, svc, 1, 2, 95)
			expectNext(t, svc, 1, 3)
			playEpisode(t, svc, 1, 3, 40)
			expectNext(t, svc, 1, 3) // resumes the started episode
			playEpisode(t, svc, 1, 3, 95)
			expectNext(t, svc, 2, 1) // crosses the season
			playEpisode(t, svc, 2, 3, 95)
			expectNext(t, svc, 0, 0) // the finale ends the rewatch
		})
	}
}

func TestContinueWatchingRewatchKeepsUnwatchedEpisodeFirst(t *testing.T) {
	svc := rewatchTestService(t, "Ended")
	importWatched(t, svc, time.Now().Add(-60*24*time.Hour), 4)
	playEpisode(t, svc, 1, 1, 95)
	expectNext(t, svc, 2, 2)
}

func TestContinueWatchingRewatchStopsBeforeUnreleased(t *testing.T) {
	future := time.Now().AddDate(2, 0, 0).Format("2006-01-02")
	svc := rewatchTestService(t, "Continuing", models.SeriesEpisode{SeasonNumber: 2, EpisodeNumber: 4, AiredDate: future})
	importWatched(t, svc, time.Now().Add(-60*24*time.Hour), 6)
	playEpisode(t, svc, 2, 3, 95)
	expectNext(t, svc, 0, 0)
}

func TestContinueWatchingFirstViewingIsNoRewatch(t *testing.T) {
	// Finishing a skipped episode of an otherwise watched show, days later.
	svc := rewatchTestService(t, "Ended")
	importWatched(t, svc, time.Now().Add(-5*24*time.Hour), 6)
	if err := svc.DeleteWatchHistoryItem("user", "episode", rewatchTestSeries+":s01e02"); err != nil {
		t.Fatal(err)
	}
	playEpisode(t, svc, 1, 2, 95)
	expectNext(t, svc, 0, 0)

	// Playing on through the credits touches the watched episode again.
	playEpisode(t, svc, 1, 2, 97)
	expectNext(t, svc, 0, 0)
}

func TestContinueWatchingImportedRewatchDates(t *testing.T) {
	// A bare import can't tell a rewatch from out-of-order viewing.
	svc := rewatchTestService(t, "Ended")
	importWatched(t, svc, time.Now().Add(-90*24*time.Hour), 6)
	importWatched(t, svc, time.Now().Add(-time.Minute), 1)
	expectNext(t, svc, 0, 0)

	// A replay here stays one after a sync moves its watch date to the replay's.
	playEpisode(t, svc, 1, 2, 95)
	watched := true
	if _, err := svc.ImportWatchHistory("user", []models.WatchHistoryUpdate{{
		MediaType: "episode", ItemID: rewatchTestSeries + ":s01e02", SeriesID: rewatchTestSeries, SeriesName: "30 Rock",
		SeasonNumber: 1, EpisodeNumber: 2, Watched: &watched, WatchedAt: time.Now().Add(time.Second),
		ExternalIDs: map[string]string{"tmdb": "4608"},
	}}); err != nil {
		t.Fatal(err)
	}
	expectNext(t, svc, 1, 3)
}
