package filter

import (
	"strings"
	"testing"

	"novastream/models"
)

func TestResults_MovieFiltering(t *testing.T) {
	results := []models.NZBResult{
		{Title: "The.Matrix.1999.1080p.BluRay.x264-SPARKS"},        // Should match
		{Title: "The.Matrix.Reloaded.2003.1080p.BluRay.x264"},      // Wrong year, should be filtered
		{Title: "Inception.2010.1080p.BluRay.x264"},                // Wrong title, should be filtered
		{Title: "The.Matrix.1999.720p.WEB-DL.x264"},                // Should match
		{Title: "The.Matrix.2000.1080p.BluRay.x264"},               // Year within ±1, should match
		{Title: "The.Matrix.Resurrections.2021.1080p.BluRay.x264"}, // Wrong movie, should be filtered
	}

	opts := Options{
		ExpectedTitle: "The Matrix",
		ExpectedYear:  1999,
		IsMovie:       true,
	}

	filtered := Results(results, opts)

	// Should keep results at indices 0, 3, 4 (The Matrix 1999, 1999, 2000)
	expectedCount := 3
	if len(filtered) != expectedCount {
		t.Errorf("Expected %d results, got %d", expectedCount, len(filtered))
		for i, r := range filtered {
			t.Logf("  Result[%d]: %s", i, r.Title)
		}
	}

	// Verify we got the right ones
	expectedTitles := map[string]bool{
		"The.Matrix.1999.1080p.BluRay.x264-SPARKS": true,
		"The.Matrix.1999.720p.WEB-DL.x264":         true,
		"The.Matrix.2000.1080p.BluRay.x264":        true,
	}

	for _, r := range filtered {
		if !expectedTitles[r.Title] {
			t.Errorf("Unexpected result in filtered list: %s", r.Title)
		}
	}
}

func TestResults_TVShowFiltering(t *testing.T) {
	results := []models.NZBResult{
		{Title: "The.Simpsons.S01E01.1080p.BluRay.x265"},     // Should match
		{Title: "The.Simpsons.S01E02.720p.WEB-DL.x264"},      // Should match
		{Title: "Family.Guy.S01E01.1080p.BluRay.x264"},       // Wrong show, should be filtered
		{Title: "The.Simpsons.Movie.2007.1080p.BluRay.x264"}, // Will be filtered (title not similar enough - 66%)
	}

	opts := Options{
		ExpectedTitle: "The Simpsons",
		ExpectedYear:  0, // Year doesn't matter for TV shows
		IsMovie:       false,
	}

	filtered := Results(results, opts)

	// Should keep results at indices 0, 1 (The Simpsons episodes only)
	// Note: "The Simpsons Movie" is only 66.67% similar, below the 90% threshold
	expectedCount := 2
	if len(filtered) != expectedCount {
		t.Errorf("Expected %d results, got %d", expectedCount, len(filtered))
		for i, r := range filtered {
			t.Logf("  Result[%d]: %s", i, r.Title)
		}
	}
}

func TestResults_TVShowFiltering_UnescapesHTMLEntities(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Your.Friends.&amp;.Neighbors.S02E09.Propaganda.from.the.Cowardly.2160p.ATVP.WEB-DL.DD+5.1.Atmos.H.265-playWEB"},
	}

	opts := Options{
		ExpectedTitle: "Your Friends & Neighbors",
		ExpectedYear:  2025,
		IsMovie:       false,
		TargetSeason:  2,
		TargetEpisode: 9,
	}

	filtered := Results(results, opts)
	if len(filtered) != 1 {
		t.Fatalf("expected HTML-escaped ampersand title to pass, got %d results", len(filtered))
	}
}

func TestResults_TVSpecialEpisodeFiltering(t *testing.T) {
	results := []models.NZBResult{
		{Title: "The.Bear.S00E01.Gary.2160p.DSNP.WEB-DL.H.265-FLUX"}, // Target special
		{Title: "The.Bear.S01E01.System.2160p.DSNP.WEB-DL.H.265-FLUX"},
		{Title: "Little.Bear.S00E01.The.Little.Bear.Movie.480p.WEB-DL"},
	}

	opts := Options{
		ExpectedTitle: "The Bear",
		IsMovie:       false,
		TargetSeason:  0,
		TargetEpisode: 1,
	}

	filtered := Results(results, opts)
	if len(filtered) != 1 {
		t.Fatalf("expected only the matching special to pass, got %d", len(filtered))
	}
	if filtered[0].Title != results[0].Title {
		t.Fatalf("filtered title = %q, want %q", filtered[0].Title, results[0].Title)
	}
}

func TestResults_NoFiltering(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Some.Random.Release.1080p.BluRay.x264"},
		{Title: "Another.Release.720p.WEB-DL.x264"},
	}

	opts := Options{
		ExpectedTitle: "",
		ExpectedYear:  0,
		IsMovie:       true,
	}

	// With no expected title, all results should be kept (parse errors)
	filtered := Results(results, opts)

	if len(filtered) != len(results) {
		t.Errorf("Expected all %d results to be kept, got %d", len(results), len(filtered))
	}
}

func TestResults_RequiredTermsAny(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Test.Movie.2024.1080p.Multi"},
		{Title: "Test.Movie.2024.1080p.French"},
		{Title: "Test.Movie.2024.1080p.English"},
	}

	opts := Options{
		ExpectedTitle: "Test Movie",
		ExpectedYear:  2024,
		IsMovie:       true,
		RequiredTerms: []string{"Multi", "French"},
	}

	filtered := Results(results, opts)
	if len(filtered) != 2 {
		t.Fatalf("expected 2 results after required-term filtering, got %d", len(filtered))
	}

	gotTitles := map[string]bool{}
	for _, r := range filtered {
		gotTitles[r.Title] = true
	}
	if !gotTitles["Test.Movie.2024.1080p.Multi"] || !gotTitles["Test.Movie.2024.1080p.French"] {
		t.Fatalf("unexpected required-term matches: %+v", filtered)
	}
}

func TestResults_RequiredTermsRegex(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Test.Movie.2024.1080p.MULTi"},
		{Title: "Test.Movie.2024.1080p.VOSTFR"},
		{Title: "Test.Movie.2024.1080p.English"},
	}

	opts := Options{
		ExpectedTitle: "Test Movie",
		ExpectedYear:  2024,
		IsMovie:       true,
		RequiredTerms: []string{`/\b(?:Multi|VOSTFR)\b/`},
	}

	filtered := Results(results, opts)
	if len(filtered) != 2 {
		t.Fatalf("expected 2 regex-required matches, got %d", len(filtered))
	}
}

func TestResults_AlternateTitles(t *testing.T) {
	results := []models.NZBResult{
		{Title: "La.Casa.de.Papel.S01E01.1080p.NF.WEB-DL.x265"},
		{Title: "Random.Show.S01E01.1080p"},
	}

	opts := Options{
		ExpectedTitle:   "Money Heist",
		ExpectedYear:    0,
		IsMovie:         false,
		AlternateTitles: []string{"La Casa de Papel"},
	}

	filtered := Results(results, opts)
	if len(filtered) != 1 {
		t.Fatalf("expected 1 result to match alternate title, got %d", len(filtered))
	}
	if filtered[0].Title != results[0].Title {
		t.Fatalf("expected alternate title match for %q", results[0].Title)
	}
}

func TestResults_JapaneseRomanization(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Ikusagami.S01E01.1080p.WEB-DL"},
		{Title: "Completely.Different.S01E01"},
	}

	opts := Options{
		ExpectedTitle:   "الساموراي الصامد الأخير",
		AlternateTitles: []string{"イクサガミ"},
	}

	filtered := Results(results, opts)
	if len(filtered) != 1 {
		t.Fatalf("expected romanized alternate to match, got %d results", len(filtered))
	}
	if filtered[0].Title != results[0].Title {
		t.Fatalf("expected Ikusagami release to survive filtering")
	}
}

func TestResults_MediaTypeFiltering(t *testing.T) {
	// Test that TV show results are filtered out when searching for movies
	t.Run("movie search rejects TV patterns", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Trigger.Point.2022.1080p.BluRay.x264"},             // Movie pattern - should match
			{Title: "Trigger.Point.S01E01.1080p.WEB-DL.x264"},           // TV pattern - should be filtered
			{Title: "Trigger.Point.S03E01.Episode.1.1080p.AMZN.WEB-DL"}, // TV pattern - should be filtered
		}

		opts := Options{
			ExpectedTitle: "Trigger Point",
			ExpectedYear:  2022,
			IsMovie:       true,
		}

		filtered := Results(results, opts)

		if len(filtered) != 1 {
			t.Errorf("Expected 1 result (movie only), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		if len(filtered) > 0 && filtered[0].Title != "Trigger.Point.2022.1080p.BluRay.x264" {
			t.Errorf("Expected movie result, got: %s", filtered[0].Title)
		}
	})

	t.Run("movie search accepts nikt0 release group", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Batman Death in the Family 2020 1080p BluRay x264-nikt0"},
		}

		filtered := Results(results, Options{
			ExpectedTitle: "Batman: Death in the Family",
			ExpectedYear:  2020,
			IsMovie:       true,
		})

		if len(filtered) != 1 {
			t.Fatalf("expected nikt0 movie release to pass, got %d results", len(filtered))
		}
	})

	// Test that movie results are filtered out when searching for TV shows
	t.Run("TV search rejects movie patterns", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Trigger.Point.S01E01.1080p.WEB-DL.x264"}, // TV pattern - should match
			{Title: "Trigger.Point.S02E05.720p.HDTV.x264"},    // TV pattern - should match
			{Title: "Trigger.Point.2022.1080p.BluRay.x264"},   // Movie pattern - should be filtered
		}

		opts := Options{
			ExpectedTitle: "Trigger Point",
			ExpectedYear:  0,
			IsMovie:       false,
		}

		filtered := Results(results, opts)

		if len(filtered) != 2 {
			t.Errorf("Expected 2 results (TV episodes only), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		// Verify movie pattern was filtered out
		for _, r := range filtered {
			if r.Title == "Trigger.Point.2022.1080p.BluRay.x264" {
				t.Error("Movie result should have been filtered from TV show search")
			}
		}
	})
}

