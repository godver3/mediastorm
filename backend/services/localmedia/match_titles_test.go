package localmedia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"novastream/models"
)

// foundTitles answers searches like the metadata providers did for the names
// in these tests, and counts the calls.
type foundTitles struct {
	offline           bool
	failing           []string // names and series IDs that cannot be looked up
	searches, details int
	onSearch          func()
}

func seriesTitle(id string, score, year int, name, original string, others ...string) models.SearchResult {
	return models.SearchResult{Score: score, Title: models.Title{ID: id, MediaType: "series", Year: year, Name: name, OriginalName: original, AlternateTitles: others}}
}

var foundByName = map[string][]models.SearchResult{
	"series:Oshi no Ko": {
		seriesTitle("oshi-anime", 84, 2023, "[Oshi no Ko] - [Mein*Star]", "【推しの子】", "【推しの子】", "Oshi no Ko", "최애의 아이", "【OSHI NO KO】", "[Oshi no Ko]"),
		seriesTitle("oshi-drama", 35, 2024, "[Oshi No Ko]", "【推しの子】(2024)", "OSHI NO KO (2024)", "OSHI NO KO"),
		seriesTitle("chobin", 0, 1974, "Blinki, der außerirdische Wunderzwerg", "星の子チョビン", "Hoshi no ko Chobin"),
	},
	"series:Oshi no Ko Mein Star": {
		seriesTitle("oshi-anime", 83, 2023, "[Oshi No Ko] - [Mein*Star]", "【推しの子】"),
		seriesTitle("oshi-drama", 33, 2024, "[Oshi No Ko]", "【推しの子】"),
	},
	"series:Night Shift": {
		seriesTitle("shift-new", 90, 2024, "Night Shift", ""),
		seriesTitle("shift-old", 20, 1998, "Night Shift", ""),
	},
	"series:Small Town": {seriesTitle("small-town", 4, 2021, "Small Town", "")},
	"series:Zwei Quellen": {
		seriesTitle("tvdb-zwei", 5, 2022, "Zwei Quellen", ""),
		seriesTitle("tmdb-zwei", 4, 2022, "Zwei Quellen", ""),
	},
	"movie:The Return": {
		{Score: 60, Title: models.Title{ID: "elsewhere", MediaType: "movie", Year: 2024, Name: "Heimweg", AlternateTitles: []string{"The Return"}}},
		{Score: 20, Title: models.Title{ID: "itself", MediaType: "movie", Year: 2024, Name: "The Return"}},
		{Score: 90, Title: models.Title{ID: "older", MediaType: "movie", Year: 2006, Name: "The Return"}},
	},
	"series:The Bridge": {
		seriesTitle("bruecke", 80, 2011, "Die Brücke", "Bron", "The Bridge"),
		seriesTitle("bridge", 45, 2013, "The Bridge", ""),
	},
	"movie:Long Way": {
		{Score: 90, Title: models.Title{ID: "itself", MediaType: "movie", Year: 2023, Name: "Long Way"}},
		{Score: 3, Title: models.Title{ID: "unknown", MediaType: "movie", Year: 2024, Name: "Long Way"}},
	},
	"movie:Homeward": {
		{Score: 80, Title: models.Title{ID: "elsewhere", MediaType: "movie", Year: 2024, Name: "Heimweg", AlternateTitles: []string{"Homeward"}}},
		{Score: 45, Title: models.Title{ID: "itself", MediaType: "movie", Year: 1999, Name: "Homeward"}},
	},
	"movie:Rückkehr nach Ithaka": {
		{Score: 18, Title: models.Title{ID: "ithaka", MediaType: "movie", Year: 2022, Name: "Ithaka"}},
		{Score: 56, Title: models.Title{ID: "the-return", MediaType: "movie", Year: 2024, Name: "Rückkehr nach Ithaka", OriginalName: "The Return"}},
	},
}

