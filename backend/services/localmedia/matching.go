package localmedia

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"novastream/models"
	"novastream/utils/parsett"
)

func validateLocalMediaLibraryInput(input models.LocalMediaLibraryCreateInput) (string, []string, []string, int64, error) {
	name := strings.TrimSpace(input.Name)
	roots := input.RootPaths
	if len(roots) == 0 && strings.TrimSpace(input.RootPath) != "" {
		roots = []string{input.RootPath}
	}
	if name == "" {
		return "", nil, nil, 0, ErrLibraryNameNeeded
	}
	if len(roots) == 0 {
		return "", nil, nil, 0, ErrLibraryPathNeeded
	}
	if input.Type == "" {
		return "", nil, nil, 0, ErrLibraryTypeNeeded
	}
	if input.MinFileSizeBytes < 0 {
		return "", nil, nil, 0, fmt.Errorf("minimum file size must be zero or greater")
	}
	normalized := make([]string, 0, len(roots))
	for _, raw := range roots {
		root := strings.TrimSpace(raw)
		if root == "" {
			return "", nil, nil, 0, ErrLibraryPathNeeded
		}
		root = filepath.Clean(root)
		info, err := os.Stat(root)
		if err != nil {
			return "", nil, nil, 0, fmt.Errorf("stat library path %s: %w", root, err)
		}
		if !info.IsDir() {
			return "", nil, nil, 0, fmt.Errorf("library path is not a directory: %s", root)
		}
		for _, previous := range normalized {
			if pathWithinRoot(previous, root) || pathWithinRoot(root, previous) {
				return "", nil, nil, 0, fmt.Errorf("library roots must not overlap: %s and %s", previous, root)
			}
		}
		normalized = append(normalized, root)
	}
	return name, normalized, normalizeLibraryFilterTerms(input.FilterOutTerms), input.MinFileSizeBytes, nil
}

func libraryRoots(library models.LocalMediaLibrary) []string {
	if len(library.RootPaths) > 0 {
		return library.RootPaths
	}
	return []string{library.RootPath}
}

func pathWithinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func pathWithinLibraryRoots(library models.LocalMediaLibrary, path string) bool {
	for _, root := range libraryRoots(library) {
		if pathWithinRoot(root, path) {
			return true
		}
	}
	return false
}

func normalizeLibraryFilterTerms(terms []string) []string {
	if len(terms) == 0 {
		return []string{}
	}
	normalized := make([]string, 0, len(terms))
	seen := make(map[string]struct{}, len(terms))
	for _, term := range terms {
		trimmed := strings.TrimSpace(term)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, trimmed)
	}
	if len(normalized) == 0 {
		return []string{}
	}
	return normalized
}