func TestShouldFilter(t *testing.T) {
	tests := []struct {
		title    string
		expected bool
	}{
		{"The Matrix", true},
		{"", false},
		{"  ", false},
		{"The Simpsons S01E01", true},
	}

	for _, tt := range tests {
		result := ShouldFilter(tt.title)
		if result != tt.expected {
			t.Errorf("ShouldFilter(%q) = %v, want %v", tt.title, result, tt.expected)
		}
	}
}

func TestResults_PackSizeCalculation(t *testing.T) {
	// Test that complete packs are not rejected based on full pack size
	// when per-episode size is within limit
	t.Run("complete pack with 4 seasons passes size limit", func(t *testing.T) {
		// ReBoot: 4 seasons × ~13 eps = 52 eps, 26 GB pack = ~0.5 GB/ep
		results := []models.NZBResult{
			{
				Title:     "ReBoot.1994.COMPLETE.1080p.WEBRip.x264-[TroubleGod]",
				SizeBytes: 26 * 1024 * 1024 * 1024, // 26 GB
			},
		}

		opts := Options{
			ExpectedTitle:    "ReBoot",
			ExpectedYear:     1994,
			IsMovie:          false,
			MaxSizeEpisodeGB: 10.0, // 10 GB per episode limit
		}

		filtered := Results(results, opts)

		// Should pass: 26 GB / (4 seasons × 13 eps) = ~0.5 GB per episode
		if len(filtered) != 1 {
			t.Errorf("Expected complete pack to pass size filter (per-ep size < limit), got %d results", len(filtered))
		}
	})

	t.Run("season pack with 1 season passes size limit", func(t *testing.T) {
		// Breaking Bad S01: 1 season × ~13 eps = 13 eps, 13 GB pack = 1 GB/ep
		results := []models.NZBResult{
			{
				Title:     "Breaking.Bad.S01.1080p.BluRay.x265",
				SizeBytes: 13 * 1024 * 1024 * 1024, // 13 GB
			},
		}

		opts := Options{
			ExpectedTitle:    "Breaking Bad",
			ExpectedYear:     0,
			IsMovie:          false,
			MaxSizeEpisodeGB: 5.0, // 5 GB per episode limit
		}

		filtered := Results(results, opts)

		// Should pass: 13 GB / 13 eps = 1 GB per episode
		if len(filtered) != 1 {
			t.Errorf("Expected season pack to pass size filter (per-ep size < limit), got %d results", len(filtered))
		}
	})

	t.Run("massive pack exceeds per-episode limit", func(t *testing.T) {
		// Giant pack: 5 seasons × 13 eps = 65 eps, 1700 GB pack = ~26 GB/ep
		results := []models.NZBResult{
			{
				Title:     "Breaking.Bad.COMPLETE.S01-S05.2160p.WEB-DL",
				SizeBytes: 1700 * 1024 * 1024 * 1024, // 1700 GB
			},
		}

		opts := Options{
			ExpectedTitle:    "Breaking Bad",
			ExpectedYear:     0,
			IsMovie:          false,
			MaxSizeEpisodeGB: 10.0, // 10 GB per episode limit
		}

		filtered := Results(results, opts)

		// Should fail: 1700 GB / 65 eps = ~26 GB per episode > 10 GB limit
		if len(filtered) != 0 {
			t.Errorf("Expected massive pack to be filtered (per-ep size > limit), got %d results", len(filtered))
		}
	})

	t.Run("with TotalSeriesEpisodes provided", func(t *testing.T) {
		// Pack with exact episode count from metadata
		results := []models.NZBResult{
			{
				Title:     "ReBoot.1994.COMPLETE.1080p.WEBRip.x264",
				SizeBytes: 26 * 1024 * 1024 * 1024, // 26 GB
			},
		}

		opts := Options{
			ExpectedTitle:       "ReBoot",
			ExpectedYear:        1994,
			IsMovie:             false,
			MaxSizeEpisodeGB:    1.0, // 1 GB per episode limit
			TotalSeriesEpisodes: 47,  // Actual ReBoot episode count
		}

		filtered := Results(results, opts)

		// Should pass: 26 GB / 47 eps = ~0.55 GB per episode < 1 GB limit
		if len(filtered) != 1 {
			t.Errorf("Expected pack to pass with TotalSeriesEpisodes, got %d results", len(filtered))
		}
	})

	t.Run("single episode not treated as pack", func(t *testing.T) {
		results := []models.NZBResult{
			{
				Title:     "ReBoot.S01E01.1080p.WEBRip.x264",
				SizeBytes: 12 * 1024 * 1024 * 1024, // 12 GB single episode
			},
		}

		opts := Options{
			ExpectedTitle:    "ReBoot",
			ExpectedYear:     0,
			IsMovie:          false,
			MaxSizeEpisodeGB: 10.0, // 10 GB per episode limit
		}

		filtered := Results(results, opts)

		// Should fail: single episode at 12 GB > 10 GB limit
		if len(filtered) != 0 {
			t.Errorf("Expected single episode to be filtered, got %d results", len(filtered))
		}
	})

	t.Run("with EpisodeResolver for complete pack", func(t *testing.T) {
		// Complete pack without season info - uses resolver for total episodes
		results := []models.NZBResult{
			{
				Title:     "ReBoot.1994.COMPLETE.1080p.WEBRip.x264",
				SizeBytes: 26 * 1024 * 1024 * 1024, // 26 GB
			},
		}

		// Mock resolver with season counts: S1=13, S2=12, S3=10, S4=12 = 47 total
		resolver := NewSeriesEpisodeResolver(map[int]int{
			1: 13,
			2: 12,
			3: 10,
			4: 12,
		})

		opts := Options{
			ExpectedTitle:    "ReBoot",
			ExpectedYear:     1994,
			IsMovie:          false,
			MaxSizeEpisodeGB: 1.0, // 1 GB per episode limit
			EpisodeResolver:  resolver,
		}

		filtered := Results(results, opts)

		// Should pass: 26 GB / 47 eps = ~0.55 GB per episode < 1 GB limit
		if len(filtered) != 1 {
			t.Errorf("Expected complete pack to pass with EpisodeResolver, got %d results", len(filtered))
		}
	})

	t.Run("with EpisodeResolver for season pack", func(t *testing.T) {
		// Season 2 pack - uses resolver for that specific season
		results := []models.NZBResult{
			{
				Title:     "Breaking.Bad.S02.1080p.BluRay.x265",
				SizeBytes: 13 * 1024 * 1024 * 1024, // 13 GB
			},
		}

		// Mock resolver with Breaking Bad seasons
		resolver := NewSeriesEpisodeResolver(map[int]int{
			1: 7,
			2: 13,
			3: 13,
			4: 13,
			5: 16,
		})

		opts := Options{
			ExpectedTitle:    "Breaking Bad",
			ExpectedYear:     0,
			IsMovie:          false,
			MaxSizeEpisodeGB: 2.0, // 2 GB per episode limit
			EpisodeResolver:  resolver,
		}

		filtered := Results(results, opts)

		// Should pass: 13 GB / 13 eps (S02) = 1.0 GB per episode < 2 GB limit
		if len(filtered) != 1 {
			t.Errorf("Expected season pack to pass with EpisodeResolver, got %d results", len(filtered))
		}
	})

	t.Run("metadata is calculated without a configured size limit", func(t *testing.T) {
		results := []models.NZBResult{{
			Title:     "The.Righteous.Gemstones.S01.1080p.WEB-DL",
			SizeBytes: 90 * 1024 * 1024 * 1024,
		}}
		resolver := NewSeriesEpisodeResolver(map[int]int{1: 9})

		filtered := Results(results, Options{
			ExpectedTitle:   "The Righteous Gemstones",
			IsMovie:         false,
			EpisodeResolver: resolver,
		})
		if len(filtered) != 1 {
			t.Fatalf("expected pack to pass, got %d results", len(filtered))
		}
		if filtered[0].EpisodeCount != 9 || filtered[0].SizePerFile {
			t.Fatalf("expected a 9-item total-size pack, got count=%d perFile=%v", filtered[0].EpisodeCount, filtered[0].SizePerFile)
		}
		want := int64(10 * 1024 * 1024 * 1024)
		if got := filtered[0].EffectiveItemSizeBytes(); got != want {
			t.Fatalf("effective item size = %d, want %d", got, want)
		}
	})

	t.Run("file-index pack size remains per item", func(t *testing.T) {
		itemSize := int64(4 * 1024 * 1024 * 1024)
		results := []models.NZBResult{{
			Title:      "The.Righteous.Gemstones.S01.1080p.WEB-DL",
			SizeBytes:  itemSize,
			Attributes: map[string]string{"fileIndex": "3"},
		}}
		resolver := NewSeriesEpisodeResolver(map[int]int{1: 9})

		filtered := Results(results, Options{
			ExpectedTitle:   "The Righteous Gemstones",
			IsMovie:         false,
			EpisodeResolver: resolver,
		})
		if len(filtered) != 1 {
			t.Fatalf("expected pack to pass, got %d results", len(filtered))
		}
		if filtered[0].EpisodeCount != 9 || !filtered[0].SizePerFile {
			t.Fatalf("expected a 9-item per-file pack, got count=%d perFile=%v", filtered[0].EpisodeCount, filtered[0].SizePerFile)
		}
		if got := filtered[0].EffectiveItemSizeBytes(); got != itemSize {
			t.Fatalf("effective item size = %d, want reported per-file size %d", got, itemSize)
		}
	})
}

func TestEstimatePackEpisodeCount(t *testing.T) {
	tests := []struct {
		name                string
		seasons             []int
		totalSeriesEpisodes int
		expected            int
	}{
		{"with totalSeriesEpisodes", []int{1, 2, 3}, 47, 47},
		{"5 seasons no total", []int{1, 2, 3, 4, 5}, 0, 65}, // 5 × 13
		{"1 season no total", []int{1}, 0, 13},              // 1 × 13
		{"no info", nil, 0, 0},                              // 0 = skip size filter
		{"empty seasons no total", []int{}, 0, 0},           // 0 = skip size filter
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := estimatePackEpisodeCount(tt.seasons, tt.totalSeriesEpisodes)
			if result != tt.expected {
				t.Errorf("estimatePackEpisodeCount(%v, %d) = %d, want %d",
					tt.seasons, tt.totalSeriesEpisodes, result, tt.expected)
			}
		})
	}
}

