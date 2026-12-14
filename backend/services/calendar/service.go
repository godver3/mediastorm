package calendar

import (
	"context"
	"fmt"
	"log"
	"novastream/models"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	calendarMetadataConcurrency = 8
	calendarRefreshConcurrency  = 2
	calendarLiteRefreshWorkers  = 6
	calendarLiteDaysBack        = recentlyAiredDaysWindow
	calendarLiteDaysForward     = 14
	calendarLiteHistoryLimit    = 25
	calendarLiteMovieLimit      = 20
	recentlyAiredDaysWindow     = 90
)

// MetadataService provides series and movie metadata.
type MetadataService interface {
	SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	SeriesDetailsLite(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
	Trending(ctx context.Context, mediaType string) ([]models.TrendingItem, error)
	GetCustomListForCalendar(ctx context.Context, listURL string, limit int, label string) ([]models.TrendingItem, error)
}

// WatchlistService provides access to a user's watchlist.
type WatchlistService interface {
	List(userID string) ([]models.WatchlistItem, error)
}

// HistoryService provides access to a user's continue-watching state.
type HistoryService interface {
	ListContinueWatching(userID string) ([]models.SeriesWatchState, error)
}

// UserSettingsService provides access to per-user settings.
type UserSettingsService interface {
	Get(userID string) (*models.UserSettings, error)
}

// UsersService lists all user profiles.
type UsersService interface {
	List() []models.User
}

type userCalendar struct {
	Items       []models.CalendarItem
	RefreshedAt time.Time
}

type buildState struct {
	mu            sync.Mutex
	seen          map[string]bool
	fetchedSeries map[string]bool
	// md overrides the service metadata source for this build (a refresh
	// cycle's shared memo); nil means use Service.metadata directly.
	md MetadataService
}

func newBuildState() *buildState {
	return &buildState{
		seen:          make(map[string]bool),
		fetchedSeries: make(map[string]bool),
	}
}

func (s *buildState) claimSeries(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fetchedSeries[key] {
		return false
	}
	s.fetchedSeries[key] = true
	return true
}

func (s *buildState) claimItem(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[key] {
		return false
	}
	s.seen[key] = true
	return true
}

const RecentDaysWindow = 7
const MaxRecentDaysWindow = recentlyAiredDaysWindow

// Status holds the current state of the calendar background worker.
type Status struct {
	Running         bool      `json:"running"`
	State           string    `json:"state"` // "idle", "refreshing", "stopped"
	LastRefreshAt   time.Time `json:"lastRefreshAt"`
	LastRefreshMs   int64     `json:"lastRefreshMs"`
	NextRefreshAt   time.Time `json:"nextRefreshAt"`
	RefreshInterval string    `json:"refreshInterval"`
	UsersTracked    int       `json:"usersTracked"`
	TotalItems      int       `json:"totalItems"`
	LastError       string    `json:"lastError,omitempty"`
}

// Service manages pre-populated calendar data for all users.
type Service struct {
	mu              sync.RWMutex
	cache           map[string]*userCalendar
	building        map[string]chan struct{}
	liteCache       map[string]*userCalendar
	liteBuilding    map[string]chan struct{}
	stale           map[string]*userCalendar // pre-invalidation calendar, Home fallback while rebuilding
	store           Store                    // optional persistence of built calendars
	metadata        MetadataService
	watchlist       WatchlistService
	history         HistoryService
	userSettings    UserSettingsService
	users           UsersService
	stopCh          chan struct{}
	maxDays         int // how far ahead to look (default 90)
	refreshInterval time.Duration
	releaseObserver ReleaseObserver

	// Status tracking
	statusMu      sync.RWMutex
	running       bool
	state         string // "idle", "refreshing", "stopped"
	lastRefreshAt time.Time
	lastRefreshMs int64
	nextRefreshAt time.Time
	lastError     string
	refreshNow    chan struct{} // trigger immediate refresh
}

// ReleaseObserver receives complete calendar snapshots after a successful build.
type ReleaseObserver interface {
	ObserveCalendar(profileID string, items []models.CalendarItem)
	ReleaseRequirements(profileID string) ReleaseRequirements
}

type ReleaseRequirements struct {
	Watchlist     bool
	TrendingLimit int
}

// New creates a new calendar service.
func New(
	metadata MetadataService,
	watchlist WatchlistService,
	history HistoryService,
	userSettings UserSettingsService,
	users UsersService,
) *Service {
	return &Service{
		cache:        make(map[string]*userCalendar),
		building:     make(map[string]chan struct{}),
		liteCache:    make(map[string]*userCalendar),
		liteBuilding: make(map[string]chan struct{}),
		stale:        make(map[string]*userCalendar),
		metadata:     metadata,
		watchlist:    watchlist,
		history:      history,
		userSettings: userSettings,
		users:        users,
		maxDays:      90,
	}
}

func (s *Service) SetReleaseObserver(observer ReleaseObserver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseObserver = observer
}

// StartBackgroundRefresh begins async population on startup and periodic refresh.
func (s *Service) StartBackgroundRefresh(interval time.Duration) {
	s.refreshInterval = interval
	s.stopCh = make(chan struct{})
	s.refreshNow = make(chan struct{}, 1)

	s.statusMu.Lock()
	s.running = true
	s.state = "idle"
	s.statusMu.Unlock()

	go func() {
		// Initial population skips profiles whose persisted calendar (loaded by
		// LoadPersisted) is younger than one refresh interval, so a restart does
		// not force-rebuild everyone.
		initialMemo := newCycleMetadata(s.metadata)
		go func() {
			log.Println("[calendar-lite] background refresh: initial population starting...")
			s.refreshAllLite(initialMemo, interval)
			log.Println("[calendar-lite] background refresh: initial population complete")
		}()

		log.Println("[calendar] background refresh: initial population starting...")
		s.doRefresh(initialMemo, interval)
		log.Println("[calendar] background refresh: initial population complete")

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			s.statusMu.Lock()
			s.nextRefreshAt = time.Now().Add(interval)
			s.statusMu.Unlock()

			select {
			case <-ticker.C:
				memo := newCycleMetadata(s.metadata)
				go func() {
					log.Println("[calendar-lite] background refresh: periodic refresh starting...")
					s.refreshAllLite(memo, 0)
					log.Println("[calendar-lite] background refresh: periodic refresh complete")
				}()
				log.Println("[calendar] background refresh: periodic refresh starting...")
				s.doRefresh(memo, 0)
				log.Println("[calendar] background refresh: periodic refresh complete")
			case <-s.refreshNow:
				memo := newCycleMetadata(s.metadata)
				go func() {
					log.Println("[calendar-lite] background refresh: manual refresh triggered...")
					s.refreshAllLite(memo, 0)
					log.Println("[calendar-lite] background refresh: manual refresh complete")
				}()
				log.Println("[calendar] background refresh: manual refresh triggered...")
				s.doRefresh(memo, 0)
				log.Println("[calendar] background refresh: manual refresh complete")
				// Reset ticker so next auto-refresh is a full interval away
				ticker.Reset(interval)
			case <-s.stopCh:
				log.Println("[calendar] background refresh: stopped")
				s.statusMu.Lock()
				s.running = false
				s.state = "stopped"
				s.statusMu.Unlock()
				return
			}
		}
	}()
}

