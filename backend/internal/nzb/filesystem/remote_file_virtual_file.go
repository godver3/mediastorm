package filesystem

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	metapb "novastream/internal/nzb/metadata/proto"
)

func (mvf *MetadataVirtualFile) Name() string { return mvf.name }

// Descriptor exposes a snapshot of the underlying metadata for logging or diagnostics.
func (mvf *MetadataVirtualFile) Descriptor() FileDescriptor {
	desc := FileDescriptor{
		VirtualPath:    mvf.name,
		NormalizedPath: normalizePath(mvf.name),
	}
	if mvf.fileMeta != nil {
		desc.FileSize = mvf.fileMeta.GetFileSize()
		desc.SourceNZB = strings.TrimSpace(mvf.fileMeta.GetSourceNzbPath())
		desc.SegmentCount = len(mvf.fileMeta.GetSegmentData())
		if created := mvf.fileMeta.GetCreatedAt(); created > 0 {
			desc.CreatedAt = time.Unix(created, 0)
		}
	}
	return desc
}

func (mvf *MetadataVirtualFile) Read(p []byte) (int, error) {
	mvf.mu.Lock()
	defer mvf.mu.Unlock()

	if mvf.closed {
		return 0, io.EOF
	}

	mvf.initRangeLocked()

	if mvf.fileMeta.FileSize == 0 || (mvf.endOffset >= 0 && mvf.currentOffset > mvf.endOffset) {
		return 0, io.EOF
	}

	total := 0
	for total < len(p) {
		if err := mvf.ensureReader(); err != nil {
			if err == io.EOF {
				if total == 0 {
					return 0, io.EOF
				}
				return total, io.EOF
			}
			if total > 0 {
				return total, err
			}
			return 0, err
		}

		maxReadable := len(p) - total
		if maxReadable == 0 {
			break
		}

		if mvf.endOffset >= 0 {
			rangeRemaining := mvf.endOffset - mvf.currentOffset + 1
			if rangeRemaining <= 0 {
				if total == 0 {
					return 0, io.EOF
				}
				return total, io.EOF
			}
			if rangeRemaining < int64(maxReadable) {
				maxReadable = int(rangeRemaining)
			}
		}

		if maxReadable <= 0 {
			break
		}

		n, readErr := mvf.reader.Read(p[total : total+maxReadable])
		if n > 0 {
			mvf.currentOffset += int64(n)
			total += n
		}

		if readErr != nil {
			if readErr == io.EOF {
				mvf.releaseCurrentReaderLocked()

				if mvf.currentOffset >= mvf.fileMeta.FileSize || (mvf.endOffset >= 0 && mvf.currentOffset > mvf.endOffset) {
					if total == 0 {
						return 0, io.EOF
					}
					return total, io.EOF
				}

				if total == len(p) {
					return total, nil
				}
				continue
			}

			mvf.reportError(readErr, int64(n))
			return total, readErr
		}

		if mvf.endOffset >= 0 && mvf.currentOffset > mvf.endOffset {
			mvf.releaseCurrentReaderLocked()

			if total == 0 {
				return 0, io.EOF
			}
			return total, io.EOF
		}
		if mvf.currentOffset >= mvf.fileMeta.FileSize {
			mvf.releaseCurrentReaderLocked()

			if total == 0 {
				return 0, io.EOF
			}
			return total, io.EOF
		}
	}

	if total == 0 {
		return 0, nil
	}

	return total, nil
}

func (mvf *MetadataVirtualFile) Close() error {
	mvf.mu.Lock()
	defer mvf.mu.Unlock()

	mvf.closed = true
	mvf.releaseCurrentReaderLocked()

	// Close all cached readers
	for key, reader := range mvf.readerCache {
		if reader != nil {
			_ = reader.Close()
		}
		delete(mvf.readerCache, key)
	}

	return nil
}

func (mvf *MetadataVirtualFile) Stat() (fs.FileInfo, error) {
	mvf.mu.Lock()
	defer mvf.mu.Unlock()

	mvf.initRangeLocked()

	size := int64(0)
	if mvf.fileMeta.FileSize > 0 {
		start := mvf.startOffset
		if start < 0 {
			start = 0
		}
		end := mvf.endOffset
		if end < 0 || end >= mvf.fileMeta.FileSize {
			end = mvf.fileMeta.FileSize - 1
		}
		if end >= start {
			size = end - start + 1
		}
	}

	return &MetadataFileInfo{
		name:    filepath.Base(mvf.name),
		size:    size,
		mode:    0o644,
		modTime: time.Unix(mvf.fileMeta.ModifiedAt, 0),
		isDir:   false,
	}, nil
}

func (mvf *MetadataVirtualFile) Seek(offset int64, whence int) (int64, error) {
	return 0, ErrInvalidWhence
}

func (mvf *MetadataVirtualFile) ReadAt([]byte, int64) (int, error) { return 0, fs.ErrPermission }

func (mvf *MetadataVirtualFile) Readdir(int) ([]fs.FileInfo, error) { return nil, ErrNotDirectory }

func (mvf *MetadataVirtualFile) Readdirnames(int) ([]string, error) { return nil, ErrNotDirectory }

func (mvf *MetadataVirtualFile) Write([]byte) (int, error) { return 0, fs.ErrPermission }

func (mvf *MetadataVirtualFile) WriteAt([]byte, int64) (int, error) { return 0, fs.ErrPermission }

func (mvf *MetadataVirtualFile) WriteString(string) (int, error) { return 0, fs.ErrPermission }

func (mvf *MetadataVirtualFile) Sync() error { return nil }

func (mvf *MetadataVirtualFile) Truncate(int64) error { return fs.ErrPermission }

