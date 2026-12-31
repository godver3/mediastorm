package importer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"novastream/internal/usenetpool"

	"github.com/javi11/nzbparser"
	"github.com/stretchr/testify/require"
)

var packLayouts = []struct {
	name    string
	volumes rarVolumes
	names   func(string, int) []string
}{
	{"rar3 partNN", rar3Volumes, partNames},
	{"rar3 rNN", rar3Volumes, oldNames},
	{"rar5 partNN", rar5Volumes, partNames},
	{"rar5 rNN", rar5Volumes, oldNames},
}

// episodeArchives posts every episode as an archive of its own and returns
// what the import should hold.
func episodeArchives(episodes int, volumes rarVolumes, names func(string, int) []string) ([]postedFile, map[string][]byte) {
	var files []postedFile
	want := map[string][]byte{}
	for ep := 1; ep <= episodes; ep++ {
		// Archives of different lengths, so no volume number fits them all.
		name, payload := episodeName(ep)+".mkv", episodePayload(ep, 4000+ep*900)
		want[name] = payload
		files = append(files, posted(names(episodeName(ep), 1+ep), volumes([]packedFile{{name: name, data: payload}}, 1+ep))...)
	}
	return files, want
}

func TestImportPackWithOneRarSetPerEpisode(t *testing.T) {
	for _, layout := range packLayouts {
		for _, episodes := range []int{2, 5} {
			for _, password := range []string{"", "secret"} { // a password selects the other decoder
				t.Run(fmt.Sprintf("%s, %d episodes, password %q", layout.name, episodes, password), func(t *testing.T) {
					files, want := episodeArchives(episodes, layout.volumes, layout.names)
					rig := newImportRig(t, files)
					if password != "" {
						rig.setPassword(password)
					}
					dir, err := rig.importNZB()
					require.NoError(t, err)
					require.True(t, rig.meta.DirectoryExists(dir), "a pack must return its directory, got %q", dir)
					rig.requireEpisodes(dir, want)
				})
			}
		}
	}
}

func TestImportPackWithOneFilePerRarSet(t *testing.T) {
	var files []postedFile
	want := map[string][]byte{}
	for ep := 1; ep <= 4; ep++ {
		payload := episodePayload(ep, 5000)
		want[episodeName(ep)+".mkv"] = payload
		files = append(files, posted(oldNames(episodeName(ep), 1), rar5Volumes([]packedFile{{name: episodeName(ep) + ".mkv", data: payload}}, 1))...)
	}
	rig := newImportRig(t, files)
	dir, err := rig.importNZB()
	require.NoError(t, err)
	rig.requireEpisodes(dir, want)
}

func TestImportSingleRarSetWithScrambledNames(t *testing.T) {
	for _, layout := range packLayouts {
		t.Run(layout.name, func(t *testing.T) {
			payload := episodePayload(1, 9000)
			volumes := layout.volumes([]packedFile{{name: "movie.mkv", data: payload}}, 6)
			var names []string
			for i, name := range layout.names("x", 6) {
				names = append(names, fmt.Sprintf("Qx%dRandom.Name%d", i*7919%97, i*31)+strings.TrimPrefix(name, "x"))
			}
			files := posted(names, volumes)
			files[0], files[4] = files[4], files[0]
			rig := newImportRig(t, files)
			target, err := rig.importNZB()
			require.NoError(t, err)
			require.Equal(t, "/Show.S01.1080p.WEB-GRP/movie.mkv", target, "a single video is returned itself")
			rig.requireEpisodes("/Show.S01.1080p.WEB-GRP", map[string][]byte{"movie.mkv": payload})
		})
	}
}

func TestImportPackInOneCommonRarSet(t *testing.T) {
	for _, layout := range packLayouts {
		t.Run(layout.name, func(t *testing.T) {
			var packed []packedFile
			want := map[string][]byte{}
			for ep := 1; ep <= 3; ep++ {
				f := packedFile{name: episodeName(ep) + ".mkv", data: episodePayload(ep, 4000+ep*100)}
				packed = append(packed, f)
				want[f.name] = f.data
			}
			rig := newImportRig(t, posted(layout.names("Show.S01.1080p.WEB-GRP", 7), layout.volumes(packed, 7)))
			dir, err := rig.importNZB()
			require.NoError(t, err)
			require.Equal(t, "/Show.S01.1080p.WEB-GRP", dir)
			rig.requireEpisodes(dir, want)
			names, err := rig.meta.ListDirectory(dir)
			require.NoError(t, err)
			require.Len(t, names, 3, "one archive needs no folder of its own")
		})
	}
}

// Obfuscated packs often hold a file of the same name in every archive. Only
// the archive's name then tells the episodes apart.
func TestImportPackKeepsFilesOfTheSameName(t *testing.T) {
	var files []postedFile
	for ep := 1; ep <= 3; ep++ {
		files = append(files, posted(partNames(episodeName(ep), 2), rar5Volumes([]packedFile{{name: "video.mkv", data: episodePayload(ep, 5000)}}, 2))...)
	}
	rig := newImportRig(t, files)
	dir, err := rig.importNZB()
	require.NoError(t, err)
	got := rig.files(dir)
	require.Len(t, got, 3)
	for ep := 1; ep <= 3; ep++ {
		require.True(t, bytes.Equal(episodePayload(ep, 5000), got[path.Join(dir, episodeName(ep), "video.mkv")]), "episode %d", ep)
	}
}