func TestResults_AnimeVolumeReleases(t *testing.T) {
	// Test that anime DVD/BD volume releases are accepted for TV show searches
	t.Run("TV search accepts volume releases", func(t *testing.T) {
		// Use titles where PTT won't misinterpret numbers as years
		results := []models.NZBResult{
			{Title: "Cowboy.Bebop.Vol.01.DVD.Remux"},    // Volume release - should match
			{Title: "Cowboy.Bebop.Vol.1-6.Complete"},    // Multi-volume - should match
			{Title: "Cowboy.Bebop.S01E01.1080p.WEB-DL"}, // Standard TV - should match
		}

		opts := Options{
			ExpectedTitle: "Cowboy Bebop",
			ExpectedYear:  0,
			IsMovie:       false,
		}

		filtered := Results(results, opts)

		// All 3 should pass - volumes and standard TV patterns
		if len(filtered) != 3 {
			t.Errorf("Expected 3 results (volumes + standard TV), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}
	})

	t.Run("movie search rejects volume releases", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Anime.Movie.2020.1080p.BluRay.x264"}, // Movie pattern - should match
			{Title: "Anime.Movie.Vol.01.DVD.Remux"},       // Volume release - should be rejected
			{Title: "Anime.Movie.S01E01.1080p.WEB-DL"},    // TV pattern - should be rejected
		}

		opts := Options{
			ExpectedTitle: "Anime Movie",
			ExpectedYear:  2020,
			IsMovie:       true,
		}

		filtered := Results(results, opts)

		// Only the movie result should pass
		if len(filtered) != 1 {
			t.Errorf("Expected 1 result (movie only), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		if len(filtered) > 0 && filtered[0].Title != "Anime.Movie.2020.1080p.BluRay.x264" {
			t.Errorf("Expected movie result, got: %s", filtered[0].Title)
		}
	})

	t.Run("movie with Vol in title is not rejected", func(t *testing.T) {
		// Movies like "Kill Bill Vol. 2" should NOT be treated as volume releases
		results := []models.NZBResult{
			{Title: "Kill.Bill.Vol.2.2004.1080p.BluRay.x264"},
			{Title: "Guardians.of.the.Galaxy.Vol.2.2017.4K.UHD"},
		}

		opts := Options{
			ExpectedTitle: "Kill Bill Vol 2",
			ExpectedYear:  2004,
			IsMovie:       true,
		}

		filtered := Results(results, opts)

		// Kill Bill Vol 2 should match (PTT keeps "Vol 2" in title, doesn't parse as volume)
		if len(filtered) != 1 {
			t.Errorf("Expected 1 result for Kill Bill Vol 2, got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}
	})
}

func TestResults_EpisodeResolverBypass(t *testing.T) {
	// Test that batch releases without S##E## markers pass when EpisodeResolver is available
	t.Run("batch release passes with EpisodeResolver", func(t *testing.T) {
		// This simulates a fansub batch release like "[Nienn] Bubblegum Crisis TOKYO 2040"
		// which has no season/episode markers but is a valid TV release
		results := []models.NZBResult{
			{Title: "[Nienn].Bubblegum.Crisis.TOKYO.2040.1080p.WEB-DL"},
		}

		resolver := NewSeriesEpisodeResolver(map[int]int{
			1: 26, // 26 episodes in season 1
		})

		opts := Options{
			ExpectedTitle:   "Bubblegum Crisis TOKYO",
			ExpectedYear:    0,
			IsMovie:         false,
			EpisodeResolver: resolver,
		}

		filtered := Results(results, opts)

		// Should pass because we have an EpisodeResolver to map files to episodes
		if len(filtered) != 1 {
			t.Errorf("Expected batch release to pass with EpisodeResolver, got %d results", len(filtered))
		}
	})

	t.Run("batch release rejected without EpisodeResolver", func(t *testing.T) {
		// Same batch release but without an EpisodeResolver
		results := []models.NZBResult{
			{Title: "[Nienn].Bubblegum.Crisis.TOKYO.2040.1080p.WEB-DL"},
		}

		opts := Options{
			ExpectedTitle:   "Bubblegum Crisis TOKYO",
			ExpectedYear:    0,
			IsMovie:         false,
			EpisodeResolver: nil, // No resolver
		}

		filtered := Results(results, opts)

		// Should be rejected - no TV pattern and no resolver
		if len(filtered) != 0 {
			t.Errorf("Expected batch release to be rejected without EpisodeResolver, got %d results", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}
	})

	t.Run("EpisodeResolver does not affect movie searches", func(t *testing.T) {
		// EpisodeResolver should not cause random results to pass movie searches
		results := []models.NZBResult{
			{Title: "Random.Movie.2020.1080p.BluRay.x264"},
			{Title: "[Fansub].Some.Anime.1080p.WEB-DL"}, // No year, no TV pattern
		}

		resolver := NewSeriesEpisodeResolver(map[int]int{
			1: 12,
		})

		opts := Options{
			ExpectedTitle:   "Random Movie",
			ExpectedYear:    2020,
			IsMovie:         true, // Movie search
			EpisodeResolver: resolver,
		}

		filtered := Results(results, opts)

		// Only the actual movie should pass, not the anime batch
		if len(filtered) != 1 {
			t.Errorf("Expected only movie to pass, got %d results", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		if len(filtered) > 0 && filtered[0].Title != "Random.Movie.2020.1080p.BluRay.x264" {
			t.Errorf("Expected movie result, got: %s", filtered[0].Title)
		}
	})
}

func TestResults_RegressionMovieVsTVPatterns(t *testing.T) {
	// Regression tests to ensure movie searches don't accidentally accept TV content

	t.Run("movie search rejects all TV patterns including volumes", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Test.Movie.2020.1080p.BluRay.x264"}, // Movie - should match
			{Title: "Test.Movie.S01E01.1080p.WEB-DL"},    // Season/episode - reject
			{Title: "Test.Movie.Vol.01.DVD.Remux"},       // Volume - reject
		}

		opts := Options{
			ExpectedTitle: "Test Movie",
			ExpectedYear:  2020,
			IsMovie:       true,
		}

		filtered := Results(results, opts)

		if len(filtered) != 1 {
			t.Errorf("Expected only 1 movie result, got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		// Verify the movie result is the correct one
		if len(filtered) > 0 && filtered[0].Title != "Test.Movie.2020.1080p.BluRay.x264" {
			t.Errorf("Expected movie result, got: %s", filtered[0].Title)
		}
	})

	t.Run("TV search still requires some TV indicator without resolver", func(t *testing.T) {
		// Without an EpisodeResolver, we should still require some TV indicator
		results := []models.NZBResult{
			{Title: "Show.Name.S01E01.1080p.WEB-DL"}, // Has S##E## - pass
			{Title: "Show.Name.Vol.01.DVD"},          // Has volume - pass
			{Title: "Show.Name.COMPLETE.1080p"},      // Has complete flag - pass
			{Title: "Show.Name.2020.1080p.BluRay"},   // Looks like movie - reject
		}

		opts := Options{
			ExpectedTitle:   "Show Name",
			ExpectedYear:    0,
			IsMovie:         false,
			EpisodeResolver: nil,
		}

		filtered := Results(results, opts)

		// First 3 should pass (S##E##, volume, complete), last one rejected
		if len(filtered) != 3 {
			t.Errorf("Expected 3 TV results, got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		// Verify the movie-looking one was rejected
		for _, r := range filtered {
			if r.Title == "Show.Name.2020.1080p.BluRay" {
				t.Error("Movie-pattern result should have been rejected from TV search")
			}
		}
	})
}

func TestTitleContainmentScore(t *testing.T) {
	// Note: titleContainmentScore(parsedTitle, candidate)
	// parsedTitle = result's parsed title, candidate = expected/search title
	tests := []struct {
		name        string
		parsedTitle string
		candidate   string
		wantHigh    bool // expect score >= 0.90
	}{
		{
			name:        "F1 contained in F1 The Movie (prefix match)",
			parsedTitle: "f1 the movie",
			candidate:   "f1",
			wantHigh:    true,
		},
		{
			name:        "single word show title rejected as prefix - From vs From Scratch",
			parsedTitle: "from scratch",
			candidate:   "from",
			wantHigh:    false,
		},
		{
			name:        "generic trailing word subset rejected - Ragnarok vs Record of Ragnarok",
			parsedTitle: "ragnarok",
			candidate:   "record of ragnarok",
			wantHigh:    false,
		},
		{
			name:        "single word subset rejected - Matrix in The Matrix Reloaded",
			parsedTitle: "matrix",
			candidate:   "the matrix reloaded",
			wantHigh:    false,
		},
		{
			name:        "exact match",
			parsedTitle: "the matrix",
			candidate:   "the matrix",
			wantHigh:    true,
		},
		{
			name:        "partial word match should not match",
			parsedTitle: "the matrix",
			candidate:   "mat",
			wantHigh:    false, // "mat" is not at word boundary
		},
		{
			name:        "completely different titles",
			parsedTitle: "inception",
			candidate:   "interstellar",
			wantHigh:    false,
		},
		{
			name:        "single character should not match",
			parsedTitle: "a movie",
			candidate:   "a",
			wantHigh:    false,
		},
		{
			// KEY BUG FIX: "After the First 48" should NOT match "The First 48"
			// The candidate is NOT a prefix of the parsed title
			name:        "spinoff title rejected - After the First 48 vs The First 48",
			parsedTitle: "after the first 48",
			candidate:   "the first 48",
			wantHigh:    false,
		},
		{
			name:        "spinoff title rejected - Beyond Scared Straight vs Scared Straight",
			parsedTitle: "beyond scared straight",
			candidate:   "scared straight",
			wantHigh:    false,
		},
		{
			// Candidate (expected) contains parsed (result) — valid
			name:        "candidate contains parsed - Matrix Reloaded in The Matrix Reloaded",
			parsedTitle: "matrix reloaded",
			candidate:   "the matrix reloaded",
			wantHigh:    true,
		},
		{
			// Prefix match — parsed starts with candidate
			name:        "prefix match still scores high at containment level - Show Name Extended vs Show Name",
			parsedTitle: "show name extended edition",
			candidate:   "show name",
			wantHigh:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			score := titleContainmentScore(tt.parsedTitle, tt.candidate)
			if tt.wantHigh && score < 0.90 {
				t.Errorf("titleContainmentScore(%q, %q) = %.2f, want >= 0.90", tt.parsedTitle, tt.candidate, score)
			}
			if !tt.wantHigh && score >= 0.90 {
				t.Errorf("titleContainmentScore(%q, %q) = %.2f, want < 0.90", tt.parsedTitle, tt.candidate, score)
			}
		})
	}
}

func TestSeriesPrefixExtensionMismatch(t *testing.T) {
	tests := []struct {
		name                     string
		parsedTitle              string
		matchedTitle             string
		allowAnimeSeasonSubtitle bool
		wantMismatch             bool
	}{
		{
			name:         "spinoff title extends expected title",
			parsedTitle:  "The Rookie Feds",
			matchedTitle: "The Rookie",
			wantMismatch: true,
		},
		{
			name:         "exact title is not a mismatch",
			parsedTitle:  "The Rookie",
			matchedTitle: "The Rookie",
			wantMismatch: false,
		},
		{
			name:         "different prefix is handled by similarity",
			parsedTitle:  "After the First 48",
			matchedTitle: "The First 48",
			wantMismatch: false,
		},
		{
			name:         "formula one short title exception",
			parsedTitle:  "F1 The Movie",
			matchedTitle: "F1",
			wantMismatch: false,
		},
		{
			name:         "formula one expanded title exception",
			parsedTitle:  "Formula 1 Drive to Survive",
			matchedTitle: "Formula 1",
			wantMismatch: false,
		},
		{
			name:         "multi-word ordinary series extension is a mismatch",
			parsedTitle:  "The Fairly OddParents A New Wish",
			matchedTitle: "The Fairly OddParents",
			wantMismatch: true,
		},
		{
			name:                     "multi-word anime season subtitle is not a mismatch",
			parsedTitle:              "Dr Stone New World",
			matchedTitle:             "Dr Stone",
			allowAnimeSeasonSubtitle: true,
			wantMismatch:             false,
		},
		{
			name:                     "one-word anime extension remains a mismatch",
			parsedTitle:              "The Rookie Feds",
			matchedTitle:             "The Rookie",
			allowAnimeSeasonSubtitle: true,
			wantMismatch:             true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isSeriesPrefixExtensionMismatch(tt.parsedTitle, tt.matchedTitle, tt.allowAnimeSeasonSubtitle)
			if got != tt.wantMismatch {
				t.Fatalf("isSeriesPrefixExtensionMismatch(%q, %q, %v) = %v, want %v", tt.parsedTitle, tt.matchedTitle, tt.allowAnimeSeasonSubtitle, got, tt.wantMismatch)
			}
		})
	}
}

func TestResults_SeriesYearMismatch(t *testing.T) {
	// Test that series results with wrong year are rejected when ExpectedYear is set
	// This prevents e.g. Scrubs (2001) season packs from matching a search for Scrubs (2026)
	t.Run("rejects old series results when year is set", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Scrubs.S01E01.2026.1080p.WEB-DL.x264"},             // Correct year - should match
			{Title: "Scrubs.2001.S01.COMPLETE.1080p.BluRay.x265-GROUP"}, // Wrong year (2001) - should be rejected
			{Title: "Scrubs.2001.S01-S09.COMPLETE.1080p.BluRay.x265"},   // Wrong year (2001) - should be rejected
			{Title: "Scrubs.S01E01.1080p.WEB-DL.x264"},                  // No year - should be kept (leniency)
		}

		opts := Options{
			ExpectedTitle: "Scrubs",
			ExpectedYear:  2026,
			IsMovie:       false,
		}

		filtered := Results(results, opts)

		if len(filtered) != 2 {
			t.Errorf("Expected 2 results (correct year + no year), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		// Verify 2001 results were rejected
		for _, r := range filtered {
			if r.Title == "Scrubs.2001.S01.COMPLETE.1080p.BluRay.x265-GROUP" ||
				r.Title == "Scrubs.2001.S01-S09.COMPLETE.1080p.BluRay.x265" {
				t.Errorf("Old year result should have been rejected: %s", r.Title)
			}
		}
	})

	t.Run("year within tolerance passes for series", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Show.Name.2025.S01E01.1080p.WEB-DL"}, // Within ±1 year - should match
			{Title: "Show.Name.2026.S01E01.1080p.WEB-DL"}, // Exact year - should match
			{Title: "Show.Name.2023.S01E01.1080p.WEB-DL"}, // Too far off - should be rejected
		}

		opts := Options{
			ExpectedTitle: "Show Name",
			ExpectedYear:  2026,
			IsMovie:       false,
		}

		filtered := Results(results, opts)

		if len(filtered) != 2 {
			t.Errorf("Expected 2 results (within ±1 year), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}
	})

	t.Run("year range passes when expected year is inside range", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Wacky Races (1968-1970) [S01] [1080p-REMASTERED][WEB-DL] Hanna-Barbera"},
			{Title: "Wacky Races Complete TV Series (1968-1969) 720p"},
			{Title: "Wacky Races (2017) Complete Season 1 S01 720p"},
		}

		opts := Options{
			ExpectedTitle: "Wacky Races",
			ExpectedYear:  1968,
			IsMovie:       false,
		}

		filtered := ResultsWithDetails(results, opts)

		passed := make(map[string]models.NZBResult)
		for _, r := range filtered {
			if r.Passed {
				passed[r.Result.Title] = r.Result
			}
		}

		if len(passed) != 2 {
			t.Fatalf("expected 2 passed range results, got %d", len(passed))
		}
		for title, result := range passed {
			if result.Attributes["yearMatch"] != "true" {
				t.Fatalf("expected %q to have yearMatch=true, got %q", title, result.Attributes["yearMatch"])
			}
		}
		if _, ok := passed["Wacky Races (2017) Complete Season 1 S01 720p"]; ok {
			t.Fatal("expected 2017 reboot result to be rejected")
		}
	})

	t.Run("catalog title year suffix does not make identity loose", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Treasure Island 2026 S01E03 1080p AMZN WEB-DL DDP5 1 H 264-Kitsune"},
			{Title: "Treasure.Island.2026.S01E03.1080p.WEB.H264-ETHEL"},
			{Title: "Treasure.Island.With.Bear.Grylls.S01E03.1080p.HEVC.x265-MeGusta"},
		}
		opts := Options{
			ExpectedTitle:  "Treasure Island (2026)",
			ExpectedYear:   2026,
			EpisodeAirYear: 2026,
			TargetSeason:   1,
			TargetEpisode:  3,
		}
		filtered := ResultsWithDetails(results, opts)
		if len(filtered) != 3 {
			t.Fatalf("expected 3 detailed results, got %d", len(filtered))
		}
		for _, f := range filtered[:2] {
			if !f.Passed {
				t.Fatalf("expected %q to pass, got rejection %q", f.Result.Title, f.RejectReason)
			}
		}
		if filtered[2].Passed {
			t.Fatal("expected Bear Grylls spin-off to stay rejected")
		}
	})

	t.Run("matching year does not override extended title identity", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Show Name New Chapter 2026 S01 1080p WEB-DL"},
		}

		opts := Options{
			ExpectedTitle: "Show Name",
			ExpectedYear:  2026,
			IsMovie:       false,
		}

		filtered := ResultsWithDetails(results, opts)
		if len(filtered) != 1 || filtered[0].Passed {
			t.Fatalf("expected loose same-year title result to be rejected, got %+v", filtered)
		}
		if !strings.Contains(filtered[0].RejectReason, "extends expected title") {
			t.Fatalf("expected extended title rejection reason, got %q", filtered[0].RejectReason)
		}
	})
}

