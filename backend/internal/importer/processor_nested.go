package importer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	metapb "novastream/internal/nzb/metadata/proto"
)

// isVideoFile checks if a filename has a common video extension
func (proc *Processor) isVideoFile(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	videoExtensions := []string{
		".mkv", ".mp4", ".avi", ".mov", ".wmv", ".flv", ".webm",
		".m4v", ".mpg", ".mpeg", ".m2ts", ".ts", ".vob", ".ogv",
	}
	for _, videoExt := range videoExtensions {
		if ext == videoExt {
			return true
		}
	}
	return false
}

// isContentVideoPath reports whether an archive entry is eligible to be
// returned as the immediate playback target. Non-content videos are still
// materialized so they remain available when browsing the archive.
func (proc *Processor) isContentVideoPath(internalPath string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(internalPath)), "\\", "/")
	base := filepath.Base(normalized)
	if !proc.isVideoFile(base) {
		return false
	}

	return !isNonContentArchivePath(normalized)
}

// contentVideos returns the playable videos among the posted files.
func (proc *Processor) contentVideos(files []ParsedFile) []importedVideo {
	var videos []importedVideo
	for _, file := range files {
		if proc.isContentVideoPath(file.Filename) {
			videos = append(videos, importedVideo{path: file.Filename, size: file.Size})
		}
	}
	return videos
}

func isNonContentArchivePath(internalPath string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(internalPath)), "\\", "/")
	base := filepath.Base(normalized)
	nonContentMarkers := []string{"sample", "extras", "trailer", "featurette", "bonus", "promo"}
	for _, marker := range nonContentMarkers {
		if strings.Contains(base, marker) {
			return true
		}
	}

	for _, component := range strings.Split(normalized, "/") {
		switch component {
		case "sample", "samples", "extra", "extras", "trailer", "trailers",
			"featurette", "featurettes", "bonus", "promo", "promos":
			return true
		}
	}

	return false
}

// isRarFile checks if a filename is a RAR archive volume. The previous
// hand-rolled check only matched single-digit ".r0"-".r9", so a nested scene
// set (.rar + .r00...) was half-detected: the .rar went to nested processing
// alone while its .r00+ volumes were materialized as plain files, leaving an
// import with no playable video.
func (proc *Processor) isRarFile(filename string) bool {
	return nestedRarVolumePattern.MatchString(strings.TrimSpace(filename))
}

