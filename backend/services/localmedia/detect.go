package localmedia

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/utils/parsett"
)

func (s *Service) fetchMetadataDetails(ctx context.Context, title models.Title, metadataCache *scanMetadataCache) *models.Title {
	cacheKey := strings.TrimSpace(title.MediaType) + ":" + strings.TrimSpace(title.ID)
	if metadataCache != nil && cacheKey != ":" {
		metadataCache.mu.Lock()
		cached := metadataCache.details[cacheKey]
		metadataCache.mu.Unlock()
		if cached != nil {
			copy := *cached
			return &copy
		}
	}

	var resolved *models.Title
	switch title.MediaType {
	case "movie":
		details, err := s.metadata.MovieDetails(ctx, models.MovieDetailsQuery{
			TitleID: title.ID,
			Name:    title.Name,
			Year:    title.Year,
			IMDBID:  title.IMDBID,
			TMDBID:  title.TMDBID,
			TVDBID:  title.TVDBID,
		})
		if err == nil && details != nil {
			resolved = details
		}
	case "series":
		details, err := s.metadata.SeriesDetails(ctx, models.SeriesDetailsQuery{
			TitleID: title.ID,
			Name:    title.Name,
			Year:    title.Year,
			IMDBID:  title.IMDBID,
			TMDBID:  title.TMDBID,
			TVDBID:  title.TVDBID,
		})
		if err == nil && details != nil {
			resolved = &details.Title
		}
	}
	if resolved == nil {
		copy := title
		resolved = &copy
	}
	if metadataCache != nil && cacheKey != ":" && resolved != nil {
		copy := *resolved
		metadataCache.mu.Lock()
		metadataCache.details[cacheKey] = &copy
		metadataCache.mu.Unlock()
	}
	copy := *resolved
	return &copy
}

