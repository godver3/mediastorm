package prewarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/datastore"
	"novastream/models"
	"novastream/services/playback"
)

// HistoryProvider provides access to continue watching data
type HistoryProvider interface {
	ListContinueWatching(userID string) ([]models.SeriesWatchState, error)
}

// UsersProvider provides access to user profiles
type UsersProvider interface {
	ListAll() []models.User
}

// ClientsProvider provides the known clients associated with a profile.
type ClientsProvider interface {
	ListByUser(userID string) []models.Client
}

// ScopeKeyFunc returns the effective prequeue settings scope for a profile/client.
type ScopeKeyFunc func(userID, clientID, titleID string) string

// DebridURLRefresher refreshes debrid direct URLs to keep them alive
type DebridURLRefresher interface {
	GetDirectURL(ctx context.Context, path string) (string, error)
}

// WarmEntry represents a pre-warmed playable title.
type WarmEntry struct {
	TitleID          string                   `json:"titleId"`
	TitleName        string                   `json:"titleName"`
	UserID           string                   `json:"userId"`
	SettingsScopeKey string                   `json:"settingsScopeKey,omitempty"`
	MediaType        string                   `json:"mediaType"`
	Year             int                      `json:"year,omitempty"`
	ImdbID           string                   `json:"imdbId,omitempty"`
	TargetEpisode    *models.EpisodeReference `json:"targetEpisode,omitempty"`
	PrequeueID       string                   `json:"prequeueId"`
	StreamPath       string                   `json:"streamPath,omitempty"`
	LastRefresh      time.Time                `json:"lastRefresh"`
	LastResolve      time.Time                `json:"lastResolve"`
	Error            string                   `json:"error,omitempty"`
	ExpiresAt        time.Time                `json:"expiresAt"`
}

// SyncResult contains the result of a prewarm cycle
type SyncResult struct {
	Warmed  int
	Skipped int
	Failed  int
	Removed int
}

const continueWatchingPrewarmMaxAge = 14 * 24 * time.Hour
const invalidatedPrequeueRetryDelay = time.Hour
const prewarmNoResultsReleaseRetryDelay = 15 * time.Minute
const prewarmNoResultsUpcomingRetryDelay = 30 * time.Minute
const prewarmNoResultsCurrentYearRetryDelay = time.Hour
const prewarmStableReResolveDefaultDays = 7
const prewarmStableReResolveMinDays = 1
const prewarmStableReResolveMaxDays = 30
const prewarmRenewalLead = 8 * time.Minute
const prewarmWorkerTimeout = 15 * time.Minute
const prewarmTransientFailureRetryDelay = time.Minute

const (
	PrewarmShelfSelectionsConfigKey = "shelfSelections"
	PrewarmItemScopeAll             = "all"
	PrewarmItemScopeDisplayed       = "displayed"
)

// ShelfSelection controls which home shelf is warmed by a scheduled task.
// Continue Watching uses PlayedWithinDays; all other shelves use ItemScope.
type ShelfSelection struct {
	ID               string `json:"id"`
	ItemScope        string `json:"itemScope,omitempty"`
	PlayedWithinDays int    `json:"playedWithinDays,omitempty"`
}

// ShelfItem is the common playable-title shape returned by a home shelf.
type ShelfItem struct {
	TitleID     string
	TitleName   string
	MediaType   string
	Year        int
	ImdbID      string
	ExternalIDs map[string]string
}

// ShelfProvider resolves playable items from a profile's effective home shelf.
type ShelfProvider interface {
	ListPrewarmShelfItems(ctx context.Context, userID, shelfID, itemScope string) ([]ShelfItem, error)
}

