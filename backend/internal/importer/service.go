package importer

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/database"
	"novastream/internal/nzb/metadata"
	"novastream/internal/pool"
	"novastream/internal/sabnzbd"
)

// ServiceConfig holds configuration for the NZB import service
type ServiceConfig struct {
	Workers int // Number of parallel queue workers (default: 4)
}

// ScanStatus represents the current status of a manual scan
type ScanStatus string

const (
	ScanStatusIdle ScanStatus = "idle"
)

// ScanInfo holds information about the current scan operation
type ScanInfo struct {
	Status      ScanStatus `json:"status"`
	Path        string     `json:"path,omitempty"`
	StartTime   *time.Time `json:"start_time,omitempty"`
	FilesFound  int        `json:"files_found"`
	FilesAdded  int        `json:"files_added"`
	CurrentFile string     `json:"current_file,omitempty"`
	LastError   *string    `json:"last_error,omitempty"`
}

// Service provides NZB import functionality with manual directory scanning and queue-based processing
type Service struct {
	config          ServiceConfig
	database        *database.DB              // Database for processing queue
	metadataService *metadata.MetadataService // Metadata service for file processing
	processor       *Processor
	resolvedCache   *resolvedNZBCache
	configGetter    config.ConfigGetter    // Config getter for dynamic configuration access
	sabnzbdClient   *sabnzbd.SABnzbdClient // SABnzbd client for fallback
	log             *slog.Logger

	// Runtime state
	mu      sync.RWMutex
	running bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	// Worker notification
	workNotify chan struct{} // Notifies workers when new items are added to queue

	// Manual scan state
	scanMu     sync.RWMutex
	scanInfo   ScanInfo
	scanCancel context.CancelFunc
}

// NewService creates a new NZB import service with manual scanning and queue processing capabilities
func NewService(config ServiceConfig, metadataService *metadata.MetadataService, database *database.DB, poolManager pool.Manager, configGetter config.ConfigGetter) (*Service, error) {
	// Set defaults
	if config.Workers == 0 {
		config.Workers = 4
	}

	// Create processor with poolManager for dynamic pool access
	processor := NewProcessor(metadataService, poolManager, configGetter)

	ctx, cancel := context.WithCancel(context.Background())

	service := &Service{
		config:          config,
		metadataService: metadataService,
		database:        database,
		processor:       processor,
		resolvedCache:   newResolvedNZBCache(metadataService),
		configGetter:    configGetter,
		sabnzbdClient:   sabnzbd.NewSABnzbdClient(),
		log:             slog.Default().With("component", "importer-service"),
		ctx:             ctx,
		cancel:          cancel,
		workNotify:      make(chan struct{}, 10), // Larger buffer for multiple notifications
		scanInfo:        ScanInfo{Status: ScanStatusIdle},
	}

	return service, nil
}

// Start starts the NZB import service (queue workers only, manual scanning available via API)
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return fmt.Errorf("service is already started")
	}

	s.log.InfoContext(ctx, "Starting NZB import service",
		"workers", s.config.Workers)

	// Reset any stale queue items from processing/retrying back to pending
	if err := s.database.Repository.ResetStaleItems(); err != nil {
		s.log.ErrorContext(ctx, "Failed to reset stale queue items", "error", err)
		return fmt.Errorf("failed to reset stale queue items: %w", err)
	}

	// Start worker pool for processing queue items
	for i := 0; i < s.config.Workers; i++ {
		s.wg.Add(1)
		go s.workerLoop(i)
	}

	s.running = true
	s.log.InfoContext(ctx, "NZB import service started successfully")

	return nil
}

// Stop stops the NZB import service and all queue workers
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running {
		return nil
	}

	s.log.InfoContext(ctx, "Stopping NZB import service")

	// Cancel all goroutines
	s.cancel()

	// Wait for all goroutines to finish
	s.wg.Wait()

	// Close and recreate notification channel for potential restart
	close(s.workNotify)
	s.workNotify = make(chan struct{}, 10)

	// Recreate context for potential restart
	s.ctx, s.cancel = context.WithCancel(context.Background())

	s.running = false
	s.log.InfoContext(ctx, "NZB import service stopped")

	return nil
}

