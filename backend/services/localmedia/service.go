package localmedia

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"novastream/internal/datastore"
	"novastream/models"
)

var (
	ErrLibraryNotFound       = errors.New("local media library not found")
	ErrLibraryScanning       = errors.New("local media library scan already in progress")
	ErrLibraryNameNeeded     = errors.New("library name is required")
	ErrLibraryPathNeeded     = errors.New("library root path is required")
	ErrLibraryTypeNeeded     = errors.New("library type is required")
	ErrItemNotFound          = errors.New("local media item not found")
	ErrLocalMediaNotPlayable = errors.New("local media file is not playable")
)

type metadataMatcher interface {
	Search(ctx context.Context, query string, mediaType string) ([]models.SearchResult, error)
	MovieDetails(ctx context.Context, query models.MovieDetailsQuery) (*models.Title, error)
	SeriesDetails(ctx context.Context, query models.SeriesDetailsQuery) (*models.SeriesDetails, error)
}

type scanState struct {
	inProgress bool
	startedAt  time.Time
}

type scanFileCandidate struct {
	path         string
	relativePath string
	sizeBytes    int64
	// NZB files (nzb.go): the title they stand for, and the name to list an
	// episode of a season pack under.
	detected *detectedTitle
	fileName string
	manual   *models.LocalMediaItem // a match made by hand that a new item takes over
	keep     bool                   // list the existing item as it is
	// inSubfolder is set for an NZB file that is not directly in a root.
	inSubfolder bool
}

type Service struct {
	store       *datastore.DataStore
	repo        datastore.LocalMediaRepository
	metadata    metadataMatcher
	ffprobePath string

	watched  map[string]watchedLibrary // by library, guarded by mu
	watchers sync.WaitGroup

	mu    sync.Mutex
	scans map[string]scanState
	// retryMatch is, by library and item, when an unsure match may be looked up again.
	retryMatch map[string]map[string]time.Time
	// failedMatches are, by library, the items whose lookup failed while the provider was offline.
	failedMatches map[string][]string
	matchMu       sync.Mutex // held while an item's match is changed
	// nzbContents keeps, by library and path, what the last scan read.
	nzbContents map[string]map[string]readNZB
}

type scanMetadataCache struct {
	mu            sync.Mutex
	details       map[string]*models.Title
	byExternalIDs map[string]localMediaMatch
	searches      map[string]titleSearch   // by media type and name
	seasons       map[string]seriesSeasons // by title ID
	// failedTries are the unchanged items that could not be looked up, in a row.
	failedTries []string
}

const parseBatchSize = 200

func NewService(store *datastore.DataStore, metadata metadataMatcher, ffprobePath string) (*Service, error) {
	if store == nil {
		return nil, errors.New("local media datastore is required")
	}
	path := strings.TrimSpace(ffprobePath)
	if path == "" {
		path = "ffprobe"
	}
	service := &Service{
		store:       store,
		repo:        store.LocalMedia(),
		metadata:    metadata,
		ffprobePath: path,
		scans:       make(map[string]scanState),
	}
	if err := service.reconcileScanState(context.Background()); err != nil {
		log.Printf("[localmedia] failed to reconcile scan state on startup: %v", err)
	}
	return service, nil
}

func (s *Service) reconcileScanState(ctx context.Context) error {
	libraries, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for i := range libraries {
		library := libraries[i]
		if library.LastScanStatus != models.LocalMediaScanStatusScanning {
			continue
		}
		library.LastScanStatus = models.LocalMediaScanStatusFailed
		library.LastScanError = "scan interrupted by restart"
		library.LastScanFinishedAt = &now
		library.UpdatedAt = now
		if err := s.repo.UpdateLibrary(ctx, &library); err != nil {
			log.Printf("[localmedia] failed to reconcile stale scanning library=%q id=%s: %v", library.Name, library.ID, err)
			continue
		}
		log.Printf("[localmedia] reconciled stale scan state library=%q id=%s", library.Name, library.ID)
	}
	return nil
}

