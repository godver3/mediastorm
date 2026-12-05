package prewarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/datastore"
	"novastream/models"
	"novastream/services/debrid"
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

func (s *Service) warmContinueWatchingScope(
	ctx context.Context,
	state models.SeriesWatchState,
	user models.User,
	mediaType string,
	imdbID string,
	targetEpisode *models.EpisodeReference,
	settingsScopeKey string,
	clientID string,
	maxAge time.Duration,
	resolveCount *int,
	result *SyncResult,
) error {
	key := entryKey(state.SeriesID, user.ID, settingsScopeKey)

	s.mu.RLock()
	existing, hasExisting := s.entries[key]
	s.mu.RUnlock()

	if hasExisting && existing.PrequeueID != "" {
		if entry, ok := s.prequeueStore.Get(existing.PrequeueID); ok && prequeueReadyForWarmReuse(entry) {
			// Only reuse the warmed stream if it still targets the current next-up
			// episode. For actively-airing series (e.g. anime with absolute numbering
			// like One Piece) the next-up episode advances while the old stream stays
			// healthy; without this guard the worker would keep the stale episode warm
			// forever and the user would face a cold resolve on open.
			if playback.EpisodeReferencesMatch(targetEpisode, entry.TargetEpisode) {
				expiresAt := s.prequeueExpiry(existing.LastResolve, entry, targetEpisode, state.Year, mediaType)
				s.setPrequeueExpiry(existing.PrequeueID, expiresAt)
				s.mu.Lock()
				if current, ok := s.entries[key]; ok {
					current.Error = ""
					if current.StreamPath == "" {
						current.StreamPath = entry.StreamPath
					}
					if current.ExpiresAt.Before(expiresAt) {
						current.ExpiresAt = expiresAt
					}
					current.LastRefresh = time.Now()
				}
				s.mu.Unlock()
				result.Skipped++
				return nil
			}
			log.Printf("[prewarm] Re-warming %q for user %s scope=%s: next-up episode advanced (warm=%s, next=%s)",
				state.SeriesTitle, user.Name, settingsScopeKey,
				episodeRefLabel(entry.TargetEpisode), episodeRefLabel(targetEpisode))
		} else if existing.Error != "" && time.Now().Before(existing.ExpiresAt) && !transientPrewarmFailureReady(existing, time.Now()) {
			log.Printf("[prewarm] Skipping %q for user %s scope=%s: previous failure retry at %v (%s)",
				state.SeriesTitle, user.Name, settingsScopeKey, existing.ExpiresAt, existing.Error)
			result.Skipped++
			return nil
		} else {
			log.Printf("[prewarm] Re-warming %q for user %s scope=%s: existing prequeue missing track metadata or not ready",
				state.SeriesTitle, user.Name, settingsScopeKey)
		}
	}

	if pqEntry, ok := s.prequeueStore.GetByTitleUserScope(state.SeriesID, user.ID, settingsScopeKey); ok &&
		prequeueReadyForWarmReuse(pqEntry) &&
		playback.EpisodeReferencesMatch(targetEpisode, pqEntry.TargetEpisode) {
		expiresAt := s.prequeueExpiry(pqEntry.CreatedAt, pqEntry, targetEpisode, state.Year, mediaType)
		s.setPrequeueExpiry(pqEntry.ID, expiresAt)
		s.mu.Lock()
		s.entries[key] = &WarmEntry{
			TitleID:          state.SeriesID,
			TitleName:        state.SeriesTitle,
			UserID:           user.ID,
			SettingsScopeKey: settingsScopeKey,
			MediaType:        mediaType,
			Year:             state.Year,
			ImdbID:           imdbID,
			TargetEpisode:    targetEpisode,
			PrequeueID:       pqEntry.ID,
			StreamPath:       pqEntry.StreamPath,
			LastResolve:      pqEntry.CreatedAt,
			LastRefresh:      time.Now(),
			ExpiresAt:        expiresAt,
		}
		s.mu.Unlock()
		log.Printf("[prewarm] Adopted existing prequeue entry %s for %q scope=%s (skipping resolve)", pqEntry.ID, state.SeriesTitle, settingsScopeKey)
		result.Skipped++
		return nil
	}

	if shared := s.findReusableWarmEntry(state.SeriesID, user.ID, settingsScopeKey, targetEpisode); shared != nil {
		if pqEntry, ok := s.prequeueStore.Get(shared.PrequeueID); ok &&
			prequeueReadyForWarmReuse(pqEntry) &&
			playback.EpisodeReferencesMatch(targetEpisode, pqEntry.TargetEpisode) {
			expiresAt := s.prequeueExpiry(shared.LastResolve, pqEntry, targetEpisode, state.Year, mediaType)
			s.setPrequeueExpiry(pqEntry.ID, expiresAt)
			s.mu.Lock()
			s.entries[key] = &WarmEntry{
				TitleID:          state.SeriesID,
				TitleName:        state.SeriesTitle,
				UserID:           user.ID,
				SettingsScopeKey: settingsScopeKey,
				MediaType:        mediaType,
				Year:             state.Year,
				ImdbID:           imdbID,
				TargetEpisode:    targetEpisode,
				PrequeueID:       pqEntry.ID,
				StreamPath:       pqEntry.StreamPath,
				LastResolve:      shared.LastResolve,
				LastRefresh:      time.Now(),
				ExpiresAt:        expiresAt,
			}
			s.mu.Unlock()
			log.Printf("[prewarm] Reused shared warm entry %s for %q user %s scope=%s (source user=%s)",
				pqEntry.ID, state.SeriesTitle, user.Name, settingsScopeKey, shared.UserID)
			result.Skipped++
			return nil
		}
	}

	if *resolveCount > 0 {
		var jitter time.Duration
		if s.jitterFn != nil {
			jitter = s.jitterFn()
		} else {
			jitter = time.Duration(30+rand.Intn(91)) * time.Second
		}
		if jitter > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(jitter):
			}
		}
	}

	log.Printf("[prewarm] Warming: %q (%s) for user %s client=%s scope=%s", state.SeriesTitle, mediaType, user.Name, clientID, settingsScopeKey)
	(*resolveCount)++

	prequeueID, err := s.runWorker(ctx, state.SeriesID, state.SeriesTitle, imdbID, mediaType, state.Year, user.ID, clientID, settingsScopeKey, targetEpisode)
	if errors.Is(err, playback.ErrPrequeueLibraryCopy) {
		// Played from a local library: nothing to warm, and not a failure.
		result.Skipped++
		return nil
	}
	if errors.Is(err, playback.ErrPrequeueInProgress) {
		// A client-initiated prequeue for this title is mid-resolve. Leave it
		// running and record nothing, so the next cycle adopts it once ready.
		log.Printf("[prewarm] Skipping %q for user %s scope=%s: %v", state.SeriesTitle, user.Name, settingsScopeKey, err)
		result.Skipped++
		return nil
	}
	lastResolve := time.Now()

	warmEntry := &WarmEntry{
		TitleID:          state.SeriesID,
		TitleName:        state.SeriesTitle,
		UserID:           user.ID,
		SettingsScopeKey: settingsScopeKey,
		MediaType:        mediaType,
		Year:             state.Year,
		ImdbID:           imdbID,
		TargetEpisode:    targetEpisode,
		PrequeueID:       prequeueID,
		LastResolve:      lastResolve,
		ExpiresAt:        lastResolve.Add(maxAge),
	}

	if err != nil {
		warmEntry.Error = err.Error()
		warmEntry.ExpiresAt = time.Now().Add(prewarmFailureRetryDelay(err, targetEpisode, state.Year, mediaType))
		result.Failed++
		log.Printf("[prewarm] Failed to warm %q for user %s client=%s scope=%s (retry after %v): %v",
			state.SeriesTitle, user.Name, clientID, settingsScopeKey, time.Until(warmEntry.ExpiresAt).Round(time.Minute), err)
	} else {
		if pqEntry, ok := s.prequeueStore.Get(prequeueID); !ok || !prequeueReadyForWarmReuse(pqEntry) {
			warmEntry.Error = "prequeue resolved without reusable preparation metadata"
			warmEntry.PrequeueID = ""
			warmEntry.StreamPath = ""
			warmEntry.ExpiresAt = time.Now().Add(prewarmNoResultsReleaseRetryDelay)
			result.Failed++
			log.Printf("[prewarm] Failed to warm %q for user %s client=%s scope=%s (retry after %v): resolved prequeue %s is not reusable",
				state.SeriesTitle, user.Name, clientID, settingsScopeKey, time.Until(warmEntry.ExpiresAt).Round(time.Minute), prequeueID)
		} else {
			warmEntry.StreamPath = pqEntry.StreamPath
			warmEntry.LastRefresh = time.Now()
			warmEntry.ExpiresAt = s.prequeueExpiry(lastResolve, pqEntry, targetEpisode, state.Year, mediaType)
			s.prequeueStore.Update(prequeueID, func(e *playback.PrequeueEntry) {
				e.ExpiresAt = warmEntry.ExpiresAt
			})
			result.Warmed++
			log.Printf("[prewarm] Warmed: %q for user %s client=%s scope=%s (prequeueID=%s)", state.SeriesTitle, user.Name, clientID, settingsScopeKey, prequeueID)
		}
	}

	s.mu.Lock()
	s.entries[key] = warmEntry
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist after warming %q: %v", state.SeriesTitle, err)
	}
	s.mu.Unlock()
	return nil
}

