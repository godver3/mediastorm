package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	metapb "novastream/internal/nzb/metadata/proto"
)

// processRarArchiveWithDir handles NZBs containing RAR archives and regular files in a specific virtual directory
func (proc *Processor) processRarArchiveWithDir(ctx context.Context, parsed *ParsedNzb, virtualDir string) (string, error) {
	overallStart := time.Now()

	// Create a folder named after the NZB file for multi-file imports
	nzbBaseName := strings.TrimSuffix(parsed.Filename, filepath.Ext(parsed.Filename))
	nzbVirtualDir := filepath.Join(virtualDir, nzbBaseName)
	nzbVirtualDir = strings.ReplaceAll(nzbVirtualDir, string(filepath.Separator), "/")

	// Separate RAR files from regular files
	regularFiles, rarFiles := proc.separateRarFiles(parsed.Files)

	// Filter out PAR2 files from regular files
	regularFiles, _ = proc.separatePar2Files(regularFiles)

	// Process regular files first (non-RAR files like MKV, MP4, etc.)
	if len(regularFiles) > 0 {
		proc.log.Info("Processing regular files in RAR archive NZB",
			"virtual_dir", nzbVirtualDir,
			"regular_files", len(regularFiles))

		// Create directory structure for regular files
		dirStructure := proc.analyzeDirectoryStructureWithBase(regularFiles, nzbVirtualDir)

		// Create directories first
		for _, dir := range dirStructure.directories {
			if err := proc.ensureDirectoryExists(dir.path); err != nil {
				return "", fmt.Errorf("failed to create directory %s: %w", dir.path, err)
			}
		}

		// Process each regular file
		for _, file := range regularFiles {
			parentPath, filename := proc.determineFileLocationWithBase(file, dirStructure, nzbVirtualDir)

			// Ensure parent directory exists
			if err := proc.ensureDirectoryExists(parentPath); err != nil {
				return "", fmt.Errorf("failed to create parent directory %s: %w", parentPath, err)
			}

			// Create virtual file path
			virtualPath := filepath.Join(parentPath, filename)
			virtualPath = strings.ReplaceAll(virtualPath, string(filepath.Separator), "/")

			// Create file metadata
			fileMeta := proc.metadataService.CreateFileMetadata(
				file.Size,
				parsed.Path,
				metapb.FileStatus_FILE_STATUS_HEALTHY,
				file.Segments,
				file.Encryption,
				file.Password,
				file.Salt,
			)

			// Write file metadata to disk
			if err := proc.metadataService.WriteFileMetadata(virtualPath, fileMeta); err != nil {
				return "", fmt.Errorf("failed to write metadata for regular file %s: %w", filename, err)
			}

			proc.log.Debug("Created metadata for regular file",
				"file", filename,
				"virtual_path", virtualPath,
				"size", file.Size)
		}

		proc.log.Info("Successfully processed regular files",
			"virtual_dir", nzbVirtualDir,
			"files_processed", len(regularFiles))
	}

	// Process RAR archives if any exist
	if len(rarFiles) > 0 {
		// RAR content will be extracted directly into nzbVirtualDir
		// No need for another nested directory with the same name
		rarDirPath := nzbVirtualDir

		proc.log.Info("Processing RAR archive with progressive content analysis",
			"archive", nzbBaseName,
			"parts", len(rarFiles),
			"rar_dir", rarDirPath)

		// Track if we've found the first video file for early availability
		firstVideoFound := false
		var firstVideoPath string
		var videos []importedVideo     // content videos from archives
		videoSets := map[string]bool{} // archives that hold a content video

		// Collect nested RAR files for recursive processing
		var nestedRarContents []rarContent

		// Analyze RAR content using progressive analysis with callback
		analysisStart := time.Now()
		rarContents, err := proc.rarProcessor.AnalyzeRarContentFromNzbProgressive(ctx, rarFiles, func(rc rarContent) bool {
			// Skip directories
			if rc.IsDirectory {
				proc.log.Debug("Skipping directory in RAR archive", "path", rc.InternalPath)
				return true // Continue analysis
			}

			// Check if this is a nested RAR file - collect for later processing
			if proc.isRarFile(rc.Filename) {
				proc.log.Info("Found nested RAR file inside archive",
					"file", rc.Filename,
					"internal_path", rc.InternalPath,
					"size", rc.Size,
					"segments", len(rc.Segments))
				nestedRarContents = append(nestedRarContents, rc)
				return true // Continue analysis - don't create metadata for nested RARs
			}

			// Check if this is a video file
			isVideo := proc.isVideoFile(rc.Filename)

			// Determine the virtual file path for this extracted file
			virtualFilePath := filepath.Join(rarDirPath, rc.ArchiveSet, rc.InternalPath)
			virtualFilePath = strings.ReplaceAll(virtualFilePath, string(filepath.Separator), "/")

			// Ensure parent directory exists for nested files
			if err := proc.ensureDirectoryExists(filepath.Dir(virtualFilePath)); err != nil {
				proc.log.Warn("Failed to create parent directory for RAR file",
					"file", rc.Filename,
					"error", err)
				return true // Continue analysis
			}

			// Create file metadata
			fileMeta := proc.rarProcessor.CreateFileMetadataFromRarContent(rc, parsed.Path)

			// Write file metadata to disk
			if err := proc.metadataService.WriteFileMetadata(virtualFilePath, fileMeta); err != nil {
				proc.log.Warn("Failed to write metadata for RAR file",
					"file", rc.Filename,
					"error", err)
				return true // Continue analysis
			}

			proc.log.Info("Created metadata for RAR extracted file",
				"file", rc.Filename,
				"internal_path", rc.InternalPath,
				"virtual_path", virtualFilePath,
				"size", rc.Size,
				"is_video", isVideo,
				"segments", len(rc.Segments))

			// If this is the first content video file, mark it for early playback.
			// Samples and extras are still materialized, but must never become the
			// path returned to playback.
			if isVideo && proc.isContentVideoPath(rc.InternalPath) {
				videos = append(videos, importedVideo{path: filepath.Join(rc.ArchiveSet, rc.InternalPath), size: rc.Size})
				videoSets[rc.ArchiveSet] = true
				if !firstVideoFound {
					firstVideoFound = true
					firstVideoPath = virtualFilePath
					proc.log.Info("First video file discovered - playback can start",
						"file", rc.Filename,
						"path", virtualFilePath,
						"size", rc.Size)
				}
			}

			return true // Continue analyzing remaining files
		})

		var broken *brokenArchivesError
		if err != nil && !errors.As(err, &broken) {
			proc.log.Error("Failed to analyze RAR archive content",
				"archive", nzbBaseName,
				"error", err)

			return "", err
		}
		var lost []archiveFailure
		if broken != nil {
			proc.log.Warn("Some RAR archives of the release are broken",
				"archive", nzbBaseName,
				"error", broken)
			lost = broken.failures
		}

		proc.log.Info("Successfully analyzed RAR archive content",
			"archive", nzbBaseName,
			"files_in_archive", len(rarContents),
			"nested_rar_files", len(nestedRarContents),
			"first_video_found", firstVideoFound,
			"first_video_path", firstVideoPath,
			"analysis_duration", time.Since(analysisStart))

		// Process the nested RAR archives of every archive that holds no video itself
		for len(nestedRarContents) > 0 {
			set := nestedRarContents[0].ArchiveSet
			var inSet, others []rarContent
			for _, rc := range nestedRarContents {
				if rc.ArchiveSet == set {
					inSet = append(inSet, rc)
				} else {
					others = append(others, rc)
				}
			}
			nestedRarContents = others
			if videoSets[set] {
				continue
			}

			nestedDirPath := strings.ReplaceAll(filepath.Join(rarDirPath, set), string(filepath.Separator), "/")
			proc.log.Info("Processing nested RAR archives",
				"nested_rar_count", len(inSet),
				"rar_dir", nestedDirPath)

			nestedVideoPath, nestedVideos, nestedErr := proc.processNestedRarArchives(ctx, inSet, nestedDirPath, parsed.Path)
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if nestedErr != nil {
				proc.log.Warn("Failed to process nested RAR archives",
					"error", nestedErr)
				lost = append(lost, nestedFailures(set, inSet, nestedErr)...)
			}
			for _, video := range nestedVideos {
				video.path = filepath.Join(set, video.path)
				videos = append(videos, video)
			}
			if nestedVideoPath != "" && !firstVideoFound {
				firstVideoFound = true
				firstVideoPath = nestedVideoPath
				proc.log.Info("Found video file in nested RAR archive",
					"video_path", firstVideoPath)
			}
		}

		lacksEpisodes, err := weighLostArchives(lost, append(proc.contentVideos(regularFiles), videos...))
		if err != nil {
			return "", err
		}
		parsed.retryable = lacksEpisodes && mayPass(lost)

		proc.log.Info("Completed RAR archive metadata materialization",
			"archive", nzbBaseName,
			"files_processed", len(rarContents),
			"total_duration", time.Since(overallStart))

		proc.log.Info("Successfully processed RAR archive with progressive analysis",
			"archive", nzbBaseName,
			"files_processed", len(rarContents))

		// A multi-video archive needs downstream selection hints (for example,
		// S01E01) to choose the right file. Returning whichever entry the RAR
		// reader discovered first makes season-pack playback nondeterministic.
		// The same goes for the one episode left of a pack with a broken
		// archive: it need not be the one that was asked for.
		if len(videos) > 1 || lacksEpisodes {
			proc.log.Info("Returning archive directory for multi-video selection",
				"nzb_virtual_dir", nzbVirtualDir,
				"content_video_count", len(videos))
			return nzbVirtualDir, nil
		}

		// Single-video archives can still bypass an unnecessary directory scan.
		if firstVideoFound && firstVideoPath != "" {
			proc.log.Info("Returning first video file path for immediate playback",
				"video_path", firstVideoPath,
				"nzb_virtual_dir", nzbVirtualDir)
			return firstVideoPath, nil
		}
	}

	proc.log.Info("Returning storage path from RAR processing",
		"nzb_virtual_dir", nzbVirtualDir,
		"regular_files", len(regularFiles),
		"rar_files", len(rarFiles))

	return nzbVirtualDir, nil
}