func (s *Service) ListLibraries(ctx context.Context) ([]models.LocalMediaLibrary, error) {
	return s.repo.ListLibraries(ctx)
}

func (s *Service) GetLibrary(ctx context.Context, libraryID string) (*models.LocalMediaLibrary, error) {
	return s.repo.GetLibrary(ctx, strings.TrimSpace(libraryID))
}

func (s *Service) FindMatches(ctx context.Context, query models.LocalMediaMatchQuery) ([]models.LocalMediaMatchedGroup, error) {
	libraries, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}

	targetLibraryType := normalizeLookupLibraryType(query.MediaType)
	matches := make([]models.LocalMediaMatchedGroup, 0)

	for i := range libraries {
		library := libraries[i]
		if targetLibraryType != "" && library.Type != targetLibraryType {
			continue
		}

		items, err := s.repo.ListAllItemsByLibrary(ctx, library.ID)
		if err != nil {
			return nil, err
		}

		result := &models.LocalMediaItemListResult{Items: items}
		hydrateLocalMediaItemResultExternalIDs(result)

		matchGroupKeys := make(map[string]struct{})
		filteredItems := make([]models.LocalMediaItem, 0, len(result.Items))
		for _, item := range result.Items {
			if item.IsMissing {
				continue
			}
			groupKey, _ := localMediaGroupKey(item)
			if localMediaItemMatchesLookup(item, query) {
				matchGroupKeys[groupKey] = struct{}{}
			}
			filteredItems = append(filteredItems, item)
		}
		if len(matchGroupKeys) == 0 {
			continue
		}

		groupItems := make([]models.LocalMediaItem, 0, len(filteredItems))
		for _, item := range filteredItems {
			groupKey, _ := localMediaGroupKey(item)
			if _, ok := matchGroupKeys[groupKey]; ok {
				groupItems = append(groupItems, item)
			}
		}

		groups := buildLocalMediaGroups(groupItems)
		enrichedItems := collectItemsFromGroups(groups)
		s.enrichEpisodeMetadata(ctx, enrichedItems)
		groups = buildLocalMediaGroups(enrichedItems)

		for _, group := range groups {
			if _, ok := matchGroupKeys[group.ID]; !ok {
				continue
			}
			matches = append(matches, models.LocalMediaMatchedGroup{
				LibraryID:   library.ID,
				LibraryName: library.Name,
				LibraryType: library.Type,
				Group:       group,
			})
		}
	}

	sort.SliceStable(matches, func(i, j int) bool {
		a := matches[i]
		b := matches[j]
		if a.LibraryName != b.LibraryName {
			return strings.ToLower(a.LibraryName) < strings.ToLower(b.LibraryName)
		}
		if a.Group.Title != b.Group.Title {
			return strings.ToLower(a.Group.Title) < strings.ToLower(b.Group.Title)
		}
		return a.Group.ID < b.Group.ID
	})

	return matches, nil
}

func (s *Service) CreateLibrary(ctx context.Context, input models.LocalMediaLibraryCreateInput) (*models.LocalMediaLibrary, error) {
	name, rootPaths, filterOutTerms, minFileSizeBytes, err := validateLocalMediaLibraryInput(input)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	library := &models.LocalMediaLibrary{
		ID:               uuid.NewString(),
		Name:             name,
		Type:             input.Type,
		RootPath:         rootPaths[0],
		RootPaths:        rootPaths,
		FilterOutTerms:   filterOutTerms,
		MinFileSizeBytes: minFileSizeBytes,
		CreatedAt:        now,
		UpdatedAt:        now,
		LastScanStatus:   models.LocalMediaScanStatusIdle,
	}
	if err := s.repo.CreateLibrary(ctx, library); err != nil {
		return nil, err
	}
	return library, nil
}

