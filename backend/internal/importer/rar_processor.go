package importer

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/pool"

	"github.com/javi11/rardecode/v2"
	"github.com/javi11/rarlist"
	"novastream/internal/usenetpool"
)

// FileDiscoveryCallback is called when a file is discovered during progressive RAR analysis.
// Return true to continue analysis, false to stop early.
type FileDiscoveryCallback func(file rarContent) bool

// RarProcessor interface for analyzing RAR content from NZB data
type RarProcessor interface {
	// AnalyzeRarContentFromNzb analyzes a RAR archive directly from NZB data
	// without downloading. Returns an array of RarContent with file metadata and segments.
	// A release may hold several archives, for example one per episode. If only some of
	// them can be read, the contents of those come with a *brokenArchivesError.
	AnalyzeRarContentFromNzb(ctx context.Context, rarFiles []ParsedFile) ([]rarContent, error)
	// AnalyzeRarContentFromNzbProgressive analyzes a RAR archive progressively, calling
	// the callback for each file discovered. This allows for early playback of the first
	// video file while analysis continues in the background. Broken archives are reported
	// as by AnalyzeRarContentFromNzb.
	AnalyzeRarContentFromNzbProgressive(ctx context.Context, rarFiles []ParsedFile, callback FileDiscoveryCallback) ([]rarContent, error)
	// CreateFileMetadataFromRarContent creates FileMetadata from RarContent for the metadata
	// system. This is used to convert RarContent into the protobuf format used by the metadata system.
	CreateFileMetadataFromRarContent(rarContent rarContent, sourceNzbPath string) *metapb.FileMetadata
}

// RarContent represents a file within a RAR archive for processing
type rarContent struct {
	InternalPath string                `json:"internal_path"`
	Filename     string                `json:"filename"`
	Size         int64                 `json:"size"`
	Segments     []*metapb.SegmentData `json:"segments"`               // Segment data for this file
	AesKey       []byte                `json:"-"`                      // Derived archive key; never log or expose
	AesIV        []byte                `json:"-"`                      // Derived archive IV; never log or expose
	IsDirectory  bool                  `json:"is_directory,omitempty"` // Indicates if this is a directory
	ArchiveSet   string                `json:"archive_set,omitempty"`  // Folder of the file's archive, if the release holds several
	incomplete   bool                  // The archive does not hold all bytes of this file in a streamable form
}

// rarProcessor handles RAR archive analysis and content extraction
type rarProcessor struct {
	log            *slog.Logger
	poolManager    pool.Manager
	maxWorkers     int
	maxCacheSizeMB int
	// Memory preloading configuration
	enableMemoryPreload bool
	maxMemoryGB         int
}

// NewRarProcessor creates a new RAR processor
func NewRarProcessor(poolManager pool.Manager, maxWorkers int, maxCacheSizeMB int) RarProcessor {
	return &rarProcessor{
		log:                 slog.Default().With("component", "rar-processor"),
		poolManager:         poolManager,
		maxWorkers:          maxWorkers,
		maxCacheSizeMB:      maxCacheSizeMB,
		enableMemoryPreload: false,
		maxMemoryGB:         8, // Default 8GB limit
	}
}

// NewRarProcessorWithConfig creates a new RAR processor with memory preloading configuration
func NewRarProcessorWithConfig(poolManager pool.Manager, maxWorkers int, maxCacheSizeMB int, enableMemoryPreload bool, maxMemoryGB int) RarProcessor {
	return &rarProcessor{
		log:                 slog.Default().With("component", "rar-processor"),
		poolManager:         poolManager,
		maxWorkers:          maxWorkers,
		maxCacheSizeMB:      maxCacheSizeMB,
		enableMemoryPreload: enableMemoryPreload,
		maxMemoryGB:         maxMemoryGB,
	}
}

// CreateFileMetadataFromRarContent creates FileMetadata from RarContent for the metadata system
func (rh *rarProcessor) CreateFileMetadataFromRarContent(
	rarContent rarContent,
	sourceNzbPath string,
) *metapb.FileMetadata {
	now := time.Now().Unix()

	meta := &metapb.FileMetadata{
		FileSize:      rarContent.Size,
		SourceNzbPath: sourceNzbPath,
		Status:        metapb.FileStatus_FILE_STATUS_HEALTHY,
		CreatedAt:     now,
		ModifiedAt:    now,
		SegmentData:   rarContent.Segments,
	}
	if len(rarContent.AesKey) > 0 {
		// Encryption_HEADERS is the legacy metadata slot reserved for archive
		// encryption. Store only the derived key and IV, not the NZB password.
		meta.Encryption = metapb.Encryption_HEADERS
		meta.Password = base64.StdEncoding.EncodeToString(rarContent.AesKey)
		meta.Salt = base64.StdEncoding.EncodeToString(rarContent.AesIV)
	}
	return meta
}

