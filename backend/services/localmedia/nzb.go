package localmedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/javi11/nzbparser"

	"novastream/internal/mediaresolve"
	"novastream/models"
)

// An NZB file in a library stands for the release it describes: the scan
// matches it by its name like a video, and playing it streams the release over
// Usenet, without a search. In a subfolder it only stands for what has no
// video there: download clients keep the NZB next to what they downloaded.

const (
	nzbExtension = ".nzb"
	// maxNZBFileBytes is well above the NZB of a complete series in UHD.
	maxNZBFileBytes = 100 << 20
)

// IsNZBFile reports whether a library item's path names an NZB file.
func IsNZBFile(path string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimSpace(path)), nzbExtension)
}

// ReadNZBFile reads the NZB file of a library item.
func ReadNZBFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrItemNotFound
		}
		return nil, fmt.Errorf("open NZB file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxNZBFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read NZB file: %w", err)
	}
	if len(data) > maxNZBFileBytes {
		return nil, fmt.Errorf("%w: NZB file is larger than %d MB", ErrLocalMediaNotPlayable, maxNZBFileBytes>>20)
	}
	return data, nil
}

// NZBReleaseName is the release an NZB file is named after.
func NZBReleaseName(path string) string {
	name := filepath.Base(strings.TrimSpace(path))
	if IsNZBFile(name) {
		name = name[:len(name)-len(nzbExtension)]
	}
	return strings.TrimSpace(name)
}

// detectionName is the file name a title is detected from: for an NZB, that
// of the video it stands for.
func detectionName(path string) string {
	if !IsNZBFile(path) {
		return filepath.Base(path)
	}
	name := NZBReleaseName(path)
	if !isVideoFile(name) {
		name += ".mkv"
	}
	return name
}

// scannedVideos are the videos of a scan, to tell which NZB files in subfolders
// stand for something that is there already. When in doubt they do not: an NZB
// too many only adds a version that is never picked over the video.
type scannedVideos struct {
	paths map[videoKey][]string
	// leftOut counts the NZB items not listed.
	leftOut int
}

// videoKey is what a video and an NZB have in common: the file name, the
// title they are named after or the title they were matched to.
type videoKey struct {
	fileName, title, titleID string
	year, season, episode    int
}