// doRefresh runs a full refresh with status tracking. Profiles whose cached
// calendar is younger than skipFresherThan are skipped (0 = rebuild all).
func (s *Service) doRefresh(md MetadataService, skipFresherThan time.Duration) {
	s.statusMu.Lock()
	s.state = "refreshing"
	s.statusMu.Unlock()

	start := time.Now()
	s.refreshAll(md, skipFresherThan)
	elapsed := time.Since(start)

	s.statusMu.Lock()
	s.state = "idle"
	s.lastRefreshAt = time.Now()
	s.lastRefreshMs = elapsed.Milliseconds()
	s.statusMu.Unlock()
}

// Refresh triggers an immediate calendar refresh. Non-blocking.
func (s *Service) Refresh() {
	select {
	case s.refreshNow <- struct{}{}:
	default:
		// Already a refresh pending
	}
}

// GetStatus returns the current status of the calendar worker.
func (s *Service) GetStatus() Status {
	s.statusMu.RLock()
	running := s.running
	state := s.state
	lastRefreshAt := s.lastRefreshAt
	lastRefreshMs := s.lastRefreshMs
	nextRefreshAt := s.nextRefreshAt
	lastError := s.lastError
	s.statusMu.RUnlock()

	// Count users and items
	s.mu.RLock()
	usersTracked := len(s.cache)
	if len(s.liteCache) > usersTracked {
		usersTracked = len(s.liteCache)
	}
	totalItems := 0
	for _, uc := range s.cache {
		totalItems += len(uc.Items)
	}
	s.mu.RUnlock()

	intervalStr := ""
	if s.refreshInterval > 0 {
		if s.refreshInterval >= time.Hour {
			intervalStr = fmt.Sprintf("%.0fh", s.refreshInterval.Hours())
		} else {
			intervalStr = fmt.Sprintf("%.0fm", s.refreshInterval.Minutes())
		}
	}

	return Status{
		Running:         running,
		State:           state,
		LastRefreshAt:   lastRefreshAt,
		LastRefreshMs:   lastRefreshMs,
		NextRefreshAt:   nextRefreshAt,
		RefreshInterval: intervalStr,
		UsersTracked:    usersTracked,
		TotalItems:      totalItems,
		LastError:       lastError,
	}
}

// Stop gracefully stops the background refresh.
func (s *Service) Stop() {
	if s.stopCh != nil {
		close(s.stopCh)
	}
}

