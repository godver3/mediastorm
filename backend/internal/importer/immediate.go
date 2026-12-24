package importer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"novastream/internal/database"

	"github.com/javi11/nzbparser"
)

// attemptSABnzbdFallback attempts to send a failed import to an external SABnzbd instance
func (s *Service) attemptSABnzbdFallback(item *database.ImportQueueItem, log *slog.Logger) {
	// Get current configuration
	cfg := s.configGetter()

	// Check if SABnzbd is enabled and fallback is configured
	if cfg.SABnzbd.Enabled == nil || !*cfg.SABnzbd.Enabled {
		log.Debug("SABnzbd fallback not attempted - SABnzbd API not enabled", "queue_id", item.ID)
		return
	}

	if cfg.SABnzbd.FallbackHost == "" {
		log.Debug("SABnzbd fallback not attempted - no fallback host configured", "queue_id", item.ID)
		return
	}

	if cfg.SABnzbd.FallbackAPIKey == "" {
		log.Warn("SABnzbd fallback not attempted - no API key configured", "queue_id", item.ID)
		return
	}

	// Check if the NZB file still exists
	if _, err := os.Stat(item.NzbPath); err != nil {
		log.Warn("SABnzbd fallback not attempted - NZB file not found",
			"queue_id", item.ID,
			"file", item.NzbPath,
			"error", err)
		return
	}

	log.Info("Attempting to send failed import to external SABnzbd",
		"queue_id", item.ID,
		"file", item.NzbPath,
		"fallback_host", cfg.SABnzbd.FallbackHost)

	// Convert priority to SABnzbd format
	priority := s.convertPriorityToSABnzbd(item.Priority)

	// Send to external SABnzbd
	nzoID, err := s.sabnzbdClient.SendNZBFile(
		cfg.SABnzbd.FallbackHost,
		cfg.SABnzbd.FallbackAPIKey,
		item.NzbPath,
		item.Category,
		&priority,
	)

	if err != nil {
		log.Error("Failed to send to external SABnzbd",
			"queue_id", item.ID,
			"file", item.NzbPath,
			"fallback_host", cfg.SABnzbd.FallbackHost,
			"error", err)
		return
	}

	log.Info("Successfully sent failed import to external SABnzbd",
		"queue_id", item.ID,
		"file", item.NzbPath,
		"fallback_host", cfg.SABnzbd.FallbackHost,
		"sabnzbd_nzo_id", nzoID)
}

// ServiceStats holds statistics about the service
type ServiceStats struct {
	IsRunning  bool                 `json:"is_running"`
	Workers    int                  `json:"workers"`
	QueueStats *database.QueueStats `json:"queue_stats,omitempty"`
	ScanInfo   ScanInfo             `json:"scan_info"`
}

// GetStats returns service statistics
func (s *Service) GetStats(ctx context.Context) (*ServiceStats, error) {
	stats := &ServiceStats{
		IsRunning: s.IsRunning(),
		Workers:   s.config.Workers,
		ScanInfo:  s.GetScanStatus(),
	}

	// Add queue statistics
	queueStats, err := s.GetQueueStats(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "Failed to get queue stats", "error", err)
	} else {
		stats.QueueStats = queueStats
	}

	return stats, nil
}

// notifyRcloneVFS is a stub - NovaStream doesn't use rclone VFS
func (s *Service) notifyRcloneVFS(item *database.ImportQueueItem, log *slog.Logger) {
	// NovaStream uses WebDAV instead of rclone, so no VFS notification needed
}

// CalculateFileSizeOnly calculates the total file size from NZB/STRM segments
// This is a lightweight parser that only extracts size information without full processing
func (s *Service) CalculateFileSizeOnly(filePath string) (int64, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return 0, NewNonRetryableError("failed to open file for size calculation", err)
	}
	defer file.Close()

	if strings.HasSuffix(strings.ToLower(filePath), ".strm") {
		return s.calculateStrmFileSize(file)
	} else {
		return s.calculateNzbFileSize(file)
	}
}

