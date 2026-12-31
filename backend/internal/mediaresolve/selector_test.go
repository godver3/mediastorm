package mediaresolve

import (
	"fmt"
	"strings"
	"testing"
)

// =============================================================================
// Daily Show Date Matching Tests
// =============================================================================

func TestParseDailyDate(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantYear  int
		wantMonth int
		wantDay   int
		wantOk    bool
	}{
		// Standard scene release formats
		{"Dot separated", "The.Daily.Show.2026.01.22.Alexandria.Stapleton.mkv", 2026, 1, 22, true},
		{"Hyphen separated", "The-Daily-Show-2026-01-22-Guest.mkv", 2026, 1, 22, true},
		{"Space separated", "The Daily Show 2026 01 22 Guest.mkv", 2026, 1, 22, true},
		{"Mixed separators", "The.Daily.Show.2026-01-22.Guest.mkv", 2026, 1, 22, true},
		{"Underscore separated", "Dateline.NBC.2026_05_16.1080p.WEB.h264.mkv", 2026, 5, 16, true},
		{"Non-padded month day", "Dateline.NBC.2026.5.6.1080p.WEB.h264.mkv", 2026, 5, 6, true},

		// Different date positions
		{"Date at start", "2026.01.22.The.Daily.Show.mkv", 2026, 1, 22, true},
		{"Date in middle", "Show.Name.2026.01.22.Episode.Title.1080p.mkv", 2026, 1, 22, true},
		{"Date at end", "The.Daily.Show.1080p.2026.01.22.mkv", 2026, 1, 22, true},

		// Edge cases - valid dates
		{"January 1st", "Show.2026.01.01.mkv", 2026, 1, 1, true},
		{"December 31st", "Show.2026.12.31.mkv", 2026, 12, 31, true},
		{"Leap year Feb 29", "Show.2024.02.29.mkv", 2024, 2, 29, true},

		// Edge cases - should NOT match
		{"No date", "The.Daily.Show.S31E11.mkv", 0, 0, 0, false},
		{"Year only", "Show.2026.mkv", 0, 0, 0, false},
		{"Invalid month 13", "Show.2026.13.01.mkv", 0, 0, 0, false},
		{"Invalid month 0", "Show.2026.00.15.mkv", 0, 0, 0, false},
		{"Invalid day 32", "Show.2026.01.32.mkv", 0, 0, 0, false},
		{"Invalid day 0", "Show.2026.01.00.mkv", 0, 0, 0, false},
		{"Year too old", "Show.1899.01.15.mkv", 0, 0, 0, false},
		{"Year too future", "Show.2101.01.15.mkv", 0, 0, 0, false},
		{"Empty string", "", 0, 0, 0, false},
		{"Resolution looks like date", "Show.1080.720.480.mkv", 0, 0, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotYear, gotMonth, gotDay, gotOk := ParseDailyDate(tt.input)
			if gotOk != tt.wantOk {
				t.Errorf("ParseDailyDate(%q) ok = %v, want %v", tt.input, gotOk, tt.wantOk)
			}
			if gotYear != tt.wantYear {
				t.Errorf("ParseDailyDate(%q) year = %d, want %d", tt.input, gotYear, tt.wantYear)
			}
			if gotMonth != tt.wantMonth {
				t.Errorf("ParseDailyDate(%q) month = %d, want %d", tt.input, gotMonth, tt.wantMonth)
			}
			if gotDay != tt.wantDay {
				t.Errorf("ParseDailyDate(%q) day = %d, want %d", tt.input, gotDay, tt.wantDay)
			}
		})
	}
}

func TestDatesMatchWithTolerance(t *testing.T) {
	tests := []struct {
		name          string
		fileDate      string
		targetDate    string
		toleranceDays int
		want          bool
	}{
		// Exact match (tolerance 0)
		{"Exact match", "2026-01-22", "2026-01-22", 0, true},
		{"Different day exact", "2026-01-21", "2026-01-22", 0, false},

		// Tolerance of 1 day
		{"One day before", "2026-01-21", "2026-01-22", 1, true},
		{"One day after", "2026-01-23", "2026-01-22", 1, true},
		{"Exact with tolerance", "2026-01-22", "2026-01-22", 1, true},
		{"Two days off", "2026-01-20", "2026-01-22", 1, false},

		// Tolerance of 2 days
		{"Two days before", "2026-01-20", "2026-01-22", 2, true},
		{"Two days after", "2026-01-24", "2026-01-22", 2, true},
		{"Three days off", "2026-01-19", "2026-01-22", 2, false},

		// Month boundary
		{"End of month", "2026-01-31", "2026-02-01", 1, true},
		{"Start of month", "2026-02-01", "2026-01-31", 1, true},

		// Year boundary - NOTE: Current implementation uses simple day math,
		// so year boundaries don't work with tolerance. This is acceptable
		// since we use exact matching (tolerance 0) for daily shows.
		{"End of year same year", "2026-12-30", "2026-12-31", 1, true},
		{"Different years", "2025-12-31", "2026-01-01", 1, false}, // Known limitation

		// Invalid inputs
		{"Empty file date", "", "2026-01-22", 0, false},
		{"Empty target date", "2026-01-22", "", 0, false},
		{"Invalid file format", "2026/01/22", "2026-01-22", 0, false},
		{"Invalid target format", "2026-01-22", "2026/01/22", 0, false},
		{"Incomplete date", "2026-01", "2026-01-22", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DatesMatchWithTolerance(tt.fileDate, tt.targetDate, tt.toleranceDays)
			if got != tt.want {
				t.Errorf("DatesMatchWithTolerance(%q, %q, %d) = %v, want %v",
					tt.fileDate, tt.targetDate, tt.toleranceDays, got, tt.want)
			}
		})
	}
}

func TestCandidateMatchesDailyDate(t *testing.T) {
	tests := []struct {
		name          string
		candidate     string
		targetAirDate string
		toleranceDays int
		want          bool
	}{
		// Exact match cases
		{"Exact date match", "The.Daily.Show.2026.01.22.Guest.mkv", "2026-01-22", 0, true},
		{"Different format same date", "The-Daily-Show-2026-01-22.mkv", "2026-01-22", 0, true},
		{"Underscore date same date", "Dateline.NBC.2026_05_16.1080p.WEB.h264-GROUP", "2026-05-16", 0, true},
		{"Non-padded date same date", "Dateline.NBC.2026.5.16.1080p.WEB.h264-GROUP", "2026-05-16", 0, true},
		{"Ordinal human date", "Coronation street 18th Aug 2026 1080 (Deep71)[1337X]", "2026-08-18", 0, true},
		{"Compact human date", "Coronation Street 17Aug2026 1080", "2026-08-17", 0, true},
		{"Compact numeric date", "Coronation Street_20260817_20302100.mp4", "2026-08-17", 0, true},
		{"Compact numeric wrong date", "Coronation Street_20260814_20302100.mp4", "2026-08-17", 0, false},
		{"Wrong ordinal human date", "Coronation street 17th Aug 2026 1080 (Deep71)[1337X]", "2026-08-18", 0, false},

		// Wrong date (exact match required)
		{"Wrong date", "The.Daily.Show.2026.01.21.Guest.mkv", "2026-01-22", 0, false},
		{"Day before", "The.Daily.Show.2026.01.21.mkv", "2026-01-22", 0, false},
		{"Day after", "The.Daily.Show.2026.01.23.mkv", "2026-01-22", 0, false},

		// With tolerance
		{"Day before with tolerance", "The.Daily.Show.2026.01.21.mkv", "2026-01-22", 1, true},
		{"Day after with tolerance", "The.Daily.Show.2026.01.23.mkv", "2026-01-22", 1, true},

		// Real-world examples
		{"Real release name", "The.Daily.Show.2026.01.22.Alexandria.Stapleton.1080p.WEB.h264-EDITH.mkv", "2026-01-22", 0, true},
		{"Simu Liu episode", "The.Daily.Show.2026.01.21.Simu.Liu.1080p.WEB.h264-EDITH.mkv", "2026-01-22", 0, false},
		{"Simu Liu with tolerance", "The.Daily.Show.2026.01.21.Simu.Liu.1080p.WEB.h264-EDITH.mkv", "2026-01-22", 1, true},

		// Edge cases
		{"No date in filename", "The.Daily.Show.S31E11.mkv", "2026-01-22", 0, false},
		{"Empty target date", "The.Daily.Show.2026.01.22.mkv", "", 0, false},
		{"Empty candidate", "", "2026-01-22", 0, false},

		// Other daily shows
		{"Colbert", "The.Late.Show.with.Stephen.Colbert.2026.01.22.mkv", "2026-01-22", 0, true},
		{"Jimmy Fallon", "The.Tonight.Show.Starring.Jimmy.Fallon.2026.01.22.mkv", "2026-01-22", 0, true},
		{"John Oliver", "Last.Week.Tonight.with.John.Oliver.2026.01.19.mkv", "2026-01-19", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CandidateMatchesDailyDate(tt.candidate, tt.targetAirDate, tt.toleranceDays)
			if got != tt.want {
				t.Errorf("CandidateMatchesDailyDate(%q, %q, %d) = %v, want %v",
					tt.candidate, tt.targetAirDate, tt.toleranceDays, got, tt.want)
			}
		})
	}
}