func (s *Service) buildItem(ctx context.Context, library models.LocalMediaLibrary, filePath, relativePath string, detected detectedTitle, metadataCache *scanMetadataCache, scanID string, existing models.LocalMediaItem, hasExisting bool) (models.LocalMediaItem, bool, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return models.LocalMediaItem{}, false, err
	}
	modifiedAt := info.ModTime().UTC()
	now := time.Now().UTC()
	if hasExisting && canReuseLocalMediaItem(existing, filePath, info.Size(), modifiedAt) {
		s.rematchReusedItemByExternalIDs(ctx, library, detected, metadataCache, &existing)
		// Season and episode follow the current detection on unchanged files too, so a
		// rescan applies an improved detection (such as the season folder).
		if library.Type == models.LocalMediaLibraryTypeShow && detected.episode > 0 {
			existing.SeasonNumber = detected.season
			existing.EpisodeNumber = detected.episode
		}
		if existing.Probe == nil || existing.Probe.Version < localMediaProbeVersion {
			// Probed before fields were added (interlaced): probe again, keep the rest.
			if probe, err := s.probeLocalFileWithError(ctx, filePath, info.Size()); err == nil {
				existing.Probe = probe
			} else {
				// Tried once: like a new file whose probe fails, not again until it changes.
				log.Printf("[localmedia] re-probe failed file=%q: %v", relativePath, err)
				if existing.Probe == nil {
					existing.Probe = &models.LocalMediaProbe{SizeBytes: info.Size()}
				}
				existing.Probe.Version = localMediaProbeVersion
			}
		}
		existing.FilePath = filePath
		existing.FileName = filepath.Base(filePath)
		existing.IsMissing = false
		existing.MissingSince = nil
		existing.LastSeenScanID = scanID
		existing.LastScannedAt = &now
		existing.UpdatedAt = now
		return existing, true, nil
	}

	match := localMediaMatch{
		status: models.LocalMediaMatchStatusUnmatched,
	}
	keepManual := hasExisting && existing.MatchStatus == models.LocalMediaMatchStatusManual
	if !keepManual && library.Type != models.LocalMediaLibraryTypeOther && s.metadata != nil && detected.title != "" {
		match = s.matchMetadata(ctx, library.Type, detected, metadataCache)
	}

	probe := s.probeLocalFile(ctx, filePath, info.Size())
	item := models.LocalMediaItem{
		ID:               uuid.NewString(),
		LibraryID:        library.ID,
		RelativePath:     relativePath,
		FilePath:         filePath,
		FileName:         filepath.Base(filePath),
		LibraryType:      library.Type,
		DetectedTitle:    detected.title,
		DetectedYear:     detected.year,
		SeasonNumber:     detected.season,
		EpisodeNumber:    detected.episode,
		Confidence:       match.confidence,
		MatchStatus:      match.status,
		MatchedTitleID:   match.titleID,
		MatchedMediaType: match.mediaType,
		MatchedName:      match.name,
		MatchedYear:      match.year,
		IsMissing:        false,
		MissingSince:     nil,
		Metadata:         match.metadata,
		Probe:            probe,
		SizeBytes:        info.Size(),
		LastScannedAt:    &now,
		LastSeenScanID:   scanID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if hasExisting {
		item.ID = existing.ID
		item.CreatedAt = existing.CreatedAt
		if keepManual {
			// A changed file at the same path keeps the title an admin chose.
			item.Confidence = existing.Confidence
			item.MatchStatus = existing.MatchStatus
			item.MatchedTitleID = existing.MatchedTitleID
			item.MatchedMediaType = existing.MatchedMediaType
			item.MatchedName = existing.MatchedName
			item.MatchedYear = existing.MatchedYear
			item.Metadata = existing.Metadata
		}
	}
	item.ModifiedAt = &modifiedAt
	return item, false, nil
}

// rematchReusedItemByExternalIDs moves an unchanged file to the title named by
// its ID tags when an earlier scan matched it by title search instead (for
// example before folder tags were read). Manual matches are never touched.
func (s *Service) rematchReusedItemByExternalIDs(ctx context.Context, library models.LocalMediaLibrary, detected detectedTitle, metadataCache *scanMetadataCache, item *models.LocalMediaItem) {
	if s.metadata == nil || library.Type == models.LocalMediaLibraryTypeOther || item.MatchStatus == models.LocalMediaMatchStatusManual {
		return
	}
	match := s.matchMetadataByExternalIDs(ctx, library.Type, detected, metadataCache)
	if match.status == "" || match.titleID == "" || match.titleID == item.MatchedTitleID {
		return
	}
	log.Printf("[localmedia] rematched by external ids file=%q from=%q to=%q", item.RelativePath, item.MatchedTitleID, match.titleID)
	item.Confidence = match.confidence
	item.MatchStatus = match.status
	item.MatchedTitleID = match.titleID
	item.MatchedMediaType = match.mediaType
	item.MatchedName = match.name
	item.MatchedYear = match.year
	item.Metadata = match.metadata
}

