package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/models"
)

type Service struct {
	releaseWarm releaseWarmer // background warm-up of uncached movie release windows

	client  *tvdbClient
	tmdb    *tmdbClient
	ai      *geminiClient
	mdblist *mdblistClient
	cache   *fileCache
	// Separate cache for stable ID mappings (TMDB↔IMDB) with 7x longer TTL
	idCache *fileCache
	// Separate cache for MDBList ratings — long TTL, persists across restarts
	ratingsCache *fileCache
	demo         bool

	// Cache TTL in hours (stored for reuse when updating clients)
	ttlHours int

	// In-flight request deduplication for TVDB ID resolution
	inflightMu       sync.Mutex
	inflightRequests map[string]*inflightRequest

	// Trailer prequeue manager for 1080p YouTube trailers
	trailerPrequeue *TrailerPrequeueManager

	// Cache directory (used to locate yt-dlp cookies file)
	cacheDir string

	ytdlpProxyMu sync.RWMutex
	ytdlpProxy   string

	allowAdultSearch atomic.Bool

	// Background cache manager
	cacheStopCh          chan struct{}
	cacheStatusMu        sync.RWMutex
	cacheStatus          CacheManagerStatus
	topTenStopCh         chan struct{}
	topTenStatusMu       sync.RWMutex
	topTenStatus         TopTenWorkerStatus
	topTenInterval       time.Duration
	topTenRefreshMu      sync.Mutex
	topTenInFlight       sync.Map
	topTenSourceInFlight sync.Map
	regionalDiscoveryFn  func() []RegionalDiscoveryWarmShelf
	customListInfoFn     func() []CustomListInfo // returns configured custom MDBList URLs with display names
	ratingItemsFn        func() []RatingItem     // returns all items that need ratings (watchlist, continue watching, user lists)

	// Progress tracking for long-running enrichment operations
	progressMu    sync.RWMutex
	progressTasks map[string]*ProgressTask

	// Guards against concurrent background re-enrichment of the same trending list.
	// At most one enrichment goroutine per media type runs at a time.
	trendingEnrichInProgress sync.Map
	cachedFetchInFlight      sync.Map
}

// CacheManagerStatus holds the current state of the background cache manager.
type CacheManagerStatus struct {
	Running           bool      `json:"running"`
	Status            string    `json:"status"` // "idle", "warming", "refreshing"
	LastRefreshAt     time.Time `json:"lastRefreshAt"`
	LastRefreshMs     int64     `json:"lastRefreshMs"`
	NextRefreshAt     time.Time `json:"nextRefreshAt"`
	RefreshInterval   string    `json:"refreshInterval"`
	MoviesCached      int       `json:"moviesCached"`
	SeriesCached      int       `json:"seriesCached"`
	CustomListsCached int       `json:"customListsCached"`
	LastError         string    `json:"lastError,omitempty"`
}

type TopTenWorkerStatus struct {
	Running         bool      `json:"running"`
	Status          string    `json:"status"`
	LastRefreshAt   time.Time `json:"lastRefreshAt"`
	LastRefreshMs   int64     `json:"lastRefreshMs"`
	NextRefreshAt   time.Time `json:"nextRefreshAt"`
	RefreshInterval string    `json:"refreshInterval"`
	AllCached       int       `json:"allCached"`
	MoviesCached    int       `json:"moviesCached"`
	TVCached        int       `json:"tvCached"`
	LastError       string    `json:"lastError,omitempty"`
}

// formatInterval formats a duration as a human-friendly string like "2h" or "30m".
func formatInterval(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%.0fh", d.Hours())
	}
	return fmt.Sprintf("%.0fm", d.Minutes())
}

// ProgressTask tracks the progress of a long-running metadata operation.
type ProgressTask struct {
	ID        string `json:"id"`        // "trending-movie", "trending-series", "custom-list:<url>"
	Label     string `json:"label"`     // "Trending Movies", "My Custom List"
	Phase     string `json:"phase"`     // "fetching", "enriching", "enriching-releases"
	Current   int32  `json:"current"`   // items processed (updated atomically)
	Total     int32  `json:"total"`     // total items (updated atomically)
	StartedAt int64  `json:"startedAt"` // unix ms
}

// ProgressSnapshot is the response payload for the progress endpoint.
type ProgressSnapshot struct {
	Tasks       []ProgressTask `json:"tasks"`
	ActiveCount int            `json:"activeCount"`
}

