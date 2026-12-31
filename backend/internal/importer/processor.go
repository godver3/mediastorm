package importer

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"novastream/config"
	"novastream/internal/nzb/metadata"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/pool"
)

// Processor handles the processing and storage of parsed NZB files using metadata storage
type Processor struct {
	parser            *Parser
	strmParser        *StrmParser
	metadataService   *metadata.MetadataService
	rarProcessor      RarProcessor
	sevenZipProcessor SevenZipProcessor
	poolManager       pool.Manager // Pool manager for dynamic pool access
	configGetter      config.ConfigGetter
	log               *slog.Logger
	rarMaxWorkers     int
	rarMaxCacheSizeMB int
	rarMemoryPreload  bool
	rarMaxMemoryGB    int
	rarConfigMu       sync.RWMutex

	// Pre-compiled regex patterns for RAR file sorting
	rarPartPattern    *regexp.Regexp // pattern.part###.rar
	rarRPattern       *regexp.Regexp // pattern.r### or pattern.r##
	rarNumericPattern *regexp.Regexp // pattern.### (numeric extensions)
}

// NewProcessor creates a new NZB processor using metadata storage
func NewProcessor(metadataService *metadata.MetadataService, poolManager pool.Manager, configGetter config.ConfigGetter) *Processor {
	maxWorkers := 40
	maxCacheSizeMB := 128
	enableMemoryPreload := false
	maxMemoryGB := 8

	parser := NewParser(poolManager)

	if configGetter != nil {
		if cfg := configGetter(); cfg != nil {
			if cfg.Import.RarMaxWorkers > 0 {
				maxWorkers = cfg.Import.RarMaxWorkers
			}
			if cfg.Import.RarMaxCacheSizeMB > 0 {
				maxCacheSizeMB = cfg.Import.RarMaxCacheSizeMB
			}
			enableMemoryPreload = cfg.Import.RarEnableMemoryPreload
			if cfg.Import.RarMaxMemoryGB > 0 {
				maxMemoryGB = cfg.Import.RarMaxMemoryGB
			}
			parser.SetConcurrency(cfg.Import.UsenetMaxConcurrentFileParsers, cfg.Import.UsenetParserShareDivisor)
		}
	}

	p := &Processor{
		parser:            parser,
		strmParser:        NewStrmParser(),
		metadataService:   metadataService,
		poolManager:       poolManager,
		configGetter:      configGetter,
		rarMaxWorkers:     maxWorkers,
		rarMaxCacheSizeMB: maxCacheSizeMB,
		rarMemoryPreload:  enableMemoryPreload,
		rarMaxMemoryGB:    maxMemoryGB,
		log:               slog.Default().With("component", "nzb-processor"),

		// Initialize pre-compiled regex patterns for RAR file sorting
		rarPartPattern:    regexp.MustCompile(`^(.+)\.part(\d+)\.rar$`), // filename.part001.rar
		rarRPattern:       regexp.MustCompile(`^(.+)\.r(\d+)$`),         // filename.r00, filename.r01
		rarNumericPattern: regexp.MustCompile(`^(.+)\.(\d+)$`),          // filename.001, filename.002
	}

	p.rarProcessor = NewRarProcessorWithConfig(poolManager, maxWorkers, maxCacheSizeMB, enableMemoryPreload, maxMemoryGB)
	p.sevenZipProcessor = NewSevenZipProcessorWithConfig(poolManager, maxWorkers, maxCacheSizeMB, enableMemoryPreload, maxMemoryGB)

	return p
}

// completenessCheckEnabled reports whether PAR2 completeness verification is turned on.
func (proc *Processor) completenessCheckEnabled() bool {
	if proc.configGetter == nil {
		return false
	}
	cfg := proc.configGetter()
	return cfg != nil && cfg.Import.VerifyPar2Completeness
}