// episodesBySeason are the episodes per season, from season 1.
var episodesBySeason = map[string][]int{
	"oshi-anime": {11, 13, 11, 1}, "oshi-drama": {8}, "chobin": {26}, "shift-new": {8, 8}, "shift-old": {20, 22, 10, 10}, "bridge": {10}, "bruecke": {10},
	"small-town": {6}, "tvdb-zwei": {4}, "tmdb-zwei": {4},
}

func (f *foundTitles) Search(_ context.Context, query, mediaType string) ([]models.SearchResult, error) {
	f.searches++
	if f.onSearch != nil {
		f.onSearch()
	}
	if f.offline || slices.Contains(f.failing, query) {
		return nil, errors.New("offline")
	}
	return foundByName[mediaType+":"+query], nil
}

func (f *foundTitles) MovieDetails(_ context.Context, q models.MovieDetailsQuery) (*models.Title, error) {
	return &models.Title{ID: q.TitleID, Name: q.Name, Year: q.Year, MediaType: "movie"}, nil
}

func (f *foundTitles) SeriesDetails(_ context.Context, q models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	f.details++
	if f.offline || slices.Contains(f.failing, q.TitleID) {
		return nil, errors.New("offline")
	}
	details := &models.SeriesDetails{Title: models.Title{ID: q.TitleID, Name: q.Name, Year: q.Year, MediaType: "series"}}
	for i, count := range episodesBySeason[q.TitleID] {
		season := models.SeriesSeason{Number: i + 1}
		for episode := 1; episode <= count; episode++ {
			season.Episodes = append(season.Episodes, models.SeriesEpisode{SeasonNumber: i + 1, EpisodeNumber: episode})
		}
		details.Seasons = append(details.Seasons, season)
	}
	return details, nil
}

func newFoundTitlesService(t *testing.T, libraryType models.LocalMediaLibraryType) (*Service, *fakeLocalMediaRepo, *foundTitles, string) {
	t.Helper()
	s, repo, root := newScanTestService(t, libraryType)
	titles := &foundTitles{}
	s.metadata = titles
	return s, repo, titles, root
}

// TestScanMatchesSeriesReleases: releases that name no year, or the series by
// its name in another language, are matched to the series that has the episode.
func TestScanMatchesSeriesReleases(t *testing.T) {
	const matched, unsure = models.LocalMediaMatchStatusMatched, models.LocalMediaMatchStatusLowConfidence
	releases := []struct {
		name, titleID string
		status        models.LocalMediaMatchStatus
	}{
		// The drama is called exactly so, but has one season.
		{"Oshi.no.Ko.S03E06.German.DL.EAC3.1080p.Web.x265-JellyfinPlex", "oshi-anime", matched},
		{"Oshi.no.Ko.S03E11.German.DL.EAC3.1080p.Web.x265-JellyfinPlex", "oshi-anime", matched},
		{"Oshi.no.Ko.2023.S03E01.German.DL.ANiME.AAC.1080p.CR.WEB.H264-DRiFTKiNG", "oshi-anime", matched},
		{"Oshi.no.Ko.Mein.Star.2023.S03E05.German.DL.ANiME.1080p.WEB.H264-WAREZCX", "oshi-anime", matched},
		{"Oshi.no.Ko.2024.S01E02.1080p.WEB.H264-GRP", "oshi-drama", matched},
		// The better known one, unless only the other has the episode. The
		// first episodes of its next season may not be listed yet.
		{"New One/a/Night.Shift.S01E03.1080p.WEB.H264-GRP", "shift-new", matched},
		{"b/Night.Shift.S01E15.1080p.WEB.H264-GRP", "shift-old", matched},
		{"b/Night.Shift.S02E15.1080p.WEB.H264-GRP", "shift-old", matched},
		{"b/Night.Shift.S03E01.1080p.WEB.H264-GRP", "shift-new", unsure},
		{"b/Night.Shift.S04E01.1080p.WEB.H264-GRP", "shift-old", matched},
		{"Night.Shift.S03.1080p.WEB.H264-GRP", "shift-new", unsure}, // a whole season in one file
		{"The.Bridge.S01E03.1080p.WEB.H264-GRP", "bridge", matched},
		// Hardly known, but the only one; not without the episode.
		{"Small.Town.S01E02.1080p.WEB.H264-GRP", "small-town", matched},
		{"Small.Town.S01E40.1080p.WEB.H264-GRP", "small-town", unsure},
		{"Small.Town.S04E02.1080p.WEB.H264-GRP", "small-town", unsure},
		{"Small.Town.2003.S01E03.1080p.WEB.H264-GRP", "small-town", unsure},
		{"Zwei.Quellen.S01E02.1080p.WEB.H264-GRP", "tvdb-zwei", matched},
	}
	s, repo, titles, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
	for _, release := range releases {
		writeTestFile(t, filepath.Join(root, release.name+".mkv"))
	}
	scanTestLibrary(t, s)
	for _, release := range releases {
		item := repo.items[filepath.FromSlash(release.name)+".mkv"]
		if item == nil {
			t.Errorf("%s: not listed", release.name)
			continue
		}
		if item.MatchedTitleID != release.titleID || item.MatchStatus != release.status {
			t.Errorf("%s: matched to %q (%s, %.2f), want %q (%s)", release.name, item.MatchedTitleID, item.MatchStatus, item.Confidence, release.titleID, release.status)
		}
	}
	if titles.searches != 6 { // one per name
		t.Errorf("%d searches", titles.searches)
	}
}

