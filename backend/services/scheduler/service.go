package scheduler

import (
	"context"
	"fmt"
	"log"
	"math"
	"runtime/debug"
	"sync"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/backup"
	"novastream/services/epg"
	"novastream/services/history"
	"novastream/services/jellyfin"
	"novastream/services/localmedia"
	"novastream/services/plex"
	"novastream/services/prewarm"
	"novastream/services/scrob"
	"novastream/services/simkl"
	"novastream/services/trakt"
	"novastream/services/watchlist"
)

// Service manages scheduled task execution
type Service struct {
	qualityPresets     QualityPresetSyncer
	configManager      *config.Manager
	plexClient         *plex.Client
	traktClient        *trakt.Client
	simklClient        *simkl.Client
	scrobClient        *scrob.Client
	jellyfinClient     *jellyfin.Client
	usersService       schedulerUsersProvider
	watchlistService   *watchlist.Service
	epgService         *epg.Service
	backupService      *backup.Service
	historyService     *history.Service
	metadataService    schedulerMetadataService
	prewarmService     *prewarm.Service
	localMediaService  localMediaScanner
	remoteMediaService remoteMediaSyncer
	livePlaylistWarmer livePlaylistWarmer

	// Runtime state
	mu      sync.RWMutex
	running bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	// Task state tracking (in-memory, not persisted)
	taskRunning         map[string]bool
	taskMu              sync.RWMutex
	lastFullSyncTimes   map[string]time.Time // tracks last full Trakt history sync per task ID
	lastFullSyncTimesMu sync.Mutex

	// Remote history key sets from previous bidirectional history syncs.
	historySnapshots historySyncSnapshotStore
}

type schedulerUsersProvider interface {
	Exists(id string) bool
	ListAll() []models.User
}

type localMediaScanner interface {
	ListLibraries(ctx context.Context) ([]models.LocalMediaLibrary, error)
	// RunScan runs a library scan to completion (synchronous).
	RunScan(ctx context.Context, libraryID string) (models.LocalMediaScanSummary, error)
	// WatchLibraries scans these libraries, and no others, when their files change.
	WatchLibraries(ctx context.Context, libraries []models.LocalMediaLibrary)
}

type schedulerMetadataService interface {
	SeriesDetailsLite(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	// Artwork warming for watchlist items imported without posters.
	GetTextPosterURL(mediaType string, tmdbID int64, tvdbID int64) string
	MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
	SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
}

type livePlaylistWarmer interface {
	WarmPlaylistCache(ctx context.Context) (int, error)
}

// SyncResult contains the result of a sync operation including dry run details
type SyncResult struct {
	Count    int
	DryRun   bool
	ToAdd    []config.DryRunItem
	ToRemove []config.DryRunItem
	Message  string // Optional message for display
	Config   map[string]string
}

type traktHistoryState struct {
	watchedAt time.Time
}

const (
	traktPlaybackWatchedThreshold = 90.0
)

// NewService creates a new scheduler service
func NewService(
	configManager *config.Manager,
	plexClient *plex.Client,
	traktClient *trakt.Client,
	watchlistService *watchlist.Service,
) *Service {
	return &Service{
		configManager:     configManager,
		plexClient:        plexClient,
		traktClient:       traktClient,
		watchlistService:  watchlistService,
		taskRunning:       make(map[string]bool),
		lastFullSyncTimes: make(map[string]time.Time),
	}
}

// Start begins the scheduler background loop
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return nil
	}

	loopCtx, cancel := context.WithCancel(ctx)
	s.ctx, s.cancel = loopCtx, cancel
	s.running = true

	// Start the main scheduler loop
	s.wg.Add(1)
	go s.schedulerLoop(loopCtx)

	log.Println("[scheduler] Scheduler service started")
	return nil
}

// taskContext returns the scheduler's context for task execution. It is never
// nil: before Start it is context.Background() (manual runs), after Stop it is
// the cancelled scheduler context.
func (s *Service) taskContext() context.Context {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// Stop gracefully stops the scheduler
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	wasRunning := s.running
	cancel := s.cancel
	if wasRunning {
		s.running = false
		// Keep s.ctx: it is cancelled below, so tasks still holding or later
		// reading it see a cancelled context instead of a nil one.
		s.cancel = nil
	}
	s.mu.Unlock()

	if wasRunning && cancel != nil {
		cancel()
	}

	// Wait for all tasks to complete with timeout
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		if wasRunning {
			log.Println("[scheduler] Scheduler service stopped gracefully")
		}
	case <-ctx.Done():
		log.Println("[scheduler] Scheduler service stopped (timeout)")
	}

	return nil
}