// ParseShelfSelections parses and normalizes the scheduled-task shelf config.
// Tasks created before shelf selection existed retain the legacy behavior.
func ParseShelfSelections(taskConfig map[string]string) ([]ShelfSelection, error) {
	raw := ""
	if taskConfig != nil {
		raw = strings.TrimSpace(taskConfig[PrewarmShelfSelectionsConfigKey])
	}
	if raw == "" {
		return []ShelfSelection{{ID: "continue-watching", PlayedWithinDays: 14}}, nil
	}

	var selections []ShelfSelection
	if err := json.Unmarshal([]byte(raw), &selections); err != nil {
		return nil, fmt.Errorf("invalid pre-warm shelf selections: %w", err)
	}
	if len(selections) == 0 {
		return nil, errors.New("pre-warm requires at least one home shelf")
	}
	if len(selections) > 100 {
		return nil, errors.New("pre-warm supports at most 100 home shelves")
	}

	seen := make(map[string]bool, len(selections))
	for i := range selections {
		selection := &selections[i]
		selection.ID = strings.TrimSpace(selection.ID)
		if selection.ID == "" {
			return nil, errors.New("pre-warm shelf id is required")
		}
		if seen[selection.ID] {
			return nil, fmt.Errorf("pre-warm shelf %q is selected more than once", selection.ID)
		}
		seen[selection.ID] = true

		if selection.ID == "continue-watching" {
			if selection.PlayedWithinDays == 0 {
				selection.PlayedWithinDays = 14
			}
			if selection.PlayedWithinDays < 1 || selection.PlayedWithinDays > 3650 {
				return nil, errors.New("continue-watching played-within days must be between 1 and 3650")
			}
			selection.ItemScope = ""
			continue
		}

		selection.ItemScope = strings.ToLower(strings.TrimSpace(selection.ItemScope))
		if selection.ItemScope == "" {
			selection.ItemScope = PrewarmItemScopeAll
		}
		if selection.ItemScope != PrewarmItemScopeAll && selection.ItemScope != PrewarmItemScopeDisplayed {
			return nil, fmt.Errorf("pre-warm shelf %q item scope must be all or displayed", selection.ID)
		}
		selection.PlayedWithinDays = 0
	}
	return selections, nil
}

// Service manages pre-warming of configured home-shelf items.
type Service struct {
	mu      sync.RWMutex
	entries map[string]*WarmEntry // key: "titleID:userID:settingsScopeKey"
	path    string                // persistence file path
	store   *datastore.DataStore  // PostgreSQL backing store (nil = JSON file mode)

	// Ad-hoc entries adopted from user prequeue requests (key: prequeueID, value: adoption time)
	adhocMu      sync.RWMutex
	adhocEntries map[string]time.Time

	historySvc      HistoryProvider
	usersSvc        UsersProvider
	shelfProvider   ShelfProvider
	clientsSvc      ClientsProvider
	prequeueStore   *playback.PrequeueStore
	debridStreaming DebridURLRefresher
	movieInfo       MovieInfoProvider
	movieMemoMu     sync.Mutex
	movieMemo       map[string]movieMemoEntry
	configManager   *config.Manager
	workerFn        playback.PrequeueWorkerFunc
	scopedWorkerFn  playback.ScopedPrequeueWorkerFunc
	scopeKeyFn      ScopeKeyFunc
	jitterFn        func() time.Duration // override inter-item jitter (for testing)
	workerTimeout   time.Duration        // override per-item resolution timeout (for testing)

	ctx    context.Context
	cancel context.CancelFunc
}

func hasReusablePreparation(entry *playback.PrequeueEntry) bool {
	if entry == nil {
		return false
	}
	return entry.MigrationAdopted || len(entry.AudioTracks) > 0 || len(entry.SubtitleTracks) > 0
}

func prequeueReadyForWarmReuse(entry *playback.PrequeueEntry) bool {
	return entry != nil &&
		entry.Status == playback.PrequeueStatusReady &&
		strings.TrimSpace(entry.StreamPath) != "" &&
		hasReusablePreparation(entry)
}

func continueWatchingActivityAt(state models.SeriesWatchState) time.Time {
	activityAt := state.UpdatedAt
	if state.LastWatched.WatchedAt.After(activityAt) {
		activityAt = state.LastWatched.WatchedAt
	}
	return activityAt.UTC()
}

func isRecentContinueWatchingActivity(state models.SeriesWatchState, cutoff time.Time) bool {
	activityAt := continueWatchingActivityAt(state)
	return !activityAt.IsZero() && !activityAt.Before(cutoff)
}

// NewService creates a new prewarm service. If storageDir is provided, warm entries
// are persisted to prewarm.json and survive restarts.
func NewService(cfgManager *config.Manager, storageDir string) *Service {
	svc := &Service{
		entries:       make(map[string]*WarmEntry),
		adhocEntries:  make(map[string]time.Time),
		configManager: cfgManager,
	}

	if strings.TrimSpace(storageDir) != "" {
		svc.path = filepath.Join(storageDir, "prewarm.json")
		if err := svc.load(); err != nil {
			log.Printf("[prewarm] Warning: failed to load persisted data: %v", err)
		}
	}

	return svc
}

