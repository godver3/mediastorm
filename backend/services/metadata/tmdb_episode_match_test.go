package metadata

import (
	"testing"

	"novastream/models"
)

func TestMatchTMDBEpisodeMetadataDoesNotCrossSpecialsOrReuseClaimedIDs(t *testing.T) {
	tmdb := []models.SeriesEpisode{
		{TMDBID: 6855304, SeasonNumber: 0, EpisodeNumber: 2, AiredDate: "2025-01-10"},
		{TMDBID: 6705022, SeasonNumber: 2, EpisodeNumber: 1, AiredDate: "2026-01-07"},
	}
	claimed := map[int64]bool{6855304: true, 6705022: true}
	// TVDB-only special airing the same day as S02E01.
	special := models.SeriesEpisode{SeasonNumber: 0, EpisodeNumber: 9, AiredDate: "2026-01-07", Name: "The Making of Beast Games"}
	if got := matchTMDBEpisodeMetadata(special, tmdb, claimed); got != nil {
		t.Fatalf("special matched TMDB episode %+v", got)
	}
	regular := models.SeriesEpisode{SeasonNumber: 2, EpisodeNumber: 1}
	if got := matchTMDBEpisodeMetadata(regular, tmdb, claimed); got == nil || got.TMDBID != 6705022 {
		t.Fatalf("regular episode match=%+v", got)
	}
}
