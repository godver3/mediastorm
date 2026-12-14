package filesystem

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/afero"

	"novastream/internal/nzb/metadata"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/nzb/utils"
)

// RemoteFileConfig wires dependencies required to expose metadata-backed files.
type RemoteFileConfig struct {
	MetadataService *metadata.MetadataService
	HealthReporter  HealthReporter
	ReaderFactory   ReaderFactory
	Encryption      EncryptionAdapter
	StreamingChunk  int64
	Password        string
	Salt            string
}

const defaultStreamingChunkSize int64 = 32 * 1024 * 1024 // 32 MiB

// MetadataRemoteFile resolves virtual paths into afero.File handles.
type MetadataRemoteFile struct {
	cfg RemoteFileConfig
}

// FileDescriptor captures the identifying metadata for a virtual file.
type FileDescriptor struct {
	VirtualPath    string
	NormalizedPath string
	SourceNZB      string
	FileSize       int64
	SegmentCount   int
	CreatedAt      time.Time
}

// NewMetadataRemoteFile constructs a remote file helper with sane defaults.
func NewMetadataRemoteFile(cfg RemoteFileConfig) *MetadataRemoteFile {
	if cfg.StreamingChunk <= 0 {
		cfg.StreamingChunk = defaultStreamingChunkSize
	}
	return &MetadataRemoteFile{cfg: cfg}
}

// OpenFile returns an afero.File for the supplied path when it exists in metadata.
func (mrf *MetadataRemoteFile) OpenFile(ctx context.Context, name string, args utils.PathWithArgs) (bool, afero.File, error) {
	if mrf.cfg.MetadataService == nil {
		return false, nil, fmt.Errorf("metadata service not configured")
	}
	if mrf.cfg.ReaderFactory == nil {
		return false, nil, fmt.Errorf("reader factory not configured")
	}

	normalized := normalizePath(name)

	if mrf.cfg.MetadataService.DirectoryExists(normalized) {
		dir := &MetadataVirtualDirectory{
			name:            name,
			normalizedPath:  normalized,
			metadataService: mrf.cfg.MetadataService,
		}
		return true, dir, nil
	}

	if !mrf.cfg.MetadataService.FileExists(normalized) {
		if mrf.isValidEmptyDirectory(normalized) {
			dir := &MetadataVirtualDirectory{
				name:            name,
				normalizedPath:  normalized,
				metadataService: mrf.cfg.MetadataService,
			}
			return true, dir, nil
		}
		return false, nil, nil
	}

	meta, err := mrf.cfg.MetadataService.ReadFileMetadata(normalized)
	if err != nil {
		return false, nil, fmt.Errorf("read metadata: %w", err)
	}
	if meta == nil {
		return false, nil, nil
	}
	if meta.Status == metapb.FileStatus_FILE_STATUS_CORRUPTED {
		return false, nil, ErrFileIsCorrupted
	}

	vf := &MetadataVirtualFile{
		name:            name,
		fileMeta:        meta,
		metadataService: mrf.cfg.MetadataService,
		healthReporter:  mrf.cfg.HealthReporter,
		args:            args,
		ctx:             ctx,
		readerFactory:   mrf.cfg.ReaderFactory,
		encryption:      mrf.cfg.Encryption,
		password:        mrf.cfg.Password,
		salt:            mrf.cfg.Salt,
		streamingChunk:  mrf.cfg.StreamingChunk,
		readerCache:     make(map[string]io.ReadCloser),
	}

	return true, vf, nil
}

// DescribeFile returns a lightweight descriptor for the requested virtual file without opening a stream.
func (mrf *MetadataRemoteFile) DescribeFile(name string) (*FileDescriptor, error) {
	if mrf.cfg.MetadataService == nil {
		return nil, fmt.Errorf("metadata service not configured")
	}

	normalized := normalizePath(name)
	if !mrf.cfg.MetadataService.FileExists(normalized) {
		return nil, fs.ErrNotExist
	}

	meta, err := mrf.cfg.MetadataService.ReadFileMetadata(normalized)
	if err != nil {
		return nil, fmt.Errorf("read metadata: %w", err)
	}
	if meta == nil {
		return nil, fs.ErrNotExist
	}

	desc := FileDescriptor{
		VirtualPath:    name,
		NormalizedPath: normalized,
		FileSize:       meta.GetFileSize(),
		SourceNZB:      strings.TrimSpace(meta.GetSourceNzbPath()),
		SegmentCount:   len(meta.GetSegmentData()),
	}
	if created := meta.GetCreatedAt(); created > 0 {
		desc.CreatedAt = time.Unix(created, 0)
	}

	return &desc, nil
}