// calculateNzbFileSize calculates the total size from NZB file segments
func (s *Service) calculateNzbFileSize(r io.Reader) (int64, error) {
	n, err := nzbparser.Parse(r)
	if err != nil {
		return 0, NewNonRetryableError("failed to parse NZB XML for size calculation", err)
	}

	if len(n.Files) == 0 {
		return 0, NewNonRetryableError("NZB file contains no files", nil)
	}

	var totalSize int64
	par2Pattern := regexp.MustCompile(`(?i)\.par2$|\.p\d+$|\.vol\d+\+\d+\.par2$`)

	for _, file := range n.Files {
		// Skip PAR2 files (same logic as existing parser)
		if par2Pattern.MatchString(file.Filename) {
			continue
		}

		// Sum all segment bytes directly
		for _, segment := range file.Segments {
			totalSize += int64(segment.Bytes)
		}
	}

	return totalSize, nil
}

// calculateStrmFileSize extracts file size from STRM file NXG link
func (s *Service) calculateStrmFileSize(r io.Reader) (int64, error) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && strings.HasPrefix(line, "nxglnk://") {
			u, err := url.Parse(line)
			if err != nil {
				return 0, NewNonRetryableError("invalid NXG URL in STRM file", err)
			}

			fileSizeStr := u.Query().Get("file_size")
			if fileSizeStr == "" {
				return 0, NewNonRetryableError("missing file_size parameter in NXG link", nil)
			}

			fileSize, err := strconv.ParseInt(fileSizeStr, 10, 64)
			if err != nil {
				return 0, NewNonRetryableError("invalid file_size parameter in NXG link", err)
			}

			return fileSize, nil
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, NewNonRetryableError("failed to read STRM file for size calculation", err)
	}

	return 0, NewNonRetryableError("no valid NXG link found in STRM file", nil)
}

// convertPriorityToSABnzbd converts AltMount queue priority to SABnzbd priority format
func (s *Service) convertPriorityToSABnzbd(priority database.QueuePriority) string {
	switch priority {
	case database.QueuePriorityHigh:
		return "2" // High
	case database.QueuePriorityLow:
		return "0" // Low
	default:
		return "1" // Normal
	}
}

// ProcessNZBImmediately processes an NZB file immediately without queuing
// Returns the resulting storage path for the processed content
func (s *Service) ProcessNZBImmediately(ctx context.Context, fileName string, nzbBytes []byte) (string, error) {
	return s.ProcessNZBImmediatelyWithSource(ctx, fileName, nzbBytes, ResolvedNZBSource{})
}

// ProcessNZBImmediatelyWithSource processes an NZB file immediately and records
// the resolved metadata path for future reuse.
func (s *Service) ProcessNZBImmediatelyWithSource(ctx context.Context, fileName string, nzbBytes []byte, source ResolvedNZBSource) (string, error) {
	s.log.InfoContext(ctx, "Processing NZB immediately", "fileName", fileName, "size", len(nzbBytes))
	nzbHash := resolvedNZBHash(nzbBytes)
	if entry, ok, err := s.findResolvedNZB(ctx, nzbBytes); err != nil {
		s.log.WarnContext(ctx, "resolved NZB cache lookup failed", "fileName", fileName, "error", err)
	} else if ok {
		s.log.InfoContext(ctx, "Resolved NZB cache hit", "fileName", fileName, "storagePath", entry.StoragePath)
		return entry.StoragePath, nil
	}

	// Create temp directory for NZBs if it doesn't exist
	tempDir := filepath.Join(os.TempDir(), "novastream-nzbs")
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		return "", fmt.Errorf("create temp dir: %w", err)
	}

	// Generate unique filename
	timestamp := time.Now().UnixNano()
	safeFileName := sanitizeFileName(fileName)
	nzbPath := filepath.Join(tempDir, fmt.Sprintf("%d_%s", timestamp, safeFileName))

	// Write NZB bytes to file
	if err := os.WriteFile(nzbPath, nzbBytes, 0644); err != nil {
		return "", fmt.Errorf("write NZB file: %w", err)
	}

	// Clean up temp file when done
	defer os.Remove(nzbPath)

	s.log.InfoContext(ctx, "Processing NZB file immediately", "nzbPath", nzbPath)

	// Process the NZB file directly
	resultingPath, retryable, err := s.processor.importNzbFile(ctx, nzbPath, "")
	if err != nil {
		return "", fmt.Errorf("process NZB: %w", err)
	}
	if err := s.resolvedCache.put(ctx, nzbHash, fileName, resultingPath, source); err != nil {
		s.log.WarnContext(ctx, "failed to persist resolved NZB cache entry", "fileName", fileName, "storagePath", resultingPath, "error", err)
	}
	if retryable {
		s.log.WarnContext(ctx, "import lacks an archive that may be readable later; keeping it for a short time only", "fileName", fileName, "storagePath", resultingPath)
		s.resolvedCache.keepUntil(nzbHash, time.Now().Add(retryImportAfter))
	}

	s.log.InfoContext(ctx, "Successfully processed NZB immediately", "resultingPath", resultingPath)
	return resultingPath, nil
}