func (s *Service) setPrequeueExpiry(prequeueID string, expiresAt time.Time) {
	if s.prequeueStore == nil || strings.TrimSpace(prequeueID) == "" || expiresAt.IsZero() {
		return
	}
	s.prequeueStore.Update(prequeueID, func(e *playback.PrequeueEntry) {
		e.ExpiresAt = expiresAt
	})
}

// AdoptEntry registers an ad-hoc prequeue entry with prewarm so it stays alive.
// Called by the prequeue handler after creating an ad-hoc entry.
func (s *Service) AdoptEntry(prequeueID string) {
	s.adhocMu.Lock()
	defer s.adhocMu.Unlock()
	s.adhocEntries[prequeueID] = time.Now()
	log.Printf("[prewarm] Adopted ad-hoc prequeue entry %s", prequeueID)
}

// UpdateFromPrequeue refreshes an existing warm entry after a replacement
// prequeue finishes resolving.
func (s *Service) UpdateFromPrequeue(prequeueID string) {
	if s.prequeueStore == nil {
		return
	}

	pqEntry, ok := s.prequeueStore.Get(prequeueID)
	if !ok || !prequeueReadyForWarmReuse(pqEntry) {
		return
	}

	key := entryKey(pqEntry.TitleID, pqEntry.UserID, pqEntry.SettingsScopeKey)
	adopted := s.isAdoptedPrequeueID(prequeueID)
	s.mu.Lock()
	defer s.mu.Unlock()

	warmEntry, ok := s.entries[key]
	if !ok {
		if !adopted {
			return
		}
		warmEntry = &WarmEntry{
			ExpiresAt: pqEntry.ExpiresAt,
		}
		s.entries[key] = warmEntry
	}

	warmEntry.TitleID = pqEntry.TitleID
	warmEntry.TitleName = pqEntry.TitleName
	warmEntry.UserID = pqEntry.UserID
	warmEntry.SettingsScopeKey = pqEntry.SettingsScopeKey
	warmEntry.MediaType = pqEntry.MediaType
	warmEntry.Year = pqEntry.Year
	warmEntry.TargetEpisode = pqEntry.TargetEpisode
	warmEntry.PrequeueID = pqEntry.ID
	warmEntry.StreamPath = pqEntry.StreamPath
	warmEntry.LastRefresh = time.Now()
	warmEntry.LastResolve = time.Now()
	warmEntry.Error = ""
	if warmEntry.ExpiresAt.IsZero() || pqEntry.ExpiresAt.After(warmEntry.ExpiresAt) {
		warmEntry.ExpiresAt = pqEntry.ExpiresAt
	}

	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist updated warm entry %s: %v", key, err)
	}
	log.Printf("[prewarm] Updated warm entry %s from ready prequeue %s", key, prequeueID)
}