func TestResults_MissingYearIsNeutral(t *testing.T) {
	results := []models.NZBResult{
		{Title: "The.Righteous.Gemstones.2019.S01E04.1080p.WEB-DL"},
		{Title: "The.Righteous.Gemstones.S01E04.2160p.MAX.WEB-DL.DV.HDR-FLUX"},
		{Title: "The.Righteous.Gemstones.2024.S01E04.1080p.WEB-DL"},
	}

	detailed := ResultsWithDetails(results, Options{
		ExpectedTitle: "The Righteous Gemstones",
		ExpectedYear:  2019,
		IsMovie:       false,
	})
	if len(detailed) != 3 {
		t.Fatalf("expected details for all three results, got %d", len(detailed))
	}
	if !detailed[0].Passed || detailed[0].Result.Attributes["yearMatch"] != "true" {
		t.Fatalf("expected matching explicit year to pass with diagnostic match, got %+v", detailed[0])
	}
	if !detailed[1].Passed {
		t.Fatalf("expected missing year to pass neutrally, got %+v", detailed[1])
	}
	if _, exists := detailed[1].Result.Attributes["yearMatch"]; exists {
		t.Fatalf("expected missing year not to set yearMatch, got %+v", detailed[1].Result.Attributes)
	}
	if detailed[2].Passed || !strings.Contains(detailed[2].RejectReason, "year difference") {
		t.Fatalf("expected explicitly wrong year to be rejected, got %+v", detailed[2])
	}
}

func TestResults_MovieAlternateTitleProvidesStrongIdentity(t *testing.T) {
	detailed := ResultsWithDetails([]models.NZBResult{
		{Title: "Batman: Death in the Family 2020 1080p BluRay"},
	}, Options{
		ExpectedTitle:   "DC Showcase Batman: Death in the Family",
		ExpectedYear:    2020,
		IsMovie:         true,
		AlternateTitles: []string{"Batman: Death in the Family"},
	})

	if len(detailed) != 1 || !detailed[0].Passed {
		t.Fatalf("expected alternate-title release to pass, got %+v", detailed)
	}
	if detailed[0].Result.Attributes["titleMatch"] != "strong" {
		t.Fatalf("titleMatch = %q, want strong", detailed[0].Result.Attributes["titleMatch"])
	}
}