// TestScanKeepsSeasonsTogether: the files of a season all go to the series
// that has most of them.
func TestScanKeepsSeasonsTogether(t *testing.T) {
	const matched, unsure = models.LocalMediaMatchStatusMatched, models.LocalMediaMatchStatusLowConfidence
	const release = "Night.Shift.S%02dE%02d.1080p.WEB.H264-GRP"
	for name, tt := range map[string]struct {
		folder       string
		season, last int
		titleID      string
		lastStatus   models.LocalMediaMatchStatus
	}{
		"one folder":            {"Season", 1, 20, "shift-old", matched},
		"a folder per episode":  {"Season/%02d", 1, 20, "shift-old", matched},
		"one episode too many":  {"Season", 1, 21, "shift-old", unsure},
		"season still airing":   {"Season", 2, 9, "shift-new", unsure},
		"finale in two parts":   {"Season", 1, 9, "shift-new", unsure},
		"all of the new season": {"Season", 2, 8, "shift-new", matched},
	} {
		t.Run(name, func(t *testing.T) {
			s, repo, _, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
			for episode := 1; episode <= tt.last; episode++ {
				folder := filepath.Join(root, strings.Replace(tt.folder, "%02d", fmt.Sprint(episode), 1))
				writeTestFile(t, filepath.Join(folder, fmt.Sprintf(release, tt.season, episode)+".mkv"))
			}
			scanTestLibrary(t, s)
			if len(repo.items) != tt.last {
				t.Errorf("%d items", len(repo.items))
			}
			for path, item := range repo.items {
				want := matched
				if item.EpisodeNumber == tt.last {
					want = tt.lastStatus
				}
				if item.MatchedTitleID != tt.titleID || item.MatchStatus != want {
					t.Errorf("%s: matched to %q (%s)", path, item.MatchedTitleID, item.MatchStatus)
				}
			}
		})
	}
}

// TestScanWaitsForFailedLookup: without the seasons of a series of the name,
// the other one is not certain, and the next scan asks again.
func TestScanWaitsForFailedLookup(t *testing.T) {
	s, repo, titles, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
	const name = "Night.Shift.S01E15.1080p.WEB.H264-GRP.mkv"
	writeTestFile(t, filepath.Join(root, name))
	titles.failing = []string{"shift-old"}
	scanTestLibrary(t, s)
	if item := repo.items[name]; item.MatchStatus != models.LocalMediaMatchStatusLowConfidence {
		t.Errorf("matched to %q (%s)", item.MatchedTitleID, item.MatchStatus)
	}
	titles.failing = nil
	scanTestLibrary(t, s)
	if item := repo.items[name]; item.MatchedTitleID != "shift-old" || item.MatchStatus != models.LocalMediaMatchStatusMatched {
		t.Errorf("then matched to %q (%s)", item.MatchedTitleID, item.MatchStatus)
	}
}

