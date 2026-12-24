package importer

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
)

// maxParallelArchiveSets bounds how many archives of one release are read at
// the same time. They share the workers one archive would get.
const maxParallelArchiveSets = 4

// archiveSet is the volumes of one archive in a release.
type archiveSet struct {
	// name is the folder the archive's files are stored in. It is empty when
	// the release holds only this archive.
	name  string
	files []ParsedFile
}

// volumeName is what the name of an archive volume says about its archive.
type volumeName struct {
	style string // way of numbering; the volumes of one archive share it
	base  string // name without the volume number
	index int    // position in the archive, 0 for the first volume
}

var (
	rarPartVolumeRE  = regexp.MustCompile(`(?i)^(.+)\.part(\d+)\.rar$`)
	rarOldVolumeRE   = regexp.MustCompile(`(?i)^(.+)\.(?:rar|([rs])(\d+))$`)
	sevenZipVolumeRE = regexp.MustCompile(`(?i)^(.+)\.7z(?:\.(\d+))?$`)
)

func parseRarVolumeName(name string) (volumeName, bool) {
	if m := rarPartVolumeRE.FindStringSubmatch(name); m != nil {
		number, err := strconv.Atoi(m[2])
		return volumeName{style: "part", base: m[1], index: max(number-1, 0)}, err == nil
	}
	m := rarOldVolumeRE.FindStringSubmatch(name)
	if m == nil {
		return volumeName{}, false
	}
	volume := volumeName{style: "old", base: m[1]}
	if m[2] == "" { // .rar comes before .r00
		return volume, true
	}
	number, err := strconv.Atoi(m[3])
	volume.index = number + 1
	if strings.EqualFold(m[2], "s") { // .s00 follows .r99
		volume.index += 100
	}
	return volume, err == nil
}

func parse7zVolumeName(name string) (volumeName, bool) {
	m := sevenZipVolumeRE.FindStringSubmatch(name)
	if m == nil {
		return volumeName{}, false
	}
	if m[2] == "" {
		return volumeName{style: "single", base: m[1]}, true
	}
	number, err := strconv.Atoi(m[2])
	return volumeName{style: "split", base: m[1], index: max(number-1, 0)}, err == nil
}

// splitArchiveSets sorts the volumes of a release into its archives. The names
// tell them apart: volumes that share a name belong together, and one archive
// has each volume number once, so a number that occurs under several names
// means several archives. When every number occurs once, different names are
// one archive whose volumes were renamed at random. When the names leave it
// open, the volumes also stay together: for example when a number repeats, but
// some volumes lack their first one and no two share a name.
func splitArchiveSets(files []ParsedFile, parse func(string) (volumeName, bool)) []archiveSet {
	whole := []archiveSet{{files: files}}

	type group struct {
		archiveSet
		style   string
		indexes map[int]bool
	}
	groups := map[string]*group{}
	var order []*group
	styles := map[string][]*group{}
	for _, file := range files {
		volume, ok := parse(file.Filename)
		if !ok {
			return whole
		}
		key := volume.style + "/" + strings.ToLower(volume.base)
		g := groups[key]
		if g == nil {
			g = &group{archiveSet: archiveSet{name: volume.base}, style: volume.style, indexes: map[int]bool{}}
			groups[key] = g
			order = append(order, g)
			styles[volume.style] = append(styles[volume.style], g)
		}
		g.files = append(g.files, file)
		g.indexes[volume.index] = true
	}

	several := map[string]bool{}
	for style, members := range styles {
		seen := map[int]bool{}
		repeated, shared, strays := false, false, 0
		for _, g := range members {
			for index := range g.indexes {
				repeated = repeated || seen[index]
				seen[index] = true
			}
			shared = shared || len(g.indexes) > 1
			// A later volume whose name nothing else has: its archive is not
			// known by name, as in several archives with random volume names.
			if len(g.files) == 1 && !g.indexes[0] {
				strays++
			}
		}
		several[style] = repeated && (strays == 0 || shared && 2*strays < len(members))
	}

	var sets []archiveSet
	merged := map[string]bool{}
	for _, g := range order {
		switch {
		case several[g.style] || len(styles[g.style]) == 1:
			sets = append(sets, g.archiveSet)
		case !merged[g.style]:
			merged[g.style] = true
			set := archiveSet{name: g.name}
			for _, file := range files { // keeps the order of the NZB
				if volume, _ := parse(file.Filename); volume.style == g.style {
					set.files = append(set.files, file)
				}
			}
			sets = append(sets, set)
		}
	}
	if len(sets) <= 1 {
		return whole
	}

	used := map[string]bool{}
	for i := range sets {
		name := archiveFolder(sets[i].name)
		for n := 2; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s (%d)", archiveFolder(sets[i].name), n)
		}
		used[strings.ToLower(name)] = true
		sets[i].name = name
	}
	return sets
}

