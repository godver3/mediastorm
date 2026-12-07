package scheduler

import (
	"testing"

	"novastream/models"
)

// Beast Games: a TVDB-only special (S00E09) carries the TMDB ID of S02E01.
// An import of S02E01 must stay on S02E01, not move to the special.
func TestCanonicalizeProviderEpisodeIgnoresSpecialSharingTMDBID(t *testing.T) {
	svc := &Service{metadataService: &fakeSchedulerMetadataService{details: &models.SeriesDetails{
		Seasons: []models.SeriesSeason{
			{Number: 0, Episodes: []models.SeriesEpisode{{TMDBID: 6705022, TVDBID: 11545876, SeasonNumber: 0, EpisodeNumber: 9}}},
			{Number: 2, Episodes: []models.SeriesEpisode{{TMDBID: 6705022, TVDBID: 11467721, SeasonNumber: 2, EpisodeNumber: 1, AbsoluteEpisodeNumber: 11}}},
		},
	}}}
	for _, ids := range []map[string]string{{"tmdb": "6705022"}, {"tmdb": "6705022", "tvdb": "11467721"}} {
		season, episode, _, _ := svc.canonicalizeProviderEpisode("test", map[string]string{"tvdb": "447806"}, ids, 2, 1, 0, "")
		if season != 2 || episode != 1 {
			t.Fatalf("ids=%v canonicalized to S%02dE%02d, want S02E01", ids, season, episode)
		}
	}
}