func TestResults_MovieCanonicalTitleProvidesStrongIdentityForAlternateQuery(t *testing.T) {
	detailed := ResultsWithDetails([]models.NZBResult{
		{Title: "DC Showcase - Batman: Death in the Family 2020 2160p WEB-DL"},
	}, Options{
		ExpectedTitle: "Batman: Death in the Family",
		ExpectedYear:  2020,
		IsMovie:       true,
	})

	if len(detailed) != 1 || !detailed[0].Passed {
		t.Fatalf("expected canonical-title release to pass alternate query, got %+v", detailed)
	}
	if detailed[0].Result.Attributes["titleMatch"] != "strong" {
		t.Fatalf("titleMatch = %q, want strong", detailed[0].Result.Attributes["titleMatch"])
	}
}

func TestResults_MovieDCShowcaseBrandPrefixIsSymmetric(t *testing.T) {
	detailed := ResultsWithDetails([]models.NZBResult{
		{Title: "Batman: Death in the Family 2020 1080p BluRay"},
	}, Options{
		ExpectedTitle: "DC Showcase Batman: Death in the Family",
		ExpectedYear:  2020,
		IsMovie:       true,
	})

	if len(detailed) != 1 || !detailed[0].Passed {
		t.Fatalf("expected unbranded release to pass branded metadata title, got %+v", detailed)
	}
	if detailed[0].Result.Attributes["titleMatch"] != "strong" {
		t.Fatalf("titleMatch = %q, want strong", detailed[0].Result.Attributes["titleMatch"])
	}
}

func TestResults_EpisodeAirYear(t *testing.T) {
	// Test that results tagged with the episode's air year are accepted even when
	// the series premiere year is far off. E.g., One Piece (2023) S02E01 aired in 2026.
	t.Run("accepts results matching episode air year", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "ONE.PIECE.2023.S02E01.1080p.WEB-DL.x264"}, // Matches series year - should pass
			{Title: "ONE.PIECE.S02E01.2026.1080p.WEB-DL.x264"}, // Matches episode air year - should pass
			{Title: "One.Piece.S02.2026.1080p.WEBRip.x265"},    // Matches episode air year - should pass
			{Title: "ONE.PIECE.S02E01.2020.1080p.WEB-DL.x264"}, // Matches neither - should be rejected
			{Title: "ONE.PIECE.S02E01.1080p.WEB-DL.x264"},      // No year - should be kept (leniency)
		}

		opts := Options{
			ExpectedTitle:  "ONE PIECE",
			ExpectedYear:   2023,
			EpisodeAirYear: 2026,
			IsMovie:        false,
		}

		filtered := Results(results, opts)

		if len(filtered) != 4 {
			t.Errorf("Expected 4 results (2023 + 2026 + 2026 + no year), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		// Verify 2020 result was rejected
		for _, r := range filtered {
			if r.Title == "ONE.PIECE.S02E01.2020.1080p.WEB-DL.x264" {
				t.Errorf("Result with year 2020 should have been rejected (doesn't match series year 2023 or episode air year 2026)")
			}
		}
	})

	t.Run("no episode air year falls back to standard check", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Show.Name.2023.S01E01.1080p.WEB-DL"}, // Matches series year
			{Title: "Show.Name.2026.S01E01.1080p.WEB-DL"}, // Too far from series year, no episode air year set
		}

		opts := Options{
			ExpectedTitle: "Show Name",
			ExpectedYear:  2023,
			IsMovie:       false,
			// EpisodeAirYear not set - should use standard ±1 check
		}

		filtered := Results(results, opts)

		if len(filtered) != 1 {
			t.Errorf("Expected 1 result (only 2023), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}
	})
}

func TestResults_TargetEpisodeMatchingYearGetsPriorityTag(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Little.House.On.The.Prairie.1974.S01E01.A.Harvest.Of.Friends.1080p.BDRip.X265"},
		{Title: "Little.House.On.The.Prairie.S01E01.A.Harvest.Of.Friends.1080p.BluRay.x264"},
	}

	detailed := ResultsWithDetails(results, Options{
		ExpectedTitle: "Little House on the Prairie",
		ExpectedYear:  1974,
		IsMovie:       false,
		TargetSeason:  1,
		TargetEpisode: 1,
	})
	if len(detailed) != 2 || !detailed[0].Passed || !detailed[1].Passed {
		t.Fatalf("expected both episode results to pass, got %+v", detailed)
	}
	if got := detailed[0].Result.Attributes["episodeYearMatch"]; got != "true" {
		t.Fatalf("matching-year episode priority tag = %q, want true", got)
	}
	if _, exists := detailed[1].Result.Attributes["episodeYearMatch"]; exists {
		t.Fatalf("yearless episode should not have priority tag, got %+v", detailed[1].Result.Attributes)
	}
}

func TestResults_TitleContainment(t *testing.T) {
	// Test the bug case: "F1 The Movie" releases should match when TMDB returns "F1"
	// This tests the fix for non-English title matching where the original title
	// (e.g., "F1") is shorter than the release title (e.g., "F1 The Movie")
	t.Run("release title contains short TMDB title", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "F1.The.Movie.2025.1080p.BluRay.x264"},     // Should match - contains "F1"
			{Title: "F1.2025.1080p.WEB-DL.x264"},               // Should match - exact
			{Title: "Fast.And.Furious.2025.1080p.BluRay.x264"}, // Should NOT match
		}

		opts := Options{
			ExpectedTitle: "F1", // Short original title from TMDB
			ExpectedYear:  2025,
			IsMovie:       true,
		}

		filtered := Results(results, opts)

		// Should keep both F1 releases
		if len(filtered) != 2 {
			t.Errorf("Expected 2 results (both F1 releases), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		// Verify Fast And Furious was filtered out
		for _, r := range filtered {
			if r.Title == "Fast.And.Furious.2025.1080p.BluRay.x264" {
				t.Error("Non-matching title should have been filtered")
			}
		}
	})

	t.Run("release missing leading article still matches", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Matrix.Reloaded.2003.1080p.BluRay.x264"},     // Should match - substantial subset
			{Title: "Matrix.2003.1080p.BluRay.x264"},              // Should NOT match - single-word subset
			{Title: "The.Matrix.Reloaded.2003.1080p.BluRay.x264"}, // Should match - exact
		}

		opts := Options{
			ExpectedTitle: "The Matrix Reloaded",
			ExpectedYear:  2003,
			IsMovie:       true,
		}

		filtered := Results(results, opts)
		if len(filtered) != 2 {
			t.Errorf("Expected 2 Matrix Reloaded results, got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		for _, r := range filtered {
			if r.Title == "Matrix.2003.1080p.BluRay.x264" {
				t.Error("Single-word subset should have been filtered")
			}
		}
	})

	t.Run("single word series title does not match longer different title", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "FROM.2022.S01E01.Long.Days.Journey.Into.Night.1080p.WEB-DL.H.264"},
			{Title: "From.Scratch.S01E01.2022.1080p.Netflix.WEB-DL.AVC.DDP.5.1.Atmos-DBTV"},
		}

		opts := Options{
			ExpectedTitle: "FROM",
			ExpectedYear:  2022,
			IsMovie:       false,
			TargetSeason:  1,
			TargetEpisode: 1,
		}

		filtered := Results(results, opts)
		if len(filtered) != 1 {
			t.Errorf("Expected only FROM result, got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		for _, r := range filtered {
			if r.Title == "From.Scratch.S01E01.2022.1080p.Netflix.WEB-DL.AVC.DDP.5.1.Atmos-DBTV" {
				t.Error("From Scratch should have been filtered when searching for FROM")
			}
		}
	})
}

func TestResults_RawTitlePrefixFallback(t *testing.T) {
	t.Run("keeps sanitized apostrophe movie title before release year", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Driver's Ed (2026) 2160p 4K HDR10 DV WEB-DL Dual Audio"},
			{Title: "Drivers Ed 2026 1080p AMZN WEB-DL DDP5 1 H 264-SCOPE"},
			{Title: "Teen.Titans.Go.S01E03.Drivers.Ed.1080p.WEBRip.x265"},
		}

		opts := Options{
			ExpectedTitle: "Driver's Ed",
			ExpectedYear:  2026,
			IsMovie:       true,
		}

		filtered := ResultsWithDetails(results, opts)
		passed := make(map[string]models.NZBResult)
		for _, result := range filtered {
			if result.Passed {
				passed[result.Result.Title] = result.Result
			}
		}

		if len(passed) != 2 {
			t.Fatalf("expected 2 Driver's Ed releases to pass, got %d: %+v", len(passed), filtered)
		}
		for _, title := range []string{
			"Driver's Ed (2026) 2160p 4K HDR10 DV WEB-DL Dual Audio",
			"Drivers Ed 2026 1080p AMZN WEB-DL DDP5 1 H 264-SCOPE",
		} {
			result, ok := passed[title]
			if !ok {
				t.Fatalf("expected %q to pass, got %+v", title, filtered)
			}
			if result.Attributes["titleMatch"] != "strong" {
				t.Fatalf("expected %q to have strong titleMatch, got %q", title, result.Attributes["titleMatch"])
			}
		}
		if _, ok := passed["Teen.Titans.Go.S01E03.Drivers.Ed.1080p.WEBRip.x265"]; ok {
			t.Fatal("expected unrelated episode title to be rejected")
		}
	})

	t.Run("keeps Dateline NBC when parser drops network suffix", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Dateline.NBC.S34E26.2026.06.05.A.Killing.in.Midtown.1080p.PCOK.WEB-DL.AAC2.0.H.264-RAWR"},
			{Title: "Dateline NBC S34E26 2026 06 05 A Killing in Midtown 1080p PCOK WEB-DL AAC2 0 H 264-RAWR"},
			{Title: "Dateline.S34E26.2026.06.05.A.Killing.in.Midtown.1080p.WEB-DL.H.264-GROUP"},
		}

		opts := Options{
			ExpectedTitle:  "Dateline NBC",
			ExpectedYear:   1992,
			EpisodeAirYear: 2026,
			IsMovie:        false,
			TargetSeason:   34,
			TargetEpisode:  26,
		}

		filtered := Results(results, opts)
		if len(filtered) != 2 {
			t.Fatalf("expected 2 Dateline NBC results, got %d", len(filtered))
		}
		for _, result := range filtered {
			if !strings.Contains(result.Title, "NBC") {
				t.Fatalf("unexpected non-NBC result passed: %s", result.Title)
			}
		}
	})

	t.Run("still rejects one word title matching a longer raw prefix", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "From.S01E01.Long.Days.Journey.Into.Night.1080p.WEB-DL.H.264"},
			{Title: "From.Scratch.S01E01.2022.1080p.Netflix.WEB-DL.AVC.DDP.5.1.Atmos-DBTV"},
		}

		opts := Options{
			ExpectedTitle: "FROM",
			ExpectedYear:  2022,
			IsMovie:       false,
			TargetSeason:  1,
			TargetEpisode: 1,
		}

		filtered := Results(results, opts)
		if len(filtered) != 1 {
			t.Fatalf("expected only FROM result, got %d", len(filtered))
		}
		if filtered[0].Title != results[0].Title {
			t.Fatalf("unexpected result passed: %s", filtered[0].Title)
		}
	})
}

