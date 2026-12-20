package history

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/datastore"
	"novastream/models"

	"golang.org/x/sync/singleflight"
)

var (
	ErrStorageDirRequired = errors.New("storage directory not provided")
	ErrUserIDRequired     = errors.New("user id is required")
	ErrSeriesIDRequired   = errors.New("series id is required")
	// ErrEpisodeNotAddressable rejects episode writes that cannot be tied to a
	// specific episode: no episode number, no sNNeNN item-id suffix, and no
	// episode-scoped external ID. Persisting them creates rows that can never be
	// matched, updated, or deleted by ID (e.g. title-string episode keys).
	ErrEpisodeNotAddressable = errors.New("episode updates require an episode number, an sNNeNN item id, or an episode-scoped external id")
	seriesDisplayLabelRE     = regexp.MustCompile(`(?i)\s*[•·]\s*S\d{1,4}E\d{1,5}\b.*$`)
)

const (
	continueWatchingCompletionThreshold = 90.0
	traktStopWatchThreshold             = 80.0
	continueWatchingComingSoonWindow    = 7 * 24 * time.Hour
	liveTVRecordingPathSegment          = "/live/recordings/"
	slowPlaybackProgressThreshold       = time.Second
)

// MetadataService provides series and movie metadata for continue watching generation.
type MetadataService interface {
	SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	SeriesDetailsLite(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	SeriesInfo(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error)
	MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
	MovieInfo(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
}

// TraktScrobbler handles syncing watch history to Trakt.
type TraktScrobbler interface {
	// ScrobbleMovie syncs a watched movie to Trakt for a specific user.
	ScrobbleMovie(userID string, tmdbID, tvdbID int, imdbID string, watchedAt time.Time) error
	// ScrobbleEpisode syncs a watched episode to Trakt using show TVDB ID + season/episode for a specific user.
	ScrobbleEpisode(userID string, showTVDBID, season, episode int, watchedAt time.Time, externalIDs map[string]string) error
	// UnscrobbleMovie removes a movie's watched state for a specific user.
	UnscrobbleMovie(userID string, tmdbID, tvdbID int, imdbID string) error
	// UnscrobbleEpisode removes an episode's watched state for a specific user.
	UnscrobbleEpisode(userID string, showTVDBID, season, episode int, externalIDs map[string]string) error
	// IsEnabled returns whether scrobbling is enabled for any account.
	IsEnabled() bool
	// IsEnabledForUser returns whether scrobbling is enabled for a specific user.
	IsEnabledForUser(userID string) bool
}

// TraktRealTimeScrobbler handles real-time scrobble events (start/pause/stop) to Trakt.
type TraktRealTimeScrobbler interface {
	HandleProgressUpdate(userID string, update models.PlaybackProgressUpdate, percentWatched float64)
	StopSession(userID string, update models.PlaybackProgressUpdate, percentWatched float64)
	ClearSession(userID string, update models.PlaybackProgressUpdate)
}

// RealtimePlaybackObserver mirrors playback state to a source server without
// participating in external scrobbling delay rules.
type RealtimePlaybackObserver interface {
	HandleProgressUpdate(userID string, update models.PlaybackProgressUpdate, percentWatched float64)
	StopSession(userID string, update models.PlaybackProgressUpdate, percentWatched float64)
	ClearSession(userID string, update models.PlaybackProgressUpdate)
}

// cachedSeriesMetadata holds cached series details with expiration.
type cachedSeriesMetadata struct {
	details *models.SeriesDetails
	// err is set for negative-cache entries: a recent lookup failed upstream and
	// should not be retried until expiresAt.
	err       error
	cachedAt  time.Time
	expiresAt time.Time
}

// seriesMetadataNegativeCacheTTL bounds how long a failed series metadata
// lookup is remembered before the provider is retried.
const seriesMetadataNegativeCacheTTL = 30 * time.Minute

// seriesStatesCacheTTL is a safety net for the revision-keyed series state
// cache. Revision keying handles every local mutation; the TTL only bounds
// staleness from time-dependent inputs (air dates, metadata cache refresh).
const seriesStatesCacheTTL = 5 * time.Minute

// watchStateRevision identifies the inputs of a user's derived watch state.
// Any mutation of the user's watch history or playback progress bumps user;
// whole-store loads/clears and metadata-service swaps bump global; airtime
// tracks TVmaze airtime refinements. Equal revisions mean equal inputs.
type watchStateRevision struct {
	user    uint64
	global  uint64
	airtime int64
}

// cachedSeriesStates holds a per-user ListSeriesStates result keyed by the
// watch state revision it was built from.
type cachedSeriesStates struct {
	revision  watchStateRevision
	items     []models.SeriesWatchState
	expiresAt time.Time
}

// cachedMovieMetadata holds cached movie details with expiration.
type cachedMovieMetadata struct {
	details   *models.Title
	cachedAt  time.Time
	expiresAt time.Time
}

// cachedSeriesInfo holds cached lightweight series info with expiration.
type cachedSeriesInfo struct {
	info      *models.Title
	cachedAt  time.Time
	expiresAt time.Time
}

// cachedContinueWatching holds cached continue watching response with expiration.
type cachedContinueWatching struct {
	items     []models.SeriesWatchState
	cachedAt  time.Time
	expiresAt time.Time
}

// Service persists watch history for all content (movies, series, episodes).
type Service struct {
	mu                        sync.RWMutex
	store                     *datastore.DataStore
	path                      string
	watchHistPath             string
	playbackProgressPath      string
	states                    map[string]map[string]models.SeriesWatchState // Deprecated: kept for migration only
	watchHistory              map[string]map[string]models.WatchHistoryItem // Manual watch tracking (all media)
	playbackProgress          map[string]map[string]models.PlaybackProgress // userID -> mediaKey -> progress
	persistedWatchHistory     map[historyPersistenceKey][sha256.Size]byte
	persistedPlaybackProgress map[historyPersistenceKey][sha256.Size]byte
	// activePlaybackProgress mirrors the most recent progress heartbeat for each
	// item but is NEVER cleared by watched-marking. It exists so the active-stream
	// dashboard can keep tracking position past the 90% auto-watched threshold
	// (which clears the row from playbackProgress). Entries are pruned by age on
	// read. Not persisted — purely in-memory live state.
	activePlaybackProgress     map[string]map[string]models.PlaybackProgress // userID -> mediaKey -> progress
	metadataService            MetadataService
	airtimeClient              *tvmazeAirtimeClient
	airtimeState               airtimeResolutionState
	traktScrobbler             TraktScrobbler
	bulkSyncTail               map[string]<-chan struct{} // protected by mu; preserves bulk action order per user
	traktRTScrobbler           TraktRealTimeScrobbler
	realtimePlaybackObserver   RealtimePlaybackObserver
	scrobbleStartDelayResolver func(userID, clientID string) time.Duration
	scrobbleStartDelaySessions map[string]*scrobbleStartDelaySession // protected by mu
	metadataCache              map[string]*cachedSeriesMetadata      // seriesID -> metadata (full details)
	seriesInfoCache            map[string]*cachedSeriesInfo          // seriesID -> lightweight info
	movieMetadataCache         map[string]*cachedMovieMetadata       // movieID -> metadata
	metadataCacheTTL           time.Duration
	continueWatchingCache      map[string]*cachedContinueWatching // userID -> continue watching
	continueWatchingTTL        time.Duration
	// Watch state revisions (protected by mu). watchStateSeq is a monotonically
	// increasing sequence; userWatchStateRev records the sequence value of each
	// user's latest mutation and globalWatchStateRev that of the latest
	// whole-store change. See watchStateRevision.
	watchStateSeq        uint64
	userWatchStateRev    map[string]uint64
	globalWatchStateRev  uint64
	seriesStatesCache    map[string]*cachedSeriesStates // userID -> all series states
	seriesStatesBuilds   singleflight.Group             // one in-flight rebuild per user+revision
	changeMu             sync.RWMutex
	watchStateChanged    func(userID string)
	watchEventObserver   WatchEventObserver
	playbackProgressGate chan struct{}
	playbackProgressOnce sync.Once

	// recordingPlayback is told of every progress report (changeMu).
	recordingPlayback func(userID, itemID string, position, percent float64)
}

type continueWatchingRevisionStats struct {
	watchHistoryCount     int
	watchHistoryUpdated   time.Time
	playbackProgressCount int
	hiddenCount           int
	playbackUpdated       time.Time
}

type historyPersistenceKey struct {
	userID string
	itemID string
}

type watchHistoryPersistenceUpsert struct {
	key         historyPersistenceKey
	item        models.WatchHistoryItem
	fingerprint [sha256.Size]byte
}

type playbackProgressPersistenceUpsert struct {
	key         historyPersistenceKey
	item        models.PlaybackProgress
	fingerprint [sha256.Size]byte
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

// NewServiceWithStore creates a history service backed by PostgreSQL.
func NewServiceWithStore(store *datastore.DataStore) (*Service, error) {
	svc := &Service{
		store:                      store,
		states:                     make(map[string]map[string]models.SeriesWatchState),
		watchHistory:               make(map[string]map[string]models.WatchHistoryItem),
		playbackProgress:           make(map[string]map[string]models.PlaybackProgress),
		activePlaybackProgress:     make(map[string]map[string]models.PlaybackProgress),
		scrobbleStartDelaySessions: make(map[string]*scrobbleStartDelaySession),
		metadataCache:              make(map[string]*cachedSeriesMetadata),
		seriesInfoCache:            make(map[string]*cachedSeriesInfo),
		movieMetadataCache:         make(map[string]*cachedMovieMetadata),
		metadataCacheTTL:           24 * time.Hour,
		continueWatchingCache:      make(map[string]*cachedContinueWatching),
		continueWatchingTTL:        10 * time.Minute,
	}

	if err := svc.loadWatchHistory(); err != nil {
		return nil, err
	}

	if err := svc.loadPlaybackProgress(); err != nil {
		return nil, err
	}

	return svc, nil
}

// NewService constructs a history service backed by a JSON file on disk.
func NewService(storageDir string) (*Service, error) {
	if strings.TrimSpace(storageDir) == "" {
		return nil, ErrStorageDirRequired
	}

	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create history dir: %w", err)
	}

	svc := &Service{
		path:                       filepath.Join(storageDir, "watch_history.json"),
		watchHistPath:              filepath.Join(storageDir, "watched_items.json"),
		playbackProgressPath:       filepath.Join(storageDir, "playback_progress.json"),
		states:                     make(map[string]map[string]models.SeriesWatchState),
		watchHistory:               make(map[string]map[string]models.WatchHistoryItem),
		playbackProgress:           make(map[string]map[string]models.PlaybackProgress),
		activePlaybackProgress:     make(map[string]map[string]models.PlaybackProgress),
		scrobbleStartDelaySessions: make(map[string]*scrobbleStartDelaySession),
		metadataCache:              make(map[string]*cachedSeriesMetadata),
		seriesInfoCache:            make(map[string]*cachedSeriesInfo),
		movieMetadataCache:         make(map[string]*cachedMovieMetadata),
		metadataCacheTTL:           24 * time.Hour, // Cache metadata for 24 hours - ensures new episodes are detected daily
		continueWatchingCache:      make(map[string]*cachedContinueWatching),
		continueWatchingTTL:        10 * time.Minute, // Cache continue watching response for 10 minutes - reduces frequent rebuilds
	}

	if err := svc.load(); err != nil {
		return nil, err
	}

	if err := svc.loadWatchHistory(); err != nil {
		return nil, err
	}

	if err := svc.loadPlaybackProgress(); err != nil {
		return nil, err
	}

	return svc, nil
}

// SetMetadataService sets the metadata service for continue watching generation.
func (s *Service) SetMetadataService(metadataService MetadataService) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataService = metadataService
	s.bumpAllWatchStateRevisionsLocked()
}

// SetWatchStateChangedHook registers a callback invoked when a user's watch
// history/progress changes enough to affect continue watching.
func (s *Service) SetWatchStateChangedHook(fn func(userID string)) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	s.watchStateChanged = fn
}

