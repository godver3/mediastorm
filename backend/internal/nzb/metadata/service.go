package metadata

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"
	metapb "novastream/internal/nzb/metadata/proto"
)

// MetadataService provides low-level read/write operations for metadata files
type MetadataService struct {
	rootPath string
}

// NewMetadataService creates a new metadata service
func NewMetadataService(rootPath string) *MetadataService {
	// Ensure the root directory exists
	os.MkdirAll(rootPath, 0755)

	return &MetadataService{
		rootPath: rootPath,
	}
}

// RootPath returns the filesystem root used for metadata files.
func (ms *MetadataService) RootPath() string {
	return ms.rootPath
}

// truncateFilename truncates the filename if it's too long to prevent filesystem issues
// when creating .meta files. Keeps filename under 250 characters.
func (ms *MetadataService) truncateFilename(filename string) string {
	const maxLen = 250 // Leave room for .meta extension

	if len(filename) <= maxLen {
		return filename
	}

	// Simply truncate to maxLen
	return filename[:maxLen]
}

// WriteFileMetadata writes file metadata to disk
func (ms *MetadataService) WriteFileMetadata(virtualPath string, metadata *metapb.FileMetadata) error {
	// Ensure the directory exists
	metadataDir := ms.resolvePath(filepath.Dir(virtualPath))
	if err := os.MkdirAll(metadataDir, 0755); err != nil {
		return fmt.Errorf("failed to create metadata directory: %w", err)
	}

	// Create metadata file path (filename + .meta extension)
	filename := filepath.Base(virtualPath)
	truncatedFilename := ms.truncateFilename(filename)
	metadataPath := filepath.Join(metadataDir, truncatedFilename+".meta")

	// Marshal protobuf data
	data, err := proto.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}

	// Write to file
	if err := replaceFile(metadataPath, data); err != nil {
		return fmt.Errorf("failed to write metadata file: %w", err)
	}

	return nil
}

// replaceFile writes a file in one step. The status of a file changes while it is
// played, and a request that found the metadata half written would take the file
// for an empty one.
func replaceFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".write-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(0644)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadFileMetadata reads file metadata from disk
func (ms *MetadataService) ReadFileMetadata(virtualPath string) (*metapb.FileMetadata, error) {
	// Create metadata file path
	filename := filepath.Base(virtualPath)
	metadataDir := ms.resolvePath(filepath.Dir(virtualPath))
	metadataPath := filepath.Join(metadataDir, filename+".meta")

	// Read file
	data, err := os.ReadFile(metadataPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // File not found
		}
		return nil, fmt.Errorf("failed to read metadata file: %w", err)
	}

	// Unmarshal protobuf data
	metadata := &metapb.FileMetadata{}
	if err := proto.Unmarshal(data, metadata); err != nil {
		return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
	}

	return metadata, nil
}

// FileExists checks if a metadata file exists for the given virtual path
func (ms *MetadataService) FileExists(virtualPath string) bool {
	filename := filepath.Base(virtualPath)
	truncatedFilename := ms.truncateFilename(filename)
	metadataDir := ms.resolvePath(filepath.Dir(virtualPath))
	metadataPath := filepath.Join(metadataDir, truncatedFilename+".meta")

	_, err := os.Stat(metadataPath)
	return err == nil
}

// DirectoryExists checks if a metadata directory exists
func (ms *MetadataService) DirectoryExists(virtualPath string) bool {
	metadataDir := ms.resolvePath(virtualPath)
	info, err := os.Stat(metadataDir)
	return err == nil && info.IsDir()
}

// ListDirectory lists all metadata files in a directory
func (ms *MetadataService) ListDirectory(virtualPath string) ([]string, error) {
	metadataDir := ms.resolvePath(virtualPath)

	entries, err := os.ReadDir(metadataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil // Directory not found, return empty list
		}
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	var files []string
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".meta" {
			// Remove .meta extension to get virtual filename
			virtualName := entry.Name()[:len(entry.Name())-5]
			files = append(files, virtualName)
		}
	}

	return files, nil
}

// ListSubdirectories lists all subdirectories in a metadata directory
func (ms *MetadataService) ListSubdirectories(virtualPath string) ([]string, error) {
	metadataDir := ms.resolvePath(virtualPath)

	entries, err := os.ReadDir(metadataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil // Directory not found, return empty list
		}
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, entry.Name())
		}
	}

	return dirs, nil
}

// CreateFileMetadata creates a new FileMetadata with basic fields
func (ms *MetadataService) CreateFileMetadata(
	fileSize int64,
	sourceNzbPath string,
	status metapb.FileStatus,
	segmentData []*metapb.SegmentData,
	encryption metapb.Encryption,
	password string,
	salt string,
) *metapb.FileMetadata {
	now := time.Now().Unix()

	return &metapb.FileMetadata{
		FileSize:      fileSize,
		SourceNzbPath: sourceNzbPath,
		Status:        status,
		Password:      password,
		Salt:          salt,
		Encryption:    encryption,
		SegmentData:   segmentData,
		CreatedAt:     now,
		ModifiedAt:    now,
	}
}

// UpdateFileMetadata updates the modified timestamp of metadata
func (ms *MetadataService) UpdateFileMetadata(virtualPath string, updateFunc func(*metapb.FileMetadata)) error {
	// Read existing metadata
	metadata, err := ms.ReadFileMetadata(virtualPath)
	if err != nil {
		return fmt.Errorf("failed to read metadata: %w", err)
	}
	if metadata == nil {
		return fmt.Errorf("metadata not found for path: %s", virtualPath)
	}

	// Apply update function
	updateFunc(metadata)

	// Update modified timestamp
	metadata.ModifiedAt = time.Now().Unix()

	// Write back to disk
	return ms.WriteFileMetadata(virtualPath, metadata)
}

// UpdateFileStatus updates the status of a file in metadata
func (ms *MetadataService) UpdateFileStatus(virtualPath string, status metapb.FileStatus) error {
	return ms.UpdateFileMetadata(virtualPath, func(metadata *metapb.FileMetadata) {
		metadata.Status = status
	})
}

// DeleteFileMetadata deletes a metadata file
func (ms *MetadataService) DeleteFileMetadata(virtualPath string) error {
	filename := filepath.Base(virtualPath)
	metadataDir := ms.resolvePath(filepath.Dir(virtualPath))
	metadataPath := filepath.Join(metadataDir, filename+".meta")

	err := os.Remove(metadataPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete metadata file: %w", err)
	}

	return nil
}

// DeleteDirectory deletes a metadata directory and all its contents
func (ms *MetadataService) DeleteDirectory(virtualPath string) error {
	metadataDir := ms.resolvePath(virtualPath)
	if filepath.Clean(metadataDir) == filepath.Clean(ms.rootPath) {
		return fmt.Errorf("refusing to delete the metadata root")
	}

	err := os.RemoveAll(metadataDir)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete metadata directory: %w", err)
	}

	return nil
}

// GetMetadataDirectoryPath returns the filesystem path for a metadata directory
func (ms *MetadataService) GetMetadataDirectoryPath(virtualPath string) string {
	return ms.resolvePath(virtualPath)
}

// resolvePath maps a virtual path to a location inside rootPath. The path is
// cleaned as an absolute slash path first so ".." segments can never climb out
// of the metadata root.
func (ms *MetadataService) resolvePath(virtualPath string) string {
	cleaned := path.Clean("/" + filepath.ToSlash(virtualPath))
	return filepath.Join(ms.rootPath, filepath.FromSlash(cleaned))
}