// TestScanPrefersTheTitleItself: of two movies of a year, the one called so
// and not the better known one that is only called so elsewhere.
func TestScanPrefersTheTitleItself(t *testing.T) {
	s, repo, _, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeMovie)
	names := []string{"The.Return.2024.1080p.WEB.H264-GRP.mkv", "Homeward.1080p.WEB.H264-GRP.mkv", "Long.Way.2024.1080p.WEB.H264-GRP.mkv"}
	for _, name := range names {
		writeTestFile(t, filepath.Join(root, name))
	}
	scanTestLibrary(t, s)
	for _, name := range names {
		if item := repo.items[name]; item == nil || item.MatchedTitleID != "itself" || item.MatchStatus != models.LocalMediaMatchStatusMatched {
			t.Errorf("%s: %+v", name, item)
		}
	}
}

// TestScanKeepsAdminChoices: a match cleared by hand does not come back, and
// one chosen while a scan runs is not overwritten.
func TestScanKeepsAdminChoices(t *testing.T) {
	s, repo, titles, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
	const cleared, chosen = "Oshi.no.Ko.S03E06.1080p.Web.x265-GRP.mkv", "Never.Heard.Of.S01E01.1080p.WEB.x264-GRP.mkv"
	writeTestFile(t, filepath.Join(root, cleared))
	writeTestFile(t, filepath.Join(root, chosen))
	scanTestLibrary(t, s)
	ctx := context.Background()
	if _, err := s.UpdateItemMatch(ctx, repo.items[cleared].ID, models.LocalMediaMatchInput{MatchStatus: models.LocalMediaMatchStatusUnmatched}); err != nil {
		t.Fatal(err)
	}
	id := repo.items[chosen].ID
	titles.onSearch = func() {
		if _, err := s.UpdateItemMatch(ctx, id, models.LocalMediaMatchInput{MatchedTitleID: "chosen", MatchedMediaType: "series"}); err != nil {
			t.Error(err)
		}
	}
	titles.searches = 0
	s.forgetMatchTries("lib")
	scanTestLibrary(t, s)
	if titles.searches != 1 {
		t.Errorf("%d searches", titles.searches)
	}
	must(t, os.WriteFile(filepath.Join(root, cleared), []byte("another video"), 0o644))
	scanTestLibrary(t, s)
	if item := repo.items[cleared]; item.MatchedTitleID != "" || item.MatchStatus != models.LocalMediaMatchStatusUnmatched || item.SizeBytes != int64(len("another video")) {
		t.Errorf("cleared match is back: %+v", item)
	}
	if item := repo.items[chosen]; item.MatchedTitleID != "chosen" || item.MatchStatus != models.LocalMediaMatchStatusManual {
		t.Errorf("chosen match lost: %+v", item)
	}
}

// TestScanGivesUpOffline: a scan does not look every file up while the
// metadata provider is offline.
func TestScanGivesUpOffline(t *testing.T) {
	s, _, titles, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
	for i := range 20 {
		writeTestFile(t, filepath.Join(root, fmt.Sprintf("Series %c.S01E01.1080p.WEB.x264-GRP.mkv", 'A'+i)))
	}
	titles.offline = true
	scanTestLibrary(t, s)
	titles.searches = 0
	scanTestLibrary(t, s)
	if titles.searches != maxFailedTries {
		t.Errorf("%d searches", titles.searches)
	}

	// A scan asked for by hand tries the files that failed as well.
	titles.offline, titles.searches = false, 0
	s.forgetMatchTries("lib")
	scanTestLibrary(t, s)
	if titles.searches != 20 {
		t.Errorf("%d searches when asked for", titles.searches)
	}
}