// InvalidatePrequeue puts warm references to a proven-bad prequeue into retry backoff.
func (s *Service) InvalidatePrequeue(prequeueID string) {
	prequeueID = strings.TrimSpace(prequeueID)
	if prequeueID == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	invalidated := 0
	retryAt := time.Now().Add(invalidatedPrequeueRetryDelay)
	for key, entry := range s.entries {
		if entry.PrequeueID != prequeueID {
			continue
		}
		entry.Error = "prequeue invalidated after playback failure"
		entry.PrequeueID = ""
		entry.StreamPath = ""
		entry.LastRefresh = time.Now()
		entry.ExpiresAt = retryAt
		s.entries[key] = entry
		invalidated++
	}

	if invalidated == 0 {
		return
	}

	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist invalidation for prequeue %s: %v", prequeueID, err)
	}
	log.Printf("[prewarm] Invalidated %d warm entrie(s) for prequeue %s (retry after %s)", invalidated, prequeueID, retryAt.Format(time.RFC3339))
}

// RestorePrequeueEntries re-creates PrequeueStore entries from persisted warm data.
// Call this after wiring all dependencies and before starting the service.
func (s *Service) RestorePrequeueEntries() {
	if s.prequeueStore == nil {
		log.Printf("[prewarm] RestorePrequeueEntries: no prequeue store set, skipping")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	log.Printf("[prewarm] RestorePrequeueEntries: %d entries loaded from disk (path=%s)", len(s.entries), s.path)

	now := time.Now()
	restored := 0
	removed := 0

	for key, entry := range s.entries {
		// Remove expired entries
		if now.After(entry.ExpiresAt) {
			log.Printf("[prewarm] Removing expired entry: %s (%s) expired=%v", key, entry.TitleName, entry.ExpiresAt)
			delete(s.entries, key)
			removed++
			continue
		}

		// Keep failed entries if their retry TTL hasn't expired yet
		if entry.Error != "" {
			if now.Before(entry.ExpiresAt) {
				log.Printf("[prewarm] Keeping failed entry %s (%s) until retry at %v", key, entry.TitleName, entry.ExpiresAt)
			} else {
				log.Printf("[prewarm] Removing expired failed entry: %s (%s)", key, entry.TitleName)
				delete(s.entries, key)
				removed++
			}
			continue
		}

		// Remove entries with no stream path (incomplete)
		if entry.StreamPath == "" {
			log.Printf("[prewarm] Removing entry with no stream: %s (%s)", key, entry.TitleName)
			delete(s.entries, key)
			removed++
			continue
		}

		// Check if the prequeue store already has a valid entry for this title+user
		// (loaded from prequeue.json which contains full track data)
		if existing, ok := s.prequeueStore.GetByTitleUserScope(entry.TitleID, entry.UserID, entry.SettingsScopeKey); ok && prequeueReadyForWarmReuse(existing) {
			entry.PrequeueID = existing.ID
			restored++
			log.Printf("[prewarm] Reused existing prequeue entry %s for %s (from prequeue.json)", existing.ID, entry.TitleName)
			continue
		}

		// No existing prequeue entry found with full metadata. Keep warm metadata,
		// but force a fresh resolve on next prewarm/details request instead of
		// recreating a title-only ready entry that lacks audio/subtitle tracks.
		entry.PrequeueID = ""
		log.Printf("[prewarm] Deferring restore for %s (%s): missing prequeue entry with tracks, will re-warm",
			key, entry.TitleName)
	}

	if restored > 0 || removed > 0 {
		log.Printf("[prewarm] Restored %d warm entries from disk (%d expired/removed)", restored, removed)
	}
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to save after restore: %v", err)
	}
}

// Start begins the background URL refresh ticker
func (s *Service) Start(ctx context.Context) {
	s.ctx, s.cancel = context.WithCancel(ctx)

	refreshInterval := s.getRefreshInterval()

	go func() {
		ticker := time.NewTicker(refreshInterval)
		defer ticker.Stop()

		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				if err := s.RefreshURLs(s.ctx); err != nil {
					log.Printf("[prewarm] URL refresh error: %v", err)
				}
			}
		}
	}()

	log.Printf("[prewarm] Background URL refresh started (interval: %v)", refreshInterval)
}

// Stop stops the background refresh
func (s *Service) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
}

// RunOnce performs a legacy-compatible prewarm cycle.
func (s *Service) RunOnce(ctx context.Context) (SyncResult, error) {
	return s.RunOnceWithConfig(ctx, nil)
}

