package prewarm

import (
	"context"
	"errors"
	"testing"
	"time"

	"novastream/models"
)

const testStable = 7 * 24 * time.Hour

func day(now time.Time, offset int) string {
	return now.AddDate(0, 0, offset).Format("2006-01-02")
}

func TestMovieTTLFromTitle(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name  string
		title models.Title
		want  time.Duration
		ok    bool
	}{
		{
			name:  "digital out for weeks is stable",
			title: models.Title{Year: now.Year(), Releases: []models.Release{{Type: "theatrical", Date: day(now, -60)}, {Type: "digital", Date: day(now, -20)}}},
			want:  testStable, ok: true,
		},
		{
			name:  "digital out yesterday-ish rechecks hourly",
			title: models.Title{Releases: []models.Release{{Type: "digital", Date: now.Add(-6 * time.Hour).UTC().Format(time.RFC3339)}}},
			want:  time.Hour, ok: true,
		},
		{
			name:  "digital due next week waits 12h",
			title: models.Title{Releases: []models.Release{{Type: "theatrical", Date: day(now, -10)}, {Type: "digital", Date: day(now, 7)}}},
			want:  12 * time.Hour, ok: true,
		},
		{
			name:  "physical earlier than digital counts",
			title: models.Title{Releases: []models.Release{{Type: "digital", Date: day(now, 5)}, {Type: "physical", Date: day(now, -30)}}},
			want:  testStable, ok: true,
		},
		{
			name:  "theatrical only waits 12h",
			title: models.Title{MediaType: "movie", Year: now.Year(), Releases: []models.Release{{Type: "theatrical", Date: day(now, -14)}}, Theatrical: &models.Release{Type: "theatrical", Date: day(now, -14)}},
			want:  12 * time.Hour, ok: true,
		},
		{
			name:  "release date 90 days ago with no home window still waits 12h",
			title: models.Title{MediaType: "movie", ReleaseDate: day(now, -90)},
			want:  12 * time.Hour, ok: true,
		},
		{
			name:  "release date over a year ago with no windows is stable",
			title: models.Title{MediaType: "movie", ReleaseDate: day(now, -400)},
			want:  testStable, ok: true,
		},
		{
			name:  "nothing known falls back",
			title: models.Title{MediaType: "movie"},
			ok:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := movieTTLFromTitle(tc.title, now, testStable)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Fatalf("got (%v, %v), want (%v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

type fakeMovieInfo struct {
	calls int
	title *models.Title
	err   error
	last  models.MovieDetailsQuery
}

func (f *fakeMovieInfo) MovieInfo(_ context.Context, q models.MovieDetailsQuery) (*models.Title, error) {
	f.calls++
	f.last = q
	return f.title, f.err
}

func TestLookupMovieMemoisesAndParsesTMDBID(t *testing.T) {
	fake := &fakeMovieInfo{title: &models.Title{Name: "Sense and Sensibility"}}
	s := &Service{movieInfo: fake}
	for i := 0; i < 3; i++ {
		if got := s.lookupMovie("tmdb:movie:1503762", 2026); got == nil || got.Name != "Sense and Sensibility" {
			t.Fatalf("lookup returned %+v", got)
		}
	}
	if fake.calls != 1 {
		t.Fatalf("metadata called %d times, want 1", fake.calls)
	}
	if fake.last.TMDBID != 1503762 || fake.last.Year != 2026 {
		t.Fatalf("query = %+v", fake.last)
	}

	failing := &fakeMovieInfo{err: errors.New("tmdb down")}
	s = &Service{movieInfo: failing}
	if s.lookupMovie("tmdb:movie:1", 2026) != nil || s.lookupMovie("tmdb:movie:1", 2026) != nil {
		t.Fatal("failed lookup should return nil")
	}
	if failing.calls != 1 {
		t.Fatalf("a failed lookup should be remembered briefly, got %d calls", failing.calls)
	}
}

func TestDynamicTTLUsesMovieReleaseWindows(t *testing.T) {
	now := time.Now()
	fake := &fakeMovieInfo{title: &models.Title{Releases: []models.Release{{Type: "digital", Date: day(now, -30)}}}}
	s := &Service{movieInfo: fake}
	if got := s.dynamicTTL("tmdb:movie:5", nil, now.Year(), "movie"); got != s.getStableReResolveInterval() {
		t.Fatalf("current-year movie with digital out a month ago got %v, want stable", got)
	}
	// Without metadata the year fallback still applies.
	s = &Service{}
	if got := s.dynamicTTL("tmdb:movie:5", nil, now.Year(), "movie"); got != 12*time.Hour {
		t.Fatalf("fallback got %v, want 12h", got)
	}
}