func TestResults_RecordOfRagnarokRejectsRagnarok(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Record.of.Ragnarok.S03E06.2021.1080p.NF.WEB-DL.AAC2.0.H264-ColorTV.mkv"},
		{Title: "Ragnarok S03E06 1080p WEB h264-EDITH"},
		{Title: "Record.of.Ragnarok.S03E06.Return.of.the.King.1080p.NF.WEB-DL.AAC2.0.H.264.DUAL-OLYMPUS.mkv"},
	}

	opts := Options{
		ExpectedTitle: "Record of Ragnarok",
		ExpectedYear:  2021,
		IsMovie:       false,
		TargetSeason:  3,
		TargetEpisode: 6,
	}

	filtered := Results(results, opts)
	if len(filtered) != 2 {
		t.Errorf("Expected 2 Record of Ragnarok results, got %d", len(filtered))
		for i, r := range filtered {
			t.Logf("  Result[%d]: %s", i, r.Title)
		}
	}

	for _, r := range filtered {
		if r.Title == "Ragnarok S03E06 1080p WEB h264-EDITH" {
			t.Error("Different show Ragnarok should have been filtered")
		}
	}
}

func TestResults_SpinoffTitleRejection(t *testing.T) {
	// Regression test: "After the First 48" is a different show from "The First 48"
	// and should be rejected by title similarity filtering
	t.Run("After the First 48 rejected when searching The First 48", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "The.First.48.S10E01.WS.DSR.XviD-CRiMSON"},              // Correct show - should match
			{Title: "After.the.First.48.S10E01.1080p.HEVC.x265-MeGusta"},    // Spinoff - should be rejected
			{Title: "After.the.First.48.S10E01.1080p.WEB.h264-EDITH"},       // Spinoff - should be rejected
			{Title: "After.the.First.48.S10E01.720p.HEVC.x265-MeGusta"},     // Spinoff - should be rejected
			{Title: "Art.in.the.Twenty-First.Century.S10E01.480p.x264-mSD"}, // Different show - should be rejected
		}

		opts := Options{
			ExpectedTitle: "The First 48",
			ExpectedYear:  2004,
			IsMovie:       false,
		}

		filtered := Results(results, opts)

		// Only "The First 48" should pass, all "After the First 48" should be rejected
		if len(filtered) != 1 {
			t.Errorf("Expected 1 result (only The First 48), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}

		for _, r := range filtered {
			if r.Title != "The.First.48.S10E01.WS.DSR.XviD-CRiMSON" {
				t.Errorf("Unexpected result passed filter: %s", r.Title)
			}
		}
	})

	t.Run("The Rookie Feds rejected when searching The Rookie", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "The.Rookie.S01E01.Pilot.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb"},
			{Title: "The.Rookie.Feds.S01E01.Day.One.1080p.AMZN.WEB-DL.DDP5.1.HEVC-Vyndros"},
			{Title: "The.Rookie-Feds-S01E01-Day.One.WEBDL-1080p"},
		}

		opts := Options{
			ExpectedTitle: "The Rookie",
			ExpectedYear:  2018,
			IsMovie:       false,
			TargetSeason:  1,
			TargetEpisode: 1,
		}

		filtered := Results(results, opts)
		if len(filtered) != 1 {
			t.Fatalf("expected only The Rookie result, got %d", len(filtered))
		}
		if filtered[0].Title != results[0].Title {
			t.Fatalf("filtered title = %q, want %q", filtered[0].Title, results[0].Title)
		}
	})

	t.Run("Fairly OddParents sequel and spinoff releases are rejected", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "The.Fairly.OddParents.S01E01.The.Big.Problem.1080p.WEB-DL.H.264-GROUP"},
			{Title: "The.Fairly.OddParents.A.New.Wish.S01E01.Fly.1080p.AMZN.WEB-DL.DDP2.0.H.264-NTb"},
			{Title: "The.Fairly.OddParents.A.New.Wish.S01E01.1080p.WEB.h264-DOLORES"},
			{Title: "The.Fairly.OddParents.A.New.Wish.S01E01.2024.1080p.Netflix.WEB-DL.AVC.DDP.5.1-DBTV"},
			{Title: "The.Fairly.OddParents.Fairly.Odder.S01E01.Cake.Dance.and.Solid.Gold.Pants.1080p.PMTP.WEB-DL.DDP5.1.x264-TEPES"},
		}

		opts := Options{
			ExpectedTitle:  "The Fairly OddParents",
			ExpectedYear:   2001,
			IsMovie:        false,
			TargetSeason:   1,
			TargetEpisode:  1,
			EpisodeAirYear: 2001,
		}

		filtered := Results(results, opts)
		if len(filtered) != 1 {
			t.Fatalf("expected only the original Fairly OddParents result, got %d: %#v", len(filtered), filtered)
		}
		if filtered[0].Title != results[0].Title {
			t.Fatalf("filtered title = %q, want original series %q", filtered[0].Title, results[0].Title)
		}
	})

	t.Run("other multi-word sequel titles are rejected", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "The.Walking.Dead.S01E01.Days.Gone.By.1080p.BluRay.x264-GROUP"},
			{Title: "The.Walking.Dead.Dead.City.S01E01.Old.Acquaintances.1080p.WEB-DL.H.264-GROUP"},
			{Title: "Criminal.Minds.S01E01.Extreme.Aggressor.1080p.WEB-DL.H.264-GROUP"},
			{Title: "Criminal.Minds.Beyond.Borders.S01E01.The.Harmful.One.1080p.WEB-DL.H.264-GROUP"},
		}

		walkingDead := Results(results[:2], Options{
			ExpectedTitle: "The Walking Dead",
			IsMovie:       false,
			TargetSeason:  1,
			TargetEpisode: 1,
		})
		if len(walkingDead) != 1 || walkingDead[0].Title != results[0].Title {
			t.Fatalf("Walking Dead filtering returned %#v, want only original series", walkingDead)
		}

		criminalMinds := Results(results[2:], Options{
			ExpectedTitle: "Criminal Minds",
			IsMovie:       false,
			TargetSeason:  1,
			TargetEpisode: 1,
		})
		if len(criminalMinds) != 1 || criminalMinds[0].Title != results[2].Title {
			t.Fatalf("Criminal Minds filtering returned %#v, want only original series", criminalMinds)
		}
	})

	t.Run("metadata alternate title can authorize an extended series title", func(t *testing.T) {
		result := models.NZBResult{
			Title: "Mystery.Show.The.New.Chapter.S01E01.1080p.WEB-DL.H.264-GROUP",
		}
		filtered := Results([]models.NZBResult{result}, Options{
			ExpectedTitle:   "Mystery Show",
			AlternateTitles: []string{"Mystery Show: The New Chapter"},
			IsMovie:         false,
			TargetSeason:    1,
			TargetEpisode:   1,
		})

		if len(filtered) != 1 || filtered[0].Title != result.Title {
			t.Fatalf("metadata-authorized extended title was rejected: %#v", filtered)
		}
	})
}

func TestResults_ForeignLanguageTitles(t *testing.T) {
	// Test the bug case: French-language results should match when French title
	// is provided as an alternate title. Without the alternate, the Levenshtein
	// distance between "Formula 1: Drive to Survive" and "Formula 1 : Pilotes
	// de leur destin" is too large.
	t.Run("French title rejected without alternate", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Formula.1.:.Pilotes.de.leur.destin.2019.S08E04.English,.TrueFrench.WEB.1080p"},
		}

		opts := Options{
			ExpectedTitle: "Formula 1: Drive to Survive",
			ExpectedYear:  2019,
			IsMovie:       false,
		}

		filtered := Results(results, opts)
		if len(filtered) != 0 {
			t.Errorf("Expected French title to be rejected without alternate, got %d results", len(filtered))
		}
	})

	t.Run("French title accepted with alternate", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Formula.1.:.Pilotes.de.leur.destin.2019.S08E04.English,.TrueFrench.WEB.1080p"},
			{Title: "Formula.1.Drive.to.Survive.S08E04.MULTI.1080p.WEB.H265-BOUBA.mkv"},
		}

		opts := Options{
			ExpectedTitle:   "Formula 1: Drive to Survive",
			ExpectedYear:    2019,
			IsMovie:         false,
			AlternateTitles: []string{"Formula 1 : Pilotes de leur destin"},
		}

		filtered := Results(results, opts)
		if len(filtered) != 2 {
			t.Errorf("Expected both results to match with French alternate title, got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}
	})

	t.Run("multiple language alternates", func(t *testing.T) {
		results := []models.NZBResult{
			{Title: "Formula.1.:.Pilotes.de.leur.destin.2019.S08E04.1080p"}, // French
			{Title: "Formula.1.Zivot.u.sestoj.brzini.S08E04.1080p"},         // Croatian-ish
			{Title: "Formula.1.Drive.to.Survive.S08E04.1080p"},              // English
			{Title: "Completely.Different.Show.S01E01.1080p"},               // Unrelated
		}

		opts := Options{
			ExpectedTitle: "Formula 1: Drive to Survive",
			ExpectedYear:  2019,
			IsMovie:       false,
			AlternateTitles: []string{
				"Formula 1 : Pilotes de leur destin",
				"Formula 1: Život u šestoj brzini",
			},
		}

		filtered := Results(results, opts)
		// English and French should match; Croatian-ish depends on exact similarity
		// but "Completely Different Show" should definitely be rejected
		for _, r := range filtered {
			if r.Title == "Completely.Different.Show.S01E01.1080p" {
				t.Error("Unrelated show should have been filtered")
			}
		}
		if len(filtered) < 2 {
			t.Errorf("Expected at least 2 results (English + French), got %d", len(filtered))
			for i, r := range filtered {
				t.Logf("  Result[%d]: %s", i, r.Title)
			}
		}
	})
}