type ffprobeResponse struct {
	Streams []struct {
		CodecType      string            `json:"codec_type"`
		CodecName      string            `json:"codec_name"`
		Width          int               `json:"width"`
		Height         int               `json:"height"`
		ColorTransfer  string            `json:"color_transfer"`
		FieldOrder     string            `json:"field_order"`
		ColorPrimaries string            `json:"color_primaries"`
		SideDataList   []map[string]any  `json:"side_data_list"`
		Tags           map[string]string `json:"tags"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
		Size       string `json:"size"`
	} `json:"format"`
}

// localMediaProbeVersion is the current LocalMediaProbe generation: 1 added Interlaced.
const localMediaProbeVersion = 1

func (s *Service) probeLocalFile(ctx context.Context, path string, fileSize int64) *models.LocalMediaProbe {
	probe, err := s.probeLocalFileWithError(ctx, path, fileSize)
	if err != nil {
		return &models.LocalMediaProbe{SizeBytes: fileSize, Version: localMediaProbeVersion}
	}
	return probe
}

func (s *Service) probeLocalFileWithError(ctx context.Context, path string, fileSize int64) (*models.LocalMediaProbe, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	args := []string{
		"-v", "error",
		"-print_format", "json",
		"-show_streams",
		"-show_format",
		"-i", path,
	}
	cmd := exec.CommandContext(timeoutCtx, s.ffprobePath, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		stderrText := strings.TrimSpace(stderr.String())
		if stderrText != "" {
			return nil, fmt.Errorf("ffprobe failed: %w: %s", err, stderrText)
		}
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}

	var resp ffprobeResponse
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("parse ffprobe output: %w", err)
	}

	probe := &models.LocalMediaProbe{
		FormatName: resp.Format.FormatName,
		SizeBytes:  fileSize,
		Version:    localMediaProbeVersion,
	}
	if v, err := strconv.ParseFloat(resp.Format.Duration, 64); err == nil {
		probe.DurationSeconds = v
	}
	if v, err := strconv.ParseInt(resp.Format.Size, 10, 64); err == nil && v > 0 {
		probe.SizeBytes = v
	}
	audioSet := make(map[string]struct{})
	subSet := make(map[string]struct{})
	for _, stream := range resp.Streams {
		switch strings.ToLower(strings.TrimSpace(stream.CodecType)) {
		case "video":
			if probe.VideoCodec == "" {
				probe.VideoCodec = stream.CodecName
				probe.Width = stream.Width
				probe.Height = stream.Height
				probe.HDRFormat = detectHDRFormat(stream.ColorTransfer, stream.ColorPrimaries, stream.SideDataList)
				probe.Interlaced = models.IsInterlacedFieldOrder(stream.FieldOrder)
			}
		case "audio":
			probe.AudioStreams++
			if codec := strings.TrimSpace(stream.CodecName); codec != "" {
				audioSet[codec] = struct{}{}
			}
		case "subtitle":
			probe.SubtitleStreams++
			if codec := strings.TrimSpace(stream.CodecName); codec != "" {
				subSet[codec] = struct{}{}
			}
		}
	}
	for codec := range audioSet {
		probe.AudioCodecs = append(probe.AudioCodecs, codec)
	}
	for codec := range subSet {
		probe.SubtitleCodecs = append(probe.SubtitleCodecs, codec)
	}
	sort.Strings(probe.AudioCodecs)
	sort.Strings(probe.SubtitleCodecs)
	return probe, nil
}

func detectHDRFormat(colorTransfer, colorPrimaries string, sideData []map[string]any) string {
	for _, item := range sideData {
		if profile, ok := item["dv_profile"]; ok && profile != nil {
			return "dolby_vision"
		}
	}
	if strings.EqualFold(strings.TrimSpace(colorTransfer), "smpte2084") && strings.EqualFold(strings.TrimSpace(colorPrimaries), "bt2020") {
		return "hdr10"
	}
	return ""
}

const (
	maxDetectedSeasonNumber  = 99
	maxDetectedEpisodeNumber = 9999 // long-running anime are numbered absolutely (One Piece - 1071)
)

func detectTitle(libraryType models.LocalMediaLibraryType, fileName string, parsed *parsett.ParsedTitle) detectedTitle {
	if parsed != nil {
		result := detectedTitle{
			title:  strings.TrimSpace(parsed.Title),
			year:   parsed.Year,
			imdbID: strings.TrimSpace(parsed.IMDBID),
			tmdbID: parsed.TMDBID,
			tvdbID: parsed.TVDBID,
		}
		if len(parsed.Seasons) > 0 {
			result.season = normalizeDetectedSeason(parsed.Seasons[0])
			result.seasons = parsed.Seasons
		}
		if len(parsed.Episodes) > 0 {
			result.episode = normalizeDetectedEpisode(parsed.Episodes[0])
			result.namesEpisode = true
		}
		if result.title != "" {
			return result
		}
	}

	name := strings.TrimSuffix(fileName, filepath.Ext(fileName))
	name = bracketPattern.ReplaceAllString(name, " ")
	name = spacePattern.ReplaceAllString(name, " ")
	name = cleanupTokens.ReplaceAllString(name, " ")

	result := detectedTitle{}
	if loc := seasonEpisodePattern.FindStringIndex(name); loc != nil {
		matches := seasonEpisodePattern.FindStringSubmatch(name)
		season, _ := strconv.Atoi(matches[1])
		episode, _ := strconv.Atoi(matches[2])
		result.season = normalizeDetectedSeason(season)
		result.episode = normalizeDetectedEpisode(episode)
		result.namesEpisode = true
		name = name[:loc[0]]
	} else if loc := xPattern.FindStringIndex(name); loc != nil {
		matches := xPattern.FindStringSubmatch(name)
		season, _ := strconv.Atoi(matches[1])
		episode, _ := strconv.Atoi(matches[2])
		result.season = normalizeDetectedSeason(season)
		result.episode = normalizeDetectedEpisode(episode)
		result.namesEpisode = true
		name = name[:loc[0]]
	}

	if libraryType != models.LocalMediaLibraryTypeOther {
		years := yearPattern.FindAllString(name, -1)
		if len(years) > 0 {
			result.year, _ = strconv.Atoi(years[len(years)-1])
			name = strings.Replace(name, years[len(years)-1], " ", 1)
		}
	}

	name = strings.Join(strings.Fields(name), " ")
	result.title = strings.TrimSpace(name)
	result.imdbID, result.tmdbID, result.tvdbID = extractExternalIDs(fileName)
	return result
}

func normalizeDetectedSeason(value int) int {
	if value < 1 || value > maxDetectedSeasonNumber {
		return 0
	}
	return value
}

func normalizeDetectedEpisode(value int) int {
	if value < 1 || value > maxDetectedEpisodeNumber {
		return 0
	}
	return value
}

func extractExternalIDs(value string) (string, int64, int64) {
	var imdbID string
	var tmdbID int64
	var tvdbID int64

	if matches := imdbIDPattern.FindStringSubmatch(value); len(matches) > 1 {
		imdbID = strings.ToLower(strings.TrimSpace(matches[1]))
	}
	if matches := tmdbIDPattern.FindStringSubmatch(value); len(matches) > 1 {
		tmdbID, _ = strconv.ParseInt(matches[1], 10, 64)
	}
	if matches := tvdbIDPattern.FindStringSubmatch(value); len(matches) > 1 {
		tvdbID, _ = strconv.ParseInt(matches[1], 10, 64)
	}

	return imdbID, tmdbID, tvdbID
}

// folderExternalIDDepth covers "Show {tvdb-1}/Season 1/file" and
// "Movie {tmdb-1}/file" layouts without reading tags from library roots.
const folderExternalIDDepth = 2

// applyFolderExternalIDs fills IDs from Sonarr/Radarr/Plex-style folder tags
// when the file name carries none. File name IDs win and are never mixed with
// folder IDs.
func applyFolderExternalIDs(detected *detectedTitle, filePath string) {
	if detected.imdbID != "" || detected.tmdbID != 0 || detected.tvdbID != 0 {
		return
	}
	dir := filepath.Dir(filePath)
	for depth := 0; depth < folderExternalIDDepth; depth++ {
		name := filepath.Base(dir)
		if name == "" || name == "." || name == string(filepath.Separator) {
			return
		}
		imdbID, tmdbID, tvdbID := extractExternalIDs(name)
		if imdbID != "" || tmdbID != 0 || tvdbID != 0 {
			detected.imdbID, detected.tmdbID, detected.tvdbID = imdbID, tmdbID, tvdbID
			return
		}
		dir = filepath.Dir(dir)
	}
}

// applyFolderSeason takes an episode's season from its folder ("Show/Season
// 01/Show - 05.mkv") when the file name names an episode but no season, as
// with anime releases. A season in the file name always wins; "Specials" and
// "Season 00" stay season 0.
func applyFolderSeason(detected *detectedTitle, libraryType models.LocalMediaLibraryType, filePath string) {
	if libraryType != models.LocalMediaLibraryTypeShow || detected.season != 0 || detected.episode <= 0 {
		return
	}
	name := strings.TrimSpace(filepath.Base(filepath.Dir(filePath)))
	match := folderSeasonPattern.FindStringSubmatch(name)
	if match == nil {
		return
	}
	if season, err := strconv.Atoi(match[1]); err == nil {
		detected.season = normalizeDetectedSeason(season)
	}
}

var errNoReadableVideos = errors.New("no readable video files")

// collectLibraryFiles lists the video files and the NZB files under a root.
func collectLibraryFiles(root string) (files, nzbs []scanFileCandidate, err error) {
	// filepath.WalkDir never follows symlinks: a symlinked library root or a
	// symlinked folder inside it would be skipped, and a symlinked file would
	// report the link's size. Follow links, guarding against cycles.
	visited := map[string]bool{}
	var brokenLinks, brokenVideoLinks, walkErrors, otherFiles int
	var brokenSample, errorSample string
	noteWalkError := func(err error) {
		walkErrors++
		if errorSample == "" {
			errorSample = err.Error()
		}
	}
	var walk func(dir, relBase string) error
	walk = func(dir, relBase string) error {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		if visited[real] {
			return nil
		}
		visited[real] = true
		// Walk the resolved directory but report paths under the library's
		// own (possibly symlinked) path.
		return filepath.WalkDir(real, func(realPath string, d os.DirEntry, err error) error {
			if err != nil {
				noteWalkError(err)
				return nil
			}
			if d.IsDir() {
				return nil
			}
			rel, relErr := filepath.Rel(real, realPath)
			if relErr != nil {
				return nil
			}
			path := filepath.Join(dir, rel)
			relativePath := filepath.Join(relBase, rel)
			var size int64
			regular := d.Type().IsRegular()
			if d.Type()&os.ModeSymlink != 0 {
				target, statErr := os.Stat(path)
				if statErr != nil {
					brokenLinks++
					if isVideoFile(path) {
						brokenVideoLinks++
					}
					if brokenSample == "" {
						dest, _ := os.Readlink(path)
						brokenSample = fmt.Sprintf("%s -> %s (%v)", path, dest, statErr)
					}
					return nil
				}
				if target.IsDir() {
					if err := walk(path, relativePath); err != nil {
						noteWalkError(err)
					}
					return nil
				}
				size, regular = target.Size(), target.Mode().IsRegular()
			} else {
				info, infoErr := d.Info()
				if infoErr != nil {
					return nil
				}
				size = info.Size()
			}
			if IsNZBFile(path) {
				if regular && !strings.HasPrefix(d.Name(), ".") {
					nzbs = append(nzbs, scanFileCandidate{path: path, relativePath: relativePath, inSubfolder: filepath.Dir(relativePath) != "."})
				}
				return nil
			}
			if !isVideoFile(path) {
				otherFiles++
				return nil
			}
			files = append(files, scanFileCandidate{
				path:         path,
				relativePath: relativePath,
				sizeBytes:    size,
			})
			return nil
		})
	}
	err = walk(root, "")
	if brokenLinks > 0 || walkErrors > 0 || (len(files) == 0 && otherFiles > 0) {
		log.Printf("[localmedia] walk root=%q videos=%d non_video_files=%d unreadable_symlinks=%d unreadable_video_symlinks=%d walk_errors=%d first_unreadable_symlink=%q first_walk_error=%q",
			root, len(files), otherFiles, brokenLinks, brokenVideoLinks, walkErrors, brokenSample, errorSample)
	}
	// Nothing readable but signs that videos exist (dead video links, e.g. a
	// symlink target unmounted in the container, or unreadable folders): fail
	// the scan rather than report an empty root, which would delete every
	// item in the library until the source comes back.
	if err == nil && len(files) == 0 && (brokenVideoLinks > 0 || walkErrors > 0) {
		err = fmt.Errorf("%w under %s (%d unreadable video symlinks, %d unreadable paths); is the media mounted?",
			errNoReadableVideos, root, brokenVideoLinks, walkErrors)
	}
	return files, nzbs, err
}