// withoutSamples leaves out the samples of a release, whose video could pass for
// the real one.
func withoutSamples(sets []archiveSet) []archiveSet {
	isSample := func(set archiveSet) bool { return isSampleArchive(set.name) }
	if kept := slices.DeleteFunc(slices.Clone(sets), isSample); len(kept) > 0 {
		return kept
	}
	return sets
}

// archiveFolder turns the name of an archive into a relative folder.
func archiveFolder(name string) string {
	name = strings.Trim(path.Clean("/"+strings.ReplaceAll(name, `\`, "/")), "/")
	if name == "" {
		return "archive"
	}
	return name
}

// archiveFailure is an archive of a release that is not, or not fully, usable.
type archiveFailure struct {
	name string
	size int64
	err  error
}

// lostFilesError says that some files of an archive are unusable, and how large
// they are.
type lostFilesError struct {
	error
	size int64
}

func (e *lostFilesError) Unwrap() error { return e.error }

// brokenArchivesError comes along with the contents of a release's remaining
// archives when some of them are broken.
type brokenArchivesError struct {
	total    int
	failures []archiveFailure
}

func (e *brokenArchivesError) Error() string {
	main := largestFailure(e.failures)
	return fmt.Sprintf("%d of %d archives are broken, %s: %v", len(e.failures), e.total, main.name, main.err)
}

func (e *brokenArchivesError) Unwrap() error { return largestFailure(e.failures).err }

// largestFailure is the archive most likely to be missed.
func largestFailure(failures []archiveFailure) archiveFailure {
	largest := failures[0]
	for _, f := range failures[1:] {
		if f.size > largest.size {
			largest = f
		}
	}
	return largest
}

func totalSize(files []ParsedFile) (size int64) {
	for _, file := range files {
		size += file.Size
	}
	return size
}

// analyzeArchiveSets reads the archives of a release side by side and returns
// what each holds, in the order of sets. One that cannot be read does not
// affect the others: the result then comes with a *brokenArchivesError. If
// none has any content, the error is that of the largest archive.
func analyzeArchiveSets[T any](ctx context.Context, sets []archiveSet, analyze func(context.Context, archiveSet) ([]T, error)) ([][]T, error) {
	contents := make([][]T, len(sets))
	errs := make([]error, len(sets))
	var group errgroup.Group
	group.SetLimit(maxParallelArchiveSets)
	for i, set := range sets {
		group.Go(func() error {
			if errs[i] = brokenVolume(set.files); errs[i] == nil {
				contents[i], errs[i] = trackFetches(ctx, func(ctx context.Context) ([]T, error) { return analyze(ctx, set) })
			}
			return nil
		})
	}
	_ = group.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	broken := &brokenArchivesError{total: len(sets)}
	usable := false
	for i, err := range errs {
		usable = usable || len(contents[i]) > 0
		if err == nil {
			continue
		}
		failure := archiveFailure{name: sets[i].name, size: totalSize(sets[i].files), err: err}
		var files *lostFilesError
		if errors.As(err, &files) {
			failure.size = files.size
		}
		broken.failures = append(broken.failures, failure)
	}
	switch {
	case len(broken.failures) == 0:
		return contents, nil
	case !usable:
		return nil, largestFailure(broken.failures).err
	default:
		return contents, broken
	}
}

// brokenVolume returns why the parser gave up on a volume of the archive.
func brokenVolume(files []ParsedFile) error {
	for _, file := range files {
		if file.broken != nil {
			return file.broken
		}
	}
	return nil
}