func TestImportPackWithoutItsBrokenRarSet(t *testing.T) {
	const episodes = 3 // the second one, posted as files 2 to 4, is broken
	for _, tc := range []struct {
		name      string
		breakIt   func(files []postedFile, rig *importRig)
		drop      int // position of a volume the release lacks
		retryable bool
	}{
		{name: "first article missing", breakIt: func(_ []postedFile, rig *importRig) { rig.pool.missing[articleID(2, 0)] = true }},
		{name: "last article of a later volume missing", breakIt: func(_ []postedFile, rig *importRig) { rig.pool.missing[articleID(3, 2)] = true }},
		{name: "volume not in the NZB", drop: 3},
		{name: "first volume not in the NZB", drop: 2},
		{name: "articles cannot be read right now", retryable: true, breakIt: func(_ []postedFile, rig *importRig) {
			for s := range 3 {
				rig.pool.failing[articleID(2, s)] = true
			}
		}},
	} {
		for i, layout := range packLayouts {
			if tc.retryable && i > 0 {
				continue // the parser gives up before the layout matters, after several attempts
			}
			t.Run(tc.name+", "+layout.name, func(t *testing.T) {
				t.Parallel()
				files, want := episodeArchives(episodes, layout.volumes, layout.names)
				delete(want, episodeName(2)+".mkv")
				if tc.drop > 0 {
					files = append(files[:tc.drop:tc.drop], files[tc.drop+1:]...)
				}
				rig := newImportRig(t, files)
				if tc.breakIt != nil {
					tc.breakIt(files, rig)
				}
				dir, err := rig.importNZB()
				require.NoError(t, err)
				rig.requireEpisodes(dir, want)
				require.Equal(t, tc.retryable, rig.retryable)
			})
		}
	}
}

func TestImportPackWithCompressedRarSet(t *testing.T) {
	for _, layout := range packLayouts {
		t.Run(layout.name, func(t *testing.T) {
			files := posted(layout.names(episodeName(1), 2), layout.volumes([]packedFile{{name: "a.mkv", data: episodePayload(1, 5000), compressed: true}}, 2))
			payload := episodePayload(2, 5000)
			files = append(files, posted(layout.names(episodeName(2), 2), layout.volumes([]packedFile{{name: "b.mkv", data: payload}}, 2))...)
			rig := newImportRig(t, files)
			target, err := rig.importNZB()
			require.NoError(t, err)
			// The file itself would play for whichever episode was asked for.
			require.Equal(t, "/Show.S01.1080p.WEB-GRP", target)
			rig.requireEpisodes(target, map[string][]byte{"b.mkv": payload})
			require.False(t, rig.retryable)
		})
	}
}

func TestImportFailsWhenEveryRarSetIsBroken(t *testing.T) {
	files, _ := episodeArchives(3, rar5Volumes, partNames)
	rig := newImportRig(t, files)
	for _, first := range []int{0, 2, 5} {
		rig.pool.missing[articleID(first, 0)] = true
	}
	_, err := rig.importNZB()
	require.Error(t, err)
	require.True(t, IsArticleUnavailable(err), "the release has to be recognised as dead: %v", err)
}

func TestImportMovieBesideAnotherRarSet(t *testing.T) {
	payload := episodePayload(1, 9000)
	movie := posted(partNames("Movie.2020.1080p-GRP", 4), rar5Volumes([]packedFile{{name: "movie.mkv", data: payload}}, 4))
	subs := posted([]string{"Movie.2020.1080p-GRP.subs.rar"}, rar5Volumes([]packedFile{{name: "movie.idx", data: episodePayload(2, 300)}}, 1))

	rig := newImportRig(t, append(append([]postedFile{}, movie...), subs...))
	target, err := rig.importNZB()
	require.NoError(t, err)
	require.Equal(t, "movie.mkv", path.Base(target))
	require.True(t, bytes.Equal(payload, rig.files(path.Dir(target))[target]))

	// Subtitles alone are not an import worth keeping.
	rig = newImportRig(t, append(append([]postedFile{}, movie...), subs...))
	rig.pool.missing[articleID(0, 0)] = true
	_, err = rig.importNZB()
	require.True(t, IsArticleUnavailable(err), "got %v", err)
}

func TestImportNestedRarSets(t *testing.T) {
	want := map[string][]byte{}
	inner := func(ep int, base string) []packedFile {
		name, payload := episodeName(ep)+".mkv", episodePayload(ep, 6000)
		want[name] = payload
		var files []packedFile
		for i, volume := range rar3Volumes([]packedFile{{name: name, data: payload}}, 2) {
			files = append(files, packedFile{name: oldNames(base, 2)[i], data: volume})
		}
		return files
	}

	t.Run("one archive per episode, inner names all alike", func(t *testing.T) {
		clear(want)
		var files []postedFile
		for ep := 1; ep <= 3; ep++ {
			files = append(files, posted(partNames(episodeName(ep), 2), rar5Volumes(inner(ep, "release"), 2))...)
		}
		rig := newImportRig(t, files)
		dir, err := rig.importNZB()
		require.NoError(t, err)
		require.Equal(t, "/Show.S01.1080p.WEB-GRP", dir)
		rig.requireEpisodes(dir, want)
	})
	t.Run("one archive around an archive per episode", func(t *testing.T) {
		for _, base := range []string{"show.e%d", "e%d/release"} {
			clear(want)
			var packed []packedFile
			for ep := 1; ep <= 3; ep++ {
				packed = append(packed, inner(ep, fmt.Sprintf(base, ep))...)
			}
			rig := newImportRig(t, posted(partNames("Show.S01.1080p.WEB-GRP", 5), rar5Volumes(packed, 5)))
			dir, err := rig.importNZB()
			require.NoError(t, err)
			require.Equal(t, "/Show.S01.1080p.WEB-GRP", dir)
			rig.requireEpisodes(dir, want)
		}
	})
}