func (mrf *MetadataRemoteFile) isValidEmptyDirectory(normalized string) bool {
	if normalized == RootPath {
		return true
	}

	parent := filepath.Dir(normalized)
	if parent == "." {
		parent = RootPath
	}

	if mrf.cfg.MetadataService.DirectoryExists(parent) {
		return true
	}

	if parent == normalized {
		return false
	}

	return mrf.isValidEmptyDirectory(parent)
}

// MetadataVirtualDirectory adapts metadata directories to afero.File.
type MetadataVirtualDirectory struct {
	name            string
	normalizedPath  string
	metadataService *metadata.MetadataService
}

func (mvd *MetadataVirtualDirectory) Close() error             { return nil }
func (mvd *MetadataVirtualDirectory) Name() string             { return mvd.name }
func (mvd *MetadataVirtualDirectory) Read([]byte) (int, error) { return 0, ErrCannotReadDirectory }
func (mvd *MetadataVirtualDirectory) ReadAt([]byte, int64) (int, error) {
	return 0, ErrCannotReadDirectory
}
func (mvd *MetadataVirtualDirectory) Seek(int64, int) (int64, error) {
	return 0, ErrCannotReadDirectory
}
func (mvd *MetadataVirtualDirectory) Write([]byte) (int, error)          { return 0, fs.ErrPermission }
func (mvd *MetadataVirtualDirectory) WriteAt([]byte, int64) (int, error) { return 0, fs.ErrPermission }
func (mvd *MetadataVirtualDirectory) WriteString(string) (int, error)    { return 0, fs.ErrPermission }
func (mvd *MetadataVirtualDirectory) Sync() error                        { return nil }
func (mvd *MetadataVirtualDirectory) Truncate(int64) error               { return fs.ErrPermission }

func (mvd *MetadataVirtualDirectory) Readdir(count int) ([]fs.FileInfo, error) {
	reader := metadata.NewMetadataReader(mvd.metadataService)
	dirs, _, err := reader.ListDirectoryContents(mvd.normalizedPath)
	if err != nil {
		return nil, err
	}

	var infos []fs.FileInfo
	for _, dir := range dirs {
		infos = append(infos, dir)
		if count > 0 && len(infos) >= count {
			return infos, nil
		}
	}

	files, err := mvd.metadataService.ListDirectory(mvd.normalizedPath)
	if err != nil {
		return nil, err
	}

	for _, file := range files {
		meta, err := mvd.metadataService.ReadFileMetadata(filepath.Join(mvd.normalizedPath, file))
		if err != nil || meta == nil {
			continue
		}
		info := &MetadataFileInfo{
			name:    file,
			size:    meta.FileSize,
			mode:    0o644,
			modTime: time.Unix(meta.ModifiedAt, 0),
			isDir:   false,
		}
		infos = append(infos, info)
		if count > 0 && len(infos) >= count {
			return infos, nil
		}
	}

	return infos, nil
}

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

func (mvd *MetadataVirtualDirectory) Stat() (fs.FileInfo, error) {
	return &MetadataFileInfo{
		name:    filepath.Base(mvd.normalizedPath),
		size:    0,
		mode:    fs.ModeDir | 0o755,
		modTime: time.Now(),
		isDir:   true,
	}, nil
}

// MetadataFileInfo implements fs.FileInfo for metadata entries.
type MetadataFileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
	isDir   bool
}

func (mfi *MetadataFileInfo) Name() string       { return mfi.name }
func (mfi *MetadataFileInfo) Size() int64        { return mfi.size }
func (mfi *MetadataFileInfo) Mode() fs.FileMode  { return mfi.mode }
func (mfi *MetadataFileInfo) ModTime() time.Time { return mfi.modTime }
func (mfi *MetadataFileInfo) IsDir() bool        { return mfi.isDir }
func (mfi *MetadataFileInfo) Sys() interface{}   { return nil }

// MetadataVirtualFile is an afero.File backed by NZB metadata.
type MetadataVirtualFile struct {
	name            string
	fileMeta        *metapb.FileMetadata
	metadataService *metadata.MetadataService
	healthReporter  HealthReporter
	args            utils.PathWithArgs
	ctx             context.Context

	readerFactory ReaderFactory
	encryption    EncryptionAdapter

	password         string
	salt             string
	streamingChunk   int64
	originalRangeEnd int64

	mu sync.Mutex

	reader           io.ReadCloser
	closed           bool
	rangeInitialized bool
	startOffset      int64
	endOffset        int64
	currentOffset    int64

	// Reader cache to avoid recreating readers for overlapping ranges
	readerCache map[string]io.ReadCloser
}

type limitedReadCloser struct {
	reader io.Reader
	closer io.Closer
}

func newLimitedReadCloser(base io.ReadCloser, limit int64) io.ReadCloser {
	if limit <= 0 {
		return base
	}
	return &limitedReadCloser{
		reader: io.LimitReader(base, limit),
		closer: base,
	}
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	return l.reader.Read(p)
}

func (l *limitedReadCloser) Close() error {
	return l.closer.Close()
}
