package handlers

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

func TestBuildForYouShelvesNamesRowsFromTaste(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	profile := &tasteProfile{
		Entries: []tasteEntry{
			{Key: "series:tmdb:2", MediaType: "series", TMDBID: 2, Title: "Severance", Weight: 2, Source: "watched", Activity: now.AddDate(0, 0, -1)},
			{Key: "movie:tmdb:1", MediaType: "movie", TMDBID: 1, Title: "Arrival", Weight: 1, Source: "watched", Activity: now.AddDate(0, 0, -3)},
			{Key: "movie:tmdb:9", MediaType: "movie", TMDBID: 9, Title: "Old Favourite", Weight: 1, Source: "watched", Activity: now.AddDate(0, -6, 0)},
			{Key: "movie:tmdb:3", MediaType: "movie", TMDBID: 3, Title: "Abandoned", Weight: -1, Source: "abandoned", Activity: now},
			{Key: "movie:tmdb:4", MediaType: "movie", TMDBID: 4, Title: "Wanted", Weight: 0.4, Source: "watchlist", Activity: now},
		},
		Genres:     map[string]float64{"movie:878": 3, "series:18": 2},
		GenreNames: map[string]string{"movie:878": "Science Fiction", "series:18": "Drama"},
		People: map[int64]*tastePerson{
			100: {ID: 100, Name: "Denis Villeneuve", Director: true, Weight: 2, Titles: 2},
			200: {ID: 200, Name: "Amy Adams", Weight: 1.5, Titles: 2},
			201: {ID: 201, Name: "One-Off", Weight: 9, Titles: 1},
		},
	}
	rows := buildForYouShelves("user", profile, now, false)
	names := map[string]models.ShelfConfig{}
	for _, row := range rows {
		names[row.Name] = row
		if !IsForYouShelfID(row.ID) || row.Type != "tmdb" || row.TMDBSourceType != forYouSourceType || !row.Enabled {
			t.Fatalf("row %+v is not a for-you tmdb shelf", row)
		}
		if _, err := parseForYouSourceID(row.TMDBSourceID); err != nil {
			t.Fatalf("row %q source: %v", row.Name, err)
		}
	}
	for _, want := range []string{
		"Because You Watched Severance",
		"Because You Watched Arrival",
		"Hidden Gems: Science Fiction Movies",
		"Hidden Gems: Drama Shows",
		"More from Denis Villeneuve",
		"More with Amy Adams",
	} {
		if _, ok := names[want]; !ok {
			t.Errorf("missing row %q in %v", want, rowNames(rows))
		}
	}
	for _, unwanted := range []string{"Because You Watched Old Favourite", "Because You Watched Abandoned", "Because You Watched Wanted", "More with One-Off"} {
		if _, ok := names[unwanted]; ok {
			t.Errorf("unexpected row %q", unwanted)
		}
	}
	if got := names["Because You Watched Severance"]; got.TMDBSourceID != "byw:series:2" || got.TMDBMediaType != "tv" {
		t.Errorf("severance row = %+v", got)
	}
	if again := buildForYouShelves("user", profile, now, false); strings.Join(rowNames(again), "|") != strings.Join(rowNames(rows), "|") {
		t.Errorf("rows must be stable within a day")
	}
}

func rowNames(rows []models.ShelfConfig) []string {
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}
	return names
}

func TestInsertForYouShelvesAfterMyRecommended(t *testing.T) {
	shelves := []models.ShelfConfig{
		{ID: "continue-watching", Order: 0},
		{ID: "my-recommended", Order: 1},
		{ID: "trending-movies", Order: 2},
		{ID: ForYouShelfIDPrefix + "stale", Order: 3},
	}
	rows := []models.ShelfConfig{{ID: ForYouShelfIDPrefix + "byw-1"}, {ID: ForYouShelfIDPrefix + "gems-movie"}}
	got := insertForYouShelves(StripForYouShelves(shelves), rows)
	want := []string{"continue-watching", "my-recommended", "for-you-byw-1", "for-you-gems-movie", "trending-movies"}
	if len(got) != len(want) {
		t.Fatalf("got %d shelves: %+v", len(got), got)
	}
	for i, shelf := range got {
		if shelf.ID != want[i] || shelf.Order != i {
			t.Fatalf("shelf %d = %s order %d, want %s order %d", i, shelf.ID, shelf.Order, want[i], i)
		}
	}
	if shelves[2].Order != 2 {
		t.Fatalf("input shelves must not be mutated")
	}
}