func TestImportPackWithOne7zPerEpisode(t *testing.T) {
	for _, volumes := range []int{1, 3} {
		for _, broken := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d volumes, broken %t", volumes, broken), func(t *testing.T) {
				var files []postedFile
				want := map[string][]byte{}
				for ep := 1; ep <= 3; ep++ {
					payload := episodePayload(ep, 5000+ep*500)
					want[episodeName(ep)+".mkv"] = payload
					names := []string{episodeName(ep) + ".7z"}
					for i := 1; volumes > 1 && i <= volumes; i++ {
						names = append(names[:i-1], fmt.Sprintf("%s.7z.%03d", episodeName(ep), i))
					}
					files = append(files, posted(names, sevenZipVolumes(episodeName(ep)+".mkv", payload, volumes))...)
				}
				rig := newImportRig(t, files)
				if broken {
					rig.pool.missing[articleID(volumes, 0)] = true
					delete(want, episodeName(2)+".mkv")
				}
				dir, err := rig.importNZB()
				require.NoError(t, err)
				require.Equal(t, "/Show.S01.1080p.WEB-GRP", dir)
				rig.requireEpisodes(dir, want)
			})
		}
	}
}

// The NZB of the Usenet self-test as it was posted: one 7z in three volumes,
// out of order and between PAR2 files. Only the content of the articles is made
// up.
func TestImportRealNZBWithOneSplit7z(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "handlers", "testdata", "big-buck-bunny.nzb"))
	require.NoError(t, err)
	parsed, err := nzbparser.Parse(bytes.NewReader(raw))
	require.NoError(t, err)

	volumes := map[string]nzbparser.NzbFile{}
	articles, par2 := 0, 0
	rig := newImportRig(t, nil)
	rig.nzb = raw
	for _, f := range parsed.Files {
		if strings.HasSuffix(f.Filename, ".par2") {
			par2++
			for _, s := range f.Segments {
				rig.pool.articles[s.ID] = article{name: f.Filename, fileSize: int64(100 * len(f.Segments)), data: make([]byte, 100)}
			}
			continue
		}
		volumes[f.Filename] = f
		articles += len(f.Segments)
	}
	require.Len(t, volumes, 3)
	require.Equal(t, 6, par2)

	const name, articleSize = "BigBuckBunny.640x360.m4v", 1000
	payload := episodePayload(1, articles*articleSize-articleSize/2)
	rest := sevenZipVolumes(name, payload, 1)[0]
	require.LessOrEqual(t, len(rest), articles*articleSize)
	for i := 1; i <= 3; i++ {
		volume := fmt.Sprintf("BigBuckBunny_640x360.m4v.7z.%03d", i)
		segments := volumes[volume].Segments
		require.NotEmpty(t, segments, volume)
		data := rest[:min(len(rest), len(segments)*articleSize)]
		rest = rest[len(data):]
		for part := range slices.Chunk(data, articleSize) {
			rig.pool.articles[segments[0].ID] = article{name: volume, fileSize: int64(len(data)), data: part}
			segments = segments[1:]
		}
		require.Empty(t, segments)
	}

	target, err := rig.importNZB()
	require.NoError(t, err)
	require.False(t, rig.retryable)
	require.Equal(t, "/Show.S01.1080p.WEB-GRP/"+name, target)
	require.Equal(t, map[string][]byte{target: payload}, rig.files(path.Dir(target)))
}

func joined(lists ...[]postedFile) []postedFile { return slices.Concat(lists...) }

func onePacked(names []string, volumes rarVolumes, inner string, payload []byte) []postedFile {
	return posted(names, volumes([]packedFile{{name: inner, data: payload}}, len(names)))
}

// The video that is left must not play in place of the one that is lost.
func TestImportFailsWithoutAPartOfAMovie(t *testing.T) {
	for _, layout := range packLayouts {
		t.Run("one of two discs, "+layout.name, func(t *testing.T) {
			rig := newImportRig(t, joined(
				onePacked(layout.names("Movie.CD1", 3), layout.volumes, "movie.cd1.avi", episodePayload(1, 9000)),
				onePacked(layout.names("Movie.CD2", 3), layout.volumes, "movie.cd2.avi", episodePayload(2, 9000))))
			target, err := rig.importNZB()
			require.NoError(t, err)
			require.Len(t, rig.files(target), 2)

			rig.pool.missing[articleID(1, 0)] = true
			_, err = rig.importNZB()
			require.True(t, IsArticleUnavailable(err), "got %v", err)
		})
		t.Run("sample left, "+layout.name, func(t *testing.T) {
			rig := newImportRig(t, joined(
				onePacked(layout.names("Movie.2020", 3), layout.volumes, "movie.mkv", episodePayload(1, 9000)),
				onePacked(layout.names("Movie.2020.sample", 1), layout.volumes, "grp-movie.mkv", episodePayload(2, 900))))
			target, err := rig.importNZB()
			require.NoError(t, err)
			require.Equal(t, "movie.mkv", path.Base(target), "the sample is no second video")

			rig.pool.missing[articleID(1, 0)] = true
			_, err = rig.importNZB()
			require.True(t, IsArticleUnavailable(err), "got %v", err)
		})
	}
}

