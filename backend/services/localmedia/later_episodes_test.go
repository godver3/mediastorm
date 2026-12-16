package localmedia

import (
	"context"
	"testing"

	"novastream/models"
)

// The episodes after the first of a file that holds several are described
// from the series' details, for bridges that list each on its own (Plex).
func TestLaterEpisodesOfAFile(t *testing.T) {
	show := &models.Title{ID: "tvdb:series:1", MediaType: "series", Name: "Pioneer One", TVDBID: 1}
	item := func(id, p string, episode int) models.LocalMediaItem {
		return models.LocalMediaItem{ID: id, LibraryID: "lib", LibraryType: models.LocalMediaLibraryTypeShow, RelativePath: "Pioneer One/Season 01/" + p,
			FileName: p, SeasonNumber: 1, EpisodeNumber: episode,
			MatchStatus: models.LocalMediaMatchStatusMatched, MatchedTitleID: show.ID, Metadata: show}
	}
	listed := []models.LocalMediaItem{
		item("e4", "Pioneer One - s01e04.mkv", 4),
		item("e5", "Pioneer One - s01e05-e06.mkv", 5),
		item("e7", "Pioneer One - S01E07E08E09.mkv", 7),
	}
	for name, metadata := range map[string]metadataMatcher{"with details": episodeTitles{}, "without": noDetails{}} {
		items := append([]models.LocalMediaItem(nil), listed...)
		(&Service{metadata: metadata}).enrichEpisodeMetadata(context.Background(), items)
		for _, it := range items {
			var numbers []int
			for _, later := range it.LaterEpisodes {
				numbers = append(numbers, later.EpisodeNumber)
			}
			want := map[string][]int{"e5": {6}, "e7": {8, 9}}[it.ID]
			if len(numbers) != len(want) || (len(want) > 0 && numbers[len(numbers)-1] != want[len(want)-1]) {
				t.Errorf("%s: %s holds later episodes %v, want %v", name, it.FileName, numbers, want)
			}
			if name == "with details" && it.ID == "e5" && (it.LaterEpisodes[0].EpisodeTitle != "War of the World" || it.LaterEpisodes[0].EpisodeImage == nil) {
				t.Errorf("episode 6 described as %+v", it.LaterEpisodes[0])
			}
			if name == "with details" && it.ID == "e7" && it.LaterEpisodes[1].EpisodeTitle != "" {
				t.Errorf("episode 9 has no details, described as %+v", it.LaterEpisodes[1])
			}
		}
	}
}