// RunOnceWithConfig performs a prewarm cycle for the configured home shelves.
func (s *Service) RunOnceWithConfig(ctx context.Context, taskConfig map[string]string) (SyncResult, error) {
	if s.historySvc == nil || s.usersSvc == nil || (s.workerFn == nil && s.scopedWorkerFn == nil) {
		return SyncResult{}, fmt.Errorf("prewarm service not fully configured")
	}
	selections, err := ParseShelfSelections(taskConfig)
	if err != nil {
		return SyncResult{}, err
	}
	for _, selection := range selections {
		if selection.ID != "continue-watching" && s.shelfProvider == nil {
			return SyncResult{}, fmt.Errorf("prewarm home shelf provider is not configured for %q", selection.ID)
		}
	}

	var result SyncResult

	// Get all profiles
	users := s.usersSvc.ListAll()
	if len(users) == 0 {
		log.Printf("[prewarm] No profiles found, skipping")
		return result, nil
	}

	maxAge := s.getMaxAge()
	// Track which entries are still selected by at least one configured shelf.
	activeKeys := make(map[string]bool)

	// Track which keys have been processed in this cycle to avoid duplicates
	// (can happen when multiple profiles share the same user ID)
	processedKeys := make(map[string]bool)

	for _, user := range users {
		states, err := s.historySvc.ListContinueWatching(user.ID)
		if err != nil {
			log.Printf("[prewarm] Failed to get continue watching for user %s: %v", user.Name, err)
			continue
		}

		continueByID := make(map[string]models.SeriesWatchState, len(states))
		continueByIMDB := make(map[string]models.SeriesWatchState, len(states))
		for _, state := range states {
			continueByID[state.SeriesID] = state
			if imdbID := continueWatchingIMDBID(state); imdbID != "" {
				continueByIMDB[imdbID] = state
			}
		}

		resolveCount := 0
		for _, selection := range selections {
			candidates := make([]models.SeriesWatchState, 0)
			if selection.ID == "continue-watching" {
				activityCutoff := time.Now().UTC().Add(-time.Duration(selection.PlayedWithinDays) * 24 * time.Hour)
				for _, state := range states {
					if !isRecentContinueWatchingActivity(state, activityCutoff) {
						result.Skipped++
						continue
					}
					candidates = append(candidates, state)
				}
			} else {
				shelfItems, shelfErr := s.shelfProvider.ListPrewarmShelfItems(ctx, user.ID, selection.ID, selection.ItemScope)
				if shelfErr != nil {
					return result, fmt.Errorf("load pre-warm shelf %q for profile %s: %w", selection.ID, user.Name, shelfErr)
				}
				for _, item := range shelfItems {
					state, ok := shelfItemWatchState(item, continueByID, continueByIMDB)
					if !ok {
						result.Skipped++
						continue
					}
					candidates = append(candidates, state)
				}
			}

			for _, state := range candidates {

				profileScopeKey := s.scopeKey(user.ID, "", state.SeriesID)
				key := entryKey(state.SeriesID, user.ID, profileScopeKey)
				activeKeys[key] = true
				activeKeys[entryKey(state.SeriesID, user.ID)] = true

				// A title may appear on multiple selected shelves; resolve it once.
				if processedKeys[key] {
					result.Skipped++
					continue
				}
				processedKeys[key] = true

				// Determine target episode.
				var targetEpisode *models.EpisodeReference
				mediaType := "movie"

				if state.NextEpisode != nil && state.NextEpisode.SeasonNumber > 0 {
					targetEpisode = state.NextEpisode
					mediaType = "series"
				} else if state.LastWatched.SeasonNumber > 0 {
					// Has episode info but no next episode — it's a series that's been fully watched.
					continue
				}

				imdbID := continueWatchingIMDBID(state)

				if err := s.warmContinueWatchingScope(ctx, state, user, mediaType, imdbID, targetEpisode, profileScopeKey, "", maxAge, &resolveCount, &result); err != nil {
					return result, err
				}

				if s.clientsSvc == nil {
					continue
				}
				seenScopes := map[string]bool{profileScopeKey: true}
				for _, client := range s.clientsSvc.ListByUser(user.ID) {
					clientScopeKey := s.scopeKey(user.ID, client.ID, state.SeriesID)
					if seenScopes[clientScopeKey] {
						continue
					}
					seenScopes[clientScopeKey] = true
					clientKey := entryKey(state.SeriesID, user.ID, clientScopeKey)
					activeKeys[clientKey] = true
					processedKeys[clientKey] = true
					if err := s.warmContinueWatchingScope(ctx, state, user, mediaType, imdbID, targetEpisode, clientScopeKey, client.ID, maxAge, &resolveCount, &result); err != nil {
						return result, err
					}
				}
			}
		}
	}

	// Persist any adopted entries in bulk
	s.mu.Lock()
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist after adoption pass: %v", err)
	}
	s.mu.Unlock()

	// Remove entries that are no longer selected (but keep ad-hoc adopted ones).
	s.mu.Lock()
	for key := range s.entries {
		if !activeKeys[key] && !s.isAdoptedEntry(s.entries[key]) {
			log.Printf("[prewarm] Removing stale warm entry: %s", key)
			delete(s.entries, key)
			result.Removed++
		}
	}
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist warm entries: %v", err)
	}
	s.mu.Unlock()

	// Re-resolve expired prequeue entries (dynamic TTL refresh)
	reResolved := s.reResolveExpired(ctx)

	// Prune ad-hoc entries older than 24h that aren't in continue watching
	pruned := s.pruneAdhocEntries(activeKeys)

	log.Printf("[prewarm] Cycle complete: warmed=%d skipped=%d failed=%d removed=%d reResolved=%d adhocPruned=%d",
		result.Warmed, result.Skipped, result.Failed, result.Removed, reResolved, pruned)

	return result, nil
}

func continueWatchingIMDBID(state models.SeriesWatchState) string {
	if state.ExternalIDs == nil {
		return ""
	}
	if imdbID := strings.TrimSpace(state.ExternalIDs["imdbId"]); imdbID != "" {
		return imdbID
	}
	return strings.TrimSpace(state.ExternalIDs["imdb"])
}

