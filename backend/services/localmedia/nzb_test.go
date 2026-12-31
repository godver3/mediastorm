package localmedia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"novastream/models"
	"novastream/services/streaming"
)

// nzbTestMetadata knows one series and one movie by name or ID, and counts
// the episode lookups.
type nzbTestMetadata struct {
	seriesCalls int
	searches    int
	offline     bool
	broken      string // a series title whose details fail
}

var (
	nzbTestSeries = models.Title{ID: "tvdb:series:1", Name: "Dark Harbor", MediaType: "series", Year: 2020, TVDBID: 1}
	nzbTestMovie  = models.Title{ID: "tmdb:movie:2", Name: "Quiet River", MediaType: "movie", Year: 2023, TMDBID: 2}
)

func (m *nzbTestMetadata) Search(_ context.Context, query, mediaType string) ([]models.SearchResult, error) {
	m.searches++
	if m.offline {
		return nil, errors.New("offline")
	}
	for _, title := range []models.Title{nzbTestSeries, nzbTestMovie} {
		if title.MediaType == mediaType && strings.EqualFold(title.Name, query) {
			return []models.SearchResult{{Title: title}}, nil
		}
	}
	return nil, nil
}

func (m *nzbTestMetadata) MovieDetails(context.Context, models.MovieDetailsQuery) (*models.Title, error) {
	title := nzbTestMovie
	return &title, nil
}