func (s *Service) UpdateLibrary(ctx context.Context, libraryID string, input models.LocalMediaLibraryCreateInput) (*models.LocalMediaLibrary, error) {
	if strings.TrimSpace(libraryID) == "" {
		return nil, ErrLibraryNotFound
	}

	library, err := s.repo.GetLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	if library == nil {
		return nil, ErrLibraryNotFound
	}
	if library.LastScanStatus == models.LocalMediaScanStatusScanning {
		return nil, ErrLibraryScanning
	}

	name, rootPaths, filterOutTerms, minFileSizeBytes, err := validateLocalMediaLibraryInput(input)
	if err != nil {
		return nil, err
	}
	// Keep the original root first while it remains configured, preserving the
	// relative paths and item IDs already stored for that root.
	for index, root := range rootPaths {
		if root == library.RootPath {
			rootPaths = append([]string{root}, append(rootPaths[:index], rootPaths[index+1:]...)...)
			break
		}
	}

	library.Name = name
	library.Type = input.Type
	library.RootPath = rootPaths[0]
	library.RootPaths = rootPaths
	library.FilterOutTerms = filterOutTerms
	library.MinFileSizeBytes = minFileSizeBytes
	library.UpdatedAt = time.Now().UTC()

	if err := s.repo.UpdateLibrary(ctx, library); err != nil {
		return nil, err
	}
	return library, nil
}

func (s *Service) SearchMetadata(ctx context.Context, query, mediaType string) ([]models.SearchResult, error) {
	if s.metadata == nil {
		return nil, errors.New("metadata service unavailable")
	}
	return s.metadata.Search(ctx, query, mediaType)
}

func (s *Service) BrowseDirectories(path string) (*models.LocalMediaDirectoryListing, error) {
	currentPath := strings.TrimSpace(path)
	if currentPath == "" {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			currentPath = home
		} else {
			currentPath = string(filepath.Separator)
		}
	}
	currentPath = filepath.Clean(currentPath)

	info, err := os.Stat(currentPath)
	if err != nil {
		return nil, fmt.Errorf("stat browse path: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", currentPath)
	}

	dirEntries, err := os.ReadDir(currentPath)
	if err != nil {
		return nil, fmt.Errorf("read browse path: %w", err)
	}

	entries := make([]models.LocalMediaDirectoryEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		entries = append(entries, models.LocalMediaDirectoryEntry{
			Name: name,
			Path: filepath.Join(currentPath, name),
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})

	parentPath := filepath.Dir(currentPath)
	if parentPath == "." || parentPath == currentPath {
		parentPath = ""
	}

	return &models.LocalMediaDirectoryListing{
		CurrentPath: currentPath,
		ParentPath:  parentPath,
		Entries:     entries,
	}, nil
}

func (s *Service) DeleteLibrary(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return ErrLibraryNotFound
	}
	s.forgetMatchTries(id)
	return s.repo.DeleteLibrary(ctx, id)
}

func (s *Service) ListItems(ctx context.Context, libraryID string, query models.LocalMediaItemListQuery) (*models.LocalMediaItemListResult, error) {
	query.Filter = strings.TrimSpace(query.Filter)
	switch query.Filter {
	case "", "all", string(models.LocalMediaMatchStatusMatched), string(models.LocalMediaMatchStatusLowConfidence), string(models.LocalMediaMatchStatusUnmatched), string(models.LocalMediaMatchStatusManual):
	default:
		query.Filter = "all"
	}

	query.Sort = strings.TrimSpace(query.Sort)
	switch query.Sort {
	case "", "created", "updated", "name", "confidence", "year", "size", "modified", "status":
	default:
		query.Sort = "updated"
	}

	query.Dir = strings.TrimSpace(query.Dir)
	if query.Dir != "asc" && query.Dir != "desc" {
		query.Dir = "desc"
	}

	if query.Limit <= 0 || query.Limit > 200 {
		query.Limit = 50
	}
	if query.Offset < 0 {
		query.Offset = 0
	}

	result, err := s.repo.ListItemsByLibrary(ctx, libraryID, query)
	if err != nil {
		return nil, err
	}
	if !query.IncludeMissing && result != nil {
		filtered := result.Items[:0]
		for _, item := range result.Items {
			if item.IsMissing {
				continue
			}
			filtered = append(filtered, item)
		}
		result.Items = filtered
		result.Total = len(filtered)
		result.Offset = min(result.Offset, result.Total)
	}
	hydrateLocalMediaItemResultExternalIDs(result)
	s.enrichEpisodeMetadata(ctx, result.Items)
	return result, nil
}