// schedulerLoop is the main background loop that checks for tasks to run
func (s *Service) schedulerLoop(ctx context.Context) {
	defer s.wg.Done()

	// Load check interval from settings
	settings, err := s.configManager.Load()
	if err != nil {
		log.Printf("[scheduler] Failed to load settings: %v", err)
		return
	}

	checkInterval := time.Duration(settings.ScheduledTasks.CheckIntervalSeconds) * time.Second
	if checkInterval < time.Second {
		checkInterval = 60 * time.Second
	}

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	// Run check immediately on start
	s.checkAndRunTasks()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkAndRunTasks()
		}
	}
}

// checkAndRunTasks checks all enabled tasks and runs those that are due
func (s *Service) checkAndRunTasks() {
	settings, err := s.configManager.Load()
	if err != nil {
		log.Printf("[scheduler] Failed to load settings: %v", err)
		return
	}

	for _, task := range settings.ScheduledTasks.Tasks {
		if !task.Enabled {
			continue
		}

		if s.shouldRun(task) {
			s.startTask(task)
		}
	}
	s.watchScannedLibraries(settings.ScheduledTasks.Tasks)
}

// shouldRun checks if a task is due to run
func (s *Service) shouldRun(task config.ScheduledTask) bool {
	// Check if already running
	s.taskMu.RLock()
	if s.taskRunning[task.ID] {
		s.taskMu.RUnlock()
		return false
	}
	s.taskMu.RUnlock()

	// "once" tasks that have already run should not run again
	if task.Frequency == config.ScheduledTaskFrequencyOnce && task.LastRunAt != nil {
		return false
	}

	// Never run before
	if task.LastRunAt == nil {
		return true
	}

	if task.Type == config.ScheduledTaskTypeEPGRefresh && task.Frequency != config.ScheduledTaskFrequencyOnce {
		s.mu.RLock()
		guide := s.epgService
		s.mu.RUnlock()
		if guide != nil && guide.HDHomeRunRefreshDue() {
			return true
		}
	}
	interval := s.getInterval(task.Type, task.Frequency)
	return time.Since(*task.LastRunAt) >= interval
}

// getInterval returns the duration for a given task type and frequency.
// Prewarm tasks run often enough to renew the shortest 15-minute dynamic TTL
// before cleanup removes it.
func (s *Service) getInterval(taskType config.ScheduledTaskType, freq config.ScheduledTaskFrequency) time.Duration {
	if taskType == config.ScheduledTaskTypePrewarm {
		return 10 * time.Minute
	}
	switch freq {
	case config.ScheduledTaskFrequency1Min:
		return 1 * time.Minute
	case config.ScheduledTaskFrequency5Min:
		return 5 * time.Minute
	case config.ScheduledTaskFrequency15Min:
		return 15 * time.Minute
	case config.ScheduledTaskFrequency30Min:
		return 30 * time.Minute
	case config.ScheduledTaskFrequencyHourly:
		return 1 * time.Hour
	case config.ScheduledTaskFrequency6Hours:
		return 6 * time.Hour
	case config.ScheduledTaskFrequency12Hours:
		return 12 * time.Hour
	case config.ScheduledTaskFrequencyDaily:
		return 24 * time.Hour
	case config.ScheduledTaskFrequencyOnce:
		return time.Duration(math.MaxInt64)
	default:
		return 24 * time.Hour
	}
}

func (s *Service) SetLocalMediaService(ls *localmedia.Service) {
	s.localMediaService = ls
}

func (s *Service) SetLivePlaylistWarmer(warmer livePlaylistWarmer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.livePlaylistWarmer = warmer
}

// Reserve the task before launching its goroutine. Manual and scheduled starts
// can race; only one may own the running slot and publish its final result.
func (s *Service) startTask(task config.ScheduledTask) bool {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	if s.taskRunning[task.ID] {
		return false
	}
	s.taskRunning[task.ID] = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.executeTask(task)
	}()
	return true
}