// SetRecordingPlaybackObserver registers a callback told of every playback
// progress report with the item ID as the client sent it (normalisation
// rewrites the IDs that name a Live TV recording), the position in seconds
// and how far it was played in percent. Recording retention uses it to know
// which recordings were watched; it must return quickly.
func (s *Service) SetRecordingPlaybackObserver(fn func(userID, itemID string, position, percent float64)) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	s.recordingPlayback = fn
}

func (s *Service) notifyRecordingPlayback(userID string, update models.PlaybackProgressUpdate) {
	s.changeMu.RLock()
	fn := s.recordingPlayback
	s.changeMu.RUnlock()
	if fn == nil {
		return
	}
	percent := update.PercentWatched
	if update.Duration > 0 {
		percent = update.Position / update.Duration * 100
	}
	fn(userID, update.ItemID, update.Position, percent)
}

func (s *Service) invalidateContinueWatchingLocked(userID string) {
	delete(s.continueWatchingCache, userID)
	s.bumpWatchStateRevisionLocked(userID)
	s.notifyWatchStateChanged(userID)
}

// bumpWatchStateRevisionLocked records that userID's watch history or playback
// progress changed, invalidating every revision-keyed derived cache for that
// user. Callers must hold s.mu for writing. Bumping more often than strictly
// necessary is harmless (it only costs a rebuild); missing a bump serves stale
// state, so mutation paths bump on entry to the critical section.
func (s *Service) bumpWatchStateRevisionLocked(userID string) {
	if s.userWatchStateRev == nil {
		s.userWatchStateRev = make(map[string]uint64)
	}
	s.watchStateSeq++
	s.userWatchStateRev[userID] = s.watchStateSeq
	delete(s.seriesStatesCache, userID)
}