// AnalyzeRarContentFromNzb analyzes the RAR archives of a release directly from NZB data without downloading
func (rh *rarProcessor) AnalyzeRarContentFromNzb(ctx context.Context, rarFiles []ParsedFile) ([]rarContent, error) {
	return rh.AnalyzeRarContentFromNzbProgressive(ctx, rarFiles, nil)
}

// AnalyzeRarContentFromNzbProgressive analyzes the RAR archives of a release and passes every file to callback.
// The files of a single archive are passed as they are found, those of several archives once all have been read.
func (rh *rarProcessor) AnalyzeRarContentFromNzbProgressive(ctx context.Context, rarFiles []ParsedFile, callback FileDiscoveryCallback) ([]rarContent, error) {
	if rh.poolManager == nil {
		return nil, NewNonRetryableError("no pool manager available", nil)
	}

	sets := withoutSamples(splitArchiveSets(rarFiles, parseRarVolumeName))
	if len(sets) == 1 {
		files := sets[0].files
		if err := brokenVolume(files); err != nil {
			return nil, err
		}
		return trackFetches(ctx, func(ctx context.Context) ([]rarContent, error) { return rh.analyzeRarSet(ctx, files, callback) })
	}
	rh.log.Info("Release holds several RAR archives", "archives", len(sets), "rar_files", len(rarFiles))

	reader := *rh
	reader.maxWorkers = max(rh.maxWorkers/min(len(sets), maxParallelArchiveSets), 1)
	perSet, err := analyzeArchiveSets(ctx, sets, func(ctx context.Context, set archiveSet) ([]rarContent, error) {
		contents, err := reader.analyzeRarSet(ctx, set.files, nil)
		if err != nil {
			return nil, err
		}
		complete := contents[:0]
		var lost lostFilesError
		for _, content := range contents {
			if content.incomplete {
				lost.error = NewNonRetryableError(fmt.Sprintf("%s is compressed, encrypted or lacks a volume", content.Filename), nil)
				lost.size += content.Size
				continue
			}
			content.ArchiveSet = set.name
			complete = append(complete, content)
		}
		if lost.error != nil {
			return complete, &lost
		}
		return complete, nil
	})
	var all []rarContent
	for _, contents := range perSet {
		for _, content := range contents {
			all = append(all, content)
			if callback != nil && !callback(content) {
				return all, err
			}
		}
	}
	return all, err
}

// analyzeRarSet analyzes the volumes of one RAR archive.
func (rh *rarProcessor) analyzeRarSet(ctx context.Context, rarFiles []ParsedFile, callback FileDiscoveryCallback) ([]rarContent, error) {
	// Rename RAR files to match the first file's base name
	sortFiles := renameRarFilesAndSort(rarFiles)

	cp, err := rh.poolManager.GetPool()
	if err != nil {
		noteFetchError(ctx, err)
		return nil, NewNonRetryableError("no connection pool available", err)
	}

	// Extract filenames for first part detection
	fileNames := make([]string, len(sortFiles))
	for i, file := range sortFiles {
		fileNames[i] = file.Filename
	}

	// Find the first RAR part using intelligent detection
	mainRarFile, err := rh.getFirstRarPart(fileNames)
	if err != nil {
		return nil, err
	}

	rh.log.Info("Starting progressive RAR analysis",
		"main_file", mainRarFile,
		"total_parts", len(sortFiles),
		"rar_files", len(rarFiles))

	// Always use streaming approach for progressive analysis
	// Memory preload would defeat the purpose of early discovery
	return rh.analyzeRarWithStreamingProgressive(ctx, cp, sortFiles, mainRarFile, callback)
}

