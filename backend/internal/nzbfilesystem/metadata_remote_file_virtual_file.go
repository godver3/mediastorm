package nzbfilesystem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"novastream/internal/database"
	"novastream/internal/encryption"
	"novastream/internal/nzb/metadata"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/nzb/utils"
	"novastream/internal/pool"
	"novastream/internal/usenet"
)

// MetadataVirtualFile implements afero.File for metadata-backed virtual files
type MetadataVirtualFile struct {
	name             string
	fileMeta         *metapb.FileMetadata
	metadataService  *metadata.MetadataService
	healthRepository *database.HealthRepository
	args             utils.PathWithArgs
	poolManager      pool.Manager // Pool manager for dynamic pool access
	ctx              context.Context
	maxWorkers       int
	maxCacheSizeMB   int // Maximum cache size in MB for ahead downloads
	rcloneCipher     encryption.Cipher
	aesCipher        encryption.Cipher
	globalPassword   string
	globalSalt       string
	gaps             *usenet.GapFiller // fills articles without data; nil fills none

	// Reader state and position tracking
	reader            io.ReadCloser
	readerInitialized bool
	position          int64
	currentRangeStart int64 // Start of current reader's range
	currentRangeEnd   int64 // End of current reader's range
	originalRangeEnd  int64 // Original end requested by client (-1 for unbounded)

	mu sync.Mutex
}

// Read implements afero.File.Read
func (mvf *MetadataVirtualFile) Read(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}

	mvf.mu.Lock()
	defer mvf.mu.Unlock()

	if err := mvf.ensureReader(); err != nil {
		return 0, err
	}

	totalRead, err := mvf.reader.Read(p)
	if err != nil {
		// Check if this is EOF and we have more data to read
		if errors.Is(err, io.EOF) && mvf.hasMoreDataToRead() {
			// Close current reader and create a new one for the next range
			mvf.closeCurrentReader()

			// Try to create a new reader for the remaining data
			if newReaderErr := mvf.ensureReader(); newReaderErr != nil {
				// If we can't create a new reader, return what we have
				mvf.position += int64(totalRead)
				return totalRead, err
			}

			// Try to read more data with the new reader
			if totalRead < len(p) {
				additionalRead, newErr := mvf.reader.Read(p[totalRead:])
				totalRead += additionalRead
				if newErr != nil && !errors.Is(newErr, io.EOF) {
					err = newErr
				} else if newErr == nil {
					err = nil // Clear EOF if we successfully read more
				}
			} else if totalRead == len(p) {
				err = nil
			}
		}

		var articleErr *usenet.ArticleNotFoundError
		// Handle UsenetReader errors the same way as VirtualFile
		if errors.As(err, &articleErr) {
			// Update file health status and database tracking
			mvf.updateFileHealthOnError(articleErr, articleErr.BytesRead > 0 || totalRead > 0)

			if articleErr.BytesRead > 0 || totalRead > 0 {
				// Some content was read - return partial content error
				return totalRead, &PartialContentError{
					BytesRead:     articleErr.BytesRead,
					TotalExpected: mvf.fileMeta.FileSize,
					UnderlyingErr: articleErr,
				}
			} else {
				// No content read - return corrupted file error
				return totalRead, &CorruptedFileError{
					TotalExpected: mvf.fileMeta.FileSize,
					UnderlyingErr: articleErr,
				}
			}
		}

		// Update position even on error if we read some data
		mvf.position += int64(totalRead)
		return totalRead, err
	}

	// Update the current position after reading
	mvf.position += int64(totalRead)
	return totalRead, nil
}

// ReadAt implements afero.File.ReadAt
func (mvf *MetadataVirtualFile) ReadAt(p []byte, off int64) (n int, err error) {
	return 0, os.ErrPermission // Not supported for streaming readers
}

// Seek implements afero.File.Seek
func (mvf *MetadataVirtualFile) Seek(offset int64, whence int) (int64, error) {
	mvf.mu.Lock()
	defer mvf.mu.Unlock()

	var abs int64

	switch whence {
	case io.SeekStart: // Relative to the origin of the file
		abs = offset
	case io.SeekCurrent: // Relative to the current offset
		abs = mvf.position + offset
	case io.SeekEnd: // Relative to the end
		abs = mvf.fileMeta.FileSize + offset
	default:
		return 0, ErrInvalidWhence
	}

	if abs < 0 {
		return 0, ErrSeekNegative
	}

	if abs > mvf.fileMeta.FileSize {
		return 0, ErrSeekTooFar
	}

	// Check if the new position is outside our current reader's range
	// The reader's actual position always equals mvf.position, so any move
	// away from it (even inside the range) needs a fresh reader.
	if mvf.readerInitialized && (abs != mvf.position || abs < mvf.currentRangeStart || abs > mvf.currentRangeEnd) {
		// Position differs from the reader's, need to recreate reader
		mvf.closeCurrentReader()
	}

	// Update position - new reader will be created on next read if needed
	mvf.position = abs
	return abs, nil
}