var (
	seasonEpisodePattern = regexp.MustCompile(`(?i)[ ._-]s(\d{1,2})e(\d{1,3})(?:\D|$)`)
	xPattern             = regexp.MustCompile(`(?i)[ ._-](\d{1,2})x(\d{1,3})(?:\D|$)`)
	yearPattern          = regexp.MustCompile(`(?:19|20)\d{2}`)
	cleanupTokens        = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|bluray|bdrip|brrip|webrip|web-dl|webdl|remux|x264|x265|h264|h265|hevc|dv|hdr|hdr10|aac|ac3|dts|truehd|atmos|yts|proper|repack|extended|uncut)\b`)
	bracketPattern       = regexp.MustCompile(`[\[\(\{].*?[\]\)\}]`)
	spacePattern         = regexp.MustCompile(`[._]+`)
)

var (
	imdbIDPattern = regexp.MustCompile(`(?i)\b(tt\d{7,10})\b`)
	tmdbIDPattern = regexp.MustCompile(`(?i)\btmdb[-_. ]?(\d{1,10})\b`)
	tvdbIDPattern = regexp.MustCompile(`(?i)\btvdb[-_. ]?(\d{1,10})\b`)
)

// folderSeasonPattern matches a season folder: "Season 01", "Season 1",
// "Staffel 1", "Saison 2", "S01" (an optional suffix such as " (2021)" after
// the number is allowed).
var folderSeasonPattern = regexp.MustCompile(`(?i)^(?:(?:season|staffel|saison|temporada|stagione)[\s._-]*|s)0*(\d{1,2})(?:$|[^\d])`)

var (
	// seasonEpisodeToken: a name that numbers its episode by season ("S01E05", "1x05").
	seasonEpisodeToken = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s\d{1,3}[ ._-]?e\d{1,4}|\d{1,2}x\d{1,4})(?:[^0-9]|$)`)
	// multiEpisodeToken: a run of episodes spelled out, "S01E07E08", "E07-E08", "07-08".
	multiEpisodeToken = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s(\d{1,3})[ ._-]?)?e?(\d{1,4})((?:(?:-e?|e)\d{1,4})+)(?:[^a-z0-9]|$)`)
	seasonNameToken   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s\d{1,2}|season[ ._-]?\d{1,2}|\d{1,2}(?:st|nd|rd|th)[ ._-]season)(?:[^a-z0-9]|$)`)
	specialNameToken  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:ova|oad|ona|sp\s?\d{1,3}|specials?|extras?|recap|nc ?op|nc ?ed|creditless|preview|trailer)(?:[^a-z0-9]|$)`)
	halfEpisodeToken  = regexp.MustCompile(`(?:^|[\s_\-\[(])\d{1,4}\.5(?:[\s_\-\])]|\.[a-z0-9]{2,4}$|$)`)
	specialsFolder    = regexp.MustCompile(`(?i)^(?:specials?|extras?|(?:season|staffel|saison)[\s._-]*0+|s0+)$`)
	bracketGroups     = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\)`)
	digitRuns         = regexp.MustCompile(`\d+`)
	nonAlnum          = regexp.MustCompile(`[^a-z0-9]+`)
)