// analyzeRarWithStreamingProgressive analyzes RAR with progressive file discovery callbacks
func (rh *rarProcessor) analyzeRarWithStreamingProgressive(ctx context.Context, cp usenetpool.Pool, sortFiles []ParsedFile, mainRarFile string, callback FileDiscoveryCallback) ([]rarContent, error) {
	rh.log.Info("Using streaming approach for progressive RAR analysis")

	// Check for context cancellation before starting
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Create Usenet filesystem for RAR access
	ufs := NewUsenetFileSystem(ctx, cp, sortFiles, rh.maxWorkers, rh.maxCacheSizeMB)
	password := archivePassword(sortFiles)
	if password != "" {
		return rh.analyzeRarWithDecoder(ctx, ufs, sortFiles, mainRarFile, password, callback)
	}

	if rar3, err := isRar3Archive(ufs, mainRarFile); err != nil {
		return nil, err
	} else if rar3 {
		return rh.analyzeRarWithDecoder(ctx, ufs, sortFiles, mainRarFile, "", callback)
	}

	analysisStart := time.Now()

	// Check for context cancellation before volume discovery
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Use lower-level rarlist API to get progressive results
	// First, discover all RAR volumes
	volPaths, err := rarlist.DiscoverVolumesFS(ufs, mainRarFile)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// A cancelled candidate must report the cancellation, not a
			// discovery error, so the race maps it to "superseded by winner".
			return nil, ctxErr
		}
		return nil, NewNonRetryableError("failed to discover RAR volumes", err)
	}

	rh.log.Debug("Discovered RAR volumes",
		"main_file", mainRarFile,
		"volumes", len(volPaths))

	// Index volumes to build file catalog. IndexVolumesParallel itself has no
	// context awareness (external rarlist), but every read it performs goes
	// through UsenetFile.Read, which checks the candidate's ctx per call and
	// rarlist stops scheduling new work on the first error — so a cancelled
	// candidate aborts within one in-flight volume read (a ~256KB analysis
	// chunk) instead of indexing every volume to completion after the winner
	// was adopted. Errors from a cancelled index are re-normalized to the bare
	// context error so the race classifies the loser as superseded.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	volumes, err := rarlist.IndexVolumesParallel(ufs, volPaths, rh.maxWorkers)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			rh.log.Debug("RAR volume indexing aborted by context cancellation",
				"main_file", mainRarFile,
				"error", err)
			return nil, ctxErr
		}
		return nil, NewNonRetryableError("failed to index RAR volumes", err)
	}

	if len(volumes) == 0 {
		return nil, NewNonRetryableError("no RAR volumes indexed", nil)
	}

	// Aggregate files from indexed volumes, sized by the headers' data sizes.
	useHeaderPackedSizes(volumes)
	aggregatedFiles := rarlist.AggregateFiles(volumes)

	if len(aggregatedFiles) == 0 {
		return nil, NewNonRetryableError("no valid files found in RAR archive. Compressed or encrypted RARs are not supported", nil)
	}

	analysisDuration := time.Since(analysisStart)

	rh.log.Info("Successfully analyzed RAR archive via progressive streaming",
		"main_file", mainRarFile,
		"files_found", len(aggregatedFiles),
		"analysis_duration", analysisDuration)

	// Convert files progressively, calling callback for each one
	rarContents := make([]rarContent, 0, len(aggregatedFiles))

	for i, af := range aggregatedFiles {
		// A candidate cancelled after the winner was adopted must stop here:
		// the remaining metadata work is local, but it still pins the worker
		// and would let a superseded loser look like a successful resolve.
		if err := ctx.Err(); err != nil {
			rh.log.Debug("Progressive RAR analysis aborted by context cancellation",
				"main_file", mainRarFile,
				"files_converted", len(rarContents))
			return nil, err
		}

		// Convert this file to rarContent
		fileContents, err := rh.convertAggregatedFilesToRarContent([]rarlist.AggregatedFile{af}, sortFiles)
		if err != nil {
			rh.log.Warn("Failed to convert aggregated file",
				"file", af.Name,
				"index", i,
				"error", err)
			continue
		}

		if len(fileContents) == 0 {
			continue
		}

		rc := fileContents[0]
		rarContents = append(rarContents, rc)

		// Call the callback with this discovered file
		if callback != nil {
			shouldContinue := callback(rc)
			if !shouldContinue {
				rh.log.Info("Progressive analysis stopped early by callback",
					"files_discovered", len(rarContents),
					"total_files", len(aggregatedFiles))
				// Return what we have so far
				return rarContents, nil
			}
		}
	}

	return rarContents, nil
}

