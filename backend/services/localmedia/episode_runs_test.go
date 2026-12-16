package localmedia

import (
	"context"
	pathpkg "path"
	"testing"

	"novastream/models"
)

// A file that holds several episodes knows its last one from its name, with
// or without the series' details.
func TestFilesThatHoldSeveralEpisodes(t *testing.T) {
	show := &models.Title{ID: "tvdb:series:1", MediaType: "series", Name: "Pioneer One", TVDBID: 1}
	item := func(id, p string, season, episode int) models.LocalMediaItem {
		return models.LocalMediaItem{ID: id, LibraryID: "lib", LibraryType: models.LocalMediaLibraryTypeShow, RelativePath: p,
			FileName: pathpkg.Base(p), SeasonNumber: season, EpisodeNumber: episode,
			MatchStatus: models.LocalMediaMatchStatusMatched, MatchedTitleID: show.ID, Metadata: show}
	}
	items := []models.LocalMediaItem{
		item("e4", "Pioneer One/Season 01/Pioneer One - s01e04.mkv", 1, 4),
		item("e5", "Pioneer One/Season 01/Pioneer One - s01e05-e06.mkv", 1, 5),
		item("e7", "Pioneer One/Season 01/Pioneer One - S01E07E08E09.mkv", 1, 7),
		item("title", "Pioneer One/Season 01/Pioneer One - s01e10 - 1-2 Punch.mkv", 1, 10),
	}
	for id, want := range map[string]int{"e4": 0, "e5": 6, "e7": 9, "title": 0} {
		for _, it := range items {
			if it.ID == id && episodeNumberEnd(it) != want {
				t.Errorf("%s ends at %d, want %d", it.FileName, episodeNumberEnd(it), want)
			}
		}
	}

	groups := buildLocalMediaGroups(items)
	if len(groups) != 1 || len(groups[0].Seasons) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	ends := map[int]int{}
	for _, ep := range groups[0].Seasons[0].Episodes {
		ends[ep.EpisodeNumber] = ep.Items[0].EpisodeNumberEnd
	}
	if ends[4] != 0 || ends[5] != 6 || ends[7] != 9 {
		t.Fatalf("grouped ends = %v", ends)
	}

	for name, metadata := range map[string]metadataMatcher{"with details": episodeTitles{}, "without": noDetails{}} {
		listed := collectItemsFromGroups(groups)
		for i := range listed {
			listed[i].EpisodeNumberEnd = 0 // as the flat item list reads them
		}
		(&Service{metadata: metadata}).enrichEpisodeMetadata(context.Background(), listed)
		for _, it := range listed {
			if want := map[string]int{"e5": 6, "e7": 9}[it.ID]; it.EpisodeNumberEnd != want {
				t.Errorf("%s: %s ends at %d, want %d", name, it.FileName, it.EpisodeNumberEnd, want)
			}
			if name == "with details" && it.ID == "e5" && it.EpisodeTitle != "Sea Change" {
				t.Errorf("double episode titled %q", it.EpisodeTitle)
			}
		}
	}
}

type noDetails struct{ episodeTitles }

func (noDetails) SeriesDetails(context.Context, models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	return nil, nil
}

type episodeTitles struct{}

func (episodeTitles) Search(context.Context, string, string) ([]models.SearchResult, error) {
	return nil, nil
}

func (episodeTitles) MovieDetails(context.Context, models.MovieDetailsQuery) (*models.Title, error) {
	return nil, nil
}

func (episodeTitles) SeriesDetails(context.Context, models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	return &models.SeriesDetails{Seasons: []models.SeriesSeason{{Number: 1, Episodes: []models.SeriesEpisode{
		{SeasonNumber: 1, EpisodeNumber: 4, Name: "Triangular Diplomacy"},
		{SeasonNumber: 1, EpisodeNumber: 5, Name: "Sea Change"},
		{SeasonNumber: 1, EpisodeNumber: 6, Name: "War of the World", Image: &models.Image{URL: "https://img/6.jpg"}},
		{SeasonNumber: 1, EpisodeNumber: 8, Name: "Eight"},
	}}}}, nil
}