// TestScanGetsPastFailingNames: names that always fail do not keep the files
// after them from being looked up.
func TestScanGetsPastFailingNames(t *testing.T) {
	s, repo, titles, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
	const name = "Small.Town.S01E01.1080p.WEB.x264-GRP.mkv"
	for _, file := range []string{"Broken One.S01E01.mkv", "Broken Three.S01E01.mkv", "Broken Two.S01E01.mkv", name} {
		writeTestFile(t, filepath.Join(root, file))
	}
	titles.offline = true
	scanTestLibrary(t, s)
	titles.offline = false
	titles.failing = []string{"Broken One", "Broken Two", "Broken Three"}
	scanTestLibrary(t, s)
	scanTestLibrary(t, s)
	if item := repo.items[name]; item.MatchStatus != models.LocalMediaMatchStatusMatched {
		t.Errorf("item %+v", item)
	}
	// They get another chance after a scan that got through.
	titles.searches = 0
	scanTestLibrary(t, s)
	if titles.searches != 3 {
		t.Errorf("%d searches", titles.searches)
	}
}

// TestScanFindsUmlautsSpelledOut: "Rueckkehr" is searched as "Rückkehr" too.
func TestScanFindsUmlautsSpelledOut(t *testing.T) {
	s, repo, _, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeMovie)
	const name = "Rueckkehr.nach.Ithaka.2024.German.DL.1080p.WEB.x265-WM3.mkv"
	writeTestFile(t, filepath.Join(root, name))
	scanTestLibrary(t, s)
	if item := repo.items[name]; item == nil || item.MatchedTitleID != "the-return" || item.MatchStatus != models.LocalMediaMatchStatusMatched {
		t.Fatalf("item %+v", item)
	}
}

// TestScanRetriesUnsureMatches: a file that was not matched for sure is looked
// up again, once a day or when a scan is asked for, and a sure or manual match
// never is.
func TestScanRetriesUnsureMatches(t *testing.T) {
	s, repo, titles, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
	const name, unknown = "Oshi.no.Ko.S03E06.German.1080p.Web.x265-GRP.mkv", "Never.Heard.Of.S01E01.1080p.WEB.x264-GRP.mkv"
	writeTestFile(t, filepath.Join(root, name))
	writeTestFile(t, filepath.Join(root, unknown))
	titles.offline = true
	scanTestLibrary(t, s)
	scanTestLibrary(t, s)
	id := repo.items[name].ID
	if status := repo.items[name].MatchStatus; status != models.LocalMediaMatchStatusUnmatched {
		t.Fatalf("offline: %s", status)
	}

	titles.offline = false
	scanTestLibrary(t, s)
	if item := repo.items[name]; item.ID != id || item.MatchedTitleID != "oshi-anime" || item.MatchStatus != models.LocalMediaMatchStatusMatched || item.Metadata == nil {
		t.Fatalf("back online: %+v", item)
	}
	titles.searches = 0
	scanTestLibrary(t, s)
	if titles.searches != 0 {
		t.Errorf("%d searches right after a try", titles.searches)
	}
	s.retryMatch["lib"][repo.items[unknown].ID] = time.Now()
	scanTestLibrary(t, s)
	if titles.searches != 1 {
		t.Errorf("%d searches a day later", titles.searches)
	}
	s.forgetMatchTries("lib")
	scanTestLibrary(t, s)
	if titles.searches != 2 {
		t.Errorf("%d searches when asked for", titles.searches)
	}

	// What an earlier version guessed wrong is put right, a manual match stays.
	item := repo.items[name]
	item.MatchedTitleID, item.MatchStatus = "oshi-drama", models.LocalMediaMatchStatusLowConfidence
	manual := repo.items[unknown]
	manual.MatchedTitleID, manual.MatchStatus = "chosen", models.LocalMediaMatchStatusManual
	s.forgetMatchTries("lib")
	scanTestLibrary(t, s)
	if item := repo.items[name]; item.MatchedTitleID != "oshi-anime" || item.MatchStatus != models.LocalMediaMatchStatusMatched {
		t.Errorf("low confidence match kept: %+v", item)
	}
	if item := repo.items[unknown]; item.MatchedTitleID != "chosen" || item.MatchStatus != models.LocalMediaMatchStatusManual {
		t.Errorf("manual match changed: %+v", item)
	}

	// Offline again: what was found stays.
	item = repo.items[name]
	item.MatchStatus = models.LocalMediaMatchStatusLowConfidence
	titles.offline = true
	s.forgetMatchTries("lib")
	scanTestLibrary(t, s)
	if item := repo.items[name]; item.MatchedTitleID != "oshi-anime" || item.MatchStatus != models.LocalMediaMatchStatusLowConfidence {
		t.Errorf("match lost offline: %+v", item)
	}
}