func TestParseForYouSourceID(t *testing.T) {
	cases := map[string]forYouRequest{
		"byw:movie:603":  {Kind: "byw", MediaType: "movie", ID: 603},
		"gems:series:18": {Kind: "gems", MediaType: "series", ID: 18},
		"director:525":   {Kind: "director", ID: 525},
		"cast:1892":      {Kind: "cast", ID: 1892},
	}
	for raw, want := range cases {
		got, err := parseForYouSourceID(raw)
		if err != nil || got != want {
			t.Errorf("parse %q = %+v, %v; want %+v", raw, got, err, want)
		}
	}
	for _, bad := range []string{"", "byw:movie", "byw:movie:x", "gems:book:1", "director:0", "nope:1"} {
		if _, err := parseForYouSourceID(bad); err == nil {
			t.Errorf("parse %q should fail", bad)
		}
	}
}

func TestBecauseYouWatchedRanksRecommendationsAndTaste(t *testing.T) {
	profile := &tasteProfile{
		Genres:   map[string]float64{"movie:878": 2, "movie:27": -2},
		maxGenre: 2,
		Signals: map[string]metadatapkg.TasteSignals{
			"movie:tmdb:1": {Recommendations: []metadatapkg.TasteCandidate{
				{Title: tasteMovie(20, "Horror Neighbour"), GenreIDs: []int64{27}},
				{Title: tasteMovie(21, "SciFi Neighbour"), GenreIDs: []int64{878}},
			}},
		},
	}
	h := &MetadataHandler{}
	items := h.becauseYouWatchedItems(t.Context(), &fakeMetadataService{}, forYouRequest{Kind: "byw", MediaType: "movie", ID: 1}, profile)
	if len(items) < 2 || items[0].Title.Name != "SciFi Neighbour" {
		t.Fatalf("taste should lift the liked genre above the disliked one: %v", items)
	}
}

func TestGemsKeepWatchedLanguages(t *testing.T) {
	profile := &tasteProfile{
		Entries: []tasteEntry{
			{Key: "movie:tmdb:1", Weight: 9},
			{Key: "movie:tmdb:2", Weight: 1.5},
			{Key: "movie:tmdb:3", Weight: 0.4},
			{Key: "movie:tmdb:4", Weight: -5},
		},
		Signals: map[string]metadatapkg.TasteSignals{
			"movie:tmdb:1": {Language: "en"},
			"movie:tmdb:2": {Language: "ja"},
			"movie:tmdb:3": {Language: "es"},
			"movie:tmdb:4": {Language: "fr"},
		},
	}
	languages := profile.watchedLanguages(forYouLanguageMinShare)
	if !languages["en"] || !languages["ja"] || languages["es"] || languages["fr"] {
		t.Fatalf("languages = %v, want en and ja only", languages)
	}
	items := []models.TrendingItem{{Title: models.Title{Name: "A", Language: "en"}}, {Title: models.Title{Name: "B", Language: "es"}}, {Title: models.Title{Name: "C", Language: "JA"}}}
	if got := filterByLanguages(items, languages); len(got) != 2 || got[0].Title.Name != "A" || got[1].Title.Name != "C" {
		t.Fatalf("filtered = %v", got)
	}
	if got := filterByLanguages(items, nil); len(got) != 3 {
		t.Fatalf("no language signal must keep everything")
	}
}