func shelfItemWatchState(item ShelfItem, continueByID, continueByIMDB map[string]models.SeriesWatchState) (models.SeriesWatchState, bool) {
	item.TitleID = strings.TrimSpace(item.TitleID)
	item.TitleName = strings.TrimSpace(item.TitleName)
	if item.TitleID == "" || item.TitleName == "" {
		return models.SeriesWatchState{}, false
	}
	if state, ok := continueByID[item.TitleID]; ok {
		return state, true
	}
	imdbID := strings.TrimSpace(item.ImdbID)
	if imdbID == "" && item.ExternalIDs != nil {
		imdbID = strings.TrimSpace(item.ExternalIDs["imdbId"])
		if imdbID == "" {
			imdbID = strings.TrimSpace(item.ExternalIDs["imdb"])
		}
	}
	if imdbID != "" {
		if state, ok := continueByIMDB[imdbID]; ok {
			return state, true
		}
	}

	mediaType := strings.ToLower(strings.TrimSpace(item.MediaType))
	state := models.SeriesWatchState{
		SeriesID:    item.TitleID,
		SeriesTitle: item.TitleName,
		Year:        item.Year,
		ExternalIDs: item.ExternalIDs,
	}
	if state.ExternalIDs == nil {
		state.ExternalIDs = map[string]string{}
	}
	if imdbID != "" {
		state.ExternalIDs["imdbId"] = imdbID
	}
	if mediaType == "series" || mediaType == "tv" || mediaType == "show" {
		state.NextEpisode = &models.EpisodeReference{SeasonNumber: 1, EpisodeNumber: 1}
	} else if mediaType != "movie" {
		return models.SeriesWatchState{}, false
	}
	return state, true
}

// RefreshURLs refreshes debrid URLs for all warm entries to keep them alive
func (s *Service) RefreshURLs(ctx context.Context) error {
	if s.debridStreaming == nil {
		return nil
	}

	refreshInterval := s.getRefreshInterval()

	s.mu.RLock()
	entries := make([]*WarmEntry, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e)
	}
	s.mu.RUnlock()

	refreshed := 0
	for _, entry := range entries {
		if entry.StreamPath == "" || entry.Error != "" {
			continue
		}

		// Pre-resolved external URLs (e.g. AIOStreams/Comet "/api/v1/proxy/..."
		// links) are not debrid paths and can't be kept alive by re-unrestricting.
		// They expire when the upstream addon refreshes and must be re-searched
		// instead. Attempting GetDirectURL on them only logs a spurious
		// "invalid debrid path format" warning every cycle. Staleness is handled
		// by the stream-path validator (which probes the URL) and by 404
		// invalidation at playback time, both of which force a fresh resolve.
		if isExternalStreamURL(entry.StreamPath) {
			continue
		}

		// AllDebrid counts every unlock as a generated link and suspends
		// accounts that create many links without downloading them. Its
		// unlocked links stay valid for hours and are resolved lazily (and
		// cached) when playback starts, so a timed refresh only adds links.
		if isAllDebridStreamPath(entry.StreamPath) {
			continue
		}

		if time.Since(entry.LastRefresh) < refreshInterval {
			continue
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		_, err := s.debridStreaming.GetDirectURL(ctx, entry.StreamPath)
		// A proxied provider resolves and caches the link but withholds it.
		if err != nil && !errors.Is(err, debrid.ErrDirectURLProxied) {
			log.Printf("[prewarm] URL refresh warning for %q: %v (URL may still work)", entry.TitleName, err)
			continue
		}

		s.mu.Lock()
		entry.LastRefresh = time.Now()
		s.mu.Unlock()
		refreshed++
	}

	if refreshed > 0 {
		log.Printf("[prewarm] Refreshed %d URLs", refreshed)
	}
	return nil
}

// GetWarm returns a warm entry for the given title+user, or nil if not found
func (s *Service) GetWarm(titleID, userID string) *playback.WarmRef {
	return s.GetWarmScoped(titleID, userID, playback.DefaultPrequeueSettingsScopeKey)
}

// GetWarmScoped returns a warm entry for the given title+user+settings scope.
func (s *Service) GetWarmScoped(titleID, userID, settingsScopeKey string) *playback.WarmRef {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now()
	entry := s.entries[entryKey(titleID, userID, settingsScopeKey)]
	if !warmEntryReusableAt(entry, now) {
		entry = s.findWarmEntryLocked(titleID, userID, settingsScopeKey, now)
	}
	if entry == nil {
		return nil
	}

	return &playback.WarmRef{
		PrequeueID: entry.PrequeueID,
	}
}

func (s *Service) findReusableWarmEntry(titleID, userID, settingsScopeKey string, targetEpisode *models.EpisodeReference) *WarmEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry := s.findWarmEntryLocked(titleID, userID, settingsScopeKey, time.Now())
	if entry == nil {
		return nil
	}
	if entry.TargetEpisode != nil && !playback.EpisodeReferencesMatch(targetEpisode, entry.TargetEpisode) {
		return nil
	}
	return entry
}

func (s *Service) findWarmEntryLocked(titleID, userID, settingsScopeKey string, now time.Time) *WarmEntry {
	scopeKey := normalizeEntryScopeKey(settingsScopeKey)
	var newest *WarmEntry
	for _, entry := range s.entries {
		if !warmEntryReusableAt(entry, now) ||
			entry.TitleID != titleID ||
			entry.UserID == userID ||
			normalizeEntryScopeKey(entry.SettingsScopeKey) != scopeKey {
			continue
		}
		if newest == nil || entry.LastRefresh.After(newest.LastRefresh) || entry.LastResolve.After(newest.LastResolve) {
			newest = entry
		}
	}
	return newest
}

func warmEntryReusableAt(entry *WarmEntry, now time.Time) bool {
	return entry != nil &&
		entry.Error == "" &&
		entry.PrequeueID != "" &&
		!now.After(entry.ExpiresAt)
}

// ListAll returns all warm entries (for admin viewer)
func (s *Service) ListAll() []*WarmEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]*WarmEntry, 0, len(s.entries))
	for _, e := range s.entries {
		result = append(result, e)
	}
	return result
}

