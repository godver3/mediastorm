package importer

import (
	"fmt"
	"sync"

	"github.com/javi11/nzbparser"
	metapb "novastream/internal/nzb/metadata/proto"
)

// archiveGuard lets the parser go on when a volume of one archive cannot be
// read, as long as the release holds another archive that is intact.
type archiveGuard struct {
	files []nzbparser.NzbFile
	sets  map[int]int // archive of a file, by position; only volumes have one

	mu     sync.Mutex
	broken map[int]error // by archive
	total  int
}

func newArchiveGuard(files []nzbparser.NzbFile) *archiveGuard {
	guard := &archiveGuard{files: files, sets: map[int]int{}, broken: map[int]error{}}
	sets := archivesByName(files)
	if len(sets) < 2 {
		return guard
	}
	guard.total = len(sets)
	byName := map[string]int{}
	for set, archive := range sets {
		for _, file := range archive.files {
			byName[file.Filename] = set
		}
	}
	for i, file := range files {
		if set, ok := byName[file.Filename]; ok {
			guard.sets[i] = set
		}
	}
	return guard
}

// archivesByName sorts the volumes of a release into its archives by the names
// in the NZB. As in the import, RAR archives come before 7z archives.
func archivesByName(files []nzbparser.NzbFile) []archiveSet {
	for _, kind := range []struct {
		volume func(string) bool
		parse  func(string) (volumeName, bool)
	}{
		{rarPattern.MatchString, parseRarVolumeName},
		{sevenZipPattern.MatchString, parse7zVolumeName},
	} {
		var volumes []ParsedFile
		for _, file := range files {
			if kind.volume(file.Filename) {
				volume := ParsedFile{Filename: file.Filename}
				for _, segment := range file.Segments {
					volume.Size += int64(segment.Bytes)
				}
				volumes = append(volumes, volume)
			}
		}
		if len(volumes) > 0 {
			return splitArchiveSets(volumes, kind.parse)
		}
	}
	return nil
}

// skip returns the volume to keep in place of a file whose archive is known to
// be broken, or nil if the file has to be parsed.
func (g *archiveGuard) skip(i int) *ParsedFile {
	set, ok := g.sets[i]
	if !ok {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.broken[set]; err != nil {
		return brokenParsedFile(g.files[i], err)
	}
	return nil
}

// recover takes the archive of a file that failed to parse out of the import.
// It returns nil when that leaves no archive, or the file belongs to none.
func (g *archiveGuard) recover(i int, err error) *ParsedFile {
	set, ok := g.sets[i]
	if !ok {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !isArticleGone(err) {
		err = fmt.Errorf("%w: %w", err, errMayPass)
	}
	if g.broken[set] == nil {
		g.broken[set] = err
	}
	if len(g.broken) == g.total {
		return nil
	}
	return brokenParsedFile(g.files[i], err)
}

func brokenParsedFile(file nzbparser.NzbFile, err error) *ParsedFile {
	parsed := &ParsedFile{
		Subject:      file.Subject,
		Filename:     file.Filename,
		Groups:       file.Groups,
		IsRarArchive: rarPattern.MatchString(file.Filename),
		Is7zArchive:  sevenZipPattern.MatchString(file.Filename),
		broken:       err,
	}
	for _, segment := range file.Segments {
		size := max(int64(segment.Bytes), 1)
		parsed.Size += size
		parsed.Segments = append(parsed.Segments, &metapb.SegmentData{
			Id: segment.ID, EndOffset: size - 1, SegmentSize: size,
		})
	}
	return parsed
}
