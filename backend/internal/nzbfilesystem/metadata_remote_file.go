package nzbfilesystem

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"novastream/config"
	"novastream/internal/database"
	"novastream/internal/encryption"
	aesencryption "novastream/internal/encryption/aes"
	"novastream/internal/encryption/rclone"
	"novastream/internal/nzb/metadata"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/nzb/utils"
	"novastream/internal/pool"
	"novastream/internal/usenet"

	"github.com/spf13/afero"
)

// MetadataRemoteFile implements the RemoteFile interface for metadata-backed virtual files
type MetadataRemoteFile struct {
	metadataService  *metadata.MetadataService
	healthRepository *database.HealthRepository
	poolManager      pool.Manager        // Pool manager for dynamic pool access
	configGetter     config.ConfigGetter // Dynamic config access
	rcloneCipher     encryption.Cipher   // For rclone encryption/decryption
	aesCipher        encryption.Cipher   // For password-protected RAR payloads
	gaps             gapFillers
	readAhead        *usenet.ReadAhead
}

// Configuration is now accessed dynamically through config.ConfigGetter
// No longer need a separate config struct

// NewMetadataRemoteFile creates a new metadata-based remote file handler
func NewMetadataRemoteFile(
	metadataService *metadata.MetadataService,
	healthRepository *database.HealthRepository,
	poolManager pool.Manager,
	configGetter config.ConfigGetter,
) *MetadataRemoteFile {
	// Initialize rclone cipher with global credentials for encrypted files
	cfg := configGetter()
	rcloneConfig := &encryption.Config{
		RclonePassword: cfg.RClone.Password, // Global password fallback
		RcloneSalt:     cfg.RClone.Salt,     // Global salt fallback
	}

	rcloneCipher, _ := rclone.NewRcloneCipher(rcloneConfig)

	return &MetadataRemoteFile{
		metadataService:  metadataService,
		healthRepository: healthRepository,
		poolManager:      poolManager,
		configGetter:     configGetter,
		rcloneCipher:     rcloneCipher,
		aesCipher:        aesencryption.New(),
		readAhead:        usenet.NewReadAhead(usenet.DefaultReadAheadLimits),
	}
}

// Helper methods to get dynamic config values
func (mrf *MetadataRemoteFile) getMaxDownloadWorkers() int {
	return mrf.configGetter().Streaming.MaxDownloadWorkers
}

func (mrf *MetadataRemoteFile) getMaxCacheSizeMB() int {
	return mrf.configGetter().Streaming.MaxCacheSizeMB
}

func (mrf *MetadataRemoteFile) getGlobalPassword() string {
	return mrf.configGetter().RClone.Password
}

// gapFiller returns what fills the file's missing articles, nil when they must
// end the read.
func (mrf *MetadataRemoteFile) gapFiller(name string, meta *metapb.FileMetadata) *usenet.GapFiller {
	pool := mrf.configGetter().Streaming.UsenetPool.Normalized()
	if !*pool.FillMissingArticles {
		return nil
	}
	return mrf.gaps.get(name, meta, usenet.GapLimits{
		InARow: pool.MaxMissingInARow, PerSpan: pool.MaxMissingPer100MB, PerFile: pool.MaxMissingPerFile,
	})
}

func (mrf *MetadataRemoteFile) getGlobalSalt() string {
	return mrf.configGetter().RClone.Salt
}