func (m *nzbTestMetadata) SeriesDetails(_ context.Context, q models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	if m.offline || m.broken != "" && strings.HasPrefix(q.Name, m.broken) {
		return nil, errors.New("offline")
	}
	if q.TVDBID != 1 && q.TitleID != nzbTestSeries.ID && !strings.EqualFold(q.Name, nzbTestSeries.Name) {
		return nil, errors.New("unknown series")
	}
	m.seriesCalls++
	return &models.SeriesDetails{Title: nzbTestSeries, Seasons: []models.SeriesSeason{
		{Number: 1, Episodes: []models.SeriesEpisode{{SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2020-01-01"}}},
		{Number: 2, Episodes: []models.SeriesEpisode{
			{SeasonNumber: 2, EpisodeNumber: 1, AiredDate: "2021-01-01"},
			{SeasonNumber: 2, EpisodeNumber: 2, AiredDate: "2021-01-08"},
			{SeasonNumber: 2, EpisodeNumber: 3, AiredDate: time.Now().AddDate(1, 0, 0).Format(time.DateOnly)},
			{SeasonNumber: 2, EpisodeNumber: 4},
		}},
	}}, nil
}

// writeTestNZB writes an NZB whose files have one 1000-byte article each.
func writeTestNZB(t *testing.T, path string, fileNames ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`)
	for i, name := range fileNames {
		fmt.Fprintf(&b, `<file poster="p" date="1700000000" subject="[%d/%d] - &quot;%s&quot; yEnc (1/1)"><groups><group>alt.binaries.test</group></groups><segments><segment bytes="1000" number="1">a%d@test</segment></segments></file>`, i+1, len(fileNames), name, i)
	}
	b.WriteString(`</nzb>`)
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newNZBTestService(t *testing.T, libraryType models.LocalMediaLibraryType) (*Service, *fakeLocalMediaRepo, *nzbTestMetadata, string) {
	t.Helper()
	s, repo, root := newScanTestService(t, libraryType)
	metadata := &nzbTestMetadata{}
	s.metadata = metadata
	return s, repo, metadata, root
}

// TestScanMatchesNZBFiles: an NZB in a library root is matched by its name,
// sized by its release (so a minimum file size does not drop it) and never
// probed; a file that is no NZB is not listed.
func TestScanMatchesNZBFiles(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeMovie)
	repo.library.MinFileSizeBytes = 1500
	writeTestNZB(t, filepath.Join(root, "Quiet.River.2023.1080p.WEB-DL.x264-GRP.NZB"), "x.part1.rar", "x.part2.rar", "x.vol0+1.par2")
	writeTestNZB(t, filepath.Join(root, "Tiny.Clip.2020.nzb"), "clip.mkv")
	if err := os.WriteFile(filepath.Join(root, "Broken.2021.nzb"), []byte("<html>limit reached</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 1 || got[0] != "Quiet.River.2023.1080p.WEB-DL.x264-GRP.NZB" {
		t.Fatalf("items %q", got)
	}
	item := repo.items["Quiet.River.2023.1080p.WEB-DL.x264-GRP.NZB"]
	if item.MatchStatus != models.LocalMediaMatchStatusMatched || item.MatchedTitleID != nzbTestMovie.ID || item.DetectedYear != 2023 {
		t.Errorf("match %+v", item)
	}
	if item.SizeBytes != 2000 || item.Probe != nil {
		t.Errorf("size %d, probe %+v", item.SizeBytes, item.Probe)
	}
	// A rescan keeps the item; a deleted file goes.
	id := item.ID
	scanTestLibrary(t, s)
	if again := repo.items["Quiet.River.2023.1080p.WEB-DL.x264-GRP.NZB"]; again == nil || again.ID != id || again.SizeBytes != 2000 {
		t.Fatalf("rescan %+v", again)
	}
	if err := os.Remove(item.FilePath); err != nil {
		t.Fatal(err)
	}
	scanTestLibrary(t, s)
	if len(repo.items) != 0 {
		t.Fatalf("still listed: %q", itemPaths(repo))
	}
}

// TestScanTakesNZBFilesInSubfolders: an NZB in a subfolder is listed for the
// episodes that have no video there, in its folder or below; hidden files and
// folders named like an NZB are none.
func TestScanTakesNZBFilesInSubfolders(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	show := filepath.Join(root, "Dark Harbor {tvdb-1}")
	writeTestFile(t, filepath.Join(show, "Season 1", "Dark Harbor - S01E01-E02.mkv"))
	writeTestFile(t, filepath.Join(show, "Season 2", "Hafen im Dunkeln S02E01.mkv")) // the series by another name
	writeTestNZB(t, filepath.Join(show, "Season 1", "Dark.Harbor.S01E02.1080p-GRP.nzb"), "a.rar")
	writeTestNZB(t, filepath.Join(show, "Season 1", "Dark.Harbor.S01E03.1080p-GRP.nzb"), "a.rar")
	writeTestNZB(t, filepath.Join(show, "Season 1", "._Dark.Harbor.S01E04.1080p-GRP.nzb"), "a.rar")
	writeTestNZB(t, filepath.Join(show, "Season 1", "[Fansub] Dark Harbor - 05.nzb"), "a.rar") // season from the folder
	writeTestNZB(t, filepath.Join(show, "Dark.Harbor.S02.2160p-GRP.nzb"), "8fj3k.rar", "8fj3k.r00")
	if err := os.MkdirAll(filepath.Join(show, "Dark.Harbor.S01E06.nzb"), 0o755); err != nil {
		t.Fatal(err)
	}
	// What a download client left: no episode in the names, but the same name.
	writeTestFile(t, filepath.Join(root, "x8Kd2", "x8Kd2.mkv"))
	writeTestNZB(t, filepath.Join(root, "x8Kd2", "x8Kd2.nzb"), "a.rar")

	want := []string{
		"Dark Harbor {tvdb-1}/Dark.Harbor.S02.2160p-GRP.nzb/Dark.Harbor.S02E02.2160p-GRP.nzb",
		"Dark Harbor {tvdb-1}/Season 1/Dark Harbor - S01E01-E02.mkv",
		"Dark Harbor {tvdb-1}/Season 1/Dark.Harbor.S01E03.1080p-GRP.nzb",
		"Dark Harbor {tvdb-1}/Season 1/[Fansub] Dark Harbor - 05.nzb",
		"Dark Harbor {tvdb-1}/Season 2/Hafen im Dunkeln S02E01.mkv",
		"x8Kd2/x8Kd2.mkv",
	}
	check := func(when string) {
		t.Helper()
		sort.Strings(want)
		scanTestLibrary(t, s)
		if got := itemPaths(repo); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s: items\n%s", when, strings.Join(got, "\n"))
		}
	}
	check("first scan")
	check("rescan")
	fansub := repo.items[filepath.FromSlash("Dark Harbor {tvdb-1}/Season 1/[Fansub] Dark Harbor - 05.nzb")]
	if fansub.SeasonNumber != 1 || fansub.EpisodeNumber != 5 || fansub.MatchedTitleID != nzbTestSeries.ID {
		t.Errorf("S%dE%d of %q", fansub.SeasonNumber, fansub.EpisodeNumber, fansub.MatchedTitleID)
	}

	// The episode comes as a video, and goes again.
	video := "Dark Harbor {tvdb-1}/Season 1/Dark Harbor - S01E03.mkv"
	writeTestFile(t, filepath.Join(root, filepath.FromSlash(video)))
	nzb := want[2]
	want[2] = video
	check("with the video")
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(video))); err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if want[i] == video {
			want[i] = nzb
		}
	}
	check("without the video")
}

// TestScanTakesMovieNZBFilesInSubfolders: another movie's video in the folder,
// or the same movie's elsewhere, does not keep an NZB out.
func TestScanTakesMovieNZBFilesInSubfolders(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeMovie)
	writeTestFile(t, filepath.Join(root, "Rivers", "Loud River (2023).mkv"))
	writeTestNZB(t, filepath.Join(root, "Rivers", "Quiet.River.2023.1080p-GRP.nzb"), "a.rar")
	writeTestFile(t, filepath.Join(root, "Quiet River (2023)", "Quiet River (2023).mkv"))
	writeTestNZB(t, filepath.Join(root, "Quiet River (2023)", "Quiet.River.2023.2160p-GRP.nzb"), "a.rar")
	writeTestNZB(t, filepath.Join(root, "Quiet.River.2023.720p-GRP.nzb"), "a.rar") // in the root: always
	// What comes with a movie is not the movie.
	writeTestFile(t, filepath.Join(root, "Extras", "Quiet River (2023)-trailer.mkv"))
	writeTestFile(t, filepath.Join(root, "Extras", "Quiet.River.2023.sample.mkv"))
	writeTestFile(t, filepath.Join(root, "Extras", "Featurettes", "Quiet River (2023).mkv"))
	writeTestNZB(t, filepath.Join(root, "Extras", "Quiet.River.2023.1080p-GRP.nzb"), "a.rar")
	scanTestLibrary(t, s)
	want := []string{
		"Extras/Featurettes/Quiet River (2023).mkv",
		"Extras/Quiet River (2023)-trailer.mkv",
		"Extras/Quiet.River.2023.1080p-GRP.nzb",
		"Extras/Quiet.River.2023.sample.mkv",
		"Quiet River (2023)/Quiet River (2023).mkv",
		"Quiet.River.2023.720p-GRP.nzb",
		"Rivers/Loud River (2023).mkv",
		"Rivers/Quiet.River.2023.1080p-GRP.nzb",
	}
	if got := itemPaths(repo); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("items\n%s", strings.Join(got, "\n"))
	}

	// A match made by hand stays, also when a video comes.
	path := filepath.FromSlash("Rivers/Quiet.River.2023.1080p-GRP.nzb")
	repo.items[path].MatchStatus, repo.items[path].MatchedTitleID = models.LocalMediaMatchStatusManual, "tmdb:movie:999"
	writeTestFile(t, filepath.Join(root, "Rivers", "Quiet River (2023).mkv"))
	scanTestLibrary(t, s)
	if item := repo.items[path]; item == nil || item.MatchedTitleID != "tmdb:movie:999" {
		t.Fatalf("matched by hand: %+v", item)
	}
}

// TestScanFailsWhenVideosBecomeUnreadable: dead links to all videos fail the
// scan also when an NZB can be read, but not where there never was a video.
func TestScanFailsWhenVideosBecomeUnreadable(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeMovie)
	writeTestNZB(t, filepath.Join(root, "Quiet.River.2023.nzb"), "a.rar")
	link := filepath.Join(root, "Loud River (2023).mkv")
	must(t, os.Symlink(filepath.Join(root, "away", "Loud River (2023).mkv"), link))
	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 1 {
		t.Fatalf("items %q", got)
	}
	writeTestFile(t, filepath.Join(root, "away", "Loud River (2023).mkv"))
	scanTestLibrary(t, s)
	want := itemPaths(repo)
	must(t, os.RemoveAll(filepath.Join(root, "away")))
	if _, err := s.RunScan(context.Background(), "lib"); err == nil || len(repo.items) != len(want) {
		t.Fatalf("scan: %v, items %q, want %q", err, itemPaths(repo), want)
	}
}

// TestScanLeavesCoveredNZBUnread: an NZB whose video lies next to it costs no
// more than its name.
func TestScanLeavesCoveredNZBUnread(t *testing.T) {
	s, _, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeMovie)
	writeTestFile(t, filepath.Join(root, "Quiet River (2023)", "Quiet River (2023).mkv"))
	covered := filepath.Join(root, "Quiet River (2023)", "Quiet.River.2023.2160p-GRP.nzb")
	writeTestNZB(t, covered, "a.rar")
	listed := filepath.Join(root, "Loud.River.2023.nzb")
	writeTestNZB(t, listed, "a.rar")
	scanTestLibrary(t, s)
	if read := s.nzbContents["lib"]; len(read) != 1 || read[listed].contents.sizeBytes != 1000 {
		t.Fatalf("read %+v", read)
	}
}

// TestScanListsSeasonPackEpisodes: a season pack is listed as its episodes,
// told by the names inside the NZB or, when those are scrambled, by the
// season's aired episodes.
func TestScanListsSeasonPackEpisodes(t *testing.T) {
	s, repo, metadata, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	writeTestNZB(t, filepath.Join(root, "Dark.Harbor.S01.1080p-GRP.nzb"),
		"Dark.Harbor.S01E01.1080p-GRP.part1.rar", "Dark.Harbor.S01E01.1080p-GRP.part2.rar", "Dark.Harbor.S01E02.1080p-GRP.part1.rar", "Dark.Harbor.S01E02.1080p-GRP.par2")
	writeTestNZB(t, filepath.Join(root, "Dark.Harbor.S02.2160p-GRP.nzb"), "8fj3k.rar", "8fj3k.r00", "8fj3k.r01", "8fj3k.r02")
	writeTestNZB(t, filepath.Join(root, "Dark.Harbor.S03E05.720p-GRP.nzb"), "zz.rar")

	scanTestLibrary(t, s)
	want := []string{
		"Dark.Harbor.S01.1080p-GRP.nzb/Dark.Harbor.S01E01.1080p-GRP.nzb",
		"Dark.Harbor.S01.1080p-GRP.nzb/Dark.Harbor.S01E02.1080p-GRP.nzb",
		"Dark.Harbor.S02.2160p-GRP.nzb/Dark.Harbor.S02E01.2160p-GRP.nzb",
		"Dark.Harbor.S02.2160p-GRP.nzb/Dark.Harbor.S02E02.2160p-GRP.nzb",
		"Dark.Harbor.S03E05.720p-GRP.nzb",
	}
	if got := itemPaths(repo); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("items\n%s", strings.Join(got, "\n"))
	}
	sizes := []int64{2000, 1000, 2000, 2000, 1000}
	ids := map[string]string{}
	for i, path := range want {
		item := repo.items[filepath.FromSlash(path)]
		ids[path] = item.ID
		if item.SizeBytes != sizes[i] || item.MatchedTitleID != nzbTestSeries.ID || item.FileName != filepath.Base(path) {
			t.Errorf("%s: size %d, title %q, name %q", path, item.SizeBytes, item.MatchedTitleID, item.FileName)
		}
	}
	if item := repo.items[filepath.FromSlash(want[3])]; item.SeasonNumber != 2 || item.EpisodeNumber != 2 {
		t.Errorf("S02E02 is S%dE%d", item.SeasonNumber, item.EpisodeNumber)
	}

	// The library copy of an episode is found like a file's.
	copies, err := s.FindLibraryCopies(context.Background(), models.LocalMediaMatchQuery{MediaType: "series", TitleID: nzbTestSeries.ID, TVDBID: "1"}, 2, 2, 0)
	if err != nil || len(copies) != 1 || copies[0].Item.ID != ids[want[3]] {
		t.Fatalf("copies %+v, %v", copies, err)
	}

	same := func(when string) {
		t.Helper()
		if got := itemPaths(repo); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s: items\n%s", when, strings.Join(got, "\n"))
		}
		for path, id := range ids {
			item := repo.items[filepath.FromSlash(path)]
			if item.MatchedTitleID != nzbTestSeries.ID || id != "" && item.ID != id {
				t.Errorf("%s: %s became %s, title %q", when, id, item.ID, item.MatchedTitleID)
			}
		}
	}
	// A pack keeps its episodes while the metadata provider is down, and while
	// its file is being replaced.
	metadata.offline = true
	scanTestLibrary(t, s)
	same("offline")
	pack := filepath.Join(root, "Dark.Harbor.S02.2160p-GRP.nzb")
	if err := os.WriteFile(pack, []byte("<nzb><file sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	scanTestLibrary(t, s)
	same("half copied")
	metadata.offline = false
	writeTestNZB(t, pack, "8fj3k.rar", "8fj3k.r00", "8fj3k.r01", "8fj3k.r02")
	scanTestLibrary(t, s)
	same("copied")

	// Episodes a scan did not get to, or that a filter kept out, come back.
	delete(repo.items, filepath.FromSlash(want[2]))
	ids[want[2]] = ""
	scanTestLibrary(t, s)
	same("after an interrupted scan")
	repo.library.MinFileSizeBytes = 1500
	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 3 {
		t.Fatalf("minimum size: items\n%s", strings.Join(got, "\n"))
	}
	repo.library.MinFileSizeBytes = 0
	ids[want[1]], ids[want[4]] = "", ""
	scanTestLibrary(t, s)
	same("without the minimum size")
}

// TestScanExpandsPackMatchedByHand: a pack whose name says nothing is one
// item; once an admin matched it, the next scan lists its episodes, which keep
// that match when the file is replaced.
func TestScanExpandsPackMatchedByHand(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	name := "DkHrb.S02.nzb"
	writeTestNZB(t, filepath.Join(root, name), "q1.rar", "q2.rar")
	scanTestLibrary(t, s)
	item := repo.items[name]
	if item == nil || len(repo.items) != 1 || item.MatchStatus != models.LocalMediaMatchStatusUnmatched {
		t.Fatalf("items %q", itemPaths(repo))
	}
	series := nzbTestSeries
	item.MatchStatus, item.MatchedTitleID, item.Metadata = models.LocalMediaMatchStatusManual, series.ID, &series
	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 2 || got[1] != name+"/DkHrb.S02E02.nzb" {
		t.Fatalf("items %q", got)
	}
	writeTestNZB(t, filepath.Join(root, name), "q1.rar", "q2.rar", "q3.rar", "q4.rar")
	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 2 {
		t.Fatalf("replaced: items %q", got)
	}
	for path, item := range repo.items {
		if item.MatchedTitleID != series.ID || item.MatchStatus != models.LocalMediaMatchStatusManual || item.SizeBytes != 2000 {
			t.Errorf("%s: %s %q, size %d", path, item.MatchStatus, item.MatchedTitleID, item.SizeBytes)
		}
	}
}

// TestNZBIsLastChoice: a video file wins over an NZB, however small it is.
func TestNZBIsLastChoice(t *testing.T) {
	copyOf := func(path string, size int64) LibraryCopy {
		return LibraryCopy{Item: models.LocalMediaItem{ID: path, FilePath: path, SizeBytes: size}}
	}
	for _, copies := range [][]LibraryCopy{
		{copyOf("a.nzb", 900), copyOf("b.mkv", 10)},
		{copyOf("b.mkv", 10), copyOf("a.nzb", 900)},
	} {
		if best, err := PickLibraryCopy(copies, nil); err != nil || best.Item.ID != "b.mkv" {
			t.Errorf("picked %+v, %v", best, err)
		}
	}
	if nzb, video := localMediaQualityScore(copyOf("a.nzb", 90<<30).Item), localMediaQualityScore(copyOf("b.mkv", 10).Item); nzb >= video {
		t.Errorf("listings put the NZB (%d) before the video (%d)", nzb, video)
	}
	if best, _ := PickLibraryCopy([]LibraryCopy{copyOf("a.nzb", 1), copyOf("b.nzb", 2)}, nil); best.Item.ID != "b.nzb" {
		t.Errorf("of two NZB files picked %s", best.Item.ID)
	}
}

// TestProviderDoesNotServeNZBFile: the NZB itself is never streamed as video.
func TestProviderDoesNotServeNZBFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Quiet.River.2023.nzb")
	writeTestNZB(t, path, "a.rar")
	repo := &fakeLocalMediaRepo{library: &models.LocalMediaLibrary{ID: "lib", RootPath: root, RootPaths: []string{root}},
		items: map[string]*models.LocalMediaItem{"n": {ID: "n", LibraryID: "lib", FilePath: path, FileName: filepath.Base(path)}}}
	video := filepath.Join(root, "Quiet.River.2023.mkv")
	if err := os.WriteFile(video, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo.items["v"] = &models.LocalMediaItem{ID: "v", LibraryID: "lib", FilePath: video, FileName: filepath.Base(video)}
	p := NewProvider(&Service{repo: repo})
	if resp, err := p.Stream(context.Background(), streaming.Request{Path: BuildStreamPath(*repo.items["v"]), Method: "GET"}); err != nil {
		t.Fatalf("a video in the same library: %v", err)
	} else {
		resp.Close()
	}
	stream := BuildStreamPath(*repo.items["n"])
	if _, err := p.Stream(context.Background(), streaming.Request{Path: stream, Method: "GET"}); !errors.Is(err, streaming.ErrNotFound) {
		t.Errorf("Stream: %v", err)
	}
	if url, err := p.GetDirectURL(context.Background(), stream); !errors.Is(err, streaming.ErrNotFound) {
		t.Errorf("GetDirectURL: %q, %v", url, err)
	}
}

// TestScanMatchesNZBsLikeVideos: a season that lies there half as videos and
// half as NZB files, and one in a pack, go to the series that has its episodes.
func TestScanMatchesNZBsLikeVideos(t *testing.T) {
	const release = "Night.Shift.S01E%02d.1080p.WEB.H264-GRP"
	for name, write := range map[string]func(t *testing.T, root string){
		"files": func(t *testing.T, root string) {
			for episode := 1; episode <= 20; episode += 2 {
				writeTestNZB(t, filepath.Join(root, fmt.Sprintf(release, episode)+".nzb"), "a.mkv")
				writeTestFile(t, filepath.Join(root, fmt.Sprintf(release, episode+1)+".mkv"))
			}
		},
		"pack": func(t *testing.T, root string) {
			var packed []string
			for episode := 1; episode <= 20; episode++ {
				packed = append(packed, fmt.Sprintf(release, episode)+".mkv")
			}
			writeTestNZB(t, filepath.Join(root, "Night.Shift.S01.1080p.WEB.H264-GRP.nzb"), packed...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, repo, _, root := newFoundTitlesService(t, models.LocalMediaLibraryTypeShow)
			write(t, root)
			scanTestLibrary(t, s)
			if len(repo.items) != 20 {
				t.Errorf("%d items", len(repo.items))
			}
			for path, item := range repo.items {
				if item.MatchedTitleID != "shift-old" || item.MatchStatus != models.LocalMediaMatchStatusMatched {
					t.Errorf("%s: matched to %q (%s)", path, item.MatchedTitleID, item.MatchStatus)
				}
			}
		})
	}
}

// TestScanListsSpecialNumberedZero: an episode 0 is no season pack.
func TestScanListsSpecialNumberedZero(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	writeTestNZB(t, filepath.Join(root, "Dark.Harbor.S02E00.Pilot.1080p-GRP.nzb"), "x.rar")
	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 1 || got[0] != "Dark.Harbor.S02E00.Pilot.1080p-GRP.nzb" {
		t.Fatalf("items %q", got)
	}
}

// TestScanListsAllSeasonsOfAPack: also when the names inside say nothing.
func TestScanListsAllSeasonsOfAPack(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	writeTestNZB(t, filepath.Join(root, "Dark.Harbor.S01-S02.1080p-GRP.nzb"), "x.rar", "x.r00", "x.r01")
	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 3 || !strings.HasSuffix(got[0], "S01E01.nzb") || !strings.HasSuffix(got[2], "S02E02.nzb") {
		t.Fatalf("items %q", got)
	}
}

// TestScanKeepsNZBWithAMissingEpisode: a video of one of its two episodes does
// not stand for both.
func TestScanKeepsNZBWithAMissingEpisode(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	folder := filepath.Join(root, "Dark Harbor")
	writeTestFile(t, filepath.Join(folder, "Dark.Harbor.S02E01.720p.mkv"))
	writeTestNZB(t, filepath.Join(folder, "Dark.Harbor.S02E01-E02.1080p-GRP.nzb"), "x.rar")
	scanTestLibrary(t, s)
	if len(repo.items) != 2 {
		t.Fatalf("items %q", itemPaths(repo))
	}
	writeTestFile(t, filepath.Join(folder, "Dark.Harbor.S02E02.720p.mkv"))
	scanTestLibrary(t, s)
	for _, path := range itemPaths(repo) {
		if IsNZBFile(path) {
			t.Errorf("%s is listed next to both videos", path)
		}
	}
}

// TestScanLeavesOutCoveredEpisodesOfPackMatchedByHand: only the item that was
// matched itself stays next to its video, and at least one has the match.
func TestScanLeavesOutCoveredEpisodesOfPackMatchedByHand(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	folder := filepath.Join(root, "Dark Harbor")
	const pack = "Dark Harbor/DkHrb.S02.nzb"
	writeTestFile(t, filepath.Join(folder, "Dark.Harbor.S02E01.720p.mkv"))
	writeTestNZB(t, filepath.Join(root, filepath.FromSlash(pack)), "x.rar", "x.r00")
	scanTestLibrary(t, s)
	matchPack := func() {
		t.Helper()
		item, series := repo.items[filepath.FromSlash(pack)], nzbTestSeries
		if item == nil {
			t.Fatalf("items %q", itemPaths(repo))
		}
		item.MatchStatus, item.MatchedTitleID, item.Metadata = models.LocalMediaMatchStatusManual, series.ID, &series
	}
	matchPack()
	for range 2 {
		scanTestLibrary(t, s)
		if got := itemPaths(repo); len(got) != 2 || got[1] != pack+"/DkHrb.S02E02.nzb" {
			t.Fatalf("items %q", got)
		}
	}

	// All of it lies there: one episode keeps the match, scan after scan.
	writeTestFile(t, filepath.Join(folder, "Dark.Harbor.S02E02.720p.mkv"))
	scanTestLibrary(t, s)
	if got := itemPaths(repo); len(got) != 3 {
		t.Fatalf("items %q", got)
	}
	clear(repo.items)
	scanTestLibrary(t, s)
	matchPack()
	for range 2 {
		scanTestLibrary(t, s)
		if item := repo.items[filepath.FromSlash(pack+"/DkHrb.S02E02.nzb")]; len(repo.items) != 3 || item == nil || item.MatchStatus != models.LocalMediaMatchStatusManual {
			t.Fatalf("items %q", itemPaths(repo))
		}
	}
}

// TestScanAsksForUnknownPackOnceADay: like for other files of an unknown title,
// and while the provider is offline only for a few.
func TestScanAsksForUnknownPackOnceADay(t *testing.T) {
	s, repo, metadata, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	for i := range 6 {
		writeTestNZB(t, filepath.Join(root, fmt.Sprintf("Unknown%c.S02.nzb", 'A'+i)), "x.rar", "y.rar")
	}
	scanTestLibrary(t, s)
	scanTestLibrary(t, s)
	metadata.searches = 0
	scanTestLibrary(t, s)
	if metadata.searches != 0 || len(repo.items) != 6 {
		t.Errorf("%d searches, items %q", metadata.searches, itemPaths(repo))
	}
	s.forgetMatchTries("lib")
	scanTestLibrary(t, s)
	if metadata.searches != 6 {
		t.Errorf("%d searches when asked for", metadata.searches)
	}
	s.forgetMatchTries("lib")
	metadata.offline, metadata.searches = true, 0
	scanTestLibrary(t, s)
	if metadata.searches != maxFailedTries {
		t.Errorf("%d searches offline", metadata.searches)
	}
}

// TestScanPacksThatAlwaysFail: packs whose series cannot be looked up any more
// keep their episodes, and the files after them are still looked up.
func TestScanPacksThatAlwaysFail(t *testing.T) {
	s, repo, metadata, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	for _, name := range []string{"S01.720p", "S01.1080p", "S02.720p", "S02.1080p"} {
		writeTestNZB(t, filepath.Join(root, "Dark.Harbor."+name+"-GRP.nzb"), "x.rar", "y.rar")
	}
	const other = "Night.Shift.S01E01.nzb"
	writeTestNZB(t, filepath.Join(root, other), "x.rar")
	scanTestLibrary(t, s)
	want := itemPaths(repo)
	if len(want) != 7 {
		t.Fatalf("items %q", want)
	}
	metadata.broken = "Dark Harbor"
	searched := false
	for range 4 {
		delete(s.retryMatch["lib"], repo.items[other].ID)
		metadata.searches = 0
		scanTestLibrary(t, s)
		searched = searched || metadata.searches > 1
		if got := itemPaths(repo); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("items %q", got)
		}
	}
	if !searched {
		t.Error("the other file was never looked up")
	}
}

// TestFindLibraryCopiesPrefersVideoOfAnotherName: a video that is only found
// among the series' files comes before an NZB of the very episode.
func TestFindLibraryCopiesPrefersVideoOfAnotherName(t *testing.T) {
	s, _, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	writeTestFile(t, filepath.Join(root, "Dark Harbor", "Season 02", "Dark.Harbor.S02E01E02.mkv"))
	writeTestNZB(t, filepath.Join(root, "Dark.Harbor.S02E02.1080p-GRP.nzb"), "x.rar")
	writeTestNZB(t, filepath.Join(root, "Dark.Harbor.S02E03.1080p-GRP.nzb"), "x.rar")
	scanTestLibrary(t, s)
	for episode, want := range map[int]string{2: "Dark.Harbor.S02E01E02.mkv", 3: "Dark.Harbor.S02E03.1080p-GRP.nzb"} {
		copies, err := s.FindLibraryCopies(context.Background(), models.LocalMediaMatchQuery{MediaType: "series", TitleID: nzbTestSeries.ID, TVDBID: "1"}, 2, episode, 0)
		best, _ := PickLibraryCopy(copies, func(LibraryCopy) (bool, error) { return true, nil })
		if err != nil || best == nil || best.Item.FileName != want {
			t.Errorf("episode %d: %+v, %v", episode, copies, err)
		}
		// Without the right to use the video, the NZB is still there.
		best, _ = PickLibraryCopy(copies, func(c LibraryCopy) (bool, error) { return IsNZBFile(c.Item.FilePath), nil })
		if best == nil || !IsNZBFile(best.Item.FilePath) {
			t.Errorf("episode %d: no NZB in %+v", episode, copies)
		}
	}
}

// TestScanKeepsTheOnlyEpisodeMatchedByHand: the match made for one episode of a
// pack stays although its video lies there, as no other episode has it.
func TestScanKeepsTheOnlyEpisodeMatchedByHand(t *testing.T) {
	s, repo, _, root := newNZBTestService(t, models.LocalMediaLibraryTypeShow)
	folder := filepath.Join(root, "Dark Harbor")
	writeTestFile(t, filepath.Join(folder, "readme.txt"))
	writeTestNZB(t, filepath.Join(folder, "DkHrb.S02.nzb"), "DkHrb.S02E01.rar", "DkHrb.S02E02.rar")
	scanTestLibrary(t, s)
	matched := repo.items[filepath.FromSlash("Dark Harbor/DkHrb.S02.nzb/DkHrb.S02E01.nzb")]
	if matched == nil || len(repo.items) != 2 {
		t.Fatalf("items %q", itemPaths(repo))
	}
	series := nzbTestSeries
	matched.MatchStatus, matched.MatchedTitleID, matched.Metadata = models.LocalMediaMatchStatusManual, series.ID, &series
	writeTestFile(t, filepath.Join(folder, "Dark.Harbor.S02E01.720p.mkv"))
	for range 2 {
		scanTestLibrary(t, s)
		if item := repo.items[matched.RelativePath]; item == nil || item.MatchStatus != models.LocalMediaMatchStatusManual || len(repo.items) != 3 {
			t.Fatalf("items %q", itemPaths(repo))
		}
	}
}