// FindResolvedNZBByDownloadURL returns the cached import of the NZB behind a
// URL. An entry without true may lack files: it is only for use if the NZB,
// which tells, cannot be fetched any more.
func (s *Service) FindResolvedNZBByDownloadURL(ctx context.Context, downloadURL string) (*ResolvedNZBEntry, bool, error) {
	return s.resolvedCache.findByDownloadURL(ctx, downloadURL)
}

func (s *Service) ListResolvedNZBs(ctx context.Context, filter string, page, perPage int) (*ResolvedNZBListResult, error) {
	return s.resolvedCache.list(ctx, filter, page, perPage)
}

func (s *Service) DeleteResolvedNZB(ctx context.Context, key string) error {
	return s.resolvedCache.delete(ctx, key)
}

// HasResolvedNZB reports whether these NZB bytes already have a cached import
// that ProcessNZBImmediately would reuse instead of importing.
func (s *Service) HasResolvedNZB(ctx context.Context, nzbBytes []byte) bool {
	_, ok, err := s.findResolvedNZB(ctx, nzbBytes)
	return err == nil && ok
}

// findResolvedNZB returns the cached import of these NZB bytes, but not one that
// an older importer got wrong. Its files stay, they may be playing; the next
// import takes its place.
func (s *Service) findResolvedNZB(ctx context.Context, nzbBytes []byte) (*ResolvedNZBEntry, bool, error) {
	entry, ok, err := s.resolvedCache.findByNZBHash(ctx, resolvedNZBHash(nzbBytes))
	if err != nil || !ok || !entry.predatesArchiveSets() {
		return entry, ok, err
	}
	if !lacksArchives(nzbBytes, s.resolvedCache.fileSize(*entry)) && !s.resolvedCache.hasWrongLength(*entry) {
		s.resolvedCache.confirm(entry.Key)
		return entry, true, nil
	}
	s.log.InfoContext(ctx, "Not reusing an import that an older importer got wrong", "title", entry.Title, "storagePath", entry.StoragePath)
	return nil, false, nil
}

// lacksArchives reports whether an import by an importer that knew only one
// archive per release may lack some: the names in the NZB show several, or, if
// they hide it, the import is one file much smaller than the archives.
func lacksArchives(nzbBytes []byte, importedFileSize int64) bool {
	normalized, _ := normalizeNzbSubjects(nzbBytes)
	n, err := nzbparser.Parse(bytes.NewReader(normalized))
	if err != nil {
		return false
	}
	sets := archivesByName(n.Files)
	if len(sets) != 1 {
		return len(sets) > 1
	}
	return importedFileSize > 0 && importedFileSize*10 < totalSize(sets[0].files)*6
}

// ForgetResolvedNZB drops the cached import for these NZB bytes, including its
// materialized metadata, so the next ProcessNZBImmediately call re-imports.
// Used when a cached import turns out to hold no playable media: without it a
// broken import (for example from an importer bug since fixed) is reused on
// every playback attempt. A missing entry is not an error.
func (s *Service) ForgetResolvedNZB(ctx context.Context, nzbBytes []byte) error {
	err := s.resolvedCache.delete(ctx, resolvedNZBHash(nzbBytes))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// sanitizeFileName removes unsafe characters from a filename
func sanitizeFileName(name string) string {
	// Remove path separators and other unsafe characters
	unsafe := []string{"/", "\\", ":", "*", "?", "\"", "<", ">", "|"}
	result := name
	for _, char := range unsafe {
		result = strings.ReplaceAll(result, char, "_")
	}
	return result
}