// OpenFile opens a virtual file backed by metadata
func (mrf *MetadataRemoteFile) OpenFile(ctx context.Context, name string, r utils.PathWithArgs) (bool, afero.File, error) {
	// Forbid COPY operations - nzbfilesystem is read-only
	if r.IsCopy() {
		return false, nil, os.ErrPermission
	}

	// Normalize the path to handle trailing slashes consistently
	normalizedName := normalizePath(name)

	// Extract showCorrupted flag from args
	showCorrupted := r.ShowCorrupted()

	// Check if this is a directory first
	if mrf.metadataService.DirectoryExists(normalizedName) {
		// Create a directory handle
		virtualDir := &MetadataVirtualDirectory{
			name:            name,
			normalizedPath:  normalizedName,
			metadataService: mrf.metadataService,
			showCorrupted:   showCorrupted,
		}
		return true, virtualDir, nil
	}

	// Check if this path exists as a file in our metadata
	exists := mrf.metadataService.FileExists(normalizedName)
	if !exists {
		// Check if this could be a valid empty directory
		if mrf.isValidEmptyDirectory(normalizedName) {
			// Create a directory handle for empty directory
			virtualDir := &MetadataVirtualDirectory{
				name:            name,
				normalizedPath:  normalizedName,
				metadataService: mrf.metadataService,
				showCorrupted:   showCorrupted,
			}
			return true, virtualDir, nil
		}
		// Neither file nor directory found
		return false, nil, nil
	}

	// Get file metadata using simplified schema
	fileMeta, err := mrf.metadataService.ReadFileMetadata(normalizedName)
	if err != nil {
		return false, nil, fmt.Errorf("failed to read file metadata: %w", err)
	}

	if fileMeta == nil {
		return false, nil, nil
	}

	if fileMeta.Status == metapb.FileStatus_FILE_STATUS_CORRUPTED {
		return false, nil, ErrFileIsCorrupted
	}

	// Create a metadata-based virtual file handle
	virtualFile := &MetadataVirtualFile{
		name:             name,
		fileMeta:         fileMeta,
		metadataService:  mrf.metadataService,
		healthRepository: mrf.healthRepository,
		args:             r,
		poolManager:      mrf.poolManager,
		ctx:              ctx,
		maxWorkers:       mrf.getMaxDownloadWorkers(),
		connections:      mrf.configGetter().Streaming.Connections,
		maxCacheSizeMB:   mrf.getMaxCacheSizeMB(),
		rcloneCipher:     mrf.rcloneCipher,
		aesCipher:        mrf.aesCipher,
		globalPassword:   mrf.getGlobalPassword(),
		globalSalt:       mrf.getGlobalSalt(),
		gaps:             mrf.gapFiller(normalizedName, fileMeta),
		readAhead:        mrf.readAhead,
	}

	return true, virtualFile, nil
}

// RemoveFile removes a virtual file or directory from the metadata
func (mrf *MetadataRemoteFile) RemoveFile(ctx context.Context, fileName string) (bool, error) {
	// Normalize the path to handle trailing slashes consistently
	normalizedName := normalizePath(fileName)

	// Prevent removal of root directory
	if normalizedName == RootPath {
		return false, ErrCannotRemoveRoot
	}

	// Check if this is a directory
	if mrf.metadataService.DirectoryExists(normalizedName) {
		// Use MetadataService's directory delete operation
		return true, mrf.metadataService.DeleteDirectory(normalizedName)
	}

	// Check if this path exists as a file in our metadata
	exists := mrf.metadataService.FileExists(normalizedName)
	if !exists {
		// Neither file nor directory found in metadata
		return false, nil
	}

	// Use MetadataService's file delete operation
	return true, mrf.metadataService.DeleteFileMetadata(normalizedName)
}

// RenameFile renames a virtual file or directory in the metadata
func (mrf *MetadataRemoteFile) RenameFile(ctx context.Context, oldName, newName string) (bool, error) {
	// Normalize paths
	normalizedOld := normalizePath(oldName)
	normalizedNew := normalizePath(newName)

	// Check if old path is a directory
	if mrf.metadataService.DirectoryExists(normalizedOld) {
		// Get the filesystem paths for the directories
		oldDirPath := mrf.metadataService.GetMetadataDirectoryPath(normalizedOld)
		newDirPath := mrf.metadataService.GetMetadataDirectoryPath(normalizedNew)

		// Rename the entire directory
		if err := os.Rename(oldDirPath, newDirPath); err != nil {
			return false, fmt.Errorf("failed to rename directory: %w", err)
		}
		return true, nil
	}

	// Check if old path exists as a file
	exists := mrf.metadataService.FileExists(normalizedOld)
	if !exists {
		// Neither file nor directory found
		return false, nil
	}

	// Read existing metadata
	fileMeta, err := mrf.metadataService.ReadFileMetadata(normalizedOld)
	if err != nil {
		return false, fmt.Errorf("failed to read old metadata: %w", err)
	}

	// Write to new location
	if err := mrf.metadataService.WriteFileMetadata(normalizedNew, fileMeta); err != nil {
		return false, fmt.Errorf("failed to write new metadata: %w", err)
	}

	// Delete old location
	if err := mrf.metadataService.DeleteFileMetadata(normalizedOld); err != nil {
		return false, fmt.Errorf("failed to delete old metadata: %w", err)
	}

	return true, nil
}