func (proc *Processor) ensureRarProcessorConfig() {
	if proc.configGetter == nil {
		return
	}

	cfg := proc.configGetter()
	if cfg == nil {
		return
	}

	desiredWorkers := cfg.Import.RarMaxWorkers
	if desiredWorkers <= 0 {
		desiredWorkers = 20
	}

	desiredCache := cfg.Import.RarMaxCacheSizeMB
	if desiredCache <= 0 {
		desiredCache = 128
	}

	desiredMemoryPreload := cfg.Import.RarEnableMemoryPreload
	desiredMaxMemoryGB := cfg.Import.RarMaxMemoryGB
	if desiredMaxMemoryGB <= 0 {
		desiredMaxMemoryGB = 8
	}

	proc.rarConfigMu.RLock()
	currentWorkers := proc.rarMaxWorkers
	currentCache := proc.rarMaxCacheSizeMB
	currentMemoryPreload := proc.rarMemoryPreload
	currentMaxMemoryGB := proc.rarMaxMemoryGB
	proc.rarConfigMu.RUnlock()

	needsUpdate := desiredWorkers != currentWorkers ||
		desiredCache != currentCache ||
		desiredMemoryPreload != currentMemoryPreload ||
		desiredMaxMemoryGB != currentMaxMemoryGB

	if needsUpdate {
		proc.rarConfigMu.Lock()
		defer proc.rarConfigMu.Unlock()

		// Re-check inside the lock in case another goroutine already updated.
		if desiredWorkers == proc.rarMaxWorkers &&
			desiredCache == proc.rarMaxCacheSizeMB &&
			desiredMemoryPreload == proc.rarMemoryPreload &&
			desiredMaxMemoryGB == proc.rarMaxMemoryGB {
			return
		}

		proc.rarProcessor = NewRarProcessorWithConfig(proc.poolManager, desiredWorkers, desiredCache, desiredMemoryPreload, desiredMaxMemoryGB)
		proc.sevenZipProcessor = NewSevenZipProcessorWithConfig(proc.poolManager, desiredWorkers, desiredCache, desiredMemoryPreload, desiredMaxMemoryGB)
		proc.rarMaxWorkers = desiredWorkers
		proc.rarMaxCacheSizeMB = desiredCache
		proc.rarMemoryPreload = desiredMemoryPreload
		proc.rarMaxMemoryGB = desiredMaxMemoryGB
	}
}

// ProcessNzbFile processes an NZB or STRM file maintaining the folder structure relative to relative path
func (proc *Processor) ProcessNzbFile(ctx context.Context, filePath, relativePath string) (string, error) {
	storagePath, _, err := proc.importNzbFile(ctx, filePath, relativePath)
	return storagePath, err
}

// importNzbFile is ProcessNzbFile that also reports whether another import of
// the file may hold more, because an archive was left out or not recognized for
// a reason that may pass.
func (proc *Processor) importNzbFile(ctx context.Context, filePath, relativePath string) (storagePath string, retryable bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Check for context cancellation before starting
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	default:
	}

	proc.ensureRarProcessorConfig()

	// Open and parse the file
	file, err := os.Open(filePath)
	if err != nil {
		return "", false, NewNonRetryableError("failed to open file", err)
	}
	defer file.Close()

	var parsed *ParsedNzb

	// Determine file type and parse accordingly
	if strings.HasSuffix(strings.ToLower(filePath), ".strm") {
		parsed, err = proc.strmParser.ParseStrmFile(file, filePath)
		if err != nil {
			return "", false, NewNonRetryableError("failed to parse STRM file", err)
		}

		// Validate the parsed STRM
		if err := proc.strmParser.ValidateStrmFile(parsed); err != nil {
			return "", false, NewNonRetryableError("STRM validation failed", err)
		}
	} else {
		parsed, err = proc.parser.ParseFileWithContext(ctx, file, filePath)
		if err != nil {
			// Check if this was a context cancellation
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			return "", false, NewNonRetryableError("failed to parse NZB file", err)
		}

		// Validate the parsed NZB
		if err := proc.parser.ValidateNzb(parsed); err != nil {
			return "", false, NewNonRetryableError("NZB validation failed", err)
		}
	}

	// Check for context cancellation after parsing
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	default:
	}

	// Calculate the relative virtual directory path for this file
	virtualDir := proc.calculateVirtualDirectory(filePath, relativePath)

	proc.log.Info("Processing file",
		"file_path", filePath,
		"virtual_dir", virtualDir,
		"type", parsed.Type,
		"total_size", parsed.TotalSize,
		"files", len(parsed.Files))

	// Check for context cancellation before expensive processing
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	default:
	}

	// Fail fast on structurally-incomplete releases using PAR2's recovery-set manifest,
	// before the costly RAR volume indexing. Opt-in via config; fail-open by design.
	if proc.completenessCheckEnabled() {
		if problems := proc.verifyPar2Completeness(ctx, parsed); len(problems) > 0 {
			proc.log.Warn("rejecting incomplete release (par2 completeness)",
				"file_path", filePath, "problems", strings.Join(problems, "; "))
			return "", false, NewNonRetryableError(
				fmt.Sprintf("incomplete release: %s", strings.Join(problems, "; ")), nil)
		}
	}

	storagePath, err = proc.processParsed(ctx, parsed, virtualDir)
	return storagePath, parsed.retryable || mayLackArchives(parsed.Files), err
}