// executeTask runs an already reserved task and updates its status.
func (s *Service) executeTask(task config.ScheduledTask) {
	defer func() {
		s.taskMu.Lock()
		delete(s.taskRunning, task.ID)
		s.taskMu.Unlock()
	}()
	// A panicking task must not take down the whole process. Log it, record the
	// task as failed and let the deferred cleanup above free the running slot so
	// it reschedules normally.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[scheduler] Task %s (%s) panicked: %v\n%s", task.Name, task.Type, r, debug.Stack())
			s.updateTaskStatus(task.ID, fmt.Errorf("task panicked: %v", r), SyncResult{})
		}
	}()

	log.Printf("[scheduler] Executing task: %s (%s)", task.Name, task.Type)

	var err error
	var result SyncResult

	switch task.Type {
	case config.ScheduledTaskTypePlexWatchlistSync:
		result, err = s.executePlexWatchlistSync(task)
	case config.ScheduledTaskTypeTraktListSync:
		result, err = s.executeTraktListSync(task)
	case config.ScheduledTaskTypeEPGRefresh:
		result, err = s.executeEPGRefresh(task)
	case config.ScheduledTaskTypePlaylistRefresh:
		result, err = s.executePlaylistRefresh(task)
	case config.ScheduledTaskTypeBackup:
		result, err = s.executeBackup(task)
	case config.ScheduledTaskTypeLocalMediaScan:
		result, err = s.executeLocalMediaScan(task)
	case config.ScheduledTaskTypeTraktHistorySync:
		result, err = s.executeTraktHistorySync(task)
	case config.ScheduledTaskTypeSimklHistorySync:
		result, err = s.executeSimklHistorySync(task)
	case config.ScheduledTaskTypeSimklWatchlistSync:
		result, err = s.executeSimklWatchlistSync(task)
	case config.ScheduledTaskTypeScrobHistorySync:
		result, err = s.executeScrobHistorySync(task)
	case config.ScheduledTaskTypeScrobWatchlistSync:
		result, err = s.executeScrobWatchlistSync(task)
	case config.ScheduledTaskTypePrewarm:
		result, err = s.executePrewarm(task)
	case config.ScheduledTaskTypePlexHistorySync:
		result, err = s.executePlexHistorySync(task)
	case config.ScheduledTaskTypeJellyfinFavoritesSync:
		result, err = s.executeJellyfinFavoritesSync(task)
	case config.ScheduledTaskTypeJellyfinHistorySync:
		result, err = s.executeJellyfinHistorySync(task)
	case config.ScheduledTaskTypeMDBListWatchlistSync:
		result, err = s.executeMDBListWatchlistSync(task)
	case config.ScheduledTaskTypeMDBListHistorySync:
		result, err = s.executeMDBListHistorySync(task)
	case config.ScheduledTaskTypeQualityPresetSync:
		result, err = s.executeQualityPresetSync(task)
	default:
		log.Printf("[scheduler] Unknown task type: %s", task.Type)
		return
	}

	// Update task status in settings
	s.updateTaskStatus(task.ID, err, result)

	// After a successful watchlist sync, enrich items that were imported without
	// artwork. External sources (Plex/Trakt/MDBList/Jellyfin) provide only IDs,
	// so the metadata cache is cold and thumbnails stay blank until warmed. This
	// makes re-running the sync populate posters without a manual remove/re-add.
	if err == nil && isWatchlistSyncTask(task.Type) {
		s.enrichSyncedWatchlistArtwork(task)
	}
}

// isWatchlistSyncTask reports whether a task imports items into the local
// watchlist (and therefore may need artwork enrichment afterwards).
func isWatchlistSyncTask(t config.ScheduledTaskType) bool {
	switch t {
	case config.ScheduledTaskTypePlexWatchlistSync,
		config.ScheduledTaskTypeTraktListSync,
		config.ScheduledTaskTypeMDBListWatchlistSync,
		config.ScheduledTaskTypeSimklWatchlistSync,
		config.ScheduledTaskTypeScrobWatchlistSync,
		config.ScheduledTaskTypeJellyfinFavoritesSync:
		return true
	default:
		return false
	}
}

// enrichSyncedWatchlistArtwork warms the metadata cache and persists artwork for
// the synced profile's watchlist items that arrived without a poster.
func (s *Service) enrichSyncedWatchlistArtwork(task config.ScheduledTask) {
	s.mu.RLock()
	meta := s.metadataService
	s.mu.RUnlock()
	if meta == nil || s.watchlistService == nil {
		return
	}
	profileID, err := s.resolveTaskProfileID(task)
	if err != nil {
		return
	}
	if n := s.watchlistService.EnrichMissingArtwork([]string{profileID}, meta); n > 0 {
		log.Printf("[scheduler] Enriched artwork for %d watchlist items after %s", n, task.Type)
	}
}