// processNestedRarArchives handles RAR files found inside another RAR archive.
// It returns the virtual path of the first content video and all of them, along
// with a *brokenArchivesError if only some of several nested archives are usable.
func (proc *Processor) processNestedRarArchives(ctx context.Context, nestedRarContents []rarContent, rarDirPath string, sourceNzbPath string) (string, []importedVideo, error) {
	if len(nestedRarContents) == 0 {
		return "", nil, nil
	}

	// Convert rarContent to ParsedFile format for the RAR processor
	nestedRarFiles := make([]ParsedFile, len(nestedRarContents))
	for i, rc := range nestedRarContents {
		nestedRarFiles[i] = ParsedFile{
			// The whole path: archives in different folders may share their names.
			Filename:     rc.InternalPath,
			Size:         rc.Size,
			Segments:     rc.Segments,
			IsRarArchive: true,
		}
	}

	proc.log.Info("Processing nested RAR archive",
		"parts", len(nestedRarFiles),
		"rar_dir", rarDirPath)

	// Track the video files we find
	var firstVideoPath string
	var videos []importedVideo

	// Analyze the nested RAR content
	nestedContents, err := proc.rarProcessor.AnalyzeRarContentFromNzbProgressive(ctx, nestedRarFiles, func(rc rarContent) bool {
		// Skip directories
		if rc.IsDirectory {
			proc.log.Debug("Skipping directory in nested RAR archive", "path", rc.InternalPath)
			return true
		}

		// Check if this is yet another nested RAR (prevent infinite recursion - max 2 levels)
		if proc.isRarFile(rc.Filename) {
			proc.log.Warn("Found deeply nested RAR file (3+ levels) - skipping to prevent infinite recursion",
				"file", rc.Filename,
				"internal_path", rc.InternalPath)
			return true
		}

		// Check if this is a video file
		isVideo := proc.isVideoFile(rc.Filename)

		// Determine the virtual file path for this extracted file
		virtualFilePath := filepath.Join(rarDirPath, rc.ArchiveSet, rc.InternalPath)
		virtualFilePath = strings.ReplaceAll(virtualFilePath, string(filepath.Separator), "/")

		// Ensure parent directory exists for nested files
		if err := proc.ensureDirectoryExists(filepath.Dir(virtualFilePath)); err != nil {
			proc.log.Warn("Failed to create parent directory for nested RAR file",
				"file", rc.Filename,
				"error", err)
			return true
		}

		// Create file metadata
		fileMeta := proc.rarProcessor.CreateFileMetadataFromRarContent(rc, sourceNzbPath)

		// Write file metadata to disk
		if err := proc.metadataService.WriteFileMetadata(virtualFilePath, fileMeta); err != nil {
			proc.log.Warn("Failed to write metadata for nested RAR file",
				"file", rc.Filename,
				"error", err)
			return true
		}

		proc.log.Info("Created metadata for nested RAR extracted file",
			"file", rc.Filename,
			"internal_path", rc.InternalPath,
			"virtual_path", virtualFilePath,
			"size", rc.Size,
			"is_video", isVideo,
			"segments", len(rc.Segments))

		// If this is the first content video file, mark it.
		if isVideo && proc.isContentVideoPath(rc.InternalPath) {
			videos = append(videos, importedVideo{path: filepath.Join(rc.ArchiveSet, rc.InternalPath), size: rc.Size})
			if firstVideoPath == "" {
				firstVideoPath = virtualFilePath
				proc.log.Info("First video file discovered in nested RAR - playback can start",
					"file", rc.Filename,
					"path", virtualFilePath,
					"size", rc.Size)
			}
		}

		return true
	})

	if err != nil {
		err = fmt.Errorf("failed to analyze nested RAR archive: %w", err)
	}

	proc.log.Info("Processed nested RAR archive",
		"files_in_archive", len(nestedContents),
		"videos_found", len(videos))

	return firstVideoPath, videos, err
}

// separate7zFiles separates 7z files from regular files
func (proc *Processor) separate7zFiles(files []ParsedFile) ([]ParsedFile, []ParsedFile) {
	var regularFiles []ParsedFile
	var szFiles []ParsedFile

	for _, file := range files {
		if file.Is7zArchive {
			szFiles = append(szFiles, file)
		} else {
			regularFiles = append(regularFiles, file)
		}
	}

	return regularFiles, szFiles
}

