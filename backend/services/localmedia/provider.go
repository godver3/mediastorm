package localmedia

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"novastream/models"
	"novastream/services/streaming"
)

const streamPathPrefix = "localmedia:"

func BuildStreamPath(item models.LocalMediaItem) string {
	filename := strings.TrimSpace(item.FileName)
	if filename == "" {
		filename = filepath.Base(strings.TrimSpace(item.FilePath))
	}
	if filename == "" {
		filename = "stream.bin"
	}
	return streamPathPrefix + strings.TrimSpace(item.ID) + "/" + filename
}

func ParseStreamPath(path string) (string, bool) {
	raw := strings.TrimSpace(path)
	if !strings.HasPrefix(raw, streamPathPrefix) {
		return "", false
	}
	raw = strings.TrimPrefix(raw, streamPathPrefix)
	if slash := strings.IndexByte(raw, '/'); slash >= 0 {
		raw = raw[:slash]
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	return raw, true
}

type Provider struct {
	service *Service
}

func NewProvider(service *Service) *Provider {
	return &Provider{service: service}
}

func (p *Provider) GetDuration(ctx context.Context, path string) (float64, error) {
	if p == nil || p.service == nil {
		return 0, streaming.ErrNotFound
	}
	itemID, ok := ParseStreamPath(path)
	if !ok {
		return 0, streaming.ErrNotFound
	}
	// Duration is catalog metadata only. Playback validation remains the
	// responsibility of ProbeItemForPlayback; avoid another filesystem access
	// here because os.Stat/os.Open can block indefinitely on a stale mount.
	item, err := p.service.repo.GetItem(ctx, itemID)
	if err != nil || item == nil {
		return 0, streaming.ErrNotFound
	}
	if item.Probe == nil || item.Probe.DurationSeconds <= 0 {
		return 0, streaming.ErrNotFound
	}
	return item.Probe.DurationSeconds, nil
}

func (p *Provider) GetDirectURL(ctx context.Context, path string) (string, error) {
	if p == nil || p.service == nil {
		return "", streaming.ErrNotFound
	}

	itemID, ok := ParseStreamPath(path)
	if !ok {
		return "", streaming.ErrNotFound
	}

	item, err := p.service.GetItem(ctx, itemID)
	if err != nil {
		if err == ErrItemNotFound || err == ErrLibraryNotFound {
			return "", streaming.ErrNotFound
		}
		return "", err
	}
	if item == nil {
		return "", streaming.ErrNotFound
	}

	filePath := strings.TrimSpace(item.FilePath)
	if filePath == "" || IsNZBFile(filePath) {
		return "", streaming.ErrNotFound
	}
	return filePath, nil
}

func (p *Provider) Stream(ctx context.Context, req streaming.Request) (*streaming.Response, error) {
	if p == nil || p.service == nil {
		return nil, streaming.ErrNotFound
	}

	itemID, ok := ParseStreamPath(req.Path)
	if !ok {
		return nil, streaming.ErrNotFound
	}

	item, err := p.service.GetItem(ctx, itemID)
	if err != nil {
		if err == ErrItemNotFound || err == ErrLibraryNotFound {
			return nil, streaming.ErrNotFound
		}
		return nil, err
	}
	if item == nil {
		return nil, streaming.ErrNotFound
	}

	filePath := strings.TrimSpace(item.FilePath)
	if filePath == "" || IsNZBFile(filePath) {
		return nil, streaming.ErrNotFound
	}

	file, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, streaming.ErrNotFound
		}
		return nil, fmt.Errorf("open local media file: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("stat local media file: %w", err)
	}
	if info.IsDir() {
		_ = file.Close()
		return nil, streaming.ErrNotFound
	}

	size := info.Size()
	contentType := mime.TypeByExtension(strings.ToLower(filepath.Ext(item.FileName)))
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	headers := make(http.Header)
	headers.Set("Accept-Ranges", "bytes")
	headers.Set("Content-Type", contentType)
	if item.FileName != "" {
		headers.Set("Content-Disposition", inlineContentDisposition(item.FileName))
	}

	if strings.EqualFold(strings.TrimSpace(req.Method), http.MethodHead) {
		headers.Set("Content-Length", strconv.FormatInt(size, 10))
		_ = file.Close()
		return &streaming.Response{
			Headers:       headers,
			Status:        http.StatusOK,
			ContentLength: size,
			Filename:      item.FileName,
		}, nil
	}

	if req.RangeHeader == "" {
		headers.Set("Content-Length", strconv.FormatInt(size, 10))
		return &streaming.Response{
			Body:          file,
			Headers:       headers,
			Status:        http.StatusOK,
			ContentLength: size,
			Filename:      item.FileName,
		}, nil
	}

	start, end, err := streaming.ParseRangeHeader(req.RangeHeader, size)
	if err != nil {
		headers.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		_ = file.Close()
		return &streaming.Response{
			Headers:       headers,
			Status:        http.StatusRequestedRangeNotSatisfiable,
			ContentLength: 0,
			Filename:      item.FileName,
		}, nil
	}

	length := end - start + 1
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("seek local media file: %w", err)
	}

	headers.Set("Content-Length", strconv.FormatInt(length, 10))
	headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	return &streaming.Response{
		Body: struct {
			io.Reader
			io.Closer
		}{
			Reader: io.LimitReader(file, length),
			Closer: file,
		},
		Headers:       headers,
		Status:        http.StatusPartialContent,
		ContentLength: length,
		Filename:      item.FileName,
	}, nil
}

func inlineContentDisposition(filename string) string {
	safe := strings.ReplaceAll(filename, `"`, "")
	return fmt.Sprintf(`inline; filename="%s"`, safe)
}
