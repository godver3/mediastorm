package handlers

import (
	"context"
	"strconv"
	"testing"
	"time"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

type fakeTasteSignals map[string]metadatapkg.TasteSignals

func (f fakeTasteSignals) TasteSignals(_ context.Context, mediaType string, tmdbID int64) (metadatapkg.TasteSignals, error) {
	return f[tasteKey(mediaType, tmdbID)], nil
}

func tasteMovie(id int64, name string) models.Title {
	return models.Title{ID: "tmdb:movie:" + strconv.FormatInt(id, 10), Name: name, MediaType: "movie", TMDBID: id, Popularity: 10}
}

func TestCollectTasteEntriesWeighsSignals(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	tmdb := func(id string) map[string]string { return map[string]string{"tmdb": id} }
	history := []models.WatchHistoryItem{
		{MediaType: "movie", ItemID: "tmdb:movie:1", Name: "Watched Movie", Watched: true, WatchedAt: now.AddDate(0, 0, -1), ExternalIDs: tmdb("1")},
		{MediaType: "episode", SeriesID: "tmdb:tv:2", SeriesName: "Binged Show", Watched: true, WatchedAt: now.AddDate(0, 0, -2), ExternalIDs: tmdb("2")},
		{MediaType: "episode", SeriesID: "tmdb:tv:2", SeriesName: "Binged Show", Watched: true, WatchedAt: now.AddDate(0, 0, -3), ExternalIDs: tmdb("2")},
		{MediaType: "episode", SeriesID: "tmdb:tv:2", SeriesName: "Binged Show", Watched: true, WatchedAt: now.AddDate(0, 0, -4), ExternalIDs: tmdb("2")},
	}
	progress := []models.PlaybackProgress{
		{MediaType: "movie", ItemID: "tmdb:movie:3", MovieName: "Abandoned", PercentWatched: 15, UpdatedAt: now.AddDate(0, 0, -30), ExternalIDs: tmdb("3")},
		{MediaType: "movie", ItemID: "tmdb:movie:4", MovieName: "Hidden", PercentWatched: 10, HiddenFromContinueWatching: true, UpdatedAt: now.AddDate(0, 0, -2), ExternalIDs: tmdb("4")},
		{MediaType: "movie", ItemID: "tmdb:movie:5", MovieName: "Started Recently", PercentWatched: 15, UpdatedAt: now.AddDate(0, 0, -2), ExternalIDs: tmdb("5")},
		{MediaType: "movie", ItemID: "tmdb:movie:6", MovieName: "Halfway", PercentWatched: 55, UpdatedAt: now.AddDate(0, 0, -2), ExternalIDs: tmdb("6")},
	}
	watchlist := []models.WatchlistItem{{ID: "tmdb:movie:7", MediaType: "movie", Name: "Wanted", AddedAt: now, ExternalIDs: tmdb("7")}}

	entries := collectTasteEntries(history, progress, watchlist, now)
	byKey := map[string]tasteEntry{}
	for _, entry := range entries {
		byKey[entry.Key] = entry
	}
	if got := byKey["series:tmdb:2"]; got.Episodes != 3 || got.Weight <= byKey["movie:tmdb:1"].Weight {
		t.Fatalf("binged series should collapse to one heavier entry, got %+v vs movie %+v", got, byKey["movie:tmdb:1"])
	}
	if got := byKey["movie:tmdb:3"]; got.Source != "abandoned" || got.Weight >= 0 {
		t.Fatalf("stale low-progress movie should be a negative signal, got %+v", got)
	}
	if got := byKey["movie:tmdb:4"]; got.Source != "hidden" || got.Weight >= 0 {
		t.Fatalf("hidden start should be a negative signal, got %+v", got)
	}
	if _, ok := byKey["movie:tmdb:5"]; ok {
		t.Fatalf("a recent low-progress start is neither taste nor abandonment yet")
	}
	if got := byKey["movie:tmdb:6"]; got.Source != "progress" || got.Weight <= 0 {
		t.Fatalf("substantial progress should be positive, got %+v", got)
	}
	if got := byKey["movie:tmdb:7"]; got.Source != "watchlist" || got.Weight != tasteWatchlistWeight {
		t.Fatalf("watchlist should be weak positive intent, got %+v", got)
	}
}

func TestBuildTasteProfileAggregatesGenresAndPeople(t *testing.T) {
	ref := func(id int64, name string) metadatapkg.TasteRef { return metadatapkg.TasteRef{ID: id, Name: name} }
	signals := fakeTasteSignals{
		"movie:tmdb:1": {Genres: []metadatapkg.TasteRef{ref(878, "Science Fiction")}, Directors: []metadatapkg.TasteRef{ref(100, "Director A")}, Cast: []metadatapkg.TasteRef{ref(200, "Actor A")}},
		"movie:tmdb:2": {Genres: []metadatapkg.TasteRef{ref(878, "Science Fiction"), ref(18, "Drama")}, Directors: []metadatapkg.TasteRef{ref(100, "Director A")}, Cast: []metadatapkg.TasteRef{ref(200, "Actor A")}},
		"movie:tmdb:3": {Genres: []metadatapkg.TasteRef{ref(27, "Horror")}, Directors: []metadatapkg.TasteRef{ref(101, "Director B")}},
	}
	entries := []tasteEntry{
		{Key: "movie:tmdb:1", MediaType: "movie", TMDBID: 1, Weight: 1, Source: "watched"},
		{Key: "movie:tmdb:2", MediaType: "movie", TMDBID: 2, Weight: 1, Source: "watched"},
		{Key: "movie:tmdb:3", MediaType: "movie", TMDBID: 3, Weight: -0.8, Source: "abandoned"},
	}
	profile := buildTasteProfile(context.Background(), signals, entries)

	if top := profile.topGenres("movie", 1); len(top) != 1 || profile.GenreNames[top[0]] != "Science Fiction" {
		t.Fatalf("top genre = %v", top)
	}
	if got := profile.genreAffinity("movie", []int64{27}); got >= 0 {
		t.Fatalf("abandoned genre affinity should be negative, got %v", got)
	}
	if got := profile.genreAffinity("movie", []int64{878}); got != 1 {
		t.Fatalf("favourite genre affinity = %v, want 1", got)
	}
	directors := profile.topPeople(true, 3)
	if len(directors) != 1 || directors[0].Name != "Director A" {
		t.Fatalf("directors = %+v (negative titles and one-off credits must not count)", directors)
	}
	if actors := profile.topPeople(false, 3); len(actors) != 1 || actors[0].Name != "Actor A" {
		t.Fatalf("actors = %+v", actors)
	}
}

func TestNegativeCandidateKeysComeFromAbandonedTitles(t *testing.T) {
	profile := &tasteProfile{
		Entries: []tasteEntry{{Key: "movie:tmdb:3", Weight: -1}, {Key: "movie:tmdb:1", Weight: 1}},
		Signals: map[string]metadatapkg.TasteSignals{
			"movie:tmdb:3": {Recommendations: []metadatapkg.TasteCandidate{{Title: tasteMovie(30, "More Of The Abandoned")}}},
			"movie:tmdb:1": {Recommendations: []metadatapkg.TasteCandidate{{Title: tasteMovie(10, "Liked Neighbour")}}},
		},
	}
	keys := profile.negativeCandidateKeys()
	if !intersectsStringSet(titleExclusionKeys(tasteMovie(30, "More Of The Abandoned")), keys) {
		t.Fatalf("recommendations of an abandoned title should be penalised")
	}
	if intersectsStringSet(titleExclusionKeys(tasteMovie(10, "Liked Neighbour")), keys) {
		t.Fatalf("recommendations of a liked title must not be penalised")
	}
	var nilProfile *tasteProfile
	if len(nilProfile.negativeCandidateKeys()) != 0 || nilProfile.genreAffinity("movie", []int64{1}) != 0 {
		t.Fatalf("nil profile must be neutral")
	}
}