// DirectoryStructure represents the analyzed directory structure
type DirectoryStructure struct {
	directories []DirectoryInfo
	commonRoot  string
}

// DirectoryInfo represents information about a directory
type DirectoryInfo struct {
	path   string
	name   string
	parent *string
}

// determineFileLocationWithBase determines where a file should be placed in the virtual structure within a base directory
func (proc *Processor) determineFileLocationWithBase(file ParsedFile, _ *DirectoryStructure, baseDir string) (parentPath, filename string) {
	dir := filepath.Dir(file.Filename)
	name := filepath.Base(file.Filename)

	if dir == "." || dir == "/" {
		return baseDir, name
	}

	virtualPath := filepath.Join(baseDir, dir)
	virtualPath = strings.ReplaceAll(virtualPath, string(filepath.Separator), "/")
	return virtualPath, name
}

// analyzeDirectoryStructureWithBase analyzes files to determine directory structure within a base directory
func (proc *Processor) analyzeDirectoryStructureWithBase(files []ParsedFile, baseDir string) *DirectoryStructure {
	// Simple implementation: group files by common prefixes in their filenames within the base directory
	pathMap := make(map[string]bool)

	for _, file := range files {
		dir := filepath.Dir(file.Filename)
		if dir != "." && dir != "/" {
			// Add the directory path within the base directory
			virtualPath := filepath.Join(baseDir, dir)
			virtualPath = strings.ReplaceAll(virtualPath, string(filepath.Separator), "/")
			pathMap[virtualPath] = true
		}
	}

	var dirs []DirectoryInfo
	for path := range pathMap {
		parent := filepath.Dir(path)
		if parent == "." || parent == "/" {
			parent = baseDir
		}

		dirs = append(dirs, DirectoryInfo{
			path:   path,
			name:   filepath.Base(path),
			parent: stringPtr(parent),
		})
	}

	return &DirectoryStructure{
		directories: dirs,
		commonRoot:  baseDir,
	}
}