// Stat returns file information for a path using metadata
func (mrf *MetadataRemoteFile) Stat(name string) (bool, fs.FileInfo, error) {
	// Normalize the path
	normalizedName := normalizePath(name)

	// Check if this is a directory first
	if mrf.metadataService.DirectoryExists(normalizedName) {
		info := &MetadataFileInfo{
			name:    filepath.Base(normalizedName),
			size:    0,
			mode:    os.ModeDir | 0755,
			modTime: time.Now(), // Use current time for directories
			isDir:   true,
		}
		return true, info, nil
	}

	// Check if this path exists as a file in our metadata
	exists := mrf.metadataService.FileExists(normalizedName)
	if !exists {
		return false, nil, fs.ErrNotExist
	}

	// Get file metadata using simplified schema
	fileMeta, err := mrf.metadataService.ReadFileMetadata(normalizedName)
	if err != nil {
		return false, nil, fmt.Errorf("failed to read file metadata: %w", err)
	}

	if fileMeta == nil {
		return false, nil, fs.ErrNotExist
	}

	// Convert to fs.FileInfo
	info := &MetadataFileInfo{
		name:    filepath.Base(normalizedName),
		size:    fileMeta.FileSize,
		mode:    0644, // Default file mode
		modTime: time.Unix(fileMeta.ModifiedAt, 0),
		isDir:   false,
	}

	return true, info, nil
}

// MetadataFileInfo implements fs.FileInfo for metadata-based files
type MetadataFileInfo struct {
	name    string
	size    int64
	mode    os.FileMode
	modTime time.Time
	isDir   bool
}

func (mfi *MetadataFileInfo) Name() string       { return mfi.name }
func (mfi *MetadataFileInfo) Size() int64        { return mfi.size }
func (mfi *MetadataFileInfo) Mode() os.FileMode  { return mfi.mode }
func (mfi *MetadataFileInfo) ModTime() time.Time { return mfi.modTime }
func (mfi *MetadataFileInfo) IsDir() bool        { return mfi.isDir }
func (mfi *MetadataFileInfo) Sys() interface{}   { return nil }

// MetadataSegmentLoader adapts metadata segments to the usenet.SegmentLoader interface
type MetadataSegmentLoader struct {
	segments []*metapb.SegmentData
}

// newMetadataSegmentLoader creates a new metadata segment loader
func newMetadataSegmentLoader(segments []*metapb.SegmentData) *MetadataSegmentLoader {
	return &MetadataSegmentLoader{
		segments: segments,
	}
}

// GetSegment implements usenet.SegmentLoader interface
func (msl *MetadataSegmentLoader) GetSegment(index int) (segment usenet.Segment, groups []string, ok bool) {
	if index < 0 || index >= len(msl.segments) {
		return usenet.Segment{}, nil, false
	}

	seg := msl.segments[index]

	// Important: range builder only knows (Start, Size) and assumes usable bytes are [Start, Size-1].
	// Our metadata may have a trimmed EndOffset (< SegmentSize-1). Provide a synthetic Size = EndOffset+1
	// so usable length becomes (EndOffset - StartOffset + 1) and no extra tail bytes are exposed.
	size := seg.SegmentSize
	if seg.EndOffset > 0 && seg.EndOffset < seg.SegmentSize-1 {
		size = seg.EndOffset + 1
	}

	// Keep original start offset (could be >0 due to RAR processing) and size
	return usenet.Segment{
		Id:    seg.Id,
		Start: seg.StartOffset,
		Size:  size,
	}, []string{}, true // Empty groups for now - could be stored in metadata if needed
}

// MetadataVirtualDirectory implements afero.File for metadata-backed virtual directories
type MetadataVirtualDirectory struct {
	name            string
	normalizedPath  string
	metadataService *metadata.MetadataService
	showCorrupted   bool
}

// Read implements afero.File.Read (not supported for directories)
func (mvd *MetadataVirtualDirectory) Read(p []byte) (n int, err error) {
	return 0, ErrCannotReadDirectory
}