// extraVideo matches the folder and name of a video that comes with a movie or
// an episode but is not it.
var extraVideo = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:samples?|trailers?|extras?|featurettes?|bonus|promos?|behind.?the.?scenes|deleted.?scenes?|interviews?)(?:[^a-z0-9]|$)|^(?:scenes|shorts|other)/|-(?:deleted|scene|short|other)$`)

// add notes a video by its names, and by its title ID once it was matched.
func (v *scannedVideos) add(item models.LocalMediaItem) {
	stem := strings.TrimSuffix(filepath.Base(item.FilePath), filepath.Ext(item.FilePath))
	if IsNZBFile(item.FilePath) || extraVideo.MatchString(filepath.Base(filepath.Dir(item.FilePath))+"/"+stem) {
		return
	}
	for episode := item.EpisodeNumber; episode <= max(item.EpisodeNumber, episodeNumberEnd(item)); episode++ {
		held := item
		held.EpisodeNumber = episode
		for _, key := range videoKeys(held, stem) {
			if !slices.Contains(v.paths[key], item.FilePath) {
				v.paths[key] = append(v.paths[key], item.FilePath)
			}
		}
	}
}

// coverNZB reports whether what an NZB file in a subfolder stands for lies
// there, or in a folder below, as a video.
func (v *scannedVideos) coverNZB(file scanFileCandidate, item models.LocalMediaItem) bool {
	if !file.inSubfolder {
		return false
	}
	stem := NZBReleaseName(file.path)
	for episode := item.EpisodeNumber; episode <= max(item.EpisodeNumber, episodeNumberEnd(item)); episode++ {
		held := item
		held.EpisodeNumber = episode
		if !v.lieBelow(filepath.Dir(file.path), videoKeys(held, stem)) {
			return false
		}
	}
	return true
}

// lieBelow reports whether a video with one of the keys lies in a folder or below.
func (v *scannedVideos) lieBelow(dir string, keys []videoKey) bool {
	for _, key := range keys {
		if slices.ContainsFunc(v.paths[key], func(video string) bool { return pathWithinRoot(dir, video) }) {
			return true
		}
	}
	return false
}

func videoKeys(item models.LocalMediaItem, stem string) []videoKey {
	keys := []videoKey{{fileName: strings.ToLower(stem)}}
	season, episode := item.SeasonNumber, item.EpisodeNumber
	switch item.LibraryType {
	case models.LocalMediaLibraryTypeMovie:
		season, episode = 0, 0
	case models.LocalMediaLibraryTypeShow:
		if episode <= 0 { // its title says too little then
			return keys
		}
	}
	if item.DetectedTitle != "" && item.MatchStatus != models.LocalMediaMatchStatusManual {
		keys = append(keys, videoKey{title: strings.ToLower(item.DetectedTitle), year: item.DetectedYear, season: season, episode: episode})
	}
	if item.MatchedTitleID != "" && (item.MatchStatus == models.LocalMediaMatchStatusMatched || item.MatchStatus == models.LocalMediaMatchStatusManual) {
		keys = append(keys, videoKey{titleID: item.MatchedTitleID, season: season, episode: episode})
	}
	return keys
}

// scannedItem is a file as its name describes it, before it is matched.
func scannedItem(library models.LocalMediaLibrary, file scanFileCandidate, detected detectedTitle) models.LocalMediaItem {
	return models.LocalMediaItem{LibraryType: library.Type, FilePath: file.path, FileName: filepath.Base(file.path),
		DetectedTitle: detected.title, DetectedYear: detected.year, SeasonNumber: detected.season, EpisodeNumber: detected.episode}
}

// nzbContents is what an NZB file says about its release.
type nzbContents struct {
	sizeBytes int64 // of the release, without its recovery files
	// episodes are the sizes of the episodes its files are named after.
	episodes map[mediaresolve.EpisodeCode]int64
}

// readNZB is what was read from a file while it had this size and time.
type readNZB struct {
	fileSize   int64
	modifiedAt time.Time
	contents   nzbContents
}

// readChangedNZB reads an NZB file unless an earlier scan has, and notes what
// it holds for the next one: season packs, and files whose video lies next to
// them, are looked at in every scan.
func readChangedNZB(path string, before, now map[string]readNZB) (nzbContents, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nzbContents{}, err
	}
	read, ok := before[path]
	if !ok || read.fileSize != info.Size() || !read.modifiedAt.Equal(info.ModTime()) {
		contents, err := readNZBContents(path)
		if err != nil {
			return nzbContents{}, err
		}
		read = readNZB{fileSize: info.Size(), modifiedAt: info.ModTime(), contents: contents}
	}
	now[path] = read
	return read.contents, nil
}

func readNZBContents(path string) (nzbContents, error) {
	data, err := ReadNZBFile(path)
	if err != nil {
		return nzbContents{}, err
	}
	parsed, err := nzbparser.ParseString(string(data))
	if err != nil {
		return nzbContents{}, fmt.Errorf("parse NZB file: %w", err)
	}
	contents := nzbContents{episodes: map[mediaresolve.EpisodeCode]int64{}}
	for _, file := range parsed.Files {
		name := strings.TrimSpace(file.Filename)
		if strings.HasSuffix(strings.ToLower(name), ".par2") {
			continue
		}
		var size int64
		for _, segment := range file.Segments {
			size += int64(segment.Bytes)
		}
		contents.sizeBytes += size
		if code, ok := mediaresolve.ExtractEpisodeCode(name); ok {
			contents.episodes[code] += size
		}
	}
	if contents.sizeBytes <= 0 {
		return nzbContents{}, fmt.Errorf("NZB file names no articles")
	}
	return contents, nil
}

// prepareNZBFiles fills in what an NZB file's release holds: its size, and for
// a season pack one candidate per episode. A pack is looked at in every scan:
// its season may have got new episodes. A file that cannot be read as an NZB
// (it may still be being copied) is left out, or keeps the items it has.
func (s *Service) prepareNZBFiles(ctx context.Context, library models.LocalMediaLibrary, files []scanFileCandidate, detectedByPath map[string]detectedTitle, existingItems []models.LocalMediaItem, videos *scannedVideos, metadataCache *scanMetadataCache) []scanFileCandidate {
	if len(files) == 0 {
		return nil
	}
	existingByPath := make(map[string][]models.LocalMediaItem)
	for _, item := range existingItems {
		if IsNZBFile(item.FilePath) {
			existingByPath[item.FilePath] = append(existingByPath[item.FilePath], item)
		}
	}

	s.mu.Lock()
	readBefore := s.nzbContents[library.ID]
	s.mu.Unlock()
	readNow := make(map[string]readNZB)
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.nzbContents == nil {
			s.nzbContents = make(map[string]map[string]readNZB)
		}
		s.nzbContents[library.ID] = readNow
	}()

	var out []scanFileCandidate
	for _, file := range files {
		detected := detectedByPath[file.path]
		existing := existingByPath[file.path]
		file.detected = &detected
		pack := isSeasonPack(library.Type, detected)
		if !pack && manualMatch(existing) == nil && videos.coverNZB(file, scannedItem(library, file, detected)) {
			videos.leftOut++
			continue
		}
		if !pack && unchangedNZBItem(file, existing) {
			file.sizeBytes = existing[0].SizeBytes
			out = append(out, file)
			continue
		}
		if pack && unchangedNZBItem(file, existing) && existing[0].MatchStatus != models.LocalMediaMatchStatusManual &&
			(chosenByHand(existing[0]) || s.matchTryWaits(library.ID, existing[0].ID, metadataCache)) {
			// A pack whose series is unknown: not asked for in every scan.
			file.sizeBytes = existing[0].SizeBytes
			out = append(out, file)
			continue
		}
		contents, err := readChangedNZB(file.path, readBefore, readNow)
		if err != nil {
			log.Printf("[localmedia] cannot read NZB file=%q, keeping its %d item(s): %v", file.path, len(existing), err)
			out = append(out, keptNZBCandidates(file, existing)...)
			continue
		}
		file.sizeBytes = contents.sizeBytes
		if !pack {
			out = append(out, file)
			continue
		}
		manual := manualMatch(existing)
		if episodes := s.nzbPackEpisodes(ctx, library, file.path, detected, contents, existing, metadataCache); len(episodes) > 0 {
			out = append(out, packCandidates(file, episodes, manual)...)
			continue
		}
		// Without the metadata provider the season is unknown for now: the
		// episodes found before stay.
		var episodes []models.LocalMediaItem
		for _, item := range existing {
			if item.RelativePath != file.relativePath {
				episodes = append(episodes, item)
			}
		}
		if len(episodes) > 0 {
			out = append(out, keptNZBCandidates(file, episodes)...)
			continue
		}
		out = append(out, file)
	}
	return out
}

// unchangedNZBItem reports whether an NZB file is listed as one item and has
// not changed since.
func unchangedNZBItem(file scanFileCandidate, existing []models.LocalMediaItem) bool {
	if len(existing) != 1 || existing[0].RelativePath != file.relativePath || existing[0].SizeBytes <= 0 {
		return false
	}
	info, err := os.Stat(file.path)
	return err == nil && canReuseLocalMediaItem(existing[0], file.path, existing[0].SizeBytes, info.ModTime())
}

// keptNZBCandidates lists the items an NZB file has as they are; the next scan
// looks at the file again.
func keptNZBCandidates(file scanFileCandidate, items []models.LocalMediaItem) []scanFileCandidate {
	out := make([]scanFileCandidate, 0, len(items))
	for _, item := range items {
		candidate := file
		candidate.keep = true
		candidate.relativePath, candidate.fileName, candidate.sizeBytes = item.RelativePath, item.FileName, item.SizeBytes
		candidate.detected = &detectedTitle{title: item.DetectedTitle, year: item.DetectedYear, season: item.SeasonNumber, episode: item.EpisodeNumber}
		out = append(out, candidate)
	}
	return out
}

// manualMatch returns an item an admin matched by hand, nil when there is none.
func manualMatch(items []models.LocalMediaItem) *models.LocalMediaItem {
	for i := range items {
		if items[i].MatchStatus == models.LocalMediaMatchStatusManual {
			return &items[i]
		}
	}
	return nil
}

// isSeasonPack: a special numbered 0 is an episode, too.
func isSeasonPack(libraryType models.LocalMediaLibraryType, detected detectedTitle) bool {
	return libraryType == models.LocalMediaLibraryTypeShow && detected.episode <= 0 && !detected.namesEpisode
}

type packEpisode struct {
	detected  detectedTitle
	sizeBytes int64
}

// nzbPackEpisodes lists the episodes of a season pack, nil when the NZB is
// none or they cannot be told: those its files are named after, else (names on
// Usenet are often scrambled) the aired ones of the seasons it is named after.
func (s *Service) nzbPackEpisodes(ctx context.Context, library models.LocalMediaLibrary, path string, detected detectedTitle, contents nzbContents, existing []models.LocalMediaItem, metadataCache *scanMetadataCache) []packEpisode {
	if !isSeasonPack(library.Type, detected) {
		return nil
	}
	// A pack an admin matched by hand stays with that series.
	manual := manualMatch(existing)
	if manual != nil && manual.Metadata != nil {
		detected.imdbID, detected.tmdbID, detected.tvdbID = manual.Metadata.IMDBID, manual.Metadata.TMDBID, manual.Metadata.TVDBID
	}

	var codes []mediaresolve.EpisodeCode
	namesOwnSeason := detected.season == 0
	for code := range contents.episodes {
		if code.Season > 0 && code.Episode > 0 {
			codes = append(codes, code)
			namesOwnSeason = namesOwnSeason || code.Season == detected.season
		}
	}
	sizes := contents.episodes
	// One name that reads like an episode may be chance; a pack has several.
	if len(codes) < 2 || !namesOwnSeason {
		packID := path
		var listed *models.LocalMediaItem
		if len(existing) > 0 {
			listed = &existing[0]
		}
		if len(existing) == 1 {
			packID = listed.ID
		}
		if s.metadata == nil || detected.season <= 0 || detected.title == "" || s.triesFailed(library.ID, packID, metadataCache) {
			return nil
		}
		var err error
		codes, err = s.airedSeasonEpisodes(ctx, library.Type, detected, listed, metadataCache)
		metadataCache.noteTry(packID, err != nil)
		sizes = map[mediaresolve.EpisodeCode]int64{}
		for _, code := range codes {
			sizes[code] = contents.sizeBytes / int64(len(codes))
		}
	}
	sort.Slice(codes, func(i, j int) bool {
		if codes[i].Season != codes[j].Season {
			return codes[i].Season < codes[j].Season
		}
		return codes[i].Episode < codes[j].Episode
	})
	seasonFiles := make(map[int][]int)
	for _, code := range codes {
		seasonFiles[code.Season] = append(seasonFiles[code.Season], code.Episode)
	}
	episodes := make([]packEpisode, 0, len(codes))
	for _, code := range codes {
		episode := packEpisode{detected: detected, sizeBytes: sizes[code]}
		episode.detected.season, episode.detected.episode, episode.detected.seasonFiles = code.Season, code.Episode, seasonFiles[code.Season]
		episodes = append(episodes, episode)
	}
	return episodes
}

// airedSeasonEpisodes lists the aired episodes of the detected seasons, when
// their series is known for sure. It fails when the metadata provider could not
// be asked, also when only the name was found and means another series than the
// one the pack is listed under.
func (s *Service) airedSeasonEpisodes(ctx context.Context, libraryType models.LocalMediaLibraryType, detected detectedTitle, listed *models.LocalMediaItem, metadataCache *scanMetadataCache) ([]mediaresolve.EpisodeCode, error) {
	match := s.matchMetadata(ctx, libraryType, detected, metadataCache)
	if match.status != models.LocalMediaMatchStatusMatched {
		if match.incomplete {
			return nil, errors.New("metadata lookup failed")
		}
		return nil, nil
	}
	hasIDs := detected.imdbID != "" || detected.tmdbID != 0 || detected.tvdbID != 0
	if hasIDs && listed != nil && listed.MatchedTitleID != "" && listed.MatchedTitleID != match.titleID &&
		s.matchMetadataByExternalIDs(ctx, libraryType, detected, metadataCache).status == "" {
		return nil, errors.New("series lookup failed")
	}
	query := models.SeriesDetailsQuery{TitleID: match.titleID, Name: match.name, Year: match.year}
	if match.metadata != nil {
		query.IMDBID, query.TMDBID, query.TVDBID = match.metadata.IMDBID, match.metadata.TMDBID, match.metadata.TVDBID
	}
	details, err := s.metadata.SeriesDetails(ctx, query)
	if err != nil || details == nil {
		return nil, err
	}
	today := time.Now().UTC().Format(time.DateOnly)
	var codes []mediaresolve.EpisodeCode
	for _, season := range details.Seasons {
		if season.Number <= 0 || season.Number != detected.season && !slices.Contains(detected.seasons, season.Number) {
			continue
		}
		for _, episode := range season.Episodes {
			if episode.EpisodeNumber > 0 && episode.AiredDate != "" && episode.AiredDate <= today {
				codes = append(codes, mediaresolve.EpisodeCode{Season: season.Number, Episode: episode.EpisodeNumber})
			}
		}
	}
	return codes, nil
}

var packSeasonToken = regexp.MustCompile(`(?i)\bS\d{1,2}\b`)

// packCandidates lists a season pack as one candidate per episode, each named
// like the episode's own release ("Show.S01.1080p" has "Show.S01E02.1080p").
// They take over a match made by hand.
func packCandidates(file scanFileCandidate, episodes []packEpisode, manual *models.LocalMediaItem) []scanFileCandidate {
	release := NZBReleaseName(file.path)
	tokens := packSeasonToken.FindAllStringIndex(release, -1)
	out := make([]scanFileCandidate, 0, len(episodes))
	for _, episode := range episodes {
		code := fmt.Sprintf("S%02dE%02d", episode.detected.season, episode.detected.episode)
		name := episode.detected.title + " " + code
		if len(tokens) == 1 {
			name = release[:tokens[0][0]] + code + release[tokens[0][1]:]
		}
		candidate := file
		candidate.fileName = name + nzbExtension
		candidate.relativePath = filepath.Join(file.relativePath, candidate.fileName)
		candidate.sizeBytes, candidate.manual = episode.sizeBytes, manual
		detected := episode.detected
		candidate.detected = &detected
		out = append(out, candidate)
	}
	return out
}