// load reads persisted warm entries from disk or database
func (s *Service) load() error {
	if s.useDB() {
		rows, err := s.store.Prewarm().List(context.Background())
		if err != nil {
			return fmt.Errorf("load prewarm from db: %w", err)
		}
		s.entries = make(map[string]*WarmEntry, len(rows))
		for _, data := range rows {
			var e WarmEntry
			if err := json.Unmarshal(data, &e); err != nil {
				log.Printf("[prewarm] Warning: failed to unmarshal db entry: %v", err)
				continue
			}
			s.entries[entryKey(e.TitleID, e.UserID, e.SettingsScopeKey)] = &e
		}
		log.Printf("[prewarm] Loaded %d warm entries from database", len(s.entries))
		return nil
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // First run
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", s.path, err)
	}
	defer file.Close()

	var stored []*WarmEntry
	if err := json.NewDecoder(file).Decode(&stored); err != nil {
		return fmt.Errorf("decode %s: %w", s.path, err)
	}

	s.entries = make(map[string]*WarmEntry, len(stored))
	for _, e := range stored {
		s.entries[entryKey(e.TitleID, e.UserID, e.SettingsScopeKey)] = e
	}
	log.Printf("[prewarm] Loaded %d warm entries from disk", len(stored))
	return nil
}