// Close implements afero.File.Close
func (mvf *MetadataVirtualFile) Close() error {
	mvf.mu.Lock()
	defer mvf.mu.Unlock()
	if mvf.reader != nil {
		err := mvf.reader.Close()
		mvf.reader = nil
		mvf.readerInitialized = false
		return err
	}
	return nil
}

// Name implements afero.File.Name
func (mvf *MetadataVirtualFile) Name() string {
	return mvf.name
}

// Readdir implements afero.File.Readdir
func (mvf *MetadataVirtualFile) Readdir(count int) ([]fs.FileInfo, error) {
	// This is a file, not a directory, so readdir is not supported
	return nil, ErrNotDirectory
}

// Readdirnames implements afero.File.Readdirnames
func (mvf *MetadataVirtualFile) Readdirnames(n int) ([]string, error) {
	infos, err := mvf.Readdir(n)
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
func (mvf *MetadataVirtualFile) Stat() (fs.FileInfo, error) {
	info := &MetadataFileInfo{
		name:    filepath.Base(mvf.name),
		size:    mvf.fileMeta.FileSize,
		mode:    0644,
		modTime: time.Unix(mvf.fileMeta.ModifiedAt, 0),
		isDir:   false, // Files are never directories in simplified schema
	}

	return info, nil
}

// Write implements afero.File.Write (not supported)
func (mvf *MetadataVirtualFile) Write(p []byte) (n int, err error) {
	return 0, fmt.Errorf("write not supported")
}

// WriteAt implements afero.File.WriteAt (not supported)
func (mvf *MetadataVirtualFile) WriteAt(p []byte, off int64) (n int, err error) {
	return 0, fmt.Errorf("write not supported")
}

// WriteString implements afero.File.WriteString (not supported)
func (mvf *MetadataVirtualFile) WriteString(s string) (ret int, err error) {
	return 0, fmt.Errorf("write not supported")
}

// Sync implements afero.File.Sync (no-op for read-only)
func (mvf *MetadataVirtualFile) Sync() error {
	return nil
}

// Truncate implements afero.File.Truncate (not supported)
func (mvf *MetadataVirtualFile) Truncate(size int64) error {
	return fmt.Errorf("truncate not supported")
}

// hasMoreDataToRead checks if there's more data to read beyond current range
func (mvf *MetadataVirtualFile) hasMoreDataToRead() bool {
	// If we have an original range end and haven't reached it, there's more to read
	if mvf.originalRangeEnd != -1 && mvf.position < mvf.originalRangeEnd {
		return true
	}
	// If original range was unbounded (-1) and we haven't reached file end, there's more to read
	if mvf.originalRangeEnd == -1 && mvf.position < mvf.fileMeta.FileSize {
		return true
	}
	return false
}

// closeCurrentReader closes the current reader and marks it uninitialized
func (mvf *MetadataVirtualFile) closeCurrentReader() {
	if mvf.reader != nil {
		mvf.reader.Close()
		mvf.reader = nil
	}
	mvf.readerInitialized = false
}

// ensureReader ensures we have a reader initialized for the current position with range support
func (mvf *MetadataVirtualFile) ensureReader() error {
	if mvf.readerInitialized {
		return nil
	}

	if mvf.poolManager == nil {
		return ErrNoUsenetPool
	}

	// Get request range from args or use default range starting from current position
	start, end := mvf.getRequestRange()

	// Track the current reader's range for progressive reading
	mvf.currentRangeStart = start
	mvf.currentRangeEnd = end

	// Create reader for the calculated range using metadata segments
	if mvf.fileMeta.Encryption != metapb.Encryption_NONE {
		// Wrap the usenet reader with encryption
		decryptedReader, err := mvf.wrapWithEncryption(start, end)
		if err != nil {
			return fmt.Errorf(ErrMsgFailedWrapEncryption, err)
		}
		mvf.reader = decryptedReader
	} else {
		// Create plain usenet reader
		ur, err := mvf.createUsenetReader(mvf.ctx, start, end)
		if err != nil {
			return err
		}
		mvf.reader = ur
	}

	mvf.readerInitialized = true
	return nil
}

// getRequestRange gets the range for reader creation based on HTTP range or current position
// Implements intelligent range limiting to prevent excessive memory usage when end=-1 or ranges are too large
func (mvf *MetadataVirtualFile) getRequestRange() (start, end int64) {
	// If this is the first read, check for HTTP range header and save original end
	if !mvf.readerInitialized && mvf.originalRangeEnd == 0 {
		// First, check if Seek() was called before any reads (position != 0)
		// This happens when HLS seeking calculates a byte offset and seeks the pipe
		if mvf.position > 0 {
			// Seek was called, use the seeked position
			mvf.originalRangeEnd = -1 // Unbounded from seek position
			return mvf.position, -1
		}

		// Otherwise check for HTTP range header from args
		rangeHeader, err := mvf.args.Range()
		if err == nil && rangeHeader != nil {
			mvf.originalRangeEnd = rangeHeader.End
			return rangeHeader.Start, rangeHeader.End
		} else {
			// No range header and no seek, start from beginning unbounded
			mvf.originalRangeEnd = -1
			return 0, -1
		}
	}

	// For subsequent reads, start from the current position and respect any original end range
	fileSize := mvf.fileMeta.FileSize
	start = mvf.position
	if start < 0 {
		start = 0
	}

	if fileSize <= 0 {
		// Degenerate case: treat as empty file
		return 0, -1
	}

	if start >= fileSize {
		start = fileSize - 1
	}

	switch mvf.originalRangeEnd {
	case -1:
		// Unbounded original request keeps streaming until EOF
		return start, -1
	default:
		end = mvf.originalRangeEnd
		maxEnd := fileSize - 1
		if end < 0 || end > maxEnd {
			end = maxEnd
		}
		if start > end {
			start = end
		}
		return start, end
	}
}

// createUsenetReader creates a new usenet reader for the specified range using metadata segments
func (mvf *MetadataVirtualFile) createUsenetReader(ctx context.Context, start, end int64) (io.ReadCloser, error) {
	if len(mvf.fileMeta.SegmentData) == 0 {
		return nil, ErrNoNzbData
	}

	// Get connection pool dynamically from pool manager
	cp, err := mvf.poolManager.GetPool()
	if err != nil {
		return nil, fmt.Errorf("failed to get connection pool: %w", err)
	}

	if end == -1 {
		end = mvf.fileMeta.FileSize - 1
	}

	// CRITICAL FIX: Use limited segment range to prevent memory explosion
	// For streaming, use a larger window to reduce reader churn and improve performance
	maxSegments := mvf.maxWorkers * 8 // 8 segments per worker for better streaming
	if maxSegments > 100 {
		maxSegments = 100 // Cap at 100 segments max for streaming
	}
	if maxSegments < 20 {
		maxSegments = 20 // Minimum of 20 segments for streaming
	}

	// PERFORMANCE OPTIMIZATION: For very large files, implement progressive loading
	// If the requested range is very large, limit it to prevent excessive memory usage
	requestedRangeSize := end - start + 1
	maxRangeSize := int64(maxSegments) * 1024 * 1024 // 1MB per segment estimate

	if requestedRangeSize > maxRangeSize {
		// Limit the end to prevent excessive memory usage
		newEnd := start + maxRangeSize - 1
		if newEnd > mvf.fileMeta.FileSize-1 {
			newEnd = mvf.fileMeta.FileSize - 1
		}
		end = newEnd
	}

	// PERFORMANCE OPTIMIZATION: For streaming, use even larger windows to reduce churn
	// If this is a streaming request (large range), increase the window size
	if requestedRangeSize > 50*1024*1024 { // 50MB+ requests are likely streaming
		maxSegments = mvf.maxWorkers * 12 // 12 segments per worker for streaming
		if maxSegments > 150 {
			maxSegments = 150 // Cap at 150 segments for streaming
		}
		if maxSegments < 30 {
			maxSegments = 30 // Minimum of 30 segments for streaming
		}
	}

	loader := newMetadataSegmentLoader(mvf.fileMeta.SegmentData)
	rg := usenet.GetSegmentsInRangeWithLimit(start, end, loader, maxSegments)
	return usenet.NewPlaybackReader(ctx, cp, rg, mvf.maxWorkers, "Playback: "+mvf.Name(), mvf.gaps)
}