type inflightRequest struct {
	wg     sync.WaitGroup
	result int64
	err    error
}

const tvdbArtworkBaseURL = "https://artworks.thetvdb.com"

var debugMetadataLogs = metadataEnvFlag("STRMR_METADATA_LOGS")

func metadataEnvFlag(name string) bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv(name)))
	return value == "1" || value == "true" || value == "yes" || value == "on"
}

func metadataTracef(format string, args ...any) {
	if debugMetadataLogs {
		log.Printf(format, args...)
	}
}

// RatingItem represents a title that needs ratings, provided by external services.
type RatingItem struct {
	ImdbID    string // e.g. "tt1234567"
	MediaType string // "movie" or "series"
}

// MDBListConfig holds configuration for the MDBList client
type MDBListConfig struct {
	APIKey         string
	Enabled        bool
	EnabledRatings []string
}

// stableIDCacheTTLMultiplier is used for ID mappings (TMDB↔IMDB) that rarely change
const stableIDCacheTTLMultiplier = 7

func NewService(tvdbAPIKey, tmdbAPIKey, language, cacheDir string, ttlHours int, demo bool, mdblistCfg MDBListConfig, aiConfigs ...AIConfig) *Service {
	// Use a dedicated subdirectory for metadata cache to avoid conflicts with
	// other data stored in the cache directory (users, watchlists, history, etc.)
	metadataCacheDir := filepath.Join(cacheDir, "metadata")
	idCacheDir := filepath.Join(cacheDir, "metadata", "ids")
	ratingsCacheDir := filepath.Join(cacheDir, "metadata", "ratings")

	// Initialize trailer prequeue manager
	trailerTempDir := filepath.Join(os.TempDir(), "strmr-trailers")
	trailerMgr, err := NewTrailerPrequeueManager(trailerTempDir, cacheDir)
	if err != nil {
		log.Printf("[metadata] WARNING: failed to initialize trailer prequeue manager: %v", err)
	}

	var aiConfig AIConfig
	if len(aiConfigs) > 0 {
		aiConfig = aiConfigs[0]
	}

	svc := &Service{
		client:           newTVDBClient(tvdbAPIKey, language, &http.Client{}, ttlHours),
		tmdb:             newTMDBClient(tmdbAPIKey, language, &http.Client{}, newFileCache(metadataCacheDir, ttlHours)),
		ai:               newAIClient(aiConfig, &http.Client{}, newFileCache(metadataCacheDir, ttlHours)),
		mdblist:          newMDBListClient(mdblistCfg.APIKey, mdblistCfg.EnabledRatings, mdblistCfg.Enabled, ttlHours),
		cache:            newFileCache(metadataCacheDir, ttlHours),
		idCache:          newFileCache(idCacheDir, ttlHours*stableIDCacheTTLMultiplier),
		ratingsCache:     newFileCache(ratingsCacheDir, ttlHours*stableIDCacheTTLMultiplier),
		demo:             demo,
		ttlHours:         ttlHours,
		inflightRequests: make(map[string]*inflightRequest),
		trailerPrequeue:  trailerMgr,
		progressTasks:    make(map[string]*ProgressTask),
		cacheDir:         cacheDir,
	}
	svc.releaseWarm.enabled = true
	return svc
}