func canReuseLocalMediaItem(existing models.LocalMediaItem, filePath string, size int64, modifiedAt time.Time) bool {
	if existing.FilePath != filePath {
		return false
	}
	if existing.SizeBytes != size {
		return false
	}
	if existing.ModifiedAt == nil {
		return false
	}
	// PostgreSQL TIMESTAMPTZ keeps microseconds while ext4/APFS/btrfs report
	// nanoseconds, so compare at the precision the stored value survives at.
	return existing.ModifiedAt.UTC().Truncate(time.Microsecond).Equal(modifiedAt.UTC().Truncate(time.Microsecond))
}

func hydrateLocalMediaItemResultExternalIDs(result *models.LocalMediaItemListResult) {
	if result == nil {
		return
	}
	for i := range result.Items {
		hydrateLocalMediaItemExternalIDs(&result.Items[i])
	}
}

func hydrateLocalMediaItemExternalIDs(item *models.LocalMediaItem) {
	if item == nil {
		return
	}
	if item.Metadata == nil {
		item.ExternalIDs = nil
		return
	}

	externalIDs := &models.LocalMediaExternalIDs{}
	if v := strings.TrimSpace(item.Metadata.IMDBID); v != "" {
		externalIDs.IMDB = v
	}
	if item.Metadata.TMDBID > 0 {
		externalIDs.TMDB = strconv.FormatInt(item.Metadata.TMDBID, 10)
	}
	if item.Metadata.TVDBID > 0 {
		externalIDs.TVDB = strconv.FormatInt(item.Metadata.TVDBID, 10)
	}
	if externalIDs.IMDB == "" && externalIDs.TMDB == "" && externalIDs.TVDB == "" {
		item.ExternalIDs = nil
		return
	}
	item.ExternalIDs = externalIDs
}

func (s *Service) detectTitlesForFiles(filePaths []string, libraryType models.LocalMediaLibraryType) map[string]detectedTitle {
	results := make(map[string]detectedTitle, len(filePaths))
	if len(filePaths) == 0 {
		return results
	}

	fileNames := make([]string, 0, len(filePaths))
	for _, filePath := range filePaths {
		fileNames = append(fileNames, filepath.Base(filePath))
	}

	parsedByName := make(map[string]*parsett.ParsedTitle, len(fileNames))
	for start := 0; start < len(fileNames); start += parseBatchSize {
		end := start + parseBatchSize
		if end > len(fileNames) {
			end = len(fileNames)
		}
		chunk := fileNames[start:end]
		parsedChunk, err := parsett.ParseTitleBatch(chunk)
		if err != nil {
			log.Printf("[localmedia] parsett batch failed start=%d end=%d err=%v", start, end, err)
			for _, name := range chunk {
				if _, ok := parsedByName[name]; !ok {
					parsedByName[name] = nil
				}
			}
			continue
		}
		for name, parsed := range parsedChunk {
			parsedByName[name] = parsed
		}
	}

	for _, filePath := range filePaths {
		fileName := filepath.Base(filePath)
		parsed := parsedByName[fileName]
		detected := detectTitle(libraryType, fileName, parsed)
		applyFolderExternalIDs(&detected, filePath)
		applyFolderSeason(&detected, libraryType, filePath)
		results[filePath] = detected
	}

	return results
}

type detectedTitle struct {
	title   string
	year    int
	season  int
	episode int
	imdbID  string
	tmdbID  int64
	tvdbID  int64
}

type localMediaMatch struct {
	status     models.LocalMediaMatchStatus
	confidence float64
	titleID    string
	mediaType  string
	name       string
	year       int
	metadata   *models.Title
}