// calculateVirtualDirectory determines the virtual directory path based on NZB file location relative to watch root
func (proc *Processor) calculateVirtualDirectory(nzbPath, relativePath string) string {
	// Check if this is a queue item (temp directory NZB)
	if strings.Contains(nzbPath, "/novastream-nzbs/") || strings.Contains(nzbPath, "\\novastream-nzbs\\") {
		// For queue items, use root directory and let the playback service use storage_path
		return "/"
	}

	if relativePath == "" {
		// No watch root specified, place in root directory
		return "/"
	}

	// Clean paths for consistent comparison
	nzbPath = filepath.Clean(nzbPath)
	relativePath = filepath.Clean(relativePath)

	// Get relative path from watch root to NZB file
	relPath, err := filepath.Rel(relativePath, nzbPath)
	if err != nil {
		// If we can't get relative path, default to root
		return "/"
	}

	// Get directory of NZB file (without filename)
	relDir := filepath.Dir(relPath)

	// Convert to virtual path
	if relDir == "." || relDir == "" {
		// NZB is directly in watch root
		return "/"
	}

	// Ensure virtual path starts with / and uses forward slashes
	virtualPath := "/" + strings.ReplaceAll(relDir, string(filepath.Separator), "/")
	return filepath.Clean(virtualPath)
}