// ReadAt implements afero.File.ReadAt (not supported for directories)
func (mvd *MetadataVirtualDirectory) ReadAt(p []byte, off int64) (n int, err error) {
	return 0, ErrCannotReadDirectory
}

// Seek implements afero.File.Seek (not supported for directories)
func (mvd *MetadataVirtualDirectory) Seek(offset int64, whence int) (int64, error) {
	return 0, ErrCannotReadDirectory
}

// Close implements afero.File.Close
func (mvd *MetadataVirtualDirectory) Close() error {
	return nil
}

// Name implements afero.File.Name
func (mvd *MetadataVirtualDirectory) Name() string {
	return mvd.name
}

// Readdir implements afero.File.Readdir
func (mvd *MetadataVirtualDirectory) Readdir(count int) ([]fs.FileInfo, error) {
	// Create metadata reader for directory operations
	reader := metadata.NewMetadataReader(mvd.metadataService)

	// Get directory contents - we only need the directory infos, not the file metadata
	dirInfos, _, err := reader.ListDirectoryContents(mvd.normalizedPath)
	if err != nil {
		return nil, err
	}

	var infos []fs.FileInfo

	// Add directories first
	for _, dirInfo := range dirInfos {
		infos = append(infos, dirInfo)
		if count > 0 && len(infos) >= count {
			return infos, nil
		}
	}

	// Add files - we need to get the virtual filename from the metadata path
	// Since ListDirectoryContents already reads the metadata files, we need to get the filenames differently
	// Let's use the metadata service directly to list files in the directory
	fileNames, err := mvd.metadataService.ListDirectory(mvd.normalizedPath)
	if err != nil {
		return nil, err
	}

	for _, fileName := range fileNames {
		virtualFilePath := filepath.Join(mvd.normalizedPath, fileName)
		fileMeta, err := mvd.metadataService.ReadFileMetadata(virtualFilePath)
		if err != nil || fileMeta == nil {
			continue
		}

		// Skip corrupted files unless showCorrupted flag is set
		if !mvd.showCorrupted && fileMeta.Status == metapb.FileStatus_FILE_STATUS_CORRUPTED {
			continue
		}

		info := &MetadataFileInfo{
			name:    fileName, // Use the actual virtual filename from the metadata filesystem
			size:    fileMeta.FileSize,
			mode:    0644,
			modTime: time.Unix(fileMeta.ModifiedAt, 0),
			isDir:   false,
		}
		infos = append(infos, info)
		if count > 0 && len(infos) >= count {
			return infos, nil
		}
	}

	return infos, nil
}

// Readdirnames implements afero.File.Readdirnames
func (mvd *MetadataVirtualDirectory) Readdirnames(n int) ([]string, error) {
	infos, err := mvd.Readdir(n)
	if err != nil {
		return nil, err
	}

	names := make([]string, len(infos))
	for i, info := range infos {
		names[i] = info.Name()
	}

	return names, nil
}

// Stat implements afero.File.Stat
func (mvd *MetadataVirtualDirectory) Stat() (fs.FileInfo, error) {
	info := &MetadataFileInfo{
		name:    filepath.Base(mvd.normalizedPath),
		size:    0,
		mode:    os.ModeDir | 0755,
		modTime: time.Now(),
		isDir:   true,
	}
	return info, nil
}

// Write implements afero.File.Write (not supported)
func (mvd *MetadataVirtualDirectory) Write(p []byte) (n int, err error) {
	return 0, os.ErrPermission
}

// WriteAt implements afero.File.WriteAt (not supported)
func (mvd *MetadataVirtualDirectory) WriteAt(p []byte, off int64) (n int, err error) {
	return 0, os.ErrPermission
}

// WriteString implements afero.File.WriteString (not supported)
func (mvd *MetadataVirtualDirectory) WriteString(s string) (ret int, err error) {
	return 0, os.ErrPermission
}

// Sync implements afero.File.Sync (no-op for directories)
func (mvd *MetadataVirtualDirectory) Sync() error {
	return nil
}

// Truncate implements afero.File.Truncate (not supported)
func (mvd *MetadataVirtualDirectory) Truncate(size int64) error {
	return os.ErrPermission
}