// saveLocked writes warm entries to disk or database atomically. Caller must hold s.mu.
func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	if s.path == "" {
		return nil
	}

	items := make([]*WarmEntry, 0, len(s.entries))
	for _, e := range s.entries {
		items = append(items, e)
	}

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(items); err != nil {
		file.Close()
		os.Remove(tmp)
		return fmt.Errorf("encode: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(tmp)
		return fmt.Errorf("sync: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// syncToDB writes the full in-memory prewarm state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	repo := s.store.Prewarm()

	// Upsert all in-memory entries
	for key, entry := range s.entries {
		data, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("marshal prewarm entry %s: %w", key, err)
		}
		if err := repo.Upsert(ctx, key, entry.TitleID, entry.UserID, data, entry.ExpiresAt); err != nil {
			return fmt.Errorf("upsert prewarm entry %s: %w", key, err)
		}
	}

	// Delete entries from DB that are no longer in memory
	dbRows, err := repo.List(ctx)
	if err != nil {
		return fmt.Errorf("list prewarm from db for cleanup: %w", err)
	}
	memKeys := make(map[string]bool, len(s.entries))
	for key := range s.entries {
		memKeys[key] = true
	}
	for _, data := range dbRows {
		var e WarmEntry
		if err := json.Unmarshal(data, &e); err != nil {
			continue
		}
		key := entryKey(e.TitleID, e.UserID, e.SettingsScopeKey)
		if !memKeys[key] {
			_ = repo.Delete(ctx, key)
		}
	}

	return nil
}

// getRefreshInterval returns the URL refresh interval from config (default: 8 minutes)
func (s *Service) getRefreshInterval() time.Duration {
	if s.configManager != nil {
		settings, err := s.configManager.Load()
		if err == nil {
			for _, task := range settings.ScheduledTasks.Tasks {
				if task.Type == config.ScheduledTaskTypePrewarm {
					if val, ok := task.Config["refreshIntervalMin"]; ok {
						if mins, err := strconv.Atoi(val); err == nil && mins > 0 {
							return time.Duration(mins) * time.Minute
						}
					}
					break
				}
			}
		}
	}
	return 8 * time.Minute
}

// getMaxAge returns how long warm entries stay valid (default: 12 hours)
func (s *Service) getMaxAge() time.Duration {
	if s.configManager != nil {
		settings, err := s.configManager.Load()
		if err == nil {
			for _, task := range settings.ScheduledTasks.Tasks {
				if task.Type == config.ScheduledTaskTypePrewarm {
					if val, ok := task.Config["maxAgeHours"]; ok {
						if hours, err := strconv.Atoi(val); err == nil && hours > 0 {
							return time.Duration(hours) * time.Hour
						}
					}
					break
				}
			}
		}
	}
	return 12 * time.Hour
}

func (s *Service) getStableReResolveInterval() time.Duration {
	days := prewarmStableReResolveDefaultDays
	if s.configManager != nil {
		settings, err := s.configManager.Load()
		if err == nil {
			for _, task := range settings.ScheduledTasks.Tasks {
				if task.Type != config.ScheduledTaskTypePrewarm {
					continue
				}
				if val, ok := task.Config["stableReresolveDays"]; ok {
					if parsed, err := strconv.Atoi(val); err == nil {
						days = parsed
					}
				}
				break
			}
		}
	}
	if days < prewarmStableReResolveMinDays {
		days = prewarmStableReResolveMinDays
	}
	if days > prewarmStableReResolveMaxDays {
		days = prewarmStableReResolveMaxDays
	}
	return time.Duration(days) * 24 * time.Hour
}

func (s *Service) dynamicTTL(titleID string, targetEpisode *models.EpisodeReference, year int, mediaType string) time.Duration {
	if targetEpisode == nil && strings.EqualFold(strings.TrimSpace(mediaType), "movie") {
		if ttl, ok := s.movieDynamicTTL(titleID, year); ok {
			return ttl
		}
	}
	var airDate, airDateTimeUTC string
	if targetEpisode != nil {
		airDate = targetEpisode.AirDate
		airDateTimeUTC = targetEpisode.AirDateTimeUTC
	}
	return playback.DynamicTTLWithStableTTL(airDate, airDateTimeUTC, year, mediaType, s.getStableReResolveInterval())
}

func (s *Service) prequeueExpiry(lastResolve time.Time, entry *playback.PrequeueEntry, targetEpisode *models.EpisodeReference, year int, mediaType string) time.Time {
	if entry != nil {
		if targetEpisode == nil {
			targetEpisode = entry.TargetEpisode
		}
		if year == 0 {
			year = entry.Year
		}
		if strings.TrimSpace(mediaType) == "" {
			mediaType = entry.MediaType
		}
		if lastResolve.IsZero() {
			lastResolve = entry.CreatedAt
		}
	}
	if lastResolve.IsZero() {
		lastResolve = time.Now()
	}
	titleID := ""
	if entry != nil {
		titleID = entry.TitleID
	}
	ttl := s.dynamicTTL(titleID, targetEpisode, year, mediaType)
	if ttl <= 0 {
		ttl = s.getStableReResolveInterval()
	}
	return lastResolve.Add(ttl)
}

// reResolveExpired renews prequeue entries shortly before their dynamic TTL
// expires so cleanup cannot create a cold interval between scheduler cycles.
// Returns the number of entries re-resolved.
func (s *Service) reResolveExpired(ctx context.Context) int {
	if s.prequeueStore == nil || (s.workerFn == nil && s.scopedWorkerFn == nil) {
		return 0
	}

	expired := s.prequeueStore.ListExpiringBefore(time.Now().Add(prewarmRenewalLead))
	if len(expired) == 0 {
		return 0
	}

	reResolved := 0
	for _, entry := range expired {
		select {
		case <-ctx.Done():
			return reResolved
		default:
		}

		log.Printf("[prewarm] Re-resolving expired prequeue %s (%s) for user %s",
			entry.ID, entry.TitleName, entry.UserID)

		var imdbID string
		var targetEpisode *models.EpisodeReference
		if entry.TargetEpisode != nil {
			targetEpisode = entry.TargetEpisode
		}

		key := entryKey(entry.TitleID, entry.UserID, entry.SettingsScopeKey)
		s.mu.RLock()
		if warmEntry := s.entries[key]; warmEntry != nil {
			imdbID = warmEntry.ImdbID
		}
		s.mu.RUnlock()

		// Renew with the same effective preferences as the original entry.
		// A scope restricted to the video a client plays as it is (Avoid Video
		// Transcoding) is renewed under the same restriction: the scope
		// carries it, and it is compared without it.
		var clientID string
		baseScopeKey := playback.WithoutCopyVideoScope(entry.SettingsScopeKey)
		if s.clientsSvc != nil && baseScopeKey != s.scopeKey(entry.UserID, "", entry.TitleID) {
			for _, client := range s.clientsSvc.ListByUser(entry.UserID) {
				if s.scopeKey(entry.UserID, client.ID, entry.TitleID) == baseScopeKey {
					clientID = client.ID
					break
				}
			}
			if clientID == "" {
				log.Printf("[prewarm] Skipping renewal of %s: settings scope no longer matches a client", entry.ID)
				continue
			}
		}
		newPqID, err := s.runWorker(ctx, entry.TitleID, entry.TitleName, imdbID, entry.MediaType, entry.Year, entry.UserID, clientID, entry.SettingsScopeKey, targetEpisode)
		if errors.Is(err, playback.ErrPrequeueLibraryCopy) {
			continue // a local library has it now: playing it opens the file
		}
		if err != nil {
			log.Printf("[prewarm] Re-resolve failed for %s (%s): %v", entry.ID, entry.TitleName, err)
			continue
		}
		lastResolve := time.Now()
		if pqEntry, ok := s.prequeueStore.Get(newPqID); ok {
			expiresAt := s.prequeueExpiry(lastResolve, pqEntry, targetEpisode, entry.Year, entry.MediaType)
			s.prequeueStore.Update(newPqID, func(e *playback.PrequeueEntry) {
				e.ExpiresAt = expiresAt
			})
		}

		// Update warm entry if we have one
		s.mu.Lock()
		if warmEntry, ok := s.entries[key]; ok {
			warmEntry.PrequeueID = newPqID
			warmEntry.LastResolve = lastResolve
			warmEntry.Error = ""
			if pqEntry, ok := s.prequeueStore.Get(newPqID); ok {
				warmEntry.StreamPath = pqEntry.StreamPath
				warmEntry.LastRefresh = time.Now()
				warmEntry.ExpiresAt = s.prequeueExpiry(lastResolve, pqEntry, targetEpisode, entry.Year, entry.MediaType)
			}
		}
		s.mu.Unlock()

		reResolved++
		log.Printf("[prewarm] Re-resolved %s → %s", entry.ID, newPqID)
	}

	if reResolved > 0 {
		s.mu.Lock()
		if err := s.saveLocked(); err != nil {
			log.Printf("[prewarm] Warning: failed to persist after re-resolve: %v", err)
		}
		s.mu.Unlock()
	}

	return reResolved
}

// pruneAdhocEntries removes ad-hoc entries older than 24h that aren't in continue watching.
// Returns the number pruned.
func (s *Service) pruneAdhocEntries(activeKeys map[string]bool) int {
	s.adhocMu.Lock()
	defer s.adhocMu.Unlock()

	now := time.Now()
	pruned := 0
	const adhocMaxAge = 24 * time.Hour

	for pqID, adoptedAt := range s.adhocEntries {
		if now.Sub(adoptedAt) < adhocMaxAge {
			continue
		}

		// Check if this prequeue entry's title+user is in continue watching
		if pqEntry, ok := s.prequeueStore.Get(pqID); ok {
			key := entryKey(pqEntry.TitleID, pqEntry.UserID)
			if activeKeys[key] {
				continue // In continue watching, keep it
			}
		}

		delete(s.adhocEntries, pqID)
		pruned++
		log.Printf("[prewarm] Pruned ad-hoc entry %s (adopted %v ago)", pqID, now.Sub(adoptedAt).Round(time.Minute))
	}

	return pruned
}

// isAdoptedEntry checks if a warm entry corresponds to an adopted ad-hoc prequeue.
func (s *Service) isAdoptedEntry(entry *WarmEntry) bool {
	if entry == nil || entry.PrequeueID == "" {
		return false
	}
	return s.isAdoptedPrequeueID(entry.PrequeueID)
}

func (s *Service) isAdoptedPrequeueID(prequeueID string) bool {
	s.adhocMu.RLock()
	defer s.adhocMu.RUnlock()
	_, adopted := s.adhocEntries[prequeueID]
	return adopted
}

// isExternalStreamURL reports whether a stream path is a pre-resolved external
// HTTP(S) URL (e.g. AIOStreams/Comet proxy links) rather than a debrid/webdav path.
func isExternalStreamURL(streamPath string) bool {
	p := strings.TrimSpace(streamPath)
	return strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://")
}

// isAllDebridStreamPath reports whether a stream path is served by AllDebrid.
func isAllDebridStreamPath(streamPath string) bool {
	p := strings.ToLower(strings.TrimSpace(streamPath))
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimPrefix(p, "webdav/")
	return strings.HasPrefix(p, "debrid/alldebrid/")
}

func entryKey(titleID, userID string, settingsScopeKey ...string) string {
	if len(settingsScopeKey) > 0 {
		return titleID + ":" + userID + ":" + normalizeEntryScopeKey(settingsScopeKey[0])
	}
	return titleID + ":" + userID + ":" + playback.DefaultPrequeueSettingsScopeKey
}

func normalizeEntryScopeKey(scopeKey string) string {
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" {
		return playback.DefaultPrequeueSettingsScopeKey
	}
	return scopeKey
}