// Obfuscated archive names say nothing about episodes, the files in them may.
func TestImportPackWithObfuscatedArchiveNames(t *testing.T) {
	var files []postedFile
	want := map[string][]byte{}
	for ep := 1; ep <= 3; ep++ {
		payload := episodePayload(ep, 6000)
		want[episodeName(ep)+".mkv"] = payload
		files = append(files, onePacked(partNames(fmt.Sprintf("%032x", ep*7919), 2), rar5Volumes, episodeName(ep)+".mkv", payload)...)
	}
	rig := newImportRig(t, files)
	rig.pool.missing[articleID(2, 0)] = true
	delete(want, episodeName(2)+".mkv")
	dir, err := rig.importNZB()
	require.NoError(t, err)
	rig.requireEpisodes(dir, want)

	// The one episode left could be any.
	rig.pool.missing[articleID(4, 0)] = true
	_, err = rig.importNZB()
	require.True(t, IsArticleUnavailable(err), "got %v", err)
}

// An extra that cannot be read leaves the import as if it had not been posted.
func TestImportIgnoresABrokenSideArchive(t *testing.T) {
	payload := episodePayload(1, 9000)
	for _, layout := range packLayouts {
		for name, subs := range map[string][]postedFile{
			"compressed": posted([]string{"abc.subs.rar"}, layout.volumes([]packedFile{{name: "movie.idx", data: episodePayload(2, 300), compressed: true}}, 1)),
			"no archive": {{subject: "abc.subs.rar", data: []byte(strings.Repeat("not a rar archive", 40))}},
		} {
			t.Run(name+", "+layout.name, func(t *testing.T) {
				rig := newImportRig(t, joined(subs, onePacked(layout.names("abc", 3), layout.volumes, "monster.s04e07.mkv", payload)))
				target, err := rig.importNZB()
				require.NoError(t, err)
				require.Equal(t, "monster.s04e07.mkv", path.Base(target))
				require.False(t, rig.retryable)
				require.Equal(t, payload, rig.files(path.Dir(target))[target])
			})
		}
	}
}

// No two volumes share a name here, so nothing shows which of them belong
// together. They stay together, as before.
func TestImportScrambledRarSetBesideASideArchive(t *testing.T) {
	payload := episodePayload(1, 9000)
	for _, volumes := range []rarVolumes{rar3Volumes, rar5Volumes} {
		rig := newImportRig(t, joined(
			onePacked([]string{"movie.subs.rar"}, volumes, "movie.idx", episodePayload(2, 300)),
			onePacked([]string{"kq3.rar", "zz9.r00"}, volumes, "movie.mkv", payload)))
		target, err := rig.importNZB()
		require.NoError(t, err)
		require.Equal(t, "/Show.S01.1080p.WEB-GRP/movie.mkv", target)
		require.Equal(t, payload, rig.files(path.Dir(target))[target])
	}
}

func TestImportPackWithoutAVolumeOfOne7z(t *testing.T) {
	for drop := range 3 {
		t.Run(fmt.Sprintf("volume %d", drop+1), func(t *testing.T) {
			var files []postedFile
			want := map[string][]byte{}
			for ep := 1; ep <= 3; ep++ {
				name, payload := episodeName(ep)+".mkv", episodePayload(ep, 9000)
				var names []string
				for i := 1; i <= 3; i++ {
					names = append(names, fmt.Sprintf("%s.7z.%03d", episodeName(ep), i))
				}
				set := posted(names, sevenZipVolumes(name, payload, 3))
				if ep == 2 {
					set = slices.Delete(set, drop, drop+1)
				} else {
					want[name] = payload
				}
				files = append(files, set...)
			}
			rig := newImportRig(t, files)
			dir, err := rig.importNZB()
			require.NoError(t, err)
			rig.requireEpisodes(dir, want)
			require.False(t, rig.retryable, "the volume will not turn up later")
		})
	}
}