// ensureDirectoryExists creates directory structure in the metadata filesystem
func (proc *Processor) ensureDirectoryExists(virtualDir string) error {
	if virtualDir == "/" {
		// Root directory always exists
		return nil
	}

	// Get the actual filesystem path for this virtual directory
	metadataDir := proc.metadataService.GetMetadataDirectoryPath(virtualDir)

	// Create the directory structure using os.MkdirAll
	if err := os.MkdirAll(metadataDir, 0755); err != nil {
		return fmt.Errorf("failed to create metadata directory %s: %w", metadataDir, err)
	}

	return nil
}

// Helper function to create string pointer
func stringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// isPar2File checks if a filename is a PAR2 repair file
func (proc *Processor) isPar2File(filename string) bool {
	lower := strings.ToLower(filename)
	return strings.HasSuffix(lower, ".par2")
}

// separatePar2Files separates PAR2 files from regular files
func (proc *Processor) separatePar2Files(files []ParsedFile) ([]ParsedFile, []ParsedFile) {
	var regularFiles []ParsedFile
	var par2Files []ParsedFile

	for _, file := range files {
		if proc.isPar2File(file.Filename) {
			par2Files = append(par2Files, file)
		} else {
			regularFiles = append(regularFiles, file)
		}
	}

	return regularFiles, par2Files
}

// separateRarFiles separates RAR files from regular files
func (proc *Processor) separateRarFiles(files []ParsedFile) ([]ParsedFile, []ParsedFile) {
	var regularFiles []ParsedFile
	var rarFiles []ParsedFile

	for _, file := range files {
		if file.IsRarArchive {
			rarFiles = append(rarFiles, file)
		} else {
			regularFiles = append(regularFiles, file)
		}
	}

	return regularFiles, rarFiles
}

// processStrmFileWithDir handles STRM files (single file from NXG link) in a specific virtual directory
func (proc *Processor) processStrmFileWithDir(_ context.Context, parsed *ParsedNzb, virtualDir string) (string, error) {
	if len(parsed.Files) != 1 {
		return "", NewNonRetryableError(fmt.Sprintf("STRM file should contain exactly one file, got %d", len(parsed.Files)), nil)
	}

	file := parsed.Files[0]

	// Create the directory structure if needed
	if err := proc.ensureDirectoryExists(virtualDir); err != nil {
		return "", fmt.Errorf("failed to create directory structure: %w", err)
	}

	// Create virtual file path
	virtualFilePath := filepath.Join(virtualDir, file.Filename)
	virtualFilePath = strings.ReplaceAll(virtualFilePath, string(filepath.Separator), "/")

	// Create file metadata using simplified schema
	fileMeta := proc.metadataService.CreateFileMetadata(
		file.Size,
		parsed.Path,
		metapb.FileStatus_FILE_STATUS_HEALTHY,
		file.Segments,
		file.Encryption,
		file.Password,
		file.Salt,
	)

	// Write file metadata to disk
	if err := proc.metadataService.WriteFileMetadata(virtualFilePath, fileMeta); err != nil {
		return "", fmt.Errorf("failed to write metadata for STRM file %s: %w", file.Filename, err)
	}

	proc.log.Info("Successfully processed STRM file",
		"file", file.Filename,
		"virtual_path", virtualFilePath,
		"size", file.Size,
		"segments", len(file.Segments))

	return virtualDir, nil
}