// episodeRefLabel renders an episode reference for logging.
func episodeRefLabel(ep *models.EpisodeReference) string {
	if ep == nil {
		return "none"
	}
	if ep.AbsoluteEpisodeNumber > 0 {
		return fmt.Sprintf("S%02dE%02d(abs%d)", ep.SeasonNumber, ep.EpisodeNumber, ep.AbsoluteEpisodeNumber)
	}
	return fmt.Sprintf("S%02dE%02d", ep.SeasonNumber, ep.EpisodeNumber)
}

func targetEpisodeAirDate(ep *models.EpisodeReference) string {
	if ep == nil {
		return ""
	}
	return ep.AirDate
}

func targetEpisodeAirDateTimeUTC(ep *models.EpisodeReference) string {
	if ep == nil {
		return ""
	}
	return ep.AirDateTimeUTC
}

func prewarmFailureRetryDelay(err error, targetEpisode *models.EpisodeReference, year int, mediaType string) time.Duration {
	return prewarmFailureRetryDelayAt(err, targetEpisode, year, mediaType, time.Now())
}

func prewarmFailureRetryDelayAt(err error, targetEpisode *models.EpisodeReference, year int, mediaType string, now time.Time) time.Duration {
	if isTransientPrewarmFailure(err) {
		return prewarmTransientFailureRetryDelay
	}
	baseTTL := playback.DynamicTTL(
		targetEpisodeAirDate(targetEpisode),
		targetEpisodeAirDateTimeUTC(targetEpisode),
		year,
		mediaType,
	)
	if err == nil || !isNoResultsPrewarmFailure(err) || targetEpisode == nil {
		return baseTTL
	}

	if retry, ok := noResultsRetryFromAirDateTime(targetEpisode.AirDateTimeUTC, now); ok {
		return retry
	}
	if retry, ok := noResultsRetryFromAirDate(targetEpisode.AirDate, now); ok {
		return retry
	}
	if targetEpisode.AirDate == "" && targetEpisode.AirDateTimeUTC == "" && year >= now.Year() && strings.EqualFold(mediaType, "series") {
		return prewarmNoResultsCurrentYearRetryDelay
	}
	return baseTTL
}

func isTransientPrewarmFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	errText := strings.ToLower(err.Error())
	return strings.Contains(errText, "cancelled") ||
		strings.Contains(errText, "canceled") ||
		strings.Contains(errText, "deadline exceeded") ||
		strings.Contains(errText, "timed out") ||
		strings.Contains(errText, "timeout")
}

func transientPrewarmFailureReady(entry *WarmEntry, now time.Time) bool {
	if entry == nil || !isTransientPrewarmFailure(errors.New(entry.Error)) {
		return false
	}
	return entry.LastResolve.IsZero() || !now.Before(entry.LastResolve.Add(prewarmTransientFailureRetryDelay))
}

func isNoResultsPrewarmFailure(err error) bool {
	errText := strings.ToLower(err.Error())
	return strings.Contains(errText, "no results found") || strings.Contains(errText, "no results")
}

func noResultsRetryFromAirDateTime(airDateTimeUTC string, now time.Time) (time.Duration, bool) {
	if strings.TrimSpace(airDateTimeUTC) == "" {
		return 0, false
	}
	airTime, err := time.Parse(time.RFC3339, airDateTimeUTC)
	if err != nil {
		return 0, false
	}
	untilAir := airTime.Sub(now.UTC())
	if untilAir <= 24*time.Hour && untilAir > time.Hour {
		return prewarmNoResultsUpcomingRetryDelay, true
	}
	if untilAir <= time.Hour && untilAir >= -24*time.Hour {
		return prewarmNoResultsReleaseRetryDelay, true
	}
	return 0, false
}

func noResultsRetryFromAirDate(airDate string, now time.Time) (time.Duration, bool) {
	if strings.TrimSpace(airDate) == "" {
		return 0, false
	}
	airDay, err := time.Parse("2006-01-02", airDate)
	if err != nil {
		return 0, false
	}
	nowUTC := now.UTC()
	today := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	days := int(airDay.Sub(today).Hours() / 24)
	switch days {
	case -1, 0:
		return prewarmNoResultsReleaseRetryDelay, true
	case 1:
		return prewarmNoResultsUpcomingRetryDelay, true
	default:
		return 0, false
	}
}