// WithLanguage returns a request-scoped metadata service that uses the same
// caches and API configuration with a different metadata language.
func (s *Service) WithLanguage(language string) *Service {
	language = strings.TrimSpace(language)
	if language == "" || (s.client != nil && strings.EqualFold(normalizeTVDBLanguage(language), s.client.language)) {
		return s
	}

	tvdbAPIKey := ""
	if s.client != nil {
		tvdbAPIKey = s.client.apiKey
	}
	tmdbAPIKey := ""
	if s.tmdb != nil {
		tmdbAPIKey = s.tmdb.apiKey
	}

	local := &Service{
		client:              newTVDBClient(tvdbAPIKey, language, &http.Client{}, s.ttlHours),
		tmdb:                newTMDBClient(tmdbAPIKey, language, &http.Client{}, s.cache),
		ai:                  s.ai,
		mdblist:             s.mdblist,
		cache:               s.cache,
		idCache:             s.idCache,
		ratingsCache:        s.ratingsCache,
		demo:                s.demo,
		ttlHours:            s.ttlHours,
		inflightRequests:    make(map[string]*inflightRequest),
		trailerPrequeue:     s.trailerPrequeue,
		progressTasks:       make(map[string]*ProgressTask),
		cacheDir:            s.cacheDir,
		customListInfoFn:    s.customListInfoFn,
		ratingItemsFn:       s.ratingItemsFn,
		topTenInterval:      s.topTenInterval,
		topTenInFlight:      sync.Map{},
		cachedFetchInFlight: sync.Map{},
	}
	if s.tmdb != nil {
		local.tmdb.requestLimiter = s.tmdb
		if s.tmdb.requestLimiter != nil {
			local.tmdb.requestLimiter = s.tmdb.requestLimiter
		}
	}
	local.allowAdultSearch.Store(s.allowAdultSearch.Load())

	s.ytdlpProxyMu.RLock()
	local.ytdlpProxy = s.ytdlpProxy
	s.ytdlpProxyMu.RUnlock()

	return local
}

// ResolveSearchTitle resolves a catalog item in the requested language for
// release-title discovery. Stable external IDs are preferred over the display
// name so a localized title can always be mapped back to its English name.
func (s *Service) ResolveSearchTitle(ctx context.Context, mediaType, name string, year int, imdbID, language string) (*models.Title, error) {
	localized := s.WithLanguage(language)
	if strings.EqualFold(strings.TrimSpace(mediaType), "movie") {
		return localized.MovieInfo(ctx, models.MovieDetailsQuery{
			Name:   strings.TrimSpace(name),
			Year:   year,
			IMDBID: strings.TrimSpace(imdbID),
		})
	}
	return localized.SeriesInfo(ctx, models.SeriesDetailsQuery{
		Name:   strings.TrimSpace(name),
		Year:   year,
		IMDBID: strings.TrimSpace(imdbID),
	})
}

// SetYTDLPProxyURL updates the proxy URL passed to yt-dlp for YouTube requests.
func (s *Service) SetYTDLPProxyURL(proxyURL string) {
	proxyURL = strings.TrimSpace(proxyURL)
	s.ytdlpProxyMu.Lock()
	s.ytdlpProxy = proxyURL
	s.ytdlpProxyMu.Unlock()
	if s.trailerPrequeue != nil {
		s.trailerPrequeue.SetYTDLPProxyURL(proxyURL)
	}
}

func (s *Service) ytdlpProxyURL() string {
	s.ytdlpProxyMu.RLock()
	defer s.ytdlpProxyMu.RUnlock()
	return s.ytdlpProxy
}

// SetAllowAdultSearch controls whether adult titles are allowed in metadata search results.
func (s *Service) SetAllowAdultSearch(allow bool) {
	s.allowAdultSearch.Store(allow)
}

func (s *Service) adultSearchAllowed() bool {
	return s.allowAdultSearch.Load()
}

// startProgressTask registers a new progress task and returns a cleanup function
// that removes it when the operation completes.
func (s *Service) startProgressTask(id, label, phase string, total int) func() {
	task := &ProgressTask{
		ID:        id,
		Label:     label,
		Phase:     phase,
		Total:     int32(total),
		StartedAt: time.Now().UnixMilli(),
	}
	s.progressMu.Lock()
	if s.progressTasks == nil {
		s.progressTasks = make(map[string]*ProgressTask)
	}
	s.progressTasks[id] = task
	s.progressMu.Unlock()
	return func() {
		s.progressMu.Lock()
		delete(s.progressTasks, id)
		s.progressMu.Unlock()
	}
}

// updateProgressPhase changes the phase and resets the counter for a task.
func (s *Service) updateProgressPhase(id, phase string, total int) {
	s.progressMu.RLock()
	task, ok := s.progressTasks[id]
	s.progressMu.RUnlock()
	if !ok {
		return
	}
	atomic.StoreInt32(&task.Current, 0)
	atomic.StoreInt32(&task.Total, int32(total))
	// Phase is only written from the orchestrating goroutine, so no race.
	task.Phase = phase
}

// incrementProgress atomically increments the Current counter for a task.
func (s *Service) incrementProgress(id string) {
	s.progressMu.RLock()
	task, ok := s.progressTasks[id]
	s.progressMu.RUnlock()
	if !ok {
		return
	}
	atomic.AddInt32(&task.Current, 1)
}