// Get returns the cached calendar for a user. If the cache is empty for the
// given user (e.g. profile created after the last refresh), it builds the
// calendar on-demand so new profiles don't have to wait up to 4 hours.
func (s *Service) Get(userID string) *userCalendar {
	return s.buildAndCacheUserCalendar(userID, false)
}

// Invalidate clears cached calendar data for a single user. The next request
// will rebuild from current watchlist/history/settings data.
func (s *Service) Invalidate(userID string) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	s.mu.Lock()
	if prev := s.cache[userID]; prev != nil {
		s.stale[userID] = prev
	} else if prev := s.liteCache[userID]; prev != nil {
		s.stale[userID] = prev
	}
	delete(s.cache, userID)
	delete(s.liteCache, userID)
	store := s.store
	s.mu.Unlock()
	if store != nil {
		go s.markPersistedStale(store, userID)
	}
	log.Printf("[calendar] cache invalidated user=%s", userID)
}

// peek returns the cached full calendar without triggering a build. Returns nil if
// no calendar has been built for the user yet. Use this in latency-sensitive
// paths where triggering a full calendar build is unacceptable.
func (s *Service) peek(userID string) *userCalendar {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cache[userID]
}

func (s *Service) peekLite(userID string) *userCalendar {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.liteCache[userID]
}

// GetForHomeShelf returns a window of calendar items (daysBack before today
// through daysForward after today) suitable for the home-screen shelf.
// It reads only from the pre-built cache — it never triggers a calendar build —
// so it is safe to call in latency-sensitive contexts like the startup bundle.
// Returns nil when the calendar has not yet been built for this user.
func (s *Service) GetForHomeShelf(userID string, loc *time.Location, daysBack, daysForward, limit int) []models.CalendarItem {
	cached := s.peekLite(userID)
	if cached == nil {
		go s.buildAndCacheLiteUserCalendar(userID, false, nil)
		return nil
	}

	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	windowStart := today.AddDate(0, 0, -daysBack)
	windowEnd := today.AddDate(0, 0, daysForward)

	var result []models.CalendarItem
	for _, item := range cached.Items {
		airDT := ParseAirDateTime(item.AirDate, item.AirTime, item.AirTimezone)
		airInTZ := airDT.In(loc)
		airDate := time.Date(airInTZ.Year(), airInTZ.Month(), airInTZ.Day(), 0, 0, 0, 0, loc)
		if airDate.Before(windowStart) || airDate.After(windowEnd) {
			continue
		}
		adjusted := item
		adjusted.AirDate = airInTZ.Format("2006-01-02")
		if item.AirTime != "" {
			adjusted.AirTime = airInTZ.Format("15:04")
			adjusted.AirTimezone = loc.String()
		}
		result = append(result, adjusted)
	}
	return LimitForHomeShelf(result, loc, limit)
}

// LimitForHomeShelf preserves enough recently-aired and upcoming candidates for
// home shelves while capping startup/calendar payload size.
func LimitForHomeShelf(items []models.CalendarItem, loc *time.Location, limit int) []models.CalendarItem {
	if len(items) == 0 || limit <= 0 {
		if items == nil {
			return []models.CalendarItem{}
		}
		return items
	}

	candidateLimit := limit * 3
	if candidateLimit < 60 {
		candidateLimit = 60
	}
	if candidateLimit > 200 {
		candidateLimit = 200
	}

	now := time.Now().In(loc)
	recent := make([]models.CalendarItem, 0, candidateLimit)
	recentBySource := make(map[string][]models.CalendarItem)
	upcoming := make([]models.CalendarItem, 0, candidateLimit)
	for _, item := range items {
		airDT := ParseAirDateTime(item.AirDate, item.AirTime, item.AirTimezone).In(loc)
		if airDT.After(now) {
			if len(upcoming) < candidateLimit {
				upcoming = append(upcoming, item)
			}
			continue
		}
		source := item.Source
		if source == "" {
			source = "unknown"
		}
		sourceRecent := append(recentBySource[source], item)
		if len(sourceRecent) > limit {
			sourceRecent = sourceRecent[len(sourceRecent)-limit:]
		}
		recentBySource[source] = sourceRecent
	}

	for _, sourceRecent := range recentBySource {
		recent = append(recent, sourceRecent...)
	}
	sort.Slice(recent, func(i, j int) bool {
		ti := ParseAirDateTime(recent[i].AirDate, recent[i].AirTime, recent[i].AirTimezone)
		tj := ParseAirDateTime(recent[j].AirDate, recent[j].AirTime, recent[j].AirTimezone)
		return ti.Before(tj)
	})

	limited := make([]models.CalendarItem, 0, len(recent)+len(upcoming))
	limited = append(limited, recent...)
	limited = append(limited, upcoming...)
	return limited
}