// bumpAllWatchStateRevisionsLocked invalidates derived watch state for every
// user (whole-store loads/clears, metadata service changes). Callers must hold
// s.mu for writing.
func (s *Service) bumpAllWatchStateRevisionsLocked() {
	s.watchStateSeq++
	s.globalWatchStateRev = s.watchStateSeq
	s.seriesStatesCache = nil
}

// watchStateRevisionLocked returns the current revision of userID's derived
// watch state inputs. Callers must hold s.mu (read or write).
func (s *Service) watchStateRevisionLocked(userID string) watchStateRevision {
	return watchStateRevision{
		user:    s.userWatchStateRev[userID],
		global:  s.globalWatchStateRev,
		airtime: s.airtimeState.generation,
	}
}

// invalidateContinueWatchingCacheLocked refreshes position-sensitive Continue
// Watching data without notifying broader consumers whose inputs did not
// change. In particular, ordinary playback heartbeats do not change the set of
// series used by the calendar.
func (s *Service) invalidateContinueWatchingCacheLocked(userID string) {
	delete(s.continueWatchingCache, userID)
	s.bumpWatchStateRevisionLocked(userID)
}

func (s *Service) notifyWatchStateChanged(userID string) {
	s.changeMu.RLock()
	fn := s.watchStateChanged
	s.changeMu.RUnlock()
	if fn != nil {
		fn(userID)
	}
}