// GetProgressSnapshot returns a copy of all active progress tasks.
func (s *Service) GetProgressSnapshot() ProgressSnapshot {
	s.progressMu.RLock()
	defer s.progressMu.RUnlock()
	tasks := make([]ProgressTask, 0, len(s.progressTasks))
	for _, t := range s.progressTasks {
		tasks = append(tasks, ProgressTask{
			ID:        t.ID,
			Label:     t.Label,
			Phase:     t.Phase,
			Current:   atomic.LoadInt32(&t.Current),
			Total:     atomic.LoadInt32(&t.Total),
			StartedAt: t.StartedAt,
		})
	}
	return ProgressSnapshot{
		Tasks:       tasks,
		ActiveCount: len(tasks),
	}
}

// StartBackgroundCacheManager warms the trending cache on startup and refreshes
// it periodically. This ensures the first user request is served from cache
// rather than blocking on hundreds of external API calls.
func (s *Service) StartBackgroundCacheManager(refreshInterval time.Duration) {
	if s.demo {
		return
	}
	s.cacheStopCh = make(chan struct{})
	go s.runRegionalDiscoveryWarmer(s.cacheStopCh)
	go runCacheSweeper(s.cacheStopCh, s.cache, s.idCache, s.ratingsCache)

	s.cacheStatusMu.Lock()
	s.cacheStatus = CacheManagerStatus{
		Running:         true,
		Status:          "warming",
		RefreshInterval: formatInterval(refreshInterval),
	}
	s.cacheStatusMu.Unlock()

	go func() {
		// Initial warm-up
		log.Println("[metadata] background cache manager: warming trending caches...")
		start := time.Now()
		s.warmTrendingCache()
		elapsed := time.Since(start)
		log.Printf("[metadata] background cache manager: warm-up complete (%s)", elapsed.Round(time.Millisecond))

		s.cacheStatusMu.Lock()
		s.cacheStatus.Status = "idle"
		s.cacheStatus.LastRefreshAt = time.Now()
		s.cacheStatus.LastRefreshMs = elapsed.Milliseconds()
		s.cacheStatus.NextRefreshAt = time.Now().Add(refreshInterval)
		s.cacheStatusMu.Unlock()

		ticker := time.NewTicker(refreshInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				log.Println("[metadata] background cache manager: refreshing trending caches...")
				s.cacheStatusMu.Lock()
				s.cacheStatus.Status = "refreshing"
				s.cacheStatusMu.Unlock()

				start := time.Now()
				s.warmTrendingCache()
				elapsed := time.Since(start)
				log.Printf("[metadata] background cache manager: refresh complete (%s)", elapsed.Round(time.Millisecond))

				s.cacheStatusMu.Lock()
				s.cacheStatus.Status = "idle"
				s.cacheStatus.LastRefreshAt = time.Now()
				s.cacheStatus.LastRefreshMs = elapsed.Milliseconds()
				s.cacheStatus.NextRefreshAt = time.Now().Add(refreshInterval)
				s.cacheStatusMu.Unlock()

			case <-s.cacheStopCh:
				log.Println("[metadata] background cache manager: stopped")
				s.cacheStatusMu.Lock()
				s.cacheStatus.Running = false
				s.cacheStatus.Status = "stopped"
				s.cacheStatusMu.Unlock()
				return
			}
		}
	}()
}

// StopBackgroundCacheManager signals the background cache manager to stop.
func (s *Service) StopBackgroundCacheManager() {
	if s.cacheStopCh != nil {
		close(s.cacheStopCh)
	}
}

// CustomListInfo holds a custom list URL and its user-configured display name.
type CustomListInfo struct {
	URL  string
	Name string
}

// SetCustomListInfoProvider sets a function that returns all configured custom
// MDBList lists (from global settings and user shelves). Called before each
// warming cycle to pick up newly added lists.
func (s *Service) SetCustomListInfoProvider(fn func() []CustomListInfo) {
	s.customListInfoFn = fn
}

var imdbIDPattern = regexp.MustCompile(`^tt\d+$`)

// ErrInvalidTMDBList identifies invalid source-builder input.
var ErrInvalidTMDBList = errors.New("invalid tmdb list")

var errTVDBTranslationNotFound = errors.New("tvdb translation not found")
