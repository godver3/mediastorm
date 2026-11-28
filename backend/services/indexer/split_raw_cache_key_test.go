package indexer

import (
	"testing"

	"novastream/config"
	"novastream/models"
)

func TestSplitRawCacheKeyIgnoresFilterAndRanking(t *testing.T) {
	svc := &Service{}
	settings := config.DefaultSettings()
	opts := SearchOptions{Query: "Sense and Sensibility", MediaType: "movie", Year: 2026, UserID: "kids"}
	cap4k := "1080p"
	strict := models.FilterSettings{MaxResolution: &cap4k, FilterOutTerms: []string{"cam"}}
	ranking := []config.RankingCriterion{{}}

	loose := svc.splitRawCacheKey(opts, settings, nil, models.FilterSettings{}, effectiveFilterBundle{}, models.AnimeFilteringSettings{}, effectiveOverrides{}, nil, effectiveRankingBundle{})
	tight := svc.splitRawCacheKey(opts, settings, nil, strict, effectiveFilterBundle{Default: strict, Usenet: strict}, models.AnimeFilteringSettings{}, effectiveOverrides{}, ranking, effectiveRankingBundle{})
	if loose == "" || loose != tight {
		t.Fatalf("clients with different filters should share the unfiltered raw key: %q vs %q", loose, tight)
	}

	full := svc.searchCacheKey("raw", opts, settings, nil, models.FilterSettings{}, effectiveFilterBundle{}, models.AnimeFilteringSettings{}, effectiveOverrides{}, nil, effectiveRankingBundle{})
	if full == loose {
		t.Fatal("split key must not collide with searchRawResults' filtered raw key")
	}

	other := opts
	other.Query = "Street Fighter"
	if svc.splitRawCacheKey(other, settings, nil, models.FilterSettings{}, effectiveFilterBundle{}, models.AnimeFilteringSettings{}, effectiveOverrides{}, nil, effectiveRankingBundle{}) == loose {
		t.Fatal("different queries must not share a key")
	}
}

func TestSplitRawCacheKeyDailyKeepsFilters(t *testing.T) {
	svc := &Service{}
	settings := config.DefaultSettings()
	opts := SearchOptions{Query: "Late Show", MediaType: "series", IsDaily: true, TargetAirDate: "2026-11-27", UserID: "kids"}
	cap := "1080p"
	strict := models.FilterSettings{MaxResolution: &cap}

	loose := svc.splitRawCacheKey(opts, settings, nil, models.FilterSettings{}, effectiveFilterBundle{}, models.AnimeFilteringSettings{}, effectiveOverrides{}, nil, effectiveRankingBundle{})
	tight := svc.splitRawCacheKey(opts, settings, nil, strict, effectiveFilterBundle{Default: strict, Usenet: strict}, models.AnimeFilteringSettings{}, effectiveOverrides{}, nil, effectiveRankingBundle{})
	if loose == tight {
		t.Fatal("daily searches filter while fetching, so their key must include filters")
	}
}