// SetTraktScrobbler sets the Trakt scrobbler for syncing watch history.
func (s *Service) SetTraktScrobbler(scrobbler TraktScrobbler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.traktScrobbler = scrobbler
}

// SetTraktRealTimeScrobbler sets the real-time scrobble tracker for live playback events.
func (s *Service) SetTraktRealTimeScrobbler(scrobbler TraktRealTimeScrobbler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.traktRTScrobbler = scrobbler
}

// SetRealtimePlaybackObserver installs the source-server playback reporter.
// It receives heartbeats immediately, independently of external scrobble delay.
func (s *Service) SetRealtimePlaybackObserver(observer RealtimePlaybackObserver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.realtimePlaybackObserver = observer
}

// SetScrobbleStartDelayResolver resolves global, profile, and client playback
// settings before the history lock is acquired for a progress update.
func (s *Service) SetScrobbleStartDelayResolver(resolver func(userID, clientID string) time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scrobbleStartDelayResolver = resolver
}

// seriesTVDBIDFromUpdate extracts a series TVDB id from a progress update,
// checking the external-ID map first and then a "tvdb:series:N" SeriesID.
func seriesTVDBIDFromUpdate(update models.PlaybackProgressUpdate) int {
	if update.ExternalIDs != nil {
		if raw, ok := update.ExternalIDs["tvdb"]; ok {
			if id, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && id > 0 {
				return id
			}
		}
	}
	if sid := strings.TrimSpace(update.SeriesID); sid != "" {
		if idx := strings.LastIndex(sid, ":"); idx >= 0 {
			if id, err := strconv.Atoi(sid[idx+1:]); err == nil && id > 0 && strings.Contains(sid, "tvdb") {
				return id
			}
		}
	}
	return 0
}

// GetSeriesOrdering returns the user's selected ordering season-type for a
// series (lowercase), or "" when none is set (the default/official ordering).
func (s *Service) GetSeriesOrdering(userID string, seriesTVDBID int64) (string, error) {
	if s.store == nil || seriesTVDBID <= 0 {
		return "", nil
	}
	pref, err := s.store.SeriesOrdering().Get(context.Background(), userID, seriesTVDBID)
	if err != nil || pref == nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(pref.SeasonType)), nil
}

// SetSeriesOrdering records the user's chosen ordering for a series. Selecting
// the official/default ordering clears any override.
func (s *Service) SetSeriesOrdering(userID string, seriesTVDBID int64, seasonType string) error {
	if s.store == nil {
		return fmt.Errorf("series ordering requires database storage")
	}
	if seriesTVDBID <= 0 {
		return fmt.Errorf("invalid series tvdb id")
	}
	seasonType = strings.ToLower(strings.TrimSpace(seasonType))
	if seasonType == "" || seasonType == "official" || seasonType == "default" {
		return s.store.SeriesOrdering().Delete(context.Background(), userID, seriesTVDBID)
	}
	return s.store.SeriesOrdering().Upsert(context.Background(), userID, &models.SeriesOrderingPref{
		SeriesTVDBID: seriesTVDBID,
		SeasonType:   seasonType,
		UpdatedAt:    time.Now().UTC(),
	})
}

// seriesOrderingIsAlternate reports whether the user has a non-official ordering
// active for the series, which disables scrobbling and external watch-sync.
func (s *Service) seriesOrderingIsAlternate(userID string, seriesTVDBID int) bool {
	if seriesTVDBID <= 0 {
		return false
	}
	st, err := s.GetSeriesOrdering(userID, int64(seriesTVDBID))
	if err != nil {
		return false
	}
	return st != "" && st != "official"
}