func TestSelectBestCandidate_DailyShow(t *testing.T) {
	// Test daily show file selection with date-based matching
	candidates := []Candidate{
		{Label: "/The.Daily.Show.2026.01.21.Simu.Liu.1080p.WEB.h264-EDITH.mkv", Priority: 1},
		{Label: "/The.Daily.Show.2026.01.22.Alexandria.Stapleton.1080p.WEB.h264-EDITH.mkv", Priority: 1},
		{Label: "/The.Daily.Show.2026.01.23.Guest.1080p.WEB.h264-EDITH.mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:  "The Daily Show 2026 01 22 Alexandria Stapleton",
		TargetSeason:  31,
		TargetEpisode: 11,
		IsDaily:       true,
		TargetAirDate: "2026-01-22",
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	if idx != 1 {
		t.Errorf("SelectBestCandidate returned index %d, want 1 (Jan 22 episode)", idx)
	}
	if reason == "" {
		t.Error("SelectBestCandidate returned empty reason")
	}
	t.Logf("Selection reason: %s", reason)
}

func TestSelectBestCandidate_DailyShowRejectsWrongDate(t *testing.T) {
	// Should reject when date doesn't match (using exact match, no tolerance)
	candidates := []Candidate{
		{Label: "/The.Daily.Show.2026.01.21.Simu.Liu.1080p.WEB.h264-EDITH.mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:  "The Daily Show 2026 01 22 Alexandria Stapleton",
		TargetSeason:  31,
		TargetEpisode: 11,
		IsDaily:       true,
		TargetAirDate: "2026-01-22", // Looking for Jan 22, but file is Jan 21
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	if idx != -1 {
		t.Errorf("SelectBestCandidate should have rejected (idx=-1), got idx=%d", idx)
	}
	if reason == "" {
		t.Error("SelectBestCandidate should have returned a rejection reason")
	}
	t.Logf("Rejection reason: %s", reason)
}

func TestSelectBestCandidate_DailyShowWithMultipleFiles(t *testing.T) {
	// Pack with multiple episodes - should select correct date
	candidates := []Candidate{
		{Label: "/Sample/the.daily.show.2026.01.22.sample.mkv", Priority: 1},
		{Label: "/The.Daily.Show.2026.01.20.Guest1.mkv", Priority: 1},
		{Label: "/The.Daily.Show.2026.01.21.Guest2.mkv", Priority: 1},
		{Label: "/The.Daily.Show.2026.01.22.Guest3.mkv", Priority: 1},
		{Label: "/The.Daily.Show.2026.01.23.Guest4.mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:  "The Daily Show January 2026 Pack",
		TargetSeason:  31,
		TargetEpisode: 11,
		IsDaily:       true,
		TargetAirDate: "2026-01-22",
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	// Should select index 3 (Jan 22 main file, not sample)
	if idx != 3 {
		t.Errorf("SelectBestCandidate returned index %d, want 3 (Jan 22 episode, not sample)", idx)
	}
	t.Logf("Selection reason: %s", reason)
}

func TestParseAbsoluteEpisodeNumber(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		wantEp int
		wantOk bool
	}{
		// SubsPlease format (most common anime release format)
		{"SubsPlease standard", "[SubsPlease] One Piece - 1153 (1080p) [HASH].mkv", 1153, true},
		{"SubsPlease 3-digit", "[SubsPlease] Anime - 042 (1080p).mkv", 42, true},
		{"SubsPlease 2-digit", "[SubsPlease] Anime - 01 (720p).mkv", 1, true},
		{"SubsPlease with version", "[SubsPlease] One Piece - 1153v2 (1080p).mkv", 1153, true},

		// Erai-raws format
		{"Erai-raws standard", "[Erai-raws] One Piece - 1153 [1080p].mkv", 1153, true},
		{"Erai-raws multiple audio", "[Erai-raws] Anime - 42 [1080p][Multiple Subtitle].mkv", 42, true},

		// Other common fansub formats
		{"Judas format", "[Judas] Anime - 100 [1080p][HEVC].mkv", 100, true},
		{"Generic group", "[Group] Anime Title - 0042 [720p].mkv", 42, true},
		{"Underscore separator", "Anime_-_1153_[1080p].mkv", 1153, true},

		// Episode keyword formats
		{"Episode keyword", "Anime Episode 1153 [1080p].mkv", 1153, true},
		{"Episode keyword lowercase", "anime episode 42.mkv", 42, true},
		{"Ep dot format", "Anime Ep.1153 [720p].mkv", 1153, true},
		{"Ep space format", "Anime Ep 42 [1080p].mkv", 42, true},
		{"Ep no space", "Anime Ep42 [720p].mkv", 42, true},

		// Hash format
		{"Hash format", "Anime #1153 [1080p].mkv", 1153, true},
		{"Hash with space", "Anime # 042 [720p].mkv", 42, true},

		// Edge cases - should NOT match
		{"Resolution only 1080p", "Anime [1080p].mkv", 0, false},
		{"Resolution only 720p", "Anime [720p].mkv", 0, false},
		{"Resolution only 480p", "Anime [480p].mkv", 0, false},
		{"Year in parentheses", "Anime (2024) [1080p].mkv", 0, false},
		{"Year in brackets", "Anime [2024] [1080p].mkv", 0, false},
		{"Checksum hash", "Anime [ABCD1234].mkv", 0, false},
		{"No episode number", "Anime Title [1080p].mkv", 0, false},
		{"Empty string", "", 0, false},

		// SXXEXX format with 2-digit episode should NOT be parsed as absolute
		{"SXXEXX format 2-digit", "Anime S01E42 [1080p].mkv", 0, false},
		{"SXXeXX format 2-digit", "Anime S22E68 [1080p].mkv", 0, false},

		// S01ENNNN format (anime using absolute episode in S01E format)
		// This is common for long-running anime where releases use S01E1153 instead of S22E68
		{"S01E with 4-digit episode", "One Piece S01E1153 The Episode Title [1080p].mkv", 1153, true},
		{"Current season with 4-digit absolute episode", "One Piece S23E1174 1080p.mkv", 1174, true},
		{"S01E with 3-digit episode", "Anime S01E123 [1080p].mkv", 123, true},
		{"s01e lowercase", "anime s01e1000 [720p].mkv", 1000, true},
		{"S01E at end of filename", "One.Piece.S01E1153.REPACK.1080p.mkv", 1153, true},

		// BD/DVD release formats
		{"BD release", "[Group] Anime - 1153 [BD][1080p].mkv", 1153, true},
		{"DVD release", "[Group] Anime - 42 [DVD][480p].mkv", 42, true},

		// Special cases
		{"Episode with hyphen separator", "One Piece - 1063 - Some Title [1080p].mkv", 1063, true},
		{"Episode at end", "Anime Title - 999 [FIN].mkv", 999, true},
		{"Four digit episode", "Long Running Anime - 1234 [1080p].mkv", 1234, true},

		// Standalone E## format (anime without season prefix)
		{"Standalone E01 with quote", "[OZC]RahXephon E01 'Invasion of the Capital' [720p].mkv", 1, true},
		{"Standalone E01 with space", "Anime E01 Title.mkv", 1, true},
		{"Standalone E42 in brackets", "[Group] Anime [E42] [1080p].mkv", 42, true},
		{"Standalone E123", "Show E123 - The Episode.mkv", 123, true},
		{"Lowercase e05", "anime e05.mkv", 5, true},
		// Standalone E## should NOT match S01E01 (already tested above as should not parse)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotEp, gotOk := ParseAbsoluteEpisodeNumber(tt.input)
			if gotOk != tt.wantOk {
				t.Errorf("ParseAbsoluteEpisodeNumber(%q) ok = %v, want %v", tt.input, gotOk, tt.wantOk)
			}
			if gotEp != tt.wantEp {
				t.Errorf("ParseAbsoluteEpisodeNumber(%q) ep = %d, want %d", tt.input, gotEp, tt.wantEp)
			}
		})
	}
}

func TestCandidateMatchesAbsoluteEpisode(t *testing.T) {
	tests := []struct {
		name      string
		candidate string
		targetEp  int
		want      bool
	}{
		// Matching cases
		{"SubsPlease match", "[SubsPlease] One Piece - 1153 (1080p).mkv", 1153, true},
		{"Erai-raws match", "[Erai-raws] Anime - 42 [1080p].mkv", 42, true},
		{"Episode keyword match", "Anime Episode 100 [1080p].mkv", 100, true},

		// Standalone E## format (anime without season prefix)
		{"RahXephon E01 format", "[OZC]RahXephon E01 'Invasion of the Capital' [720p].mkv", 1, true},
		{"Standalone E05", "Anime E05 Title.mkv", 5, true},

		// S01ENNNN format (anime using absolute episode in S01E format)
		{"S01E1153 format", "One Piece S01E1153 Title [1080p].mkv", 1153, true},
		{"S01E format dotted", "One.Piece.S01E1153.REPACK.1080p.mkv", 1153, true},
		{"s01e lowercase", "anime.s01e0999.mkv", 999, true},

		// Non-matching cases
		{"Wrong episode", "[SubsPlease] One Piece - 1152 (1080p).mkv", 1153, false},
		{"No episode number", "Anime [1080p].mkv", 1153, false},
		{"Zero target", "[SubsPlease] Anime - 42 (1080p).mkv", 0, false},
		{"Negative target", "[SubsPlease] Anime - 42 (1080p).mkv", -1, false},

		// Resolution should not match
		{"Resolution as episode", "Anime [1080p].mkv", 1080, false},
		{"Year as episode", "Anime (2024) [1080p].mkv", 2024, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CandidateMatchesAbsoluteEpisode(tt.candidate, tt.targetEp)
			if got != tt.want {
				t.Errorf("CandidateMatchesAbsoluteEpisode(%q, %d) = %v, want %v", tt.candidate, tt.targetEp, got, tt.want)
			}
		})
	}
}

func TestCandidateMatchesEpisode(t *testing.T) {
	tests := []struct {
		name      string
		candidate string
		target    EpisodeCode
		want      bool
	}{
		// Standard SXXEXX format
		{"Standard S01E01", "Show.S01E01.1080p.mkv", EpisodeCode{Season: 1, Episode: 1}, true},
		{"Standard S22E68", "Show.S22E68.720p.mkv", EpisodeCode{Season: 22, Episode: 68}, true},
		{"Lowercase sxxexx", "show.s01e05.mkv", EpisodeCode{Season: 1, Episode: 5}, true},
		{"With spaces", "Show S01 E05 1080p.mkv", EpisodeCode{Season: 1, Episode: 5}, true},
		{"Dotted S2.Ep1", "[S02] Ms.Rachel [CUK]/[S2.Ep1] Ms. Rachel - Learn Zoo Animals - [CUK].mp4", EpisodeCode{Season: 2, Episode: 1}, true},
		{"Dotted S2.Ep1 wrong ep", "[S02] Ms.Rachel [CUK]/[S2.Ep2] Ms. Rachel - Learn Farm Animals - [CUK].mp4", EpisodeCode{Season: 2, Episode: 1}, false},
		{"Dotted S02.E01", "Show.S02.E01.1080p.mkv", EpisodeCode{Season: 2, Episode: 1}, true},

		// Portuguese/Spanish T (Temporada) season marker
		{"Temporada middle dot", "🎬 Aeroporto Area Restrita\n🥏 T07·E09\n🌊 Azure\n🌎 Português", EpisodeCode{Season: 7, Episode: 9}, true},
		{"Temporada compact", "Serie.T07E09.1080p.mkv", EpisodeCode{Season: 7, Episode: 9}, true},
		{"Temporada wrong episode", "🥏 T07·E10", EpisodeCode{Season: 7, Episode: 9}, false},
		{"Word ending in t is not a season", "Show Part2 E05.mkv", EpisodeCode{Season: 2, Episode: 5}, false},

		// Alternative episode patterns (assuming season)
		{"Ep format in season pack", "Ep.05.mkv", EpisodeCode{Season: 1, Episode: 5}, true},
		{"Episode keyword", "Episode 10.mkv", EpisodeCode{Season: 1, Episode: 10}, true},

		// Non-matching cases
		{"Wrong season", "Show.S02E01.mkv", EpisodeCode{Season: 1, Episode: 1}, false},
		{"Wrong episode", "Show.S01E02.mkv", EpisodeCode{Season: 1, Episode: 1}, false},
		{"No episode info", "Show.1080p.mkv", EpisodeCode{Season: 1, Episode: 1}, false},

		// Multi-season batch: Season 2 files should NOT match S01E02
		{"Season 02 dir - wrong season", "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 05.mkv", EpisodeCode{Season: 1, Episode: 2}, false},
		{"Season 02 dir - episode matches but wrong season", "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 02.mkv", EpisodeCode{Season: 1, Episode: 2}, false},
		{"Season 02 dir - ep 01", "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 01.mkv", EpisodeCode{Season: 1, Episode: 1}, false},
		// Season 1 files (no Season indicator) should still match
		{"Season 1 bare ep match", "/[Anime Time] Record Of Ragnarok/02[Anime Time] Record Of Ragnarok - 02.mkv", EpisodeCode{Season: 1, Episode: 2}, true},
		{"Season 1 dir with indicator", "/Show Season 01/Show - 02.mkv", EpisodeCode{Season: 1, Episode: 2}, true},
		// parseEpisodeNumber should skip "Season 02" as episode number
		{"Season number not episode", "/Show Season 02 - 05.mkv", EpisodeCode{Season: 1, Episode: 5}, false},

		// Decimal numbers in filenames should NOT match (e.g., "1.28" is not episode 1)
		{"Decimal version not episode", "/36 - 1.28.mkv", EpisodeCode{Season: 1, Episode: 1}, false},
		// Slash-prefixed episode numbers should match (e.g., "/01 - Rebirth.mkv")
		{"Slash prefix ep match", "/01 - Rebirth.mkv", EpisodeCode{Season: 1, Episode: 1}, true},

		// Zero-padded 3-digit SxxExx (anime packs like Inuyasha Reza BD)
		// Bug: \d{1,2} made S01E010 parse as S01E01 and S01E001 as S01E00.
		{"3-digit pad S01E001 is ep 1", "[Reza] Inuyasha/[Reza] - Inuyasha - S01E001 (001).mkv", EpisodeCode{Season: 1, Episode: 1}, true},
		{"3-digit pad S01E010 is not ep 1", "[Reza] Inuyasha/[Reza] - Inuyasha - S01E010 (010).mkv", EpisodeCode{Season: 1, Episode: 1}, false},
		{"3-digit pad S01E010 is ep 10", "[Reza] Inuyasha/[Reza] - Inuyasha - S01E010 (010).mkv", EpisodeCode{Season: 1, Episode: 10}, true},
		{"3-digit pad S01E019 is not ep 1", "[Reza] - Inuyasha - S01E019 (019).mkv", EpisodeCode{Season: 1, Episode: 1}, false},
		{"3-digit pad S01E002 is ep 2", "[Reza] - Inuyasha - S01E002 (002).mkv", EpisodeCode{Season: 1, Episode: 2}, true},
		{"3-digit bare paren ep", "[Reza] - Inuyasha - S01E001 (001).mkv", EpisodeCode{Season: 1, Episode: 1}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CandidateMatchesEpisode(tt.candidate, tt.target)
			if got != tt.want {
				t.Errorf("CandidateMatchesEpisode(%q, S%02dE%02d) = %v, want %v",
					tt.candidate, tt.target.Season, tt.target.Episode, got, tt.want)
			}
		})
	}
}

func TestSelectBestCandidate_AbsoluteEpisode(t *testing.T) {
	// Test that absolute episode matching works when SXXEXX fails
	candidates := []Candidate{
		{Label: "/[SubsPlease] One Piece - 1152 (1080p).mkv", Priority: 1},
		{Label: "/[SubsPlease] One Piece - 1153 (1080p).mkv", Priority: 1},
		{Label: "/[SubsPlease] One Piece - 1154 (1080p).mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:          "[SubsPlease] One Piece - 1153 (1080p)",
		TargetSeason:          22,
		TargetEpisode:         68,
		AbsoluteEpisodeNumber: 1153,
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	if idx != 1 {
		t.Errorf("SelectBestCandidate returned index %d, want 1 (episode 1153)", idx)
	}
	if reason == "" {
		t.Error("SelectBestCandidate returned empty reason")
	}
	t.Logf("Selection reason: %s", reason)
}

func TestSelectBestCandidate_SeasonPackWithAbsolute(t *testing.T) {
	// Season pack where files use absolute numbering
	candidates := []Candidate{
		{Label: "/One Piece - 1150 [BD][1080p].mkv", Priority: 1},
		{Label: "/One Piece - 1151 [BD][1080p].mkv", Priority: 1},
		{Label: "/One Piece - 1152 [BD][1080p].mkv", Priority: 1},
		{Label: "/One Piece - 1153 [BD][1080p].mkv", Priority: 1},
		{Label: "/One Piece - 1154 [BD][1080p].mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:          "One Piece Season 22 BD",
		TargetSeason:          22,
		TargetEpisode:         68,
		AbsoluteEpisodeNumber: 1153,
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	if idx != 3 {
		t.Errorf("SelectBestCandidate returned index %d, want 3 (episode 1153)", idx)
	}
	t.Logf("Selection reason: %s", reason)
}

func TestSelectBestCandidate_RejectsWrongEpisode(t *testing.T) {
	// Should reject when neither SXXEXX nor absolute episode matches
	candidates := []Candidate{
		{Label: "/One Piece - 1063 (1080p).mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:          "[SubsPlease] One Piece - 1063 (1080p)",
		TargetSeason:          22,
		TargetEpisode:         68,
		AbsoluteEpisodeNumber: 1153, // Looking for 1153, but file is 1063
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	if idx != -1 {
		t.Errorf("SelectBestCandidate should have rejected (idx=-1), got idx=%d", idx)
	}
	if reason == "" {
		t.Error("SelectBestCandidate should have returned a rejection reason")
	}
	t.Logf("Rejection reason: %s", reason)
}

func TestSelectBestCandidate_StandardSXXEXX(t *testing.T) {
	// Standard SXXEXX matching should still work
	candidates := []Candidate{
		{Label: "/Show.S01E01.1080p.mkv", Priority: 1},
		{Label: "/Show.S01E02.1080p.mkv", Priority: 1},
		{Label: "/Show.S01E03.1080p.mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:  "Show S01E02",
		TargetSeason:  1,
		TargetEpisode: 2,
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	if idx != 1 {
		t.Errorf("SelectBestCandidate returned index %d, want 1 (S01E02)", idx)
	}
	t.Logf("Selection reason: %s", reason)
}

func TestSelectBestCandidate_NoAbsoluteWhenSXXEXXMatches(t *testing.T) {
	// When SXXEXX matches, should use that even if absolute is also provided
	candidates := []Candidate{
		{Label: "/Show.S01E01.1080p.mkv", Priority: 1},
		{Label: "/Show.S01E02.1080p.mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:          "Show S01E02",
		TargetSeason:          1,
		TargetEpisode:         2,
		AbsoluteEpisodeNumber: 999, // This shouldn't affect selection when SXXEXX works
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	if idx != 1 {
		t.Errorf("SelectBestCandidate returned index %d, want 1", idx)
	}
	t.Logf("Selection reason: %s", reason)
}

func TestSelectBestCandidate_ZeroPaddedThreeDigitSxxExx(t *testing.T) {
	// Exact reproduction of the Inuyasha Reza pack bug:
	// Files are named S01E001..S01E027. Target S01E01 was matching S01E010-S01E019
	// because episodeCodePattern only captured \d{1,2} (prefix of 010 → 01).
	candidates := []Candidate{
		{Label: "[Reza] Inuyasha/[Reza] - Inuyasha - S01E001 (001).mkv", Priority: 1},
		{Label: "[Reza] Inuyasha/[Reza] - Inuyasha - S01E002 (002).mkv", Priority: 1},
		{Label: "[Reza] Inuyasha/[Reza] - Inuyasha - S01E009 (009).mkv", Priority: 1},
		{Label: "[Reza] Inuyasha/[Reza] - Inuyasha - S01E010 (010).mkv", Priority: 1},
		{Label: "[Reza] Inuyasha/[Reza] - Inuyasha - S01E011 (011).mkv", Priority: 1},
		{Label: "[Reza] Inuyasha/[Reza] - Inuyasha - S01E019 (019).mkv", Priority: 1},
		{Label: "[Reza] Inuyasha/[Reza] - Inuyasha - S01E020 (020).mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:          "[Reza] Inuyasha S1 (001-027) [BDRip 1080p HEVC FLAC] (Dual Audio)",
		TargetSeason:          1,
		TargetEpisode:         1,
		AbsoluteEpisodeNumber: 1,
		TargetEpisodeCode:     "S01E01",
	}

	idx, reason := SelectBestCandidate(candidates, hints)
	if idx != 0 {
		got := ""
		if idx >= 0 && idx < len(candidates) {
			got = candidates[idx].Label
		}
		t.Errorf("SelectBestCandidate returned index %d (%q), want 0 (S01E001); reason=%s", idx, got, reason)
	}
	t.Logf("Selection reason: %s", reason)

	// Also ensure looking for ep 10 picks S01E010, not S01E001
	hints.TargetEpisode = 10
	hints.AbsoluteEpisodeNumber = 10
	hints.TargetEpisodeCode = "S01E10"
	idx, reason = SelectBestCandidate(candidates, hints)
	if idx != 3 {
		got := ""
		if idx >= 0 && idx < len(candidates) {
			got = candidates[idx].Label
		}
		t.Errorf("SelectBestCandidate for E10 returned index %d (%q), want 3 (S01E010); reason=%s", idx, got, reason)
	}
}

func TestSelectBestCandidate_MultiSeasonBatch(t *testing.T) {
	// Exact reproduction of the Record of Ragnarok bug:
	// Torrent has Season 1 (12 eps) + Season 2 (10 eps) in separate directories.
	// Target is S01E02 but the selector was picking S02E05 because "Season 02"
	// was being parsed as episode number 2.
	candidates := []Candidate{
		{Label: "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 05.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok/02[Anime Time] Record Of Ragnarok - 02.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok/03[Anime Time] Record Of Ragnarok - 03.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok/04[Anime Time] Record Of Ragnarok - 04.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok/05[Anime Time] Record Of Ragnarok - 05.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 01.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 02.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 03.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok Season 02/[Anime Time] Record Of Ragnarok Season 02 - 04.mkv", Priority: 1},
		{Label: "/[Anime Time] Record Of Ragnarok/01[Anime Time] Record Of Ragnarok - 01.mkv", Priority: 1},
	}

	hints := SelectionHints{
		ReleaseTitle:  "[Anime Time] Record Of Ragnarok (Season 01+ Season 02 (Part1)) [NF] [Dual Audio] [1080p][HEVC 10bit x265][AAC][Multi Sub] [Batch] (Shuumatsu no Walküre, Shuumatsu no Valkyrie)",
		TargetSeason:  1,
		TargetEpisode: 2,
	}

	idx, reason := SelectBestCandidate(candidates, hints)

	// Should select index 1: the S01E02 file, NOT the S02E05 file
	if idx != 1 {
		t.Errorf("SelectBestCandidate returned index %d (%q), want 1 (S01E02 file)", idx, candidates[idx].Label)
	}
	t.Logf("Selection reason: %s", reason)
}

func TestTokenizeParts(t *testing.T) {
	tests := []struct {
		name  string
		parts []string
		want  int // expected token count
	}{
		{"Simple name", []string{"One Piece"}, 2},
		{"With numbers", []string{"One Piece 1153"}, 3},
		{"With special chars", []string{"[SubsPlease] One Piece - 1153"}, 4},
		{"Empty string", []string{""}, 0},
		{"Multiple parts", []string{"Part1", "Part2"}, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TokenizeParts(tt.parts...)
			if len(got) != tt.want {
				t.Errorf("TokenizeParts(%v) returned %d tokens, want %d", tt.parts, len(got), tt.want)
			}
		})
	}
}

func TestNormalizeReleasePart(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"Simple filename", "Show.S01E01.mkv", "Show.S01E01"},
		{"With path", "/path/to/Show.S01E01.mkv", "Show.S01E01"},
		{"Windows path", "C:\\path\\to\\Show.S01E01.mkv", "Show.S01E01"},
		{"No extension", "Show.S01E01", "Show.S01E01"},
		{"Empty string", "", ""},
		{"Whitespace", "  ", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NormalizeReleasePart(tt.input)
			if got != tt.want {
				t.Errorf("NormalizeReleasePart(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestExtractEpisodeCode(t *testing.T) {
	tests := []struct {
		name       string
		parts      []string
		wantSeason int
		wantEp     int
		wantOk     bool
	}{
		{"Standard SXXEXX", []string{"Show.S01E05.mkv"}, 1, 5, true},
		{"Lowercase", []string{"show.s02e10.mkv"}, 2, 10, true},
		{"With spaces", []string{"Show S03 E15"}, 3, 15, true},
		{"Temporada", []string{"🥏 T07·E09"}, 7, 9, true},
		{"SXXEXX preferred over Temporada", []string{"Show.S02E03.T07E09"}, 2, 3, true},
		{"Dotted S2.Ep1", []string{"[S2.Ep1] Show.mp4"}, 2, 1, true},
		{"Season folder is not an episode", []string{"[S02] Show [CUK]"}, 0, 0, false},
		{"Season then Extras", []string{"Show.S02.Extras.mkv"}, 0, 0, false},
		{"No match", []string{"Show.1080p.mkv"}, 0, 0, false},
		{"Empty", []string{""}, 0, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ExtractEpisodeCode(tt.parts...)
			if ok != tt.wantOk {
				t.Errorf("ExtractEpisodeCode(%v) ok = %v, want %v", tt.parts, ok, tt.wantOk)
			}
			if got.Season != tt.wantSeason || got.Episode != tt.wantEp {
				t.Errorf("ExtractEpisodeCode(%v) = S%02dE%02d, want S%02dE%02d",
					tt.parts, got.Season, got.Episode, tt.wantSeason, tt.wantEp)
			}
		})
	}
}

func TestComputeSimilarityScore(t *testing.T) {
	tests := []struct {
		name          string
		candidateName string
		releaseTokens []string
		releaseFlat   string
		wantPositive  bool
	}{
		{
			"Matching tokens",
			"One Piece - 1153.mkv",
			[]string{"one", "piece", "1153"},
			"onepiece1153",
			true,
		},
		{
			"Partial match",
			"One Piece - 1153.mkv",
			[]string{"one", "piece"},
			"onepiece",
			true,
		},
		{
			"No match",
			"Different Show.mkv",
			[]string{"one", "piece"},
			"onepiece",
			false,
		},
		{
			"Sample file penalty",
			"Sample - One Piece.mkv",
			[]string{"one", "piece"},
			"onepiece",
			false, // Should be penalized
		},
		{
			"Extras penalty",
			"Extras - One Piece.mkv",
			[]string{"one", "piece"},
			"onepiece",
			false, // Should be penalized
		},
		{
			"Trailer file penalty",
			"Show.S01E01.Trailer.mkv",
			[]string{"show", "s01e01"},
			"shows01e01",
			false, // Should be penalized
		},
		{
			"Trailer in path penalty",
			"/Trailers/Show.S01E01.mkv",
			[]string{"show", "s01e01"},
			"shows01e01",
			false, // Should be penalized
		},
		{
			"Featurette penalty",
			"Show.Featurette.mkv",
			[]string{"show"},
			"show",
			false, // Should be penalized
		},
		{
			"Bonus penalty",
			"Bonus - Behind the Scenes.mkv",
			[]string{"show"},
			"show",
			false, // Should be penalized
		},
		{
			"Promo penalty",
			"Show.Promo.mkv",
			[]string{"show"},
			"show",
			false, // Should be penalized
		},
		{
			"Behind the scenes path penalty",
			"/Behind The Scenes/Making.Of.mkv",
			[]string{"making"},
			"making",
			false, // Should be penalized
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			score := ComputeSimilarityScore(tt.candidateName, tt.releaseTokens, tt.releaseFlat)
			if tt.wantPositive && score <= 0 {
				t.Errorf("ComputeSimilarityScore expected positive score, got %d", score)
			}
			if !tt.wantPositive && score > 0 {
				t.Errorf("ComputeSimilarityScore expected zero or negative score, got %d", score)
			}
		})
	}
}

func TestCandidateMatchesEpisodeBelowARangeFolder(t *testing.T) {
	for _, file := range []string{"video.mkv", "Show.S01E02.mkv"} {
		label := "/Show.S01E01-E03.1080p-GRP/Show.S01E02.1080p-GRP/" + file
		for episode := 1; episode <= 3; episode++ {
			if got := CandidateMatchesEpisode(label, EpisodeCode{Season: 1, Episode: episode}); got != (episode == 2) {
				t.Errorf("%q matches episode %d: %v", label, episode, got)
			}
		}
	}
	if !CandidateMatchesEpisode("/Show.S01E02.1080p-GRP/a1b2c3.mkv", EpisodeCode{Season: 1, Episode: 2}) {
		t.Error("the folder has to count if the file says nothing")
	}
}

func TestMatchesInPaths(t *testing.T) {
	for _, tt := range []struct {
		label    string
		episode  int
		want     bool // by S01Exx
		absolute bool // by number
	}{
		{"/Show.S01E10-E12-GRP/Show.S01.E11/video.mkv", 10, false, false},
		{"/Show.S01E10-E12-GRP/Show.S01.E11/video.mkv", 11, true, true},
		{"/Show S01E10-12 [x]/Show S01E11/video.mkv", 12, false, false},
		{"/[Group] Show - 10-12 [1080p]/[Group] Show - 11 [1080p]/video.mkv", 10, false, false},
		{"/[Group] Show - 10-12 [1080p]/[Group] Show - 11 [1080p]/video.mkv", 11, true, true},
		{"/[Group] Show - 10-12 [1080p]/[Group] Show - 11 [1080p]/video.mkv", 12, false, false},
		// The release is the episode, whatever its file is called.
		{"/x/Show.S01E07.1080p/show.s04e13.mkv", 7, true, false},
		{"/x/Show.S01E07-E09.1080p/show.s04e13.mkv", 7, false, false},
		// A title is no path.
		{"Шоу / Show S01E02 / S01E13", 2, true, false},
	} {
		if got := CandidateMatchesEpisode(tt.label, EpisodeCode{Season: 1, Episode: tt.episode}); got != tt.want {
			t.Errorf("CandidateMatchesEpisode(%q, %d) = %v", tt.label, tt.episode, got)
		}
		if got := CandidateMatchesAbsoluteEpisode(tt.label, tt.episode); got != tt.absolute {
			t.Errorf("CandidateMatchesAbsoluteEpisode(%q, %d) = %v", tt.label, tt.episode, got)
		}
	}
	if !CandidateMatchesDailyDate("/Late.Show.2026.01.21-2026.01.23/Late.Show.2026.01.22.mkv", "2026-01-22", 0) {
		t.Error("the date of the file has to count")
	}
}

func TestSelectFileNumberedDifferentlyThanItsRelease(t *testing.T) {
	hints := SelectionHints{ReleaseTitle: "Show.S02E01.1080p-GRP", TargetSeason: 2, TargetEpisode: 1}
	one := Candidate{Label: "/1_Show.S02E01.1080p-GRP/show.s01e13.mkv"}
	if idx, reason := SelectBestCandidate([]Candidate{one}, hints); idx != 0 {
		t.Errorf("rejected the only file: %s", reason)
	}
	other := Candidate{Label: "/1_Show.S02E01.1080p-GRP/show.s01e14.mkv"}
	if idx, _ := SelectBestCandidate([]Candidate{one, other}, hints); idx != -1 {
		t.Errorf("picked %d of two episodes that are both not the target", idx)
	}
	for _, extra := range []string{"featurette.mkv", "making.of.mkv"} {
		beside := Candidate{Label: "/1_Show.S02E01.1080p-GRP/" + extra}
		if idx, reason := SelectBestCandidate([]Candidate{beside, one}, hints); idx != 1 {
			t.Errorf("picked %d beside %s: %s", idx, extra, reason)
		}
	}
	own := Candidate{Label: "/1_Show.S02E01.1080p-GRP/show.s02e01.mkv"}
	if idx, _ := SelectBestCandidate([]Candidate{one, own}, hints); idx != 1 {
		t.Errorf("picked %d, want the file that names the episode", idx)
	}
}

// A number in the name of a folder is no episode if the file names its own.
func TestSelectBelowFoldersWithNumbers(t *testing.T) {
	season := func(dir, show string, episodes int) (labels []string) {
		for ep := 1; ep <= episodes; ep++ {
			labels = append(labels, fmt.Sprintf("%s/%s.S01E%02d.1080p.mkv", dir, show, ep))
		}
		return labels
	}
	season2 := func(dir, show string, episodes int) (labels []string) {
		for ep := 1; ep <= episodes; ep++ {
			labels = append(labels, fmt.Sprintf("%s%s S01E%02d 1080p.mkv", dir, show, ep))
		}
		return labels
	}
	for _, tt := range []struct {
		name    string
		labels  []string
		episode int
		want    int
	}{
		{"number in the title", season("/Babylon 5/Season 1", "Babylon.5", 8), 5, 4},
		{"longer number in the title", season("/Warehouse 13/Season 1", "Warehouse.13", 13), 13, 12},
		{"discs", []string{"/Show S01/Disc 2/Show.S01E05.mkv", "/Show S01/Disc 1/Show.S01E02.mkv"}, 2, 1},
		{"disc without the episode", []string{"/Show S01/Disc 2/Show.S01E05.mkv", "/Show S01/Disc 2/Show.S01E06.mkv"}, 2, -1},
		{"season in another language", []string{"/Show/Staffel 1/Show.S01E05.mkv"}, 1, -1},
		{"numbered folders", []string{"/pack/[Group] Show - 04/video.mkv", "/pack/[Group] Show - 05/video.mkv"}, 5, 1},
		{"season in another language, plain numbers", []string{"/Show Staffel 1 German 1080p/01.mkv", "/Show Staffel 1 German 1080p/02.mkv", "/Show Staffel 1 German 1080p/03.mkv"}, 1, 0},
		{"season in another language, second episode", []string{"/Show Staffel 1 German 1080p/01.mkv", "/Show Staffel 1 German 1080p/02.mkv"}, 2, 1},
		{"season in another language, episode missing", []string{"/Show Staffel 1 German 1080p/02.mkv"}, 1, -1},
		{"season in another language, named episodes", []string{"/Show Saison 1 FRENCH/Show Episode 2.mkv", "/Show Saison 1 FRENCH/Show Episode 1.mkv"}, 1, 1},
		{"series", []string{"/Show Series 1 [1080p]/01 - Pilot.mkv", "/Show Series 1 [1080p]/02 - Next.mkv"}, 1, 0},
		{"number in a title with spaces", season2("/Babylon 5 S01/", "Babylon 5", 6), 5, 4},
		{"number in a title with spaces, episode missing", season2("/Babylon 5 S01/", "Babylon 5", 4), 5, -1},
		{"number in a title and code in the middle", []string{"/Babylon 5/Season 1/01 - A/Babylon 5 - S01E01 - A.mkv", "/Babylon 5/Season 1/05 - B/Babylon 5 - S01E05 - B.mkv"}, 5, 1},
		{"range without its first episode", []string{"/Show.S01E01-E03.1080p/[G] Show - 02 [1080p]/a.mkv", "/Show.S01E01-E03.1080p/[G] Show - 03 [1080p]/a.mkv"}, 1, -1},
		{"range", []string{"/Show.S01E01-E03.1080p/[G] Show - 01 [1080p]/a.mkv", "/Show.S01E01-E03.1080p/[G] Show - 02 [1080p]/a.mkv"}, 1, 0},
		{"one file for a range", []string{"/Show.S01E01-E02.1080p/a1b2.mkv"}, 1, 0},
		{"folders with codes, files numbered differently", []string{"/M.S01/M.S01E01/monster.s04e40.mkv", "/M.S01/M.S01E02/monster.s04e41.mkv"}, 2, 1},
		{"a folder with several other episodes", []string{"/M.S01/M.S01E01/monster.s04e40.mkv", "/M.S01/M.S01E02/monster.s04e41.mkv", "/M.S01/M.S01E02/monster.s04e42.mkv"}, 2, -1},
		{"slash in a tag", []string{"[Group] Show - 05v2 [HEVC/10-bit].mkv", "[Group] Show - 10 [HEVC/10-bit].mkv"}, 10, 1},
	} {
		var candidates []Candidate
		for _, label := range tt.labels {
			candidates = append(candidates, Candidate{Label: label})
		}
		if got, reason := SelectBestCandidate(candidates, SelectionHints{TargetSeason: 1, TargetEpisode: tt.episode}); got != tt.want {
			t.Errorf("%s: picked %d (%s), want %d", tt.name, got, reason, tt.want)
		}
	}
	for label, episode := range map[string]int{
		"/Show/Staffel 1/Show.S01E05.mkv":       1,
		"/Show S01/CD 1/Show.S01E05.mkv":        1,
		"[Group] Show - 05v2 [HEVC/10-bit].mkv": 10,
		"Show - 05 (1080p/8 bit)":               8,
	} {
		if CandidateMatchesEpisode(label, EpisodeCode{Season: 1, Episode: episode}) {
			t.Errorf("%q matches episode %d", label, episode)
		}
	}
}

// Files that are named differently than most.
func TestSelectAmongUnusualNames(t *testing.T) {
	both := func(s string) string { return strings.ReplaceAll(s, "@", ".1080p-GRP/") }
	for _, tt := range []struct {
		target string // "S01E17", with the absolute number as "S01E17/17"
		want   int
		labels []string
	}{
		// A code and the absolute number.
		{"S01E17/17", 0, []string{"/1_Show.S02@Show - S02E05 - 017 - Title [1080p].mkv", "/1_Show.S02@Show - S02E06 - 018 - Title [1080p].mkv"}},
		{"S22E68/1153", 0, []string{"/1_Show@Show S02E05 - 1153 [1080p].mkv", "/1_Show@Show S02E06 - 1154 [1080p].mkv"}},
		{"S01E22/22", 0, []string{"/1_Show.S02@Show - S02E10 - 22 - Title.mkv", "/1_Show.S02@Show - S02E11 - 23 - Title.mkv"}},
		{"S01E22/22", 0, []string{"/1_Show.S02@Show S02E10 - 22 [1080p].mkv", "/1_Show.S02@Show S02E11 - 23 [1080p].mkv"}},
		// Double episodes.
		{"S01E05", 0, []string{"/Show.S01@Show S01E05-06.mkv", "/Show.S01@Show.S01E07.mkv"}},
		{"S01E06", 0, []string{"/Show.S01@Show S01E05-06.mkv", "/Show.S01@Show.S01E07.mkv"}},
		{"S01E06", 0, []string{"/Show.S01@Show S01E05 - 06.mkv", "/Show.S01@Show.S01E07.mkv"}},
		{"S01E06", 0, []string{"/Show.S01@Show - S01E05-06 - Title.mkv"}},
		{"S02E06", 1, []string{"/Show.S02@Show.S02E04.mkv", "/Show.S02@Show.S02E05E06.1080p.mkv"}},
		{"S01E07", -1, []string{"/Show.S01@Show S01E05-06.mkv"}},
		{"S01E06", -1, []string{"/Show.S01@Show S02E05-06.mkv"}},
		{"S01E10", -1, []string{"/Show.S01@Show S01E05 - 10 Years.mkv"}},
		{"S01E01", 0, []string{"/1_Show.S01E01E02@show.s01e0102.720p-grp.mkv"}},
		{"S01E02", 0, []string{"/1_Show.S01E01E02@show.s01e0102.720p-grp.mkv"}},
		{"S01E01", -1, []string{"/1_Show.S01@Show.S01E0102.mkv"}},
		{"S01E01", 0, []string{"/Show.S01E01-E04@Show 01-02.mkv", "/Show.S01E01-E04@Show 03-04.mkv"}},
		{"S01E04", 1, []string{"/Show.S01E01-E04@Show 01-02.mkv", "/Show.S01E01-E04@Show 03-04.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@Show.S01E05.The.End.Part.1-2.mkv", "/Show.S01@Show.S01E01.Pilot.mkv"}},
		{"S01E02", -1, []string{"/Show.S01@Show.S01E05.The.End.Part.1-2.1080p.mkv"}},
		{"S01E01", -1, []string{"/Show.S01@Show - S01E05 - The End (1-2).mkv"}},
		{"S01E07", -1, []string{"/Show.S01@Show.S01E02.7-8.PM.mkv"}},
		{"S01E02", 1, []string{"/Show.S01@Show.S01E01-E03.mkv", "/Show.S01@Show.S01E02.mkv"}},
		{"S02E12", 1, []string{"/Show.S02@Show S02E10 - 12 [1080p].mkv", "/Show.S02@Show S02E12 - 14 [1080p].mkv"}},
		{"S02E12", -1, []string{"/Show.S02@Show S02E10 - 12 [1080p].mkv"}},
		{"S01E12/12", 0, []string{"/Show.S02@Show S02E10 - 12 [1080p].mkv", "/Show.S02@Show S02E12 - 14 [1080p].mkv"}},
		{"S01E11", -1, []string{"/Ben 10 S01@Ben 10 - 12.mkv", "/Ben 10 S01@Ben 10 - 13.mkv"}},
		{"S01E11", -1, []string{"/Ben 10 S01E01-E20@Ben 10 - 12.mkv", "/Ben 10 S01E01-E20@Ben 10 - 13.mkv"}},
		{"S01E03", -1, []string{"/Show@Show 1-1.mkv", "/Show@Show 1-2.mkv", "/Show@Show 1-4.mkv"}},
		{"S01E03", -1, []string{"/Show.S01E01-E04@Show 1-1.mkv", "/Show.S01E01-E04@Show 1-4.mkv"}},
		{"S02E03", -1, []string{"/Show@Show.S02E01-S03E03.mkv"}},
		{"S01E05", -1, []string{"/Show@Show.05-06-2020.mkv"}},
		{"S01E07", -1, []string{"/Show@Show.S01E05.e8f3.mkv"}},
		// The season and the episode with a dash.
		{"S01E01", 1, []string{"/Show.S01@02 - Title/Show 1-02.mkv", "/Show.S01@01 - Title/Show 1-01.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@Show Episode 2/Show 1-02.mkv", "/Show.S01@Show Episode 1/Show 1-01.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@02 - Title/Show 1-2.mkv", "/Show.S01@01 - Title/Show 1-1.mkv"}},
		{"S01E01", -1, []string{"/Show.S01@02 - Title/Show 1-02.mkv", "/Show.S01@03 - Title/Show 1-03.mkv"}},
		{"S01E01", -1, []string{"/Show.S01@02 - Title/Show 1-2.mkv", "/Show.S01@03 - Title/Show 1-3.mkv"}},
		{"S01E03", 1, []string{"/Show.S01@02 - Title/Show 1-02.mkv", "/Show.S01@03 - Title/Show 1-03.mkv"}},
		{"S01E03", 1, []string{"/Show.S01@02 - Title/Show 1-2.mkv", "/Show.S01@03 - Title/Show 1-3.mkv"}},
		{"S01E10", 1, []string{"/Show.S01@Show 1-01.mkv", "/Show.S01@Show 1-10.mkv"}},
		{"S01E10", 1, []string{"/Show.S01@Show.1-01.mkv", "/Show.S01@Show.1-10.mkv"}},
		{"S01E02", 1, []string{"/Show.S01@Show.1-12.mkv", "/Show.S01@Show.1-02.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@Show 1-10.mkv", "/Show.S01@Show 1-01.mkv"}},
		{"S01E05", -1, []string{"/Show@Show 2-05.mkv", "/Show@Show 2-06.mkv"}},
		{"S01E02", -1, []string{"/Show@Show 2-05.mkv", "/Show@Show 2-06.mkv"}},
		{"S01E05", 0, []string{"/Show.S01@Show 05-24.mkv", "/Show.S01@Show 06-25.mkv"}},
		{"S01E03", -1, []string{"/Show.S01E01-E12@Show (2018) 1-1.mkv", "/Show.S01E01-E12@Show (2018) 1-2.mkv", "/Show.S01E01-E12@Show (2018) 1-4.mkv"}},
		{"S01E03", -1, []string{"/Show.S01E01-E12@Show.2010.1-1.720p.mkv", "/Show.S01E01-E12@Show.2010.1-4.720p.mkv"}},
		{"S01E05", -1, []string{"/Show.S01E01-E12@Show.05-06-2020.mkv"}},
		{"S01E05/5", 0, []string{"/x/DecadeE05.mkv", "/x/DecadeE06.mkv"}},
		{"S01E10", 1, []string{"/Show.S01@Show 05 (1-10).mkv", "/Show.S01@Show 10.mkv"}},
		{"S01E05", 0, []string{"/Show.S01@Show 05 (1-10).mkv", "/Show.S01@Show 10.mkv"}},
		{"S01E10", 1, []string{"/Show.S01@05 - The 1-10 Club.mkv", "/Show.S01@10 - Other.mkv"}},
		{"S01E05", 0, []string{"/Show.S01@05 - The 1-10 Club.mkv", "/Show.S01@06 - Other.mkv"}},
		{"S01E01", 0, []string{"/Show.S01@01 - The 1-10 Club.mkv", "/Show.S01@10 - Other.mkv"}},
		{"S01E24", -1, []string{"/Show.S01@Show - 05 [DD5.1-24].mkv", "/Show.S01@Show - 06 [DD5.1-24].mkv"}},
		// Parts, and folders that name a range.
		{"S01E01", 1, []string{"/Show.S01@04 - The End/The End - Part 1.mkv", "/Show.S01@01 - Pilot/Pilot.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@04 - The End/The End Part 1-2.mkv", "/Show.S01@01 - Pilot/Pilot.mkv"}},
		{"S01E01", -1, []string{"/Show.S01@04 - The End/The End Part 1-2.mkv", "/Show.S01@02 - Two/Two.mkv"}},
		{"S01E04", 0, []string{"/Show.S01@04 - The End/The End Part 1-2.mkv", "/Show.S01@01 - Pilot/Pilot.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@Show Episode 4/Title Part 1-2.mkv", "/Show.S01@Show Episode 1/Title.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@02 - Title/Show Vol 1-02.mkv", "/Show.S01@01 - Title/Show Vol 1-01.mkv"}},
		{"S01E05", 0, []string{"/Show@Season 1 - 05.mkv", "/Show@Season 1 - 06.mkv"}},
		{"S01E03", 1, []string{"/Show.S01.COMPLETE/Disc 1/Show Part 2.mkv", "/Show.S01.COMPLETE/Disc 1/Show Part 3.mkv"}},
		{"S01E03", 1, []string{"/Show Miniseries/Disc 1/Show Part 2.mkv", "/Show Miniseries/Disc 2/Show Part 3.mkv"}},
		{"S01E03", 1, []string{"/Show/Staffel 1/Show Part 2.mkv", "/Show/Staffel 1/Show Part 3.mkv"}},
		{"S01E02", 1, []string{"/Apollo 13/Part 1.mkv", "/Apollo 13/Part 2.mkv"}},
		{"S01E02", 1, []string{"/13 Reasons Why/Part 1.mkv", "/13 Reasons Why/Part 2.mkv"}},
		{"S01E03", 1, []string{"/Show.S01E01-E04@Show Part 2.mkv", "/Show.S01E01-E04@Show Part 3.mkv"}},
		{"S01E03", 1, []string{"/Show S01E01-04/Part 2.mkv", "/Show S01E01-04/Part 3.mkv"}},
		{"S01E03", 1, []string{"/Show/1. Staffel/Show Part 2.mkv", "/Show/1. Staffel/Show Part 3.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@04 The End/The End Part 1.mkv", "/Show.S01@01 Pilot/Pilot.mkv"}},
		{"S01E04", 0, []string{"/Show.S01@04 The End/The End Part 1.mkv", "/Show.S01@01 Pilot/Pilot.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@04.The.End/The End Part 1.mkv", "/Show.S01@01.Pilot/Pilot.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@02 Two/Show 1-2.mkv", "/Show.S01@01 One/Show 1-1.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@04 The End/Show E04 Part 1.mkv", "/Show.S01@01 Pilot/Show E01.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@Show E04 Part 1.mkv", "/Show.S01@Show E01.mkv"}},
		{"S01E05", 0, []string{"/Show.S01@Show - 05 - Series 2 Recap.mkv", "/Show.S01@Show - 06 - Other.mkv"}},
		{"S01E05", -1, []string{"/Show.S02E01-E12/Show E05-06.mkv", "/Show.S02E01-E12/Show E07-08.mkv"}},
		{"S02E05", 0, []string{"/Show.S02E01-E12/Show E05-06.mkv", "/Show.S02E01-E12/Show E07-08.mkv"}},
		{"S02E06", 0, []string{"/Show.S02E05-E06@Show E05-06.mkv"}},
		{"S01E03", 1, []string{"/Show.S01/Disc 1/Show E02.mkv", "/Show.S01/Disc 1/Show E03.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@02 - T/Show Staffel 1 - 02.mkv", "/Show.S01@01 - U/Show Staffel 1 - 01.mkv"}},
		{"S01E03", 1, []string{"/Show.S01@02 - T/Show Staffel 1 - 02.mkv", "/Show.S01@03 - U/Show Staffel 1 - 03.mkv"}},
		{"S01E03", 1, []string{"/Show.S01@Show Staffel 1 - 02.mkv", "/Show.S01@Show Staffel 1 - 03.mkv"}},
		{"S01E02", -1, []string{"/Show@Show Staffel 2 - 02.mkv", "/Show@Show Staffel 2 - 03.mkv"}},
		{"S01E01", 1, []string{"/Show.S01@Show Episode 2/Show Disc 1 - 02.mkv", "/Show.S01@Show Episode 1/Show Disc 1 - 01.mkv"}},
		{"S01E01", -1, []string{"/Show.S01@02 - T/Show Part 1 - 02.mkv", "/Show.S01@03 - U/Show Part 1 - 03.mkv"}},
		{"S01E02", 0, []string{"/Show.S01@02 - T/Show Part 2 - 10 Years.mkv", "/Show.S01@03 - U/Show Part 3.mkv"}},
		{"S01E05", 0, []string{"/Show.S01@Show E05-06.mkv", "/Show.S01@Show E07-08.mkv"}},
		{"S01E06", 0, []string{"/Show.S01@Show E05-06.mkv", "/Show.S01@Show E07-08.mkv"}},
		{"S01E06", -1, []string{"/Show Season 02/Show E05-06.mkv", "/Show Season 02/Show E07-08.mkv"}},
		{"S02E06", 0, []string{"/Show.S02@Show E05-06.mkv", "/Show.S02@Show E07-08.mkv"}},
		{"S01E12", -1, []string{"/[G] Show (1-12)@Pilot.mkv", "/[G] Show (1-12)@Finale.mkv"}},
		{"S01E12", -1, []string{"/Show 1-12/Pilot.mkv", "/Show 1-12/Finale.mkv"}},
		{"S01E12", -1, []string{"/Show 1-12/Show 1x02.mkv", "/Show 1-12/Show 1x12.mkv"}},
		// Titles that are no ranges.
		{"S02E03", 0, []string{"/9-1-1.S02@9-1-1.S02E03@03.mkv", "/9-1-1.S02@9-1-1.S02E04@04.mkv"}},
		{"S02E05", 0, []string{"/1_9-1-1.S02E05@9-1-1.2x05.mkv"}},
		{"S02E05", 0, []string{"/1_9-1-1.S02E05@9-1-1.205.720p.mkv"}},
		{"S02E05", 0, []string{"/Show - S02E05 - 10 Years/ab - 17 [x].mkv"}},
		{"S02E05", 0, []string{"/Show.S02E05.50-50@ab - 17 [x].mkv"}},
		{"S02E05", 0, []string{"/Show S02E05 2020-12 x/ab - 17 [x].mkv"}},
		{"S01E05", 1, []string{"/Show.S01E01-E12@Show - 04 - Title.mkv", "/Show.S01E01-E12@Show - 05 - 24 Hours.mkv"}},
		{"S01E03", 0, []string{"/Babylon 5 (2018)/Season 01/Babylon 5 - 03 - Title/Babylon 5 - 03.mkv"}},
		// Ranges.
		{"S01E01", -1, []string{"/Show.S01E01-E12@Show.S01E05.mkv"}},
		{"S01E01", -1, []string{"/Show S01E01 - 12 [1080p]/Show S01E05.mkv"}},
		{"S01E01", -1, []string{"/[G] Show S01E01 ~ 12 BD/Show S01E05.mkv"}},
		{"S01E12", -1, []string{"/Show.S01E12-S02E03@Show.S02E01.mkv"}},
		{"S02E01", 0, []string{"/1_Show.S02E01-E02@3f9a7c4be12.mkv"}},
		// The files of one episode.
		{"S02E05", 0, []string{"/1_Show.S02E05@a8f1c.mkv", "/1_Show.S02E05@Show.S02E06.Preview.mkv"}},
		{"S02E05", 0, []string{"/1_Show.S02E05@show.205.mkv", "/1_Show.S02E05@Previously.S02E04.mkv"}},
		{"S02E05", 1, []string{"/1_Show.S02E05@Creditless.mkv", "/1_Show.S02E05@show.s01e17.mkv"}},
		{"S02E05", 0, []string{"/The.Interview.S02E05@The.Interview.mkv", "/The.Interview.S02E05@show.s04e13.mkv"}},
		{"S01E05/5", 0, []string{"/x/NarutoE05.mkv", "/x/NarutoE06.mkv"}},
		{"S01E03", 0, []string{"/Show Season 1/Episode 3/grp-show-103.mkv", "/Show Season 1/Episode 4/grp-show-104.mkv"}},
	} {
		var hints SelectionHints
		if _, err := fmt.Sscanf(tt.target+"/0", "S%dE%d/%d", &hints.TargetSeason, &hints.TargetEpisode, &hints.AbsoluteEpisodeNumber); err != nil {
			t.Fatal(err)
		}
		var candidates []Candidate
		for _, label := range tt.labels {
			candidates = append(candidates, Candidate{Label: both(label)})
		}
		if got, reason := SelectBestCandidate(candidates, hints); got != tt.want {
			t.Errorf("%s in %q: picked %d (%s), want %d", tt.target, tt.labels, got, reason, tt.want)
		}
	}
}

// A number in the title is not taken for the episode if the name says that one.
func TestSelectWithANumberInTheTitle(t *testing.T) {
	forms := []string{
		"%s Season 1 Episode %02d.mkv", "%s - Season 1 - Ep %02d.mkv", "%s Staffel 1 Episode %02d.mkv", "%s Disc 1 Episode %d.mkv",
		"%s.Season.1.Episode.%02d.mkv", "%s S01E%02d.mkv", "%s Episode %02d Part 1.mkv",
	}
	for _, show := range []string{"Show", "Ben 10", "Babylon 5", "9-1-1", "24", "13 Reasons Why", "Mob Psycho 100", "The 100", "Show 2"} {
		for _, form := range forms {
			for _, dir := range []string{"/" + show + " S01 1080p/", "/" + show + "/Season 1/", "/" + show + " Season 1 [1080p]/"} {
				var files []Candidate
				for episode := 1; episode <= 12; episode++ {
					files = append(files, Candidate{Label: dir + fmt.Sprintf(form, show, episode)})
				}
				for _, want := range []int{0, 2, 9} {
					hints := SelectionHints{TargetSeason: 1, TargetEpisode: want + 1}
					if got, why := SelectBestCandidate(files, hints); got != want {
						t.Errorf("%s, episode %d: picked %d (%s)", files[want].Label, want+1, got+1, why)
						break
					}
				}
			}
		}
	}
}

// Titles of search results are matched as well.
func TestTitlesOfSeveralSeasonsNameNoEpisode(t *testing.T) {
	for title, episode := range map[string]int{
		"Show Season 1-3 Complete 1080p": 2,
		"Show (Seasons 1-4) 720p":        3,
		"Movie Pack 1-3 [1080p]":         2,
		"Late Show 05-06-2026":           6,
		"[G] Show (1-12) [1080p]":        12,
		"Show 1-12 [1080p]":              12,
		"Show S02 1-12":                  12,
	} {
		if CandidateMatchesEpisode(title, EpisodeCode{Season: 1, Episode: episode}) {
			t.Errorf("%q matches episode %d", title, episode)
		}
	}
}

// Another numbering finds the file by its release's folder too.
func TestSelectByAliasOfTheFolder(t *testing.T) {
	candidates := []Candidate{{Label: "/1_Show.S02/Show.S02E01.1080p/show.s04e13.mkv"}, {Label: "/1_Show.S02/Show.S02E02.1080p/show.s04e14.mkv"}}
	hints := SelectionHints{TargetSeason: 1, TargetEpisode: 14, AlternateEpisodes: []EpisodeCode{{Season: 2, Episode: 2}}}
	if got, reason := SelectBestCandidate(candidates, hints); got != 1 {
		t.Errorf("picked %d (%s)", got, reason)
	}
	hints.AlternateEpisodes[0].Episode = 3
	if got, reason := SelectBestCandidate(candidates, hints); got != -1 {
		t.Errorf("picked %d (%s) for an episode that is missing", got, reason)
	}
}

func TestEpisodeLabel(t *testing.T) {
	for _, tt := range []struct {
		path, want string
	}{
		{"Show.S01E02.1080p-GRP/video.mkv", "s1e2"},
		{"Show.S01E01-E03/Show.S01E03.mkv", "s1e3"},
		{"[Group] Show - 07 [1080p].mkv", "e7"},
		{"[Group] Show - 12", "e12"},
		{"Late.Show.2026.01.21.Guest", "2026-1-21"},
		{"Movie.CD1", ""},
		{"Movie.2020.1080p-GRP/movie.mkv", ""},
		{"d41d8cd98f00b204e9800998ecf8427e", ""},
		{"", ""},
	} {
		if got := EpisodeLabel(tt.path); got != tt.want {
			t.Errorf("EpisodeLabel(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}