func TestWeighLostArchives(t *testing.T) {
	cause := errors.New("broken")
	lost := func(name string, size int64) []archiveFailure {
		return []archiveFailure{{name: name, size: size, err: cause}}
	}
	video := func(path string) []importedVideo { return []importedVideo{{path: path, size: 9000}} }
	for _, tc := range []struct {
		name          string
		lost          []archiveFailure
		videos        []importedVideo
		partial, fail bool
	}{
		{name: "nothing lost", videos: video("movie.mkv")},
		{name: "nothing left", lost: lost("Movie", 9000), fail: true},
		{name: "another episode", lost: lost("Show.S01E02", 9000), videos: video("Show.S01E01/a.mkv"), partial: true},
		{name: "another absolute episode", lost: lost("[Group] Show - 11", 9000), videos: video("[Group] Show - 10/a.mkv"), partial: true},
		{name: "one of two discs", lost: lost("Movie.CD1", 9000), videos: video("Movie.CD2/a.avi"), fail: true},
		{name: "half an episode", lost: lost("Show.S01E01.CD1", 8000), videos: video("Show.S01E01.CD2/a.avi"), fail: true},
		{name: "small extra", lost: lost("Movie.subs", 300), videos: video("Movie/a.mkv")},
		{name: "extra of the episode", lost: lost("Show.S01E05.soundtrack", 3000), videos: video("Show.S01E05/a.mkv")},
		{name: "numbered disc", lost: lost("Movie.2020.CD-01", 9000), videos: video("Movie.2020.CD-02/a.avi"), fail: true},
		{name: "numbered part", lost: lost("grp-movie-01", 9000), videos: video("grp-movie-02/a.avi"), fail: true},
		{name: "disc of an episode pack", lost: lost("Show.S01E01-DVD1", 9000), videos: video("Show.S01E02-DVD1/a.mkv"), partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			partial, err := weighLostArchives(tc.lost, tc.videos)
			require.Equal(t, tc.partial, partial)
			if tc.fail {
				require.ErrorIs(t, err, cause)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIsSampleArchive(t *testing.T) {
	for name, want := range map[string]bool{
		"Movie.2020.1080p-GRP.sample": true, "movie-sample": true, "Sample": true, "sample-movie": true,
		"Movie.2020.1080p-GRP": false, "The.Sample.2020.1080p-GRP": false, "Resample": false, "": false,
	} {
		require.Equal(t, want, isSampleArchive(name), name)
	}
}

func TestSplitArchiveSets(t *testing.T) {
	many := func(lists ...[]string) []string {
		var all []string
		for _, list := range lists {
			all = append(all, list...)
		}
		return all
	}
	for _, tc := range []struct {
		name  string
		files []string
		want  map[string]int // volumes by folder; nil: all stay together
	}{
		{name: "one set", files: partNames("a", 12)},
		{name: "one old set", files: oldNames("a", 12)},
		{name: "a lone volume", files: []string{"a.rar"}},
		{name: "letter case differs within a set", files: []string{"A.rar", "a.r00", "a.R01"}},
		{name: "a volume posted twice", files: many(partNames("a", 3), []string{"a.part02.rar"})},
		{name: "a set with random names", files: []string{"x.part1.rar", "y.part2.rar", "z.part3.rar"}},
		{name: "a set of which some names match", files: []string{"x.part1.rar", "x.part2.rar", "z.part3.rar"}},
		{name: "one volume posted again under another name", files: many(partNames("a", 3), []string{"b.part02.rar"})},
		{name: "several sets with random names", files: []string{"a.part1.rar", "b.part2.rar", "c.part1.rar", "d.part2.rar"}},
		{name: "random names beside side archives", files: []string{"m.subs.rar", "m.proof.rar", "x.rar", "y.r00", "z.r01"}},
		{name: "random names, first volume posted twice", files: []string{"x.part1.rar", "y.part2.rar", "z.part1.rar"}},
		{name: "archives of one volume", files: []string{"a.rar", "b.rar"}, want: map[string]int{"a": 1, "b": 1}},
		{name: "two sets", files: many(partNames("a", 3), partNames("b", 2)), want: map[string]int{"a": 3, "b": 2}},
		{name: "two old sets", files: many(oldNames("a", 3), oldNames("b", 2)), want: map[string]int{"a": 3, "b": 2}},
		{name: "over a hundred old volumes", files: many(oldNames("a", 101), []string{"a.s00"}, oldNames("b", 1)), want: map[string]int{"a": 102, "b": 1}},
		{name: "a set without its first volume", files: many(partNames("a", 3), partNames("b", 3)[1:]), want: map[string]int{"a": 3, "b": 2}},
		{name: "a set of which one volume is left", files: many(partNames("a", 3), partNames("b", 3), partNames("c", 3)[2:]), want: map[string]int{"a": 3, "b": 3, "c": 1}},
		{name: "random names beside a lone archive", files: []string{"x.part1.rar", "y.part2.rar", "z.part3.rar", "subs.rar"}, want: map[string]int{"x": 3, "subs": 1}},
		{name: "same name, numbered in two ways", files: many(partNames("a", 2), []string{"a.rar"}), want: map[string]int{"a": 2, "a (2)": 1}},
		{name: "folders", files: []string{"../e1/x.rar", `e2\x.rar`}, want: map[string]int{"e1/x": 1, "e2/x": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var files []ParsedFile
			for _, name := range tc.files {
				files = append(files, ParsedFile{Filename: name})
			}
			sets := splitArchiveSets(files, parseRarVolumeName)
			if tc.want == nil {
				require.Len(t, sets, 1)
				require.Empty(t, sets[0].name)
				require.Equal(t, files, sets[0].files)
				return
			}
			got := map[string]int{}
			for _, set := range sets {
				got[set.name] = len(set.files)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// A sample is left out, whether it can be read or not: the video in it could
// pass for the episode, above all if that one is lost.
func TestImportLeavesOutSampleArchives(t *testing.T) {
	for _, layout := range packLayouts {
		t.Run(layout.name, func(t *testing.T) {
			files, want := episodeArchives(2, layout.volumes, layout.names)
			sample := onePacked([]string{episodeName(2) + ".sample.rar"}, layout.volumes, episodeName(2)+".mkv", episodePayload(9, 400))
			rig := newImportRig(t, joined(files, sample))
			dir, err := rig.importNZB()
			require.NoError(t, err)
			rig.requireEpisodes(dir, want)
		})
	}
}

// An archive with the complete video is not lost because of a small file in it
// that is compressed.
func TestImportMovieWithACompressedFileBesideIt(t *testing.T) {
	payload := episodePayload(1, 9000)
	movie := posted([]string{"Movie.2020.rar", "Movie.2020.r00"}, rar5Volumes([]packedFile{
		{name: "movie.mkv", data: payload},
		{name: "movie.nfo", data: episodePayload(2, 100), compressed: true},
	}, 2))
	subs := onePacked([]string{"Movie.2020-subs.rar"}, rar5Volumes, "movie.idx", episodePayload(3, 300))
	for name, files := range map[string][]postedFile{"movie first": joined(movie, subs), "subs first": joined(subs, movie)} {
		t.Run(name, func(t *testing.T) {
			rig := newImportRig(t, files)
			target, err := rig.importNZB()
			require.NoError(t, err)
			require.Equal(t, "movie.mkv", path.Base(target))
			require.Equal(t, payload, rig.files(path.Dir(target))[target])
		})
	}
}

func newCacheRig(t *testing.T, files []postedFile) (*importRig, *Service) {
	rig := newImportRig(t, files)
	svc, err := NewService(ServiceConfig{}, rig.meta, nil, articlePoolManager{rig.pool}, nil)
	require.NoError(t, err)
	return rig, svc
}

func TestCachedImportOfOneEpisodeIsReplaced(t *testing.T) {
	const url = "https://indexer.example/pack.nzb"
	for _, title := range []string{"Show.S01.1080p.WEB-GRP", "a1b2c3"} {
		t.Run(title, func(t *testing.T) {
			ctx := context.Background()
			files, want := episodeArchives(3, rar5Volumes, partNames)
			rig, svc := newCacheRig(t, files)
			source := ResolvedNZBSource{DownloadURL: url, Title: title}

			// What an importer before version 1 left behind.
			old := "/1_pack/" + episodeName(3) + ".mkv"
			require.NoError(t, rig.meta.WriteFileMetadata(old, svc.metadataService.CreateFileMetadata(1, "", 0, nil, 0, "", "")))
			require.NoError(t, svc.resolvedCache.put(ctx, resolvedNZBHash(rig.nzb), title+".nzb", old, source))
			forgetVersion(t, svc.resolvedCache)

			if title != "a1b2c3" { // the title is all there is to go by before the NZB is there
				entry, ok, err := svc.FindResolvedNZBByDownloadURL(ctx, url)
				require.NoError(t, err)
				require.False(t, ok)
				require.Equal(t, old, entry.StoragePath, "in case the NZB is gone")
			}
			dir, err := svc.ProcessNZBImmediatelyWithSource(ctx, title+".nzb", rig.nzb, source)
			require.NoError(t, err)
			rig.requireEpisodes(dir, want)
			require.True(t, rig.meta.FileExists(old), "it may be playing")

			// The new import is reused.
			entry, ok, err := svc.FindResolvedNZBByDownloadURL(ctx, url)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, dir, entry.StoragePath)
			again, err := svc.ProcessNZBImmediately(ctx, title+".nzb", rig.nzb)
			require.NoError(t, err)
			require.Equal(t, dir, again)
		})
	}
}

// An older importer cut files short if the archives had different numbers of
// volumes. Such a pack looks complete.
func TestCachedFolderOfAPackIsReplaced(t *testing.T) {
	const url = "https://indexer.example/pack.nzb"
	ctx := context.Background()
	files, want := episodeArchives(3, rar5Volumes, partNames)
	rig, svc := newCacheRig(t, files)
	source := ResolvedNZBSource{DownloadURL: url, Title: "a1b2c3"}
	for ep := 1; ep <= 3; ep++ {
		require.NoError(t, rig.meta.WriteFileMetadata("/1_pack/"+episodeName(ep)+".mkv", svc.metadataService.CreateFileMetadata(1000, "", 0, nil, 0, "", "")))
	}
	require.NoError(t, svc.resolvedCache.put(ctx, resolvedNZBHash(rig.nzb), "a1b2c3.nzb", "/1_pack", source))
	forgetVersion(t, svc.resolvedCache)
	entry, ok, err := svc.FindResolvedNZBByDownloadURL(ctx, url)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, "/1_pack", strings.TrimSuffix(entry.StoragePath, "/"))
	dir, err := svc.ProcessNZBImmediatelyWithSource(ctx, "a1b2c3.nzb", rig.nzb, source)
	require.NoError(t, err)
	rig.requireEpisodes(dir, want)
}

// Neither the title nor the NZB need show that an old import lacks something.
func TestCachedImportFromHiddenArchivesIsReplaced(t *testing.T) {
	ctx := context.Background()
	files, want := episodeArchives(3, rar5Volumes, partNames)
	for i := range files { // the articles know the names, the NZB does not
		files[i].yenc = files[i].subject
		files[i].subject = fmt.Sprintf("%032x.part%d.rar", i*7919, i+1)
	}
	rig, svc := newCacheRig(t, files)
	old := "/1_a1b2c3/" + episodeName(3) + ".mkv"
	require.NoError(t, rig.meta.WriteFileMetadata(old, svc.metadataService.CreateFileMetadata(int64(len(want[episodeName(3)+".mkv"])), "", 0, nil, 0, "", "")))
	require.NoError(t, svc.resolvedCache.put(ctx, resolvedNZBHash(rig.nzb), "a1b2c3.nzb", old, ResolvedNZBSource{}))
	forgetVersion(t, svc.resolvedCache)
	dir, err := svc.ProcessNZBImmediately(ctx, "a1b2c3.nzb", rig.nzb)
	require.NoError(t, err)
	rig.requireEpisodes(dir, want)
}

// An import whose articles do not add up to the file came from a nested archive
// that was read wrongly.
func TestCachedImportOfTheWrongLengthIsReplaced(t *testing.T) {
	const url = "https://indexer.example/movie.nzb"
	ctx := context.Background()
	payload := episodePayload(1, 5000)
	rig, svc := newCacheRig(t, posted(partNames("Movie", 2), rar5Volumes([]packedFile{{name: "movie.mkv", data: payload}}, 2)))
	source := ResolvedNZBSource{DownloadURL: url, Title: "Movie.2020"}
	target, err := svc.ProcessNZBImmediatelyWithSource(ctx, "Movie.2020.nzb", rig.nzb, source)
	require.NoError(t, err)
	meta, err := rig.meta.ReadFileMetadata(target)
	require.NoError(t, err)
	meta.SegmentData[0].EndOffset -= 7
	require.NoError(t, rig.meta.WriteFileMetadata(target, meta))
	forgetVersion(t, svc.resolvedCache)

	_, ok, err := svc.FindResolvedNZBByDownloadURL(ctx, url)
	require.NoError(t, err)
	require.False(t, ok)
	target, err = svc.ProcessNZBImmediatelyWithSource(ctx, "Movie.2020.nzb", rig.nzb, source)
	require.NoError(t, err)
	require.Equal(t, payload, rig.files(path.Dir(target))[target])
}

func TestCachedPackThatLacksNothingIsKept(t *testing.T) {
	const url = "https://indexer.example/pack.nzb"
	plain := []postedFile{}
	var packed []packedFile
	for ep := 1; ep <= 3; ep++ {
		payload := episodePayload(ep, 5000)
		plain = append(plain, postedFile{subject: episodeName(ep) + ".mkv", data: payload})
		packed = append(packed, packedFile{name: episodeName(ep) + ".mkv", data: payload})
	}
	for name, files := range map[string][]postedFile{
		"no archives": plain,
		"one archive": posted(partNames("Show.S01", 3), rar5Volumes(packed, 3)),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			_, svc := newCacheRig(t, files)
			rig := newImportRig(t, files)
			source := ResolvedNZBSource{DownloadURL: url, Title: "Show.S01.1080p.WEB-GRP"}
			dir, err := svc.ProcessNZBImmediatelyWithSource(ctx, "pack.nzb", rig.nzb, source)
			require.NoError(t, err)
			forgetVersion(t, svc.resolvedCache)
			_, ok, err := svc.FindResolvedNZBByDownloadURL(ctx, url)
			require.NoError(t, err)
			require.False(t, ok, "its files may be cut short, which the NZB tells")
			again, err := svc.ProcessNZBImmediatelyWithSource(ctx, "pack.nzb", rig.nzb, source)
			require.NoError(t, err)
			require.Equal(t, dir, again)
			_, ok, err = svc.FindResolvedNZBByDownloadURL(ctx, url)
			require.NoError(t, err)
			require.True(t, ok, "once is enough")
		})
	}
}

func TestCachedImportOfOneArchiveIsKept(t *testing.T) {
	ctx := context.Background()
	rig, svc := newCacheRig(t, posted(partNames("Movie", 2), rar5Volumes([]packedFile{{name: "movie.mkv", data: episodePayload(1, 5000)}}, 2)))
	target, err := svc.ProcessNZBImmediately(ctx, "Movie.2020.nzb", rig.nzb)
	require.NoError(t, err)
	forgetVersion(t, svc.resolvedCache)
	for range 2 {
		again, err := svc.ProcessNZBImmediately(ctx, "Movie.2020.nzb", rig.nzb)
		require.NoError(t, err)
		require.Equal(t, target, again)
	}
	idx, err := svc.resolvedCache.loadLocked()
	require.NoError(t, err)
	entry := idx.Entries[resolvedNZBHash(rig.nzb)]
	require.False(t, entry.predatesArchiveSets(), "checked once is enough")
}

func TestImportLackingAnArchiveForNowIsNotReused(t *testing.T) {
	for _, layout := range packLayouts {
		for name, cause := range map[string]error{
			"reset": errors.New("connection reset by peer"),
			// The reader takes these for the end of the article.
			"dropped":               fmt.Errorf("no provider available: %w", io.EOF),
			"dropped in an article": fmt.Errorf("no provider available: %w", io.ErrUnexpectedEOF),
		} {
			t.Run(name+", "+layout.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				files, want := episodeArchives(2, layout.volumes, layout.names)
				rig, svc := newCacheRig(t, files)
				rig.pool.failBody(articleID(0, 0), cause)                         // its headers still arrive
				nzbName := strings.ReplaceAll(name+layout.name, " ", "") + ".nzb" // the tests share a folder
				_, err := svc.ProcessNZBImmediately(ctx, nzbName, rig.nzb)
				require.NoError(t, err)
				require.True(t, svc.HasResolvedNZB(ctx, rig.nzb), "not every play may import it again")
				svc.resolvedCache.keepUntil(resolvedNZBHash(rig.nzb), time.Now())
				require.False(t, svc.HasResolvedNZB(ctx, rig.nzb))

				rig.pool.failBody("", nil)
				dir, err := svc.ProcessNZBImmediately(ctx, nzbName, rig.nzb)
				require.NoError(t, err)
				rig.requireEpisodes(dir, want)
				require.True(t, svc.HasResolvedNZB(ctx, rig.nzb))
			})
		}
	}
}

// The names of the volumes may only be in their articles. One that cannot be
// asked at the time is taken for an archive of its own.
func TestImportWithAVolumeWhoseNameCannotBeReadIsNotReused(t *testing.T) {
	files, want := episodeArchives(3, rar5Volumes, partNames)
	for i := range files {
		files[i].yenc = files[i].subject
		files[i].subject = fmt.Sprintf("%032x.part%d.rar", i*7919, i+1)
	}
	delete(want, episodeName(2)+".mkv")
	rig := newImportRig(t, files)
	rig.pool.failNext[articleID(3, 0)] = 4 // every attempt to get the name
	dir, err := rig.importNZB()
	require.NoError(t, err)
	rig.requireEpisodes(dir, want)
	require.True(t, rig.retryable)
}

// Without its name, a volume may not even look like one.
func TestImportWithAnArchiveThatIsNotRecognizedIsNotReused(t *testing.T) {
	var files []postedFile
	for ep := 1; ep <= 3; ep++ {
		name := episodeName(ep)
		files = append(files, postedFile{subject: fmt.Sprintf("%032x", ep*7919), yenc: name + ".rar",
			data: rar5Volumes([]packedFile{{name: name + ".mkv", data: episodePayload(ep, 5000)}}, 1)[0]})
	}
	for name, failing := range map[string]int{"all names": 0, "without one": 4} {
		t.Run(name, func(t *testing.T) {
			rig := newImportRig(t, files)
			rig.pool.failNext[articleID(1, 0)] = failing
			_, err := rig.importNZB()
			require.NoError(t, err)
			require.Equal(t, failing > 0, rig.retryable)
		})
	}
}

// A release that is asked for while an old import of it plays.
func TestAskingForACachedImportKeepsItsFiles(t *testing.T) {
	ctx := context.Background()
	files, _ := episodeArchives(2, rar5Volumes, partNames)
	rig, svc := newCacheRig(t, files)
	old := "/1_pack/" + episodeName(2) + ".mkv"
	require.NoError(t, rig.meta.WriteFileMetadata(old, svc.metadataService.CreateFileMetadata(1, "", 0, nil, 0, "", "")))
	require.NoError(t, svc.resolvedCache.put(ctx, resolvedNZBHash(rig.nzb), "pack.nzb", old, ResolvedNZBSource{}))
	forgetVersion(t, svc.resolvedCache)
	for range 2 {
		require.False(t, svc.HasResolvedNZB(ctx, rig.nzb))
		require.True(t, rig.meta.FileExists(old))
	}
}

func TestWhatMayPass(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{errors.New("connection reset by peer"), true},
		{fmt.Errorf("sizes: %w", usenetpool.ErrProviderUnavailable), true},
		{NewNonRetryableError("article is not yEnc encoded", usenetpool.ErrNoYencHeaders), false},
		{usenetpool.ErrArticleEmpty, false},
		{usenetpool.ErrArticleNotFoundInProviders, false},
	} {
		files, _ := episodeArchives(2, rar5Volumes, partNames)
		var volumes []nzbparser.NzbFile
		for _, file := range files {
			volumes = append(volumes, nzbparser.NzbFile{Filename: file.subject})
		}
		volume := newArchiveGuard(volumes).recover(0, tt.err)
		require.NotNil(t, volume)
		require.Equal(t, tt.want, mayPass([]archiveFailure{{err: volume.broken}}), "%v", tt.err)
	}
}

// ForgetImporterVersionForTest makes all cached imports those of an older importer.
func (s *Service) ForgetImporterVersionForTest(t *testing.T) { forgetVersion(t, s.resolvedCache) }

func forgetVersion(t *testing.T, cache *resolvedNZBCache) {
	t.Helper()
	idx, err := cache.loadLocked()
	require.NoError(t, err)
	for key, entry := range idx.Entries {
		entry.ImporterVersion = 0
		idx.Entries[key] = entry
	}
	require.NoError(t, cache.saveLocked(idx))
}

func TestPackTitles(t *testing.T) {
	for title, want := range map[string]bool{
		"Show.S01.1080p.WEB-GRP":           true,
		"Show.S01-S03.1080p":               true,
		"Show S01E01-E10 720p":             true,
		"Show.S01E01E02.720p":              true,
		"Show Season 2 Complete":           true,
		"Show.Staffel.3.German":            true,
		"Show.Season.1-3.1080p":            true,
		"Show.Season.02":                   true,
		"[Group] Show (01-12) [1080p]":     true,
		"Show.The.Complete.Collection":     true,
		"Show.Stagione.1":                  true,
		"Show.1x01-1x10.720p":              true,
		"Show.S01E01-S01E10":               true,
		"[Group] Show - 01-12 [1080p]":     true,
		"[Group] Show 01-12 (BD 1080p)":    true,
		"One Piece 001-050 1080p":          true,
		"Show S01E01~E12":                  true,
		"[Group] Show (01~12)":             true,
		"[Group] Show [Batch]":             true,
		"Show.S01.E05.1080p":               false,
		"Show.S01E05-720p":                 false,
		"Show.S01E05.1080p.WEB-GRP":        false,
		"Show.S01E05.1080p.WEB.H.264-GRP":  false,
		"Movie.2020.COMPLETE.BLURAY-GRP":   false,
		"Movies.Of.The.Season.2020.1080p":  false,
		"d41d8cd98f00b204e9800998ecf8427e": false,
	} {
		entry := ResolvedNZBEntry{Title: title}
		require.Equal(t, want, entry.looksLikePack(), title)
	}
}