func TestResults_LocalizedMetadataTitleAcceptsEnglishFallback(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Snoopy.in.Space.S01E01.1080p.WEB-DL"},
	}
	opts := Options{
		ExpectedTitle:   "Snoopy dans l'espace",
		ExpectedYear:    2019,
		IsMovie:         false,
		TargetSeason:    1,
		TargetEpisode:   1,
		AlternateTitles: []string{"Snoopy in Space"},
	}

	detailed := ResultsWithDetails(results, opts)
	if len(detailed) != 1 || !detailed[0].Passed {
		t.Fatalf("English release title should match localized metadata fallback: %+v", detailed)
	}
	if got := detailed[0].Result.Attributes["titleMatch"]; got != "strong" {
		t.Fatalf("titleMatch = %q, want strong", got)
	}
}

func TestResults_ParsedMetadataAttributes(t *testing.T) {
	results := []models.NZBResult{
		{Title: "The.Matrix.1999.1080p.BluRay.x264.DTS-SPARKS"},
	}

	opts := Options{
		ExpectedTitle: "The Matrix",
		ExpectedYear:  1999,
		IsMovie:       true,
	}

	filtered := Results(results, opts)

	if len(filtered) != 1 {
		t.Fatalf("Expected 1 result, got %d", len(filtered))
	}

	r := filtered[0]

	// Check that parsed metadata attributes are populated
	// parsett normalizes codec names (x264->avc) and audio (DTS->DTS Lossy)
	checks := map[string]string{
		"resolution":  "1080p",
		"parsedTitle": "The Matrix",
		"quality":     "BluRay",
		"codec":       "avc",
	}

	for key, expected := range checks {
		val, ok := r.Attributes[key]
		if !ok {
			t.Errorf("Expected attribute %q to be set", key)
			continue
		}
		if val != expected {
			t.Errorf("Attribute %q: expected %q, got %q", key, expected, val)
		}
	}

	// Audio should be set
	if _, ok := r.Attributes["audio"]; !ok {
		t.Error("Expected attribute \"audio\" to be set")
	}
}

func TestResultsWithDetails_FilterOutTermReason(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Movie.2024.CAM.x264"},
		{Title: "Movie.2024.1080p.BluRay.x264"},
	}
	opts := Options{
		ExpectedTitle:  "Movie",
		ExpectedYear:   2024,
		IsMovie:        true,
		FilterOutTerms: []string{"cam"},
	}

	detailed := ResultsWithDetails(results, opts)
	if len(detailed) != 2 {
		t.Fatalf("expected 2 results, got %d", len(detailed))
	}

	// First result should be filtered
	if detailed[0].Passed {
		t.Error("expected CAM result to be filtered")
	}
	if detailed[0].RejectReason == "" {
		t.Error("expected filter-out reason")
	}

	// Second result should pass
	if !detailed[1].Passed {
		t.Errorf("expected BluRay result to pass, got reason: %s", detailed[1].RejectReason)
	}
}

func TestResultsWithDetails_YearMismatchReason(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Movie.2020.1080p.BluRay.x264"},
	}
	opts := Options{
		ExpectedTitle: "Movie",
		ExpectedYear:  2024,
		IsMovie:       true,
	}

	detailed := ResultsWithDetails(results, opts)
	if len(detailed) != 1 {
		t.Fatalf("expected 1 result, got %d", len(detailed))
	}

	if detailed[0].Passed {
		t.Error("expected year mismatch to filter result")
	}
	if detailed[0].RejectReason == "" {
		t.Error("expected year mismatch reason")
	}
}

func TestResultsWithDetails_SizeLimitReason(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Movie.2024.1080p.BluRay.x264", SizeBytes: 20 * 1024 * 1024 * 1024}, // 20GB
	}
	opts := Options{
		ExpectedTitle:  "Movie",
		ExpectedYear:   2024,
		IsMovie:        true,
		MaxSizeMovieGB: 10.0,
	}

	detailed := ResultsWithDetails(results, opts)
	if len(detailed) != 1 {
		t.Fatalf("expected 1 result, got %d", len(detailed))
	}

	if detailed[0].Passed {
		t.Error("expected size limit to filter result")
	}
	if detailed[0].RejectReason == "" {
		t.Error("expected size limit reason")
	}
}

func TestResultsWithDetails_ResolutionLimitReason(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Movie.2024.2160p.BluRay.x264"},
	}
	opts := Options{
		ExpectedTitle: "Movie",
		ExpectedYear:  2024,
		IsMovie:       true,
		MaxResolution: "1080p",
	}

	detailed := ResultsWithDetails(results, opts)
	if len(detailed) != 1 {
		t.Fatalf("expected 1 result, got %d", len(detailed))
	}

	if detailed[0].Passed {
		t.Error("expected resolution limit to filter result")
	}
	if detailed[0].RejectReason == "" {
		t.Error("expected resolution limit reason")
	}
}

func TestResultsWithDetails_HDRPolicyReason(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Movie.2024.2160p.HDR.BluRay.x264"},
	}
	opts := Options{
		ExpectedTitle: "Movie",
		ExpectedYear:  2024,
		IsMovie:       true,
		HDRDVPolicy:   HDRDVPolicyNoExclusion,
	}

	detailed := ResultsWithDetails(results, opts)
	if len(detailed) != 1 {
		t.Fatalf("expected 1 result, got %d", len(detailed))
	}

	if detailed[0].Passed {
		t.Error("expected HDR policy to filter result")
	}
	if detailed[0].RejectReason == "" {
		t.Error("expected HDR policy reason")
	}
}

func TestResultsWithDetails_ConsistentWithResults(t *testing.T) {
	results := []models.NZBResult{
		{Title: "The.Matrix.1999.1080p.BluRay.x264-SPARKS"},
		{Title: "The.Matrix.Reloaded.2003.1080p.BluRay.x264"},
		{Title: "Inception.2010.1080p.BluRay.x264"},
		{Title: "The.Matrix.1999.720p.WEB-DL.x264"},
	}

	opts := Options{
		ExpectedTitle: "The Matrix",
		ExpectedYear:  1999,
		IsMovie:       true,
	}

	// Results() should return only passed results
	passed := Results(results, opts)

	// ResultsWithDetails() should have the same passed results
	detailed := ResultsWithDetails(results, opts)
	var detailedPassed []models.NZBResult
	for _, fr := range detailed {
		if fr.Passed {
			detailedPassed = append(detailedPassed, fr.Result)
		}
	}

	if len(passed) != len(detailedPassed) {
		t.Fatalf("Results() returned %d, ResultsWithDetails() passed %d", len(passed), len(detailedPassed))
	}

	for i := range passed {
		if passed[i].Title != detailedPassed[i].Title {
			t.Errorf("mismatch at index %d: Results=%q, WithDetails=%q", i, passed[i].Title, detailedPassed[i].Title)
		}
	}
}

// TestTargetEpisodeFiltering verifies that results for the wrong episode are rejected
// even when the season matches, including for episode numbers > 100.
func TestTargetEpisodeFiltering(t *testing.T) {
	tests := []struct {
		name          string
		title         string
		targetSeason  int
		targetEpisode int
		wantPass      bool
	}{
		// Standard case: wrong episode should be rejected
		{"wrong episode same season", "Show S01E56 1080p WEB", 1, 111, false},
		{"correct episode", "Show S01E111 1080p WEB", 1, 111, true},
		// Episode > 100 (the specific regression case — e.g. Antigang S01E111)
		{"wrong high episode", "Show S01E112 1080p", 1, 111, false},
		{"correct high episode", "Show S01E111 1080p", 1, 111, true},
		// Season packs should still pass (no episode specified in pack)
		{"season pack matching season", "Show S01 Complete 1080p", 1, 111, true},
		// Multi-episode files that span the target should pass
		{"multi-ep range covering target", "Show S01E110E115 1080p", 1, 111, true},
		{"multi-ep range not covering target", "Show S01E56E60 1080p", 1, 111, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			results := []models.NZBResult{{Title: tc.title}}
			opts := Options{
				ExpectedTitle: "Show",
				TargetSeason:  tc.targetSeason,
				TargetEpisode: tc.targetEpisode,
			}
			passed := Results(results, opts)
			got := len(passed) > 0
			if got != tc.wantPass {
				t.Errorf("title=%q targetS%02dE%02d: got pass=%v, want pass=%v", tc.title, tc.targetSeason, tc.targetEpisode, got, tc.wantPass)
			}
		})
	}
}

func TestTargetEpisodeFiltering_NonAnimeIgnoresAbsoluteNumber(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Coronation.Street.S64E154.1080p.WEB-DL"},
		{Title: "Coronation.Street.S64E153.1080p.WEB-DL"},
	}

	filtered := Results(results, Options{
		ExpectedTitle:         "Coronation Street",
		TargetSeason:          64,
		TargetEpisode:         154,
		TargetAbsoluteEpisode: 11084,
		IsAnime:               false,
	})

	if len(filtered) != 1 || filtered[0].Title != results[0].Title {
		t.Fatalf("expected only seasonal episode S64E154 to pass, got %#v", filtered)
	}
}

func TestTargetEpisodeFiltering_ExplicitEpisodeEqualToSeasonStillValidated(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Coronation Street S67E151 17Aug2026 1080"},
		{Title: "Coronation Street S67E067-Apr 9 2026-1080p mp4 subs-"},
	}

	filtered := Results(results, Options{
		ExpectedTitle:         "Coronation Street",
		ExpectedYear:          1960,
		EpisodeAirYear:        2026,
		TargetSeason:          67,
		TargetEpisode:         151,
		TargetAbsoluteEpisode: 11081,
	})

	if len(filtered) != 1 || filtered[0].Title != results[0].Title {
		t.Fatalf("expected only S67E151 to pass, got %#v", filtered)
	}
}