// process7zArchiveWithDir handles NZBs containing 7z archives and regular files in a specific virtual directory
func (proc *Processor) process7zArchiveWithDir(ctx context.Context, parsed *ParsedNzb, virtualDir string) (string, error) {
	overallStart := time.Now()

	// Create a folder named after the NZB file for multi-file imports
	nzbBaseName := strings.TrimSuffix(parsed.Filename, filepath.Ext(parsed.Filename))
	nzbVirtualDir := filepath.Join(virtualDir, nzbBaseName)
	nzbVirtualDir = strings.ReplaceAll(nzbVirtualDir, string(filepath.Separator), "/")

	// Separate 7z files from regular files
	regularFiles, szFiles := proc.separate7zFiles(parsed.Files)

	// Filter out PAR2 files from regular files
	regularFiles, _ = proc.separatePar2Files(regularFiles)

	// Process regular files first (non-7z files like MKV, MP4, etc.)
	if len(regularFiles) > 0 {
		proc.log.Info("Processing regular files in 7z archive NZB",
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

	// Process 7z archives if any exist
	if len(szFiles) > 0 {
		// 7z content will be extracted directly into nzbVirtualDir
		szDirPath := nzbVirtualDir

		proc.log.Info("Processing 7z archive with progressive content analysis",
			"archive", nzbBaseName,
			"parts", len(szFiles),
			"sz_dir", szDirPath)

		// Track if we've found the first video file for early availability
		firstVideoFound := false
		var firstVideoPath string
		var videos []importedVideo // content videos from archives

		// Analyze 7z content using progressive analysis with callback
		analysisStart := time.Now()
		szContents, err := proc.sevenZipProcessor.Analyze7zContentFromNzbProgressive(ctx, szFiles, func(sc sevenZipContent) bool {
			// Skip directories
			if sc.IsDirectory {
				proc.log.Debug("Skipping directory in 7z archive", "path", sc.InternalPath)
				return true // Continue analysis
			}

			// Check if this is a video file
			isVideo := proc.isVideoFile(sc.Filename)

			// Determine the virtual file path for this extracted file
			virtualFilePath := filepath.Join(szDirPath, sc.ArchiveSet, sc.InternalPath)
			virtualFilePath = strings.ReplaceAll(virtualFilePath, string(filepath.Separator), "/")

			// Ensure parent directory exists for nested files
			if err := proc.ensureDirectoryExists(filepath.Dir(virtualFilePath)); err != nil {
				proc.log.Warn("Failed to create parent directory for 7z file",
					"file", sc.Filename,
					"error", err)
				return true // Continue analysis
			}

			// Create file metadata
			fileMeta := proc.sevenZipProcessor.CreateFileMetadataFrom7zContent(sc, parsed.Path)

			// Write file metadata to disk
			if err := proc.metadataService.WriteFileMetadata(virtualFilePath, fileMeta); err != nil {
				proc.log.Warn("Failed to write metadata for 7z file",
					"file", sc.Filename,
					"error", err)
				return true // Continue analysis
			}

			proc.log.Info("Created metadata for 7z extracted file",
				"file", sc.Filename,
				"internal_path", sc.InternalPath,
				"virtual_path", virtualFilePath,
				"size", sc.Size,
				"is_video", isVideo,
				"segments", len(sc.Segments))

			// If this is the first content video file, mark it for early playback.
			// Samples and extras remain indexed but cannot be selected.
			if isVideo && proc.isContentVideoPath(sc.InternalPath) {
				videos = append(videos, importedVideo{path: filepath.Join(sc.ArchiveSet, sc.InternalPath), size: sc.Size})
				if !firstVideoFound {
					firstVideoFound = true
					firstVideoPath = virtualFilePath
					proc.log.Info("First video file discovered - playback can start",
						"file", sc.Filename,
						"path", virtualFilePath,
						"size", sc.Size)
				}
			}

			return true // Continue analyzing remaining files
		})

		var broken *brokenArchivesError
		if err != nil && !errors.As(err, &broken) {
			proc.log.Error("Failed to analyze 7z archive content",
				"archive", nzbBaseName,
				"error", err)

			return "", err
		}
		lacksEpisodes := false
		if broken != nil {
			proc.log.Warn("Some 7z archives of the release are broken",
				"archive", nzbBaseName,
				"error", broken)
			lacksEpisodes, err = weighLostArchives(broken.failures, append(proc.contentVideos(regularFiles), videos...))
			if err != nil {
				return "", err
			}
			parsed.retryable = lacksEpisodes && mayPass(broken.failures)
		}

		proc.log.Info("Successfully analyzed 7z archive content",
			"archive", nzbBaseName,
			"files_in_archive", len(szContents),
			"first_video_found", firstVideoFound,
			"first_video_path", firstVideoPath,
			"analysis_duration", time.Since(analysisStart))

		proc.log.Info("Completed 7z archive metadata materialization",
			"archive", nzbBaseName,
			"files_processed", len(szContents),
			"total_duration", time.Since(overallStart))

		proc.log.Info("Successfully processed 7z archive with progressive analysis",
			"archive", nzbBaseName,
			"files_processed", len(szContents))

		// The one episode left of a pack with a broken archive need not be the
		// one that was asked for, so that takes a selection too.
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

	proc.log.Info("Returning storage path from 7z processing",
		"nzb_virtual_dir", nzbVirtualDir,
		"regular_files", len(regularFiles),
		"sz_files", len(szFiles))

	return nzbVirtualDir, nil
}
