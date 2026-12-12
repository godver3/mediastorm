package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"novastream/config"
	"novastream/models"
)

type collisionMetadata struct {
	results []models.SearchResult
	err     error
	calls   atomic.Int32
}

func (m *collisionMetadata) Search(_ context.Context, _ string, _ string) ([]models.SearchResult, error) {
	m.calls.Add(1)
	return m.results, m.err
}

func seriesResult(name, original string, year int) models.SearchResult {
	return models.SearchResult{Title: models.Title{Name: name, OriginalName: original, Year: year, MediaType: "series"}}
}

// A 2026 series named like a 1995 one: the older series' releases carry no
// year and must not outrank the ones naming 2026, though their quality is
// higher. Without a namesake the quality order stays.
func TestSharedSeriesNamePrefersReleasesNamingTheYear(t *testing.T) {
	titles := []string{
		"Stolz.und.Vorurteil.S01E02.German.DL.2160p.BluRay.x265-OLD",
		"Stolz.und.Vorurteil.2026.S01E02.German.DL.1080p.WEB.h264-NEW",
	}
	for _, tc := range []struct {
		name     string
		metadata []models.SearchResult
		first    string
	}{
		{"namesake", []models.SearchResult{
			seriesResult("Stolz und Vorurteil", "Pride and Prejudice", 2026),
			seriesResult("Stolz und Vorurteil", "Pride and Prejudice", 1995),
		}, titles[1]},
		{"namesake by original title", []models.SearchResult{
			seriesResult("Stolz und Vorurteil", "Pride and Prejudice", 2026),
			seriesResult("Pride & Prejudice – Die BBC-Serie", "Stolz und Vorurteil", 1995),
		}, titles[1]},
		{"unique name", []models.SearchResult{
			seriesResult("Stolz und Vorurteil", "Pride and Prejudice", 2026),
			seriesResult("Stolz und Vorurteil und Zombies", "", 2016),
		}, titles[0]},
		{"namesake within the year tolerance is the same series", []models.SearchResult{
			seriesResult("Stolz und Vorurteil", "", 2025),
		}, titles[0]},
	} {
		// The split (prequeue) search filters each source itself; the manual
		// search leaves debrid results to the debrid service's own filter.
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
			settings := config.DefaultSettings()
			settings.Streaming.ServiceMode = config.StreamingServiceModeDebrid
			settings.Display.BypassFilteringForAIOStreamsOnly = false
			settings.Ranking.Criteria = []config.RankingCriterion{{ID: config.RankingResolution, Enabled: true}}
			if err := cfg.Save(settings); err != nil {
				t.Fatal(err)
			}
			var raw []models.NZBResult
			for _, title := range titles {
				raw = append(raw, models.NZBResult{Title: title, ServiceType: models.ServiceTypeDebrid})
			}
			svc := NewService(cfg, &collisionMetadata{results: tc.metadata}, stubDebridSearchService{results: raw})
			opts := SearchOptions{Query: "Stolz und Vorurteil S01E02", MediaType: "series", Year: 2026, EpisodeAirYear: 2026}
			u, d := svc.SearchWithScoringSplit(t.Context(), opts)
			debridResult := <-d
			for range u {
			}
			if debridResult.Err != nil {
				t.Fatal(debridResult.Err)
			}
			results := debridResult.Scored
			if len(results) != len(titles) {
				t.Fatalf("got %d results, want %d", len(results), len(titles))
			}
			if results[0].Title != tc.first {
				t.Fatalf("first = %s, want %s", results[0].Title, tc.first)
			}
		})
	}
}

func TestSharedNameMarksEveryValidYear(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Show.S02E01.2160p"},
		{Title: "Show.2026.S02E01.1080p", Attributes: map[string]string{"episodeReleaseYear": "2026", "episodeYearMatch": "true"}},
		{Title: "Show.2027.S02E01.720p", Attributes: map[string]string{"episodeReleaseYear": "2027", "episodeAirYearMatch": "true"}},
	}
	applyEpisodeYearPriorityFor(results, 2026, 2027, true)
	if results[0].Attributes["episodeYearPriority"] == "true" {
		t.Fatal("a release without a year got priority")
	}
	for _, r := range results[1:] {
		if r.Attributes["episodeYearPriority"] != "true" {
			t.Errorf("%s: no priority", r.Title)
		}
	}
	applyEpisodeYearPriorityFor(results, 2026, 2027, false)
	for _, r := range results {
		if r.Attributes["episodeYearPriority"] == "true" {
			t.Errorf("%s: priority without a namesake or conflict", r.Title)
		}
	}
}

func TestSeriesNameCheckIsCachedAndSkipped(t *testing.T) {
	meta := &collisionMetadata{results: []models.SearchResult{seriesResult("Shogun", "", 1980)}}
	svc := &Service{metadata: meta}
	ctx := t.Context()

	if opts := svc.withSeriesNameCheck(ctx, SearchOptions{Query: "Shogun", MediaType: "movie", Year: 2024}); opts.seriesNameShared != nil {
		t.Fatal("movies are not checked")
	}
	if opts := svc.withSeriesNameCheck(ctx, SearchOptions{Query: "Shogun S01E01", MediaType: "series"}); opts.seriesNameShared != nil {
		t.Fatal("a series without a year is not checked")
	}
	opts := svc.withSeriesNameCheck(ctx, SearchOptions{Query: "Shogun S01E01", MediaType: "series", Year: 2024})
	if !opts.nameShared() {
		t.Fatal("Shogun (2024) shares its name with Shogun (1980)")
	}
	if again := svc.withSeriesNameCheck(ctx, opts); !again.nameShared() || meta.calls.Load() != 1 {
		t.Fatalf("an existing check must be kept, calls=%d", meta.calls.Load())
	}
	if other := svc.withSeriesNameCheck(ctx, SearchOptions{Query: "Shogun S01E02", MediaType: "series", Year: 2024}); !other.nameShared() || meta.calls.Load() != 1 {
		t.Fatalf("the answer must be cached per name and year, calls=%d", meta.calls.Load())
	}
}

func TestSeriesNameCheckFailureIsNeutralAndNotCached(t *testing.T) {
	meta := &collisionMetadata{err: errors.New("tmdb down")}
	svc := &Service{metadata: meta}
	opts := SearchOptions{Query: "Shogun S01E01", MediaType: "series", Year: 2024}
	if svc.withSeriesNameCheck(t.Context(), opts).nameShared() {
		t.Fatal("a failed lookup must stay neutral")
	}
	svc.withSeriesNameCheck(t.Context(), opts).nameShared()
	if meta.calls.Load() != 2 {
		t.Fatalf("a failed lookup must not be cached, calls=%d", meta.calls.Load())
	}
}

func TestCollisionName(t *testing.T) {
	for a, b := range map[string]string{
		"Stolz und Vorurteil":  "Stolz.und.Vorurteil",
		"Shōgun":               "Shogun",
		"Pride & Prejudice":    "pride prejudice",
		"Doctor Who":           "DOCTOR-WHO",
		"Les Misérables":       "Les Miserables",
		"Battlestar Galactica": "battlestar galactica",
	} {
		if collisionName(a) != collisionName(b) {
			t.Errorf("%q and %q differ: %q vs %q", a, b, collisionName(a), collisionName(b))
		}
	}
	if collisionName("Stolz und Vorurteil") == collisionName("Stolz und Vorurteil und Zombies") {
		t.Error("a longer title is another title")
	}
}