func TestTasteRowsRotateWithStreaming(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	profile := &tasteProfile{
		Genres:     map[string]float64{"movie:878": 3, "series:18": 2},
		GenreNames: map[string]string{"movie:878": "Science Fiction", "series:18": "Drama"},
		People: map[int64]*tastePerson{
			100: {ID: 100, Name: "Director", Director: true, Weight: 2, Titles: 2},
			200: {ID: 200, Name: "Actor", Weight: 1, Titles: 2},
		},
	}
	seenStreaming := false
	for day := 0; day < 14; day++ {
		rows := buildForYouShelves("user", profile, now.AddDate(0, 0, day), true)
		if len(rows) != forYouTasteRows {
			t.Fatalf("day %d: %d taste rows, want %d", day, len(rows), forYouTasteRows)
		}
		for _, row := range rows {
			if row.Name == "Popular on Streaming" {
				seenStreaming = true
				if row.TMDBSourceID != forYouStreamingSourceID {
					t.Fatalf("streaming row source = %q", row.TMDBSourceID)
				}
			}
		}
	}
	if !seenStreaming {
		t.Fatalf("Popular on Streaming never rotated in over two weeks")
	}
	if req, err := parseForYouSourceID(forYouStreamingSourceID); err != nil || req.Kind != "streaming" {
		t.Fatalf("parse streaming = %+v, %v", req, err)
	}
}

func TestRankStreamingChartsLeadsWithChartRank(t *testing.T) {
	show := func(id int64, name string, genres ...string) models.TrendingItem {
		return models.TrendingItem{Title: models.Title{ID: "tmdb:tv:" + strconv.FormatInt(id, 10), Name: name, MediaType: "series", TMDBID: id, Genres: genres}}
	}
	profile := &tasteProfile{
		Genres:     map[string]float64{"series:18": 2, "series:35": 0.5, "series:99": -2},
		GenreNames: map[string]string{"series:18": "Drama", "series:35": "Comedy", "series:99": "Documentary"},
		maxGenre:   2,
	}
	tenChart := func(names ...models.TrendingItem) []models.TrendingItem {
		for len(names) < 10 {
			names = append(names, show(int64(900+len(names)), "Filler "+strconv.Itoa(len(names))))
		}
		return names
	}
	lists := [][]models.TrendingItem{
		tenChart(show(1, "Comedy Number One", "Comedy"), show(2, "Drama Second", "Drama"), show(3, "Doc Third", "Documentary"),
			show(4, "Neutral Fourth"), show(5, "Mid Drama", "Drama")),
		tenChart(show(10, "Other Service Number One"), show(11, "B"), show(12, "C"), show(13, "D"), show(5, "Mid Drama", "Drama")),
	}
	got := rankStreamingCharts(lists, profile)
	position := map[string]int{}
	for i, item := range got {
		position[item.Title.Name] = i
	}
	if position["Drama Second"] != 0 {
		t.Fatalf("taste may lift a title one chart place: %v", rowTitles(got))
	}
	if position["Comedy Number One"] > 2 || position["Other Service Number One"] > 2 {
		t.Fatalf("each service's #1 must stay at the front: %v", rowTitles(got))
	}
	if position["Mid Drama"] < position["Neutral Fourth"]-2 {
		t.Fatalf("a mid-chart title must not jump far ahead on taste and a second chart: %v", rowTitles(got))
	}
	deep := append(tenChart(), show(50, "Eleventh Row"))
	if got := rankStreamingCharts([][]models.TrendingItem{deep}, nil); len(got) != forYouStreamingChartDepth {
		t.Fatalf("rows past the chart depth must be ignored: %v", rowTitles(got))
	}
	if _, ok := position["Doc Third"]; ok {
		t.Fatalf("rejected genres are dropped: %v", rowTitles(got))
	}
}

func rowTitles(items []models.TrendingItem) []string {
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Title.Name)
	}
	return names
}