// Close closes the NZB import service and releases all resources
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		s.cancel()
		s.wg.Wait()
		close(s.workNotify)
	}

	return nil
}

// IsRunning returns whether the service is running
func (s *Service) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// Database returns the database instance for processing
func (s *Service) Database() *database.DB {
	return s.database
}

// GetQueueStats returns current queue statistics from database
func (s *Service) GetQueueStats(ctx context.Context) (*database.QueueStats, error) {
	return s.database.Repository.GetQueueStats()
}

// GetScanStatus returns the current scan status
func (s *Service) GetScanStatus() ScanInfo {
	s.scanMu.RLock()
	defer s.scanMu.RUnlock()
	return s.scanInfo
}

// AddToQueue adds a new NZB file to the import queue with optional category and priority
func (s *Service) AddToQueue(filePath string, relativePath *string, category *string, priority *database.QueuePriority) (*database.ImportQueueItem, error) {
	// Calculate file size before adding to queue
	var fileSize *int64
	if size, err := s.CalculateFileSizeOnly(filePath); err != nil {
		s.log.Warn("Failed to calculate file size", "file", filePath, "error", err)
		// Continue with NULL file size - don't fail the queue addition
		fileSize = nil
	} else {
		fileSize = &size
	}

	// Use default priority if not specified
	itemPriority := database.QueuePriorityNormal
	if priority != nil {
		itemPriority = *priority
	}

	item := &database.ImportQueueItem{
		NzbPath:      filePath,
		RelativePath: relativePath,
		Category:     category,
		Priority:     itemPriority,
		Status:       database.QueueStatusPending,
		RetryCount:   0,
		MaxRetries:   3,
		FileSize:     fileSize,
		CreatedAt:    time.Now(),
	}

	if err := s.database.Repository.AddToQueue(item); err != nil {
		s.log.Error("Failed to add file to queue", "file", filePath, "error", err)
		return nil, err
	}

	if fileSize != nil {
		s.log.Info("Added NZB file to queue", "file", filePath, "queue_id", item.ID, "file_size", *fileSize)
	} else {
		s.log.Info("Added NZB file to queue", "file", filePath, "queue_id", item.ID, "file_size", "unknown")
	}

	// Notify workers that new work is available (non-blocking)
	// Send multiple notifications to ensure all workers are notified
	for i := 0; i < s.config.Workers; i++ {
		select {
		case s.workNotify <- struct{}{}:
		default:
			// Channel buffer full, skip additional notifications
			goto done
		}
	}
done:

	return item, nil
}

// workerLoop processes queue items
func (s *Service) workerLoop(workerID int) {
	defer s.wg.Done()

	log := s.log.With("worker_id", workerID)

	// Get processing interval from configuration
	processingIntervalSeconds := s.configGetter().Import.QueueProcessingIntervalSeconds
	processingInterval := time.Duration(processingIntervalSeconds) * time.Second
	log.Info("Queue worker started", "processing_interval", processingInterval)

	ticker := time.NewTicker(processingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.processQueueItems(workerID)
		case <-s.workNotify:
			// New work available, process immediately
			s.processQueueItems(workerID)
		case <-s.ctx.Done():
			log.Info("Queue worker stopped")
			return
		}
	}
}

// claimItemWithRetry attempts to claim a queue item with exponential backoff retry logic
func (s *Service) claimItemWithRetry(workerID int, log *slog.Logger) (*database.ImportQueueItem, error) {
	const maxRetries = 5
	const baseDelay = 5 * time.Millisecond
	const maxDelay = 200 * time.Millisecond

	for attempt := 0; attempt < maxRetries; attempt++ {
		item, err := s.database.Repository.ClaimNextQueueItem()
		if err == nil {
			if item == nil {
				return nil, nil
			}

			log.Debug("Next item in processing queue", "queue_id", item.ID, "file", item.NzbPath)

			return item, nil
		}

		// Check if this is a database contention error
		if strings.Contains(err.Error(), "database is locked") ||
			strings.Contains(err.Error(), "database is busy") {

			if attempt == maxRetries-1 {
				// Final attempt failed, return the error
				return nil, fmt.Errorf("failed to claim queue item after %d attempts: %w", maxRetries, err)
			}

			// Calculate backoff delay with jitter
			delay := time.Duration(attempt+1) * baseDelay
			if delay > maxDelay {
				delay = maxDelay
			}

			// Add random jitter (0-50% of delay) to prevent thundering herd
			jitter := time.Duration(float64(delay) * (0.5 * float64(workerID%10) / 10.0))
			delay += jitter

			log.Debug("Database contention, retrying claim",
				"attempt", attempt+1,
				"delay", delay,
				"worker_id", workerID)

			time.Sleep(delay)
			continue
		}

		// Non-contention error, return immediately
		return nil, fmt.Errorf("failed to claim queue item: %w", err)
	}

	return nil, fmt.Errorf("failed to claim queue item after %d attempts", maxRetries)
}