func (s *Service) matchMetadata(ctx context.Context, libraryType models.LocalMediaLibraryType, detected detectedTitle, metadataCache *scanMetadataCache) localMediaMatch {
	if directMatch := s.matchMetadataByExternalIDs(ctx, libraryType, detected, metadataCache); directMatch.status != "" {
		return directMatch
	}

	mediaType := "movie"
	if libraryType == models.LocalMediaLibraryTypeShow {
		mediaType = "series"
	}

	results, err := s.metadata.Search(ctx, detected.title, mediaType)
	if err != nil || len(results) == 0 {
		return localMediaMatch{status: models.LocalMediaMatchStatusUnmatched}
	}

	best := results[0]
	bestScore := metadataConfidence(detected, best)
	for _, result := range results[1:] {
		if score := metadataConfidence(detected, result); score > bestScore {
			best = result
			bestScore = score
		}
	}

	match := localMediaMatch{
		confidence: roundConfidence(bestScore),
		titleID:    best.Title.ID,
		mediaType:  best.Title.MediaType,
		name:       best.Title.Name,
		year:       best.Title.Year,
	}
	switch {
	case bestScore >= 0.82:
		match.status = models.LocalMediaMatchStatusMatched
	case bestScore >= 0.58:
		match.status = models.LocalMediaMatchStatusLowConfidence
	default:
		match.status = models.LocalMediaMatchStatusUnmatched
	}
	if match.status != models.LocalMediaMatchStatusUnmatched {
		match.metadata = s.fetchMetadataDetails(ctx, best.Title, metadataCache)
	}
	return match
}

func (s *Service) matchMetadataByExternalIDs(ctx context.Context, libraryType models.LocalMediaLibraryType, detected detectedTitle, metadataCache *scanMetadataCache) localMediaMatch {
	if strings.TrimSpace(detected.imdbID) == "" && detected.tmdbID == 0 && detected.tvdbID == 0 {
		return localMediaMatch{}
	}
	cacheKey := fmt.Sprintf("%s|%s|%d|%d", libraryType, strings.TrimSpace(detected.imdbID), detected.tmdbID, detected.tvdbID)
	if metadataCache != nil {
		metadataCache.mu.Lock()
		cached, ok := metadataCache.byExternalIDs[cacheKey]
		metadataCache.mu.Unlock()
		if ok {
			if cached.metadata != nil {
				copy := *cached.metadata
				cached.metadata = &copy
			}
			return cached
		}
	}
	match := s.resolveMetadataByExternalIDs(ctx, libraryType, detected, metadataCache)
	if metadataCache != nil {
		stored := match
		if stored.metadata != nil {
			copy := *stored.metadata
			stored.metadata = &copy
		}
		metadataCache.mu.Lock()
		if metadataCache.byExternalIDs == nil {
			metadataCache.byExternalIDs = make(map[string]localMediaMatch)
		}
		metadataCache.byExternalIDs[cacheKey] = stored
		metadataCache.mu.Unlock()
	}
	return match
}

func (s *Service) resolveMetadataByExternalIDs(ctx context.Context, libraryType models.LocalMediaLibraryType, detected detectedTitle, metadataCache *scanMetadataCache) localMediaMatch {

	var title *models.Title
	switch libraryType {
	case models.LocalMediaLibraryTypeShow:
		details, err := s.metadata.SeriesDetails(ctx, models.SeriesDetailsQuery{
			Name:   detected.title,
			Year:   detected.year,
			IMDBID: detected.imdbID,
			TMDBID: detected.tmdbID,
			TVDBID: detected.tvdbID,
		})
		if err != nil || details == nil {
			return localMediaMatch{}
		}
		title = &details.Title
	default:
		details, err := s.metadata.MovieDetails(ctx, models.MovieDetailsQuery{
			Name:   detected.title,
			Year:   detected.year,
			IMDBID: detected.imdbID,
			TMDBID: detected.tmdbID,
			TVDBID: detected.tvdbID,
		})
		if err != nil || details == nil {
			return localMediaMatch{}
		}
		title = details
	}

	match := localMediaMatch{
		status:     models.LocalMediaMatchStatusMatched,
		confidence: 1,
		titleID:    title.ID,
		mediaType:  title.MediaType,
		name:       title.Name,
		year:       title.Year,
	}
	match.metadata = s.fetchMetadataDetails(ctx, *title, metadataCache)
	return match
}
