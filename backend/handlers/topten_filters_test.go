package handlers

import (
	"path/filepath"
	"testing"

	"novastream/config"
	"novastream/models"
)

func topTenFixture() []models.TrendingItem {
	mk := func(name, mediaType, status, country, lang string) models.TrendingItem {
		return models.TrendingItem{Title: models.Title{
			Name: name, MediaType: mediaType, Status: status,
			CountryCode: country, OriginalLanguage: lang, Year: 2020,
		}}
	}
	return []models.TrendingItem{
		mk("US Home", "movie", models.MovieReleaseStatusReleased, "US", "en"),
		mk("US Cinema", "movie", models.MovieReleaseStatusTheatrical, "US", "en"),
		mk("US Upcoming", "movie", models.MovieReleaseStatusUpcoming, "US", "en"),
		mk("IN Home", "movie", models.MovieReleaseStatusReleased, "IN", "hi"),
		mk("JP Show", "series", models.SeriesReleaseStatusReleased, "JP", "ja"),
		mk("GB Show", "series", models.SeriesReleaseStatusReleased, "GB", "en"),
		mk("No Origin", "series", models.SeriesReleaseStatusReleased, "", ""),
	}
}

func names(items []models.TrendingItem) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Title.Name
	}
	return out
}

func TestFilterTopTenCandidates(t *testing.T) {
	includeAll := unreleasedVisibilityPolicy{IncludeMovies: true, IncludeShows: true}
	hideMovies := unreleasedVisibilityPolicy{IncludeMovies: false, IncludeShows: true}
	tests := []struct {
		name   string
		shelf  config.ShelfConfig
		policy unreleasedVisibilityPolicy
		want   []string
	}{
		{"default keeps home releases only", config.ShelfConfig{}, includeAll,
			[]string{"US Home", "IN Home", "JP Show", "GB Show", "No Origin"}},
		{"theatrical counts as released", config.ShelfConfig{MovieReleaseFilter: "theatrical"}, includeAll,
			[]string{"US Home", "US Cinema", "IN Home", "JP Show", "GB Show", "No Origin"}},
		{"theatrical survives hidden-unreleased toggle", config.ShelfConfig{MovieReleaseFilter: "theatrical"}, hideMovies,
			[]string{"US Home", "US Cinema", "IN Home", "JP Show", "GB Show", "No Origin"}},
		{"any follows the toggle", config.ShelfConfig{MovieReleaseFilter: "any"}, includeAll,
			[]string{"US Home", "US Cinema", "US Upcoming", "IN Home", "JP Show", "GB Show", "No Origin"}},
		{"any narrowed by the toggle", config.ShelfConfig{MovieReleaseFilter: "any"}, hideMovies,
			[]string{"US Home", "IN Home", "JP Show", "GB Show", "No Origin"}},
		{"include countries", config.ShelfConfig{OriginCountries: []string{"us", "GB"}}, includeAll,
			[]string{"US Home", "GB Show"}},
		{"exclude countries keeps unknown origin", config.ShelfConfig{OriginCountries: []string{"US"}, OriginCountryMode: "exclude"}, includeAll,
			[]string{"IN Home", "JP Show", "GB Show", "No Origin"}},
		{"include languages", config.ShelfConfig{OriginalLanguages: []string{"en"}}, includeAll,
			[]string{"US Home", "GB Show"}},
		{"exclude languages", config.ShelfConfig{OriginalLanguages: []string{"hi", "ja"}, OriginalLanguageMode: "exclude"}, includeAll,
			[]string{"US Home", "GB Show", "No Origin"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := names(filterTopTenCandidates(topTenFixture(), tt.shelf, tt.policy))
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

type fakeUserSettings struct{ settings *models.UserSettings }

func (f fakeUserSettings) Get(string) (*models.UserSettings, error) { return f.settings, nil }

func TestTopTenShelfConfigInheritsGlobalFilters(t *testing.T) {
	cfg := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	global := config.DefaultSettings()
	for i := range global.HomeShelves.Shelves {
		if global.HomeShelves.Shelves[i].ID == "top-ten" {
			global.HomeShelves.Shelves[i].OriginalLanguages = []string{"en"}
			global.HomeShelves.Shelves[i].MovieReleaseFilter = "theatrical"
		}
	}
	if err := cfg.Save(global); err != nil {
		t.Fatalf("save: %v", err)
	}

	// A plain profile copy of the shelf inherits every global filter.
	plain := &models.UserSettings{}
	plain.HomeShelves.Shelves = []models.ShelfConfig{{ID: "top-ten", Name: "Top 10 Today", Enabled: true}}
	got := topTenShelfConfig(cfg, fakeUserSettings{plain}, "user-1")
	if len(got.OriginalLanguages) != 1 || got.OriginalLanguages[0] != "en" || got.MovieReleaseFilter != "theatrical" {
		t.Fatalf("plain profile shelf did not inherit global filters: %#v", got)
	}

	// Fields the profile sets override the global ones.
	custom := &models.UserSettings{}
	custom.HomeShelves.Shelves = []models.ShelfConfig{{ID: "top-ten", OriginCountries: []string{"JP"}, OriginalLanguages: []string{"ja"}}}
	got = topTenShelfConfig(cfg, fakeUserSettings{custom}, "user-1")
	if got.OriginCountries[0] != "JP" || got.OriginalLanguages[0] != "ja" || got.MovieReleaseFilter != "theatrical" {
		t.Fatalf("profile overrides not applied: %#v", got)
	}
}