func archivePassword(files []ParsedFile) string {
	for _, file := range files {
		if password := strings.TrimSpace(file.Password); password != "" {
			return password
		}
	}
	return ""
}

// analyzeRarWithDecoder reads declared payload offsets and lengths for RAR3,
// and derives random-access encryption credentials for password-protected RARs.
// rarlist v1.1.4 misreads RAR3 PACK_SIZE and guesses a fixed trailer length.
func (rh *rarProcessor) analyzeRarWithDecoder(
	ctx context.Context,
	ufs fs.FS,
	rarFiles []ParsedFile,
	mainRarFile, password string,
	callback FileDiscoveryCallback,
) ([]rarContent, error) {
	rh.log.Info("Analyzing RAR archive with header-based decoder", "main_file", mainRarFile, "total_parts", len(rarFiles))

	// A cancelled candidate must not spend its remaining lifetime decrypting
	// headers: the archive analysis is the last uncancellable-looking stage
	// before adoption, and rardecode reads also go through the ctx-aware
	// UsenetFileSystem reads.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	opts := []rardecode.Option{
		rardecode.FileSystem(ufs),
		rardecode.SkipCheck,
		rardecode.ParallelRead(true),
		rardecode.MaxConcurrentVolumes(max(rh.maxWorkers, 1)),
		rardecode.Password(password),
	}
	files, err := rardecode.ListArchiveInfo(mainRarFile, opts...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewNonRetryableError("failed to analyze RAR archive headers", err)
	}
	if len(files) == 0 {
		return nil, NewNonRetryableError("no valid files found in RAR archive", nil)
	}
	for _, file := range files {
		if file.AnyEncrypted && password == "" {
			return nil, NewNonRetryableError("RAR archive requires a password", nil)
		}
		if file.Compressed || !file.AllStored {
			return nil, NewNonRetryableError(fmt.Sprintf("compressed files are not supported: %s", file.Name), nil)
		}
	}

	contents, err := rh.convertDecodedFilesToRarContent(files, rarFiles)
	if err != nil {
		return nil, NewNonRetryableError("convert RAR contents", err)
	}
	for _, content := range contents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if callback != nil && !callback(content) {
			break
		}
	}
	return contents, nil
}

func (rh *rarProcessor) convertDecodedFilesToRarContent(files []rardecode.ArchiveFileInfo, rarFiles []ParsedFile) ([]rarContent, error) {
	fileIndex := make(map[string]*ParsedFile, len(rarFiles)*2)
	for i := range rarFiles {
		file := &rarFiles[i]
		fileIndex[file.Filename] = file
		fileIndex[filepath.Base(file.Filename)] = file
	}

	contents := make([]rarContent, 0, len(files))
	for _, file := range files {
		content := rarContent{
			InternalPath: strings.ReplaceAll(file.Name, "\\", "/"),
			Filename:     filepath.Base(strings.ReplaceAll(file.Name, "\\", "/")),
			Size:         file.TotalUnpackedSize,
		}
		if len(file.Parts) > 0 {
			content.AesKey = append([]byte(nil), file.Parts[0].AesKey...)
			content.AesIV = append([]byte(nil), file.Parts[0].AesIV...)
		}
		for _, part := range file.Parts {
			if part.PackedSize <= 0 {
				continue
			}
			parsed := fileIndex[part.Path]
			if parsed == nil {
				parsed = fileIndex[filepath.Base(part.Path)]
			}
			if parsed == nil {
				return nil, fmt.Errorf("RAR part %q not found in NZB", part.Path)
			}
			sliced, covered, err := slicePartSegments(parsed.Segments, part.DataOffset, part.PackedSize)
			if err != nil {
				return nil, err
			}
			if covered != part.PackedSize {
				return nil, fmt.Errorf("RAR part %q covers %d of %d bytes", part.Path, covered, part.PackedSize)
			}
			content.Segments = append(content.Segments, sliced...)
		}
		if !file.AnyEncrypted {
			var covered int64
			for _, segment := range content.Segments {
				covered += segment.EndOffset - segment.StartOffset + 1
			}
			if covered != file.TotalUnpackedSize {
				return nil, fmt.Errorf("RAR file %q covers %d of %d bytes", file.Name, covered, file.TotalUnpackedSize)
			}
		}
		contents = append(contents, content)
	}
	return contents, nil
}