// processQueueItems gets and processes pending queue items using two-database workflow
func (s *Service) processQueueItems(workerID int) {
	log := s.log.With("worker_id", workerID)

	// Step 1: Atomically claim next available item from queue database with retry logic
	item, err := s.claimItemWithRetry(workerID, log)
	if err != nil {
		// Only log non-contention errors
		if !strings.Contains(err.Error(), "database is locked") && !strings.Contains(err.Error(), "database is busy") {
			log.Error("Failed to claim next queue item", "error", err)
		}
		return
	}

	if item == nil {
		return // No work to do
	}

	log.Debug("Processing claimed queue item", "queue_id", item.ID, "file", item.NzbPath)

	// Step 3: Process the NZB file and write to main database
	var (
		processingErr error
		resultingPath string
	)
	if item.RelativePath != nil {
		resultingPath, processingErr = s.processor.ProcessNzbFile(s.ctx, item.NzbPath, *item.RelativePath)
	} else {
		resultingPath, processingErr = s.processor.ProcessNzbFile(s.ctx, item.NzbPath, "")
	}

	// Step 4: Update queue database with results
	if processingErr != nil {
		// Handle failure in queue database
		s.handleProcessingFailure(item, processingErr, log)
	} else {
		if err := s.database.Repository.AddStoragePath(item.ID, resultingPath); err != nil {
			log.Error("Failed to mark item as completed", "queue_id", item.ID, "error", err)
		}

		// Mark as completed in queue database
		if err := s.database.Repository.UpdateQueueItemStatus(item.ID, database.QueueStatusCompleted, nil); err != nil {
			log.Error("Failed to mark item as completed", "queue_id", item.ID, "error", err)
		} else {
			log.Info("Successfully processed queue item", "queue_id", item.ID, "file", item.NzbPath)

			// Notify rclone VFS about the new import (async, don't fail on error)
			s.notifyRcloneVFS(item, log)
		}
	}
}

// handleProcessingFailure handles when processing fails
func (s *Service) handleProcessingFailure(item *database.ImportQueueItem, processingErr error, log *slog.Logger) {
	errorMessage := processingErr.Error()

	log.Warn("Processing failed",
		"queue_id", item.ID,
		"file", item.NzbPath,
		"error", processingErr,
		"retry_count", item.RetryCount,
		"max_retries", item.MaxRetries)

	// Check if we should retry
	if !IsNonRetryable(processingErr) && item.RetryCount < item.MaxRetries {
		// Mark for retry in queue database
		if err := s.database.Repository.UpdateQueueItemStatus(item.ID, database.QueueStatusRetrying, &errorMessage); err != nil {
			log.Error("Failed to mark item for retry", "queue_id", item.ID, "error", err)
		} else {
			log.Info("Item marked for retry", "queue_id", item.ID, "retry_count", item.RetryCount+1)
		}
	} else {
		// Max retries exceeded, mark as failed in queue database
		if err := s.database.Repository.UpdateQueueItemStatus(item.ID, database.QueueStatusFailed, &errorMessage); err != nil {
			log.Error("Failed to mark item as failed", "queue_id", item.ID, "error", err)
		} else {
			log.Error("Item failed permanently after max retries",
				"queue_id", item.ID,
				"file", item.NzbPath,
				"retry_count", item.RetryCount)
		}

		// Attempt SABnzbd fallback if configured
		s.attemptSABnzbdFallback(item, log)
	}
}