func (mvf *MetadataVirtualFile) ensureReader() error {
	if mvf.reader != nil {
		return nil
	}

	mvf.initRangeLocked()

	if mvf.fileMeta.FileSize == 0 {
		return io.EOF
	}

	if mvf.currentOffset >= mvf.fileMeta.FileSize {
		return io.EOF
	}
	if mvf.endOffset >= 0 && mvf.currentOffset > mvf.endOffset {
		return io.EOF
	}

	start := mvf.currentOffset
	if start < 0 {
		start = 0
	}

	maxEnd := mvf.fileMeta.FileSize - 1
	end := mvf.endOffset
	if end < 0 || end > maxEnd {
		end = maxEnd
	}

	if end < start {
		end = start
	}

	if mvf.streamingChunk > 0 && mvf.originalRangeEnd == -1 {
		chunkEnd := start + mvf.streamingChunk - 1
		if chunkEnd < start {
			chunkEnd = start
		}
		if chunkEnd < end {
			end = chunkEnd
		}
	}

	// Create cache key for this range
	cacheKey := fmt.Sprintf("%d-%d", start, end)

	// Check cache first
	if cachedReader, exists := mvf.readerCache[cacheKey]; exists {
		// Cache hit - use existing reader (no logging needed for normal operation)
		mvf.reader = cachedReader
		return nil
	}

	// Cache miss - create new reader (only log in debug mode if needed)
	// fmt.Printf("[filesystem] creating new reader for range %s (cache has %d entries)\n", cacheKey, len(mvf.readerCache))

	// Create new reader
	reader, err := mvf.readerFactory.NewReader(mvf.ctx, mvf.fileMeta, start, end)
	if err != nil {
		return err
	}

	if mvf.fileMeta.Encryption != metapb.Encryption_NONE {
		if mvf.encryption == nil {
			_ = reader.Close()
			return ErrNoCipherConfig
		}
		wrapped, err := mvf.encryption.Wrap(mvf.ctx, start, end, ReaderFactoryFunc(func(ctx context.Context, _ *metapb.FileMetadata, s, e int64) (io.ReadCloser, error) {
			return reader, nil
		}))
		if err != nil {
			_ = reader.Close()
			return fmt.Errorf("wrap reader: %w", err)
		}
		reader = wrapped
	}

	rangeLength := end - start + 1
	if rangeLength > 0 {
		reader = newLimitedReadCloser(reader, rangeLength)
	}

	slog.Default().Info("[filesystem] SEEK: issuing range reader",
		"path", mvf.name,
		"range_start", start,
		"range_end", end,
		"range_length", rangeLength,
		"current_offset", mvf.currentOffset,
	)

	// Cache the reader
	mvf.readerCache[cacheKey] = reader
	mvf.reader = reader
	return nil
}

func (mvf *MetadataVirtualFile) releaseCurrentReaderLocked() {
	if mvf.reader == nil {
		return
	}
	current := mvf.reader
	_ = current.Close()
	mvf.reader = nil
	for cacheKey, cachedReader := range mvf.readerCache {
		if cachedReader == current {
			delete(mvf.readerCache, cacheKey)
			break
		}
	}
}

func (mvf *MetadataVirtualFile) initRangeLocked() {
	if mvf.rangeInitialized {
		return
	}

	mvf.rangeInitialized = true
	size := mvf.fileMeta.FileSize
	if size < 0 {
		size = 0
	}

	mvf.startOffset = 0
	if size > 0 {
		mvf.endOffset = size - 1
	} else {
		mvf.endOffset = -1
	}
	mvf.originalRangeEnd = -1

	if rh, err := mvf.args.Range(); err == nil && rh != nil {
		start := rh.Start
		end := rh.End
		originalEnd := end

		slog.Default().Info("[filesystem] SEEK: initializing range",
			"raw_start", start,
			"raw_end", end,
			"file_size", size,
			"path", mvf.name,
		)

		if start < 0 && end >= 0 {
			length := end
			if length > size {
				length = size
			}
			start = size - length
			if start < 0 {
				start = 0
			}
			end = size - 1
			slog.Default().Info("[filesystem] SEEK: adjusted suffix range",
				"adjusted_start", start,
				"adjusted_end", end,
			)
		}

		if start >= 0 {
			if size > 0 && start >= size {
				start = size - 1
			}
			mvf.startOffset = start
		}

		if end >= 0 {
			if size > 0 && end >= size {
				end = size - 1
			}
			mvf.endOffset = end
		} else {
			mvf.endOffset = size - 1
		}

		if originalEnd >= 0 {
			mvf.originalRangeEnd = originalEnd
		}

		if size == 0 {
			mvf.startOffset = 0
			mvf.endOffset = -1
		}

		if mvf.endOffset < mvf.startOffset {
			mvf.endOffset = mvf.startOffset
		}

		rangeSize := mvf.endOffset - mvf.startOffset + 1
		slog.Default().Info("[filesystem] SEEK: range initialized",
			"start_offset", mvf.startOffset,
			"end_offset", mvf.endOffset,
			"range_size", rangeSize,
			"file_size", size,
			"path", mvf.name,
		)
	}

	if mvf.startOffset < 0 {
		mvf.startOffset = 0
	}
	if size > 0 && mvf.endOffset >= size {
		mvf.endOffset = size - 1
	}

	mvf.currentOffset = mvf.startOffset
}

func (mvf *MetadataVirtualFile) reportError(err error, bytesRead int64) {
	if mvf.healthReporter == nil {
		return
	}
	if bytesRead > 0 {
		mvf.healthReporter.MarkPartial(mvf.name, err)
	} else {
		mvf.healthReporter.MarkCorrupted(mvf.name, err)
	}
}

func normalizePath(p string) string {
	cleaned := filepath.Clean(p)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return RootPath
	}
	return cleaned
}