func TestTargetEpisodeFiltering_DateBasedSoapUsesExactAirDate(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Coronation street 18th Aug 2026 1080 (Deep71)[1337X]"},
		{Title: "Coronation street 17th Aug 2026 1080 (Deep71)[1337X]"},
		{Title: "Coronation.Street.S67E151.2026.05.18.1080p.WEB-DL"},
		{Title: "Coronation.Street.S67E151.2026.08.18.1080p.WEB-DL"},
	}

	filtered := Results(results, Options{
		ExpectedTitle:  "Coronation Street",
		ExpectedYear:   1960,
		EpisodeAirYear: 2026,
		TargetSeason:   67,
		TargetEpisode:  151,
		IsDaily:        true,
		TargetAirDate:  "2026-08-18",
	})

	if len(filtered) != 2 || filtered[0].Title != results[0].Title || filtered[1].Title != results[3].Title {
		t.Fatalf("expected only exact-date releases to pass, got %#v", filtered)
	}
}

func TestFormulaOneRoundFiltering(t *testing.T) {
	results := []models.NZBResult{
		{Title: "04.F1.2026.R01.Australian.Grand.Prix.Qualifying.F1TV.UHD.2160p.Multi.mkv"},
		{Title: "Formula.1.2026x004.R01.AustralianGP.Qualifying.F1TV.1080p.SS.mkv"},
		{Title: "Formula.1.2026x01.Pre.Season.Testing.1.F1TV.1080p.SS"},
		{Title: "Formula.1.2026x02.Pre.Season.Testing.2.F1TV.1080p.SS"},
		{Title: "Formula 1 2026x14 R01 AustralianGP Race F1TV 1080p SS"},
		{Title: "Formula1.S2026E14.Australia.Race.720p.ANTP.WEB-DL.AAC2.0.H.264-playWEB"},
		{Title: "04.Formula3.2026.R01.Australian.Race.Two.Sky.Sports.F1.UHD.2160p.mkv"},
	}

	passed := Results(results, Options{
		ExpectedTitle: "Formula 1",
		TargetSeason:  2026,
		TargetEpisode: 1,
	})

	if len(passed) != 3 {
		t.Fatalf("expected 3 Formula 1 event 1 results, got %d: %#v", len(passed), passed)
	}
	if passed[0].Title != results[0].Title {
		t.Fatalf("expected %q to pass, got %q", results[0].Title, passed[0].Title)
	}
	if passed[1].Title != results[1].Title {
		t.Fatalf("expected %q to pass, got %q", results[1].Title, passed[1].Title)
	}
	if passed[2].Title != results[2].Title {
		t.Fatalf("expected %q to pass, got %q", results[2].Title, passed[2].Title)
	}

	roundRaceResults := Results(results, Options{
		ExpectedTitle: "Formula 1",
		ExpectedYear:  1950,
		TargetSeason:  2026,
		TargetEpisode: 14,
	})

	if len(roundRaceResults) != 2 {
		t.Fatalf("expected 2 Formula 1 S2026E14 results, got %d: %#v", len(roundRaceResults), roundRaceResults)
	}
	if roundRaceResults[0].Title != results[4].Title {
		t.Fatalf("expected %q to pass, got %q", results[4].Title, roundRaceResults[0].Title)
	}
	if roundRaceResults[1].Title != results[5].Title {
		t.Fatalf("expected %q to pass, got %q", results[5].Title, roundRaceResults[1].Title)
	}
}

func TestFormulaOnePreSeasonEventTitleFiltering(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Formula1.2026.Bahrain.Pre.Season.Testing.Two.Day.One.Session.One.1080p.WEB.h264-VERUM"},
		{Title: "formula1.2026.bahrain.pre.season.testing.two.day.one.session.one.720p.WEB.H264-JFF"},
		{Title: "Formula 1 Pre Season Testing Day 1"},
		{Title: "Formula.1.2026x01.Australia.Qualifying.SkyF1UHD.4K-HLG"},
		{Title: "Formula.1.2026x01.Pre.Season.Testing.1.F1TV.1080p.SS"},
	}

	passed := Results(results, Options{
		ExpectedTitle:   "Formula 1 2026 Bahrain Pre Season Testing Day 1",
		IsMovie:         false,
		EpisodeResolver: NewSeriesEpisodeResolver(map[int]int{2026: 24}),
	})

	if len(passed) != 2 {
		t.Fatalf("expected 2 Bahrain pre-season testing results, got %d: %#v", len(passed), passed)
	}
	for i := 0; i < 2; i++ {
		if passed[i].Title != results[i].Title {
			t.Fatalf("passed[%d] = %q, want %q", i, passed[i].Title, results[i].Title)
		}
	}

	tvdbStylePassed := Results(results, Options{
		ExpectedTitle:   "Formula 1 Bahrain Pre-Season Testing Day 1",
		IsMovie:         false,
		TargetSeason:    2026,
		TargetEpisode:   1,
		EpisodeResolver: NewSeriesEpisodeResolver(map[int]int{2026: 24}),
	})

	if len(tvdbStylePassed) != 2 {
		t.Fatalf("expected 2 target-episode Bahrain pre-season testing results, got %d: %#v", len(tvdbStylePassed), tvdbStylePassed)
	}
}

func TestStrongTitleIdentityKeepsYearInReleaseTitle(t *testing.T) {
	if isStrongTitleIdentity("Godzilla 2000", "Godzilla", 0.8) {
		t.Fatal(`"Godzilla 2000" must not be a strong match for "Godzilla"`)
	}
	if !isStrongTitleIdentity("Treasure Island", "Treasure Island (2026)", 0.8) {
		t.Fatal("catalog year suffix should still be ignored")
	}
}

// German titles from metadata carry umlauts that release names spell out.
func TestResults_GermanUmlautTitle(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Harry.Potter.und.der.Orden.des.Phoenix.2007.German.DD51.DL.1080p.BluRay.VC1.REMUX-JJ"},
		{Title: "Harry.Potter.und.der.Orden.des.Phonix.2007.German.1080p.BluRay.x264-GRP"},
		{Title: "Harry.Potter.und.der.Halbblutprinz.2009.German.1080p.BluRay.x264-GRP"},
	}
	opts := Options{
		ExpectedTitle:   "Harry Potter and the Order of the Phoenix",
		ExpectedYear:    2007,
		IsMovie:         true,
		AlternateTitles: []string{"Harry Potter und der Orden des Phönix"},
	}
	filtered := Results(results, opts)
	if len(filtered) != 2 || filtered[0].Title != results[0].Title || filtered[1].Title != results[1].Title {
		t.Fatalf("filtered = %v", filtered)
	}
}

func TestGermanTransliteration(t *testing.T) {
	for in, want := range map[string]string{
		"Harry Potter und der Orden des Phönix": "Harry Potter und der Orden des Phoenix",
		"Ärger über Straße":                     "Aerger ueber Strasse",
		"Phönix":                               "Phoenix", // decomposed ö
		"Amélie":                                "Amélie",
	} {
		if got := GermanTransliteration(in); got != want {
			t.Errorf("GermanTransliteration(%q) = %q, want %q", in, got, want)
		}
	}
}

// German film series releases often carry the language tag before the year or
// the installment number inside the title.
func TestResults_GermanSeriesReleaseNames(t *testing.T) {
	results := []models.NZBResult{
		{Title: "Harry.Potter.und.der.Orden.des.Phoenix.GERMAN.2007.AC3.DVDRiP.x264-STARDUST"},
		{Title: "Harry.Potter.5.und.der.Orden.des.Phoenix.2007.German.DL.1080p.BluRay.x264-oWn"},
		{Title: "Harry.Potter.5.und.der.Orden.des.Phoenix.German.DL.2007.1080p.BluRay.x264-WARNER"},
	}
	opts := Options{
		ExpectedTitle:   "Harry Potter and the Order of the Phoenix",
		ExpectedYear:    2007,
		IsMovie:         true,
		AlternateTitles: []string{"Harry Potter 5", "Harry Potter Year 5", "Harry Potter und der Orden des Phönix"},
	}
	if filtered := Results(results, opts); len(filtered) != len(results) {
		t.Fatalf("filtered = %v", filtered)
	}
}

func TestHasInsertedSequelNumber(t *testing.T) {
	for _, tc := range []struct {
		parsed, expected string
		want             bool
	}{
		{"harry potter 5 und der orden des phoenix", "harry potter und der orden des phoenix", true},
		{"mission impossible 4 phantom protokoll", "mission impossible phantom protokoll", true},
		{"rocky 2", "rocky", false},                   // a trailing number is another film
		{"2 fast 2 furious", "fast 2 furious", false}, // the number leads the title
		{"ocean 12 heist", "ocean 12 heist", false},
		{"harry potter 5 und der orden des phoenix", "harry potter und der halbblutprinz", false},
	} {
		if got := hasInsertedSequelNumber(tc.parsed, tc.expected); got != tc.want {
			t.Errorf("hasInsertedSequelNumber(%q, %q) = %v, want %v", tc.parsed, tc.expected, got, tc.want)
		}
	}
}

// Language words in the title itself are not a language tag.
func TestResults_LanguageWordInTitle(t *testing.T) {
	for _, tc := range []struct {
		title, expected string
		year            int
	}{
		{"The.French.Dispatch.GERMAN.2021.1080p.BluRay.x264-GRP", "The French Dispatch", 2021},
		{"French.Kiss.GERMAN.1995.1080p.BluRay.x264-GRP", "French Kiss", 1995},
		{"The.French.Connection.1971.German.DL.1080p.BluRay.x264-GRP", "The French Connection", 1971},
	} {
		filtered := Results([]models.NZBResult{{Title: tc.title}}, Options{ExpectedTitle: tc.expected, ExpectedYear: tc.year, IsMovie: true})
		if len(filtered) != 1 {
			t.Errorf("%s rejected for %q", tc.title, tc.expected)
		}
	}
}

func TestStrongTitleIdentityElidedApostrophe(t *testing.T) {
	if !isStrongTitleIdentity("Harry Potter à l école des sorciers", "Harry Potter à l'école des sorciers", 0.9) {
		t.Fatal("elided apostrophe written as a separator should keep a strong title identity")
	}
	if isStrongTitleIdentity("Harry Potter et la chambre des secrets", "Harry Potter à l'école des sorciers", 0.5) {
		t.Fatal("different title must stay loose")
	}
}