func TestSimilarityOfReleaseNames(t *testing.T) {
	for _, pair := range [][2]string{
		{"Greys Anatomy", "Grey's Anatomy"},
		{"Grey s Anatomy", "Grey’s Anatomy"},
		{"L Amour Ouf", "L'Amour ouf"},
		{"J Accuse", "J'accuse"},
		{"Law and Order", "Law & Order"},
		{"Law Order", "Law & Order"},
		{"Love Death Robots", "Love, Death & Robots"},
		{"Rick und Morty", "Rick and Morty"},
		{"Pokemon", "Pokémon"},
		{"Fuer alle Faelle Amy", "Für alle Fälle Amy"},
		{"Fur alle Falle Amy", "Für alle Fälle Amy"},
		{"Die Strassen von Berlin", "Die Straßen von Berlin"},
		{"Oshi no Ko", "【OSHI NO KO】"},
		{"進撃の巨人", "進撃の巨人"},
		{"三体 Three Body", "Three-Body"},
	} {
		if score := similarityScore(pair[0], pair[1]); score != 1 {
			t.Errorf("%q and %q: %.2f", pair[0], pair[1], score)
		}
	}
	for _, pair := range [][2]string{{"Oshi no Ko", "【推しの子】"}, {"", ""}, {"...", "Dark"}, {"Dark", "Severance"}} {
		if score := similarityScore(pair[0], pair[1]); score != 0 {
			t.Errorf("%q and %q: %.2f", pair[0], pair[1], score)
		}
	}
	// A title's other names count only when they are the same.
	title := models.Title{Name: "Severance", AlternateTitles: []string{"It", "Trennung"}}
	if score := titleNameScore("It Follows", title); score != 0 {
		t.Errorf("part of another name: %.2f", score)
	}
	if score := titleNameScore("Trennung", title); score != otherNameScore {
		t.Errorf("another name: %.2f", score)
	}
}

func TestTitleQueries(t *testing.T) {
	if queries := titleQueries("Das Duell der Brueder"); len(queries) != 3 || queries[1] != "Das Duell der Brüder" {
		t.Errorf("queries %q", queries)
	}
	for title, want := range map[string]string{
		"Der Muell":                 "Der Müll",
		"Rueckkehr nach Ithaka":     "Rückkehr nach Ithaka",
		"Ueber den Daechern":        "Über den Dächern",
		"Das schoene Maedchen":      "Das schöne Mädchen",
		"Neue Abenteuer mit Frauen": "",
		"Michael und Manuel":        "",
		"True Blue Queen":           "",
		"Bauer sucht Quelle":        "",
		"Dark":                      "",
		"Für immer":                 "",
	} {
		queries := titleQueries(title)
		if queries[0] != title || (want == "" && len(queries) != 1) || (want != "" && (len(queries) != 2 || queries[1] != want)) {
			t.Errorf("%q: %q", title, queries)
		}
	}
}