// processParsed stores the files of a parsed release, depending on its type.
func (proc *Processor) processParsed(ctx context.Context, parsed *ParsedNzb, virtualDir string) (string, error) {
	switch parsed.Type {
	case NzbTypeSingleFile:
		return proc.processSingleFileWithDir(ctx, parsed, virtualDir)
	case NzbTypeMultiFile:
		return proc.processMultiFileWithDir(ctx, parsed, virtualDir)
	case NzbTypeRarArchive:
		return proc.processRarArchiveWithDir(ctx, parsed, virtualDir)
	case NzbType7zArchive:
		return proc.process7zArchiveWithDir(ctx, parsed, virtualDir)
	case NzbTypeStrm:
		return proc.processStrmFileWithDir(ctx, parsed, virtualDir)
	default:
		return "", NewNonRetryableError(fmt.Sprintf("unknown file type: %s", parsed.Type), nil)
	}
}

// processSingleFileWithDir handles NZBs with a single file in a specific virtual directory
func (proc *Processor) processSingleFileWithDir(_ context.Context, parsed *ParsedNzb, virtualDir string) (string, error) {
	regularFiles, _ := proc.separatePar2Files(parsed.Files)

	file := regularFiles[0] // Single file NZB, take the first regular file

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
		return "", fmt.Errorf("failed to write metadata for single file %s: %w", file.Filename, err)
	}

	// Store additional metadata if needed
	if len(file.Groups) > 0 {
		proc.log.Debug("Groups metadata", "file", file.Filename, "groups", strings.Join(file.Groups, ","))
	}

	proc.log.Info("Successfully processed single file NZB",
		"file", file.Filename,
		"virtual_path", virtualFilePath,
		"size", file.Size)

	return virtualFilePath, nil
}

// processMultiFileWithDir handles NZBs with multiple files in a specific virtual directory
func (proc *Processor) processMultiFileWithDir(_ context.Context, parsed *ParsedNzb, virtualDir string) (string, error) {
	// Create a folder named after the NZB file for multi-file imports
	nzbBaseName := strings.TrimSuffix(parsed.Filename, filepath.Ext(parsed.Filename))
	nzbVirtualDir := filepath.Join(virtualDir, nzbBaseName)
	nzbVirtualDir = strings.ReplaceAll(nzbVirtualDir, string(filepath.Separator), "/")

	// Create directory structure based on common path prefixes within the NZB virtual directory
	dirStructure := proc.analyzeDirectoryStructureWithBase(parsed.Files, nzbVirtualDir)

	// Create directories first using real filesystem
	for _, dir := range dirStructure.directories {
		if err := proc.ensureDirectoryExists(dir.path); err != nil {
			return "", fmt.Errorf("failed to create directory %s: %w", dir.path, err)
		}
	}

	regularFiles, _ := proc.separatePar2Files(parsed.Files)

	// Create file entries
	for _, file := range regularFiles {
		parentPath, filename := proc.determineFileLocationWithBase(file, dirStructure, nzbVirtualDir)

		// Ensure parent directory exists
		if err := proc.ensureDirectoryExists(parentPath); err != nil {
			return "", fmt.Errorf("failed to create parent directory %s: %w", parentPath, err)
		}

		// Create virtual file path
		virtualPath := filepath.Join(parentPath, filename)
		virtualPath = strings.ReplaceAll(virtualPath, string(filepath.Separator), "/")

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
		if err := proc.metadataService.WriteFileMetadata(virtualPath, fileMeta); err != nil {
			return "", fmt.Errorf("failed to write metadata for file %s: %w", filename, err)
		}

		// Store additional metadata if needed
		if len(file.Groups) > 0 {
			proc.log.Debug("Groups metadata", "file", filename, "groups", strings.Join(file.Groups, ","))
		}

		proc.log.Debug("Created metadata file",
			"file", filename,
			"virtual_path", virtualPath,
			"size", file.Size)
	}

	proc.log.Info("Successfully processed multi-file NZB",
		"virtual_dir", nzbVirtualDir,
		"files", len(regularFiles),
		"directories", len(dirStructure.directories))

	return nzbVirtualDir, nil
}

// nestedRarVolumePattern matches every RAR volume naming scheme: .rar,
// .partNN.rar, and old-style .r00-.r999 / .s00-.s99 continuation volumes
// (scene releases packed inside an obfuscated outer archive use these).
var nestedRarVolumePattern = regexp.MustCompile(`(?i)\.(?:rar|r\d{1,3}|s\d{2})$`)