// SetHistoryService sets the history provider
// SetMovieInfoProvider lets pre-warm read movie release windows, so a movie's
// re-search interval follows its home release date instead of its year.
func (s *Service) SetMovieInfoProvider(provider MovieInfoProvider) {
	s.movieInfo = provider
}

func (s *Service) SetHistoryService(svc HistoryProvider) {
	s.historySvc = svc
}

// SetUsersService sets the users provider
func (s *Service) SetUsersService(svc UsersProvider) {
	s.usersSvc = svc
}

// SetShelfProvider sets the home-shelf resolver used by configured prewarm tasks.
func (s *Service) SetShelfProvider(provider ShelfProvider) {
	s.shelfProvider = provider
}

// SetClientsService sets the clients provider used for client-scoped prewarm.
func (s *Service) SetClientsService(svc ClientsProvider) {
	s.clientsSvc = svc
}

// SetPrequeueStore sets the prequeue store for creating prequeue entries
func (s *Service) SetPrequeueStore(store *playback.PrequeueStore) {
	s.prequeueStore = store
}

// SetDebridStreaming sets the debrid URL refresher
func (s *Service) SetDebridStreaming(provider DebridURLRefresher) {
	s.debridStreaming = provider
}

// SetWorkerFunc sets the prequeue worker function for resolving items
func (s *Service) SetWorkerFunc(fn playback.PrequeueWorkerFunc) {
	s.workerFn = fn
}

// SetScopedWorkerFunc sets the worker used for scoped profile/client prewarm entries.
func (s *Service) SetScopedWorkerFunc(fn playback.ScopedPrequeueWorkerFunc) {
	s.scopedWorkerFn = fn
}

// SetScopeKeyFunc sets the resolver used to decide whether a profile/client needs its own prequeue.
func (s *Service) SetScopeKeyFunc(fn ScopeKeyFunc) {
	s.scopeKeyFn = fn
}

// SetDataStore sets the PostgreSQL backing store for persistence.
// If entries were already loaded from JSON, they are discarded and reloaded from the database.
func (s *Service) SetDataStore(store *datastore.DataStore) {
	s.store = store
	if err := s.load(); err != nil {
		log.Printf("[prewarm] Warning: failed to reload from database: %v", err)
	}
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

func (s *Service) scopeKey(userID, clientID, titleID string) string {
	if s.scopeKeyFn == nil {
		return playback.DefaultPrequeueSettingsScopeKey
	}
	scopeKey := strings.TrimSpace(s.scopeKeyFn(userID, clientID, titleID))
	if scopeKey == "" {
		return playback.DefaultPrequeueSettingsScopeKey
	}
	return scopeKey
}

func (s *Service) runWorker(ctx context.Context, titleID, titleName, imdbID, mediaType string, year int, userID, clientID, settingsScopeKey string, targetEpisode *models.EpisodeReference) (string, error) {
	timeout := s.workerTimeout
	if timeout <= 0 {
		timeout = prewarmWorkerTimeout
	}
	workerCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type workerResult struct {
		prequeueID string
		err        error
	}
	resultCh := make(chan workerResult, 1)
	go func() {
		var result workerResult
		if s.scopedWorkerFn != nil {
			result.prequeueID, result.err = s.scopedWorkerFn(workerCtx, titleID, titleName, imdbID, mediaType, year, userID, clientID, settingsScopeKey, targetEpisode)
		} else {
			result.prequeueID, result.err = s.workerFn(workerCtx, titleID, titleName, imdbID, mediaType, year, userID, targetEpisode)
		}
		resultCh <- result
	}()

	select {
	case result := <-resultCh:
		return result.prequeueID, result.err
	case <-workerCtx.Done():
		// A resolver can become wedged after selecting a candidate if one of its
		// cleanup goroutines never returns. Do not let that one item keep the
		// scheduler's taskRunning flag set forever. Recover a concurrently-ready
		// entry if possible; otherwise cancel and remove the abandoned work.
		if s.prequeueStore != nil {
			if entry, ok := s.prequeueStore.GetByTitleUserScope(titleID, userID, settingsScopeKey); ok {
				if prequeueReadyForWarmReuse(entry) && playback.EpisodeReferencesMatch(targetEpisode, entry.TargetEpisode) {
					return entry.ID, nil
				}
				s.prequeueStore.CancelWork(entry.ID)
				s.prequeueStore.Delete(entry.ID)
			}
		}
		if errors.Is(workerCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("prequeue worker timed out after %s: %w", timeout, workerCtx.Err())
		}
		return "", fmt.Errorf("prequeue worker canceled: %w", workerCtx.Err())
	}
}
