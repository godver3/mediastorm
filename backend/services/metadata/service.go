package metadata

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/internal/ytdlp"
	"novastream/models"
	"novastream/services/calendar"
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

// SetRatingItemsProvider sets a function that returns all items (across all users)
// that should have ratings cached — watchlist, continue watching, user custom lists, etc.
func (s *Service) SetRatingItemsProvider(fn func() []RatingItem) {
	s.ratingItemsFn = fn
}

// SetCustomListURLsProvider is a convenience wrapper that accepts a URL-only provider.
// Deprecated: use SetCustomListInfoProvider to include display names for progress tracking.
func (s *Service) SetCustomListURLsProvider(fn func() []string) {
	s.customListInfoFn = func() []CustomListInfo {
		urls := fn()
		infos := make([]CustomListInfo, len(urls))
		for i, u := range urls {
			infos[i] = CustomListInfo{URL: u}
		}
		return infos
	}
}

// GetCacheManagerStatus returns the current status of the background cache manager.
func (s *Service) GetCacheManagerStatus() CacheManagerStatus {
	s.cacheStatusMu.RLock()
	defer s.cacheStatusMu.RUnlock()
	status := s.cacheStatus
	// Count cached items using the same v6+language key that Trending() reads.
	lang := ""
	if s.client != nil {
		lang = s.client.language
	}
	movieKey := cacheKey("mdblist", "trending", "movie", "v8", "full", lang)
	var movies []models.TrendingItem
	if ok, _ := s.cache.get(movieKey, &movies); ok {
		status.MoviesCached = len(movies)
	}
	seriesKey := cacheKey("mdblist", "trending", "series", "v8", "full", lang)
	var series []models.TrendingItem
	if ok, _ := s.cache.get(seriesKey, &series); ok {
		status.SeriesCached = len(series)
	}
	// Count cached custom lists
	if s.customListInfoFn != nil {
		infos := s.customListInfoFn()
		cached := 0
		for _, info := range infos {
			if s.customListSourceCached(resolveStreamingListURL(info.URL)) {
				cached++
			}
		}
		status.CustomListsCached = cached
	}
	return status
}

// RefreshTrendingCache forces an immediate refresh of the trending cache.
func (s *Service) RefreshTrendingCache() {
	go func() {
		s.cacheStatusMu.Lock()
		s.cacheStatus.Status = "refreshing"
		s.cacheStatusMu.Unlock()

		log.Println("[metadata] manual cache refresh triggered")
		start := time.Now()

		// Invalidate trending cache entries by overwriting with empty slices,
		// then re-warm to fetch fresh data from MDBList + TMDB/TVDB.
		// Use the same v6+language key that Trending() reads.
		lang := ""
		if s.client != nil {
			lang = s.client.language
		}
		_ = s.cache.set(cacheKey("mdblist", "trending", "movie", "v8", "full", lang), []models.TrendingItem{})
		_ = s.cache.set(cacheKey("mdblist", "trending", "series", "v8", "full", lang), []models.TrendingItem{})

		s.warmTrendingCache()
		elapsed := time.Since(start)
		log.Printf("[metadata] manual cache refresh complete (%s)", elapsed.Round(time.Millisecond))

		s.cacheStatusMu.Lock()
		s.cacheStatus.Status = "idle"
		s.cacheStatus.LastRefreshAt = time.Now()
		s.cacheStatus.LastRefreshMs = elapsed.Milliseconds()
		s.cacheStatusMu.Unlock()
	}()
}

// StartBackgroundTopTenWorker warms the API top ten cache on startup and refreshes it periodically.
func (s *Service) StartBackgroundTopTenWorker(refreshInterval time.Duration) {
	if s.demo {
		return
	}
	s.topTenStopCh = make(chan struct{})
	s.topTenInterval = refreshInterval

	s.topTenStatusMu.Lock()
	s.topTenStatus = TopTenWorkerStatus{
		Running:         true,
		Status:          "warming",
		RefreshInterval: formatInterval(refreshInterval),
	}
	s.topTenStatusMu.Unlock()

	go func() {
		start := time.Now()
		err := s.runTopTenRefresh()
		s.finishTopTenRefresh(start, err)

		ticker := time.NewTicker(refreshInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				start := time.Now()
				err := s.runTopTenRefresh()
				s.finishTopTenRefresh(start, err)
			case <-s.topTenStopCh:
				s.topTenStatusMu.Lock()
				s.topTenStatus.Running = false
				s.topTenStatus.Status = "stopped"
				s.topTenStatusMu.Unlock()
				return
			}
		}
	}()
}

func (s *Service) StopBackgroundTopTenWorker() {
	if s.topTenStopCh != nil {
		close(s.topTenStopCh)
	}
}

func (s *Service) runTopTenRefresh() error {
	s.topTenRefreshMu.Lock()
	defer s.topTenRefreshMu.Unlock()

	s.topTenStatusMu.Lock()
	s.topTenStatus.Status = "refreshing"
	s.topTenStatusMu.Unlock()

	return s.RefreshTopTenCache(context.Background())
}

func (s *Service) finishTopTenRefresh(start time.Time, err error) {
	elapsed := time.Since(start)
	status := "idle"
	lastErr := ""
	if err != nil {
		status = "error"
		lastErr = err.Error()
		log.Printf("[topten] background refresh error: %v", err)
	} else {
		log.Printf("[topten] background refresh complete (%s)", elapsed.Round(time.Millisecond))
	}

	s.topTenStatusMu.Lock()
	s.topTenStatus.Status = status
	s.topTenStatus.LastRefreshAt = time.Now()
	s.topTenStatus.LastRefreshMs = elapsed.Milliseconds()
	s.topTenStatus.NextRefreshAt = time.Now().Add(s.topTenInterval)
	s.topTenStatus.LastError = lastErr
	s.topTenStatusMu.Unlock()
}

func (s *Service) GetTopTenWorkerStatus() TopTenWorkerStatus {
	s.topTenStatusMu.RLock()
	status := s.topTenStatus
	s.topTenStatusMu.RUnlock()

	var allItems, movieItems, tvItems []models.TrendingItem
	if ok, _ := s.cache.get(topTenCacheKey("all", nil, s.client.language), &allItems); ok {
		status.AllCached = len(selectDailyTopTen(allItems, "all"))
	}
	if ok, _ := s.cache.get(topTenCacheKey("movie", nil, s.client.language), &movieItems); ok {
		status.MoviesCached = len(selectDailyTopTen(movieItems, "movie"))
	}
	if ok, _ := s.cache.get(topTenCacheKey("tv", nil, s.client.language), &tvItems); ok {
		status.TVCached = len(selectDailyTopTen(tvItems, "tv"))
	}

	return status
}

func (s *Service) TriggerTopTenRefresh() {
	go func() {
		start := time.Now()
		err := s.runTopTenRefresh()
		s.finishTopTenRefresh(start, err)
	}()
}

func topTenCacheKey(mediaType string, customListURLs []string, language string) string {
	normalized := strings.ToLower(strings.TrimSpace(mediaType))
	switch normalized {
	case "movie", "movies":
		normalized = "movie"
	case "tv", "series", "show", "shows":
		normalized = "tv"
	default:
		normalized = "all"
	}

	trimmed := make([]string, 0, len(customListURLs))
	for _, u := range customListURLs {
		u = strings.TrimSpace(u)
		if u != "" {
			trimmed = append(trimmed, u)
		}
	}
	sort.Strings(trimmed)

	parts := []string{"topten", "tmdb-daily-v3", normalized, language}
	parts = append(parts, trimmed...)
	return cacheKey(parts...)
}

type topTenListSourceCacheEntry struct {
	Items []models.TrendingItem `json:"items"`
}

type topTenInflightResult struct {
	done  chan struct{}
	items []models.TrendingItem
	debug []TopTenDebugEntry
	err   error
}

type topTenListSourceInflightResult struct {
	done  chan struct{}
	items []models.TrendingItem
	err   error
}

type cachedFetchInflightResult struct {
	done  chan struct{}
	value any
	err   error
}

func topTenListSourceCacheKey(listURL string, limit int, language string) string {
	return cacheKey("topten", "source-list", "v2", listURL, strconv.Itoa(limit), language)
}

func (s *Service) getTopTenListSource(ctx context.Context, listURL string, limit int) ([]models.TrendingItem, error) {
	cacheID := topTenListSourceCacheKey(listURL, limit, s.client.language)
	var cached topTenListSourceCacheEntry
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached.Items) > 0 {
		return cached.Items, nil
	}

	call := &topTenListSourceInflightResult{done: make(chan struct{})}
	actual, loaded := s.topTenSourceInFlight.LoadOrStore(cacheID, call)
	if loaded {
		inflight := actual.(*topTenListSourceInflightResult)
		select {
		case <-inflight.done:
			return inflight.items, inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() {
		s.topTenSourceInFlight.Delete(cacheID)
		close(call.done)
	}()

	items, _, _, err := s.GetCustomList(ctx, listURL, CustomListOptions{Limit: limit, SuppressProgress: true})
	if err != nil {
		call.err = err
		return nil, err
	}
	if len(items) > 0 {
		if err := s.cache.set(cacheID, topTenListSourceCacheEntry{Items: items}); err != nil {
			log.Printf("[topten] failed to cache source list url=%s limit=%d: %v", listURL, limit, err)
		}
	}
	call.items = items
	return items, nil
}

// RefreshTopTenCache warms the cached API top ten payloads for the built-in
// variants served by /api/discover/top-ten.
func (s *Service) RefreshTopTenCache(ctx context.Context) error {
	for _, mediaType := range []string{"all", "movie", "tv"} {
		if _, _, err := s.refreshTopTenCache(ctx, mediaType, nil); err != nil {
			return fmt.Errorf("refresh %s top ten: %w", mediaType, err)
		}
	}
	return nil
}

func (s *Service) refreshTopTenCache(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, []TopTenDebugEntry, error) {
	cacheID := topTenCacheKey(mediaType, customListURLs, s.client.language)
	call := &topTenInflightResult{done: make(chan struct{})}
	actual, loaded := s.topTenInFlight.LoadOrStore(cacheID, call)
	if loaded {
		inflight := actual.(*topTenInflightResult)
		select {
		case <-inflight.done:
			return inflight.items, inflight.debug, inflight.err
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	defer func() {
		s.topTenInFlight.Delete(cacheID)
		close(call.done)
	}()

	items, err := s.getDailyTopTenCandidates(ctx, mediaType)
	if err != nil {
		call.err = err
		return nil, nil, err
	}
	// The top-ten chart feeds the hero, which rotates backdrops and tints
	// dark logos, so it keeps the analyzed artwork.
	s.enrichShelfArtworkWithAnalysis(ctx, items, len(items), true)
	rotatingArtwork, singleArtwork, missingArtwork := 0, 0, 0
	for i := range items {
		seenArtwork := make(map[string]struct{})
		if items[i].Title.Backdrop != nil {
			if key := comparableArtworkURL(items[i].Title.Backdrop.URL); key != "" {
				seenArtwork[key] = struct{}{}
			}
		}
		for _, backdrop := range items[i].Title.Backdrops {
			if key := comparableArtworkURL(backdrop.URL); key != "" {
				seenArtwork[key] = struct{}{}
			}
		}
		artworkCount := len(seenArtwork)
		switch {
		case artworkCount > 1:
			rotatingArtwork++
		case artworkCount == 1:
			singleArtwork++
		default:
			missingArtwork++
		}
	}
	log.Printf(
		"[topten] artwork enrichment mediaType=%s items=%d rotating=%d single=%d missing=%d",
		mediaType,
		len(items),
		rotatingArtwork,
		singleArtwork,
		missingArtwork,
	)
	if len(items) > 0 {
		if err := s.cache.set(cacheID, items); err != nil {
			log.Printf("[topten] failed to cache results mediaType=%s: %v", mediaType, err)
		}
	}
	call.items = items
	return items, nil, nil
}

// warmTrendingCache pre-fetches and enriches trending data and custom MDBList lists.
// All fetches run concurrently to minimize total warm-up time when MDBList is slow.
func (s *Service) warmTrendingCache() {
	ctx := context.Background()
	var mu sync.Mutex
	var lastErr string

	appendErr := func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		if lastErr != "" {
			lastErr += "; "
		}
		lastErr += msg
	}

	var wg sync.WaitGroup

	// Warm trending movies
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := s.Trending(ctx, "movie"); err != nil {
			log.Printf("[metadata] cache manager: movie warm-up error: %v", err)
			appendErr("movies: " + err.Error())
		}
	}()

	// Warm trending TV
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := s.Trending(ctx, "series"); err != nil {
			log.Printf("[metadata] cache manager: series warm-up error: %v", err)
			appendErr("series: " + err.Error())
		}
	}()

	// Warm custom MDBList lists (concurrently, capped at 5 workers)
	if s.customListInfoFn != nil {
		infos := s.customListInfoFn()
		if len(infos) > 0 {
			log.Printf("[metadata] cache manager: warming %d custom lists", len(infos))
			sem := make(chan struct{}, 5)
			for _, info := range infos {
				wg.Add(1)
				go func(info CustomListInfo) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					source, err := s.GetCustomListSource(ctx, info.URL)
					if err == nil {
						if len(source) > 40 {
							source = source[:40]
						}
						_, err = s.GetShelfCards(ctx, source)
					}
					if err != nil {
						log.Printf("[metadata] cache manager: custom list error url=%s: %v", info.URL, err)
					}
				}(info)
			}
		}
	}

	wg.Wait()

	// Warm MDBList ratings (disk-persisted) for all cached items so that
	// sort-by-rating works immediately without per-request API calls.
	s.warmRatingsForCachedItems(ctx)

	s.cacheStatusMu.Lock()
	s.cacheStatus.LastError = lastErr
	s.cacheStatusMu.Unlock()
}

// warmRatingsForCachedItems fetches MDBList ratings for all items in the metadata cache
// (trending lists, custom lists, etc.) that don't already have ratings on disk.
func (s *Service) warmRatingsForCachedItems(ctx context.Context) {
	if s.mdblist == nil || !s.mdblist.IsEnabled() {
		return
	}

	type ratingJob struct {
		imdbID    string
		mediaType string // "movie" or "show"
	}
	seen := make(map[string]bool)
	var jobs []ratingJob

	addItems := func(items []models.TrendingItem) {
		for _, item := range items {
			id := item.Title.IMDBID
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			mt := "movie"
			if item.Title.MediaType == "series" {
				mt = "show"
			}
			// Only add if not already in disk cache
			if s.mdblistFullRatingsCached(id, mt) == nil {
				jobs = append(jobs, ratingJob{imdbID: id, mediaType: mt})
			}
		}
	}

	// Scan ALL cached list files in the metadata cache directory.
	// Any file that deserialises as []TrendingItem with IMDB IDs is included.
	// This covers trending, custom MDBList lists, streaming service lists,
	// genre discovery, AI recommendations — anything the user has ever browsed.
	entries, err := os.ReadDir(s.cache.dir)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			// Strip the .json extension to get the cache key
			key := strings.TrimSuffix(entry.Name(), ".json")
			var items []models.TrendingItem
			if ok, _ := s.cache.get(key, &items); ok && len(items) > 0 {
				addItems(items)
			}
		}
	}

	// Items from external providers (watchlist, continue watching, user custom lists)
	if s.ratingItemsFn != nil {
		for _, item := range s.ratingItemsFn() {
			id := item.ImdbID
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			mt := "movie"
			if item.MediaType == "series" {
				mt = "show"
			}
			if s.mdblistFullRatingsCached(id, mt) == nil {
				jobs = append(jobs, ratingJob{imdbID: id, mediaType: mt})
			}
		}
	}

	if len(jobs) == 0 {
		log.Printf("[metadata] cache manager: all %d cached items already have ratings on disk", len(seen))
		return
	}

	log.Printf("[metadata] cache manager: warming ratings for %d/%d items (rest already on disk)", len(jobs), len(jobs)+len(seen)-len(jobs))

	// Single sequential worker to respect MDBList rate limits (~2 req/sec).
	// On 429 errors, apply exponential backoff and abort after consecutive failures.
	fetched := 0
	consecutive429 := 0
	const max429Retries = 5
	backoff429 := 30 * time.Second
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		// GetMDBListAllRatings checks disk cache first, then API, then persists to disk
		if _, err := s.GetMDBListAllRatings(ctx, j.imdbID, j.mediaType); err != nil {
			if strings.Contains(err.Error(), "status 429") {
				consecutive429++
				if consecutive429 >= max429Retries {
					log.Printf("[metadata] cache manager: aborting ratings warm after %d consecutive 429s", consecutive429)
					break
				}
				log.Printf("[metadata] cache manager: 429 for %s, backing off %v (%d/%d)", j.imdbID, backoff429, consecutive429, max429Retries)
				select {
				case <-time.After(backoff429):
				case <-ctx.Done():
				}
				backoff429 *= 2
			} else {
				log.Printf("[metadata] cache manager: rating warm error for %s: %v", j.imdbID, err)
			}
		} else {
			fetched++
			consecutive429 = 0
			backoff429 = 30 * time.Second
		}
	}
	log.Printf("[metadata] cache manager: ratings warm complete — fetched %d, total cached %d", fetched, len(seen))
}

// UpdateAPIKeys updates the API keys for TVDB, TMDB, and AI recommendation clients
// This allows hot reloading when settings change
func (s *Service) UpdateAPIKeys(tvdbAPIKey, tmdbAPIKey, language string, aiConfigs ...AIConfig) {
	s.client = newTVDBClient(tvdbAPIKey, language, &http.Client{}, s.ttlHours)
	s.tmdb = newTMDBClient(tmdbAPIKey, language, &http.Client{}, s.cache)
	if len(aiConfigs) > 0 {
		s.ai = newAIClient(aiConfigs[0], &http.Client{}, s.cache)
	}

	// Clear all cached metadata so fresh data is fetched with new API keys
	if err := s.cache.clear(); err != nil {
		log.Printf("[metadata] warning: failed to clear cache: %v", err)
	} else {
		log.Printf("[metadata] cleared metadata cache due to API key change")
	}
	// Also clear ID mapping cache
	if s.idCache != nil {
		if err := s.idCache.clear(); err != nil {
			log.Printf("[metadata] warning: failed to clear ID cache: %v", err)
		}
	}
}

// UpdateMDBListSettings updates the MDBList client configuration
func (s *Service) UpdateMDBListSettings(cfg MDBListConfig) {
	if s.mdblist != nil {
		s.mdblist.UpdateSettings(cfg.APIKey, cfg.EnabledRatings, cfg.Enabled)
		log.Printf("[metadata] updated MDBList settings (enabled=%v, ratings=%v)", cfg.Enabled, cfg.EnabledRatings)
	}
}

// MDBListIsEnabled returns whether MDBList is enabled and has an API key configured.
func (s *Service) MDBListIsEnabled() bool {
	if s.mdblist == nil {
		return false
	}
	return s.mdblist.IsEnabled()
}

// ratingsDiskCacheKey returns a stable cache key for ratings stored on disk.
func ratingsDiskCacheKey(imdbID, mediaType string) string {
	return cacheKey("ratings", "all", mediaType, imdbID)
}

// GetMDBListAllRatings returns all ratings for a title without filtering by enabled display settings.
// Results are persisted to disk cache so they survive restarts.
func (s *Service) GetMDBListAllRatings(ctx context.Context, imdbID, mediaType string) ([]models.Rating, error) {
	if s.mdblist == nil || s.ratingsCache == nil {
		return nil, nil
	}
	// Check disk cache first
	key := ratingsDiskCacheKey(imdbID, mediaType)
	var cached []models.Rating
	if ok, _ := s.ratingsCache.get(key, &cached); ok {
		return cached, nil
	}
	// Also check negative cache (404s cached with shorter TTL)
	negKey := ratingsDiskCacheKey(imdbID, mediaType) + "_notfound"
	var negCached struct{}
	if ok, _ := s.ratingsCache.getWithMaxAge(negKey, &negCached, 24*time.Hour); ok {
		return nil, nil // Known missing — skip API call
	}
	// Fetch from API
	ratings, err := s.mdblist.GetAllRatings(ctx, imdbID, mediaType)
	if err != nil {
		// Cache 404s so we don't re-fetch every warm-up cycle
		if strings.Contains(err.Error(), "status: 404") {
			_ = s.ratingsCache.set(negKey, struct{}{})
		}
		return nil, err
	}
	// Persist to disk (even empty results to avoid repeated lookups)
	if ratings == nil {
		ratings = []models.Rating{}
	}
	_ = s.ratingsCache.set(key, ratings)
	return ratings, nil
}

// GetMDBListAllRatingsCached returns disk-cached ratings only (no API call). Returns nil on cache miss.
// List rows fall back to ratings seeded from an MDBList list response.
func (s *Service) GetMDBListAllRatingsCached(imdbID, mediaType string) []models.Rating {
	if cached := s.mdblistFullRatingsCached(imdbID, mediaType); cached != nil {
		return cached
	}
	if s.ratingsCache == nil {
		return nil
	}
	var seeded []models.Rating
	if ok, _ := s.ratingsCache.get(ratingsListSeedKey(imdbID, mediaType), &seeded); ok && len(seeded) > 0 {
		return seeded
	}
	return nil
}

// mdblistFullRatingsCached returns ratings cached from the per-title endpoint
// only. Details pages and the background warmer need every source, which the
// list-seeded subset (IMDb/TMDB) does not provide.
func (s *Service) mdblistFullRatingsCached(imdbID, mediaType string) []models.Rating {
	if s.ratingsCache == nil {
		return nil
	}
	key := ratingsDiskCacheKey(imdbID, mediaType)
	var cached []models.Rating
	if ok, _ := s.ratingsCache.get(key, &cached); ok {
		return cached
	}
	return nil
}

// getMDBListDisplayRatings returns ratings filtered to the configured display
// sources. It prefers the persistent all-ratings cache and only calls MDBList
// when the disk cache has no entry for the title.
func (s *Service) getMDBListDisplayRatings(ctx context.Context, imdbID, mediaType string, timeout time.Duration) ([]models.Rating, error) {
	if s.mdblist == nil || !s.mdblist.IsEnabled() || strings.TrimSpace(imdbID) == "" {
		return nil, nil
	}

	if cachedAll := s.mdblistFullRatingsCached(imdbID, mediaType); cachedAll != nil {
		return s.mdblist.FilterEnabledRatings(cachedAll), nil
	}

	ratingCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		ratingCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	allRatings, err := s.GetMDBListAllRatings(ratingCtx, imdbID, mediaType)
	if err != nil {
		return nil, err
	}
	return s.mdblist.FilterEnabledRatings(allRatings), nil
}

// GetTextPosterURL returns the text poster URL for a title from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetTextPosterURL(mediaType string, tmdbID int64, tvdbID int64) string {
	textPosterURL, _, _ := s.GetCachedArtworkURLs(mediaType, tmdbID, tvdbID)
	return textPosterURL
}

// GetCachedArtworkURLs returns artwork URLs for a title from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetCachedArtworkURLs(mediaType string, tmdbID int64, tvdbID int64) (string, string, []string) {
	art := s.cachedArtwork(mediaType, tmdbID, tvdbID)
	return art.textPosterURL, art.textBackdropURL, art.backdropURLs
}

// GetCachedLogoURL returns the title logo URL from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetCachedLogoURL(mediaType string, tmdbID int64, tvdbID int64) string {
	return s.cachedArtwork(mediaType, tmdbID, tvdbID).logoURL
}

type cachedArtworkURLs struct {
	textPosterURL   string
	textBackdropURL string
	backdropURLs    []string
	logoURL         string
}

func (s *Service) cachedArtwork(mediaType string, tmdbID int64, tvdbID int64) cachedArtworkURLs {
	var textPosterURL string
	var textBackdropURL string
	var backdropURLs []string
	var logoURL string

	mergeTitle := func(title models.Title) {
		if logoURL == "" && title.Logo != nil {
			logoURL = title.Logo.URL
		}
		if textPosterURL == "" && title.TextPoster != nil {
			textPosterURL = title.TextPoster.URL
		}
		if textBackdropURL == "" && title.TextBackdrop != nil {
			textBackdropURL = title.TextBackdrop.URL
		}
		backdropURLs = mergeArtworkURLStrings(backdropURLs, title.Backdrops)
	}
	mergeImages := func(images tmdbImagesResult) {
		if logoURL == "" && images.Logo != nil {
			logoURL = images.Logo.URL
		}
		if textPosterURL == "" && images.TextPoster != nil {
			textPosterURL = images.TextPoster.URL
		}
		if textBackdropURL == "" && images.TextBackdrop != nil {
			textBackdropURL = images.TextBackdrop.URL
		}
		backdropURLs = mergeArtworkURLStrings(backdropURLs, images.Backdrops)
	}

	if mediaType == "movie" {
		// Try TMDB-only cache first (used when no TVDB ID was available)
		if tmdbID > 0 {
			for _, version := range []string{"v4", "v3"} {
				cacheID := cacheKey("tmdb", "movie", "details", version, s.client.language, strconv.FormatInt(tmdbID, 10))
				var cached models.Title
				if ok, _ := s.cache.get(cacheID, &cached); ok {
					mergeTitle(cached)
				}
			}
			imagesKey := cacheKey("tmdb", "images", "v10", s.client.language, "movie", fmt.Sprintf("%d", tmdbID))
			var images tmdbImagesResult
			if ok, _ := s.cache.get(imagesKey, &images); ok {
				mergeImages(images)
			}
		}
		// Try TVDB movie cache (most movies go through this path)
		movieTVDBID := tvdbID
		if movieTVDBID <= 0 && tmdbID > 0 {
			// Resolve TMDB→TVDB from ID cache
			resolveKey := cacheKey("tvdb", "resolve", "movie", "tmdb", fmt.Sprintf("%d", tmdbID))
			var resolved int64
			if ok, _ := s.cache.get(resolveKey, &resolved); ok && resolved > 0 {
				movieTVDBID = resolved
			}
		}
		if movieTVDBID > 0 {
			cacheID := cacheKey("tvdb", "movie", "details", "v6", s.client.language, strconv.FormatInt(movieTVDBID, 10))
			var cached models.Title
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				mergeTitle(cached)
			}
		}
	} else {
		seriesTVDBID := tvdbID
		if seriesTVDBID <= 0 && tmdbID > 0 {
			resolveKey := seriesTVDBResolutionCacheKey(tmdbID)
			var resolved int64
			if ok, _ := s.cache.get(resolveKey, &resolved); ok && resolved > 0 {
				seriesTVDBID = resolved
			}
		}
		if seriesTVDBID > 0 {
			cacheID := seriesDetailsCacheKey(s.client.language, seriesTVDBID, "")
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				mergeTitle(cached.Title)
			}
		}
		if tmdbID > 0 {
			// Series without a TVDB match are served from the TMDB fallback.
			cacheID := cacheKey("tmdb", "series", "details-fallback", "v4", s.client.language, strconv.FormatInt(tmdbID, 10))
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				mergeTitle(cached.Title)
			}
		}
		if tmdbID > 0 {
			imagesKey := cacheKey("tmdb", "images", "v10", s.client.language, "series", fmt.Sprintf("%d", tmdbID))
			var images tmdbImagesResult
			if ok, _ := s.cache.get(imagesKey, &images); ok {
				mergeImages(images)
			}
		}
	}
	// Titles seen only on shelves have just the shelf images variant cached.
	if tmdbID > 0 {
		var images tmdbImagesResult
		if ok, _ := s.cache.get(shelfImagesCacheKey(s.client.language, shelfArtworkMediaType(mediaType), tmdbID), &images); ok {
			mergeImages(images)
		}
	}
	return cachedArtworkURLs{
		textPosterURL:   textPosterURL,
		textBackdropURL: textBackdropURL,
		backdropURLs:    backdropURLs,
		logoURL:         logoURL,
	}
}

// GetCachedOverview returns a title overview from cache, if available.
// This is a fast cache-only lookup with no API calls.
func (s *Service) GetCachedOverview(mediaType string, tmdbID int64, tvdbID int64) string {
	mergeOverview := func(existing string, overview string) string {
		if strings.TrimSpace(existing) != "" {
			return existing
		}
		trimmed := strings.TrimSpace(overview)
		if strings.EqualFold(trimmed, "No description available") {
			return ""
		}
		return trimmed
	}

	overview := ""
	if mediaType == "movie" {
		if tmdbID > 0 {
			for _, version := range []string{"v4", "v3", "v2"} {
				cacheID := cacheKey("tmdb", "movie", "details", version, s.client.language, strconv.FormatInt(tmdbID, 10))
				var cached models.Title
				if ok, _ := s.cache.get(cacheID, &cached); ok {
					overview = mergeOverview(overview, cached.Overview)
				}
			}
		}

		movieTVDBID := tvdbID
		if movieTVDBID <= 0 && tmdbID > 0 {
			resolveKey := cacheKey("tvdb", "resolve", "movie", "tmdb", fmt.Sprintf("%d", tmdbID))
			var resolved int64
			if ok, _ := s.cache.get(resolveKey, &resolved); ok && resolved > 0 {
				movieTVDBID = resolved
			}
		}
		if movieTVDBID > 0 {
			cacheID := cacheKey("tvdb", "movie", "details", "v6", s.client.language, strconv.FormatInt(movieTVDBID, 10))
			var cached models.Title
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				overview = mergeOverview(overview, cached.Overview)
			}
		}
	} else {
		if tmdbID > 0 {
			cacheID := cacheKey("tmdb", "series", "details-fallback", "v4", s.client.language, strconv.FormatInt(tmdbID, 10))
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				overview = mergeOverview(overview, cached.Title.Overview)
			}
		}
		if tvdbID > 0 {
			cacheID := seriesDetailsCacheKey(s.client.language, tvdbID, "")
			var cached models.SeriesDetails
			if ok, _ := s.cache.get(cacheID, &cached); ok {
				overview = mergeOverview(overview, cached.Title.Overview)
			}
		}
	}
	return overview
}

func mergeArtworkURLStrings(existing []string, images []models.Image) []string {
	const maxURLs = 5
	if len(images) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(images))
	for _, url := range existing {
		if key := comparableArtworkURL(url); key != "" {
			seen[key] = struct{}{}
		}
	}
	out := existing
	for _, image := range images {
		if len(out) >= maxURLs {
			break
		}
		key := comparableArtworkURL(image.URL)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, image.URL)
	}
	return out
}

// ClearCache removes all persisted metadata caches, including ID and ratings caches.
func (s *Service) ClearCache() error {
	if err := s.cache.clear(); err != nil {
		return err
	}
	if s.idCache != nil {
		if err := s.idCache.clear(); err != nil {
			return err
		}
	}
	if s.ratingsCache != nil {
		if err := s.ratingsCache.clear(); err != nil {
			return err
		}
	}
	return nil
}

// emptyIMDBIDCacheTTL bounds how long a "no IMDb ID" mapping is trusted.
const emptyIMDBIDCacheTTL = 6 * time.Hour

// getIMDBIDForTMDB returns the IMDB ID for a TMDB ID, using cache when available.
// ID mappings are cached with a longer TTL since they rarely change.
func (s *Service) getIMDBIDForTMDB(ctx context.Context, mediaType string, tmdbID int64) string {
	if tmdbID <= 0 {
		return ""
	}

	// Callers pass both "series" and "tv"; share one cache entry.
	if mediaType == "series" {
		mediaType = "tv"
	}

	// Check ID cache first
	cacheID := cacheKey("id", "tmdb-to-imdb", mediaType, fmt.Sprintf("%d", tmdbID))
	if s.idCache != nil {
		var cached string
		if ok, _ := s.idCache.get(cacheID, &cached); ok {
			if cached != "" {
				return cached
			}
			// Cached miss: only trust it for a short while, TMDB may gain the mapping.
			var negCached string
			if ok, _ := s.idCache.getWithMaxAge(cacheID, &negCached, emptyIMDBIDCacheTTL); ok {
				return ""
			}
		}
	}

	// Fetch from TMDB API
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return ""
	}
	imdbID, err := s.imdbIDFromTMDBDetails(ctx, mediaType, tmdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch IMDB ID for TMDB %s/%d: %v", mediaType, tmdbID, err)
		return ""
	}

	// Cache the result (even empty string to avoid repeated lookups; misses expire after emptyIMDBIDCacheTTL)
	if s.idCache != nil {
		if err := s.idCache.set(cacheID, imdbID); err != nil {
			log.Printf("[metadata] failed to cache IMDB ID mapping: %v", err)
		}
	}

	return imdbID
}

// imdbIDFromTMDBDetails reads the IMDb ID from the cached, deduped details
// request (movies carry imdb_id; series append external_ids). List enrichment
// fetches the same details right after, so the mapping costs no extra call.
// The standalone external_ids endpoint remains the fallback.
func (s *Service) imdbIDFromTMDBDetails(ctx context.Context, mediaType string, tmdbID int64) (string, error) {
	var details *models.Title
	var err error
	switch mediaType {
	case "movie":
		details, err = s.tmdb.movieDetails(ctx, tmdbID)
	case "tv", "series":
		details, err = s.tmdb.seriesDetails(ctx, tmdbID)
	default:
		return s.tmdb.fetchExternalID(ctx, mediaType, tmdbID)
	}
	if err == nil && details != nil {
		return strings.TrimSpace(details.IMDBID), nil
	}
	if ctx.Err() != nil || isTMDBNotFound(err) {
		return "", err
	}
	return s.tmdb.fetchExternalID(ctx, mediaType, tmdbID)
}

// backfillSeriesIMDBID fills the series IMDb ID from the strongest available
// source: an explicit request ID first, then TMDB external IDs. TVDB commonly
// has the TMDB mapping while omitting IMDb from its remote IDs.
func (s *Service) backfillSeriesIMDBID(ctx context.Context, title *models.Title, req models.SeriesDetailsQuery) bool {
	if title == nil {
		return false
	}
	changed := false
	if title.TMDBID == 0 && req.TMDBID > 0 {
		title.TMDBID = req.TMDBID
		changed = true
	}
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		if title.IMDBID != imdbID {
			title.IMDBID = imdbID
			changed = true
		}
		return changed
	}
	if strings.TrimSpace(title.IMDBID) == "" && title.TMDBID > 0 {
		if imdbID := s.getIMDBIDForTMDB(ctx, "tv", title.TMDBID); imdbID != "" {
			title.IMDBID = imdbID
			changed = true
		}
	}
	return changed
}

// getTMDBIDForIMDB returns the TMDB ID for an IMDB ID, using cache when available.
// ID mappings are cached with a longer TTL since they rarely change.
func (s *Service) getTMDBIDForIMDB(ctx context.Context, imdbID string) int64 {
	if imdbID == "" {
		return 0
	}

	// Normalize IMDB ID
	if !strings.HasPrefix(imdbID, "tt") {
		imdbID = "tt" + imdbID
	}

	// Check ID cache first
	cacheID := cacheKey("id", "imdb-to-tmdb", "movie", imdbID)
	var cached int64
	if ok, _ := s.idCache.get(cacheID, &cached); ok {
		return cached
	}

	// Fetch from TMDB API
	tmdbID, err := s.tmdb.findMovieByIMDBID(ctx, imdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch TMDB ID for IMDB %s: %v", imdbID, err)
		return 0
	}

	// Cache the result
	if err := s.idCache.set(cacheID, tmdbID); err != nil {
		log.Printf("[metadata] failed to cache TMDB ID mapping: %v", err)
	}

	return tmdbID
}

// getTMDBIDForIMDBTV returns the TMDB TV show ID for an IMDB ID, using cache when available.
func (s *Service) getTMDBIDForIMDBTV(ctx context.Context, imdbID string) int64 {
	if imdbID == "" {
		return 0
	}
	if !strings.HasPrefix(imdbID, "tt") {
		imdbID = "tt" + imdbID
	}

	cacheID := cacheKey("id", "imdb-to-tmdb", "tv", imdbID)
	var cached int64
	if ok, _ := s.idCache.get(cacheID, &cached); ok {
		return cached
	}

	tmdbID, err := s.tmdb.findTVByIMDBID(ctx, imdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch TMDB TV ID for IMDB %s: %v", imdbID, err)
		return 0
	}

	if err := s.idCache.set(cacheID, tmdbID); err != nil {
		log.Printf("[metadata] failed to cache TMDB TV ID mapping: %v", err)
	}

	return tmdbID
}

func cacheKey(parts ...string) string {
	h := sha1.Sum([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(h[:])
}

// seriesDetailsCacheKey builds the cache key for series details, scoped by the
// active episode ordering. An empty seasonType maps to "default" (the
// auto-detected official/primary ordering).
func seriesDetailsCacheKey(lang string, tvdbID int64, seasonType string) string {
	st := strings.ToLower(strings.TrimSpace(seasonType))
	if st == "" {
		st = "default"
	}
	return cacheKey("tvdb", "series", "details", "v18", lang, strconv.FormatInt(tvdbID, 10), st)
}

func seriesDetailsLiteCacheKey(lang string, tvdbID int64, seasonType string) string {
	st := strings.ToLower(strings.TrimSpace(seasonType))
	if st == "" {
		st = "default"
	}
	return cacheKey("tvdb", "series", "details", "v17-lite", lang, strconv.FormatInt(tvdbID, 10), st)
}

func applyTVDBSeriesIdentity(title *models.Title, extended tvdbSeriesExtendedData) {
	if title == nil {
		return
	}

	originalName := strings.TrimSpace(extended.Name)
	if originalName != "" && !strings.EqualFold(originalName, strings.TrimSpace(title.Name)) {
		title.OriginalName = originalName
	}
	title.Genres = mergeMetadataGenres(title.Genres, tvdbGenreNames(extended.Genres))
	title.CountryCode = strings.TrimSpace(firstNonEmpty(extended.OriginalCountry, extended.OriginalNetwork.Country))
}

func mergeMetadataGenres(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var merged []string
	for _, genres := range groups {
		for _, genre := range genres {
			trimmed := strings.TrimSpace(genre)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, trimmed)
		}
	}
	return merged
}

// ShelfLoadOptions configures fast shelf rendering for list-style endpoints.
type ShelfLoadOptions struct {
	DeferArtwork  bool // use cached artwork; caller can request enrichment after rendering
	Lite          bool
	ArtworkLimit  int
	SortBy        string
	SortDirection string
}

func shelfLoadArtworkLimit(opts ShelfLoadOptions) int {
	if opts.ArtworkLimit > 0 {
		return opts.ArtworkLimit
	}
	if opts.Lite {
		return customListLiteArtworkLimit
	}
	return customListShelfArtworkLimit
}

// Trending returns a list of trending titles for the given media type (series|movie).
// Uses MDBList curated lists for both movies and TV shows.
func (s *Service) Trending(ctx context.Context, mediaType string) ([]models.TrendingItem, error) {
	return s.TrendingWithOptions(ctx, mediaType, ShelfLoadOptions{})
}

func (s *Service) TrendingWithOptions(ctx context.Context, mediaType string, opts ShelfLoadOptions) ([]models.TrendingItem, error) {
	normalized := strings.ToLower(strings.TrimSpace(mediaType))
	switch normalized {
	case "", "tv", "series", "show", "shows":
		normalized = "tv"
	case "movie", "movies", "film", "films":
		normalized = "movie"
	default:
		normalized = "tv"
	}

	if s.demo {
		items := copyTrendingItems(selectDemoTrending(normalized))
		s.enrichDemoArtwork(ctx, items, normalized)
		return items, nil
	}

	label := "series"
	fetcher := s.getTrendingSeries
	progressID := "trending-series"
	progressLabel := "Trending TV"
	if normalized == "movie" {
		label = "movie"
		fetcher = s.getRecentMovies
		progressID = "trending-movie"
		progressLabel = "Trending Movies"
	}

	cacheMode := "full"
	if opts.Lite {
		cacheMode = "fast"
	}
	key := cacheKey("mdblist", "trending", label, "v8", cacheMode, s.client.language)
	// Use a detached context for enrichment so work completes even if the
	// HTTP client disconnects — results are cached for future requests.
	enrichCtx := context.Background()
	artworkLimit := shelfLoadArtworkLimit(opts)

	var cached []models.TrendingItem
	if ok, _ := s.cache.get(key, &cached); ok && len(cached) > 0 {
		// If any items are missing certifications, kick off enrichment in the
		// background so the caller receives the cached list immediately rather
		// than waiting for TMDB API calls. The updated list is written back to
		// the cache and will be served on the next request.
		needsEnrich := false
		for _, item := range cached {
			if item.Title.Certification == "" && (item.Title.TMDBID > 0 || item.Title.IMDBID != "") {
				needsEnrich = true
				break
			}
		}
		if needsEnrich && !opts.Lite {
			// Only spawn one enrichment goroutine per media type at a time.
			// If one is already running (e.g. from a concurrent request or the
			// background cache manager), skip — it will write the result to disk
			// and the next request will pick it up.
			if _, alreadyRunning := s.trendingEnrichInProgress.LoadOrStore(normalized, struct{}{}); !alreadyRunning {
				toEnrich := make([]models.TrendingItem, len(cached))
				copy(toEnrich, cached)
				enrichKey := key
				go func() {
					defer s.trendingEnrichInProgress.Delete(normalized)
					if normalized == "movie" {
						s.enrichTrendingMovieReleases(enrichCtx, toEnrich)
					} else {
						s.enrichTrendingTVContentRatings(enrichCtx, toEnrich)
					}
					_ = s.cache.set(enrichKey, toEnrich)
				}()
			}
		}
		if opts.Lite {
			s.enrichShelfArtworkFromCache(cached)
			if !opts.DeferArtwork && artworkLimit <= customListLiteArtworkLimit {
				// Initial shelf requests must not wait for remote enrichment of
				// an already cached list. Larger artwork refreshes remain blocking
				// so the frontend can merge the completed artwork afterwards.
				s.refreshCachedTrendingLite(key, cached, artworkLimit)
			} else if !opts.DeferArtwork {
				s.enrichLiteMissingGenres(ctx, cached)
				s.enrichShelfArtwork(ctx, cached, artworkLimit)
				_ = s.cache.set(key, cached)
			}
		} else if opts.ArtworkLimit > 0 {
			s.enrichShelfArtworkFromCache(cached)
			s.enrichShelfArtwork(ctx, cached, artworkLimit)
		}
		s.finalizeTrendingReleaseStatuses(cached)
		return cached, nil
	}

	// Cold cache — register progress task for the full fetch+enrich pipeline
	cleanup := s.startProgressTask(progressID, progressLabel, "fetching", 0)
	defer cleanup()

	var items []models.TrendingItem
	var err error
	if opts.Lite {
		if normalized == "movie" {
			items, err = s.getRecentMoviesLite(ctx)
		} else {
			items, err = s.getTrendingSeriesLite(ctx)
		}
	} else {
		items, err = fetcher()
	}
	if err != nil {
		return nil, err
	}
	if opts.Lite {
		s.enrichShelfArtworkForLoad(ctx, items, artworkLimit, opts.DeferArtwork)
	} else if normalized == "movie" {
		// Enrich movies with release data (theatrical/home release)
		s.enrichTrendingMovieReleases(enrichCtx, items)
	} else {
		// Enrich TV shows with content ratings
		s.enrichTrendingTVContentRatings(enrichCtx, items)
		s.enrichShelfArtwork(enrichCtx, items, artworkLimit)
	}
	if len(items) > 0 {
		s.finalizeTrendingReleaseStatuses(items)
		_ = s.cache.set(key, items)
	}
	s.finalizeTrendingReleaseStatuses(items)
	return items, nil
}

// enrichDemoArtwork fetches artwork from TVDB for demo mode items
func (s *Service) enrichDemoArtwork(ctx context.Context, items []models.TrendingItem, mediaType string) {
	for idx := range items {
		title := &items[idx].Title
		if title.TVDBID <= 0 {
			continue
		}
		if !s.client.isConfigured() {
			if s.tmdb == nil || !s.tmdb.isConfigured() {
				continue
			}
			if tmdbID, err := s.tmdb.findByTVDBID(ctx, title.TVDBID, mediaType); err == nil && tmdbID > 0 {
				title.TMDBID = tmdbID
				s.enrichTitleFromTMDB(ctx, title)
			}
			continue
		}

		// Check cache first (v3 fixed TVDB IDs)
		cacheID := cacheKey("demo", "artwork", "v3", mediaType, strconv.FormatInt(title.TVDBID, 10))
		var cachedTitle models.Title
		if ok, _ := s.cache.get(cacheID, &cachedTitle); ok {
			log.Printf("[demo] cache hit for %s tvdbId=%d hasPoster=%v hasBackdrop=%v",
				mediaType, title.TVDBID, cachedTitle.Poster != nil, cachedTitle.Backdrop != nil)
			title.Poster = cachedTitle.Poster
			title.Backdrop = cachedTitle.Backdrop
			continue
		}

		// Fetch artwork from TVDB
		if mediaType == "movie" {
			if ext, err := s.cachedMovieExtended(title.TVDBID, []string{"artwork"}); err == nil {
				applyTVDBArtworks(title, ext.Artworks)
			}
		} else {
			if ext, err := s.cachedSeriesExtended(title.TVDBID, []string{"artworks"}); err == nil {
				log.Printf("[demo] series tvdbId=%d poster=%q image=%q fanart=%q artworks=%d",
					title.TVDBID, ext.Poster, ext.Image, ext.Fanart, len(ext.Artworks))
				// Apply direct poster/fanart fields first
				if img := newTVDBImage(ext.Poster, "poster", 0, 0); img != nil {
					title.Poster = img
				} else if img := newTVDBImage(ext.Image, "poster", 0, 0); img != nil {
					title.Poster = img
				}
				if backdrop := newTVDBImage(ext.Fanart, "backdrop", 0, 0); backdrop != nil {
					title.Backdrop = backdrop
				}
				// Then apply artworks array
				applyTVDBArtworks(title, ext.Artworks)
				log.Printf("[demo] series tvdbId=%d after enrichment hasPoster=%v hasBackdrop=%v",
					title.TVDBID, title.Poster != nil, title.Backdrop != nil)
			} else {
				log.Printf("[demo] series tvdbId=%d fetch error: %v", title.TVDBID, err)
			}
		}

		// Cache the artwork
		_ = s.cache.set(cacheID, *title)
	}
}

// enrichTrendingMovieReleases adds release data (theatrical/home release) and runtime to trending movie items.
// This runs concurrently for performance. Release data is cached by enrichMovieReleases.
func (s *Service) enrichTrendingMovieReleases(ctx context.Context, items []models.TrendingItem) {
	const maxConcurrent = 5
	const enrichLimit = 200 // cap TMDB API calls per batch; remaining items enriched progressively
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	var enrichedCount int32
	queued := 0

	// Collect eligible items first, then set phase total before launching goroutines
	type enrichJob struct {
		idx          int
		tmdbID       int64
		needsRelease bool
		needsRuntime bool
	}
	// Pass 1: collect candidates and identify which need IMDB→TMDB resolution
	type resolveTask struct {
		candidateIdx int // index into candidates slice
		itemIdx      int // index into items slice
	}
	type candidate struct {
		idx          int
		tmdbID       int64
		needsRelease bool
		needsRuntime bool
	}
	var candidates []candidate
	var toResolve []resolveTask
	for idx := range items {
		if len(candidates) >= enrichLimit {
			break
		}
		if items[idx].Title.MediaType != "movie" {
			continue
		}
		needsRelease := items[idx].Title.HomeRelease == nil && items[idx].Title.Theatrical == nil
		needsRuntime := items[idx].Title.RuntimeMinutes == 0
		if !needsRelease && !needsRuntime {
			continue
		}
		tmdbID := items[idx].Title.TMDBID
		candIdx := len(candidates)
		candidates = append(candidates, candidate{idx: idx, tmdbID: tmdbID, needsRelease: needsRelease, needsRuntime: needsRuntime})
		if tmdbID <= 0 && items[idx].Title.IMDBID != "" {
			toResolve = append(toResolve, resolveTask{candidateIdx: candIdx, itemIdx: idx})
		}
	}

	// Pass 2: resolve IMDB→TMDB IDs in parallel (5 workers)
	if len(toResolve) > 0 {
		resolveSem := make(chan struct{}, 5)
		var resolveWg sync.WaitGroup
		for _, rt := range toResolve {
			resolveWg.Add(1)
			go func(rt resolveTask) {
				defer resolveWg.Done()
				resolveSem <- struct{}{}
				defer func() { <-resolveSem }()
				tmdbID := s.getTMDBIDForIMDB(ctx, items[rt.itemIdx].Title.IMDBID)
				if tmdbID > 0 {
					items[rt.itemIdx].Title.TMDBID = tmdbID
					candidates[rt.candidateIdx].tmdbID = tmdbID
				}
			}(rt)
		}
		resolveWg.Wait()
	}

	// Pass 3: build final jobs from resolved candidates
	var jobs []enrichJob
	for _, c := range candidates {
		if c.tmdbID <= 0 {
			continue
		}
		jobs = append(jobs, enrichJob{idx: c.idx, tmdbID: c.tmdbID, needsRelease: c.needsRelease, needsRuntime: c.needsRuntime})
	}

	queued = len(jobs)
	s.updateProgressPhase("trending-movie", "enriching-releases", queued)

	for _, job := range jobs {
		wg.Add(1)
		go func(i int, tmdbID int64, needsRelease, needsRuntime bool) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			enriched := false
			if needsRelease {
				if s.enrichMovieReleases(ctx, &items[i].Title, tmdbID) {
					enriched = true
				}
			}
			if needsRuntime {
				if s.maybeHydrateMovieArtworkFromTMDB(ctx, &items[i].Title, models.MovieDetailsQuery{TMDBID: tmdbID}) {
					enriched = true
				}
			}
			if enriched {
				atomic.AddInt32(&enrichedCount, 1)
			}
			s.incrementProgress("trending-movie")
		}(job.idx, job.tmdbID, job.needsRelease, job.needsRuntime)
	}
	wg.Wait()

	if enrichedCount > 0 {
		log.Printf("[metadata] enriched %d/%d trending movies with release/runtime data (limit %d)", enrichedCount, queued, enrichLimit)
	}
	s.enrichShelfArtwork(ctx, items, 40)
}

// enrichTrendingTVContentRatings fetches TV content ratings for trending TV shows
func (s *Service) enrichTrendingTVContentRatings(ctx context.Context, items []models.TrendingItem) {
	const maxConcurrent = 5
	const enrichLimit = 200 // cap TMDB API calls per batch; remaining items enriched progressively
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	var enrichedCount int32
	queued := 0

	// Collect eligible items first, then set phase total before launching goroutines
	type enrichJob struct {
		idx    int
		tmdbID int64
	}
	var jobs []enrichJob
	for idx := range items {
		if len(jobs) >= enrichLimit {
			break
		}
		if items[idx].Title.MediaType != "series" {
			continue
		}
		if items[idx].Title.Certification != "" {
			continue
		}
		tmdbID := items[idx].Title.TMDBID
		if tmdbID <= 0 && items[idx].Title.IMDBID != "" {
			tmdbID = s.getTMDBIDForIMDBTV(ctx, items[idx].Title.IMDBID)
			if tmdbID > 0 {
				items[idx].Title.TMDBID = tmdbID
			}
		}
		if tmdbID <= 0 {
			continue
		}
		jobs = append(jobs, enrichJob{idx: idx, tmdbID: tmdbID})
	}

	queued = len(jobs)
	s.updateProgressPhase("trending-series", "enriching-releases", queued)

	for _, job := range jobs {
		wg.Add(1)
		go func(i int, tmdbID int64) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if s.enrichTVContentRating(ctx, &items[i].Title, tmdbID) {
				atomic.AddInt32(&enrichedCount, 1)
			}
			s.incrementProgress("trending-series")
		}(job.idx, job.tmdbID)
	}
	wg.Wait()

	if enrichedCount > 0 {
		log.Printf("[metadata] enriched %d/%d trending TV shows with content rating (limit %d)", enrichedCount, queued, enrichLimit)
	}
}

// searchDemo searches the demo public domain content for matching titles
func (s *Service) searchDemo(ctx context.Context, query string, mediaType string) []models.SearchResult {
	queryLower := strings.ToLower(query)
	var results []models.SearchResult

	// Determine which demo lists to search
	var sources [][]models.TrendingItem
	if mediaType == "movie" || mediaType == "movies" {
		sources = [][]models.TrendingItem{demoTrendingMovies}
	} else if mediaType == "series" || mediaType == "tv" {
		sources = [][]models.TrendingItem{demoTrendingSeries}
	} else {
		// Search both
		sources = [][]models.TrendingItem{demoTrendingMovies, demoTrendingSeries}
	}

	for _, source := range sources {
		for _, item := range source {
			// Check if query matches title name or overview
			nameLower := strings.ToLower(item.Title.Name)
			overviewLower := strings.ToLower(item.Title.Overview)

			if strings.Contains(nameLower, queryLower) || strings.Contains(overviewLower, queryLower) {
				// Copy the title and enrich with artwork
				title := item.Title
				results = append(results, models.SearchResult{
					Title: title,
					Score: 100,
				})
			}
		}
	}

	// Enrich results with artwork (group by media type for proper enrichment)
	if len(results) > 0 {
		// Separate movies and TV for proper artwork enrichment
		var movieItems, tvItems []models.TrendingItem
		var movieIdx, tvIdx []int

		for i, r := range results {
			item := models.TrendingItem{Title: r.Title}
			if r.Title.MediaType == "movie" {
				movieItems = append(movieItems, item)
				movieIdx = append(movieIdx, i)
			} else {
				tvItems = append(tvItems, item)
				tvIdx = append(tvIdx, i)
			}
		}

		// Enrich each type separately
		if len(movieItems) > 0 {
			s.enrichDemoArtwork(ctx, movieItems, "movie")
			for j, idx := range movieIdx {
				results[idx].Title.Poster = movieItems[j].Title.Poster
				results[idx].Title.Backdrop = movieItems[j].Title.Backdrop
			}
		}
		if len(tvItems) > 0 {
			s.enrichDemoArtwork(ctx, tvItems, "tv")
			for j, idx := range tvIdx {
				results[idx].Title.Poster = tvItems[j].Title.Poster
				results[idx].Title.Backdrop = tvItems[j].Title.Backdrop
			}
		}
	}

	return results
}

// getRecentMovies uses MDBList to get top movies of the week, enriched with TVDB data
func (s *Service) getRecentMovies() ([]models.TrendingItem, error) {
	// Fetch top movies from MDBList
	mdblistMovies, err := s.client.fetchMDBListMovies()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch MDBList movies: %w", err)
	}

	log.Printf("[metadata] fetched %d MDBList movies for trending feed", len(mdblistMovies))

	// Cap processing — 200 items is enough to fill 20-item shelves even with
	// aggressive kids rating filters.
	const processLimit = 200
	if len(mdblistMovies) > processLimit {
		mdblistMovies = mdblistMovies[:processLimit]
	}

	// Create base items from MDBList data (fast, no API calls)
	items := make([]models.TrendingItem, len(mdblistMovies))
	for i, movie := range mdblistMovies {
		items[i] = models.TrendingItem{
			Rank: movie.Rank,
			Title: models.Title{
				ID:         fmt.Sprintf("mdblist:movie:%d", movie.ID),
				Name:       movie.Title,
				Year:       movie.ReleaseYear,
				Language:   s.client.language,
				MediaType:  "movie",
				Popularity: float64(100 - movie.Rank),
			},
		}
		if movie.IMDBID != "" {
			items[i].Title.IMDBID = movie.IMDBID
		}
		// The public feed's "id" is the TMDB ID; carrying it spares the release,
		// runtime and artwork enrichers a /find lookup per title.
		if movie.ID > 0 {
			items[i].Title.TMDBID = int64(movie.ID)
		}
	}

	// Enrich with TVDB data concurrently (10 parallel workers)
	s.updateProgressPhase("trending-movie", "enriching", len(items))
	const maxConcurrent = 10
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range items {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichMovieTVDB(&items[idx].Title, mdblistMovies[idx])
			s.incrementProgress("trending-movie")
		}(i)
	}
	wg.Wait()

	return items, nil
}

func (s *Service) getRecentMoviesLite(ctx context.Context) ([]models.TrendingItem, error) {
	mdblistMovies, err := s.client.fetchMDBListMovies()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch MDBList movies: %w", err)
	}
	const processLimit = 200
	if len(mdblistMovies) > processLimit {
		mdblistMovies = mdblistMovies[:processLimit]
	}
	items := make([]mdblistItem, len(mdblistMovies))
	for i, movie := range mdblistMovies {
		items[i] = mdblistItem{
			ID:          movie.ID,
			Rank:        movie.Rank,
			Adult:       movie.Adult,
			Title:       movie.Title,
			TVDBID:      movie.TVDBID,
			IMDBID:      movie.IMDBID,
			MediaType:   "movie",
			ReleaseYear: movie.ReleaseYear,
		}
	}
	normalizePublicMDBListItems(items)
	return s.enrichLiteMDBListItems(ctx, items, "trending-movie"), nil
}

// enrichMovieTVDB enriches a single movie Title with TVDB artwork and metadata.
func (s *Service) enrichMovieTVDB(title *models.Title, movie mdblistMovie) {
	if !s.client.isConfigured() {
		if movie.TVDBID != nil {
			title.TVDBID = *movie.TVDBID
		}
		s.enrichTitleFromTMDB(context.Background(), title)
		return
	}
	var found bool
	var searchResult *tvdbSearchResult

	if movie.TVDBID != nil && *movie.TVDBID > 0 {
		if tvdbDetails, err := s.getTVDBMovieDetails(*movie.TVDBID); err == nil {
			title.TVDBID = *movie.TVDBID
			title.ID = fmt.Sprintf("tvdb:movie:%d", *movie.TVDBID)
			title.Name = tvdbDetails.Name
			title.Overview = tvdbDetails.Overview

			if translation, err := s.cachedMovieTranslations(*movie.TVDBID, s.client.language); err == nil && translation != nil {
				if strings.TrimSpace(translation.Name) != "" {
					title.Name = translation.Name
				}
				if strings.TrimSpace(translation.Overview) != "" {
					title.Overview = translation.Overview
				}
			}

			if tvdbDetails.Score > 0 {
				title.Popularity = tvdbDetails.Score
			}
			// Fetch extended data for artwork and genres
			if ext, err := s.cachedMovieExtended(*movie.TVDBID, []string{"artwork"}); err == nil {
				applyTVDBArtworks(title, ext.Artworks)
				if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
					title.Genres = genres
				}
			}
			found = true
		}
	} else {
		// The feed's "id" is a TMDB ID, which TVDB's remote_id search does not
		// match reliably; the IMDb ID resolves through /search/remoteid.
		remoteID := strings.TrimSpace(movie.IMDBID)
		if searchResults, err := s.searchTVDBMovie(movie.Title, movie.ReleaseYear, remoteID); err == nil && len(searchResults) > 0 {
			searchResult = &searchResults[0]
			found = true
		} else if remoteID != "" {
			if searchResults, err := s.searchTVDBMovie(movie.Title, movie.ReleaseYear, ""); err == nil && len(searchResults) > 0 {
				searchResult = &searchResults[0]
				found = true
			}
		}
	}

	if found && searchResult != nil {
		if searchResult.TVDBID != "" {
			if tvdbID, err := strconv.ParseInt(searchResult.TVDBID, 10, 64); err == nil {
				title.TVDBID = tvdbID
				title.ID = fmt.Sprintf("tvdb:movie:%d", tvdbID)
			}
		}

		if title.IMDBID == "" {
			for _, remote := range searchResult.RemoteIDs {
				id := strings.TrimSpace(remote.ID)
				if id == "" {
					continue
				}
				if strings.Contains(strings.ToLower(remote.SourceName), "imdb") {
					title.IMDBID = id
					break
				}
			}
		}

		// Use translated name from search result if available
		lang3 := s.client.language
		if len(searchResult.Translations) > 0 && lang3 != "" && lang3 != "eng" {
			if v := strings.TrimSpace(searchResult.Translations[lang3]); v != "" {
				title.Name = v
			}
		}

		// Prefer user's language overview, fall back to English, then default
		if searchResult.Overviews != nil && lang3 != "" && lang3 != "eng" && searchResult.Overviews[lang3] != "" {
			title.Overview = searchResult.Overviews[lang3]
		} else if searchResult.Overviews != nil && searchResult.Overviews["eng"] != "" {
			title.Overview = searchResult.Overviews["eng"]
		} else if searchResult.Overview != "" {
			title.Overview = searchResult.Overview
		}

		if len(searchResult.Genres) > 0 {
			title.Genres = searchResult.Genres
		}

		if img := newTVDBImage(searchResult.ImageURL, "poster", 0, 0); img != nil {
			title.Poster = img
		}
		thumbURL := normalizeTVDBImageURL(searchResult.Thumbnail)
		if thumbURL != "" && title.Poster == nil {
			title.Poster = &models.Image{URL: thumbURL, Type: "poster"}
		}

		if title.TVDBID > 0 {
			if ext, err := s.cachedMovieExtended(title.TVDBID, []string{"artwork"}); err == nil {
				applyTVDBArtworks(title, ext.Artworks)
				if len(title.Genres) == 0 {
					if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
						title.Genres = genres
					}
				}
			}
			// Fetch translations for the user's language (authoritative, overrides search result)
			if translation, err := s.cachedMovieTranslations(title.TVDBID, s.client.language); err == nil && translation != nil {
				if strings.TrimSpace(translation.Name) != "" {
					title.Name = translation.Name
				}
				if strings.TrimSpace(translation.Overview) != "" {
					title.Overview = translation.Overview
				}
			}
		}
	} else if !found {
		if s.enrichTitleFromTMDB(context.Background(), title) {
			return
		}
		currentYear := time.Now().Year()
		if movie.ReleaseYear > currentYear {
			title.Overview = fmt.Sprintf("Upcoming movie scheduled for release in %d", movie.ReleaseYear)
		} else if movie.ReleaseYear == currentYear {
			title.Overview = fmt.Sprintf("New movie from %d - details may be added to TVDB soon", movie.ReleaseYear)
		} else {
			title.Overview = "Movie details not available in TVDB"
		}
	}
}

// getTVDBMovieDetails returns a movie's base fields from the cached extended
// record, which carries everything the base /movies/{id} record does; callers
// read artwork and translations from that same record.
func (s *Service) getTVDBMovieDetails(tvdbID int64) (tvdbMovie, error) {
	ext, err := s.cachedMovieExtended(tvdbID, nil)
	if err != nil {
		return tvdbMovie{}, err
	}
	return tvdbMovie{ID: ext.ID, Name: ext.Name, Overview: ext.Overview, Year: ext.Year, Score: ext.Score}, nil
}

// getMovieDetailsFromTMDB fetches movie details directly from TMDB when TVDB lookup fails
func (s *Service) getMovieDetailsFromTMDB(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}

	if req.TMDBID <= 0 {
		return nil, fmt.Errorf("tmdb id required")
	}

	log.Printf("[metadata] fetching movie details from TMDB tmdbId=%d name=%q", req.TMDBID, req.Name)

	// Check cache with TMDB key
	cacheID := cacheKey("tmdb", "movie", "details", "v4", s.client.language, strconv.FormatInt(req.TMDBID, 10))
	var cached models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok && cached.ID != "" {
		metadataTracef("[metadata] movie details cache hit (TMDB) tmdbId=%d lang=%s", req.TMDBID, s.client.language)
		if s.applyCachedTMDBImages(ctx, &cached, "movie", req.TMDBID) {
			_ = s.cache.set(cacheID, cached)
		}
		// Fresh fetches always attach credits, so only re-read lists cut at the legacy cap
		// or cached before crew was kept.
		if cached.Credits != nil && creditsNeedRefresh(cached.Credits) {
			if credits, err := s.cachedFetchCredits(ctx, "movie", req.TMDBID); err == nil && creditsImprove(cached.Credits, credits) {
				cached.Credits = credits
				_ = s.cache.set(cacheID, cached)
			}
		}
		s.hydrateTMDBRatings(ctx, &cached, req.IMDBID, "movie")
		return &cached, nil
	}

	// Credits, images and releases key off the TMDB ID alone, so they are
	// fetched alongside the main details call; ratings need its IMDB ID.
	enrichStart := time.Now()
	var (
		enrichWG            sync.WaitGroup
		releasesWarmWG      sync.WaitGroup
		credits             *models.Credits
		creditsErr          error
		images              *tmdbImagesResult
		imagesErr           error
		creditsMs, imagesMs int64
	)
	enrichWG.Add(2)
	go func() {
		defer enrichWG.Done()
		start := time.Now()
		credits, creditsErr = s.cachedFetchCredits(ctx, "movie", req.TMDBID)
		creditsMs = time.Since(start).Milliseconds()
	}()
	go func() {
		defer enrichWG.Done()
		start := time.Now()
		images, imagesErr = s.cachedFetchImages(ctx, "movie", req.TMDBID)
		imagesMs = time.Since(start).Milliseconds()
	}()
	releasesWarmWG.Add(1)
	go func() {
		// Populates the releases cache; the real enrichment below reads it.
		defer releasesWarmWG.Done()
		scratch := models.Title{MediaType: "movie"}
		s.enrichMovieReleases(ctx, &scratch, req.TMDBID)
	}()

	// Fetch from TMDB
	tmdbMovie, err := s.tmdb.movieDetails(ctx, req.TMDBID)
	detailsMs := time.Since(enrichStart).Milliseconds()
	if err != nil {
		log.Printf("[metadata] TMDB movie fetch failed tmdbId=%d err=%v", req.TMDBID, err)
		return nil, fmt.Errorf("failed to fetch movie from TMDB: %w", err)
	}

	if tmdbMovie == nil {
		return nil, fmt.Errorf("TMDB returned nil movie")
	}

	// Build Title from TMDB data
	movieTitle := *tmdbMovie // Copy the TMDB result

	// Ensure ID is set in TMDB format
	if movieTitle.ID == "" {
		movieTitle.ID = fmt.Sprintf("tmdb:movie:%d", req.TMDBID)
	}

	// Ensure TMDB ID is set
	if movieTitle.TMDBID == 0 {
		movieTitle.TMDBID = req.TMDBID
	}

	// Use request name if TMDB name is empty
	if movieTitle.Name == "" && req.Name != "" {
		movieTitle.Name = req.Name
	}

	log.Printf("[metadata] movie from TMDB tmdbId=%d name=%q hasPost=%v hasBackdrop=%v",
		req.TMDBID, movieTitle.Name, movieTitle.Poster != nil, movieTitle.Backdrop != nil)

	// Ratings run alongside the in-flight credits/images while releases enrich
	// the title; results are then applied in the original order.
	var (
		ratings              []models.Rating
		ratingsErr           error
		ratingsMs            int64
		ratingsFetched       bool
		ratingsIMDBID        = movieTitle.IMDBID
		hydrateRatingsNeeded = s.mdblist != nil && s.mdblist.IsEnabled()
	)
	if ratingsIMDBID == "" {
		ratingsIMDBID = req.IMDBID
	}
	if hydrateRatingsNeeded && ratingsIMDBID != "" {
		enrichWG.Add(1)
		go func() {
			defer enrichWG.Done()
			start := time.Now()
			ratings, ratingsErr = s.getMDBListDisplayRatings(ctx, ratingsIMDBID, "movie", 3*time.Second)
			ratingsMs = time.Since(start).Milliseconds()
			ratingsFetched = true
		}()
	}

	releasesStart := time.Now()
	if movieTitle.TMDBID == req.TMDBID {
		releasesWarmWG.Wait()
	}
	if s.enrichMovieReleases(ctx, &movieTitle, movieTitle.TMDBID) && len(movieTitle.Releases) > 0 {
		metadataTracef("[metadata] movie release windows set via TMDB tmdbId=%d releases=%d", movieTitle.TMDBID, len(movieTitle.Releases))
	}
	releasesMs := time.Since(releasesStart).Milliseconds()
	enrichWG.Wait()

	if creditsErr == nil && credits != nil && len(credits.Cast) > 0 {
		movieTitle.Credits = credits
		metadataTracef("[metadata] fetched %d cast members for movie (TMDB) tmdbId=%d", len(credits.Cast), req.TMDBID)
	} else if creditsErr != nil {
		log.Printf("[metadata] failed to fetch credits for movie (TMDB) tmdbId=%d: %v", req.TMDBID, creditsErr)
	}

	// TMDB's movie details response only contains poster/backdrop paths. Logos
	// and clean artwork variants come from its separate images endpoint.
	if imagesErr != nil {
		log.Printf("[metadata] failed to fetch images for movie tmdbId=%d: %v", req.TMDBID, imagesErr)
	} else if images != nil {
		applyTMDBImagesToTitle(&movieTitle, images)
	}

	if ratingsErr != nil {
		log.Printf("[metadata] failed to hydrate TMDB ratings mediaType=movie imdbId=%s: %v", ratingsIMDBID, ratingsErr)
	} else if ratingsFetched {
		movieTitle.Ratings = ratings
	}

	if total := time.Since(enrichStart); total > time.Second {
		log.Printf("[metadata] slow movie enrichment tmdbId=%d total=%dms details=%dms releases=%dms credits=%dms images=%dms ratings=%dms",
			req.TMDBID, total.Milliseconds(), detailsMs, releasesMs, creditsMs, imagesMs, ratingsMs)
	}

	// Cache the result
	_ = s.cache.set(cacheID, movieTitle)

	return &movieTitle, nil
}

// hydrateTMDBRatings keeps TMDB-only details consistent with the TVDB path.
// Run on cache hits too so existing metadata gains ratings and display settings apply.
func (s *Service) hydrateTMDBRatings(ctx context.Context, title *models.Title, fallbackIMDBID, mediaType string) {
	imdbID := title.IMDBID
	if imdbID == "" {
		imdbID = fallbackIMDBID
	}
	if imdbID == "" || s.mdblist == nil || !s.mdblist.IsEnabled() {
		return
	}
	ratings, err := s.getMDBListDisplayRatings(ctx, imdbID, mediaType, 3*time.Second)
	if err != nil {
		log.Printf("[metadata] failed to hydrate TMDB ratings mediaType=%s imdbId=%s: %v", mediaType, imdbID, err)
		return
	}
	title.Ratings = ratings
}

// tvdbEmptySearchTTL bounds how long a TVDB search that matched nothing is
// remembered before it is retried.
const tvdbEmptySearchTTL = 24 * time.Hour

// tvdbRemoteIDBaseRecord is the subset of a TVDB movie/series base record
// returned by /search/remoteid that title searches would otherwise supply.
type tvdbRemoteIDBaseRecord struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Image            string `json:"image"`
	Year             string `json:"year"`
	Overview         string `json:"overview"`
	OriginalLanguage string `json:"originalLanguage"`
	Status           struct {
		Name string `json:"name"`
	} `json:"status"`
}

type tvdbRemoteIDResult struct {
	Series *tvdbRemoteIDBaseRecord `json:"series,omitempty"`
	Movie  *tvdbRemoteIDBaseRecord `json:"movie,omitempty"`
}

var imdbIDPattern = regexp.MustCompile(`^tt\d+$`)

// searchTVDBByIMDBID resolves an IMDb ID through TVDB's /search/remoteid and
// returns the record of the requested type ("movie" or "series") in search
// result form. Lookups are cached per IMDb ID for both types, and misses for
// tvdbEmptySearchTTL. ok=false means the caller should fall back to a title
// search (unknown ID, no record of that type, or a request error).
func (s *Service) searchTVDBByIMDBID(imdbID, recordType string) ([]tvdbSearchResult, bool) {
	imdbID = strings.ToLower(strings.TrimSpace(imdbID))
	if !imdbIDPattern.MatchString(imdbID) || s.client == nil || !s.client.isConfigured() {
		return nil, false
	}
	cacheID := cacheKey("tvdb", "remoteid", "v1", imdbID)
	emptyCacheID := cacheKey("tvdb", "remoteid", "empty", "v1", imdbID)
	var records []tvdbRemoteIDResult
	if ok, _ := s.cache.get(cacheID, &records); !ok {
		var empty bool
		if ok, _ := s.cache.getWithMaxAge(emptyCacheID, &empty, tvdbEmptySearchTTL); ok && empty {
			return nil, false
		}
		var resp struct {
			Data []tvdbRemoteIDResult `json:"data"`
		}
		err := s.client.doGET("https://api4.thetvdb.com/v4/search/remoteid/"+url.PathEscape(imdbID), nil, &resp)
		if err != nil && !strings.Contains(err.Error(), "failed: 404") {
			log.Printf("[tvdb] remote id lookup failed imdbId=%s: %v", imdbID, err)
			return nil, false
		}
		records = resp.Data
		if len(records) == 0 {
			_ = s.cache.set(emptyCacheID, true)
			return nil, false
		}
		_ = s.cache.set(cacheID, records)
	}
	for _, record := range records {
		base := record.Movie
		if recordType == "series" {
			base = record.Series
		}
		if base == nil || base.ID <= 0 {
			continue
		}
		result := tvdbSearchResult{
			ObjectID:        fmt.Sprintf("%s-%d", recordType, base.ID),
			Name:            base.Name,
			Overview:        base.Overview,
			Year:            base.Year,
			TVDBID:          strconv.FormatInt(base.ID, 10),
			ImageURL:        base.Image,
			Status:          base.Status.Name,
			PrimaryLanguage: base.OriginalLanguage,
		}
		// The record was matched by this ID; title matchers accept it by IMDb.
		result.RemoteIDs = append(result.RemoteIDs, struct {
			ID         string `json:"id"`
			Type       int    `json:"type"`
			SourceName string `json:"sourceName"`
		}{ID: imdbID, Type: 2, SourceName: "IMDB"})
		return []tvdbSearchResult{result}, true
	}
	return nil, false
}

// searchTVDBMovie searches for a movie in TVDB by title, year, or remote ID.
// An IMDb remote ID is resolved through /search/remoteid first.
func (s *Service) searchTVDBMovie(title string, year int, remoteID string) ([]tvdbSearchResult, error) {
	if results, ok := s.searchTVDBByIMDBID(remoteID, "movie"); ok {
		return results, nil
	}
	// Create cache key from search parameters
	yearStr := ""
	if year > 0 {
		yearStr = fmt.Sprintf("%d", year)
	}
	cacheID := cacheKey("tvdb", "search", "movie", title, yearStr, remoteID)
	emptyCacheID := cacheKey("tvdb", "search", "movie", "empty", title, yearStr, remoteID)

	// Check cache first
	var cached []tvdbSearchResult
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		metadataTracef("[tvdb] movie search cache hit query=%q year=%d remoteId=%q", title, year, remoteID)
		return cached, nil
	}
	var empty bool
	if ok, _ := s.cache.getWithMaxAge(emptyCacheID, &empty, tvdbEmptySearchTTL); ok && empty {
		return nil, nil
	}

	var resp struct {
		Data []tvdbSearchResult `json:"data"`
	}

	params := url.Values{
		"type":  []string{"movie"},
		"limit": []string{"5"},
	}

	// Always set the query parameter
	params.Set("query", title)

	// If we have a remote ID (MDBList ID), add it for more accurate results
	if remoteID != "" {
		params.Set("remote_id", remoteID)
	}

	// Add year if provided
	if year > 0 {
		params.Set("year", fmt.Sprintf("%d", year))
	}

	metadataTracef("[tvdb] GET .../search?query=%s&type=movie&year=%d&remote_id=%s", title, year, remoteID)
	if err := s.client.doGET("https://api4.thetvdb.com/v4/search", params, &resp); err != nil {
		return nil, err
	}

	// Cache the result; misses are remembered for a shorter window.
	if len(resp.Data) > 0 {
		_ = s.cache.set(cacheID, resp.Data)
	} else {
		_ = s.cache.set(emptyCacheID, true)
	}

	return resp.Data, nil
}

// getTVDBSeriesDetails fetches additional details for a series from TVDB
func (s *Service) getTVDBSeriesDetails(tvdbID int64) (tvdbSeries, error) {
	var resp struct {
		Data tvdbSeries `json:"data"`
	}

	endpoint := fmt.Sprintf("https://api4.thetvdb.com/v4/series/%d", tvdbID)
	if err := s.client.doGET(endpoint, nil, &resp); err != nil {
		return tvdbSeries{}, err
	}

	return resp.Data, nil
}

// searchTVDBSeries searches for a series in TVDB by title, year, or remote ID.
// An IMDb remote ID is resolved through /search/remoteid first.
func (s *Service) searchTVDBSeries(title string, year int, remoteID string) ([]tvdbSearchResult, error) {
	if results, ok := s.searchTVDBByIMDBID(remoteID, "series"); ok {
		return results, nil
	}
	// Create cache key from search parameters
	yearStr := ""
	if year > 0 {
		yearStr = fmt.Sprintf("%d", year)
	}
	cacheID := cacheKey("tvdb", "search", "series", title, yearStr, remoteID)
	emptyCacheID := cacheKey("tvdb", "search", "series", "empty", title, yearStr, remoteID)

	// Check cache first
	var cached []tvdbSearchResult
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		metadataTracef("[tvdb] series search cache hit query=%q year=%d remoteId=%q", title, year, remoteID)
		return cached, nil
	}
	var empty bool
	if ok, _ := s.cache.getWithMaxAge(emptyCacheID, &empty, tvdbEmptySearchTTL); ok && empty {
		return nil, nil
	}

	var resp struct {
		Data []tvdbSearchResult `json:"data"`
	}

	params := url.Values{
		"type":  []string{"series"},
		"limit": []string{"5"},
	}

	// Always set the query parameter
	params.Set("query", title)

	// If we have a remote ID (MDBList ID), add it for more accurate results
	if remoteID != "" {
		params.Set("remote_id", remoteID)
	}

	// Add year if provided
	if year > 0 {
		params.Set("year", fmt.Sprintf("%d", year))
	}

	metadataTracef("[tvdb] GET .../search?query=%s&type=series&year=%d&remote_id=%s", title, year, remoteID)
	if err := s.client.doGET("https://api4.thetvdb.com/v4/search", params, &resp); err != nil {
		return nil, err
	}

	// Cache the result; misses are remembered for a shorter window.
	if len(resp.Data) > 0 {
		_ = s.cache.set(cacheID, resp.Data)
	} else {
		_ = s.cache.set(emptyCacheID, true)
	}

	return resp.Data, nil
}

type tvdbYear int

func (y *tvdbYear) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*y = 0
		return nil
	}

	var intVal int
	if err := json.Unmarshal(data, &intVal); err == nil {
		*y = tvdbYear(intVal)
		return nil
	}

	var strVal string
	if err := json.Unmarshal(data, &strVal); err == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			*y = 0
			return nil
		}
		if parsed := extractYearCandidate(strVal); parsed > 0 {
			*y = tvdbYear(parsed)
			return nil
		}
	}

	*y = 0
	return nil
}

// tvdbSeries represents a TVDB series response
type tvdbSeries struct {
	ID       int64    `json:"id"`
	Name     string   `json:"name"`
	Overview string   `json:"overview"`
	Year     tvdbYear `json:"year"`
	Score    float64  `json:"score"`
}

// tvdbSearchResult represents the enhanced search response from TVDB
type tvdbSearchResult struct {
	ObjectID        string            `json:"objectID"`
	Name            string            `json:"name"`
	Overview        string            `json:"overview"`
	Year            string            `json:"year"`
	TVDBID          string            `json:"tvdb_id"`
	ImageURL        string            `json:"image_url"`
	Thumbnail       string            `json:"thumbnail"`
	Genres          []string          `json:"genres"`
	Studios         []string          `json:"studios"`
	Director        string            `json:"director"`
	Country         string            `json:"country"`
	Status          string            `json:"status"`
	PrimaryLanguage string            `json:"primary_language"`
	Overviews       map[string]string `json:"overviews"`
	Translations    map[string]string `json:"translations"`
	RemoteIDs       []struct {
		ID         string `json:"id"`
		Type       int    `json:"type"`
		SourceName string `json:"sourceName"`
	} `json:"remote_ids"`
}

// getTrendingSeries uses MDBList to get latest TV shows, enriched with TVDB data
func (s *Service) getTrendingSeries() ([]models.TrendingItem, error) {
	// Fetch latest TV shows from MDBList
	mdblistTVShows, err := s.client.fetchMDBListTVShows()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch MDBList TV shows: %w", err)
	}

	log.Printf("[metadata] fetched %d MDBList TV shows for trending feed", len(mdblistTVShows))

	// Cap processing — 200 items is enough to fill 20-item shelves even with
	// aggressive kids rating filters.
	const processLimit = 200
	if len(mdblistTVShows) > processLimit {
		mdblistTVShows = mdblistTVShows[:processLimit]
	}

	// Create base items from MDBList data (fast, no API calls)
	items := make([]models.TrendingItem, len(mdblistTVShows))
	for i, tvShow := range mdblistTVShows {
		items[i] = models.TrendingItem{
			Rank: tvShow.Rank,
			Title: models.Title{
				ID:         fmt.Sprintf("mdblist:series:%d", tvShow.ID),
				Name:       tvShow.Title,
				Year:       tvShow.ReleaseYear,
				Language:   s.client.language,
				MediaType:  "series",
				Popularity: float64(100 - tvShow.Rank),
			},
		}
		if tvShow.IMDBID != "" {
			items[i].Title.IMDBID = tvShow.IMDBID
		}
		// The public feed's "id" is the TMDB ID (see getRecentMovies).
		if tvShow.ID > 0 {
			items[i].Title.TMDBID = int64(tvShow.ID)
		}
	}

	// Enrich with TVDB data concurrently (10 parallel workers)
	s.updateProgressPhase("trending-series", "enriching", len(items))
	const maxConcurrent = 10
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range items {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichSeriesTVDB(&items[idx].Title, mdblistTVShows[idx])
			s.incrementProgress("trending-series")
		}(i)
	}
	wg.Wait()

	return items, nil
}

func (s *Service) getTrendingSeriesLite(ctx context.Context) ([]models.TrendingItem, error) {
	mdblistTVShows, err := s.client.fetchMDBListTVShows()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch MDBList TV shows: %w", err)
	}
	const processLimit = 200
	if len(mdblistTVShows) > processLimit {
		mdblistTVShows = mdblistTVShows[:processLimit]
	}
	items := make([]mdblistItem, len(mdblistTVShows))
	for i, tvShow := range mdblistTVShows {
		items[i] = mdblistItem{
			ID:          tvShow.ID,
			Rank:        tvShow.Rank,
			Adult:       tvShow.Adult,
			Title:       tvShow.Title,
			TVDBID:      tvShow.TVDBID,
			IMDBID:      tvShow.IMDBID,
			MediaType:   "show",
			ReleaseYear: tvShow.ReleaseYear,
		}
	}
	normalizePublicMDBListItems(items)
	return s.enrichLiteMDBListItems(ctx, items, "trending-series"), nil
}

// enrichSeriesTVDB enriches a single series Title with TVDB artwork and metadata.
func (s *Service) enrichSeriesTVDB(title *models.Title, tvShow mdblistTVShow) {
	if !s.client.isConfigured() {
		if tvShow.TVDBID != nil {
			title.TVDBID = *tvShow.TVDBID
		}
		s.enrichTitleFromTMDB(context.Background(), title)
		return
	}
	var found bool

	if tvShow.TVDBID != nil && *tvShow.TVDBID > 0 {
		tvdbID := *tvShow.TVDBID
		var ext tvdbSeriesExtendedData
		var extErr error
		var trans *tvdbSeriesTranslation

		var innerWg sync.WaitGroup
		innerWg.Add(2)
		go func() {
			defer innerWg.Done()
			ext, extErr = s.cachedSeriesExtended(tvdbID, []string{"artworks"})
		}()
		go func() {
			defer innerWg.Done()
			trans, _ = s.cachedSeriesTranslations(tvdbID, s.client.language)
		}()
		innerWg.Wait()

		if extErr == nil {
			title.TVDBID = tvdbID
			title.ID = fmt.Sprintf("tvdb:series:%d", tvdbID)
			title.Overview = ext.Overview
			title.LifecycleStatus = strings.TrimSpace(ext.Status.Name)
			title.Status = seriesReleaseStatusFromTVDBExtended(ext, *title)
			applyTVDBSeriesReleaseDate(title, ext)
			found = true
			applyTVDBArtworks(title, ext.Artworks)
			if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
				title.Genres = genres
			}

			if trans != nil {
				if trans.Name != "" {
					title.Name = trans.Name
				}
				if trans.Overview != "" {
					title.Overview = trans.Overview
				}
			}
		}
	}

	if !found {
		remoteID := tvShow.IMDBID
		searchResults, err := s.searchTVDBSeries(tvShow.Title, tvShow.ReleaseYear, remoteID)
		// If no results, retry progressively relaxing constraints.
		// The show may be listed as a season of a parent series with a
		// different year/IMDB ID (e.g. "Company Retreat" is S2 of "Jury Duty").
		if (err != nil || len(searchResults) == 0) && tvShow.ReleaseYear > 0 {
			searchResults, err = s.searchTVDBSeries(tvShow.Title, 0, remoteID)
		}
		if (err != nil || len(searchResults) == 0) && remoteID != "" {
			searchResults, err = s.searchTVDBSeries(tvShow.Title, 0, "")
		}
		if err == nil && len(searchResults) > 0 {
			result := searchResults[0]
			title.TVDBID, _ = strconv.ParseInt(result.TVDBID, 10, 64)
			title.ID = fmt.Sprintf("tvdb:series:%s", result.TVDBID)
			title.Overview = result.Overview
			found = true

			// Use translated name/overview from search result if available
			lang3 := s.client.language
			if len(result.Translations) > 0 && lang3 != "" && lang3 != "eng" {
				if v := strings.TrimSpace(result.Translations[lang3]); v != "" {
					title.Name = v
				}
			}
			if result.Overviews != nil && lang3 != "" && lang3 != "eng" && result.Overviews[lang3] != "" {
				title.Overview = result.Overviews[lang3]
			}

			if len(result.Genres) > 0 {
				title.Genres = result.Genres
			}

			if title.IMDBID == "" {
				for _, remote := range result.RemoteIDs {
					id := strings.TrimSpace(remote.ID)
					if id == "" {
						continue
					}
					if strings.Contains(strings.ToLower(remote.SourceName), "imdb") {
						title.IMDBID = id
						break
					}
				}
			}
			if img := newTVDBImage(result.ImageURL, "poster", 0, 0); img != nil {
				title.Poster = img
			}
			thumbURL := normalizeTVDBImageURL(result.Thumbnail)
			if thumbURL != "" {
				title.Backdrop = &models.Image{URL: thumbURL, Type: "backdrop"}
			}

			if title.TVDBID > 0 {
				if title.Poster == nil || title.Backdrop == nil {
					if ext, err := s.cachedSeriesExtended(title.TVDBID, []string{"artworks"}); err == nil {
						applyTVDBArtworks(title, ext.Artworks)
						if len(title.Genres) == 0 {
							if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
								title.Genres = genres
							}
						}
					}
				}
				// Fetch translations for the user's language
				if trans, err := s.cachedSeriesTranslations(title.TVDBID, s.client.language); err == nil && trans != nil {
					if trans.Name != "" {
						title.Name = trans.Name
					}
					if trans.Overview != "" {
						title.Overview = trans.Overview
					}
				}
			}
		}
	}

	if !found && title.Overview == "" {
		if !s.enrichTitleFromTMDB(context.Background(), title) {
			title.Overview = fmt.Sprintf("TV series from %d", tvShow.ReleaseYear)
		}
	}
}

// Search queries TVDB for series or movies and returns normalized titles.
// The search results will use translated names from the translations field when available,
// preferring the configured language (e.g., English) over the original/primary language.
func (s *Service) Search(ctx context.Context, query string, mediaType string) ([]models.SearchResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []models.SearchResult{}, nil
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))

	// In demo mode, only return matching public domain content
	if s.demo {
		return s.searchDemo(ctx, q, mediaType), nil
	}
	if mediaType == "person" {
		return s.searchActors(ctx, q)
	}

	if mediaType == "" || mediaType == "all" {
		movieResults, movieErr := s.Search(ctx, q, "movie")
		seriesResults, seriesErr := s.Search(ctx, q, "series")
		personResults, _ := s.Search(ctx, q, "person")
		results := mergeSearchResults(append(append(movieResults, seriesResults...), personResults...))
		rankSearchResults(q, results)
		s.finalizeSearchReleaseStatuses(results)
		if len(results) > 0 || movieErr == nil || seriesErr == nil {
			return results, nil
		}
		if movieErr != nil {
			return nil, movieErr
		}
		return nil, seriesErr
	}

	allowAdultSearch := s.adultSearchAllowed()
	adultPolicy := "adult-blocked"
	if allowAdultSearch {
		adultPolicy = "adult-allowed"
	}
	key := cacheKey("metadata", "search", "v7", mediaType, q, s.client.language, adultPolicy)
	var cached []models.SearchResult
	if ok, _ := s.cache.get(key, &cached); ok {
		valid := false
		for _, item := range cached {
			if strings.TrimSpace(item.Title.Name) != "" {
				valid = true
				break
			}
		}
		if valid {
			rankSearchResults(q, cached)
			s.finalizeSearchReleaseStatuses(cached)
			return cached, nil
		}
	}
	var resp struct {
		Data []struct {
			Type            string            `json:"type"`
			ObjectID        string            `json:"objectID"`
			Slug            string            `json:"slug"`
			TVDBID          string            `json:"tvdb_id"`
			TMDBID          string            `json:"tmdb_id"`
			Name            string            `json:"name"`
			Overview        string            `json:"overview"`
			Overviews       map[string]string `json:"overviews"`
			Translations    map[string]string `json:"translations"`
			PrimaryLanguage string            `json:"primary_language"`
			Year            string            `json:"year"`
			FirstAirTime    string            `json:"first_air_time"`
			ImageURL        string            `json:"image_url"`
			Thumbnail       string            `json:"thumbnail"`
			Network         string            `json:"network"`
			Country         string            `json:"country"`
			RemoteIDs       []struct {
				ID         string `json:"id"`
				SourceName string `json:"sourceName"`
				Type       int    `json:"type"`
			} `json:"remote_ids"`
			Score float64     `json:"score"`
			Adult interface{} `json:"adult"`
		} `json:"data"`
	}
	// Apply type filter
	t := "series"
	if mediaType == "movie" || mediaType == "movies" {
		mediaType = "movie"
		t = "movie"
	} else {
		mediaType = "series"
	}
	params := url.Values{"query": []string{q}, "type": []string{t}, "limit": []string{"20"}}
	var tvdbErr error
	if s.client.isConfigured() {
		tvdbErr = s.client.doGET("https://api4.thetvdb.com/v4/search", params, &resp)
		if tvdbErr != nil {
			log.Printf("[metadata] TVDB search failed query=%q type=%s err=%v", q, mediaType, tvdbErr)
		}
	}

	results := make([]models.SearchResult, 0, len(resp.Data))
	if tvdbErr == nil {
		for _, d := range resp.Data {
			entryType := strings.ToLower(strings.TrimSpace(d.Type))
			entryMediaType := mediaType
			switch entryType {
			case "movie", "movies", "film", "films":
				entryMediaType = "movie"
			case "series", "show", "shows", "tv":
				entryMediaType = "series"
			}
			originalName := strings.TrimSpace(d.Name)
			name := originalName
			// Check for translated name in the requested language or English
			if len(d.Translations) > 0 {
				if v := strings.TrimSpace(d.Translations[s.client.language]); v != "" {
					name = v
				} else if v := strings.TrimSpace(d.Translations["eng"]); v != "" {
					name = v
				}
			}
			if name == "" {
				continue
			}
			overview := strings.TrimSpace(d.Overview)
			if len(d.Overviews) > 0 {
				if v := strings.TrimSpace(d.Overviews[s.client.language]); v != "" {
					overview = v
				} else if v := strings.TrimSpace(d.Overviews["eng"]); v != "" {
					overview = v
				}
			}
			year := 0
			if ys := strings.TrimSpace(d.Year); ys != "" {
				if parsedYear := extractYearCandidate(ys); parsedYear > 0 {
					year = parsedYear
				}
			}
			if year == 0 {
				if fas := strings.TrimSpace(d.FirstAirTime); fas != "" {
					if parsedYear := extractYearCandidate(fas); parsedYear > 0 {
						year = parsedYear
					}
				}
			}
			language := strings.TrimSpace(d.PrimaryLanguage)
			if language == "" {
				language = s.client.language
			}
			var tvdbID int64
			if idStr := strings.TrimSpace(d.TVDBID); idStr != "" {
				if parsed, err := strconv.ParseInt(idStr, 10, 64); err == nil {
					tvdbID = parsed
				}
			}
			title := models.Title{
				Name:        name,
				Overview:    overview,
				Year:        year,
				Language:    language,
				MediaType:   entryMediaType,
				TVDBID:      tvdbID,
				Network:     strings.TrimSpace(d.Network),
				CountryCode: strings.TrimSpace(d.Country),
				Adult:       isAdultMetadataValue(d.Adult),
			}
			if entryMediaType == "movie" {
				title.Status = models.MovieReleaseStatusUnknown
			} else if entryMediaType == "series" {
				title.Status = models.SeriesReleaseStatusFromDate(d.FirstAirTime)
			}
			if entryMediaType == "movie" || entryMediaType == "series" {
				// TVDB reports a movie's release date in first_air_time as well.
				title.ReleaseDate = models.NormalizeReleaseDate(d.FirstAirTime)
			}
			if tmdbIDStr := strings.TrimSpace(d.TMDBID); tmdbIDStr != "" {
				if tmdbID, err := strconv.ParseInt(tmdbIDStr, 10, 64); err == nil {
					title.TMDBID = tmdbID
				}
			}
			if originalName != "" && !strings.EqualFold(originalName, name) {
				title.OriginalName = originalName
			}
			aliasSet := make(map[string]struct{})
			var alternateTitles []string
			addAlias := func(candidate string) {
				trimmed := strings.TrimSpace(candidate)
				if trimmed == "" {
					return
				}
				if strings.EqualFold(trimmed, name) {
					return
				}
				lowered := strings.ToLower(trimmed)
				if _, exists := aliasSet[lowered]; exists {
					return
				}
				aliasSet[lowered] = struct{}{}
				alternateTitles = append(alternateTitles, trimmed)
			}
			addAlias(originalName)
			if len(d.Translations) > 0 {
				langs := make([]string, 0, len(d.Translations))
				for lang := range d.Translations {
					langs = append(langs, lang)
				}
				sort.Strings(langs)
				for _, lang := range langs {
					addAlias(d.Translations[lang])
				}
			}
			// Note: Skip fetching aliases here for faster search response.
			// Aliases are already included from translations above.
			// Full alias fetch happens during playback resolution when needed.
			if len(alternateTitles) > 0 {
				title.AlternateTitles = alternateTitles
			}
			if tvdbID > 0 {
				title.ID = fmt.Sprintf("tvdb:%s:%d", entryMediaType, tvdbID)
			}
			if title.ID == "" {
				if slug := strings.TrimSpace(d.Slug); slug != "" {
					title.ID = fmt.Sprintf("tvdb:%s:%s", entryMediaType, slug)
				} else if objectID := strings.TrimSpace(d.ObjectID); objectID != "" {
					title.ID = fmt.Sprintf("tvdb:%s:%s", entryMediaType, objectID)
				}
			}
			if imgURL := normalizeTVDBImageURL(d.ImageURL); imgURL != "" {
				title.Poster = &models.Image{URL: imgURL, Type: "poster"}
			}
			if thumbURL := normalizeTVDBImageURL(d.Thumbnail); thumbURL != "" {
				if title.Poster == nil {
					title.Poster = &models.Image{URL: thumbURL, Type: "poster"}
				}
				title.Backdrop = &models.Image{URL: thumbURL, Type: "backdrop"}
			}
			for _, remote := range d.RemoteIDs {
				id := strings.TrimSpace(remote.ID)
				if id == "" {
					continue
				}
				lower := strings.ToLower(remote.SourceName)
				switch {
				case strings.Contains(lower, "imdb"):
					title.IMDBID = id
				case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
					if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
						title.TMDBID = tmdbID
					}
				}
			}
			if title.ID == "" {
				// Ensure a stable ID even if TVDB slug is missing
				fallbackID := fmt.Sprintf("tvdb:%s:%s", entryMediaType, strings.ReplaceAll(strings.ToLower(name), " ", "-"))
				title.ID = fallbackID
			}
			score := int(d.Score)
			if d.Score > 0 && score == 0 {
				score = int(d.Score + 0.5)
			}
			results = append(results, models.SearchResult{Title: title, Score: score})
		}
	}

	if s.tmdb != nil && s.tmdb.isConfigured() {
		if tmdbResults, err := s.tmdb.searchTitles(ctx, q, mediaType, 20, allowAdultSearch); err == nil {
			results = append(results, tmdbResults...)
		} else {
			log.Printf("[metadata] TMDB search failed query=%q type=%s err=%v", q, mediaType, err)
		}
	}

	results = mergeSearchResults(results)
	if !allowAdultSearch {
		results = filterAdultSearchResults(results)
	}
	if len(results) == 0 && tvdbErr != nil {
		return nil, tvdbErr
	}
	s.enrichSearchResults(ctx, results)
	rankSearchResults(q, results)
	s.finalizeSearchReleaseStatuses(results)
	_ = s.cache.set(key, results)
	return results, nil
}

func (s *Service) enrichSearchResults(ctx context.Context, results []models.SearchResult) {
	if len(results) == 0 || strings.EqualFold(s.client.language, "eng") || strings.TrimSpace(s.client.language) == "" {
		return
	}
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			title := &results[idx].Title
			if s.client.isConfigured() {
				s.applySearchTranslation(title)
			}
			s.applyTMDBTranslation(ctx, title)
			if title.TMDBID > 0 {
				mediaType := "movie"
				if strings.EqualFold(title.MediaType, "series") || strings.EqualFold(title.MediaType, "tv") {
					mediaType = "series"
				}
				s.applyCachedTMDBImages(ctx, title, mediaType, title.TMDBID)
			}
		}(i)
	}
	wg.Wait()
}

func ensureSearchMovieReleaseStatuses(results []models.SearchResult) {
	for i := range results {
		ensureTitleReleaseStatus(&results[i].Title)
	}
}

func ensureTrendingMovieReleaseStatuses(items []models.TrendingItem) {
	for i := range items {
		ensureTitleReleaseStatus(&items[i].Title)
	}
}

func ensureTitleMovieReleaseStatus(title *models.Title) {
	ensureTitleReleaseStatus(title)
}

func ensureTitleReleaseStatus(title *models.Title) {
	if title == nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(title.MediaType)) {
	case "movie":
		status := strings.TrimSpace(title.Status)
		if status != "" && status != models.MovieReleaseStatusUnknown {
			return
		}
		title.Status = models.MovieReleaseStatus(*title)
	case "series":
		normalizeSeriesTitleReleaseStatus(title, nil)
	}
}

func normalizeSeriesDetailsReleaseStatus(details *models.SeriesDetails) {
	if details == nil {
		return
	}
	normalizeSeriesTitleReleaseStatus(&details.Title, details.Seasons)
}

func normalizeSeriesTitleReleaseStatus(title *models.Title, seasons []models.SeriesSeason) {
	if title == nil || !strings.EqualFold(strings.TrimSpace(title.MediaType), "series") {
		return
	}
	status := strings.TrimSpace(title.Status)
	lower := strings.ToLower(status)
	if status != "" && lower != models.SeriesReleaseStatusReleased && lower != models.SeriesReleaseStatusUnreleased {
		if strings.TrimSpace(title.LifecycleStatus) == "" {
			title.LifecycleStatus = status
		}
		title.Status = ""
	}
	if strings.TrimSpace(title.Status) != "" {
		return
	}
	if len(seasons) > 0 {
		title.Status = models.SeriesReleaseStatusFromSeasons(seasons)
		return
	}
	title.Status = models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(*title))
}

func seriesTitleAirDateFallback(title models.Title) string {
	if title.Year > 0 && title.Year < time.Now().Year() {
		return fmt.Sprintf("%04d-01-01", title.Year)
	}
	return ""
}

// applyTMDBTranslation localizes a search result's name/overview using TMDB,
// which carries localized strings for many TMDB-sourced titles that lack TVDB
// translations (e.g. movies). It only overwrites with non-empty localized
// values so a good TVDB translation is never clobbered with a blank.
func (s *Service) applyTMDBTranslation(ctx context.Context, title *models.Title) {
	if title == nil || title.TMDBID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}
	if strings.TrimSpace(s.tmdb.language) == "" || strings.EqualFold(s.tmdb.language, "eng") {
		return
	}
	var localized *models.Title
	var err error
	if strings.EqualFold(title.MediaType, "series") || strings.EqualFold(title.MediaType, "tv") {
		localized, err = s.tmdb.seriesDetails(ctx, title.TMDBID)
	} else {
		localized, err = s.tmdb.movieDetails(ctx, title.TMDBID)
	}
	if err != nil || localized == nil {
		return
	}
	if overview := strings.TrimSpace(localized.Overview); overview != "" {
		title.Overview = overview
	}
	if name := strings.TrimSpace(localized.Name); name != "" && !strings.EqualFold(name, title.Name) {
		if strings.TrimSpace(title.OriginalName) == "" {
			title.OriginalName = title.Name
		}
		title.Name = name
	}
}

func (s *Service) applySearchTranslation(title *models.Title) {
	if title == nil || title.TVDBID <= 0 || strings.TrimSpace(s.client.language) == "" || strings.EqualFold(s.client.language, "eng") {
		return
	}
	var translation *tvdbSeriesTranslation
	var err error
	if strings.EqualFold(title.MediaType, "movie") {
		translation, err = s.cachedMovieTranslations(title.TVDBID, s.client.language)
	} else {
		translation, err = s.cachedSeriesTranslations(title.TVDBID, s.client.language)
	}
	if err != nil || translation == nil {
		return
	}
	if name := strings.TrimSpace(translation.Name); name != "" && !strings.EqualFold(name, title.Name) {
		if strings.TrimSpace(title.OriginalName) == "" {
			title.OriginalName = title.Name
		}
		title.Name = name
	}
	if overview := strings.TrimSpace(translation.Overview); overview != "" {
		title.Overview = overview
	}
}

func filterAdultSearchResults(results []models.SearchResult) []models.SearchResult {
	if len(results) == 0 {
		return results
	}
	filtered := results[:0]
	for _, result := range results {
		if result.Title.Adult {
			continue
		}
		filtered = append(filtered, result)
	}
	return filtered
}

func isAdultMetadataValue(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case string:
		normalized := strings.ToLower(strings.TrimSpace(v))
		return normalized == "true" || normalized == "1" || normalized == "yes"
	default:
		return false
	}
}

func mergeSearchResults(results []models.SearchResult) []models.SearchResult {
	if len(results) <= 1 {
		return results
	}
	merged := make([]models.SearchResult, 0, len(results))
	seen := make(map[string]int)
	for _, result := range results {
		key := searchResultIdentity(result.Title)
		if key == "" {
			merged = append(merged, result)
			continue
		}
		if idx, ok := seen[key]; ok {
			existing := &merged[idx]
			if shouldReplaceSearchResult(*existing, result) {
				replacement := result
				if existing.Score > replacement.Score {
					replacement.Score = existing.Score
				}
				mergeSearchTitleIDs(&replacement.Title, existing.Title)
				*existing = replacement
			} else {
				if result.Score > existing.Score {
					existing.Score = result.Score
				}
				mergeSearchTitleIDs(&existing.Title, result.Title)
			}
			continue
		}
		seen[key] = len(merged)
		merged = append(merged, result)
	}
	return merged
}

func searchResultIdentity(title models.Title) string {
	if title.TMDBID > 0 {
		return fmt.Sprintf("%s:tmdb:%d", title.MediaType, title.TMDBID)
	}
	if title.TVDBID > 0 {
		return fmt.Sprintf("%s:tvdb:%d", title.MediaType, title.TVDBID)
	}
	if imdbID := strings.TrimSpace(title.IMDBID); imdbID != "" {
		return fmt.Sprintf("%s:imdb:%s", title.MediaType, strings.ToLower(imdbID))
	}
	name := strings.ToLower(strings.TrimSpace(title.Name))
	if name == "" {
		return ""
	}
	return fmt.Sprintf("%s:name:%s:%d", title.MediaType, name, title.Year)
}

func shouldReplaceSearchResult(existing, candidate models.SearchResult) bool {
	if strings.HasPrefix(existing.Title.ID, "tmdb:") && strings.HasPrefix(candidate.Title.ID, "tvdb:") {
		return true
	}
	if existing.Title.Poster == nil && candidate.Title.Poster != nil {
		return true
	}
	if candidate.Score > existing.Score && existing.Title.Poster == nil {
		return true
	}
	return false
}

func mergeSearchTitleIDs(dst *models.Title, src models.Title) {
	dst.Adult = dst.Adult || src.Adult
	if dst.TMDBID == 0 {
		dst.TMDBID = src.TMDBID
	}
	if dst.TVDBID == 0 {
		dst.TVDBID = src.TVDBID
	}
	if strings.TrimSpace(dst.IMDBID) == "" {
		dst.IMDBID = src.IMDBID
	}
	if dst.Poster == nil {
		dst.Poster = src.Poster
	}
	if dst.Backdrop == nil {
		dst.Backdrop = src.Backdrop
	}
	if dst.Popularity == 0 {
		dst.Popularity = src.Popularity
	}
	if dst.VoteCount == 0 {
		dst.VoteCount = src.VoteCount
	}
	if strings.TrimSpace(dst.ReleaseDate) == "" {
		dst.ReleaseDate = src.ReleaseDate
	}
}

// FetchAliases returns all known alternate names for a title from TVDB.
// Results are cached to avoid redundant API calls.
func (s *Service) FetchAliases(mediaType string, tvdbID int64) []string {
	return s.fetchTVDBAliases(mediaType, tvdbID)
}

// FetchAliasesWithLanguage returns all known alternate names with their language codes.
func (s *Service) FetchAliasesWithLanguage(mediaType string, tvdbID int64) []models.LanguageAlias {
	return s.fetchTVDBAliasesWithLanguage(mediaType, tvdbID)
}

// FetchAliasesForTitle combines provider aliases, using TMDB when TVDB is
// disabled or when the title has no TVDB mapping.
func (s *Service) FetchAliasesForTitle(ctx context.Context, mediaType string, tmdbID, tvdbID int64) []models.LanguageAlias {
	aliases := append([]models.LanguageAlias(nil), s.fetchTVDBAliasesWithLanguage(mediaType, tvdbID)...)
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return aliases
	}
	if tmdbID <= 0 && tvdbID > 0 {
		tmdbID, _ = s.tmdb.findByTVDBID(ctx, tvdbID, mediaType)
	}
	if tmdbID <= 0 {
		return aliases
	}
	var title *models.Title
	if strings.EqualFold(strings.TrimSpace(mediaType), "movie") {
		title, _ = s.tmdb.movieDetails(ctx, tmdbID)
	} else {
		title, _ = s.tmdb.seriesDetails(ctx, tmdbID)
	}
	if title == nil {
		return aliases
	}
	seen := make(map[string]struct{}, len(aliases)+len(title.AlternateTitles)+1)
	for _, alias := range aliases {
		seen[strings.ToLower(strings.TrimSpace(alias.Name))] = struct{}{}
	}
	add := func(name, language string) {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if name == "" || strings.EqualFold(name, title.Name) {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		aliases = append(aliases, models.LanguageAlias{Name: name, Language: strings.TrimSpace(language)})
	}
	add(title.OriginalName, title.Language)
	for _, alternate := range title.AlternateTitles {
		add(alternate, "")
	}
	return aliases
}

func (s *Service) fetchTVDBAliasesWithLanguage(mediaType string, tvdbID int64) []models.LanguageAlias {
	if s.cache == nil || tvdbID <= 0 {
		return nil
	}

	kind := "series"
	fetch := func(id int64) ([]tvdbAlias, error) {
		return s.client.seriesAliases(id)
	}
	if strings.ToLower(strings.TrimSpace(mediaType)) == "movie" {
		kind = "movie"
		fetch = func(id int64) ([]tvdbAlias, error) {
			return s.client.movieAliases(id)
		}
	}

	key := cacheKey("tvdb", "aliases_lang", kind, strconv.FormatInt(tvdbID, 10))
	var cached []models.LanguageAlias
	if ok, _ := s.cache.get(key, &cached); ok {
		return cached
	}
	if !s.client.isConfigured() {
		return nil
	}

	aliases, err := fetch(tvdbID)
	if err != nil {
		log.Printf("[metadata] %s aliases_lang fetch failed tvdbId=%d err=%v", kind, tvdbID, err)
		return nil
	}

	result := make([]models.LanguageAlias, 0, len(aliases))
	for _, alias := range aliases {
		trimmed := strings.TrimSpace(alias.Name)
		if trimmed == "" {
			continue
		}
		result = append(result, models.LanguageAlias{Name: trimmed, Language: strings.TrimSpace(alias.Language)})
	}

	_ = s.cache.set(key, result)
	return result
}

func (s *Service) fetchTVDBAliases(mediaType string, tvdbID int64) []string {
	if s.cache == nil || tvdbID <= 0 {
		return nil
	}

	kind := "series"
	fetch := func(id int64) ([]tvdbAlias, error) {
		return s.client.seriesAliases(id)
	}
	if strings.ToLower(strings.TrimSpace(mediaType)) == "movie" {
		kind = "movie"
		fetch = func(id int64) ([]tvdbAlias, error) {
			return s.client.movieAliases(id)
		}
	}

	key := cacheKey("tvdb", "aliases", kind, strconv.FormatInt(tvdbID, 10))
	var cached []string
	if ok, _ := s.cache.get(key, &cached); ok {
		return cached
	}
	if !s.client.isConfigured() {
		return nil
	}

	aliases, err := fetch(tvdbID)
	if err != nil {
		log.Printf("[metadata] %s aliases fetch failed tvdbId=%d err=%v", kind, tvdbID, err)
		return nil
	}

	names := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		trimmed := strings.TrimSpace(alias.Name)
		if trimmed == "" {
			continue
		}
		names = append(names, trimmed)
	}

	_ = s.cache.set(key, names)
	return names
}

func (s *Service) resolveSeriesTVDBID(ctx context.Context, req models.SeriesDetailsQuery) (int64, error) {
	req = normalizeSeriesDetailsQueryIDs(req)

	// Fast path: if we already have the TVDB ID, return it
	if req.TVDBID > 0 {
		return req.TVDBID, nil
	}

	if id := parseTVDBIDFromTitleID(req.TitleID); id > 0 {
		return id, nil
	}

	name := strings.TrimSpace(req.Name)
	if name == "" && req.TMDBID <= 0 {
		return 0, fmt.Errorf("series name required to resolve tvdb id")
	}

	// Deduplicate concurrent requests for the same series
	requestKey := cacheKey("resolve", "series", name, fmt.Sprintf("%d", req.Year), fmt.Sprintf("%d", req.TMDBID), strings.TrimSpace(req.IMDBID))

	s.inflightMu.Lock()
	if inflight, exists := s.inflightRequests[requestKey]; exists {
		// Another request is already in flight for this series
		s.inflightMu.Unlock()
		log.Printf("[metadata] waiting for inflight tvdb id resolution name=%q year=%d", name, req.Year)
		inflight.wg.Wait()
		return inflight.result, inflight.err
	}

	// Create a new inflight request
	inflight := &inflightRequest{}
	inflight.wg.Add(1)
	s.inflightRequests[requestKey] = inflight
	s.inflightMu.Unlock()

	// Perform the actual resolution
	id, err := s.resolveSeriesTVDBIDActual(ctx, req)

	// Store the result and signal completion
	inflight.result = id
	inflight.err = err
	inflight.wg.Done()

	// Clean up the inflight request
	s.inflightMu.Lock()
	delete(s.inflightRequests, requestKey)
	s.inflightMu.Unlock()

	return id, err
}

func (s *Service) cachedTVDBSeriesID(req models.SeriesDetailsQuery) int64 {
	if req.TVDBID > 0 {
		return req.TVDBID
	}
	if id := parseTVDBIDFromTitleID(req.TitleID); id > 0 {
		return id
	}
	if req.TMDBID <= 0 || s == nil || s.cache == nil {
		return 0
	}
	var tvdbID int64
	if ok, _ := s.cache.get(seriesTVDBResolutionCacheKey(req.TMDBID), &tvdbID); ok && tvdbID > 0 {
		return tvdbID
	}
	return 0
}

// tryFallbackSeriesTVDBID is called when a TVDB series fetch returns 404 (stub
// or deleted entry). It re-resolves through TVDB search, bypassing the
// TMDB-derived mapping: TMDB's external_ids can keep pointing at a TVDB record
// that was deleted or merged (e.g. TMDB 296286 → dead TVDB 465973), so reusing
// it would just return the same dead ID. Search drops the year constraint so it
// can also find a parent series (e.g. "Company Retreat" → "Jury Duty" S2).
// Returns 0 if no fallback found.
func (s *Service) tryFallbackSeriesTVDBID(ctx context.Context, req models.SeriesDetailsQuery, failedID int64) int64 {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return 0
	}

	// Check if we've already resolved this failed ID
	fallbackKey := cacheKey("tvdb", "series-fallback", "v2", strconv.FormatInt(failedID, 10))
	var cachedFallback int64
	if ok, _ := s.cache.get(fallbackKey, &cachedFallback); ok {
		if cachedFallback > 0 {
			log.Printf("[metadata] tvdb series fallback cache hit: %d → %d for %q", failedID, cachedFallback, name)
		}
		return cachedFallback
	}

	log.Printf("[metadata] tvdb series %d returned 404, searching by name %q (no year constraint)", failedID, name)
	fallbackReq := req
	fallbackReq.TVDBID = 0
	fallbackReq.Year = 0
	if strings.TrimSpace(fallbackReq.IMDBID) == "" && fallbackReq.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		// An IMDB remote-id search is the most precise way to find the live
		// TVDB record, so borrow the IMDB ID from TMDB when the caller lacks it.
		if title, err := s.tmdb.seriesDetails(ctx, fallbackReq.TMDBID); err == nil && title != nil {
			fallbackReq.IMDBID = strings.TrimSpace(title.IMDBID)
		}
	}
	altID, exactMatch, altErr := s.searchSeriesTVDBID(fallbackReq, failedID)
	if altErr == nil && altID > 0 && altID != failedID {
		log.Printf("[metadata] tvdb 404 fallback: resolved %q to tvdbId=%d (was %d)", name, altID, failedID)
		_ = s.cache.set(fallbackKey, altID)
		if exactMatch && req.TMDBID > 0 {
			// Repoint the TMDB→TVDB mapping so later lookups skip the dead ID.
			// Only remote-id matches qualify; a loose name match must not
			// overwrite the authoritative mapping.
			resolveKey := seriesTVDBResolutionCacheKey(req.TMDBID)
			var cachedID int64
			if ok, _ := s.cache.get(resolveKey, &cachedID); !ok || cachedID == failedID {
				_ = s.cache.set(resolveKey, altID)
			}
		}
		return altID
	}

	// Cache the miss so we don't retry
	_ = s.cache.set(fallbackKey, int64(0))
	return 0
}

func (s *Service) resolveSeriesTVDBIDActual(ctx context.Context, req models.SeriesDetailsQuery) (int64, error) {
	name := strings.TrimSpace(req.Name)

	// Check if we have a cached TMDB→TVDB ID mapping
	if req.TMDBID > 0 {
		cacheID := seriesTVDBResolutionCacheKey(req.TMDBID)
		var cachedTVDBID int64
		if ok, _ := s.cache.get(cacheID, &cachedTVDBID); ok && cachedTVDBID > 0 {
			log.Printf("[metadata] tmdb→tvdb resolution cache hit tmdbId=%d → tvdbId=%d for series %q", req.TMDBID, cachedTVDBID, name)
			return cachedTVDBID, nil
		}
		missingKey := missingTMDBSeriesCacheKey(req.TMDBID)
		var knownMissing bool
		missingCached, _ := s.cache.get(missingKey, &knownMissing)
		if missingCached && knownMissing {
			log.Printf("[metadata] TMDB missing-series cache hit tmdbId=%d", req.TMDBID)
		} else if s.tmdb != nil && s.tmdb.isConfigured() {
			title, err := s.tmdb.seriesDetails(ctx, req.TMDBID)
			if err == nil && title != nil {
				if title.TVDBID > 0 {
					log.Printf("[metadata] resolved tvdb id %d via TMDB external_ids tmdbId=%d for series %q", title.TVDBID, req.TMDBID, name)
					_ = s.cache.set(cacheID, title.TVDBID)
					return title.TVDBID, nil
				}
				// A successful TMDB lookup with no TVDB external ID is authoritative:
				// the title may deliberately have no standalone TVDB series (for
				// example Animaniacs 2020). A name search can select an unrelated
				// same-year title and poison the provider mapping cache.
				return 0, fmt.Errorf("tmdb series %d has no tvdb external id", req.TMDBID)
			}
			if err != nil {
				log.Printf("[metadata] TMDB external id lookup failed tmdbId=%d err=%v", req.TMDBID, err)
				if isTMDBNotFound(err) {
					_ = s.cache.set(missingKey, true)
				}
			}
		}
	}
	id, _, err := s.searchSeriesTVDBID(req, 0)
	return id, err
}

// searchSeriesTVDBID resolves a series TVDB ID via TVDB search, preferring
// exact TMDB/IMDB remote-id matches over language-ranked name matches.
// excludeID (when > 0) is skipped, e.g. a TVDB ID that just returned 404.
func (s *Service) searchSeriesTVDBID(req models.SeriesDetailsQuery, excludeID int64) (id int64, exactMatch bool, err error) {
	name := strings.TrimSpace(req.Name)
	if !s.client.isConfigured() {
		return 0, false, fmt.Errorf("tvdb api key not configured")
	}
	if name == "" {
		return 0, false, fmt.Errorf("series name required to resolve tvdb id")
	}

	var results []tvdbSearchResult
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		results, err = s.searchTVDBSeries(name, 0, imdbID)
		if err != nil {
			log.Printf("[metadata] tvdb imdb series search failed imdbId=%s name=%q err=%v", imdbID, name, err)
		}
		results = excludeTVDBSearchResult(results, excludeID)
	}
	if len(results) == 0 {
		results, err = s.searchTVDBSeries(name, req.Year, "")
		results = excludeTVDBSearchResult(results, excludeID)
	}
	if err != nil {
		return 0, false, err
	}

	// If we have a TMDB ID, try to match it exactly first
	if req.TMDBID > 0 {
		tmdbIDStr := fmt.Sprintf("%d", req.TMDBID)
		for _, result := range results {
			if strings.TrimSpace(result.TVDBID) == "" {
				continue
			}
			// Check if this result has matching TMDB ID in remote_ids
			for _, remote := range result.RemoteIDs {
				if strings.Contains(strings.ToLower(remote.SourceName), "themoviedb") ||
					strings.Contains(strings.ToLower(remote.SourceName), "tmdb") {
					if strings.TrimSpace(remote.ID) == tmdbIDStr {
						// Found exact TMDB match!
						id, err := strconv.ParseInt(strings.TrimSpace(result.TVDBID), 10, 64)
						if err == nil {
							log.Printf("[metadata] resolved tvdb id %d via tmdb match tmdbId=%d for series %q", id, req.TMDBID, name)
							// Cache the TMDB→TVDB ID mapping
							cacheID := seriesTVDBResolutionCacheKey(req.TMDBID)
							_ = s.cache.set(cacheID, id)
							return id, true, nil
						}
					}
				}
			}
		}
	}

	// If we have an IMDB ID, try to match it exactly via remote_ids
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		for _, result := range results {
			if strings.TrimSpace(result.TVDBID) == "" {
				continue
			}
			for _, remote := range result.RemoteIDs {
				sourceLower := strings.ToLower(remote.SourceName)
				if strings.Contains(sourceLower, "imdb") {
					if strings.TrimSpace(remote.ID) == imdbID {
						id, err := strconv.ParseInt(strings.TrimSpace(result.TVDBID), 10, 64)
						if err == nil {
							log.Printf("[metadata] resolved tvdb id %d via imdb match imdbId=%s for series %q", id, imdbID, name)
							return id, true, nil
						}
					}
				}
			}
		}
	}

	// Filter results to prefer English or original language versions
	// Avoid foreign dubs (Italian, Spanish, French, etc.)
	var englishResults, originalResults, otherResults []tvdbSearchResult
	// Temporarily disabled to allow all language content
	// excludedLanguages := map[string]bool{
	// 	"ita": true, "spa": true, "fra": true, "deu": true, "por": true,
	// 	"tur": true, "pol": true, "rus": true, "ara": true, "kor": true,
	// 	"zho": true, "hin": true, "tha": true, "vie": true,
	// }

	for _, result := range results {
		if strings.TrimSpace(result.TVDBID) == "" {
			continue
		}

		lang := strings.ToLower(strings.TrimSpace(result.PrimaryLanguage))

		// Skip known foreign dubs
		// Temporarily disabled
		// if excludedLanguages[lang] {
		// 	continue
		// }

		// Categorize by language preference
		if lang == "eng" {
			englishResults = append(englishResults, result)
		} else if lang == "jpn" {
			// Japanese is often the original for anime
			originalResults = append(originalResults, result)
		} else {
			otherResults = append(otherResults, result)
		}
	}

	// Try English first, then original language, then any other
	for _, resultSet := range [][]tvdbSearchResult{englishResults, originalResults, otherResults} {
		if len(resultSet) > 0 {
			result := resultSet[0]
			id, err := strconv.ParseInt(strings.TrimSpace(result.TVDBID), 10, 64)
			if err != nil {
				continue
			}
			log.Printf("[metadata] resolved tvdb id %d with language=%q for series %q", id, result.PrimaryLanguage, name)

			return id, false, nil
		}
	}

	return 0, false, fmt.Errorf("no tvdb match found for %q", name)
}

func excludeTVDBSearchResult(results []tvdbSearchResult, excludeID int64) []tvdbSearchResult {
	if excludeID <= 0 || len(results) == 0 {
		return results
	}
	excluded := strconv.FormatInt(excludeID, 10)
	filtered := make([]tvdbSearchResult, 0, len(results))
	for _, result := range results {
		if strings.TrimSpace(result.TVDBID) != excluded {
			filtered = append(filtered, result)
		}
	}
	return filtered
}

func seriesTVDBResolutionCacheKey(tmdbID int64) string {
	// v2 invalidates legacy name-derived mappings that could associate an
	// authoritative TMDB title with an unrelated TVDB search result.
	return cacheKey("tvdb", "resolve", "tmdb", "v2", fmt.Sprintf("%d", tmdbID))
}

func missingTMDBSeriesCacheKey(tmdbID int64) string {
	return cacheKey("tmdb", "missing", "series", "v1", fmt.Sprintf("%d", tmdbID))
}

func seriesTMDBIDMismatch(title models.Title, requestedTMDBID int64) bool {
	return requestedTMDBID > 0 && title.TMDBID > 0 && title.TMDBID != requestedTMDBID
}

// seriesProviderMismatch reports whether TVDB series details describe a
// different show than the requested TMDB entry. TVDB sometimes keeps as one
// series what TMDB splits in two: The Great British Bake Off is TVDB 184871
// (all seasons), but TMDB 34549 (BBC years) and 87012 (Channel 4 years), and
// TVDB links back only to 87012. When the requested TMDB entry itself names
// this TVDB series, the TVDB data is the right show (and the numbering stored
// in watch history), so a differing TMDB back-link is not a mismatch.
func (s *Service) seriesProviderMismatch(ctx context.Context, title models.Title, tvdbID, requestedTMDBID int64) bool {
	if !seriesTMDBIDMismatch(title, requestedTMDBID) {
		return false
	}
	if tvdbID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if tmdbTitle, err := s.tmdb.seriesDetails(ctx, requestedTMDBID); err == nil && tmdbTitle != nil && tmdbTitle.TVDBID == tvdbID {
			log.Printf("[metadata] tmdb %d links to tvdb %d, which links back to tmdb %d; keeping TVDB details",
				requestedTMDBID, tvdbID, title.TMDBID)
			return false
		}
	}
	return true
}

func normalizeSeriesDetailsQueryIDs(req models.SeriesDetailsQuery) models.SeriesDetailsQuery {
	if req.TMDBID == 0 {
		req.TMDBID = parseTMDBIDFromTitleID(req.TitleID)
	}
	if req.TVDBID == 0 {
		req.TVDBID = parseTVDBIDFromTitleID(req.TitleID)
	}
	return req
}

func parseTVDBIDFromTitleID(titleID string) int64 {
	trimmed := strings.TrimSpace(titleID)
	if trimmed == "" {
		return 0
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "tvdb:") {
		parts := strings.Split(trimmed, ":")
		if len(parts) > 0 {
			candidate := strings.TrimSpace(parts[len(parts)-1])
			if id, err := strconv.ParseInt(candidate, 10, 64); err == nil {
				return id
			}
		}
	}

	if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return id
	}

	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func normalizeTVDBImageURL(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		return trimmed
	}
	if strings.HasPrefix(trimmed, "//") {
		return "https:" + trimmed
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "artworks.thetvdb.com") {
		return "https://" + strings.TrimPrefix(trimmed, "//")
	}
	if strings.Contains(lower, "thetvdb.com") {
		return "https://" + strings.TrimPrefix(trimmed, "//")
	}
	if strings.HasPrefix(trimmed, "/") {
		return tvdbArtworkBaseURL + trimmed
	}
	return tvdbArtworkBaseURL + "/" + strings.TrimPrefix(trimmed, "/")
}

func applyTVDBArtworks(title *models.Title, arts []tvdbArtwork) bool {
	if title == nil {
		return false
	}
	updated := false
	const maxBackdrops = 5
	for _, art := range arts {
		normalized := normalizeTVDBImageURL(art.Image)
		if normalized == "" {
			continue
		}
		if title.Poster == nil && artworkLooksLikePoster(art) {
			title.Poster = &models.Image{URL: normalized, Type: "poster", Width: art.Width, Height: art.Height}
			updated = true
		}
		if artworkLooksLikeBackdrop(art) {
			img := models.Image{
				URL:        normalized,
				Type:       "backdrop",
				Width:      art.Width,
				Height:     art.Height,
				Language:   art.Language,
				IsTextless: art.Language == "",
			}
			if title.Backdrop == nil {
				title.Backdrop = &img
				updated = true
			} else if len(title.Backdrops) < maxBackdrops && normalized != title.Backdrop.URL {
				title.Backdrops = append(title.Backdrops, img)
				updated = true
			}
		}
		if title.Poster != nil && title.Backdrop != nil && len(title.Backdrops) >= maxBackdrops {
			break
		}
	}
	return updated
}

func artworkLooksLikePoster(art tvdbArtwork) bool {
	lt := strings.ToLower(art.Type.String())
	switch {
	case strings.Contains(lt, "poster"), strings.Contains(lt, "cover"):
		return true
	case lt == "2", lt == "4", lt == "14":
		return true
	}
	path := strings.ToLower(art.Image)
	return strings.Contains(path, "poster") || strings.Contains(path, "/covers/")
}

func artworkLooksLikeBackdrop(art tvdbArtwork) bool {
	lt := strings.ToLower(art.Type.String())
	switch {
	case strings.Contains(lt, "background"), strings.Contains(lt, "fanart"), strings.Contains(lt, "backdrop"):
		return true
	case lt == "3", lt == "5", lt == "15":
		return true
	}
	path := strings.ToLower(art.Image)
	return strings.Contains(path, "background") || strings.Contains(path, "fanart") || strings.Contains(path, "backdrop")
}

func newTVDBImage(urlValue, imageType string, width, height int) *models.Image {
	normalized := normalizeTVDBImageURL(urlValue)
	if normalized == "" {
		return nil
	}
	return &models.Image{URL: normalized, Type: imageType, Width: width, Height: height}
}

func (s *Service) resolveTMDBSeriesID(ctx context.Context, req models.SeriesDetailsQuery) int64 {
	if req.TMDBID > 0 {
		return req.TMDBID
	}
	if id := parseTMDBIDFromTitleID(req.TitleID); id > 0 {
		return id
	}
	if s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return 0
	}
	tvdbID := req.TVDBID
	if tvdbID <= 0 {
		tvdbID = parseTVDBIDFromTitleID(req.TitleID)
	}
	if tvdbID > 0 {
		key := cacheKey("tmdb", "resolve", "series", "tvdb", strconv.FormatInt(tvdbID, 10))
		var cached int64
		if ok, _ := s.cache.get(key, &cached); ok && cached > 0 {
			return cached
		}
		if id, err := s.tmdb.findByTVDBID(ctx, tvdbID, "series"); err == nil && id > 0 {
			_ = s.cache.set(key, id)
			return id
		}
	}
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		if s.idCache != nil {
			if id := s.getTMDBIDForIMDBTV(ctx, imdbID); id > 0 {
				return id
			}
		} else if id, err := s.tmdb.findTVByIMDBID(ctx, imdbID); err == nil && id > 0 {
			return id
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return 0
	}
	results, err := s.tmdb.searchTitles(ctx, name, "series", 5, false)
	if err != nil {
		log.Printf("[metadata] tmdb series title/year fallback search error title=%q year=%d err=%v", name, req.Year, err)
		return 0
	}
	for _, result := range results {
		if result.Title.TMDBID <= 0 || !strings.EqualFold(strings.TrimSpace(result.Title.MediaType), "series") {
			continue
		}
		if !normalizedListTitleYearEqual(name, result.Title.Name, req.Year) && !normalizedListTitleYearEqual(name, result.Title.OriginalName, req.Year) {
			continue
		}
		if req.Year > 0 && result.Title.Year > 0 && req.Year != result.Title.Year {
			continue
		}
		return result.Title.TMDBID
	}
	return 0
}

func (s *Service) tmdbSeriesInfoFallback(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	tmdbID := s.resolveTMDBSeriesID(ctx, req)
	if tmdbID <= 0 {
		return nil, fmt.Errorf("unable to resolve tmdb id for series")
	}
	cacheID := cacheKey("tmdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tmdbID, 10))
	var cached models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok && strings.TrimSpace(cached.Name) != "" {
		return &cached, nil
	}
	title, err := s.tmdb.seriesDetails(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	if title == nil {
		return nil, fmt.Errorf("tmdb returned nil series")
	}
	s.applyCachedTMDBImages(ctx, title, "series", tmdbID)
	s.enrichTVContentRating(ctx, title, tmdbID)
	_ = s.cache.set(cacheID, *title)
	return title, nil
}

// enrichTitleFromTMDB replaces TVDB list enrichment when TVDB is unavailable.
// It keeps any provider IDs already supplied by the list so legacy identities
// continue to match while TMDB becomes the canonical title source.
func (s *Service) enrichTitleFromTMDB(ctx context.Context, title *models.Title) bool {
	if title == nil || s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	original := *title
	mediaType := strings.ToLower(strings.TrimSpace(title.MediaType))
	var (
		hydrated *models.Title
		err      error
	)
	if mediaType == "movie" {
		tmdbID := title.TMDBID
		if tmdbID <= 0 && title.TVDBID > 0 {
			tmdbID, _ = s.tmdb.findByTVDBID(ctx, title.TVDBID, "movie")
		}
		if tmdbID <= 0 && strings.TrimSpace(title.IMDBID) != "" {
			if s.idCache != nil {
				tmdbID = s.getTMDBIDForIMDB(ctx, strings.TrimSpace(title.IMDBID))
			} else {
				tmdbID, _ = s.tmdb.findMovieByIMDBID(ctx, title.IMDBID)
			}
		}
		if tmdbID <= 0 {
			tmdbID = s.resolveTMDBMovieByTitleYear(ctx, title.Name, title.Year)
		}
		if tmdbID > 0 {
			hydrated, err = s.tmdb.movieDetails(ctx, tmdbID)
		}
	} else {
		tmdbID := s.resolveTMDBSeriesID(ctx, models.SeriesDetailsQuery{
			Name: title.Name, Year: title.Year, TMDBID: title.TMDBID, TVDBID: title.TVDBID, IMDBID: title.IMDBID,
		})
		if tmdbID > 0 {
			hydrated, err = s.tmdb.seriesDetails(ctx, tmdbID)
		}
	}
	if err != nil || hydrated == nil {
		return false
	}
	if hydrated.TVDBID == 0 {
		hydrated.TVDBID = original.TVDBID
	}
	if strings.TrimSpace(hydrated.IMDBID) == "" {
		hydrated.IMDBID = original.IMDBID
	}
	if hydrated.Popularity == 0 {
		hydrated.Popularity = original.Popularity
	}
	*title = *hydrated
	s.applyCachedTMDBImages(ctx, title, mediaType, title.TMDBID)
	s.enrichTitleCertification(ctx, title)
	return true
}

func (s *Service) tmdbSeriesDetailsFallback(ctx context.Context, req models.SeriesDetailsQuery, cause error) (out *models.SeriesDetails, retErr error) {
	defer func() {
		if out != nil {
			models.StampEpisodeNumbering(out, fmt.Sprintf("tmdb:tv:%d", req.TMDBID))
		}
	}()
	if req.TMDBID <= 0 {
		req.TMDBID = s.resolveTMDBSeriesID(ctx, req)
	}
	if req.TMDBID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, cause
	}
	cacheID := cacheKey("tmdb", "series", "details-fallback", "v4", s.client.language, strconv.FormatInt(req.TMDBID, 10))
	var cached models.SeriesDetails
	if ok, _ := s.cache.get(cacheID, &cached); ok && strings.TrimSpace(cached.Title.Name) != "" {
		normalizeSeriesDetailsReleaseStatus(&cached)
		cacheUpdated, _ := applyDateBasedSeriesClassification(&cached.Title)
		for index := range cached.Seasons {
			if normalizeTMDBGlobalSeasonEpisodeNumbers(&cached.Seasons[index]) {
				cacheUpdated = true
			}
		}
		if models.NormalizeReleaseAbsoluteEpisodeNumbers(&cached) {
			cacheUpdated = true
		}
		if s.backfillSeriesIMDBID(ctx, &cached.Title, req) {
			cacheUpdated = true
		}
		if creditsNeedRefresh(cached.Title.Credits) {
			if credits, creditsErr := s.cachedFetchCredits(ctx, "series", req.TMDBID); creditsErr == nil && creditsImprove(cached.Title.Credits, credits) {
				cached.Title.Credits = credits
				cacheUpdated = true
			} else if creditsErr != nil {
				log.Printf("[metadata] TMDB series fallback credits enrichment failed tmdbId=%d err=%v", req.TMDBID, creditsErr)
			}
		}
		if cached.Title.Certification == "" && s.enrichTVContentRating(ctx, &cached.Title, req.TMDBID) {
			cacheUpdated = true
		}
		if cacheUpdated {
			_ = s.cache.set(cacheID, cached)
		}
		s.hydrateTMDBRatings(ctx, &cached.Title, req.IMDBID, "show")
		return &cached, nil
	}

	// Images, credits and the content rating key off the TMDB ID alone, so
	// they are fetched alongside the series and its seasons.
	var (
		enrichWG            sync.WaitGroup
		images              *tmdbImagesResult
		imageErr            error
		credits             *models.Credits
		creditsErr          error
		contentRatingTitle  models.Title
		contentRatingLoaded bool
	)
	enrichWG.Add(3)
	go func() {
		defer enrichWG.Done()
		images, imageErr = s.cachedFetchImages(ctx, "series", req.TMDBID)
	}()
	go func() {
		defer enrichWG.Done()
		credits, creditsErr = s.cachedFetchCredits(ctx, "series", req.TMDBID)
	}()
	go func() {
		defer enrichWG.Done()
		contentRatingLoaded = s.enrichTVContentRating(ctx, &contentRatingTitle, req.TMDBID)
	}()

	details, err := s.tmdb.seriesDetailsWithSeasons(ctx, req.TMDBID)
	if err != nil {
		return nil, err
	}
	if details == nil {
		return nil, cause
	}
	if details.Title.Year == 0 && req.Year > 0 {
		details.Title.Year = req.Year
	}
	if strings.TrimSpace(details.Title.Name) == "" && strings.TrimSpace(req.Name) != "" {
		details.Title.Name = strings.TrimSpace(req.Name)
	}
	if strings.TrimSpace(details.Title.Name) == "" {
		return nil, cause
	}
	if details.Title.TVDBID > 0 {
		_ = s.cache.set(seriesTVDBResolutionCacheKey(req.TMDBID), details.Title.TVDBID)
	}
	s.backfillSeriesIMDBID(ctx, &details.Title, req)
	enrichWG.Wait()
	if imageErr == nil && images != nil {
		applyTMDBImagesToTitle(&details.Title, images)
	} else if imageErr != nil {
		log.Printf("[metadata] TMDB series fallback image enrichment failed tmdbId=%d err=%v", req.TMDBID, imageErr)
	}
	if creditsErr == nil && credits != nil && len(credits.Cast) > 0 {
		details.Title.Credits = credits
	} else if creditsErr != nil {
		log.Printf("[metadata] TMDB series fallback credits enrichment failed tmdbId=%d err=%v", req.TMDBID, creditsErr)
	}
	if contentRatingLoaded && details.Title.Certification == "" {
		details.Title.Certification = contentRatingTitle.Certification
	}
	if details.Seasons == nil {
		details.Seasons = []models.SeriesSeason{}
	}
	details.ActiveOrdering = "official"
	applyDateBasedSeriesClassification(&details.Title)
	models.NormalizeReleaseAbsoluteEpisodeNumbers(details)
	metadataTracef("[metadata] using TMDB series details fallback tmdbId=%d name=%q seasons=%d cause=%v", req.TMDBID, details.Title.Name, len(details.Seasons), cause)
	s.hydrateTMDBRatings(ctx, &details.Title, req.IMDBID, "show")
	_ = s.cache.set(cacheID, *details)
	return details, nil
}

func (s *Service) SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (out *models.SeriesDetails, retErr error) {
	defer func() {
		if out != nil && out.Numbering == nil {
			models.StampEpisodeNumbering(out, fmt.Sprintf("tvdb:series:%d", out.Title.TVDBID))
		}
	}()
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	req = normalizeSeriesDetailsQueryIDs(req)
	if !s.client.isConfigured() {
		if cachedTVDBID := s.cachedTVDBSeriesID(req); cachedTVDBID > 0 {
			req.TVDBID = cachedTVDBID
		} else {
			return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb api key not configured"))
		}
	}
	metadataTracef("[metadata] series details request titleId=%q name=%q year=%d tvdbId=%d",

		strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, req.TVDBID)

	// Track original TVDB ID to detect fallback (stub → parent series)
	originalTVDBID := req.TVDBID
	if originalTVDBID == 0 {
		originalTVDBID = parseTVDBIDFromTitleID(req.TitleID)
	}

	seriesStart := time.Now()
	tvdbID, err := s.resolveSeriesTVDBID(ctx, req)
	resolveMs := time.Since(seriesStart).Milliseconds()
	if err != nil {

		log.Printf("[metadata] series details resolve error titleId=%q name=%q year=%d err=%v",

			strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, err)
		if fallback, fallbackErr := s.tmdbSeriesDetailsFallback(ctx, req, err); fallbackErr == nil && fallback != nil {
			return fallback, nil
		}
		return nil, err
	}
	if tvdbID <= 0 {

		log.Printf("[metadata] series details resolve missing tvdbId titleId=%q name=%q year=%d",

			strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year)
		if fallback, fallbackErr := s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("unable to resolve tvdb id for series")); fallbackErr == nil && fallback != nil {
			return fallback, nil
		}
		return nil, fmt.Errorf("unable to resolve tvdb id for series")
	}

	cacheID := seriesDetailsCacheKey(s.client.language, tvdbID, req.SeasonType)
	var cached models.SeriesDetails
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached.Seasons) > 0 {
		normalizeSeriesDetailsReleaseStatus(&cached)
		if models.NormalizeReleaseAbsoluteEpisodeNumbers(&cached) {
			_ = s.cache.set(cacheID, cached)
		}
		metadataTracef("[metadata] series details cache hit tvdbId=%d lang=%s seasons=%d hasPoster=%v hasBackdrop=%v",
			tvdbID, s.client.language, len(cached.Seasons), cached.Title.Poster != nil, cached.Title.Backdrop != nil)

		if req.TMDBID > 0 && cached.Title.TMDBID > 0 && cached.Title.TMDBID != req.TMDBID {
			log.Printf("[metadata] cached TVDB series tmdb mismatch tvdbId=%d cachedTmdbId=%d requestedTmdbId=%d; using TMDB fallback",
				tvdbID, cached.Title.TMDBID, req.TMDBID)
			if fallback, fallbackErr := s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb tmdb mismatch")); fallbackErr == nil && fallback != nil {
				return fallback, nil
			}
		}

		// If cached data doesn't have backdrop, enrich with artworks
		if cached.Title.Backdrop == nil && s.client.isConfigured() {
			log.Printf("[metadata] cached series missing backdrop, fetching artworks tvdbId=%d", tvdbID)
			if extended, err := s.cachedSeriesExtended(tvdbID, []string{"artworks"}); err == nil {
				log.Printf("[metadata] received %d artworks for cached series tvdbId=%d", len(extended.Artworks), tvdbID)
				applyTVDBArtworks(&cached.Title, extended.Artworks)
				if cached.Title.Backdrop != nil {
					log.Printf("[metadata] backdrop added to cached series: %s", cached.Title.Backdrop.URL)
					// Update cache with enriched data
					_ = s.cache.set(cacheID, cached)
				}
			} else {
				log.Printf("[metadata] failed to fetch artworks for cached series tvdbId=%d err=%v", tvdbID, err)
			}
		}

		// Fall back to request TMDB ID for enrichment of cached entries that lack one
		cachedTMDBID := cached.Title.TMDBID
		if cachedTMDBID == 0 && req.TMDBID > 0 {
			cachedTMDBID = req.TMDBID
			cached.Title.TMDBID = req.TMDBID
			log.Printf("[metadata] using request TMDB ID for cached series enrichment tvdbId=%d tmdbId=%d", tvdbID, req.TMDBID)
			_ = s.cache.set(cacheID, cached)
		}
		if s.backfillSeriesIMDBID(ctx, &cached.Title, req) {
			_ = s.cache.set(cacheID, cached)
		}

		// Parallel enrichment of cached series data from TMDB
		tmdbOK := cachedTMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured()
		var (
			enrichWg           sync.WaitGroup
			enrichCredits      *models.Credits
			enrichLogo         *models.Image
			enrichGenres       []string
			enrichCertOK       bool
			enrichCert         string
			seasonTranslations map[int64]struct {
				name     string
				overview string
			}
		)

		if creditsNeedRefresh(cached.Title.Credits) && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				log.Printf("[metadata] cached series missing credits, fetching from TMDB tvdbId=%d tmdbId=%d", tvdbID, cachedTMDBID)
				if c, err := s.cachedFetchCredits(ctx, "series", cachedTMDBID); err == nil && creditsImprove(cached.Title.Credits, c) {
					enrichCredits = c
				} else if err != nil {
					log.Printf("[metadata] failed to fetch credits for cached series tmdbId=%d err=%v", cachedTMDBID, err)
				}
			}()
		}

		if logoNeedsIntrinsicDimensions(cached.Title.Logo) && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				if images, err := s.cachedFetchImages(ctx, "series", cachedTMDBID); err == nil && images != nil && images.Logo != nil {
					enrichLogo = images.Logo
				}
			}()
		}

		if len(cached.Title.Genres) == 0 && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				if g, err := s.tmdb.fetchSeriesGenres(ctx, cachedTMDBID); err == nil && len(g) > 0 {
					enrichGenres = g
				}
			}()
		}

		if cached.Title.Certification == "" && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				// enrichTVContentRating writes to a local copy; we capture the result
				titleCopy := cached.Title
				if s.enrichTVContentRating(ctx, &titleCopy, cachedTMDBID) {
					enrichCertOK = true
					enrichCert = titleCopy.Certification
				}
			}()
		}

		genericSeasonIDs := make([]int64, 0)
		if s.client.isConfigured() {
			for _, season := range cached.Seasons {
				trimmedName := strings.TrimSpace(season.Name)
				if season.TVDBID <= 0 || trimmedName == "" {
					continue
				}
				if strings.EqualFold(trimmedName, fmt.Sprintf("Season %d", season.Number)) {
					genericSeasonIDs = append(genericSeasonIDs, season.TVDBID)
				}
			}
		}
		if len(genericSeasonIDs) > 0 {
			enrichWg.Add(1)
			go func(seasonIDs []int64) {
				defer enrichWg.Done()
				results := make(map[int64]struct {
					name     string
					overview string
				})
				var mu sync.Mutex
				var wg sync.WaitGroup
				for _, seasonID := range seasonIDs {
					wg.Add(1)
					go func(seasonID int64) {
						defer wg.Done()
						translation, err := s.cachedSeasonTranslations(seasonID, s.client.language)
						if err != nil || translation == nil {
							return
						}
						name := strings.TrimSpace(translation.Name)
						overview := strings.TrimSpace(translation.Overview)
						if name == "" && overview == "" {
							return
						}
						mu.Lock()
						results[seasonID] = struct {
							name     string
							overview string
						}{
							name:     name,
							overview: overview,
						}
						mu.Unlock()
					}(seasonID)
				}
				wg.Wait()
				seasonTranslations = results
			}(genericSeasonIDs)
		}

		enrichWg.Wait()

		// Apply results and do a single cache write
		cacheUpdated := false
		if enrichCredits != nil {
			cached.Title.Credits = enrichCredits
			log.Printf("[metadata] credits added to cached series: %d cast members", len(enrichCredits.Cast))
			cacheUpdated = true
		}
		if enrichLogo != nil {
			cached.Title.Logo = enrichLogo
			log.Printf("[metadata] logo added to cached series tmdbId=%d", cachedTMDBID)
			cacheUpdated = true
		}
		if enrichGenres != nil {
			cached.Title.Genres = enrichGenres
			log.Printf("[metadata] genres added to cached series tmdbId=%d", cachedTMDBID)
			cacheUpdated = true
		}
		if enrichCertOK {
			cached.Title.Certification = enrichCert
			log.Printf("[metadata] content rating added to cached series tmdbId=%d rating=%s", cachedTMDBID, enrichCert)
			cacheUpdated = true
		}
		if len(seasonTranslations) > 0 {
			for i := range cached.Seasons {
				season := &cached.Seasons[i]
				if season.TVDBID <= 0 {
					continue
				}
				trans, ok := seasonTranslations[season.TVDBID]
				if !ok {
					continue
				}
				if trans.name != "" && !strings.EqualFold(strings.TrimSpace(trans.name), strings.TrimSpace(season.Name)) {
					season.Name = trans.name
					log.Printf("[metadata] upgraded cached season name tvdbId=%d season=%d lang=%s name=%q", tvdbID, season.Number, s.client.language, trans.name)
					cacheUpdated = true
				}
				if trans.overview != "" && strings.TrimSpace(trans.overview) != strings.TrimSpace(season.Overview) {
					season.Overview = trans.overview
					cacheUpdated = true
				}
			}
		}

		// Date-based release detection depends on genres, so run after parallel block.
		if changed, genre := applyDateBasedSeriesClassification(&cached.Title); changed {
			log.Printf("[metadata] cached series release classification updated tvdbId=%d reason=%q", tvdbID, genre)
			cacheUpdated = true
		}

		if cacheUpdated {
			_ = s.cache.set(cacheID, cached)
		}

		if cached.Title.IMDBID != "" && s.mdblist != nil && s.mdblist.IsEnabled() {
			if ratings, err := s.getMDBListDisplayRatings(ctx, cached.Title.IMDBID, "show", 3*time.Second); err != nil {
				log.Printf("[metadata] failed to hydrate cached series ratings imdbId=%s: %v", cached.Title.IMDBID, err)
			} else {
				cached.Title.Ratings = ratings
			}
		}

		// In demo mode, clamp to season 1 only (skip season 0/specials if present)
		if s.demo && len(cached.Seasons) > 0 {
			var season1 *models.SeriesSeason
			for i := range cached.Seasons {
				if cached.Seasons[i].Number == 1 {
					season1 = &cached.Seasons[i]
					break
				}
			}
			if season1 != nil {
				log.Printf("[metadata] demo mode: clamping cached to season 1 only (had %d seasons) tvdbId=%d", len(cached.Seasons), tvdbID)
				cached.Seasons = []models.SeriesSeason{*season1}
			} else if len(cached.Seasons) > 1 {
				log.Printf("[metadata] demo mode: no season 1 in cache, using first season tvdbId=%d", tvdbID)
				cached.Seasons = cached.Seasons[:1]
			}
		}

		return &cached, nil
	}
	if !s.client.isConfigured() {
		return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb api key not configured"))
	}

	log.Printf("[metadata] series details fetch tvdbId=%d", tvdbID)

	// The extended payload (episodes, seasons, artworks) only needs the TVDB ID,
	// so fetch it alongside the base record. It is discarded if the base fetch
	// falls back to a parent series ID below.
	type seriesExtendedResult struct {
		data tvdbSeriesExtendedData
		err  error
	}
	speculativeTVDBID := tvdbID
	speculativeExtended := make(chan seriesExtendedResult, 1)
	go func() {
		data, err := s.cachedSeriesExtended(speculativeTVDBID, []string{"episodes", "seasons", "artworks"})
		speculativeExtended <- seriesExtendedResult{data: data, err: err}
	}()

	base, err := s.getTVDBSeriesDetails(tvdbID)
	baseMs := time.Since(seriesStart).Milliseconds()
	if err != nil {
		log.Printf("[metadata] series details tvdb fetch error tvdbId=%d err=%v", tvdbID, err)

		// If this is a 404 (stub entry), try fallback to a parent series
		if strings.Contains(err.Error(), "404 Not Found") {
			if altID := s.tryFallbackSeriesTVDBID(ctx, req, tvdbID); altID > 0 {
				tvdbID = altID
				cacheID = seriesDetailsCacheKey(s.client.language, tvdbID, req.SeasonType)
				base, err = s.getTVDBSeriesDetails(tvdbID)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("failed to fetch series details: %w", err)
		}
	}

	var extended tvdbSeriesExtendedData
	if tvdbID == speculativeTVDBID {
		result := <-speculativeExtended
		extended, err = result.data, result.err
	} else {
		extended, err = s.cachedSeriesExtended(tvdbID, []string{"episodes", "seasons", "artworks"})
	}
	extendedMs := time.Since(seriesStart).Milliseconds()
	if err != nil {

		log.Printf("[metadata] series details extended fetch error tvdbId=%d err=%v", tvdbID, err)

		return nil, fmt.Errorf("failed to fetch extended series metadata: %w", err)
	}

	// Determine the active episode ordering. availableOrderings is empty when the
	// series has only one ordering. activeSeasonType is the requested ordering
	// when valid, otherwise the auto-detected official/primary ordering.
	availableOrderings := s.filterOrderingsWithEpisodes(tvdbID, availableSeriesOrderings(extended.Seasons))
	primarySeasonTypeForReq := detectPrimarySeasonType(extended.Seasons)
	if primarySeasonTypeForReq == "" {
		primarySeasonTypeForReq = "official"
	}
	activeSeasonType := resolveSeasonType(req.SeasonType, primarySeasonTypeForReq, availableOrderings)
	log.Printf("[metadata] series ordering tvdbId=%d requested=%q active=%q orderings=%d", tvdbID, req.SeasonType, activeSeasonType, len(availableOrderings))

	// Fetch translations and localized episodes in parallel
	type translationResult struct {
		name     string
		overview string
	}
	translationChan := make(chan translationResult, 1)
	localizedEpsChan := make(chan map[int64]tvdbEpisode, 1)
	seasonTransChan := make(chan map[int64]translationResult, 1)

	// Fetch series translations in background
	go func() {
		var result translationResult
		if translation, err := s.cachedSeriesTranslations(tvdbID, s.client.language); err == nil && translation != nil {
			result.name = strings.TrimSpace(translation.Name)
			result.overview = strings.TrimSpace(translation.Overview)
		}
		translationChan <- result
	}()

	// Fetch season translations in background (parallel for primary season type only)
	go func() {
		seasonTrans := make(map[int64]translationResult)
		var mu sync.Mutex
		var wg sync.WaitGroup

		// Only fetch translations for seasons matching the active ordering
		primaryType := activeSeasonType

		for _, season := range extended.Seasons {
			if season.ID <= 0 || season.Number < 0 {
				continue
			}
			// Only fetch translations for seasons matching the primary type
			seasonType := strings.ToLower(strings.TrimSpace(season.Type.Type))
			if seasonType == "" {
				seasonType = strings.ToLower(strings.TrimSpace(season.Type.Name))
			}
			if seasonType != "" && seasonType != primaryType {
				continue
			}
			wg.Add(1)
			go func(seasonID int64) {
				defer wg.Done()
				if translation, err := s.cachedSeasonTranslations(seasonID, s.client.language); err == nil && translation != nil {
					mu.Lock()
					seasonTrans[seasonID] = translationResult{
						name:     strings.TrimSpace(translation.Name),
						overview: strings.TrimSpace(translation.Overview),
					}
					mu.Unlock()
				}
			}(season.ID)
		}
		wg.Wait()
		seasonTransChan <- seasonTrans
	}()

	// Fetch localized episodes in background (numbered under the active ordering)
	go func() {
		englishEpisodes := make(map[int64]tvdbEpisode)
		if localized, err := s.cachedSeriesEpisodesBySeasonType(tvdbID, activeSeasonType, s.client.language); err == nil {
			for _, ep := range localized {
				englishEpisodes[ep.ID] = ep
			}
		}
		localizedEpsChan <- englishEpisodes
	}()

	// Start with defaults from extended data
	translatedName := extended.Name
	translatedOverview := extended.Overview

	// Wait for translation result
	tr := <-translationChan
	translationMs := time.Since(seriesStart).Milliseconds()
	if tr.name != "" || tr.overview != "" {
		if tr.name != "" {
			translatedName = tr.name
			log.Printf("[metadata] using translated series name tvdbId=%d lang=%s name=%q", tvdbID, s.client.language, tr.name)
		}
		if tr.overview != "" {
			translatedOverview = tr.overview
		}
	}

	finalName := strings.TrimSpace(firstNonEmpty(translatedName, base.Name, req.Name))
	finalOverview := strings.TrimSpace(firstNonEmpty(translatedOverview, base.Overview))

	seriesTitle := models.Title{
		ID:        fmt.Sprintf("tvdb:series:%d", tvdbID),
		Name:      finalName,
		Overview:  finalOverview,
		Year:      int(base.Year),
		Language:  s.client.language,
		MediaType: "series",
		TVDBID:    tvdbID,
	}
	applyTVDBSeriesIdentity(&seriesTitle, extended)

	log.Printf("[metadata] series title constructed tvdbId=%d finalName=%q translatedName=%q baseName=%q", tvdbID, finalName, translatedName, base.Name)

	// Extract IMDB ID from remote IDs
	for _, remote := range extended.RemoteIDs {
		id := strings.TrimSpace(remote.ID)
		if id == "" {
			continue
		}
		lower := strings.ToLower(remote.SourceName)
		switch {
		case strings.Contains(lower, "imdb"):
			seriesTitle.IMDBID = id
			log.Printf("[metadata] series imdb id found tvdbId=%d imdbId=%s", tvdbID, id)
		case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
			if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
				seriesTitle.TMDBID = tmdbID
			}
		}
	}
	if req.TMDBID > 0 && seriesTitle.TMDBID > 0 && seriesTitle.TMDBID != req.TMDBID {
		log.Printf("[metadata] TVDB series tmdb mismatch tvdbId=%d resolvedTmdbId=%d requestedTmdbId=%d; using TMDB fallback",
			tvdbID, seriesTitle.TMDBID, req.TMDBID)
		if fallback, fallbackErr := s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb tmdb mismatch")); fallbackErr == nil && fallback != nil {
			return fallback, nil
		}
	}

	if seriesTitle.Year == 0 && int(extended.Year) > 0 {
		seriesTitle.Year = int(extended.Year)
	}

	if extended.Network != "" {
		seriesTitle.Network = extended.Network
	}
	applyAirTimeFromTVDB(&seriesTitle, extended.AirsTime, extended.OriginalNetwork.Name, extended.OriginalNetwork.Country)

	// Preserve provider lifecycle separately from release availability.
	if extended.Status.Name != "" {
		seriesTitle.LifecycleStatus = extended.Status.Name
	}

	// Detect series types that commonly use date-based episode naming.
	seriesType := strings.ToLower(strings.TrimSpace(extended.Type))
	if !hasSeasonEpisodeReleaseException(&seriesTitle) && isDateBasedSeriesClassification(seriesType) {
		seriesTitle.IsDaily = true
		log.Printf("[metadata] series marked for date-based episode matching based on TVDB type tvdbId=%d type=%q", tvdbID, seriesType)
	}

	if img := newTVDBImage(extended.Poster, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	} else if img := newTVDBImage(extended.Image, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	}
	if backdrop := newTVDBImage(extended.Fanart, "backdrop", 0, 0); backdrop != nil {
		seriesTitle.Backdrop = backdrop
	}

	// Apply artworks from extended response (fetched in single combined call)
	if len(extended.Artworks) > 0 {
		log.Printf("[metadata] received %d artworks for tvdbId=%d", len(extended.Artworks), tvdbID)
		applyTVDBArtworks(&seriesTitle, extended.Artworks)
		if seriesTitle.Backdrop != nil {
			log.Printf("[metadata] series backdrop URL: %s", seriesTitle.Backdrop.URL)
		}
	}

	seasonOrder := make([]int, 0)
	seasonMap := make(map[int]*models.SeriesSeason)

	// Filter seasons to the active ordering (official by default, or the
	// requested alternate ordering when one was selected).
	primarySeasonType := activeSeasonType
	log.Printf("[metadata] using season type tvdbId=%d type=%q", tvdbID, primarySeasonType)

	ensureSeason := func(number int) *models.SeriesSeason {
		if number < 0 {
			return nil
		}
		if season, ok := seasonMap[number]; ok {
			return season
		}
		season := &models.SeriesSeason{
			Number:   number,
			Name:     fmt.Sprintf("Season %d", number),
			Episodes: make([]models.SeriesEpisode, 0),
		}
		seasonMap[number] = season
		seasonOrder = append(seasonOrder, number)
		return season
	}

	// Get season translations from parallel fetch
	seasonTranslations := <-seasonTransChan
	seasonTranslationMs := time.Since(seriesStart).Milliseconds()
	log.Printf("[metadata] received season translations tvdbId=%d count=%d", tvdbID, len(seasonTranslations))

	for _, season := range extended.Seasons {
		if season.Number < 0 {
			continue
		}
		// Only process seasons matching the primary season type
		seasonType := strings.ToLower(strings.TrimSpace(season.Type.Type))
		if seasonType == "" {
			seasonType = strings.ToLower(strings.TrimSpace(season.Type.Name))
		}
		if seasonType != "" && seasonType != primarySeasonType {
			continue
		}
		target := ensureSeason(season.Number)
		if target == nil {
			continue
		}
		if season.ID > 0 {
			target.ID = fmt.Sprintf("tvdb:season:%d", season.ID)
			target.TVDBID = season.ID
		}

		// Use translated season name/overview if available
		// If no translation exists for the requested language, keep the default "Season N"
		// to avoid showing non-English names when English is configured
		if trans, ok := seasonTranslations[season.ID]; ok {
			if trans.name != "" {
				target.Name = trans.name
				log.Printf("[metadata] using translated season name tvdbId=%d season=%d lang=%s name=%q", tvdbID, season.Number, s.client.language, trans.name)
			}
			if trans.overview != "" {
				target.Overview = trans.overview
			}
		}
		if season.Type.Name != "" {
			target.Type = season.Type.Name
		} else if season.Type.Type != "" {
			target.Type = season.Type.Type
		}
		target.Image = tvdbSeasonPoster(season.Image, seriesTitle.Poster)
	}

	// Get localized episodes from parallel fetch
	englishEpisodes := <-localizedEpsChan
	localizedEpisodesMs := time.Since(seriesStart).Milliseconds()
	log.Printf("[metadata] received localized episodes tvdbId=%d count=%d", tvdbID, len(englishEpisodes))

	// For the default ordering, extended.Episodes already carries the correct
	// season/episode numbering. For an alternate ordering, source numbering from
	// the active-ordering episode list (englishEpisodes), which was fetched via
	// the season-type-specific TVDB endpoint.
	orderingEpisodes := extended.Episodes
	if activeSeasonType != primarySeasonTypeForReq && len(englishEpisodes) > 0 {
		orderingEpisodes = make([]tvdbEpisode, 0, len(englishEpisodes))
		for _, ep := range englishEpisodes {
			orderingEpisodes = append(orderingEpisodes, ep)
		}
	}

	episodesWithImage := 0
	episodesWithoutImage := 0
	for _, episode := range orderingEpisodes {
		if episode.SeasonNumber < 0 {
			continue
		}
		season := ensureSeason(episode.SeasonNumber)
		if season == nil {
			continue
		}
		var translatedName string
		var translatedOverview string
		if localized, ok := englishEpisodes[episode.ID]; ok {
			if strings.TrimSpace(localized.Name) != "" {
				translatedName = localized.Name
			}
			if strings.TrimSpace(localized.Overview) != "" {
				translatedOverview = localized.Overview
			}
		}
		episodeModel := models.SeriesEpisode{
			ID:                    fmt.Sprintf("tvdb:episode:%d", episode.ID),
			TVDBID:                episode.ID,
			Name:                  strings.TrimSpace(firstNonEmpty(translatedName, episode.Name, episode.Abbreviation)),
			Overview:              strings.TrimSpace(firstNonEmpty(translatedOverview, episode.Overview)),
			SeasonNumber:          episode.SeasonNumber,
			EpisodeNumber:         episode.Number,
			AbsoluteEpisodeNumber: episode.AbsoluteNumber,
			AiredDate:             strings.TrimSpace(episode.Aired),
			Runtime:               episode.Runtime,
		}
		// Debug: log if we get absolute episode numbers
		if episode.AbsoluteNumber > 0 && episode.SeasonNumber > 10 {
			log.Printf("[metadata] Episode S%02dE%02d has absoluteNumber=%d", episode.SeasonNumber, episode.Number, episode.AbsoluteNumber)
		}
		if imgURL := normalizeTVDBImageURL(episode.Image); imgURL != "" {
			episodeModel.Image = &models.Image{URL: imgURL, Type: "still"}
			episodesWithImage++
		} else {
			episodesWithoutImage++
		}
		season.Episodes = append(season.Episodes, episodeModel)
	}

	log.Printf("[metadata] episodes processed tvdbId=%d withImages=%d withoutImages=%d", tvdbID, episodesWithImage, episodesWithoutImage)

	sort.Ints(seasonOrder)
	seasons := make([]models.SeriesSeason, 0, len(seasonOrder))
	for _, number := range seasonOrder {
		season := seasonMap[number]
		if season == nil {
			continue
		}
		if len(season.Episodes) == 0 {
			continue // Don't send empty seasons
		}
		sort.Slice(season.Episodes, func(i, j int) bool {
			left := season.Episodes[i]
			right := season.Episodes[j]
			if left.EpisodeNumber == right.EpisodeNumber {
				return left.TVDBID < right.TVDBID
			}
			return left.EpisodeNumber < right.EpisodeNumber
		})
		season.EpisodeCount = len(season.Episodes)
		seasons = append(seasons, *season)
	}

	details := models.SeriesDetails{
		Title:              seriesTitle,
		Seasons:            seasons,
		AvailableOrderings: availableOrderings,
		ActiveOrdering:     activeSeasonType,
	}
	models.NormalizeReleaseAbsoluteEpisodeNumbers(&details)
	seriesTitle.Status = models.SeriesReleaseStatusFromSeasons(details.Seasons)
	if premiere := models.SeriesPremiereDate(details.Seasons); premiere != "" {
		seriesTitle.ReleaseDate = premiere
	}
	details.Title = seriesTitle

	// In demo mode, clamp to season 1 only (skip season 0/specials if present)
	if s.demo && len(details.Seasons) > 0 {
		var season1 *models.SeriesSeason
		for i := range details.Seasons {
			if details.Seasons[i].Number == 1 {
				season1 = &details.Seasons[i]
				break
			}
		}
		if season1 != nil {
			log.Printf("[metadata] demo mode: clamping to season 1 only (had %d seasons) tvdbId=%d", len(details.Seasons), tvdbID)
			details.Seasons = []models.SeriesSeason{*season1}
		} else if len(details.Seasons) > 1 {
			// No season 1 found, just take first season
			log.Printf("[metadata] demo mode: no season 1 found, using first season tvdbId=%d", tvdbID)
			details.Seasons = details.Seasons[:1]
		}
	}

	log.Printf("[metadata] series details artwork summary tvdbId=%d seasons=%d episodesWithImages=%d episodesWithoutImages=%d", tvdbID, len(seasons), episodesWithImage, episodesWithoutImage)

	// Fall back to request's TMDB ID when TVDB remote IDs didn't include one.
	// This matches the movie enrichment pattern where req.TMDBID is used as fallback.
	tmdbIDForEnrichment := seriesTitle.TMDBID
	if tmdbIDForEnrichment == 0 && req.TMDBID > 0 {
		tmdbIDForEnrichment = req.TMDBID
		seriesTitle.TMDBID = req.TMDBID
		log.Printf("[metadata] using request TMDB ID for series enrichment tvdbId=%d tmdbId=%d", tvdbID, req.TMDBID)
		details.Title = seriesTitle
	}
	s.backfillSeriesIMDBID(ctx, &seriesTitle, req)
	details.Title = seriesTitle

	// Episode metadata, ratings, credits, images, genres and content rating are
	// independent upstream calls: fetch them together, then apply the results
	// in their original order. Only the episode enrichment touches details
	// until the wait below.
	tailStart := time.Now()
	tmdbEnrichment := tmdbIDForEnrichment > 0 && s.tmdb != nil && s.tmdb.isConfigured()
	ratingsIMDBID := seriesTitle.IMDBID
	var (
		tailWG                              sync.WaitGroup
		episodesChanged, episodesComplete   bool
		seriesRatings                       []models.Rating
		seriesRatingsErr                    error
		seriesCredits                       *models.Credits
		seriesCreditsErr                    error
		seriesImages                        *tmdbImagesResult
		seriesImagesErr                     error
		seriesGenres                        []string
		seriesGenresErr                     error
		contentRatingTitle                  = models.Title{Certification: seriesTitle.Certification}
		contentRatingChanged                bool
		episodesMs, ratingsMs, creditsMs    int64
		imagesMs, genresMs, contentRatingMs int64
	)
	timed := func(elapsed *int64, fn func()) {
		tailWG.Add(1)
		go func() {
			defer tailWG.Done()
			start := time.Now()
			fn()
			*elapsed = time.Since(start).Milliseconds()
		}()
	}
	if tmdbIDForEnrichment > 0 {
		timed(&episodesMs, func() {
			episodesChanged, episodesComplete = s.enrichTMDBEpisodeMetadata(ctx, &details, tmdbIDForEnrichment)
		})
	}
	// Fetch ratings from MDBList if enabled and IMDB ID is available.
	// Prefer the disk-persisted ratings cache; only fall back to the API when needed.
	if ratingsIMDBID != "" && s.mdblist != nil && s.mdblist.IsEnabled() {
		timed(&ratingsMs, func() {
			seriesRatings, seriesRatingsErr = s.getMDBListDisplayRatings(ctx, ratingsIMDBID, "show", 3*time.Second)
		})
	}
	if tmdbEnrichment {
		timed(&creditsMs, func() {
			seriesCredits, seriesCreditsErr = s.cachedFetchCredits(ctx, "series", tmdbIDForEnrichment)
		})
		timed(&imagesMs, func() {
			seriesImages, seriesImagesErr = s.cachedFetchImages(ctx, "series", tmdbIDForEnrichment)
		})
		timed(&genresMs, func() {
			seriesGenres, seriesGenresErr = s.tmdb.fetchSeriesGenres(ctx, tmdbIDForEnrichment)
		})
		timed(&contentRatingMs, func() {
			contentRatingChanged = s.enrichTVContentRating(ctx, &contentRatingTitle, tmdbIDForEnrichment)
		})
	}
	tailWG.Wait()
	if total := time.Since(seriesStart); total > time.Second {
		// Phase marks are cumulative ms since the miss path began; the tail's
		// concurrent fetches are individual durations.
		log.Printf("[metadata] slow series details tvdbId=%d tmdbId=%d total=%dms resolve@%d base@%d extended@%d translation@%d seasonTranslations@%d localizedEpisodes@%d tailStart@%d | tail: episodes=%dms ratings=%dms credits=%dms images=%dms genres=%dms contentRating=%dms",
			tvdbID, tmdbIDForEnrichment, total.Milliseconds(), resolveMs, baseMs, extendedMs, translationMs, seasonTranslationMs, localizedEpisodesMs,
			tailStart.Sub(seriesStart).Milliseconds(), episodesMs, ratingsMs, creditsMs, imagesMs, genresMs, contentRatingMs)
	}

	if tmdbIDForEnrichment > 0 {
		if episodesChanged {
			log.Printf("[metadata] applied TMDB episode metadata tvdbId=%d tmdbId=%d", tvdbID, tmdbIDForEnrichment)
			details.EpisodeTMDBEnriched = episodesComplete
		} else if episodesComplete {
			details.EpisodeTMDBEnriched = true
		}
	}

	if seriesRatingsErr == nil && len(seriesRatings) > 0 {
		seriesTitle.Ratings = seriesRatings
		details.Title = seriesTitle // Update the details with ratings
		metadataTracef("[metadata] fetched %d ratings for series imdbId=%s", len(seriesRatings), seriesTitle.IMDBID)
	} else if seriesRatingsErr != nil {
		log.Printf("[metadata] failed to fetch ratings for series imdbId=%s: %v", seriesTitle.IMDBID, seriesRatingsErr)
	}

	// Cast credits from TMDB
	if tmdbEnrichment {
		if seriesCreditsErr == nil && seriesCredits != nil && len(seriesCredits.Cast) > 0 {
			seriesTitle.Credits = seriesCredits
			details.Title = seriesTitle // Update the details with credits
			metadataTracef("[metadata] fetched %d cast members for series tmdbId=%d", len(seriesCredits.Cast), tmdbIDForEnrichment)
		} else if seriesCreditsErr != nil {
			log.Printf("[metadata] failed to fetch credits for series tmdbId=%d: %v", tmdbIDForEnrichment, seriesCreditsErr)
		}
	}

	// Logo and clean artwork variants from TMDB
	if tmdbEnrichment {
		if images := seriesImages; seriesImagesErr == nil && images != nil {
			if images.Logo != nil {
				seriesTitle.Logo = images.Logo
				metadataTracef("[metadata] fetched logo for series tmdbId=%d", seriesTitle.TMDBID)
			}
			if images.TextPoster != nil {
				seriesTitle.TextPoster = images.TextPoster
			}
			if images.TextlessPoster != nil {
				if seriesTitle.TextPoster == nil {
					seriesTitle.TextPoster = seriesTitle.Poster // Fallback: preserve original
				}
				seriesTitle.Poster = images.TextlessPoster
				metadataTracef("[metadata] textless poster applied to series tmdbId=%d", seriesTitle.TMDBID)
			}
			seriesTitle.Posters = mergeRankedPosters(seriesTitle.Posters, images.Posters, seriesTitle.Poster)
			if images.TextBackdrop != nil {
				seriesTitle.TextBackdrop = images.TextBackdrop
			}
			if images.TextlessBackdrop != nil {
				if seriesTitle.TextBackdrop == nil {
					seriesTitle.TextBackdrop = seriesTitle.Backdrop // Fallback: preserve original
				}
				seriesTitle.Backdrop = images.TextlessBackdrop
				metadataTracef("[metadata] textless backdrop applied to series tmdbId=%d", seriesTitle.TMDBID)
			}
			seriesTitle.Backdrops = mergeRankedBackdrops(seriesTitle.Backdrops, images.Backdrops, seriesTitle.Backdrop, seriesTitle.TextBackdrop)
			details.Title = seriesTitle // Update the details with images
		} else if seriesImagesErr != nil {
			log.Printf("[metadata] failed to fetch images for series tmdbId=%d: %v", seriesTitle.TMDBID, seriesImagesErr)
		}
	}

	// Genres from TMDB
	if tmdbEnrichment {
		if seriesGenresErr == nil && len(seriesGenres) > 0 {
			seriesTitle.Genres = mergeMetadataGenres(seriesTitle.Genres, seriesGenres)
			log.Printf("[metadata] fetched %d genres for series tmdbId=%d", len(seriesGenres), tmdbIDForEnrichment)

			// Also check for genres that commonly use date-based episode naming.
			if changed, genre := applyDateBasedSeriesClassification(&seriesTitle); changed {
				log.Printf("[metadata] series release classification updated from TMDB genres tvdbId=%d reason=%q", tvdbID, genre)
			}
			details.Title = seriesTitle
		} else if seriesGenresErr != nil {
			log.Printf("[metadata] failed to fetch genres for series tmdbId=%d: %v", tmdbIDForEnrichment, seriesGenresErr)
		}
	}

	// TV content rating from TMDB
	if tmdbEnrichment && contentRatingChanged {
		seriesTitle.Certification = contentRatingTitle.Certification
		log.Printf("[metadata] fetched content rating for series tmdbId=%d rating=%s", tmdbIDForEnrichment, seriesTitle.Certification)
		details.Title = seriesTitle
	}

	populateAiredDateTimeUTC(&details)
	seriesTitle.Status = models.SeriesReleaseStatusFromSeasons(details.Seasons)
	if premiere := models.SeriesPremiereDate(details.Seasons); premiere != "" {
		seriesTitle.ReleaseDate = premiere
	}
	if changed, genre := applyDateBasedSeriesClassification(&seriesTitle); changed {
		log.Printf("[metadata] series release classification updated from final genres tvdbId=%d reason=%q", tvdbID, genre)
	}
	details.Title = seriesTitle

	// If we fell back to a parent series (e.g. "Company Retreat" → "Jury Duty"),
	// find which season matches the original name and set it as preferred.
	if originalTVDBID > 0 && tvdbID != originalTVDBID && strings.TrimSpace(req.Name) != "" {
		lowerOriginal := strings.ToLower(strings.TrimSpace(req.Name))
		for _, season := range details.Seasons {
			if season.Name != "" && (strings.Contains(strings.ToLower(season.Name), lowerOriginal) ||
				strings.Contains(lowerOriginal, strings.ToLower(season.Name))) {
				num := season.Number
				details.PreferredSeason = &num
				log.Printf("[metadata] series details fallback: preferred season %d (%q) matches original name %q", num, season.Name, req.Name)
				break
			}
		}
	}

	_ = s.cache.set(cacheID, details)

	metadataTracef("[metadata] series details complete tvdbId=%d seasons=%d", tvdbID, len(seasons))

	return &details, nil
}

func (s *Service) enrichCachedTMDBEpisodeMetadata(ctx context.Context, details *models.SeriesDetails, requestedTMDBID int64) bool {
	if details == nil || details.EpisodeTMDBEnriched || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	tmdbID := details.Title.TMDBID
	if tmdbID <= 0 {
		tmdbID = requestedTMDBID
	}
	if tmdbID <= 0 {
		return false
	}
	changed, complete := s.enrichTMDBEpisodeMetadata(ctx, details, tmdbID)
	if complete {
		details.EpisodeTMDBEnriched = true
	}
	return changed || complete
}

type cachedTMDBSeasonDetails struct {
	Season   models.SeriesSeason `json:"season"`
	NotFound bool                `json:"notFound,omitempty"`
}

func (s *Service) cachedTMDBSeason(ctx context.Context, tmdbID int64, summary tmdbSeasonSummary) (models.SeriesSeason, bool, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return models.SeriesSeason{}, false, errors.New("tmdb api key not configured")
	}
	if s.cache == nil {
		season, err := s.tmdb.seriesSeasonDetails(ctx, tmdbID, summary)
		if isTMDBNotFound(err) {
			return models.SeriesSeason{}, false, nil
		}
		return season, err == nil, err
	}
	key := cacheKey("tmdb", "tv-season", "v1", s.tmdb.language, strconv.FormatInt(tmdbID, 10), strconv.Itoa(summary.Number))
	var cached cachedTMDBSeasonDetails
	if ok, _ := s.cache.get(key, &cached); ok {
		return cached.Season, !cached.NotFound, nil
	}

	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached cachedTMDBSeasonDetails
		if ok, _ := s.cache.get(key, &cached); ok {
			return cached, nil
		}
		season, err := s.tmdb.seriesSeasonDetails(ctx, tmdbID, summary)
		if err != nil {
			if isTMDBNotFound(err) {
				result := cachedTMDBSeasonDetails{NotFound: true}
				_ = s.cache.set(key, result)
				return result, nil
			}
			return cachedTMDBSeasonDetails{}, err
		}
		result := cachedTMDBSeasonDetails{Season: season}
		_ = s.cache.set(key, result)
		return result, nil
	})
	if err != nil {
		return models.SeriesSeason{}, false, err
	}
	result, _ := value.(cachedTMDBSeasonDetails)
	return result.Season, !result.NotFound, nil
}

func (s *Service) enrichTMDBEpisodeMetadata(ctx context.Context, details *models.SeriesDetails, tmdbID int64) (changed bool, complete bool) {
	if details == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() || len(details.Seasons) == 0 {
		return false, false
	}

	type seasonEpisodeResult struct {
		seasonNumber int
		episodes     []models.SeriesEpisode
		poster       *models.Image
		err          error
	}

	seasonCount := 0
	results := make(chan seasonEpisodeResult, len(details.Seasons))
	sem := make(chan struct{}, 5)
	var wg sync.WaitGroup

	for _, season := range details.Seasons {
		if season.Number < 0 || len(season.Episodes) == 0 {
			continue
		}
		seasonNumber := season.Number
		seasonName := season.Name
		episodeCount := season.EpisodeCount
		seasonCount++
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			tmdbSeason, found, err := s.cachedTMDBSeason(ctx, tmdbID, tmdbSeasonSummary{
				Number:       seasonNumber,
				Name:         seasonName,
				EpisodeCount: episodeCount,
			})
			if err != nil {
				results <- seasonEpisodeResult{seasonNumber: seasonNumber, err: err}
				return
			}
			if !found {
				results <- seasonEpisodeResult{seasonNumber: seasonNumber}
				return
			}

			episodes := make([]models.SeriesEpisode, 0, len(tmdbSeason.Episodes))
			for _, episode := range tmdbSeason.Episodes {
				if episode.EpisodeNumber <= 0 {
					continue
				}
				episodes = append(episodes, episode)
			}
			results <- seasonEpisodeResult{seasonNumber: seasonNumber, episodes: episodes, poster: tmdbSeason.Image}
		}()
	}

	if seasonCount == 0 {
		return false, false
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var tmdbEpisodes []models.SeriesEpisode
	failedSeasons := 0
	changeCount := 0
	for result := range results {
		if result.err != nil {
			failedSeasons++
			log.Printf("[metadata] TMDB episode metadata fetch failed tmdbId=%d season=%d err=%v", tmdbID, result.seasonNumber, result.err)
			continue
		}
		if len(result.episodes) > 0 {
			tmdbEpisodes = append(tmdbEpisodes, result.episodes...)
		}
		if applyTMDBSeasonPoster(details, result.seasonNumber, result.poster) {
			changeCount++
		}
	}
	if len(tmdbEpisodes) == 0 {
		return changeCount > 0, failedSeasons == 0
	}

	// TMDB episodes claimed by an exact season/episode match can't also be
	// attached to another episode through a looser fallback (air date, title):
	// a TVDB-only special airing alongside a regular episode would otherwise
	// share its TMDB ID, and watch-history imports keyed by that ID then land
	// on the special instead of the real episode.
	claimed := make(map[int64]bool)
	for i := range details.Seasons {
		for _, episode := range details.Seasons[i].Episodes {
			for _, candidate := range tmdbEpisodes {
				if candidate.TMDBID > 0 && candidate.SeasonNumber == episode.SeasonNumber && candidate.EpisodeNumber == episode.EpisodeNumber {
					claimed[candidate.TMDBID] = true
				}
			}
		}
	}
	for i := range details.Seasons {
		for j := range details.Seasons[i].Episodes {
			episode := &details.Seasons[i].Episodes[j]
			tmdbEpisode := matchTMDBEpisodeMetadata(*episode, tmdbEpisodes, claimed)
			if tmdbEpisode == nil {
				continue
			}
			if tmdbEpisode.TMDBID > 0 && episode.TMDBID != tmdbEpisode.TMDBID {
				episode.TMDBID = tmdbEpisode.TMDBID
				changeCount++
			}
			if episode.TMDBSeasonNumber != tmdbEpisode.SeasonNumber || episode.TMDBEpisodeNumber != tmdbEpisode.EpisodeNumber {
				episode.TMDBSeasonNumber = tmdbEpisode.SeasonNumber
				episode.TMDBEpisodeNumber = tmdbEpisode.EpisodeNumber
				changeCount++
			}
			if tmdbEpisode.Image != nil && strings.TrimSpace(tmdbEpisode.Image.URL) != "" &&
				(episode.Image == nil || episode.Image.URL != tmdbEpisode.Image.URL) {
				image := *tmdbEpisode.Image
				episode.Image = &image
				changeCount++
			}
		}
	}

	if changeCount > 0 {
		log.Printf("[metadata] enriched TMDB episode metadata tmdbId=%d changed=%d", tmdbID, changeCount)
	}
	return changeCount > 0, failedSeasons == 0
}

func matchTMDBEpisodeMetadata(episode models.SeriesEpisode, candidates []models.SeriesEpisode, claimed map[int64]bool) *models.SeriesEpisode {
	var absolute, airedDate, title *models.SeriesEpisode
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.SeasonNumber == episode.SeasonNumber && candidate.EpisodeNumber == episode.EpisodeNumber {
			return candidate
		}
		// Fallbacks never cross between specials and regular seasons, and never
		// reuse a TMDB episode another episode matched exactly.
		if (candidate.SeasonNumber == 0) != (episode.SeasonNumber == 0) || claimed[candidate.TMDBID] {
			continue
		}
		if absolute == nil && episode.AbsoluteEpisodeNumber > 0 && candidate.EpisodeNumber == episode.AbsoluteEpisodeNumber {
			absolute = candidate
		}
		if airedDate == nil && strings.TrimSpace(episode.AiredDate) != "" && candidate.AiredDate == episode.AiredDate {
			airedDate = candidate
		}
		if title == nil && strings.TrimSpace(episode.Name) != "" && strings.EqualFold(strings.TrimSpace(candidate.Name), strings.TrimSpace(episode.Name)) {
			title = candidate
		}
	}
	if absolute != nil {
		return absolute
	}
	if airedDate != nil {
		return airedDate
	}
	return title
}

// populateAiredDateTimeUTC sets AiredDateTimeUTC on every episode using the
// series' air time and timezone so the frontend can do precise UTC comparisons.
func populateAiredDateTimeUTC(details *models.SeriesDetails) {
	airsTime := details.Title.AirsTime
	airsTimezone := details.Title.AirsTimezone
	for i := range details.Seasons {
		for j := range details.Seasons[i].Episodes {
			ep := &details.Seasons[i].Episodes[j]
			if ep.AiredDate == "" {
				continue
			}
			utc := calendar.ParseAirDateTime(ep.AiredDate, airsTime, airsTimezone)
			if !utc.IsZero() {
				ep.AiredDateTimeUTC = utc.Format(time.RFC3339)
			}
		}
	}
}

// SeriesDetailsLite is a lightweight variant of SeriesDetails optimised for
// continue-watching and other contexts that only need poster, backdrop, overview,
// IDs, year and a basic episode list (season/episode numbers + air dates).
// It skips: getTVDBSeriesDetails, season translations, localized episode names,
// MDBList ratings, and non-artwork TMDB enrichment (credits, genres, content rating).
// It uses a dedicated lite cache key so it can't overwrite the richer full-details cache.
func (s *Service) SeriesDetailsLite(ctx context.Context, req models.SeriesDetailsQuery) (out *models.SeriesDetails, retErr error) {
	defer func() {
		if out != nil && out.Numbering == nil {
			models.StampEpisodeNumbering(out, fmt.Sprintf("tvdb:series:%d", out.Title.TVDBID))
		}
	}()
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	req = normalizeSeriesDetailsQueryIDs(req)
	if !s.client.isConfigured() {
		if cachedTVDBID := s.cachedTVDBSeriesID(req); cachedTVDBID > 0 {
			req.TVDBID = cachedTVDBID
		} else {
			return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb api key not configured"))
		}
	}
	metadataTracef("[metadata] series details lite request titleId=%q name=%q year=%d tvdbId=%d",
		strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, req.TVDBID)

	tvdbID, err := s.resolveSeriesTVDBID(ctx, req)
	if err != nil {
		return s.tmdbSeriesDetailsFallback(ctx, req, err)
	}
	if tvdbID <= 0 {
		return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("unable to resolve tvdb id for series"))
	}

	fullCacheID := seriesDetailsCacheKey(s.client.language, tvdbID, req.SeasonType)
	var fullCached models.SeriesDetails
	if ok, _ := s.cache.get(fullCacheID, &fullCached); ok && len(fullCached.Seasons) > 0 {
		cacheChanged := models.NormalizeReleaseAbsoluteEpisodeNumbers(&fullCached)
		if hasSeasonEpisodeReleaseException(&fullCached.Title) && fullCached.Title.IsDaily {
			fullCached.Title.IsDaily = false
			cacheChanged = true
		}
		log.Printf("[metadata] series details lite full-cache hit tvdbId=%d seasons=%d", tvdbID, len(fullCached.Seasons))
		if s.seriesProviderMismatch(ctx, fullCached.Title, tvdbID, req.TMDBID) {
			log.Printf("[metadata] lite full-cache tmdb mismatch tvdbId=%d cachedTmdbId=%d requestedTmdbId=%d; using TMDB fallback",
				tvdbID, fullCached.Title.TMDBID, req.TMDBID)
			return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb tmdb mismatch"))
		}
		if s.backfillSeriesIMDBID(ctx, &fullCached.Title, req) {
			cacheChanged = true
		}
		if !fullCached.EpisodeTMDBEnriched && s.enrichCachedTMDBEpisodeMetadata(ctx, &fullCached, req.TMDBID) {
			cacheChanged = true
		}
		logoTMDBID := fullCached.Title.TMDBID
		if logoTMDBID == 0 {
			logoTMDBID = req.TMDBID
		}
		if logoNeedsIntrinsicDimensions(fullCached.Title.Logo) && logoTMDBID > 0 {
			if images, imageErr := s.cachedFetchImages(ctx, "series", logoTMDBID); imageErr == nil && images != nil && images.Logo != nil {
				fullCached.Title.Logo = images.Logo
				cacheChanged = true
			}
		}
		if cacheChanged {
			_ = s.cache.set(fullCacheID, fullCached)
		}
		return &fullCached, nil
	}

	cacheID := seriesDetailsLiteCacheKey(s.client.language, tvdbID, req.SeasonType)
	var cached models.SeriesDetails
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached.Seasons) > 0 {
		normalizeSeriesDetailsReleaseStatus(&cached)
		cacheChanged := models.NormalizeReleaseAbsoluteEpisodeNumbers(&cached)
		if hasSeasonEpisodeReleaseException(&cached.Title) && cached.Title.IsDaily {
			cached.Title.IsDaily = false
			cacheChanged = true
		}
		log.Printf("[metadata] series details lite cache hit tvdbId=%d seasons=%d", tvdbID, len(cached.Seasons))
		if s.seriesProviderMismatch(ctx, cached.Title, tvdbID, req.TMDBID) {
			log.Printf("[metadata] lite cache tmdb mismatch tvdbId=%d cachedTmdbId=%d requestedTmdbId=%d; using TMDB fallback",
				tvdbID, cached.Title.TMDBID, req.TMDBID)
			return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb tmdb mismatch"))
		}
		if s.backfillSeriesIMDBID(ctx, &cached.Title, req) {
			cacheChanged = true
		}
		if !cached.EpisodeTMDBEnriched && s.enrichCachedTMDBEpisodeMetadata(ctx, &cached, req.TMDBID) {
			cacheChanged = true
		}
		logoTMDBID := cached.Title.TMDBID
		if logoTMDBID == 0 {
			logoTMDBID = req.TMDBID
		}
		if logoNeedsIntrinsicDimensions(cached.Title.Logo) && logoTMDBID > 0 {
			if images, imageErr := s.cachedFetchImages(ctx, "series", logoTMDBID); imageErr == nil && images != nil && images.Logo != nil {
				cached.Title.Logo = images.Logo
				cacheChanged = true
			}
		}
		if cacheChanged {
			_ = s.cache.set(cacheID, cached)
		}
		return &cached, nil
	}
	if !s.client.isConfigured() {
		return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb api key not configured"))
	}

	log.Printf("[metadata] series details lite fetch tvdbId=%d", tvdbID)

	// Fetch extended data, translations, and localized episodes in parallel — 3 HTTP calls
	type transResult struct {
		name     string
		overview string
	}

	extChan := make(chan struct {
		data tvdbSeriesExtendedData
		err  error
	}, 1)
	transChan := make(chan transResult, 1)
	localizedEpsChan := make(chan map[int64]tvdbEpisode, 1)

	go func() {
		ext, err := s.cachedSeriesExtended(tvdbID, []string{"episodes", "seasons", "artworks"})
		extChan <- struct {
			data tvdbSeriesExtendedData
			err  error
		}{ext, err}
	}()

	go func() {
		var result transResult
		if tr, err := s.cachedSeriesTranslations(tvdbID, s.client.language); err == nil && tr != nil {
			result.name = strings.TrimSpace(tr.Name)
			result.overview = strings.TrimSpace(tr.Overview)
		}
		transChan <- result
	}()

	extResult := <-extChan
	if extResult.err != nil {
		// If 404 (stub entry), try fallback to a parent series and re-fetch
		if strings.Contains(extResult.err.Error(), "404 Not Found") {
			if altID := s.tryFallbackSeriesTVDBID(ctx, req, tvdbID); altID > 0 {
				tvdbID = altID
				cacheID = seriesDetailsLiteCacheKey(s.client.language, tvdbID, req.SeasonType)
				// Drain the translation channel from the failed ID
				<-transChan
				// Re-fetch with the correct ID
				ext, err := s.cachedSeriesExtended(tvdbID, []string{"episodes", "seasons", "artworks"})
				if err != nil {
					return nil, fmt.Errorf("failed to fetch extended series metadata (fallback): %w", err)
				}
				extResult = struct {
					data tvdbSeriesExtendedData
					err  error
				}{ext, nil}
				// Re-fetch translations for the correct ID
				transChan = make(chan transResult, 1)
				go func() {
					var result transResult
					if tr, err := s.cachedSeriesTranslations(tvdbID, s.client.language); err == nil && tr != nil {
						result.name = strings.TrimSpace(tr.Name)
						result.overview = strings.TrimSpace(tr.Overview)
					}
					transChan <- result
				}()
			}
		}
		if extResult.err != nil {
			return nil, fmt.Errorf("failed to fetch extended series metadata: %w", extResult.err)
		}
	}
	extended := extResult.data

	// Determine the active episode ordering (see SeriesDetails for details).
	availableOrderings := s.filterOrderingsWithEpisodes(tvdbID, availableSeriesOrderings(extended.Seasons))
	primarySeasonTypeForReq := detectPrimarySeasonType(extended.Seasons)
	if primarySeasonTypeForReq == "" {
		primarySeasonTypeForReq = "official"
	}
	activeSeasonType := resolveSeasonType(req.SeasonType, primarySeasonTypeForReq, availableOrderings)

	// Now that we have extended data, fetch localized episodes in background
	go func() {
		localizedEps := make(map[int64]tvdbEpisode)
		if localized, err := s.cachedSeriesEpisodesBySeasonType(tvdbID, activeSeasonType, s.client.language); err == nil {
			for _, ep := range localized {
				localizedEps[ep.ID] = ep
			}
		}
		localizedEpsChan <- localizedEps
	}()

	tr := <-transChan

	// Build title from extended data + translation
	translatedName := extended.Name
	translatedOverview := extended.Overview
	if tr.name != "" {
		translatedName = tr.name
	}
	if tr.overview != "" {
		translatedOverview = tr.overview
	}

	seriesTitle := models.Title{
		ID:        fmt.Sprintf("tvdb:series:%d", tvdbID),
		Name:      strings.TrimSpace(firstNonEmpty(translatedName, extended.Name, req.Name)),
		Overview:  strings.TrimSpace(firstNonEmpty(translatedOverview, extended.Overview)),
		Year:      int(extended.Year),
		Language:  s.client.language,
		MediaType: "series",
		TVDBID:    tvdbID,
	}
	applyTVDBSeriesIdentity(&seriesTitle, extended)

	// Extract IMDB and TMDB IDs from remote IDs
	for _, remote := range extended.RemoteIDs {
		id := strings.TrimSpace(remote.ID)
		if id == "" {
			continue
		}
		lower := strings.ToLower(remote.SourceName)
		switch {
		case strings.Contains(lower, "imdb"):
			seriesTitle.IMDBID = id
		case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
			if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
				seriesTitle.TMDBID = tmdbID
			}
		}
	}
	if s.seriesProviderMismatch(ctx, seriesTitle, tvdbID, req.TMDBID) {
		log.Printf("[metadata] lite TVDB series tmdb mismatch tvdbId=%d resolvedTmdbId=%d requestedTmdbId=%d; using TMDB fallback",
			tvdbID, seriesTitle.TMDBID, req.TMDBID)
		return s.tmdbSeriesDetailsFallback(ctx, req, fmt.Errorf("tvdb tmdb mismatch"))
	}

	if extended.Network != "" {
		seriesTitle.Network = extended.Network
	}
	applyAirTimeFromTVDB(&seriesTitle, extended.AirsTime, extended.OriginalNetwork.Name, extended.OriginalNetwork.Country)
	if extended.Status.Name != "" {
		seriesTitle.LifecycleStatus = extended.Status.Name
	}
	if !hasSeasonEpisodeReleaseException(&seriesTitle) && isDateBasedSeriesClassification(extended.Type) {
		seriesTitle.IsDaily = true
		log.Printf("[metadata] lite series marked for date-based episode matching based on TVDB type tvdbId=%d type=%q", tvdbID, extended.Type)
	}

	// Artwork: poster + backdrop
	if img := newTVDBImage(extended.Poster, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	} else if img := newTVDBImage(extended.Image, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	}
	if backdrop := newTVDBImage(extended.Fanart, "backdrop", 0, 0); backdrop != nil {
		seriesTitle.Backdrop = backdrop
	}
	if len(extended.Artworks) > 0 {
		applyTVDBArtworks(&seriesTitle, extended.Artworks)
	}

	// Get localized episodes from parallel fetch
	localizedEps := <-localizedEpsChan
	log.Printf("[metadata] lite: received localized episodes tvdbId=%d count=%d", tvdbID, len(localizedEps))

	// Build seasons and episodes from extended data + localized translations,
	// filtered to the active ordering.
	primarySeasonType := activeSeasonType

	seasonOrder := make([]int, 0)
	seasonMap := make(map[int]*models.SeriesSeason)
	ensureSeason := func(number int) *models.SeriesSeason {
		if number < 0 {
			return nil
		}
		if season, ok := seasonMap[number]; ok {
			return season
		}
		season := &models.SeriesSeason{
			Number:   number,
			Name:     fmt.Sprintf("Season %d", number),
			Episodes: make([]models.SeriesEpisode, 0),
		}
		seasonMap[number] = season
		seasonOrder = append(seasonOrder, number)
		return season
	}

	for _, season := range extended.Seasons {
		if season.Number < 0 {
			continue
		}
		seasonType := strings.ToLower(strings.TrimSpace(season.Type.Type))
		if seasonType == "" {
			seasonType = strings.ToLower(strings.TrimSpace(season.Type.Name))
		}
		if seasonType != "" && seasonType != primarySeasonType {
			continue
		}
		target := ensureSeason(season.Number)
		if target == nil {
			continue
		}
		if season.ID > 0 {
			target.ID = fmt.Sprintf("tvdb:season:%d", season.ID)
			target.TVDBID = season.ID
		}
		if season.Type.Name != "" {
			target.Type = season.Type.Name
		} else if season.Type.Type != "" {
			target.Type = season.Type.Type
		}
		target.Image = tvdbSeasonPoster(season.Image, seriesTitle.Poster)
	}

	// Source episode numbering from the active ordering (see SeriesDetails).
	orderingEpisodes := extended.Episodes
	if activeSeasonType != primarySeasonTypeForReq && len(localizedEps) > 0 {
		orderingEpisodes = make([]tvdbEpisode, 0, len(localizedEps))
		for _, ep := range localizedEps {
			orderingEpisodes = append(orderingEpisodes, ep)
		}
	}

	for _, episode := range orderingEpisodes {
		if episode.SeasonNumber < 0 {
			continue
		}
		season := ensureSeason(episode.SeasonNumber)
		if season == nil {
			continue
		}
		var translatedName string
		var translatedOverview string
		if localized, ok := localizedEps[episode.ID]; ok {
			if strings.TrimSpace(localized.Name) != "" {
				translatedName = localized.Name
			}
			if strings.TrimSpace(localized.Overview) != "" {
				translatedOverview = localized.Overview
			}
		}
		ep := models.SeriesEpisode{
			ID:                    fmt.Sprintf("tvdb:episode:%d", episode.ID),
			TVDBID:                episode.ID,
			Name:                  strings.TrimSpace(firstNonEmpty(translatedName, episode.Name, episode.Abbreviation)),
			Overview:              strings.TrimSpace(firstNonEmpty(translatedOverview, episode.Overview)),
			SeasonNumber:          episode.SeasonNumber,
			EpisodeNumber:         episode.Number,
			AbsoluteEpisodeNumber: episode.AbsoluteNumber,
			AiredDate:             strings.TrimSpace(episode.Aired),
			Runtime:               episode.Runtime,
		}
		if imgURL := normalizeTVDBImageURL(episode.Image); imgURL != "" {
			ep.Image = &models.Image{URL: imgURL, Type: "still"}
		}
		season.Episodes = append(season.Episodes, ep)
	}

	sort.Ints(seasonOrder)
	seasons := make([]models.SeriesSeason, 0, len(seasonOrder))
	for _, number := range seasonOrder {
		season := seasonMap[number]
		if season == nil {
			continue
		}
		if len(season.Episodes) == 0 {
			continue // Don't send empty seasons
		}
		sort.Slice(season.Episodes, func(i, j int) bool {
			left := season.Episodes[i]
			right := season.Episodes[j]
			if left.EpisodeNumber == right.EpisodeNumber {
				return left.TVDBID < right.TVDBID
			}
			return left.EpisodeNumber < right.EpisodeNumber
		})
		season.EpisodeCount = len(season.Episodes)
		seasons = append(seasons, *season)
	}

	details := models.SeriesDetails{
		Title:              seriesTitle,
		Seasons:            seasons,
		AvailableOrderings: availableOrderings,
		ActiveOrdering:     activeSeasonType,
	}
	models.NormalizeReleaseAbsoluteEpisodeNumbers(&details)
	seriesTitle.Status = models.SeriesReleaseStatusFromSeasons(details.Seasons)
	if premiere := models.SeriesPremiereDate(details.Seasons); premiere != "" {
		seriesTitle.ReleaseDate = premiere
	}
	details.Title = seriesTitle

	// In demo mode, clamp to season 1 only
	if s.demo && len(details.Seasons) > 0 {
		var season1 *models.SeriesSeason
		for i := range details.Seasons {
			if details.Seasons[i].Number == 1 {
				season1 = &details.Seasons[i]
				break
			}
		}
		if season1 != nil {
			details.Seasons = []models.SeriesSeason{*season1}
		} else if len(details.Seasons) > 1 {
			details.Seasons = details.Seasons[:1]
		}
	}

	// Apply the same TMDB artwork enrichment used by the full details path so the
	// shell can render clean hero art without waiting for the bundle request.
	tmdbIDForEnrichment := seriesTitle.TMDBID
	if tmdbIDForEnrichment == 0 && req.TMDBID > 0 {
		tmdbIDForEnrichment = req.TMDBID
		seriesTitle.TMDBID = req.TMDBID
		details.Title = seriesTitle
	}
	s.backfillSeriesIMDBID(ctx, &seriesTitle, req)
	details.Title = seriesTitle
	if tmdbIDForEnrichment > 0 {
		if changed, complete := s.enrichTMDBEpisodeMetadata(ctx, &details, tmdbIDForEnrichment); changed {
			log.Printf("[metadata] lite: applied TMDB episode metadata tvdbId=%d tmdbId=%d", tvdbID, tmdbIDForEnrichment)
			details.EpisodeTMDBEnriched = complete
		} else if complete {
			details.EpisodeTMDBEnriched = true
		}
	}
	if tmdbIDForEnrichment > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if images, err := s.cachedFetchImages(ctx, "series", tmdbIDForEnrichment); err == nil && images != nil {
			if images.Logo != nil {
				seriesTitle.Logo = images.Logo
			}
			if images.TextPoster != nil {
				seriesTitle.TextPoster = images.TextPoster
			}
			if images.TextlessPoster != nil {
				if seriesTitle.TextPoster == nil {
					seriesTitle.TextPoster = seriesTitle.Poster
				}
				seriesTitle.Poster = images.TextlessPoster
			}
			seriesTitle.Posters = mergeRankedPosters(seriesTitle.Posters, images.Posters, seriesTitle.Poster)
			if images.TextBackdrop != nil {
				seriesTitle.TextBackdrop = images.TextBackdrop
			}
			if images.TextlessBackdrop != nil {
				if seriesTitle.TextBackdrop == nil {
					seriesTitle.TextBackdrop = seriesTitle.Backdrop
				}
				seriesTitle.Backdrop = images.TextlessBackdrop
			}
			seriesTitle.Backdrops = mergeRankedBackdrops(seriesTitle.Backdrops, images.Backdrops, seriesTitle.Backdrop, seriesTitle.TextBackdrop)
			details.Title = seriesTitle
		} else if err != nil {
			log.Printf("[metadata] lite: failed to fetch images for series tmdbId=%d: %v", tmdbIDForEnrichment, err)
		}
	}

	populateAiredDateTimeUTC(&details)
	seriesTitle.Status = models.SeriesReleaseStatusFromSeasons(details.Seasons)
	if premiere := models.SeriesPremiereDate(details.Seasons); premiere != "" {
		seriesTitle.ReleaseDate = premiere
	}
	details.Title = seriesTitle

	_ = s.cache.set(cacheID, details)

	log.Printf("[metadata] series details lite complete tvdbId=%d seasons=%d", tvdbID, len(details.Seasons))

	return &details, nil
}

// BatchSeriesDetails fetches metadata for multiple series efficiently.
// It checks the cache first for all queries and fetches uncached items concurrently.
func (s *Service) BatchSeriesDetails(ctx context.Context, queries []models.SeriesDetailsQuery) []models.BatchSeriesDetailsItem {
	if len(queries) == 0 {
		return []models.BatchSeriesDetailsItem{}
	}

	results := make([]models.BatchSeriesDetailsItem, len(queries))

	// Track which indices need fetching
	type fetchTask struct {
		index int
		query models.SeriesDetailsQuery
	}
	var tasksToFetch []fetchTask

	// First pass: check cache for all queries
	for i, query := range queries {
		results[i].Query = query

		// Try to get from cache using the same logic as SeriesDetails
		tvdbID, err := s.resolveSeriesTVDBID(ctx, query)
		if err != nil || tvdbID <= 0 {
			// The individual details path owns provider fallback. A missing TVDB
			// mapping must not make a valid TMDB-only batch item terminal here.
			tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
			continue
		}

		cacheID := seriesDetailsCacheKey(s.client.language, tvdbID, query.SeasonType)
		var cached models.SeriesDetails
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached.Seasons) > 0 {
			models.NormalizeReleaseAbsoluteEpisodeNumbers(&cached)
			if hasSeasonEpisodeReleaseException(&cached.Title) && cached.Title.IsDaily {
				cached.Title.IsDaily = false
				_ = s.cache.set(cacheID, cached)
			}
			log.Printf("[metadata] batch series cache hit index=%d tvdbId=%d name=%q", i, tvdbID, query.Name)
			models.StampEpisodeNumbering(&cached, fmt.Sprintf("tvdb:series:%d", tvdbID))
			results[i].Details = &cached
		} else {
			// Need to fetch this one
			tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
		}
	}

	// If nothing to fetch, return early
	if len(tasksToFetch) == 0 {
		log.Printf("[metadata] batch series all cached count=%d", len(queries))
		return results
	}

	log.Printf("[metadata] batch series fetching cached=%d uncached=%d total=%d",
		len(queries)-len(tasksToFetch), len(tasksToFetch), len(queries))

	// Second pass: fetch uncached items concurrently with controlled parallelism
	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(idx int, q models.SeriesDetailsQuery) {
			defer wg.Done()

			// Acquire semaphore
			sem <- struct{}{}
			defer func() { <-sem }()

			// Fetch the details
			details, err := s.SeriesDetails(ctx, q)
			if err != nil {
				results[idx].Error = err.Error()
				log.Printf("[metadata] batch series fetch error index=%d name=%q err=%v", idx, q.Name, err)
			} else {
				results[idx].Details = details
				log.Printf("[metadata] batch series fetch success index=%d name=%q", idx, q.Name)
			}
		}(task.index, task.query)
	}

	wg.Wait()
	log.Printf("[metadata] batch series complete total=%d", len(queries))
	return results
}

// extractTitleFields copies only the requested fields (plus IDs) from a full Title.
func extractTitleFields(full *models.Title, fields []string) models.Title {
	out := models.Title{
		ID:        full.ID,
		Name:      full.Name,
		MediaType: full.MediaType,
		TVDBID:    full.TVDBID,
		IMDBID:    full.IMDBID,
		TMDBID:    full.TMDBID,
	}
	for _, f := range fields {
		switch strings.ToLower(f) {
		case "overview":
			out.Overview = full.Overview
		case "year":
			out.Year = full.Year
		case "genres":
			out.Genres = full.Genres
		case "status":
			out.Status = full.Status
			out.ReleaseDate = full.ReleaseDate
		case "lifecyclestatus", "lifecycle_status":
			out.LifecycleStatus = full.LifecycleStatus
		case "network":
			out.Network = full.Network
			out.AirsTime = full.AirsTime
			out.AirsTimezone = full.AirsTimezone
		case "certification":
			out.Certification = full.Certification
		case "language":
			out.Language = full.Language
		case "popularity":
			out.Popularity = full.Popularity
		case "poster":
			out.Poster = full.Poster
		case "textposter", "text_poster", "textposterurl":
			out.TextPoster = full.TextPoster
		case "backdrop":
			out.Backdrop = full.Backdrop
		case "textbackdrop", "text_backdrop", "textbackdropurl":
			out.TextBackdrop = full.TextBackdrop
		case "backdrops":
			out.Backdrops = full.Backdrops
		case "logo":
			out.Logo = full.Logo
		case "images":
			out.Poster = full.Poster
			out.TextPoster = full.TextPoster
			out.Backdrop = full.Backdrop
			out.TextBackdrop = full.TextBackdrop
			out.Backdrops = full.Backdrops
			out.Logo = full.Logo
		case "ratings":
			out.Ratings = full.Ratings
		}
	}
	return out
}

func titleFieldsNeedFullSeriesArt(fields []string) bool {
	for _, f := range fields {
		switch strings.ToLower(strings.TrimSpace(f)) {
		case "images", "logo", "textposter", "text_poster", "textposterurl", "textbackdrop", "text_backdrop", "textbackdropurl", "backdrops":
			return true
		}
	}
	return false
}

// BatchSeriesTitleFields returns only requested fields for each series query.
// It checks the full SeriesDetails cache first and extracts fields; on cache miss
// it falls back to SeriesInfo (lightweight, no episodes).
func (s *Service) BatchSeriesTitleFields(ctx context.Context, queries []models.SeriesDetailsQuery, fields []string) []models.BatchSeriesDetailsItem {
	if len(queries) == 0 {
		return []models.BatchSeriesDetailsItem{}
	}

	results := make([]models.BatchSeriesDetailsItem, len(queries))
	needsFullArt := titleFieldsNeedFullSeriesArt(fields)

	type fetchTask struct {
		index int
		query models.SeriesDetailsQuery
	}
	var tasksToFetch []fetchTask

	// First pass: check full SeriesDetails cache and extract fields
	for i, query := range queries {
		results[i].Query = query

		tvdbID, err := s.resolveSeriesTVDBID(ctx, query)
		if err != nil || tvdbID <= 0 {
			tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
			continue
		}

		// Check the full SeriesDetails cache
		cacheID := seriesDetailsCacheKey(s.client.language, tvdbID, query.SeasonType)
		var cached models.SeriesDetails
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			if needsFullArt {
				tmdbID := cached.Title.TMDBID
				if tmdbID <= 0 {
					tmdbID = query.TMDBID
				}
				s.applyCachedTMDBImages(ctx, &cached.Title, "series", tmdbID)
			}
			extracted := extractTitleFields(&cached.Title, fields)
			results[i].Details = &models.SeriesDetails{Title: extracted}
			continue
		}

		if !needsFullArt {
			// Also check the lightweight SeriesInfo cache. It does not include TMDB
			// text/logo art, so skip it when those fields are requested.
			infoCacheID := cacheKey("tvdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tvdbID, 10))
			var cachedTitle models.Title
			if ok, _ := s.cache.get(infoCacheID, &cachedTitle); ok {
				extracted := extractTitleFields(&cachedTitle, fields)
				results[i].Details = &models.SeriesDetails{Title: extracted}
				continue
			}
		}

		tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
	}

	if len(tasksToFetch) == 0 {
		metadataTracef("[metadata] batch series fields all cached count=%d fields=%v", len(queries), fields)
		return results
	}

	log.Printf("[metadata] batch series fields fetching cached=%d uncached=%d fields=%v",
		len(queries)-len(tasksToFetch), len(tasksToFetch), fields)

	// Second pass: fetch uncached items. SeriesDetailsLite is used when TMDB
	// image fields are requested so the response can include text posters/logos
	// without returning full season/episode payloads.
	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(idx int, q models.SeriesDetailsQuery) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			var title *models.Title
			if needsFullArt {
				details, err := s.SeriesDetailsLite(ctx, q)
				if err != nil {
					results[idx].Error = err.Error()
					return
				}
				title = &details.Title
			} else {
				var err error
				title, err = s.SeriesInfo(ctx, q)
				if err != nil {
					results[idx].Error = err.Error()
					return
				}
			}
			extracted := extractTitleFields(title, fields)
			results[idx].Details = &models.SeriesDetails{Title: extracted}
		}(task.index, task.query)
	}

	wg.Wait()
	log.Printf("[metadata] batch series fields complete total=%d", len(queries))
	return results
}

// BatchMovieTitleFields returns only requested fields for each movie query. It
// prefers cached title data so home-screen hero enrichment does not have to pay
// the full details-page cost for every focused card.
func (s *Service) BatchMovieTitleFields(ctx context.Context, queries []models.MovieDetailsQuery, fields []string) []models.BatchMovieTitleFieldsItem {
	if len(queries) == 0 {
		return []models.BatchMovieTitleFieldsItem{}
	}

	results := make([]models.BatchMovieTitleFieldsItem, len(queries))

	type fetchTask struct {
		index int
		query models.MovieDetailsQuery
	}
	var tasksToFetch []fetchTask

	for i, query := range queries {
		results[i].Query = query
		if title, ok := s.cachedMovieTitleFields(ctx, query, fields); ok {
			results[i].Title = title
			continue
		}
		tasksToFetch = append(tasksToFetch, fetchTask{index: i, query: query})
	}

	if len(tasksToFetch) == 0 {
		metadataTracef("[metadata] batch movie fields all cached count=%d fields=%v", len(queries), fields)
		return results
	}

	log.Printf("[metadata] batch movie fields fetching cached=%d uncached=%d fields=%v",
		len(queries)-len(tasksToFetch), len(tasksToFetch), fields)

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(idx int, q models.MovieDetailsQuery) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx].Error = ctx.Err().Error()
				return
			}

			title, err := s.MovieInfo(ctx, q)
			if err != nil {
				results[idx].Error = err.Error()
				return
			}
			if title == nil {
				results[idx].Error = "movie title not found"
				return
			}
			s.attachCachedMovieRatings(title, fields, q)
			extracted := extractTitleFields(title, fields)
			results[idx].Title = &extracted
		}(task.index, task.query)
	}

	wg.Wait()
	log.Printf("[metadata] batch movie fields complete total=%d", len(queries))
	return results
}

func (s *Service) cachedMovieTitleFields(ctx context.Context, query models.MovieDetailsQuery, fields []string) (*models.Title, bool) {
	if s.cache == nil {
		return nil, false
	}

	language := ""
	if s.client != nil {
		language = s.client.language
	}

	tvdbID := query.TVDBID
	if tvdbID <= 0 {
		tvdbID = parseTVDBIDFromTitleID(query.TitleID)
	}
	if tvdbID <= 0 && query.TMDBID > 0 {
		resolveKey := cacheKey("tvdb", "resolve", "movie", "tmdb", fmt.Sprintf("%d", query.TMDBID))
		var resolved int64
		if ok, _ := s.cache.get(resolveKey, &resolved); ok && resolved > 0 {
			tvdbID = resolved
		}
	}

	if tvdbID > 0 {
		cacheID := cacheKey("tvdb", "movie", "details", "v6", language, strconv.FormatInt(tvdbID, 10))
		var cached models.Title
		if ok, _ := s.cache.get(cacheID, &cached); ok && cached.ID != "" {
			if titleFieldsNeedFullSeriesArt(fields) {
				tmdbID := cached.TMDBID
				if tmdbID <= 0 {
					tmdbID = query.TMDBID
				}
				s.applyCachedTMDBImages(ctx, &cached, "movie", tmdbID)
			}
			s.attachCachedMovieRatings(&cached, fields, query)
			extracted := extractTitleFields(&cached, fields)
			return &extracted, true
		}
	}

	if query.TMDBID > 0 {
		cacheID := cacheKey("tmdb", "movie", "details", "v4", language, strconv.FormatInt(query.TMDBID, 10))
		var cached models.Title
		if ok, _ := s.cache.get(cacheID, &cached); ok && cached.ID != "" {
			if titleFieldsNeedFullSeriesArt(fields) {
				tmdbID := cached.TMDBID
				if tmdbID <= 0 {
					tmdbID = query.TMDBID
				}
				s.applyCachedTMDBImages(ctx, &cached, "movie", tmdbID)
			}
			s.attachCachedMovieRatings(&cached, fields, query)
			extracted := extractTitleFields(&cached, fields)
			return &extracted, true
		}
	}

	return nil, false
}

func (s *Service) attachCachedMovieRatings(title *models.Title, fields []string, query models.MovieDetailsQuery) {
	if title == nil || !titleFieldsInclude(fields, "ratings") || len(title.Ratings) > 0 {
		return
	}

	imdbID := strings.TrimSpace(title.IMDBID)
	if imdbID == "" {
		imdbID = strings.TrimSpace(query.IMDBID)
	}
	if imdbID == "" {
		return
	}

	ratings := s.mdblistFullRatingsCached(imdbID, "movie")
	if len(ratings) == 0 {
		return
	}
	if s.mdblist != nil && s.mdblist.IsEnabled() {
		ratings = s.mdblist.FilterEnabledRatings(ratings)
	}
	title.Ratings = ratings
}

func titleFieldsInclude(fields []string, target string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	for _, field := range fields {
		if strings.ToLower(strings.TrimSpace(field)) == target {
			return true
		}
	}
	return false
}

// BatchMovieReleases fetches release data for multiple movies efficiently.
// It checks the cache first for all queries and fetches uncached items concurrently.
func (s *Service) BatchMovieReleases(ctx context.Context, queries []models.BatchMovieReleasesQuery) []models.BatchMovieReleasesItem {
	if len(queries) == 0 {
		return []models.BatchMovieReleasesItem{}
	}

	results := make([]models.BatchMovieReleasesItem, len(queries))

	// Track which indices need fetching
	type fetchTask struct {
		index  int
		tmdbID int64
	}
	var tasksToFetch []fetchTask

	// First pass: check cache for all queries
	for i, query := range queries {
		results[i].Query = query

		tmdbID := query.TMDBID
		if tmdbID <= 0 {
			// Try to extract TMDB ID from titleId if it's in format "tmdb:movie:123"
			if strings.HasPrefix(query.TitleID, "tmdb:movie:") {
				if id, err := strconv.ParseInt(strings.TrimPrefix(query.TitleID, "tmdb:movie:"), 10, 64); err == nil {
					tmdbID = id
				}
			}
		}

		// If still no TMDB ID but we have IMDB ID, look up TMDB ID (using cached lookup)
		if tmdbID <= 0 && query.IMDBID != "" {
			if id := s.getTMDBIDForIMDB(ctx, query.IMDBID); id > 0 {
				tmdbID = id
				log.Printf("[metadata] resolved IMDB %s to TMDB %d (cached lookup)", query.IMDBID, tmdbID)
			}
		}

		if tmdbID <= 0 {
			results[i].Status = models.MovieReleaseStatusUnknown
			results[i].Error = "tmdb id required for release data (could not resolve from imdb)"
			continue
		}

		if item, hit := s.cachedMovieReleaseItem(tmdbID); hit {
			item.Query = query
			results[i] = item
			continue
		}

		// Need to fetch
		tasksToFetch = append(tasksToFetch, fetchTask{index: i, tmdbID: tmdbID})
	}

	if len(tasksToFetch) == 0 {
		metadataTracef("[metadata] batch movie releases complete (all cached) total=%d", len(queries))
		return results
	}

	// Fetch uncached items concurrently
	var wg sync.WaitGroup
	var mu sync.Mutex

	// Limit concurrency to avoid overwhelming TMDB
	sem := make(chan struct{}, 5)

	for _, task := range tasksToFetch {
		wg.Add(1)
		go func(t fetchTask) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			tempTitle := &models.Title{MediaType: "movie", TMDBID: t.tmdbID}
			if s.enrichMovieReleases(ctx, tempTitle, t.tmdbID) {
				mu.Lock()
				results[t.index].Status = tempTitle.Status
				results[t.index].Theatrical = tempTitle.Theatrical
				results[t.index].HomeRelease = tempTitle.HomeRelease
				mu.Unlock()
			} else {
				mu.Lock()
				results[t.index].Status = tempTitle.Status
				results[t.index].Error = "failed to fetch release data"
				mu.Unlock()
			}
		}(task)
	}

	wg.Wait()
	metadataTracef("[metadata] batch movie releases complete total=%d fetched=%d", len(queries), len(tasksToFetch))
	return results
}

// SeriesInfo fetches lightweight series metadata (poster, backdrop, external IDs) without episodes.
// This is useful for continue watching where we only need series-level metadata.
func (s *Service) SeriesInfo(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error) {
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	req = normalizeSeriesDetailsQueryIDs(req)
	if !s.client.isConfigured() {
		if cachedTVDBID := s.cachedTVDBSeriesID(req); cachedTVDBID > 0 {
			req.TVDBID = cachedTVDBID
		} else {
			return s.tmdbSeriesInfoFallback(ctx, req)
		}
	}
	log.Printf("[metadata] series info request (lightweight) titleId=%q name=%q year=%d tvdbId=%d",
		strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, req.TVDBID)

	tvdbID, err := s.resolveSeriesTVDBID(ctx, req)
	if err != nil {
		log.Printf("[metadata] series info resolve error titleId=%q name=%q year=%d err=%v",
			strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, err)
		return s.tmdbSeriesInfoFallback(ctx, req)
	}
	if tvdbID <= 0 {
		log.Printf("[metadata] series info resolve missing tvdbId titleId=%q name=%q year=%d",
			strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year)
		return nil, fmt.Errorf("unable to resolve tvdb id for series")
	}

	// Check cache first
	cacheID := cacheKey("tvdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tvdbID, 10))
	var cached models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		normalizeSeriesTitleReleaseStatus(&cached, nil)
		log.Printf("[metadata] series info cache hit tvdbId=%d lang=%s hasPoster=%v hasBackdrop=%v",
			tvdbID, s.client.language, cached.Poster != nil, cached.Backdrop != nil)
		return &cached, nil
	}
	if !s.client.isConfigured() {
		return s.tmdbSeriesInfoFallback(ctx, req)
	}

	log.Printf("[metadata] series info fetch tvdbId=%d", tvdbID)

	// Fetch basic series info (without episodes/seasons)
	base, err := s.getTVDBSeriesDetails(tvdbID)
	if err != nil {
		log.Printf("[metadata] series info tvdb fetch error tvdbId=%d err=%v", tvdbID, err)

		// If 404 (stub entry), try fallback to a parent series
		if strings.Contains(err.Error(), "404 Not Found") {
			if altID := s.tryFallbackSeriesTVDBID(ctx, req, tvdbID); altID > 0 {
				tvdbID = altID
				cacheID = cacheKey("tvdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tvdbID, 10))
				base, err = s.getTVDBSeriesDetails(tvdbID)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("failed to fetch series info: %w", err)
		}
	}

	// Fetch extended data with artworks only (no episodes)
	extended, err := s.cachedSeriesExtended(tvdbID, []string{"artworks"})
	if err != nil {
		log.Printf("[metadata] series info extended fetch error tvdbId=%d err=%v", tvdbID, err)
		return nil, fmt.Errorf("failed to fetch extended series info: %w", err)
	}

	// Fetch translations for series name and overview
	translatedName := extended.Name
	translatedOverview := extended.Overview

	if translation, err := s.cachedSeriesTranslations(tvdbID, s.client.language); err == nil && translation != nil {
		if strings.TrimSpace(translation.Name) != "" {
			translatedName = translation.Name
			log.Printf("[metadata] using translated series name tvdbId=%d lang=%s name=%q", tvdbID, s.client.language, translation.Name)
		}
		if strings.TrimSpace(translation.Overview) != "" {
			translatedOverview = translation.Overview
		}
	} else if err != nil {
		log.Printf("[metadata] failed to fetch series translations tvdbId=%d lang=%s err=%v", tvdbID, s.client.language, err)
	}

	finalName := strings.TrimSpace(firstNonEmpty(translatedName, base.Name, req.Name))
	finalOverview := strings.TrimSpace(firstNonEmpty(translatedOverview, base.Overview))

	seriesTitle := models.Title{
		ID:        fmt.Sprintf("tvdb:series:%d", tvdbID),
		Name:      finalName,
		Overview:  finalOverview,
		Year:      int(base.Year),
		Language:  s.client.language,
		MediaType: "series",
		TVDBID:    tvdbID,
	}
	applyTVDBSeriesIdentity(&seriesTitle, extended)

	// Extract IMDB ID and TMDB ID from remote IDs
	for _, remote := range extended.RemoteIDs {
		id := strings.TrimSpace(remote.ID)
		if id == "" {
			continue
		}
		lower := strings.ToLower(remote.SourceName)
		switch {
		case strings.Contains(lower, "imdb"):
			seriesTitle.IMDBID = id
		case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
			if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
				seriesTitle.TMDBID = tmdbID
			}
		}
	}

	if seriesTitle.Year == 0 && int(extended.Year) > 0 {
		seriesTitle.Year = int(extended.Year)
	}

	if extended.Network != "" {
		seriesTitle.Network = extended.Network
	}
	applyAirTimeFromTVDB(&seriesTitle, extended.AirsTime, extended.OriginalNetwork.Name, extended.OriginalNetwork.Country)

	// Preserve provider lifecycle separately from release availability.
	if extended.Status.Name != "" {
		seriesTitle.LifecycleStatus = extended.Status.Name
	}
	seriesTitle.Status = seriesReleaseStatusFromTVDBExtended(extended, seriesTitle)
	applyTVDBSeriesReleaseDate(&seriesTitle, extended)

	// Apply artworks (poster and backdrop)
	if img := newTVDBImage(extended.Poster, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	} else if img := newTVDBImage(extended.Image, "poster", 0, 0); img != nil {
		seriesTitle.Poster = img
	}
	if backdrop := newTVDBImage(extended.Fanart, "backdrop", 0, 0); backdrop != nil {
		seriesTitle.Backdrop = backdrop
	}

	// Apply additional artworks from the artworks array
	applyTVDBArtworks(&seriesTitle, extended.Artworks)

	// Note: Ratings are NOT fetched here to keep this lightweight.
	// Use SeriesDetails for full metadata including ratings.

	log.Printf("[metadata] series info complete tvdbId=%d name=%q hasPoster=%v hasBackdrop=%v",
		tvdbID, finalName, seriesTitle.Poster != nil, seriesTitle.Backdrop != nil)

	// Cache the result
	_ = s.cache.set(cacheID, seriesTitle)

	return &seriesTitle, nil
}

// MovieInfo fetches lightweight movie metadata (poster, backdrop, external IDs) without ratings.
// This is useful for continue watching where we only need basic movie info.
func (s *Service) MovieInfo(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error) {
	// Use MovieDetails but skip ratings by calling the internal implementation
	return s.movieDetailsInternal(ctx, req, false)
}

// MovieDetails fetches metadata for a movie including poster, backdrop, and ratings.
func (s *Service) MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error) {
	return s.movieDetailsInternal(ctx, req, true)
}

// OriginalLanguage returns the language a title was originally made in
// (ISO 639; "" when unknown). TVDB titles carry the metadata language in
// Language, not this. It comes from TMDB's original_language by the title's
// TMDB ID, else from TVDB's own record, and is cached either way, misses
// included, so callers that need it (release ranking, anime detection) can
// ask for every search.
func (s *Service) OriginalLanguage(ctx context.Context, title *models.Title) string {
	if title == nil {
		return ""
	}
	if lang := strings.TrimSpace(title.OriginalLanguage); lang != "" {
		return lang
	}
	if strings.HasPrefix(title.ID, "tmdb:") {
		// TMDB titles keep the original language in Language.
		return strings.TrimSpace(title.Language)
	}
	if title.TMDBID <= 0 && title.TVDBID <= 0 {
		return ""
	}
	kind := "movie"
	if title.MediaType == "series" {
		kind = "tv"
	}
	cacheID := cacheKey("original-language", "v1", kind, strconv.FormatInt(title.TMDBID, 10), strconv.FormatInt(title.TVDBID, 10))
	var cached struct{ Language string }
	if s.cache != nil {
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached.Language
		}
	}
	lang, definite := s.lookupOriginalLanguage(ctx, title, kind)
	// A miss is cached only when every source answered that it has none; a
	// failed request (timeout, rate limit, 5xx) or TVDB data cached before
	// originalLanguage was decoded is asked again next time.
	if s.cache != nil && ctx.Err() == nil && (lang != "" || definite) {
		cached.Language = lang
		_ = s.cache.set(cacheID, cached)
	}
	return lang
}

// lookupOriginalLanguage reports the language and whether an empty result is
// a definite miss rather than a failed or inconclusive lookup.
func (s *Service) lookupOriginalLanguage(ctx context.Context, title *models.Title, kind string) (string, bool) {
	definite := true
	if title.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		var tmdbTitle *models.Title
		var err error
		if kind == "tv" {
			tmdbTitle, err = s.tmdb.seriesDetails(ctx, title.TMDBID)
		} else {
			tmdbTitle, err = s.tmdb.movieDetails(ctx, title.TMDBID)
		}
		switch {
		case err == nil && tmdbTitle != nil:
			// Cache entries from before OriginalLanguage existed have it in
			// Language only.
			if lang := strings.TrimSpace(firstNonEmpty(tmdbTitle.OriginalLanguage, tmdbTitle.Language)); lang != "" {
				return lang, true
			}
		case err != nil && !isTMDBNotFound(err):
			definite = false
		}
	}
	if title.TVDBID > 0 && s.client != nil && s.client.isConfigured() {
		var lang string
		var err error
		if kind == "tv" {
			var ext tvdbSeriesExtendedData
			if ext, err = s.cachedSeriesExtended(title.TVDBID, nil); err == nil {
				lang = ext.OriginalLanguage
			}
		} else {
			var ext tvdbMovieExtendedData
			if ext, err = s.cachedMovieExtended(title.TVDBID, nil); err == nil {
				lang = ext.OriginalLanguage
			}
		}
		if lang = strings.TrimSpace(lang); lang != "" {
			return lang, true
		}
		// TVDB extended data cached before originalLanguage was decoded reads
		// as empty, so an empty TVDB answer is never a definite miss.
		definite = false
	}
	return "", definite
}

// CollectionDetails fetches details for a movie collection from TMDB.
func (s *Service) CollectionDetails(ctx context.Context, collectionID int64) (*models.CollectionDetails, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	details, err := s.tmdb.fetchCollectionDetails(ctx, collectionID)
	if err != nil || details == nil {
		return details, err
	}
	// Collection parts only carry a primary release date; add cached windows
	// (warming misses in the background) so availability is window-accurate.
	titles := make([]*models.Title, 0, len(details.Movies))
	for i := range details.Movies {
		titles = append(titles, &details.Movies[i])
	}
	s.hydrateCachedMovieReleaseWindows(titles)
	return details, nil
}

// Similar fetches similar movies or TV shows from TMDB.
// Results are cached to avoid repeated API calls.
func (s *Service) Similar(ctx context.Context, mediaType string, tmdbID int64) ([]models.Title, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}

	if tmdbID <= 0 {
		return nil, fmt.Errorf("tmdb id required")
	}

	// Normalize media type
	normalizedType := strings.ToLower(strings.TrimSpace(mediaType))
	if normalizedType != "movie" {
		normalizedType = "series"
	}

	// Check cache first (v4 = metadata-language-aware discover engine)
	cacheID := cacheKey("discover", "similar", "v4", normalizedType, fmt.Sprintf("%d", tmdbID), strings.TrimSpace(s.client.language))
	var cached []models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		log.Printf("[metadata] similar cache hit type=%s tmdbId=%d count=%d", normalizedType, tmdbID, len(cached))
		return cached, nil
	}

	// Fetch the title's genres, keywords, original language, and year
	seed, err := s.tmdb.fetchTitleSeedInfo(ctx, normalizedType, tmdbID)
	if err != nil {
		log.Printf("[metadata] similar: failed to fetch seed info type=%s tmdbId=%d: %v", normalizedType, tmdbID, err)
	}

	// Build era window: ±10 years from the seed's air date
	var yearFrom, yearTo int
	if seed.Year > 0 {
		yearFrom = seed.Year - 10
		yearTo = seed.Year + 10
	}

	var titles []models.Title

	metadataOriginalLanguage := tmdbOriginalLanguageFilter(s.tmdb.language)

	// Pass 1: genres + keywords + era + metadata language (tightest match)
	if len(seed.GenreIDs) > 0 {
		opts := discoverSimilarOpts{
			KeywordIDs:       seed.KeywordIDs,
			OriginalLanguage: metadataOriginalLanguage,
			YearFrom:         yearFrom,
			YearTo:           yearTo,
		}
		titles, err = s.tmdb.discoverSimilar(ctx, normalizedType, seed.GenreIDs, tmdbID, opts)
		if err != nil {
			log.Printf("[metadata] similar discover pass1 failed type=%s tmdbId=%d: %v", normalizedType, tmdbID, err)
		}

		// Pass 2: drop keywords if too restrictive
		if len(titles) < 5 && len(seed.KeywordIDs) > 0 {
			log.Printf("[metadata] similar pass1 too few (%d), retrying without keywords", len(titles))
			opts.KeywordIDs = nil
			pass2, err2 := s.tmdb.discoverSimilar(ctx, normalizedType, seed.GenreIDs, tmdbID, opts)
			if err2 == nil && len(pass2) > len(titles) {
				titles = pass2
			}
		}

		// Pass 3: drop era constraint if still too few
		if len(titles) < 5 {
			log.Printf("[metadata] similar pass2 too few (%d), retrying without era filter", len(titles))
			opts.YearFrom = 0
			opts.YearTo = 0
			pass3, err3 := s.tmdb.discoverSimilar(ctx, normalizedType, seed.GenreIDs, tmdbID, opts)
			if err3 == nil && len(pass3) > len(titles) {
				titles = pass3
			}
		}

	}

	// Fall back to TMDB's /similar endpoint if discover didn't produce results
	if len(titles) == 0 {
		log.Printf("[metadata] similar: falling back to TMDB /similar type=%s tmdbId=%d", normalizedType, tmdbID)
		titles, err = s.tmdb.fetchSimilar(ctx, normalizedType, tmdbID)
		if err != nil {
			log.Printf("[metadata] similar fallback fetch failed type=%s tmdbId=%d: %v", normalizedType, tmdbID, err)
			return nil, err
		}
	}

	// Cache the result
	if err := s.cache.set(cacheID, titles); err != nil {
		log.Printf("[metadata] failed to cache similar results: %v", err)
	}

	log.Printf("[metadata] similar fetch success type=%s tmdbId=%d count=%d", normalizedType, tmdbID, len(titles))
	return titles, nil
}

// ErrInvalidTMDBList identifies invalid source-builder input.
var ErrInvalidTMDBList = errors.New("invalid tmdb list")

// SearchTMDBSources resolves names, numeric IDs, and TMDB URLs to selectable
// source records for the admin shelf builder.
func (s *Service) SearchTMDBSources(ctx context.Context, sourceType, query string) ([]TMDBSourceResult, error) {
	sourceType = normalizeTMDBShelfSourceType(sourceType)
	if _, ok := tmdbShelfSourceTypes[sourceType]; !ok {
		return nil, fmt.Errorf("%w: unsupported source type %q", ErrInvalidTMDBList, sourceType)
	}
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb client not configured")
	}
	results, err := s.tmdb.searchShelfSources(ctx, sourceType, query)
	if err != nil {
		return nil, fmt.Errorf("search tmdb sources: %w", err)
	}
	return results, nil
}

// GetTMDBList builds a shelf from one of the source types exposed by TMDB's
// source builder: public list, company, network, collection, person/director
// credits, or a custom discover query.
func (s *Service) GetTMDBList(ctx context.Context, opts TMDBListOptions) ([]models.TrendingItem, int, error) {
	opts.SourceType = normalizeTMDBShelfSourceType(opts.SourceType)
	if _, ok := tmdbShelfSourceTypes[opts.SourceType]; !ok {
		return nil, 0, fmt.Errorf("%w: unsupported source type %q", ErrInvalidTMDBList, opts.SourceType)
	}
	if opts.SourceType != TMDBSourceCustomDiscover && parseTMDBSourceID(opts.SourceID) <= 0 {
		return nil, 0, fmt.Errorf("%w: source ID required", ErrInvalidTMDBList)
	}
	filters, err := parseTMDBDiscoverQuery(opts.DiscoverQuery)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrInvalidTMDBList, err)
	}
	if filters.Get("country_chart") != "" {
		return s.getNetflixCountryChart(ctx, opts, filters)
	}
	opts.DiscoverQuery = filters.Encode()
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, 0, errors.New("tmdb client not configured")
	}

	type tmdbListCache struct {
		Titles []models.Title `json:"titles"`
		Total  int            `json:"total"`
	}
	cacheID := cacheKey(
		"tmdb", "shelf", "v5", opts.SourceType, opts.SourceID, opts.MediaType,
		opts.Sort, opts.DiscoverQuery, strconv.Itoa(opts.Limit), strconv.Itoa(opts.Offset),
		s.client.language,
	)
	var cached tmdbListCache
	maxAge := regionalDiscoveryMaxAge(filters)
	if ok, _ := s.cache.getWithMaxAge(cacheID, &cached, maxAge); !ok {
		titles, total, err := s.tmdb.fetchShelfTitles(ctx, opts)
		if err != nil {
			return nil, 0, err
		}
		cached = tmdbListCache{Titles: titles, Total: total}
		if err := s.cache.set(cacheID, cached); err != nil {
			log.Printf("[metadata] failed to cache tmdb shelf: %v", err)
		}
	}

	items := make([]models.TrendingItem, 0, len(cached.Titles))
	for index, title := range cached.Titles {
		items = append(items, models.TrendingItem{Rank: opts.Offset + index + 1, Title: title})
	}
	s.enrichShelfArtworkForLoad(ctx, items, opts.ArtworkLimit, opts.DeferArtwork)
	s.finalizeTrendingReleaseStatuses(items)
	return items, cached.Total, nil
}

// DiscoverByGenre returns TMDB discover results for a specific genre.
func (s *Service) DiscoverByGenre(ctx context.Context, mediaType string, genreID int64, limit, offset int) ([]models.TrendingItem, int, error) {
	return s.DiscoverByGenreWithOptions(ctx, mediaType, genreID, limit, offset, ShelfLoadOptions{})
}

func (s *Service) DiscoverByGenreWithOptions(ctx context.Context, mediaType string, genreID int64, limit, offset int, opts ShelfLoadOptions) ([]models.TrendingItem, int, error) {
	if genreID <= 0 {
		return nil, 0, fmt.Errorf("genre id required")
	}
	return s.discoverShelfWithOptions(ctx, mediaType, limit, offset, opts,
		fmt.Sprintf("genre genreId=%d", genreID),
		[]string{"genre", "v3", fmt.Sprintf("%d", genreID), opts.SortBy, opts.SortDirection},
		func(normalizedType string, page int) ([]models.Title, int, error) {
			return s.tmdb.discoverByGenre(ctx, normalizedType, genreID, page, opts.SortBy, opts.SortDirection)
		})
}

// DiscoverByDecade returns TMDB discover results for titles released in a decade (e.g. 1980).
func (s *Service) DiscoverByDecade(ctx context.Context, mediaType string, decadeStart int, limit, offset int) ([]models.TrendingItem, int, error) {
	return s.DiscoverByDecadeWithOptions(ctx, mediaType, decadeStart, limit, offset, ShelfLoadOptions{})
}

func (s *Service) DiscoverByDecadeWithOptions(ctx context.Context, mediaType string, decadeStart int, limit, offset int, opts ShelfLoadOptions) ([]models.TrendingItem, int, error) {
	if decadeStart < 1900 || decadeStart%10 != 0 {
		return nil, 0, fmt.Errorf("invalid decade")
	}
	return s.discoverShelfWithOptions(ctx, mediaType, limit, offset, opts,
		fmt.Sprintf("decade decade=%d", decadeStart),
		[]string{"decade", fmt.Sprintf("%d", decadeStart), "v4", opts.SortBy, opts.SortDirection},
		func(normalizedType string, page int) ([]models.Title, int, error) {
			return s.tmdb.discoverByDecade(ctx, normalizedType, decadeStart, page, opts.SortBy, opts.SortDirection)
		})
}

// discoverShelfWithOptions implements the shared paging/caching logic for the
// TMDB discover-backed shelves (genre, decade).
func (s *Service) discoverShelfWithOptions(ctx context.Context, mediaType string, limit, offset int, opts ShelfLoadOptions, logLabel string, cacheKeyParts []string, fetch func(normalizedType string, page int) ([]models.Title, int, error)) ([]models.TrendingItem, int, error) {
	start := time.Now()
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, 0, fmt.Errorf("tmdb client not configured")
	}

	normalizedType := strings.ToLower(strings.TrimSpace(mediaType))
	if normalizedType != "movie" {
		normalizedType = "series"
	}
	artworkLimit := shelfLoadArtworkLimit(opts)

	const tmdbDiscoverPageSize = 20
	const maxDiscoverGenreLimit = 50

	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = tmdbDiscoverPageSize
	} else if effectiveLimit > maxDiscoverGenreLimit {
		effectiveLimit = maxDiscoverGenreLimit
	}

	// Convert offset/limit to TMDB pages (TMDB pages are 20 items).
	startPage := 1
	if offset > 0 {
		startPage = (offset / tmdbDiscoverPageSize) + 1
	}

	type discoverCache struct {
		Items []models.Title `json:"items"`
		Total int            `json:"total"`
	}

	items := make([]models.TrendingItem, 0, effectiveLimit)
	seenTitles := make(map[string]struct{}, effectiveLimit)
	total := 0
	remaining := effectiveLimit
	source := "cache"
	for page := startPage; remaining > 0; page++ {
		cacheArgs := append([]string{"tmdb", "discover", normalizedType}, cacheKeyParts...)
		cacheArgs = append(cacheArgs, "page", fmt.Sprintf("%d", page), s.client.language)
		cacheID := cacheKey(cacheArgs...)
		var pageData discoverCache
		if ok, _ := s.cache.get(cacheID, &pageData); ok {
			log.Printf("[metadata] discover %s cache hit type=%s page=%d count=%d", logLabel, normalizedType, page, len(pageData.Items))
		} else {
			source = "tmdb"
			tmdbStart := time.Now()
			titles, fetchedTotal, err := fetch(normalizedType, page)
			if err != nil {
				return nil, 0, err
			}
			pageData = discoverCache{Items: titles, Total: fetchedTotal}
			log.Printf(
				"[metadata] discover %s tmdb fetch type=%s page=%d count=%d total=%d duration=%s",
				logLabel,
				normalizedType,
				page,
				len(titles),
				fetchedTotal,
				time.Since(tmdbStart).Round(time.Millisecond),
			)
			if err := s.cache.set(cacheID, pageData); err != nil {
				log.Printf("[metadata] failed to cache discover %s page=%d: %v", logLabel, page, err)
			}
		}
		if pageData.Total > 0 {
			total = pageData.Total
		}
		if len(pageData.Items) == 0 {
			break
		}

		pageOffset := 0
		if page == startPage {
			pageOffset = offset % tmdbDiscoverPageSize
		}
		if pageOffset >= len(pageData.Items) {
			continue
		}
		pageItems := pageData.Items[pageOffset:]
		for _, title := range pageItems {
			key := discoverTitleDedupeKey(normalizedType, title)
			if key != "" {
				if _, ok := seenTitles[key]; ok {
					continue
				}
				seenTitles[key] = struct{}{}
			}
			items = append(items, models.TrendingItem{
				Rank:  offset + len(items) + 1,
				Title: title,
			})
			remaining--
			if remaining <= 0 {
				break
			}
		}
		if len(pageData.Items) < tmdbDiscoverPageSize {
			break
		}
		if total > 0 && offset+len(items) >= total {
			break
		}
	}
	s.enrichShelfArtworkForLoad(ctx, items, artworkLimit, opts.DeferArtwork)

	log.Printf(
		"[metadata] discover %s complete type=%s startPage=%d limit=%d offset=%d source=%s count=%d total=%d duration=%s",
		logLabel,
		normalizedType,
		startPage,
		effectiveLimit,
		offset,
		source,
		len(items),
		total,
		time.Since(start).Round(time.Millisecond),
	)
	s.finalizeTrendingReleaseStatuses(items)
	return items, total, nil
}

func discoverTitleDedupeKey(mediaType string, title models.Title) string {
	if title.TMDBID > 0 {
		return fmt.Sprintf("tmdb:%s:%d", mediaType, title.TMDBID)
	}
	if id := strings.TrimSpace(title.ID); id != "" {
		return strings.ToLower(id)
	}
	name := strings.ToLower(strings.TrimSpace(title.Name))
	if name == "" {
		return ""
	}
	return fmt.Sprintf("title:%s:%s:%d", mediaType, name, title.Year)
}

// GetAIRecommendations generates personalized recommendations using the configured AI provider
// based on the user's watched titles. Results are cached for 24 hours per user.
func (s *Service) GetAIRecommendations(ctx context.Context, watchedTitles []string, mediaTypes []string, userID string) ([]models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	if len(watchedTitles) == 0 {
		return nil, fmt.Errorf("no watched titles provided")
	}

	providerLabel := s.ai.providerLabel()

	// Get fresh recommendations from the configured AI provider (no cache — each request should feel unique)
	recs, err := s.ai.getRecommendations(ctx, watchedTitles, mediaTypes)
	if err != nil {
		return nil, fmt.Errorf("%s recommendations: %w", providerLabel, err)
	}

	log.Printf("[metadata] %s returned %d recommendations for user=%s", providerLabel, len(recs), userID)

	// Build a set of watched titles (lowercased) to filter out from results
	watchedSet := make(map[string]bool, len(watchedTitles))
	for _, t := range watchedTitles {
		watchedSet[strings.ToLower(t)] = true
	}

	// Resolve each recommendation to a TMDB title (with poster/backdrop)
	var items []models.TrendingItem
	seenTMDB := make(map[int64]bool)
	rank := 0
	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}

		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil {
			log.Printf("[metadata] AI rec %q: tmdb search failed: %v", rec.Title, err)
			continue
		}
		if title == nil {
			log.Printf("[metadata] AI rec %q (%d): no tmdb match", rec.Title, rec.Year)
			continue
		}

		// Skip duplicates (same TMDB ID) and titles the user already watched
		if seenTMDB[title.TMDBID] {
			continue
		}
		if watchedSet[strings.ToLower(title.Name)] {
			log.Printf("[metadata] AI rec %q: skipping (user already watched)", title.Name)
			continue
		}
		seenTMDB[title.TMDBID] = true

		rank++
		items = append(items, models.TrendingItem{
			Rank:  rank,
			Title: *title,
		})
	}

	if len(items) == 0 {
		return nil, fmt.Errorf("no recommendations could be resolved to TMDB titles")
	}

	log.Printf("[metadata] AI recommendations resolved user=%s count=%d", userID, len(items))
	return items, nil
}

// GetAISimilar generates recommendations similar to a specific title using the configured AI provider.
func (s *Service) GetAISimilar(ctx context.Context, seedTitle string, mediaType string) ([]models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	language := ""
	if s.client != nil {
		language = s.client.language
	}
	providerLabel := s.ai.providerLabel()
	cacheID := cacheKey("ai", s.ai.provider, s.ai.cacheModelKey(), "similar", mediaType, seedTitle, language)
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		log.Printf("[metadata] AI similar cache hit seed=%q count=%d", seedTitle, len(cached))
		return cached, nil
	}

	value, err := s.ai.singleflight(ctx, cacheID, func(fetchCtx context.Context) (any, error) {
		var cached []models.TrendingItem
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
			return cached, nil
		}
		return s.fetchAISimilarRecommendations(fetchCtx, seedTitle, mediaType, providerLabel, cacheID)
	})
	if err != nil {
		return nil, err
	}
	items, _ := value.([]models.TrendingItem)
	return items, nil
}

func (s *Service) fetchAISimilarRecommendations(ctx context.Context, seedTitle, mediaType, providerLabel, cacheID string) ([]models.TrendingItem, error) {
	recs, err := s.ai.getSimilarRecommendations(ctx, seedTitle, mediaType)
	if err != nil {
		return nil, fmt.Errorf("%s similar: %w", providerLabel, err)
	}

	log.Printf("[metadata] %s returned %d similar recs for %q", providerLabel, len(recs), seedTitle)

	var items []models.TrendingItem
	seenTMDB := make(map[int64]bool)
	seedLower := strings.ToLower(seedTitle)
	rank := 0
	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}

		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil || title == nil {
			continue
		}

		if seenTMDB[title.TMDBID] || strings.ToLower(title.Name) == seedLower {
			continue
		}
		seenTMDB[title.TMDBID] = true

		rank++
		items = append(items, models.TrendingItem{
			Rank:  rank,
			Title: *title,
		})
	}

	if len(items) == 0 {
		return nil, fmt.Errorf("no similar titles could be resolved")
	}

	if err := s.cache.set(cacheID, items); err != nil {
		log.Printf("[metadata] failed to cache AI similar: %v", err)
	}

	return items, nil
}

// GetAICustomRecommendations generates recommendations from a free-text user query using the configured AI provider.
// AIConfigured reports whether an AI provider is configured, so clients can offer
// AI-powered features (the Search page's AI mode) only when they will work.
func (s *Service) AIConfigured() bool {
	return s.ai != nil && s.ai.isConfigured()
}

func (s *Service) GetAICustomRecommendations(ctx context.Context, query string) ([]models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	language := ""
	if s.client != nil {
		language = s.client.language
	}
	providerLabel := s.ai.providerLabel()
	cacheID := cacheKey("ai", s.ai.provider, s.ai.cacheModelKey(), "custom", fmt.Sprintf("%x", sha1.Sum([]byte(strings.ToLower(strings.TrimSpace(query))))), language)
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		log.Printf("[metadata] AI custom cache hit query=%q count=%d", query, len(cached))
		return cached, nil
	}

	value, err := s.ai.singleflight(ctx, cacheID, func(fetchCtx context.Context) (any, error) {
		var cached []models.TrendingItem
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
			return cached, nil
		}
		return s.fetchAICustomRecommendations(fetchCtx, query, providerLabel, cacheID)
	})
	if err != nil {
		return nil, err
	}
	items, _ := value.([]models.TrendingItem)
	return items, nil
}

func (s *Service) fetchAICustomRecommendations(ctx context.Context, query, providerLabel, cacheID string) ([]models.TrendingItem, error) {
	recs, err := s.ai.getCustomRecommendations(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%s custom: %w", providerLabel, err)
	}

	log.Printf("[metadata] %s returned %d custom recs for query=%q", providerLabel, len(recs), query)

	var items []models.TrendingItem
	seenTMDB := make(map[int64]bool)
	rank := 0
	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}

		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil || title == nil {
			continue
		}

		if seenTMDB[title.TMDBID] {
			continue
		}
		seenTMDB[title.TMDBID] = true

		rank++
		items = append(items, models.TrendingItem{
			Rank:  rank,
			Title: *title,
		})
	}

	if len(items) == 0 {
		return nil, fmt.Errorf("no custom recommendations could be resolved")
	}

	if err := s.cache.set(cacheID, items); err != nil {
		log.Printf("[metadata] failed to cache AI custom: %v", err)
	}

	return items, nil
}

// GetAISurprise returns a single random movie/show recommendation via the configured AI provider.
// Not cached — each call produces a different result.
func (s *Service) GetAISurprise(ctx context.Context, decade, mediaType string) (*models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	providerLabel := s.ai.providerLabel()
	recs, err := s.ai.getSurpriseRecommendation(ctx, decade, mediaType)
	if err != nil {
		return nil, fmt.Errorf("%s surprise: %w", providerLabel, err)
	}

	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}
		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil || title == nil {
			continue
		}
		return &models.TrendingItem{Rank: 1, Title: *title}, nil
	}

	return nil, fmt.Errorf("surprise recommendation could not be resolved")
}

// PersonDetails retrieves detailed information about a person and their filmography
func (s *Service) PersonDetails(ctx context.Context, personID int64) (*models.PersonDetails, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}

	if personID <= 0 {
		return nil, fmt.Errorf("person id required")
	}

	// Check cache first
	cacheID := cacheKey("tmdb", "person", "details", s.tmdb.language, fmt.Sprintf("%d", personID))
	var cached models.PersonDetails
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		log.Printf("[metadata] person details cache hit personId=%d filmography=%d", personID, len(cached.Filmography))
		return &cached, nil
	}

	// Fetch person details
	person, err := s.tmdb.fetchPersonDetails(ctx, personID)
	if err != nil {
		log.Printf("[metadata] person details fetch failed personId=%d: %v", personID, err)
		return nil, err
	}

	// Fetch combined credits (filmography)
	filmography, err := s.tmdb.fetchPersonCombinedCredits(ctx, personID)
	if err != nil {
		log.Printf("[metadata] person credits fetch failed personId=%d: %v", personID, err)
		// Don't fail completely - return person details without filmography
		filmography = []models.Title{}
	}

	// Apply bio mention bonus - titles mentioned in biography get a boost
	if person.Biography != "" && len(filmography) > 0 {
		filmography = applyBioMentionBonus(person.Biography, filmography)
	}

	result := &models.PersonDetails{
		Person:      *person,
		Filmography: filmography,
	}

	// Cache the result
	if err := s.cache.set(cacheID, result); err != nil {
		log.Printf("[metadata] failed to cache person details: %v", err)
	}

	log.Printf("[metadata] person details fetch success personId=%d name=%q filmography=%d", personID, person.Name, len(filmography))
	return result, nil
}

// applyBioMentionBonus boosts filmography entries that are mentioned in the person's biography.
// This helps surface notable works that TMDB editors have highlighted.
func applyBioMentionBonus(biography string, filmography []models.Title) []models.Title {
	// Normalize biography for matching (lowercase)
	bioLower := strings.ToLower(biography)

	// Apply bonus to titles mentioned in bio
	boostedCount := 0
	for i := range filmography {
		title := &filmography[i]
		normalizedTitle := normalizeTitleForBioMatch(title.Name)

		// Check if the normalized title appears in the biography
		if normalizedTitle != "" && strings.Contains(bioLower, strings.ToLower(normalizedTitle)) {
			oldScore := title.Popularity
			// Apply 1.5x bonus for bio mentions
			title.Popularity *= 1.5
			log.Printf("[metadata] bio bonus: %q matched, score %.1f -> %.1f", title.Name, oldScore, title.Popularity)
			boostedCount++
		}
	}
	log.Printf("[metadata] bio bonus applied to %d/%d titles", boostedCount, len(filmography))

	// Re-sort by updated popularity scores
	sort.Slice(filmography, func(i, j int) bool {
		return filmography[i].Popularity > filmography[j].Popularity
	})

	return filmography
}

// normalizeTitleForBioMatch strips common articles and prepares title for bio matching.
// Returns empty string if title is too short or generic to match reliably.
func normalizeTitleForBioMatch(title string) string {
	// Strip leading articles
	normalized := strings.TrimSpace(title)
	for _, article := range []string{"The ", "A ", "An "} {
		if strings.HasPrefix(normalized, article) {
			normalized = strings.TrimPrefix(normalized, article)
			break
		}
	}

	// Skip very short titles (too likely to false match)
	if len(normalized) < 4 {
		return ""
	}

	return normalized
}

// movieDetailsInternal is the shared implementation for MovieInfo and MovieDetails.
func (s *Service) movieDetailsInternal(ctx context.Context, req models.MovieDetailsQuery, includeRatings bool) (*models.Title, error) {
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}

	metadataTracef("[metadata] movie details request titleId=%q name=%q year=%d tvdbId=%d tmdbId=%d imdbId=%s",
		strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, req.TVDBID, req.TMDBID, strings.TrimSpace(req.IMDBID))
	// A "tmdb:movie:N" title ID carries the TMDB ID; read it whether or not TVDB
	// is configured, otherwise a TVDB setup with only titleId has no ID to resolve.
	// Only the prefixed form: a bare number may be a TVDB ID here.
	if req.TMDBID <= 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.TitleID)), "tmdb:") {
		req.TMDBID = parseTMDBIDFromTitleID(req.TitleID)
	}
	// A stored TVDB identifier is still useful for cross-provider matching, but it
	// must not force a TVDB request when the provider itself is disabled.
	if !s.client.isConfigured() {
		if req.TMDBID <= 0 {
			req.TMDBID = parseTMDBIDFromTitleID(req.TitleID)
		}
		if req.TMDBID <= 0 && strings.TrimSpace(req.IMDBID) != "" && s.tmdb != nil && s.tmdb.isConfigured() {
			if tmdbID, err := s.tmdb.findMovieByIMDBID(ctx, req.IMDBID); err == nil {
				req.TMDBID = tmdbID
			}
		}
		if req.TMDBID <= 0 && strings.TrimSpace(req.Name) != "" {
			req.TMDBID = s.resolveTMDBMovieByTitleYear(ctx, req.Name, req.Year)
		}
		if req.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
			return s.getMovieDetailsFromTMDB(ctx, req)
		}
		// Preserve access to an existing TVDB cache entry when TMDB is not
		// configured. A cache miss will still fail without making a network call.
	}

	// Try to resolve TVDB ID
	tvdbID := req.TVDBID

	// If no TVDB ID, try to parse from TitleID
	if tvdbID <= 0 {
		tvdbID = parseTVDBIDFromTitleID(req.TitleID)
	}

	// If still no TVDB ID, try TMDB or search
	if tvdbID <= 0 {
		// Check if we have a cached TMDB→TVDB ID mapping
		if req.TMDBID > 0 {
			cacheID := cacheKey("tvdb", "resolve", "movie", "tmdb", fmt.Sprintf("%d", req.TMDBID))
			var cachedTVDBID int64
			if ok, _ := s.cache.get(cacheID, &cachedTVDBID); ok && cachedTVDBID > 0 {
				tvdbID = cachedTVDBID
				metadataTracef("[metadata] movie tmdb→tvdb resolution cache hit tmdbId=%d → tvdbId=%d", req.TMDBID, tvdbID)
			}
		}

		if tvdbID <= 0 && req.TMDBID > 0 {
			// Try to find TVDB ID from TMDB ID via search
			// This is a fallback - we'll just use what we have
			metadataTracef("[metadata] movie has TMDB ID but no TVDB ID, will attempt search tmdbId=%d", req.TMDBID)
		}

		// Try search if we have a name
		if tvdbID <= 0 && strings.TrimSpace(req.Name) != "" {
			remoteID := strings.TrimSpace(req.IMDBID)
			results, err := s.searchTVDBMovie(req.Name, req.Year, remoteID)
			if err != nil {
				log.Printf("[metadata] movie tvdb search error name=%q year=%d err=%v", req.Name, req.Year, err)
			} else if len(results) == 0 {
				metadataTracef("[metadata] movie tvdb search returned 0 results name=%q year=%d", req.Name, req.Year)
				// Fallback: retry without year constraint
				if req.Year > 0 {
					metadataTracef("[metadata] movie tvdb search retrying without year name=%q", req.Name)
					results, err = s.searchTVDBMovie(req.Name, 0, remoteID)
					if err != nil {
						log.Printf("[metadata] movie tvdb search (no year) error name=%q err=%v", req.Name, err)
					} else if len(results) > 0 {
						metadataTracef("[metadata] movie tvdb search (no year) found %d results name=%q", len(results), req.Name)
					}
				}
			}
			// Process results if we have any
			if err == nil && len(results) > 0 {
				result, ok := selectMovieDetailsTVDBSearchResult(req, results)
				if !ok {
					log.Printf("[metadata] movie tvdb search rejected nonmatching results name=%q year=%d imdbId=%q firstResultName=%q", req.Name, req.Year, req.IMDBID, results[0].Name)
				} else if result.TVDBID == "" {
					log.Printf("[metadata] movie tvdb search result has no tvdb_id name=%q year=%d firstResultName=%q", req.Name, req.Year, result.Name)
				} else if id, err := strconv.ParseInt(result.TVDBID, 10, 64); err != nil {
					log.Printf("[metadata] movie tvdb search result has invalid tvdb_id name=%q year=%d tvdbId=%q err=%v", req.Name, req.Year, result.TVDBID, err)
				} else {
					tvdbID = id
					metadataTracef("[metadata] movie search found tvdbId=%d name=%q year=%d", tvdbID, req.Name, req.Year)

					// Cache the TMDB→TVDB ID mapping if we have a TMDB ID
					if req.TMDBID > 0 {
						cacheID := cacheKey("tvdb", "resolve", "movie", "tmdb", fmt.Sprintf("%d", req.TMDBID))
						_ = s.cache.set(cacheID, id)
					}
				}
			}
		}
	}

	if tvdbID <= 0 {
		metadataTracef("[metadata] movie details unable to resolve tvdb id titleId=%q name=%q year=%d", req.TitleID, req.Name, req.Year)

		// If we have a TMDB ID but no TVDB ID, try to use TMDB directly as a fallback
		if req.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
			metadataTracef("[metadata] attempting to use TMDB directly for movie details tmdbId=%d", req.TMDBID)
			return s.getMovieDetailsFromTMDB(ctx, req)
		}
		if strings.TrimSpace(req.Name) != "" && s.tmdb != nil && s.tmdb.isConfigured() {
			if tmdbID := s.resolveTMDBMovieByTitleYear(ctx, req.Name, req.Year); tmdbID > 0 {
				req.TMDBID = tmdbID
				metadataTracef("[metadata] resolved movie details via TMDB title/year fallback tmdbId=%d name=%q year=%d", tmdbID, req.Name, req.Year)
				return s.getMovieDetailsFromTMDB(ctx, req)
			}
		}

		return nil, fmt.Errorf("unable to resolve tvdb id for movie and no tmdb fallback available")
	}

	// Check cache.
	cacheID := cacheKey("tvdb", "movie", "details", "v6", s.client.language, strconv.FormatInt(tvdbID, 10))
	var cached models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok && cached.ID != "" {
		metadataTracef("[metadata] movie details cache hit tvdbId=%d lang=%s", tvdbID, s.client.language)

		// Older cache entries may predate TMDB artwork/runtime hydration. Refresh them on the fly.
		if (cached.Poster == nil || cached.Backdrop == nil || cached.RuntimeMinutes == 0) && s.maybeHydrateMovieArtworkFromTMDB(ctx, &cached, req) {
			_ = s.cache.set(cacheID, cached)
		}
		if len(cached.Releases) == 0 && s.enrichMovieReleases(ctx, &cached, cached.TMDBID) {
			_ = s.cache.set(cacheID, cached)
		} else {
			s.ensureMovieReleasePointers(&cached)
		}

		// Enrich with credits if missing
		tmdbIDForCredits := cached.TMDBID
		if tmdbIDForCredits == 0 {
			tmdbIDForCredits = req.TMDBID
		}
		if creditsNeedRefresh(cached.Credits) && tmdbIDForCredits > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
			if credits, err := s.cachedFetchCredits(ctx, "movie", tmdbIDForCredits); err == nil && creditsImprove(cached.Credits, credits) {
				cached.Credits = credits
				metadataTracef("[metadata] credits added to cached movie: %d cast members tmdbId=%d", len(credits.Cast), tmdbIDForCredits)
				_ = s.cache.set(cacheID, cached)
			}
		}

		// Enrich cached movie details with the current TMDB image payload. In
		// particular, older details cache entries do not contain alternate posters.
		tmdbIDForImages := cached.TMDBID
		if tmdbIDForImages == 0 {
			tmdbIDForImages = req.TMDBID
		}
		shouldRefreshImages := len(cached.Posters) == 0 || cached.Logo == nil
		if !shouldRefreshImages && s.tmdb != nil && s.tmdb.isConfigured() {
			shouldRefreshImages = s.tmdb.isWhiteOnlySVGURL(ctx, cached.Logo.URL)
		}
		if shouldRefreshImages && tmdbIDForImages > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
			if images, err := s.cachedFetchImages(ctx, "movie", tmdbIDForImages); err == nil && images != nil {
				if applyTMDBImagesToTitle(&cached, images) {
					metadataTracef("[metadata] artwork added to cached movie tmdbId=%d posters=%d", tmdbIDForImages, len(cached.Posters))
					_ = s.cache.set(cacheID, cached)
				}
			}
		}

		// If cached data doesn't have genres, they'll be fetched on next fresh fetch
		// (Movies get genres from the movieDetails call which has them inline)

		imdbIDForRatings := cached.IMDBID
		if imdbIDForRatings == "" {
			imdbIDForRatings = req.IMDBID
		}
		if imdbIDForRatings != "" && s.mdblist != nil && s.mdblist.IsEnabled() {
			if ratings, err := s.getMDBListDisplayRatings(ctx, imdbIDForRatings, "movie", 3*time.Second); err != nil {
				log.Printf("[metadata] failed to hydrate cached movie ratings imdbId=%s: %v", imdbIDForRatings, err)
			} else {
				cached.Ratings = ratings
			}
		}

		return &cached, nil
	}

	metadataTracef("[metadata] movie details fetch tvdbId=%d", tvdbID)

	// Fetch movie details from TVDB
	base, err := s.getTVDBMovieDetails(tvdbID)
	if err != nil {
		log.Printf("[metadata] movie details tvdb fetch error tvdbId=%d err=%v", tvdbID, err)

		// If TVDB fails for this movie but we have a TMDB identifier configured,
		// fall back to TMDB so continue watching cards still get imagery.
		if req.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
			metadataTracef("[metadata] using TMDB fallback for movie tvdbId=%d tmdbId=%d", tvdbID, req.TMDBID)
			return s.getMovieDetailsFromTMDB(ctx, req)
		}

		return nil, fmt.Errorf("failed to fetch movie details: %w", err)
	}

	// Fetch translations
	translatedName := base.Name
	translatedOverview := base.Overview
	gotTranslatedOverview := false

	if translation, err := s.cachedMovieTranslations(tvdbID, s.client.language); err == nil && translation != nil {
		if strings.TrimSpace(translation.Name) != "" {
			translatedName = translation.Name
			metadataTracef("[metadata] using translated movie name tvdbId=%d lang=%s name=%q", tvdbID, s.client.language, translation.Name)
		}
		if strings.TrimSpace(translation.Overview) != "" {
			translatedOverview = translation.Overview
			gotTranslatedOverview = true
		}
	} else if err != nil {
		log.Printf("[metadata] failed to fetch movie translations tvdbId=%d lang=%s err=%v", tvdbID, s.client.language, err)
	}

	// If TVDB didn't provide a translated overview, try TMDB which often has better translations
	tmdbIDForOverview := req.TMDBID
	if !gotTranslatedOverview && s.tmdb != nil && s.tmdb.isConfigured() {
		if tmdbIDForOverview <= 0 {
			// We may not have the TMDB ID yet — try to get it from extended data below.
			// For now, skip and let the hydration step handle it.
			log.Printf("[metadata] no translated overview from TVDB and no TMDB ID yet tvdbId=%d lang=%s", tvdbID, s.client.language)
		} else {
			if tmdbMovie, err := s.tmdb.movieDetails(ctx, tmdbIDForOverview); err == nil && tmdbMovie != nil && strings.TrimSpace(tmdbMovie.Overview) != "" {
				translatedOverview = tmdbMovie.Overview
				metadataTracef("[metadata] using TMDB overview fallback for movie tvdbId=%d tmdbId=%d lang=%s", tvdbID, tmdbIDForOverview, s.tmdb.language)
			}
		}
	}

	finalName := strings.TrimSpace(firstNonEmpty(translatedName, base.Name, req.Name))
	finalOverview := strings.TrimSpace(firstNonEmpty(translatedOverview, base.Overview))

	movieTitle := models.Title{
		ID:        fmt.Sprintf("tvdb:movie:%d", tvdbID),
		Name:      finalName,
		Overview:  finalOverview,
		Year:      int(base.Year),
		Language:  s.client.language,
		MediaType: "movie",
		TVDBID:    tvdbID,
	}

	metadataTracef("[metadata] movie title constructed tvdbId=%d finalName=%q translatedName=%q baseName=%q", tvdbID, finalName, translatedName, base.Name)

	var extended *tvdbMovieExtendedData
	if ext, err := s.cachedMovieExtended(tvdbID, []string{"artwork"}); err == nil {
		extended = &ext
		applyTVDBArtworks(&movieTitle, ext.Artworks)
		if movieTitle.Backdrop == nil {
			metadataTracef("[metadata] no movie backdrop from TVDB artworks tvdbId=%d name=%q", tvdbID, finalName)
		}
		if movieTitle.Poster == nil {
			metadataTracef("[metadata] no movie poster from TVDB artworks tvdbId=%d name=%q", tvdbID, finalName)
		}
	} else {
		log.Printf("[metadata] movie artworks fetch failed from TVDB tvdbId=%d err=%v, will try TMDB", tvdbID, err)
	}

	// Get extended data for remote IDs (reuse earlier fetch when possible)
	if extended == nil {
		if ext, err := s.cachedMovieExtended(tvdbID, []string{}); err == nil {
			extended = &ext
		} else {
			log.Printf("[metadata] movie extended fetch failed tvdbId=%d err=%v", tvdbID, err)
		}
	}
	if extended != nil {
		// Extract external IDs from remote IDs
		for _, remote := range extended.RemoteIDs {
			id := strings.TrimSpace(remote.ID)
			if id == "" {
				continue
			}
			lower := strings.ToLower(remote.SourceName)
			switch {
			case strings.Contains(lower, "imdb"):
				movieTitle.IMDBID = id
				metadataTracef("[metadata] movie imdb id found tvdbId=%d imdbId=%s", tvdbID, id)
			case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
				if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
					movieTitle.TMDBID = tmdbID
				}
			}
		}
	}

	// Override with request IDs if provided (more reliable)
	if req.IMDBID != "" {
		movieTitle.IMDBID = req.IMDBID
	}
	if req.TMDBID > 0 {
		movieTitle.TMDBID = req.TMDBID
	}

	// If TVDB didn't provide a translated overview and we now have a TMDB ID (resolved from extended data), try TMDB
	if !gotTranslatedOverview && tmdbIDForOverview <= 0 && movieTitle.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if tmdbMovie, err := s.tmdb.movieDetails(ctx, movieTitle.TMDBID); err == nil && tmdbMovie != nil && strings.TrimSpace(tmdbMovie.Overview) != "" {
			movieTitle.Overview = tmdbMovie.Overview
			metadataTracef("[metadata] using TMDB overview fallback (late resolve) for movie tvdbId=%d tmdbId=%d", tvdbID, movieTitle.TMDBID)
		}
	}

	// If TVDB didn't provide images or runtime, try TMDB as fallback now that we have remote IDs.
	if movieTitle.Poster == nil || movieTitle.Backdrop == nil || movieTitle.RuntimeMinutes == 0 {
		_ = s.maybeHydrateMovieArtworkFromTMDB(ctx, &movieTitle, req)
	}

	// Fetch releases, ratings, credits, and images concurrently — each writes to
	// independent fields on movieTitle so no mutex is needed.
	tmdbIDForEnrichment := movieTitle.TMDBID
	if tmdbIDForEnrichment == 0 {
		tmdbIDForEnrichment = req.TMDBID
	}
	imdbIDForRatings := movieTitle.IMDBID
	if imdbIDForRatings == "" {
		imdbIDForRatings = req.IMDBID
	}

	var enrichWg sync.WaitGroup

	// 1. Release dates (TMDB)
	enrichWg.Add(1)
	go func() {
		defer enrichWg.Done()
		if s.enrichMovieReleases(ctx, &movieTitle, tmdbIDForEnrichment) && len(movieTitle.Releases) > 0 {
			metadataTracef("[metadata] movie release windows set tvdbId=%d tmdbId=%d releases=%d", tvdbID, tmdbIDForEnrichment, len(movieTitle.Releases))
		}
	}()

	// 2. MDBList ratings. Prefer the disk-persisted ratings cache; only fall
	// back to the API when needed.
	if includeRatings && imdbIDForRatings != "" && s.mdblist != nil && s.mdblist.IsEnabled() {
		enrichWg.Add(1)
		go func() {
			defer enrichWg.Done()
			if ratings, err := s.getMDBListDisplayRatings(ctx, imdbIDForRatings, "movie", 3*time.Second); err != nil {
				log.Printf("[metadata] error fetching ratings for movie imdbId=%s: %v", imdbIDForRatings, err)
			} else if len(ratings) > 0 {
				movieTitle.Ratings = ratings
				metadataTracef("[metadata] fetched %d ratings for movie imdbId=%s", len(ratings), imdbIDForRatings)
			}
		}()
	}

	// 3. Cast credits (TMDB)
	if tmdbIDForEnrichment > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		enrichWg.Add(1)
		go func() {
			defer enrichWg.Done()
			if credits, err := s.cachedFetchCredits(ctx, "movie", tmdbIDForEnrichment); err == nil && credits != nil && len(credits.Cast) > 0 {
				movieTitle.Credits = credits
				metadataTracef("[metadata] fetched %d cast members for movie tmdbId=%d", len(credits.Cast), tmdbIDForEnrichment)
			} else if err != nil {
				log.Printf("[metadata] failed to fetch credits for movie tmdbId=%d: %v", tmdbIDForEnrichment, err)
			}
		}()
	}

	// 4. Logo and clean artwork variants (TMDB)
	if tmdbIDForEnrichment > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		enrichWg.Add(1)
		go func() {
			defer enrichWg.Done()
			if images, err := s.cachedFetchImages(ctx, "movie", tmdbIDForEnrichment); err == nil && images != nil {
				if images.Logo != nil {
					movieTitle.Logo = images.Logo
					metadataTracef("[metadata] fetched logo for movie tmdbId=%d", tmdbIDForEnrichment)
				}
				if images.TextPoster != nil {
					movieTitle.TextPoster = images.TextPoster
				}
				if images.TextlessPoster != nil {
					if movieTitle.TextPoster == nil {
						movieTitle.TextPoster = movieTitle.Poster // Fallback: preserve original
					}
					movieTitle.Poster = images.TextlessPoster
					metadataTracef("[metadata] textless poster applied to movie tmdbId=%d", tmdbIDForEnrichment)
				}
				movieTitle.Posters = mergeRankedPosters(movieTitle.Posters, images.Posters, movieTitle.Poster)
				if images.TextBackdrop != nil {
					movieTitle.TextBackdrop = images.TextBackdrop
				}
				if images.TextlessBackdrop != nil {
					if movieTitle.TextBackdrop == nil {
						movieTitle.TextBackdrop = movieTitle.Backdrop // Fallback: preserve original
					}
					movieTitle.Backdrop = images.TextlessBackdrop
					metadataTracef("[metadata] textless backdrop applied to movie tmdbId=%d", tmdbIDForEnrichment)
				}
				movieTitle.Backdrops = mergeRankedBackdrops(movieTitle.Backdrops, images.Backdrops, movieTitle.Backdrop, movieTitle.TextBackdrop)
			} else if err != nil {
				log.Printf("[metadata] failed to fetch images for movie tmdbId=%d: %v", tmdbIDForEnrichment, err)
			}
		}()
	}

	enrichWg.Wait()

	// Cache the result
	_ = s.cache.set(cacheID, movieTitle)

	metadataTracef("[metadata] movie details complete tvdbId=%d name=%q", tvdbID, finalName)

	return &movieTitle, nil
}

func (s *Service) maybeHydrateMovieArtworkFromTMDB(ctx context.Context, title *models.Title, req models.MovieDetailsQuery) bool {
	if title == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}

	tmdbID := req.TMDBID
	if tmdbID <= 0 {
		tmdbID = title.TMDBID
	}
	if tmdbID <= 0 {
		return false
	}

	metadataTracef("[metadata] fetching movie images from TMDB as fallback tmdbId=%d", tmdbID)

	tmdbMovie, err := s.tmdb.movieDetails(ctx, tmdbID)
	if err != nil || tmdbMovie == nil {
		log.Printf("[metadata] TMDB fallback failed for movie tmdbId=%d err=%v", tmdbID, err)
		return false
	}

	updated := false
	if title.Poster == nil && tmdbMovie.Poster != nil {
		title.Poster = tmdbMovie.Poster
		metadataTracef("[metadata] using TMDB poster for movie tmdbId=%d", tmdbID)
		updated = true
	}
	if title.Backdrop == nil && tmdbMovie.Backdrop != nil {
		title.Backdrop = tmdbMovie.Backdrop
		metadataTracef("[metadata] using TMDB backdrop for movie tmdbId=%d", tmdbID)
		updated = true
	}
	if title.IMDBID == "" && tmdbMovie.IMDBID != "" {
		title.IMDBID = tmdbMovie.IMDBID
		metadataTracef("[metadata] using TMDB IMDB ID for movie tmdbId=%d imdbId=%s", tmdbID, tmdbMovie.IMDBID)
		updated = true
	}
	if title.Name == "" && tmdbMovie.Name != "" {
		title.Name = tmdbMovie.Name
		updated = true
	}
	if title.OriginalName == "" && tmdbMovie.OriginalName != "" {
		title.OriginalName = tmdbMovie.OriginalName
		updated = true
	}
	if title.Year == 0 && tmdbMovie.Year > 0 {
		title.Year = tmdbMovie.Year
		updated = true
	}
	if title.RuntimeMinutes == 0 && tmdbMovie.RuntimeMinutes > 0 {
		title.RuntimeMinutes = tmdbMovie.RuntimeMinutes
		metadataTracef("[metadata] using TMDB runtime for movie tmdbId=%d runtime=%d", tmdbID, tmdbMovie.RuntimeMinutes)
		updated = true
	}
	if title.Collection == nil && tmdbMovie.Collection != nil {
		title.Collection = tmdbMovie.Collection
		metadataTracef("[metadata] using TMDB collection for movie tmdbId=%d collection=%q collectionId=%d", tmdbID, tmdbMovie.Collection.Name, tmdbMovie.Collection.ID)
		updated = true
	}
	if len(title.Genres) == 0 && len(tmdbMovie.Genres) > 0 {
		title.Genres = tmdbMovie.Genres
		metadataTracef("[metadata] using TMDB genres for movie tmdbId=%d genres=%v", tmdbID, tmdbMovie.Genres)
		updated = true
	}

	return updated
}

// maybeHydrateOverviewFromTMDB fills in the overview from TMDB when the TVDB
// translation didn't provide one in the user's language. The TMDB movieDetails
// result is cached, so repeated calls for the same ID are essentially free.
func (s *Service) maybeHydrateOverviewFromTMDB(ctx context.Context, title *models.Title, tmdbID int64) {
	if title == nil || s.tmdb == nil || !s.tmdb.isConfigured() || tmdbID <= 0 {
		return
	}
	tmdbMovie, err := s.tmdb.movieDetails(ctx, tmdbID)
	if err != nil || tmdbMovie == nil {
		return
	}
	tmdbOverview := strings.TrimSpace(tmdbMovie.Overview)
	if tmdbOverview != "" && tmdbOverview != strings.TrimSpace(title.Overview) {
		title.Overview = tmdbOverview
		metadataTracef("[metadata] hydrated overview from TMDB for tmdbId=%d", tmdbID)
	}
}

// cachedReleasesWithCert is the cached structure for movie releases including certification
type cachedReleasesWithCert struct {
	Releases      []models.Release `json:"releases"`
	Certification string           `json:"certification"`
}

func (s *Service) enrichMovieReleases(ctx context.Context, title *models.Title, tmdbID int64) bool {
	if title == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}

	// Use v2 cache key to include certification
	cacheID := cacheKey("tmdb", "movie", "releases", "v3", strconv.FormatInt(tmdbID, 10))
	var cached cachedReleasesWithCert
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		// Negative cache hit: TMDB had no release data for this movie; don't retry.
		if len(cached.Releases) == 0 {
			if strings.EqualFold(title.MediaType, "movie") && strings.TrimSpace(title.Status) == "" {
				title.Status = models.MovieReleaseStatusUnknown
			}
			return false
		}
		title.Releases = append([]models.Release(nil), cached.Releases...)
		title.Certification = cached.Certification
		s.ensureMovieReleasePointers(title)
		return true
	}

	result, err := s.fetchMovieReleasesWithCert(ctx, tmdbID)
	if err != nil || len(result.Releases) == 0 {
		if err != nil {
			log.Printf("[metadata] WARN: tmdb release dates fetch failed tmdbId=%d err=%v", tmdbID, err)
		} else {
			// No release data on TMDB; negatively cache so we don't retry on every enrichment cycle.
			_ = s.cache.set(cacheID, cachedReleasesWithCert{})
		}
		if strings.EqualFold(title.MediaType, "movie") && strings.TrimSpace(title.Status) == "" {
			title.Status = models.MovieReleaseStatusUnknown
		}
		return false
	}

	title.Releases = append([]models.Release(nil), result.Releases...)
	title.Certification = result.Certification
	s.ensureMovieReleasePointers(title)
	_ = s.cache.set(cacheID, cachedReleasesWithCert{
		Releases:      title.Releases,
		Certification: title.Certification,
	})

	return true
}

// fetchMovieReleasesWithCert reads release dates through the cached, deduped
// movie details request, which appends release_dates and stores them under the
// releases cache key. Only a details cache hit (which does not refresh the
// releases entry) falls back to the standalone release_dates endpoint.
func (s *Service) fetchMovieReleasesWithCert(ctx context.Context, tmdbID int64) (*movieReleaseDatesResult, error) {
	if s.tmdb.cache != nil {
		cacheID := cacheKey("tmdb", "movie", "releases", "v3", strconv.FormatInt(tmdbID, 10))
		if _, err := s.tmdb.movieDetails(ctx, tmdbID); err == nil {
			var cached cachedReleasesWithCert
			if ok, _ := s.tmdb.cache.get(cacheID, &cached); ok {
				return &movieReleaseDatesResult{Releases: cached.Releases, Certification: cached.Certification}, nil
			}
		} else if ctx.Err() != nil || isTMDBNotFound(err) {
			return nil, err
		}
	}
	return s.tmdb.movieReleaseDatesWithCert(ctx, tmdbID)
}

// enrichTVContentRating fetches and sets the TV content rating for a series
func (s *Service) enrichTVContentRating(ctx context.Context, title *models.Title, tmdbID int64) bool {
	if title == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	if title.Certification != "" {
		return false // Already has a rating
	}

	cacheID := cacheKey("tmdb", "tv", "content_rating", "v1", strconv.FormatInt(tmdbID, 10))
	var cached string
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		title.Certification = cached
		return cached != ""
	}

	// The cached series details request appends content_ratings.
	var rating string
	if details, err := s.tmdb.seriesDetails(ctx, tmdbID); err == nil && details != nil {
		rating = details.Certification
	} else {
		log.Printf("[metadata] WARN: tmdb tv content rating fetch failed tmdbId=%d err=%v", tmdbID, err)
		return false
	}

	title.Certification = rating
	_ = s.cache.set(cacheID, rating)

	return rating != ""
}

// enrichTitleCertification populates a single title's certification (content
// rating) when it is missing, resolving the TMDB ID from an IMDB ID if needed.
func (s *Service) enrichTitleCertification(ctx context.Context, title *models.Title) {
	if title == nil || title.Certification != "" {
		return
	}

	mediaType := strings.ToLower(title.MediaType)
	tmdbID := title.TMDBID

	if mediaType == "movie" {
		if tmdbID <= 0 && title.IMDBID != "" {
			tmdbID = s.getTMDBIDForIMDB(ctx, title.IMDBID)
		}
		if tmdbID > 0 {
			s.enrichMovieReleases(ctx, title, tmdbID)
		}
	} else {
		if tmdbID <= 0 && title.IMDBID != "" {
			tmdbID = s.getTMDBIDForIMDBTV(ctx, title.IMDBID)
		}
		if tmdbID > 0 {
			s.enrichTVContentRating(ctx, title, tmdbID)
		}
	}
}

// EnrichSearchCertifications adds certification (content rating) data to search results.
// It resolves TMDB IDs and fetches certifications concurrently using existing enrichment functions.
func (s *Service) EnrichSearchCertifications(ctx context.Context, results []models.SearchResult) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range results {
		if results[i].Title.Certification != "" {
			continue // Already has a rating
		}

		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichTitleCertification(ctx, &results[idx].Title)
		}(i)
	}
	wg.Wait()
}

// EnrichTrendingCertifications adds certification data to a slice of trending
// items, fetching missing ratings concurrently. Used by kids-profile filtering
// so list/shelf endpoints can be filtered by content rating.
func (s *Service) EnrichTrendingCertifications(ctx context.Context, items []models.TrendingItem) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range items {
		if items[i].Title.Certification != "" {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichTitleCertification(ctx, &items[idx].Title)
		}(i)
	}
	wg.Wait()
}

// EnrichTitleCertifications adds certification data to a slice of titles,
// fetching missing ratings concurrently. Used by kids-profile filtering.
func (s *Service) EnrichTitleCertifications(ctx context.Context, titles []models.Title) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range titles {
		if titles[i].Certification != "" {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichTitleCertification(ctx, &titles[idx])
		}(i)
	}
	wg.Wait()
}

func (s *Service) ensureMovieReleasePointers(title *models.Title) {
	if title == nil {
		return
	}

	if len(title.Releases) == 0 {
		title.Theatrical = nil
		title.HomeRelease = nil
		if strings.EqualFold(title.MediaType, "movie") && strings.TrimSpace(title.Status) == "" {
			title.Status = models.MovieReleaseStatusUnknown
		}
		return
	}

	var (
		bestTheatricalIdx = -1
		bestTheatricalTS  time.Time
		bestTheatricalPri = math.MaxInt32

		bestHomeIdx = -1
		bestHomeTS  time.Time
		bestHomePri = math.MaxInt32
	)
	now := time.Now()

	for i := range title.Releases {
		release := &title.Releases[i]
		release.Primary = false
		releaseType := strings.ToLower(strings.TrimSpace(release.Type))
		ts, ok := parseReleaseTime(release.Date)
		if !ok {
			continue
		}

		switch releaseType {
		case "theatrical", "theatricallimited", "premiere":
			priority := theatricalReleasePriority(releaseType)
			if priority < bestTheatricalPri || (priority == bestTheatricalPri && (bestTheatricalIdx == -1 || ts.Before(bestTheatricalTS))) {
				bestTheatricalIdx = i
				bestTheatricalTS = ts
				bestTheatricalPri = priority
			}
		case "digital", "physical", "tv":
			priority := homeReleasePriority(releaseType)
			candidateReleased := !ts.After(now)
			bestReleased := bestHomeIdx >= 0 && !bestHomeTS.After(now)
			if bestHomeIdx == -1 ||
				(candidateReleased && !bestReleased) ||
				(candidateReleased == bestReleased && (priority < bestHomePri ||
					(priority == bestHomePri && ts.Before(bestHomeTS)))) {
				bestHomeIdx = i
				bestHomeTS = ts
				bestHomePri = priority
			}
		}
	}

	title.Theatrical = nil
	title.HomeRelease = nil

	if bestTheatricalIdx >= 0 {
		title.Releases[bestTheatricalIdx].Primary = true
		title.Theatrical = &title.Releases[bestTheatricalIdx]
	}
	if bestHomeIdx >= 0 {
		title.Releases[bestHomeIdx].Primary = true
		title.HomeRelease = &title.Releases[bestHomeIdx]
	}
	if strings.EqualFold(title.MediaType, "movie") {
		title.Status = models.MovieReleaseStatus(*title)
	}
}

func parseReleaseTime(value string) (time.Time, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return ts, true
	}
	if len(trimmed) >= 10 {
		if ts, err := time.Parse("2006-01-02", trimmed[:10]); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

func theatricalReleasePriority(t string) int {
	switch t {
	case "theatrical":
		return 0
	case "theatricallimited":
		return 1
	case "premiere":
		return 2
	default:
		return 3
	}
}

func homeReleasePriority(t string) int {
	switch t {
	case "digital":
		return 0
	case "physical":
		return 1
	case "tv":
		return 2
	default:
		return 3
	}
}

func (s *Service) Trailers(ctx context.Context, req models.TrailerQuery) (*models.TrailerResponse, error) {
	mediaType := normalizeMediaTypeForTrailers(req.MediaType)
	tmdbID := req.TMDBID
	if tmdbID <= 0 {
		tmdbID = parseTMDBIDFromTitleID(req.TitleID)
	}
	tvdbID := req.TVDBID
	if tvdbID <= 0 {
		tvdbID = parseTVDBIDFromTitleID(req.TitleID)
	}

	metadataTracef("[metadata] trailers request mediaType=%s tmdbId=%d tvdbId=%d imdbId=%s titleId=%q name=%q year=%d season=%d",
		mediaType, tmdbID, tvdbID, strings.TrimSpace(req.IMDBID), strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, req.SeasonNumber)

	var combined []models.Trailer

	// For TV series with a specific season requested, try season-specific trailers first
	if mediaType != "movie" && req.SeasonNumber > 0 && tmdbID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if seasonTrailers, err := s.fetchTMDBSeasonTrailers(ctx, tmdbID, req.SeasonNumber); err != nil {
			log.Printf("[metadata] WARN: tmdb season trailers fetch failed tmdbId=%d season=%d err=%v", tmdbID, req.SeasonNumber, err)
		} else if len(seasonTrailers) > 0 {
			metadataTracef("[metadata] found %d season-specific trailers for tmdbId=%d season=%d", len(seasonTrailers), tmdbID, req.SeasonNumber)
			combined = append(combined, seasonTrailers...)
		}
	}

	// Fetch show-level trailers (always, as fallback or to supplement season trailers)
	if tmdbID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if trailers, err := s.fetchTMDBTrailers(ctx, mediaType, tmdbID); err != nil {
			log.Printf("[metadata] WARN: tmdb trailers fetch failed mediaType=%s tmdbId=%d err=%v", mediaType, tmdbID, err)
		} else {
			combined = append(combined, trailers...)
		}
	}

	if tvdbID > 0 && s.client.isConfigured() {
		var (
			tvdbTrailers []models.Trailer
			err          error
		)
		switch mediaType {
		case "movie":
			tvdbTrailers, err = s.fetchTVDBMovieTrailers(tvdbID)
		default:
			tvdbTrailers, err = s.fetchTVDBSeriesTrailers(tvdbID)
		}
		if err != nil {
			log.Printf("[metadata] WARN: tvdb trailers fetch failed mediaType=%s tvdbId=%d err=%v", mediaType, tvdbID, err)
		} else {
			combined = append(combined, tvdbTrailers...)
		}
	}

	trailers := dedupeTrailers(combined)

	// Log trailer details for debugging
	for i, t := range trailers {
		score := scoreTrailerCandidate(&t)
		metadataTracef("[metadata] trailer[%d]: name=%q type=%q official=%v season=%d lang=%q res=%d source=%q score=%d",
			i, t.Name, t.Type, t.Official, t.SeasonNumber, t.Language, t.Resolution, t.Source, score)
	}

	// For season requests, prefer season-specific trailers as primary
	var primary *models.Trailer
	if req.SeasonNumber > 0 {
		primary = selectPrimaryTrailerForSeason(trailers, req.SeasonNumber)
	}
	if primary == nil {
		primary = selectPrimaryTrailer(trailers)
	}

	if len(trailers) == 0 {
		trailers = []models.Trailer{}
	}

	resp := &models.TrailerResponse{
		Trailers:       trailers,
		PrimaryTrailer: primary,
	}

	return resp, nil
}

// detectPrimarySeasonType picks the ordering whose season records match the
// extended episode list's numbering: "official" (aired order) whenever the show
// has it, else the first type listed. TVDB's season list isn't ordered by type,
// so taking the first entry picked "absolute" on Lioness, whose lone absolute
// Season 1 comes first; the official-numbered episodes then landed in seasons
// with no record and an empty ID.
func detectPrimarySeasonType(seasons []tvdbSeason) string {
	first := ""
	for _, season := range seasons {
		key := seasonTypeKey(season)
		if key == "official" {
			return key
		}
		if first == "" {
			first = key
		}
	}
	return first
}

// seasonTypeKey returns the canonical lowercase key for a season's type,
// preferring the machine "type" slug over the display name.
func seasonTypeKey(season tvdbSeason) string {
	t := strings.ToLower(strings.TrimSpace(season.Type.Type))
	if t == "" {
		t = strings.ToLower(strings.TrimSpace(season.Type.Name))
	}
	return t
}

// availableSeriesOrderings enumerates the distinct TVDB season-orderings present
// in the extended season list, counting non-special (Number >= 1) seasons per
// ordering. The "official"/"default" ordering is flagged sync-safe. Returns nil
// when only a single ordering exists (no switcher needed).
func availableSeriesOrderings(seasons []tvdbSeason) []models.SeriesOrdering {
	type agg struct {
		name    string
		seasons map[int]struct{}
	}
	order := make([]string, 0, 4)
	byType := make(map[string]*agg)
	for _, season := range seasons {
		key := seasonTypeKey(season)
		if key == "" {
			continue
		}
		a, ok := byType[key]
		if !ok {
			name := strings.TrimSpace(season.Type.Name)
			if name == "" {
				name = strings.TrimSpace(season.Type.Type)
			}
			a = &agg{name: name, seasons: make(map[int]struct{})}
			byType[key] = a
			order = append(order, key)
		}
		if season.Number >= 1 {
			a.seasons[season.Number] = struct{}{}
		}
	}
	if len(order) <= 1 {
		return nil
	}
	result := make([]models.SeriesOrdering, 0, len(order))
	for _, key := range order {
		a := byType[key]
		name := a.name
		if name == "" {
			name = key
		}
		result = append(result, models.SeriesOrdering{
			Type:        key,
			Name:        name,
			SeasonCount: len(a.seasons),
			IsOfficial:  key == "official",
		})
	}
	return result
}

// filterOrderingsWithEpisodes drops candidate orderings that TVDB exposes only as
// an empty season-type placeholder. TVDB auto-generates an "Absolute Order" (and
// sometimes other types) for nearly every show even when no episodes are assigned
// to it, which made us surface bogus alternate orderings (e.g. "Absolute" on FROM,
// where tvdb.com only lists "Aired Order"). A genuinely-curated ordering returns
// episodes from its season-type episodes endpoint; an auto-generated placeholder
// returns none. Validation hits that endpoint (cached + singleflighted, and the
// active ordering is fetched anyway), so it only costs API calls on a details cache
// miss. Returns nil when one or fewer orderings survive (no switcher needed).
func (s *Service) filterOrderingsWithEpisodes(tvdbID int64, orderings []models.SeriesOrdering) []models.SeriesOrdering {
	if len(orderings) <= 1 {
		return nil
	}
	hasEps := make(map[string]bool, len(orderings))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range orderings {
		wg.Add(1)
		go func(seasonType string) {
			defer wg.Done()
			eps, err := s.cachedSeriesEpisodesBySeasonType(tvdbID, seasonType, s.client.language)
			ok := err == nil && len(eps) > 0
			mu.Lock()
			hasEps[seasonType] = ok
			mu.Unlock()
		}(orderings[i].Type)
	}
	wg.Wait()
	return filterOrderingsByEpisodes(orderings, func(seasonType string) bool { return hasEps[seasonType] })
}

// filterOrderingsByEpisodes keeps only the orderings whose season-type actually has
// episodes (per hasEpisodes), returning nil when one or fewer survive. Split out
// from filterOrderingsWithEpisodes so the pure selection logic is testable without
// a TVDB client.
func filterOrderingsByEpisodes(orderings []models.SeriesOrdering, hasEpisodes func(seasonType string) bool) []models.SeriesOrdering {
	if len(orderings) <= 1 {
		return nil
	}
	filtered := make([]models.SeriesOrdering, 0, len(orderings))
	for _, o := range orderings {
		if hasEpisodes(o.Type) {
			filtered = append(filtered, o)
		}
	}
	if len(filtered) <= 1 {
		return nil
	}
	return filtered
}

// resolveSeasonType picks the active ordering for a request: the requested type
// when it exists among the available orderings, otherwise the primary/default.
func resolveSeasonType(requested, primary string, available []models.SeriesOrdering) string {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" {
		return primary
	}
	for _, o := range available {
		if o.Type == requested {
			return requested
		}
	}
	return primary
}

func (s *Service) fetchTMDBTrailers(ctx context.Context, mediaType string, tmdbID int64) ([]models.Trailer, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	cacheKeyID := cacheKey("tmdb", "trailers", mediaType, strconv.FormatInt(tmdbID, 10), strings.TrimSpace(s.tmdb.language))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	trailers, err := s.tmdb.fetchTrailers(ctx, mediaType, tmdbID)
	if err != nil {
		return nil, err
	}
	if trailers == nil {
		trailers = []models.Trailer{}
	}
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func (s *Service) fetchTMDBSeasonTrailers(ctx context.Context, tmdbID int64, seasonNumber int) ([]models.Trailer, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	cacheKeyID := cacheKey("tmdb", "trailers", "season", strconv.FormatInt(tmdbID, 10), strconv.Itoa(seasonNumber), strings.TrimSpace(s.tmdb.language))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	trailers, err := s.tmdb.fetchSeasonTrailers(ctx, tmdbID, seasonNumber)
	if err != nil {
		return nil, err
	}
	if trailers == nil {
		trailers = []models.Trailer{}
	}
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func (s *Service) fetchTVDBSeriesTrailers(tvdbID int64) ([]models.Trailer, error) {
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	cacheKeyID := cacheKey("tvdb", "trailers", "series", strconv.FormatInt(tvdbID, 10))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	extended, err := s.cachedSeriesExtended(tvdbID, []string{"trailers"})
	if err != nil {
		return nil, err
	}
	trailers := convertTVDBTrailers(extended.Trailers)
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func (s *Service) fetchTVDBMovieTrailers(tvdbID int64) ([]models.Trailer, error) {
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	cacheKeyID := cacheKey("tvdb", "trailers", "movie", strconv.FormatInt(tvdbID, 10))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	extended, err := s.cachedMovieExtended(tvdbID, []string{"trailers"})
	if err != nil {
		return nil, err
	}
	trailers := convertTVDBTrailers(extended.Trailers)
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func convertTVDBTrailers(source []tvdbTrailer) []models.Trailer {
	if len(source) == 0 {
		return []models.Trailer{}
	}
	result := make([]models.Trailer, 0, len(source))
	for _, t := range source {
		urlStr := strings.TrimSpace(t.URL)
		if urlStr == "" {
			continue
		}
		site, key, embedURL, thumb := deriveTrailerMetadata(urlStr)
		trailer := models.Trailer{
			Name:            strings.TrimSpace(t.Name),
			URL:             urlStr,
			Site:            site,
			Key:             key,
			EmbedURL:        embedURL,
			ThumbnailURL:    thumb,
			Language:        strings.TrimSpace(t.Language),
			DurationSeconds: t.Runtime,
			Source:          "tvdb",
		}
		result = append(result, trailer)
	}
	if len(result) == 0 {
		return []models.Trailer{}
	}
	return result
}

func dedupeTrailers(trailers []models.Trailer) []models.Trailer {
	if len(trailers) == 0 {
		return []models.Trailer{}
	}
	seen := make(map[string]struct{}, len(trailers))
	deduped := make([]models.Trailer, 0, len(trailers))
	for _, trailer := range trailers {
		key := strings.ToLower(strings.TrimSpace(trailer.URL))
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, trailer)
	}
	if len(deduped) == 0 {
		return []models.Trailer{}
	}
	return deduped
}

func selectPrimaryTrailer(trailers []models.Trailer) *models.Trailer {
	if len(trailers) == 0 {
		return nil
	}
	bestIndex := -1
	bestScore := -1
	for idx := range trailers {
		score := scoreTrailerCandidate(&trailers[idx])
		if score > bestScore {
			bestScore = score
			bestIndex = idx
		}
	}
	if bestIndex < 0 {
		return nil
	}
	return &trailers[bestIndex]
}

// selectPrimaryTrailerForSeason selects the best trailer for a specific season.
// It considers trailers with matching SeasonNumber, and for season 1 also considers
// season 0 (show-level) trailers since they typically represent the first season.
func selectPrimaryTrailerForSeason(trailers []models.Trailer, seasonNumber int) *models.Trailer {
	if len(trailers) == 0 || seasonNumber <= 0 {
		return nil
	}
	bestIndex := -1
	bestScore := -1
	for idx := range trailers {
		trailerSeason := trailers[idx].SeasonNumber
		// Consider trailers for this specific season
		// For season 1, also consider season 0 (show-level) trailers
		if trailerSeason != seasonNumber && !(seasonNumber == 1 && trailerSeason == 0) {
			continue
		}
		score := scoreTrailerCandidate(&trailers[idx])
		if score > bestScore {
			bestScore = score
			bestIndex = idx
		}
	}
	if bestIndex < 0 {
		return nil
	}
	return &trailers[bestIndex]
}

func scoreTrailerCandidate(t *models.Trailer) int {
	if t == nil {
		return 0
	}
	score := 0
	switch strings.ToLower(strings.TrimSpace(t.Type)) {
	case "trailer":
		score += 100
	case "teaser":
		score += 60
	case "clip":
		score += 40
	default:
		score += 10
	}
	if t.Official {
		score += 25
	}
	lang := strings.ToLower(strings.TrimSpace(t.Language))
	if strings.HasPrefix(lang, "en") {
		score += 15
	}
	if t.Resolution >= 1080 {
		score += 10
	} else if t.Resolution >= 720 {
		score += 6
	}
	if strings.EqualFold(t.Site, "youtube") {
		score += 5
	}
	if strings.EqualFold(t.Source, "tmdb") {
		score += 3
	}

	// Name-based scoring adjustments
	nameLower := strings.ToLower(t.Name)

	// Bonus for "Official Trailer" in name - these are the main trailers
	if strings.Contains(nameLower, "official trailer") {
		score += 20
	}

	// Bonus for "Final Trailer" in name - often the best/most complete trailer
	if strings.Contains(nameLower, "final trailer") {
		score += 18
	}

	// Bonus for "Series Trailer" in name
	if strings.Contains(nameLower, "series trailer") {
		score += 15
	}

	// Penalize promotional/non-trailer content
	promoKeywords := []string{"best reviewed", "pre-order", "recap", "behind the scenes", "making of", "featurette"}
	for _, keyword := range promoKeywords {
		if strings.Contains(nameLower, keyword) {
			score -= 50
			break
		}
	}

	return score
}

func normalizeMediaTypeForTrailers(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies", "film", "films":
		return "movie"
	default:
		return "tv"
	}
}

func parseTMDBIDFromTitleID(titleID string) int64 {
	trimmed := strings.TrimSpace(titleID)
	if trimmed == "" {
		return 0
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "tmdb:") {
		parts := strings.Split(trimmed, ":")
		last := strings.TrimSpace(parts[len(parts)-1])
		if id, err := strconv.ParseInt(last, 10, 64); err == nil {
			return id
		}
	}
	if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return id
	}
	return 0
}

func deriveTrailerMetadata(urlStr string) (site string, key string, embedURL string, thumb string) {
	parsed, err := url.Parse(urlStr)
	if err != nil || parsed == nil {
		return "", "", "", ""
	}
	host := strings.ToLower(parsed.Host)
	switch {
	case strings.Contains(host, "youtube.com") || strings.Contains(host, "youtu.be"):
		site = "YouTube"
		key = extractYouTubeID(parsed)
		if key != "" {
			embedURL = fmt.Sprintf("https://www.youtube.com/embed/%s", key)
			thumb = fmt.Sprintf("https://img.youtube.com/vi/%s/hqdefault.jpg", key)
		}
	case strings.Contains(host, "vimeo.com"):
		site = "Vimeo"
		key = strings.Trim(strings.TrimPrefix(parsed.Path, "/"), "/")
		if key != "" {
			embedURL = fmt.Sprintf("https://player.vimeo.com/video/%s", key)
		}
	default:
		site = parsed.Host
	}
	return site, key, embedURL, thumb
}

func extractYouTubeID(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Host)
	switch {
	case strings.Contains(host, "youtu.be"):
		return strings.Trim(strings.TrimSpace(u.Path), "/")
	case strings.Contains(host, "youtube.com"):
		if strings.HasPrefix(u.Path, "/watch") {
			return strings.TrimSpace(u.Query().Get("v"))
		}
		path := strings.Trim(u.Path, "/")
		parts := strings.Split(path, "/")
		if len(parts) >= 2 && strings.EqualFold(parts[0], "embed") {
			return parts[1]
		}
		if len(parts) >= 2 && strings.EqualFold(parts[0], "v") {
			return parts[1]
		}
	}
	return ""
}

func extractYearCandidate(value string) int {
	value = strings.TrimSpace(value)
	if len(value) >= 4 {
		for i := 0; i+4 <= len(value); i++ {
			segment := value[i : i+4]
			if y, err := strconv.Atoi(segment); err == nil {
				return y
			}
		}
	}
	if y, err := strconv.Atoi(value); err == nil {
		return y
	}
	return 0
}

// ResolveIMDBID attempts to find an IMDB ID for a title through TVDB, then TMDB.
// This is useful as a fallback when Cinemeta doesn't have a match.
// Returns empty string if no IMDB ID can be found.
func (s *Service) ResolveIMDBID(ctx context.Context, title string, mediaType string, year int) string {
	if s == nil || s.client == nil {
		return ""
	}

	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}

	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType != "movie" {
		mediaType = "series"
	}

	metadataTracef("[metadata] ResolveIMDBID called: title=%q, mediaType=%q, year=%d", title, mediaType, year)

	var results []tvdbSearchResult
	var err error

	if s.client.isConfigured() {
		// Search based on media type
		if mediaType == "movie" {
			results, err = s.searchTVDBMovie(title, year, "")
		} else {
			results, err = s.searchTVDBSeries(title, year, "")
		}

		if err != nil {
			log.Printf("[metadata] ResolveIMDBID TVDB search failed: %v", err)
			results = nil
		}

		// TVDB applies the year filter strictly, but announced and regional movie
		// release years often move by one. Retry without the remote year filter and
		// validate the returned year locally before accepting an IMDb ID.
		if len(results) == 0 && year > 0 {
			if mediaType == "movie" {
				results, err = s.searchTVDBMovie(title, 0, "")
			} else {
				results, err = s.searchTVDBSeries(title, 0, "")
			}
			if err != nil {
				log.Printf("[metadata] ResolveIMDBID TVDB search without year failed: %v", err)
				results = nil
			}
		}
	}

	if result, ok := selectIMDBResolutionTVDBSearchResult(title, year, results); ok {
		for _, remote := range result.RemoteIDs {
			id := strings.TrimSpace(remote.ID)
			if id == "" {
				continue
			}
			sourceName := strings.ToLower(strings.TrimSpace(remote.SourceName))
			if strings.Contains(sourceName, "imdb") {
				metadataTracef("[metadata] ResolveIMDBID found IMDB ID=%s for %q via validated TVDB result %q", id, title, result.Name)
				return id
			}
		}
	} else if len(results) > 0 {
		log.Printf("[metadata] ResolveIMDBID rejected %d nonmatching TVDB result(s) for title=%q year=%d", len(results), title, year)
	}

	searchResults, searchErr := s.Search(ctx, title, mediaType)
	if searchErr != nil {
		log.Printf("[metadata] ResolveIMDBID TMDB fallback search failed: %v", searchErr)
		return ""
	}
	for _, result := range searchResults {
		candidate := result.Title
		if !normalizedListTitleEqual(title, candidate.Name) && !normalizedListTitleEqual(title, candidate.OriginalName) {
			matchedAlias := false
			for _, alias := range candidate.AlternateTitles {
				if normalizedListTitleEqual(title, alias) {
					matchedAlias = true
					break
				}
			}
			if !matchedAlias {
				continue
			}
		}
		if year > 0 && candidate.Year > 0 && !releaseYearsClose(year, candidate.Year) {
			continue
		}
		if imdbID := strings.TrimSpace(candidate.IMDBID); imdbID != "" {
			return imdbID
		}
		if candidate.TMDBID > 0 {
			if imdbID := s.getIMDBIDForTMDB(ctx, mediaType, candidate.TMDBID); imdbID != "" {
				metadataTracef("[metadata] ResolveIMDBID found IMDB ID=%s for %q via TMDB ID %d", imdbID, title, candidate.TMDBID)
				return imdbID
			}
		}
	}

	metadataTracef("[metadata] ResolveIMDBID found no IMDb ID for %q", title)
	return ""
}

// HistoryChecker provides watch history lookups for pre-filtering custom lists.
type HistoryChecker interface {
	GetWatchHistoryItem(userID, mediaType, itemID string) (*models.WatchHistoryItem, error)
}

// CustomListOptions configures filtering and pagination for GetCustomList.
type CustomListOptions struct {
	DeferArtwork         bool // use cached artwork for the initial response
	DeferEnrichment      bool // return stable list rows before metadata is hydrated
	Limit                int
	Offset               int
	HideUnreleased       bool
	HideUnreleasedMovies bool
	HideUnreleasedShows  bool
	HideWatched          bool
	Lite                 bool // true skips expensive nonessential enrichment for fast shelf loads
	ArtworkLimit         int  // optional cap for blocking artwork enrichment
	UserID               string
	HistorySvc           HistoryChecker // nil if hideWatched is false
	Label                string         // optional display name for progress tracking (e.g. shelf name)
	SuppressProgress     bool           // true for background/internal refreshes that should not surface in UI progress
	// PreQuery, when set, filters and orders the list before pagination so only
	// the requested page is enriched. It receives one row per list item (source
	// rows built from MDBList's title, year, media type and IDs, or the cached
	// enriched rows on a cache hit) and returns the indexes of the rows to keep,
	// in display order. Totals reflect the rows it keeps.
	PreQuery func(rows []models.TrendingItem) []int
}

// applyCustomListPreQuery reorders items by the indexes PreQuery returned.
// Out-of-range and repeated indexes are ignored.
func applyCustomListPreQuery[T any](items []T, rows []models.TrendingItem, preQuery func([]models.TrendingItem) []int) []T {
	order := preQuery(rows)
	result := make([]T, 0, len(order))
	seen := make([]bool, len(items))
	for _, idx := range order {
		if idx < 0 || idx >= len(items) || seen[idx] {
			continue
		}
		seen[idx] = true
		result = append(result, items[idx])
	}
	return result
}

// SourceTitlesAreDisplayNames reports whether list source titles (MDBList's
// English titles) can stand in for the enriched display names when sorting or
// filtering by name. Enrichment replaces names with TVDB translations for
// other metadata languages, so name-based queries need the enriched list there.
func (s *Service) SourceTitlesAreDisplayNames() bool {
	if s == nil || s.client == nil {
		return true
	}
	language := strings.TrimSpace(s.client.language)
	return language == "" || strings.EqualFold(normalizeTVDBLanguage(language), "eng")
}

const (
	foregroundCustomListEnrichConcurrency = 16
	backgroundCustomListEnrichConcurrency = 4
	customListShelfArtworkLimit           = 40
	customListLiteArtworkLimit            = 20
)

// GetCustomListForCalendar fetches a custom MDBList with the lighter-weight options calendar needs.
func (s *Service) GetCustomListForCalendar(ctx context.Context, listURL string, limit int, label string) ([]models.TrendingItem, error) {
	items, _, _, err := s.GetCustomList(ctx, listURL, CustomListOptions{
		Limit: limit,
		Label: label,
	})
	return items, err
}

func (s *Service) singleflightCachedFetch(ctx context.Context, key string, fetch func() (any, error)) (any, error) {
	call := &cachedFetchInflightResult{done: make(chan struct{})}
	actual, loaded := s.cachedFetchInFlight.LoadOrStore(key, call)
	if loaded {
		inflight := actual.(*cachedFetchInflightResult)
		select {
		case <-inflight.done:
			return inflight.value, inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() {
		s.cachedFetchInFlight.Delete(key)
		close(call.done)
	}()

	value, err := fetch()
	call.value = value
	call.err = err
	return value, err
}

// TVDB v4 accepts meta=translations on movie and series extended records and
// meta=episodes on series; artworks, seasons and trailers are always included.
// Callers' meta lists therefore collapse to one record per entity (requested
// with translations, so language lookups need no separate call) plus a series
// variant with episodes.
const (
	tvdbExtendedMetaTranslations = "translations"
	tvdbExtendedMetaEpisodes     = "episodes"
)

// cachedMovieExtended fetches TVDB movie extended data with file caching. The
// meta argument is accepted for call-site clarity; every movie variant is the
// same record.
func (s *Service) cachedMovieExtended(tvdbID int64, meta []string) (tvdbMovieExtendedData, error) {
	cacheID := movieExtendedCacheID(tvdbID)
	var cached tvdbMovieExtendedData
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached tvdbMovieExtendedData
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached, nil
		}
		result, err := s.client.movieExtended(tvdbID, []string{tvdbExtendedMetaTranslations})
		if err != nil {
			return tvdbMovieExtendedData{}, err
		}
		_ = s.cache.set(cacheID, result)
		return result, nil
	})
	if err != nil {
		return tvdbMovieExtendedData{}, err
	}
	result, _ := value.(tvdbMovieExtendedData)
	return result, nil
}

// cachedSeriesExtended fetches TVDB series extended data with file caching.
// Requests naming episodes share the episodes variant; all others share the
// translations variant, falling back to a cached episodes variant (a superset
// apart from translations) before fetching.
func (s *Service) cachedSeriesExtended(tvdbID int64, meta []string) (tvdbSeriesExtendedData, error) {
	for _, m := range meta {
		if strings.EqualFold(strings.TrimSpace(m), tvdbExtendedMetaEpisodes) {
			return s.cachedSeriesExtendedVariant(tvdbID, tvdbExtendedMetaEpisodes)
		}
	}
	var cached tvdbSeriesExtendedData
	if ok, _ := s.cache.get(seriesExtendedCacheID(tvdbID, tvdbExtendedMetaTranslations), &cached); ok {
		return cached, nil
	}
	if ok, _ := s.cache.get(seriesExtendedCacheID(tvdbID, tvdbExtendedMetaEpisodes), &cached); ok {
		return cached, nil
	}
	return s.cachedSeriesExtendedVariant(tvdbID, tvdbExtendedMetaTranslations)
}

func movieExtendedCacheID(tvdbID int64) string {
	return cacheKey("tvdb", "movie", "extended", "v2", fmt.Sprintf("%d", tvdbID), tvdbExtendedMetaTranslations)
}

func seriesExtendedCacheID(tvdbID int64, variant string) string {
	return cacheKey("tvdb", "series", "extended", "v2", fmt.Sprintf("%d", tvdbID), variant)
}

func (s *Service) cachedSeriesExtendedVariant(tvdbID int64, variant string) (tvdbSeriesExtendedData, error) {
	cacheID := seriesExtendedCacheID(tvdbID, variant)
	var cached tvdbSeriesExtendedData
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached tvdbSeriesExtendedData
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached, nil
		}
		result, err := s.client.seriesExtended(tvdbID, []string{variant})
		if err != nil {
			return tvdbSeriesExtendedData{}, err
		}
		_ = s.cache.set(cacheID, result)
		return result, nil
	})
	if err != nil {
		return tvdbSeriesExtendedData{}, err
	}
	result, _ := value.(tvdbSeriesExtendedData)
	return result, nil
}

// creditsNeedRefresh reports whether credits embedded in a cached title
// should be re-attached: missing, or cut at the legacy cast cap. A title with
// exactly that many cast members re-reads the (cached) credits on each hit.
func creditsNeedRefresh(credits *models.Credits) bool {
	// Crew is nil in credits cached before directors, writers and producers
	// were kept.
	return credits == nil || len(credits.Cast) == legacyTMDBCastLimit || credits.Crew == nil
}

// creditsImprove reports whether fresh credits should replace the cached ones:
// they carry cast and differ in size or add the crew, so an unchanged list
// skips the write.
func creditsImprove(cached, fresh *models.Credits) bool {
	if fresh == nil || len(fresh.Cast) == 0 {
		return false
	}
	return cached == nil || len(cached.Cast) != len(fresh.Cast) || (cached.Crew == nil && fresh.Crew != nil)
}

// cachedFetchCredits fetches TMDB cast and crew credits with file caching (v3:
// with crew).
func (s *Service) cachedFetchCredits(ctx context.Context, mediaType string, tmdbID int64) (*models.Credits, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	key := cacheKey("tmdb", "credits", "v3", s.tmdb.language, mediaType, fmt.Sprintf("%d", tmdbID))
	var cached models.Credits
	if ok, _ := s.cache.get(key, &cached); ok {
		return &cached, nil
	}
	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached models.Credits
		if ok, _ := s.cache.get(key, &cached); ok {
			return &cached, nil
		}
		result, err := s.tmdb.fetchCredits(ctx, mediaType, tmdbID)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(key, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*models.Credits)
	return result, nil
}

// cachedFetchImages fetches TMDB logo and artwork images with file caching.
// The cached result includes the IsDark flag computed at fetch time.
func (s *Service) cachedFetchImages(ctx context.Context, mediaType string, tmdbID int64) (*tmdbImagesResult, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	key := cacheKey("tmdb", "images", "v10", s.client.language, mediaType, fmt.Sprintf("%d", tmdbID))
	var cached tmdbImagesResult
	if ok, _ := s.cache.get(key, &cached); ok && (cached.Logo != nil || cached.LogoSelectionVersion >= 1) {
		return &cached, nil
	}
	if shelfArtworkDeferred(ctx) {
		return nil, nil
	}
	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached tmdbImagesResult
		if ok, _ := s.cache.get(key, &cached); ok && (cached.Logo != nil || cached.LogoSelectionVersion >= 1) {
			return &cached, nil
		}
		result, err := s.tmdb.fetchImages(ctx, mediaType, tmdbID)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(key, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tmdbImagesResult)
	return result, nil
}

// shelfImagesCacheKey stores the shelf (no image analysis) variant of
// cachedFetchImages. Readers prefer the analyzed entry whenever it exists.
func shelfImagesCacheKey(language, mediaType string, tmdbID int64) string {
	return cacheKey("tmdb", "images-shelf", "v1", language, mediaType, fmt.Sprintf("%d", tmdbID))
}

// cachedShelfImages serves shelf artwork. An analyzed entry written by a
// details page or the hero wins; otherwise the shelf variant is fetched, which
// needs the images request only (no backdrop or logo downloads).
func (s *Service) cachedShelfImages(ctx context.Context, mediaType string, tmdbID int64) (*tmdbImagesResult, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	if cached, ok := s.cachedTMDBImagesOnly(mediaType, tmdbID); ok {
		return cached, nil
	}
	if shelfArtworkDeferred(ctx) {
		return nil, nil
	}
	key := shelfImagesCacheKey(s.client.language, mediaType, tmdbID)
	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached tmdbImagesResult
		if ok, _ := s.cache.get(key, &cached); ok {
			return &cached, nil
		}
		result, err := s.tmdb.fetchShelfImages(ctx, mediaType, tmdbID)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(key, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tmdbImagesResult)
	return result, nil
}

func (s *Service) cachedTMDBImagesOnly(mediaType string, tmdbID int64) (*tmdbImagesResult, bool) {
	if s == nil || s.cache == nil || tmdbID <= 0 {
		return nil, false
	}
	language := ""
	if s.client != nil {
		language = s.client.language
	}
	key := cacheKey("tmdb", "images", "v10", language, mediaType, fmt.Sprintf("%d", tmdbID))
	var cached tmdbImagesResult
	if ok, _ := s.cache.get(key, &cached); ok {
		return &cached, true
	}
	if ok, _ := s.cache.get(shelfImagesCacheKey(language, mediaType, tmdbID), &cached); ok {
		return &cached, true
	}
	return nil, false
}

func applyTMDBImagesToTitle(title *models.Title, images *tmdbImagesResult) bool {
	if title == nil || images == nil {
		return false
	}

	updated := false
	if images.Logo != nil {
		title.Logo = images.Logo
		updated = true
	}
	if images.TextPoster != nil {
		title.TextPoster = images.TextPoster
		updated = true
	}
	if images.TextlessPoster != nil {
		if title.TextPoster == nil {
			title.TextPoster = title.Poster
		}
		title.Poster = images.TextlessPoster
		updated = true
	}
	mergedPosters := mergeRankedPosters(title.Posters, images.Posters, title.Poster)
	if len(mergedPosters) > 0 {
		title.Posters = mergedPosters
		updated = true
	}
	if images.TextBackdrop != nil {
		title.TextBackdrop = images.TextBackdrop
		updated = true
	}
	if images.TextlessBackdrop != nil {
		if title.TextBackdrop == nil {
			title.TextBackdrop = title.Backdrop
		}
		title.Backdrop = images.TextlessBackdrop
		updated = true
	}
	merged := mergeRankedBackdrops(title.Backdrops, images.Backdrops, title.Backdrop, title.TextBackdrop)
	if len(merged) > 0 {
		title.Backdrops = merged
		updated = true
	}
	return updated
}

func logoNeedsIntrinsicDimensions(logo *models.Image) bool {
	return logo == nil || logo.Width <= 0 || logo.Height <= 0
}

func (s *Service) applyCachedTMDBImages(ctx context.Context, title *models.Title, mediaType string, tmdbID int64) bool {
	if title == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	images, err := s.cachedFetchImages(ctx, mediaType, tmdbID)
	if err != nil || images == nil {
		if err != nil {
			log.Printf("[metadata] failed to fetch images for %s tmdbId=%d: %v", mediaType, tmdbID, err)
		}
		return false
	}

	return applyTMDBImagesToTitle(title, images)
}

func (s *Service) enrichShelfArtworkFromCache(items []models.TrendingItem) bool {
	if len(items) == 0 {
		return false
	}
	updated := false
	for i := range items {
		title := &items[i].Title
		tmdbID := title.TMDBID
		if tmdbID <= 0 {
			continue
		}
		mediaType := shelfArtworkMediaType(title.MediaType)
		images, ok := s.cachedTMDBImagesOnly(mediaType, tmdbID)
		if !ok {
			continue
		}
		if applyTMDBImagesToTitle(title, images) {
			updated = true
		}
	}
	return updated
}

// enrichShelfArtwork applies shelf-variant TMDB artwork (vote-ranked, no
// image analysis) to the first limit items.
func (s *Service) enrichShelfArtwork(ctx context.Context, items []models.TrendingItem, limit int) {
	s.enrichShelfArtworkWithAnalysis(ctx, items, limit, false)
}

// enrichShelfArtworkWithAnalysis uses the analyzed artwork (visually diverse
// backdrops, logo brightness) when analyze is set, as the hero chart does.
func (s *Service) enrichShelfArtworkWithAnalysis(ctx context.Context, items []models.TrendingItem, limit int, analyze bool) {
	if shelfArtworkDeferred(ctx) {
		s.enrichShelfArtworkFromCache(items)
		return
	}
	if len(items) == 0 || limit == 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}
	if limit < 0 || limit > len(items) {
		limit = len(items)
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	for i := 0; i < limit; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			title := &items[idx].Title
			tmdbID := title.TMDBID
			mediaType := shelfArtworkMediaType(title.MediaType)
			if tmdbID <= 0 && title.IMDBID != "" {
				if mediaType == "movie" {
					tmdbID = s.getTMDBIDForIMDB(ctx, title.IMDBID)
				} else {
					tmdbID = s.getTMDBIDForIMDBTV(ctx, title.IMDBID)
				}
				if tmdbID > 0 {
					title.TMDBID = tmdbID
				}
			}
			if tmdbID <= 0 {
				return
			}
			if analyze {
				s.applyCachedTMDBImages(ctx, title, mediaType, tmdbID)
				return
			}
			images, err := s.cachedShelfImages(ctx, mediaType, tmdbID)
			if err != nil {
				log.Printf("[metadata] failed to fetch shelf images for %s tmdbId=%d: %v", mediaType, tmdbID, err)
				return
			}
			applyTMDBImagesToTitle(title, images)
		}(i)
	}
	wg.Wait()
}

// ApplyLocalizedArtwork actively fetches localized TMDB artwork for the title
// (in this service's configured metadata language) and overwrites its poster /
// backdrop fields. It mirrors the per-item logic of enrichShelfArtwork so that
// callers holding a single Title (e.g. local library groups) can re-localize
// artwork at request time. Returns true when any field was updated.
func (s *Service) ApplyLocalizedArtwork(ctx context.Context, title *models.Title) bool {
	if title == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	mediaType := shelfArtworkMediaType(title.MediaType)
	tmdbID := title.TMDBID
	if tmdbID <= 0 && title.IMDBID != "" {
		if mediaType == "movie" {
			tmdbID = s.getTMDBIDForIMDB(ctx, title.IMDBID)
		} else {
			tmdbID = s.getTMDBIDForIMDBTV(ctx, title.IMDBID)
		}
		if tmdbID > 0 {
			title.TMDBID = tmdbID
		}
	}
	if tmdbID <= 0 {
		return false
	}
	return s.applyCachedTMDBImages(ctx, title, mediaType, tmdbID)
}

// ShelfLogo returns the title's logo from the cached images, fetching the shelf
// images variant (one TMDB request, no image downloads) when none is cached.
func (s *Service) ShelfLogo(ctx context.Context, mediaType string, tmdbID int64) *models.Image {
	if tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil
	}
	images, err := s.cachedShelfImages(ctx, shelfArtworkMediaType(mediaType), tmdbID)
	if err != nil {
		log.Printf("[metadata] failed to fetch shelf logo for %s tmdbId=%d: %v", mediaType, tmdbID, err)
		return nil
	}
	if images == nil {
		return nil
	}
	return images.Logo
}

func shelfArtworkMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies", "film", "films":
		return "movie"
	default:
		return "series"
	}
}

func mergeRankedBackdrops(existing, ranked []models.Image, primary, textBackdrop *models.Image) []models.Image {
	const maxBackdrops = 5
	if len(ranked) == 0 && len(existing) == 0 {
		return nil
	}

	seen := make(map[string]struct{})
	addSeen := func(img *models.Image) {
		if img == nil {
			return
		}
		if key := comparableArtworkURL(img.URL); key != "" {
			seen[key] = struct{}{}
		}
	}
	addSeen(primary)
	addSeen(textBackdrop)

	merged := make([]models.Image, 0, maxBackdrops)
	add := func(img models.Image) {
		if len(merged) >= maxBackdrops {
			return
		}
		key := comparableArtworkURL(img.URL)
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		merged = append(merged, img)
	}

	for _, img := range ranked {
		add(img)
	}
	for _, img := range existing {
		add(img)
	}
	return merged
}

func mergeRankedPosters(existing, ranked []models.Image, primary *models.Image) []models.Image {
	const maxPosters = 7
	if len(ranked) == 0 && len(existing) == 0 {
		return nil
	}

	seen := make(map[string]struct{})
	for _, img := range []*models.Image{primary} {
		if img != nil {
			if key := comparableArtworkURL(img.URL); key != "" {
				seen[key] = struct{}{}
			}
		}
	}
	merged := make([]models.Image, 0, maxPosters)
	add := func(img models.Image) {
		if len(merged) >= maxPosters {
			return
		}
		key := comparableArtworkURL(img.URL)
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		merged = append(merged, img)
	}
	for _, img := range ranked {
		add(img)
	}
	for _, img := range existing {
		add(img)
	}
	return merged
}

func comparableArtworkURL(imageURL string) string {
	if imageURL == "" {
		return ""
	}
	withoutQuery := strings.Split(imageURL, "?")[0]
	withoutQuery = strings.ReplaceAll(withoutQuery, "/original/", "/")
	for _, size := range []string{"/w92/", "/w154/", "/w185/", "/w300/", "/w342/", "/w500/", "/w780/", "/w1280/"} {
		withoutQuery = strings.ReplaceAll(withoutQuery, size, "/")
	}
	return withoutQuery
}

var errTVDBTranslationNotFound = errors.New("tvdb translation not found")

// cachedMovieTranslations returns the movie's translation for lang from the
// cached extended record (requested with meta=translations). The standalone
// translation endpoint is used only when the record advertises the language
// without embedding translation records.
func (s *Service) cachedMovieTranslations(tvdbID int64, lang string) (*tvdbSeriesTranslation, error) {
	ext, err := s.cachedMovieExtended(tvdbID, []string{tvdbExtendedMetaTranslations})
	if err != nil {
		return nil, err
	}
	return s.resolveTVDBTranslation(ext.tvdbExtendedTranslations, "movie", tvdbID, lang, s.client.movieTranslations)
}

// cachedSeriesTranslations is cachedMovieTranslations for series.
func (s *Service) cachedSeriesTranslations(tvdbID int64, lang string) (*tvdbSeriesTranslation, error) {
	ext, err := s.cachedSeriesExtendedVariant(tvdbID, tvdbExtendedMetaTranslations)
	if err != nil {
		return nil, err
	}
	return s.resolveTVDBTranslation(ext.tvdbExtendedTranslations, "series", tvdbID, lang, s.client.seriesTranslations)
}

func (s *Service) resolveTVDBTranslation(ext tvdbExtendedTranslations, kind string, tvdbID int64, lang string, fetch func(int64, string) (*tvdbSeriesTranslation, error)) (*tvdbSeriesTranslation, error) {
	translation, embedded, ok := ext.translation(lang)
	if ok {
		return &translation, nil
	}
	if embedded || !ext.listsLanguage(lang) {
		return nil, errTVDBTranslationNotFound
	}
	cacheID := cacheKey("tvdb", kind, "translations", "v1", fmt.Sprintf("%d", tvdbID), lang)
	var cached tvdbSeriesTranslation
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return &cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached tvdbSeriesTranslation
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return &cached, nil
		}
		result, err := fetch(tvdbID, lang)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(cacheID, *result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tvdbSeriesTranslation)
	return result, nil
}

type cachedTVDBTranslationResult struct {
	Found       bool                  `json:"found"`
	Translation tvdbSeriesTranslation `json:"translation,omitempty"`
}

// cachedSeasonTranslations fetches TVDB season translations with file caching.
// TVDB often returns 404 for season translation resources, so empty/not-found
// results are cached too to avoid repeating misses on every series details load.
func (s *Service) cachedSeasonTranslations(seasonID int64, lang string) (*tvdbSeriesTranslation, error) {
	cacheID := cacheKey("tvdb", "season", "translations", "v1", fmt.Sprintf("%d", seasonID), lang)
	var cached cachedTVDBTranslationResult
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		if !cached.Found {
			return nil, nil
		}
		return &cached.Translation, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached cachedTVDBTranslationResult
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			if !cached.Found {
				return (*tvdbSeriesTranslation)(nil), nil
			}
			result := cached.Translation
			return &result, nil
		}
		result, err := s.client.seasonTranslations(seasonID, lang)
		if err != nil {
			if strings.Contains(err.Error(), "404 Not Found") {
				_ = s.cache.set(cacheID, cachedTVDBTranslationResult{Found: false})
				return (*tvdbSeriesTranslation)(nil), nil
			}
			return nil, err
		}
		if result == nil || (strings.TrimSpace(result.Name) == "" && strings.TrimSpace(result.Overview) == "") {
			_ = s.cache.set(cacheID, cachedTVDBTranslationResult{Found: false})
			return (*tvdbSeriesTranslation)(nil), nil
		}
		_ = s.cache.set(cacheID, cachedTVDBTranslationResult{Found: true, Translation: *result})
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tvdbSeriesTranslation)
	return result, nil
}

func (s *Service) cachedSeriesEpisodesBySeasonType(tvdbID int64, seasonType, lang string) ([]tvdbEpisode, error) {
	seasonType = strings.TrimSpace(seasonType)
	if seasonType == "" {
		seasonType = "official"
	}
	cacheID := cacheKey("tvdb", "series", "episodes", "by-season-type", "v1", fmt.Sprintf("%d", tvdbID), seasonType, lang)
	var cached []tvdbEpisode
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached []tvdbEpisode
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached, nil
		}
		result, err := s.client.seriesEpisodesBySeasonType(tvdbID, seasonType, lang)
		if err != nil {
			return nil, err
		}
		_ = s.cache.set(cacheID, result)
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.([]tvdbEpisode)
	return result, nil
}

// mdblistItemMediaType returns the normalized media type for an mdblistItem.
func mdblistItemMediaType(item mdblistItem) string {
	if item.MediaType == "show" || item.MediaType == "series" || item.MediaType == "tv" {
		return "series"
	}
	return "movie"
}

func buildLiteCustomListItem(item mdblistItem) models.TrendingItem {
	mediaType := mdblistItemMediaType(item)
	title := models.Title{
		ID:         customListItemTitleID(item, mediaType),
		Name:       item.Title,
		Year:       item.ReleaseYear,
		MediaType:  mediaType,
		Popularity: float64(100 - item.Rank),
	}
	if mediaType == "movie" {
		title.Status = models.MovieReleaseStatusUnknown
	} else if mediaType == "series" {
		title.Status = models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(title))
	}
	if item.IMDBID != "" {
		title.IMDBID = item.IMDBID
	}
	if item.TMDBID != nil && *item.TMDBID > 0 {
		title.TMDBID = *item.TMDBID
		if mediaType == "series" {
			title.ID = fmt.Sprintf("tmdb:tv:%d", *item.TMDBID)
		} else {
			title.ID = fmt.Sprintf("tmdb:movie:%d", *item.TMDBID)
		}
	}
	if item.TVDBID != nil && *item.TVDBID > 0 {
		title.TVDBID = *item.TVDBID
		if mediaType == "series" && title.TMDBID == 0 {
			title.ID = fmt.Sprintf("tvdb:series:%d", *item.TVDBID)
		} else if title.TMDBID == 0 {
			title.ID = fmt.Sprintf("tvdb:movie:%d", *item.TVDBID)
		}
	}
	applyCustomListSourceMetadata(&title, item)
	return models.TrendingItem{Rank: item.Rank, Title: title}
}

// applyCustomListSourceMetadata copies base metadata supplied by the list
// source (MDBList list API) so rows render before provider enrichment.
func applyCustomListSourceMetadata(title *models.Title, item mdblistItem) {
	if item.PosterURL != "" && title.Poster == nil {
		title.Poster = &models.Image{URL: item.PosterURL, Type: "poster"}
	}
	if item.Overview != "" && title.Overview == "" {
		title.Overview = item.Overview
	}
	if len(item.Genres) > 0 && len(title.Genres) == 0 {
		title.Genres = append([]string(nil), item.Genres...)
	}
	if item.Runtime > 0 && title.RuntimeMinutes == 0 {
		title.RuntimeMinutes = item.Runtime
	}
}

func customListItemTitleID(item mdblistItem, mediaType string) string {
	switch {
	case item.IMDBID != "":
		return "imdb:" + strings.TrimSpace(item.IMDBID)
	case mediaType == "movie" && item.TMDBID != nil && *item.TMDBID > 0:
		return fmt.Sprintf("tmdb:movie:%d", *item.TMDBID)
	case mediaType == "series" && item.TMDBID != nil && *item.TMDBID > 0:
		return fmt.Sprintf("tmdb:tv:%d", *item.TMDBID)
	case mediaType == "series" && item.TVDBID != nil && *item.TVDBID > 0:
		return fmt.Sprintf("tvdb:series:%d", *item.TVDBID)
	case mediaType == "movie" && item.TVDBID != nil && *item.TVDBID > 0:
		return fmt.Sprintf("tvdb:movie:%d", *item.TVDBID)
	case item.ID > 0:
		return fmt.Sprintf("mdblist:%s:%d", mediaType, item.ID)
	default:
		return fmt.Sprintf("title:%s:%s", mediaType, cacheKey("custom-list-title", mediaType, strings.ToLower(strings.TrimSpace(item.Title)), fmt.Sprintf("%d", item.ReleaseYear)))
	}
}

func (s *Service) enrichLiteCustomListItem(ctx context.Context, item mdblistItem) models.TrendingItem {
	result := buildLiteCustomListItem(item)
	title := &result.Title
	if s != nil && s.client != nil {
		title.Language = s.client.language
	}
	if item.TVDBID == nil || *item.TVDBID <= 0 {
		s.applyTMDBGenreFallback(ctx, title)
		return result
	}

	tvdbID := *item.TVDBID
	var translation *tvdbSeriesTranslation
	translationDone := make(chan struct{})
	go func() {
		defer close(translationDone)
		if s == nil || s.client == nil || s.cache == nil {
			return
		}
		if title.MediaType == "movie" {
			translation, _ = s.cachedMovieTranslations(tvdbID, s.client.language)
			return
		}
		translation, _ = s.cachedSeriesTranslations(tvdbID, s.client.language)
	}()
	applyTranslation := func() {
		<-translationDone
		if translation == nil {
			return
		}
		if translation.Name != "" {
			title.Name = translation.Name
		}
		if translation.Overview != "" {
			title.Overview = translation.Overview
		}
	}

	if title.MediaType == "movie" {
		ext, err := s.cachedMovieExtended(tvdbID, []string{"artwork"})
		if err != nil {
			applyTranslation()
			if !s.enrichTitleFromTMDB(ctx, title) {
				s.applyTMDBGenreFallback(ctx, title)
			}
			return result
		}
		if ext.Name != "" {
			title.Name = ext.Name
		}
		if ext.Overview != "" {
			title.Overview = ext.Overview
		}
		applyTVDBMovieExtendedMetadata(title, ext)
		applyTVDBRemoteIDs(title, ext.RemoteIDs)
		applyTranslation()
		s.applyTMDBGenreFallback(ctx, title)
		return result
	}

	ext, err := s.cachedSeriesExtended(tvdbID, []string{"artworks"})
	if err != nil {
		applyTranslation()
		if !s.enrichTitleFromTMDB(ctx, title) {
			s.applyTMDBGenreFallback(ctx, title)
		}
		return result
	}
	if ext.Name != "" {
		title.Name = ext.Name
	}
	if ext.Overview != "" {
		title.Overview = ext.Overview
	}
	if ext.Status.Name != "" {
		title.LifecycleStatus = ext.Status.Name
	}
	title.Status = seriesReleaseStatusFromTVDBExtended(ext, *title)
	applyTVDBSeriesReleaseDate(title, ext)
	applyTVDBArtworks(title, ext.Artworks)
	applyTVDBRemoteIDs(title, ext.RemoteIDs)
	if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
		title.Genres = genres
	}
	applyTranslation()
	s.applyTMDBGenreFallback(ctx, title)
	return result
}

func applyTVDBRemoteIDs(title *models.Title, remoteIDs []struct {
	ID         string `json:"id"`
	Type       int    `json:"type"`
	SourceName string `json:"sourceName"`
}) {
	if title == nil {
		return
	}
	for _, remote := range remoteIDs {
		id := strings.TrimSpace(remote.ID)
		if id == "" {
			continue
		}
		source := strings.ToLower(remote.SourceName)
		switch {
		case title.IMDBID == "" && strings.Contains(source, "imdb"):
			title.IMDBID = id
		case title.TMDBID == 0 && (strings.Contains(source, "themoviedb") || strings.Contains(source, "tmdb")):
			if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
				title.TMDBID = tmdbID
			}
		}
	}
}

func (s *Service) applyTMDBGenreFallback(ctx context.Context, title *models.Title) bool {
	if title == nil || len(title.Genres) > 0 || title.TMDBID <= 0 || s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}

	language := strings.TrimSpace(s.tmdb.language)
	cacheID := cacheKey("tmdb", "genres", "v1", title.MediaType, strconv.FormatInt(title.TMDBID, 10), language)
	var cached []string
	if s.cache != nil {
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
			title.Genres = cached
			return true
		}
	}

	var genres []string
	if title.MediaType == "series" {
		var err error
		genres, err = s.tmdb.fetchSeriesGenres(ctx, title.TMDBID)
		if err != nil {
			return false
		}
	} else {
		details, err := s.tmdb.movieDetails(ctx, title.TMDBID)
		if err != nil || details == nil {
			return false
		}
		genres = details.Genres
	}
	if len(genres) == 0 {
		return false
	}

	title.Genres = genres
	if s.cache != nil {
		_ = s.cache.set(cacheID, genres)
	}
	return true
}

func (s *Service) enrichLiteMissingGenres(ctx context.Context, items []models.TrendingItem) bool {
	var changed atomic.Bool
	var wg sync.WaitGroup
	sem := make(chan struct{}, backgroundCustomListEnrichConcurrency)

	for i := range items {
		if len(items[i].Title.Genres) > 0 || items[i].Title.TMDBID <= 0 {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if s.applyTMDBGenreFallback(ctx, &items[idx].Title) {
				changed.Store(true)
			}
		}(i)
	}
	wg.Wait()
	return changed.Load()
}

func (s *Service) enrichLiteMDBListItems(ctx context.Context, items []mdblistItem, progressID string) []models.TrendingItem {
	results := make([]models.TrendingItem, len(items))
	if len(items) == 0 {
		return results
	}
	if progressID != "" {
		s.updateProgressPhase(progressID, "fast-enriching", len(items))
	}

	sem := make(chan struct{}, foregroundCustomListEnrichConcurrency)
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Add(1)
		go func(idx int, it mdblistItem) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = s.enrichLiteCustomListItem(ctx, it)
			if progressID != "" {
				s.incrementProgress(progressID)
			}
		}(i, item)
	}
	wg.Wait()
	return results
}

func customListArtworkLimit(opts CustomListOptions) int {
	if opts.ArtworkLimit > 0 {
		return opts.ArtworkLimit
	}
	if opts.Lite {
		return customListLiteArtworkLimit
	}
	return customListShelfArtworkLimit
}

// buildMDBListItemIDForHistory constructs the watch history item ID from raw MDBList data.
// Mirrors the logic of buildItemIDForHistory in the handlers package.
func buildMDBListItemIDForHistory(item mdblistItem, mediaType string) string {
	if mediaType == "series" && item.TVDBID != nil && *item.TVDBID > 0 {
		return fmt.Sprintf("tvdb:%d", *item.TVDBID)
	}
	if mediaType == "movie" && item.TMDBID != nil && *item.TMDBID > 0 {
		return fmt.Sprintf("tmdb:movie:%d", *item.TMDBID)
	}
	if mediaType == "series" && item.TMDBID != nil && *item.TMDBID > 0 {
		return fmt.Sprintf("tmdb:tv:%d", *item.TMDBID)
	}
	if mediaType == "movie" && item.TVDBID != nil && *item.TVDBID > 0 {
		return fmt.Sprintf("tvdb:movie:%d", *item.TVDBID)
	}
	return ""
}

// filterWatchedMDBListItems removes watched items from raw MDBList data using IDs
// already present (no HTTP calls needed).
func filterWatchedMDBListItems(items []mdblistItem, userID string, historySvc HistoryChecker) []mdblistItem {
	if userID == "" || historySvc == nil {
		return items
	}
	result := make([]mdblistItem, 0, len(items))
	filteredCount := 0
	for _, item := range items {
		mediaType := mdblistItemMediaType(item)
		itemID := buildMDBListItemIDForHistory(item, mediaType)
		if itemID == "" {
			result = append(result, item)
			continue
		}
		watchItem, _ := historySvc.GetWatchHistoryItem(userID, mediaType, itemID)
		if watchItem == nil || !watchItem.Watched {
			result = append(result, item)
		} else {
			filteredCount++
			if filteredCount <= 3 {
				log.Printf("[hideWatched] pre-filtered %s: %s (itemID=%s)", mediaType, item.Title, itemID)
			}
		}
	}
	if filteredCount > 0 {
		log.Printf("[hideWatched] pre-filter result: %d/%d items kept (filtered %d)", len(result), len(items), filteredCount)
	}
	return result
}

// applyTVDBSeriesReleaseDate records the series premiere date from a TVDB
// extended payload: the earliest regular-season episode air date when episodes
// were requested, else the series firstAired date.
func applyTVDBSeriesReleaseDate(title *models.Title, ext tvdbSeriesExtendedData) {
	if title == nil {
		return
	}
	premiere := ""
	for _, episode := range ext.Episodes {
		if episode.SeasonNumber <= 0 {
			continue
		}
		if aired := models.NormalizeReleaseDate(episode.Aired); aired != "" && (premiere == "" || aired < premiere) {
			premiere = aired
		}
	}
	if premiere == "" {
		premiere = models.NormalizeReleaseDate(ext.FirstAired)
	}
	if premiere != "" {
		title.ReleaseDate = premiere
	}
}

func seriesReleaseStatusFromTVDBEpisodes(episodes []tvdbEpisode) string {
	now := time.Now()
	for _, episode := range episodes {
		modelEpisode := models.SeriesEpisode{
			AiredDate: strings.TrimSpace(episode.Aired),
		}
		if models.SeriesEpisodeHasAired(modelEpisode, now) {
			return models.SeriesReleaseStatusReleased
		}
	}
	return models.SeriesReleaseStatusUnreleased
}

// seriesReleaseStatusFromTVDBExtended determines whether a series has begun
// airing without assuming the extended response contains episodes. TVDB only
// includes episode rows when the request asks for episode metadata, while the
// lightweight list paths intentionally request artwork alone.
func seriesReleaseStatusFromTVDBExtended(ext tvdbSeriesExtendedData, fallback models.Title) string {
	if len(ext.Episodes) > 0 {
		return seriesReleaseStatusFromTVDBEpisodes(ext.Episodes)
	}
	if firstAired := strings.TrimSpace(ext.FirstAired); firstAired != "" {
		return models.SeriesReleaseStatusFromDate(firstAired)
	}
	if strings.EqualFold(strings.TrimSpace(fallback.Status), models.SeriesReleaseStatusReleased) {
		return models.SeriesReleaseStatusReleased
	}
	return models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(fallback))
}

func applyTVDBMovieExtendedMetadata(title *models.Title, ext tvdbMovieExtendedData) {
	applyTVDBArtworks(title, ext.Artworks)
	title.CountryCode = strings.TrimSpace(ext.OriginalCountry)
	if len(title.Genres) == 0 {
		if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
			title.Genres = genres
		}
	}
}

// enrichCustomListItem enriches a single mdblistItem into a full TrendingItem.
// Within each item, TVDB extended + translations calls are parallelized.
func (s *Service) enrichCustomListItem(ctx context.Context, item mdblistItem, liteMovieEnrichment bool) models.TrendingItem {
	mediaType := mdblistItemMediaType(item)

	title := models.Title{
		ID:         customListItemTitleID(item, mediaType),
		Name:       item.Title,
		Year:       item.ReleaseYear,
		Language:   s.client.language,
		MediaType:  mediaType,
		Popularity: float64(100 - item.Rank),
	}
	if mediaType == "movie" {
		title.Status = models.MovieReleaseStatusUnknown
	} else if mediaType == "series" {
		title.Status = models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(title))
	}

	if item.IMDBID != "" {
		title.IMDBID = item.IMDBID
	}
	if item.TMDBID != nil && *item.TMDBID > 0 {
		title.TMDBID = *item.TMDBID
	}
	if item.TVDBID != nil && *item.TVDBID > 0 {
		title.TVDBID = *item.TVDBID
	}
	applyCustomListSourceMetadata(&title, item)

	var found bool
	gotTranslatedOverview := false
	tmdbTried := false

	// Try TVDB ID from MDBList first
	if item.TVDBID != nil && *item.TVDBID > 0 {
		tvdbID := *item.TVDBID
		if mediaType == "movie" {
			// Parallel: extended (includes name/overview/artwork) + translations
			var ext tvdbMovieExtendedData
			var extErr error
			var trans *tvdbSeriesTranslation

			var innerWg sync.WaitGroup
			innerWg.Add(2)
			go func() {
				defer innerWg.Done()
				ext, extErr = s.cachedMovieExtended(tvdbID, []string{"artwork"})
			}()
			go func() {
				defer innerWg.Done()
				trans, _ = s.cachedMovieTranslations(tvdbID, s.client.language)
			}()
			innerWg.Wait()

			if extErr == nil {
				title.TVDBID = tvdbID
				title.ID = fmt.Sprintf("tvdb:movie:%d", tvdbID)
				title.Name = ext.Name
				title.Overview = ext.Overview
				found = true
				applyTVDBMovieExtendedMetadata(&title, ext)

				if trans != nil {
					if trans.Name != "" {
						title.Name = trans.Name
					}
					if trans.Overview != "" {
						title.Overview = trans.Overview
						gotTranslatedOverview = true
					}
				}
			}
		} else {
			// Parallel: extended (includes name/overview/artwork/status) + translations
			var ext tvdbSeriesExtendedData
			var extErr error
			var trans *tvdbSeriesTranslation

			var innerWg sync.WaitGroup
			innerWg.Add(2)
			go func() {
				defer innerWg.Done()
				ext, extErr = s.cachedSeriesExtended(tvdbID, []string{"artworks"})
			}()
			go func() {
				defer innerWg.Done()
				trans, _ = s.cachedSeriesTranslations(tvdbID, s.client.language)
			}()
			innerWg.Wait()

			if extErr == nil {
				title.TVDBID = tvdbID
				title.ID = fmt.Sprintf("tvdb:series:%d", tvdbID)
				title.Overview = ext.Overview
				title.LifecycleStatus = strings.TrimSpace(ext.Status.Name)
				title.Status = seriesReleaseStatusFromTVDBExtended(ext, title)
				applyTVDBSeriesReleaseDate(&title, ext)
				found = true
				applyTVDBArtworks(&title, ext.Artworks)

				if trans != nil {
					if trans.Name != "" {
						title.Name = trans.Name
					}
					if trans.Overview != "" {
						title.Overview = trans.Overview
					}
				}
			}
		}
	}

	// Items carrying a TMDB or IMDb ID resolve through TMDB directly; the TVDB
	// title searches below are reserved for items with neither ID.
	if !found && (title.TMDBID > 0 || strings.TrimSpace(title.IMDBID) != "") && s.tmdb != nil && s.tmdb.isConfigured() {
		tmdbTried = true
		found = s.enrichTitleFromTMDB(ctx, &title)
	}

	// Fallback: search TVDB by title/year if no TVDB ID or direct lookup failed
	if !found && s.client.isConfigured() {
		remoteID := item.IMDBID
		if mediaType == "movie" {
			searchResults, err := s.searchTVDBMovie(item.Title, item.ReleaseYear, remoteID)
			if err != nil {
				log.Printf("[metadata] custom list movie tvdb search error title=%q year=%d imdbId=%q err=%v", item.Title, item.ReleaseYear, item.IMDBID, err)
			} else if len(searchResults) == 0 {
				log.Printf("[metadata] custom list movie tvdb search returned 0 results title=%q year=%d imdbId=%q", item.Title, item.ReleaseYear, item.IMDBID)
				if item.ReleaseYear > 0 {
					log.Printf("[metadata] custom list movie tvdb search retrying without year title=%q imdbId=%q", item.Title, item.IMDBID)
					searchResults, err = s.searchTVDBMovie(item.Title, 0, remoteID)
					if err != nil {
						log.Printf("[metadata] custom list movie tvdb search (no year) error title=%q imdbId=%q err=%v", item.Title, item.IMDBID, err)
					} else if len(searchResults) > 0 {
						log.Printf("[metadata] custom list movie tvdb search (no year) found %d results title=%q imdbId=%q", len(searchResults), item.Title, item.IMDBID)
					}
				}
			}
			if err == nil && len(searchResults) > 0 {
				result, ok := selectCustomListTVDBSearchResult(item, searchResults)
				if !ok {
					log.Printf("[metadata] custom list movie tvdb search rejected nonmatching results title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, searchResults[0].Name)
				} else if result.TVDBID == "" {
					log.Printf("[metadata] custom list movie tvdb search result has no tvdb_id title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, result.Name)
				} else if tvdbID, err := strconv.ParseInt(result.TVDBID, 10, 64); err != nil {
					log.Printf("[metadata] custom list movie tvdb search result has invalid tvdb_id title=%q year=%d tvdbId=%q err=%v", item.Title, item.ReleaseYear, result.TVDBID, err)
				} else {
					title.TVDBID = tvdbID
					title.ID = fmt.Sprintf("tvdb:movie:%d", tvdbID)
					if img := newTVDBImage(result.ImageURL, "poster", 0, 0); img != nil {
						title.Poster = img
					}
					if ext, err := s.cachedMovieExtended(tvdbID, []string{"artwork"}); err == nil {
						applyTVDBMovieExtendedMetadata(&title, ext)
						applyTVDBRemoteIDs(&title, ext.RemoteIDs)
					}
					if result.Overview != "" {
						title.Overview = result.Overview
					}
					// Use translated name/overview from search result if available
					lang3 := s.client.language
					if len(result.Translations) > 0 && lang3 != "" && lang3 != "eng" {
						if v := strings.TrimSpace(result.Translations[lang3]); v != "" {
							title.Name = v
						}
					}
					if result.Overviews != nil && lang3 != "" && lang3 != "eng" && result.Overviews[lang3] != "" {
						title.Overview = result.Overviews[lang3]
						gotTranslatedOverview = true
					}
					// Fetch translations for the user's language (authoritative)
					if trans, err := s.cachedMovieTranslations(tvdbID, s.client.language); err == nil && trans != nil {
						if trans.Name != "" {
							title.Name = trans.Name
						}
						if trans.Overview != "" {
							title.Overview = trans.Overview
							gotTranslatedOverview = true
						}
					}
					found = true
				}
			}
		} else {
			searchResults, err := s.searchTVDBSeries(item.Title, item.ReleaseYear, remoteID)
			if err != nil {
				log.Printf("[metadata] custom list series tvdb search error title=%q year=%d imdbId=%q err=%v", item.Title, item.ReleaseYear, item.IMDBID, err)
			} else if len(searchResults) == 0 {
				log.Printf("[metadata] custom list series tvdb search returned 0 results title=%q year=%d imdbId=%q", item.Title, item.ReleaseYear, item.IMDBID)
				if item.ReleaseYear > 0 {
					log.Printf("[metadata] custom list series tvdb search retrying without year title=%q imdbId=%q", item.Title, item.IMDBID)
					searchResults, err = s.searchTVDBSeries(item.Title, 0, remoteID)
					if err != nil {
						log.Printf("[metadata] custom list series tvdb search (no year) error title=%q imdbId=%q err=%v", item.Title, item.IMDBID, err)
					} else if len(searchResults) > 0 {
						log.Printf("[metadata] custom list series tvdb search (no year) found %d results title=%q imdbId=%q", len(searchResults), item.Title, item.IMDBID)
					}
				}
			}
			if err == nil && len(searchResults) > 0 {
				result, ok := selectCustomListTVDBSearchResult(item, searchResults)
				if !ok {
					log.Printf("[metadata] custom list series tvdb search rejected nonmatching results title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, searchResults[0].Name)
				} else if result.TVDBID == "" {
					log.Printf("[metadata] custom list series tvdb search result has no tvdb_id title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, result.Name)
				} else if tvdbID, err := strconv.ParseInt(result.TVDBID, 10, 64); err != nil {
					log.Printf("[metadata] custom list series tvdb search result has invalid tvdb_id title=%q year=%d tvdbId=%q err=%v", item.Title, item.ReleaseYear, result.TVDBID, err)
				} else {
					title.TVDBID = tvdbID
					title.ID = fmt.Sprintf("tvdb:series:%d", tvdbID)
					if img := newTVDBImage(result.ImageURL, "poster", 0, 0); img != nil {
						title.Poster = img
					}
					if ext, err := s.cachedSeriesExtended(tvdbID, []string{"artworks"}); err == nil {
						applyTVDBArtworks(&title, ext.Artworks)
						applyTVDBRemoteIDs(&title, ext.RemoteIDs)
						if strings.TrimSpace(title.LifecycleStatus) == "" {
							title.LifecycleStatus = strings.TrimSpace(ext.Status.Name)
						}
						title.Status = seriesReleaseStatusFromTVDBExtended(ext, title)
						applyTVDBSeriesReleaseDate(&title, ext)
					}
					if result.Overview != "" {
						title.Overview = result.Overview
					}
					// Use translated name/overview from search result if available
					lang3 := s.client.language
					if len(result.Translations) > 0 && lang3 != "" && lang3 != "eng" {
						if v := strings.TrimSpace(result.Translations[lang3]); v != "" {
							title.Name = v
						}
					}
					if result.Overviews != nil && lang3 != "" && lang3 != "eng" && result.Overviews[lang3] != "" {
						title.Overview = result.Overviews[lang3]
					}
					// Fetch translations for the user's language (authoritative)
					if trans, err := s.cachedSeriesTranslations(tvdbID, s.client.language); err == nil && trans != nil {
						if trans.Name != "" {
							title.Name = trans.Name
						}
						if trans.Overview != "" {
							title.Overview = trans.Overview
						}
					}
					found = true
				}
			}
		}
	}

	if !found {
		if !tmdbTried && s.enrichTitleFromTMDB(ctx, &title) {
			found = true
		} else {
			log.Printf("[metadata] no metadata match for custom list item title=%q year=%d type=%s imdbId=%q", item.Title, item.ReleaseYear, mediaType, item.IMDBID)
		}
	}

	// Enrich movies with release data from TMDB (parallel where possible)
	if mediaType == "movie" && !liteMovieEnrichment {
		tmdbID := title.TMDBID
		if tmdbID <= 0 && title.IMDBID != "" {
			if resolved := s.getTMDBIDForIMDB(ctx, title.IMDBID); resolved > 0 {
				tmdbID = resolved
				title.TMDBID = resolved
			}
		}
		if tmdbID > 0 {
			// Run enrichMovieReleases concurrently with the hydration calls.
			// movieDetails() has singleflight dedup so both hydration calls share one HTTP request.
			var (
				customWg       sync.WaitGroup
				relTitle       models.Title // separate copy for releases to avoid data race
				hydroArtTitle  models.Title // separate copy for artwork hydration
				hydroOverview  string
				relOK          bool
				artOK          bool
				overviewFilled bool
			)
			relTitle = title
			hydroArtTitle = title

			customWg.Add(1)
			go func() {
				defer customWg.Done()
				relOK = s.enrichMovieReleases(ctx, &relTitle, tmdbID)
			}()

			customWg.Add(1)
			go func() {
				defer customWg.Done()
				// Hydrate overview from TMDB if TVDB didn't provide translated one
				if !gotTranslatedOverview {
					overviewCopy := title
					s.maybeHydrateOverviewFromTMDB(ctx, &overviewCopy, tmdbID)
					if overviewCopy.Overview != title.Overview {
						hydroOverview = overviewCopy.Overview
						overviewFilled = true
					}
				}
				// Hydrate genres/runtime and clean/text artwork variants from TMDB if missing.
				if len(title.Genres) == 0 || title.RuntimeMinutes == 0 || title.TextPoster == nil || title.TextBackdrop == nil || len(title.Backdrops) == 0 {
					artOK = s.maybeHydrateMovieArtworkFromTMDB(ctx, &hydroArtTitle, models.MovieDetailsQuery{TMDBID: int64(tmdbID)})
				}
			}()

			customWg.Wait()

			// Merge results back into title
			if relOK {
				title.Releases = relTitle.Releases
				title.Certification = relTitle.Certification
				title.Status = relTitle.Status
				title.Releases = relTitle.Releases
				title.HomeRelease = relTitle.HomeRelease
				title.Theatrical = relTitle.Theatrical
			}
			if overviewFilled {
				title.Overview = hydroOverview
			}
			if artOK {
				if title.Poster == nil && hydroArtTitle.Poster != nil {
					title.Poster = hydroArtTitle.Poster
				}
				if title.Backdrop == nil && hydroArtTitle.Backdrop != nil {
					title.Backdrop = hydroArtTitle.Backdrop
				}
				if title.TextBackdrop == nil && hydroArtTitle.TextBackdrop != nil {
					title.TextBackdrop = hydroArtTitle.TextBackdrop
				}
				title.Backdrops = mergeRankedBackdrops(title.Backdrops, hydroArtTitle.Backdrops, title.Backdrop, title.TextBackdrop)
				if title.IMDBID == "" && hydroArtTitle.IMDBID != "" {
					title.IMDBID = hydroArtTitle.IMDBID
				}
				if title.Name == "" && hydroArtTitle.Name != "" {
					title.Name = hydroArtTitle.Name
				}
				if title.Year == 0 && hydroArtTitle.Year > 0 {
					title.Year = hydroArtTitle.Year
				}
				if title.RuntimeMinutes == 0 && hydroArtTitle.RuntimeMinutes > 0 {
					title.RuntimeMinutes = hydroArtTitle.RuntimeMinutes
				}
				if title.Collection == nil && hydroArtTitle.Collection != nil {
					title.Collection = hydroArtTitle.Collection
				}
				if len(title.Genres) == 0 && len(hydroArtTitle.Genres) > 0 {
					title.Genres = hydroArtTitle.Genres
				}
			}
		}
	}

	// Series status already set from cachedSeriesExtended above

	return models.TrendingItem{
		Rank:  item.Rank,
		Title: title,
	}
}

func selectCustomListTVDBSearchResult(item mdblistItem, results []tvdbSearchResult) (tvdbSearchResult, bool) {
	for _, result := range results {
		if customListTVDBSearchResultMatches(item, result) {
			return result, true
		}
	}
	return tvdbSearchResult{}, false
}

func selectMovieDetailsTVDBSearchResult(req models.MovieDetailsQuery, results []tvdbSearchResult) (tvdbSearchResult, bool) {
	item := mdblistItem{
		Title:       req.Name,
		ReleaseYear: req.Year,
		IMDBID:      req.IMDBID,
		MediaType:   "movie",
	}
	return selectCustomListTVDBSearchResult(item, results)
}

func selectIMDBResolutionTVDBSearchResult(title string, year int, results []tvdbSearchResult) (tvdbSearchResult, bool) {
	for _, result := range results {
		if !tvdbSearchResultTitleMatches(title, result) {
			continue
		}
		if year > 0 {
			if resultYear, ok := parseTVDBSearchYear(result.Year); ok && !releaseYearsClose(year, resultYear) {
				continue
			}
		}
		if !tvdbSearchResultHasIMDBID(result) {
			continue
		}
		return result, true
	}
	return tvdbSearchResult{}, false
}

func tvdbSearchResultHasIMDBID(result tvdbSearchResult) bool {
	for _, remote := range result.RemoteIDs {
		if strings.TrimSpace(remote.ID) != "" &&
			strings.Contains(strings.ToLower(strings.TrimSpace(remote.SourceName)), "imdb") {
			return true
		}
	}
	return false
}

func releaseYearsClose(expected, actual int) bool {
	if expected <= 0 || actual <= 0 {
		return true
	}
	difference := expected - actual
	if difference < 0 {
		difference = -difference
	}
	// Movie release years commonly shift by one between announcement,
	// festival, theatrical, and regional metadata records.
	return difference <= 1
}

func (s *Service) resolveTMDBMovieByTitleYear(ctx context.Context, title string, year int) int64 {
	if ctx.Err() != nil {
		return 0
	}
	if s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return 0
	}
	cacheID := cacheKey(
		"tmdb", "resolve", "movie", "title-year", "v1",
		s.tmdb.language,
		strings.ToLower(strings.TrimSpace(title)),
		strconv.Itoa(year),
	)
	if s.idCache != nil {
		var cached cachedTMDBMovieTitleYearResolution
		if ok, _ := s.idCache.get(cacheID, &cached); ok && cached.TMDBID > 0 {
			return cached.TMDBID
		}
	}
	failureCacheID := cacheKey(cacheID, "not-found-v2")
	if s.cache != nil {
		var cached cachedTMDBMovieTitleYearResolution
		if ok, _ := s.cache.getWithMaxAge(failureCacheID, &cached, tmdbMovieTitleYearFailureTTL); ok && cached.Failed {
			return 0
		}
	}
	results, err := s.tmdb.searchTitles(ctx, title, "movie", 5, false)
	if err != nil {
		log.Printf("[metadata] tmdb movie title/year fallback search error title=%q year=%d err=%v", title, year, err)
		// Transport failures/cancellation are not evidence of an absent title.
		var status *tmdbHTTPError
		if errors.As(err, &status) && status.StatusCode == http.StatusNotFound && s.cache != nil {
			_ = s.cache.set(failureCacheID, cachedTMDBMovieTitleYearResolution{Failed: true})
		}
		return 0
	}
	selected, ok := selectTMDBMovieSearchResult(title, year, results)
	if !ok {
		log.Printf("[metadata] tmdb movie title/year fallback found no exact match title=%q year=%d results=%d", title, year, len(results))
		if s.cache != nil {
			_ = s.cache.set(failureCacheID, cachedTMDBMovieTitleYearResolution{Failed: true})
		}
		return 0
	}
	if s.idCache != nil {
		_ = s.idCache.set(cacheID, cachedTMDBMovieTitleYearResolution{TMDBID: selected.Title.TMDBID})
	}
	return selected.Title.TMDBID
}

func selectTMDBMovieSearchResult(title string, year int, results []models.SearchResult) (models.SearchResult, bool) {
	for _, result := range results {
		if !strings.EqualFold(strings.TrimSpace(result.Title.MediaType), "movie") {
			continue
		}
		if result.Title.TMDBID <= 0 {
			continue
		}
		if !normalizedListTitleYearEqual(title, result.Title.Name, year) && !normalizedListTitleYearEqual(title, result.Title.OriginalName, year) {
			continue
		}
		if year > 0 && result.Title.Year > 0 && result.Title.Year != year {
			continue
		}
		return result, true
	}
	return models.SearchResult{}, false
}

func customListTVDBSearchResultMatches(item mdblistItem, result tvdbSearchResult) bool {
	if imdbID := strings.ToLower(strings.TrimSpace(item.IMDBID)); imdbID != "" && len(result.RemoteIDs) > 0 {
		for _, remote := range result.RemoteIDs {
			if strings.EqualFold(strings.TrimSpace(remote.ID), imdbID) {
				return true
			}
		}
		return false
	}
	if !tvdbSearchResultTitleMatches(item.Title, result) {
		return false
	}
	if item.ReleaseYear <= 0 {
		return true
	}
	resultYear, ok := parseTVDBSearchYear(result.Year)
	if !ok {
		return true
	}
	return resultYear == item.ReleaseYear
}

func tvdbSearchResultTitleMatches(title string, result tvdbSearchResult) bool {
	if normalizedListTitleEqual(title, result.Name) {
		return true
	}
	for _, translation := range result.Translations {
		if normalizedListTitleEqual(title, translation) {
			return true
		}
	}
	return false
}

func normalizedListTitleEqual(left, right string) bool {
	leftNorm := normalizeListTitleForMatch(left)
	rightNorm := normalizeListTitleForMatch(right)
	if leftNorm == "" || rightNorm == "" {
		return false
	}
	return leftNorm == rightNorm || stripLeadingListTitleArticle(leftNorm) == stripLeadingListTitleArticle(rightNorm)
}

// normalizedListTitleYearEqual accepts provider display titles that append the
// already-known release year, such as "Dark Matter (2024)". Some sync sources
// use that form to disambiguate remakes while TMDB returns the canonical title
// without the suffix.
func normalizedListTitleYearEqual(left, right string, year int) bool {
	if normalizedListTitleEqual(left, right) {
		return true
	}
	if year <= 0 {
		return false
	}
	return normalizedListTitleEqual(stripTrailingListTitleYear(left, year), stripTrailingListTitleYear(right, year))
}

func stripTrailingListTitleYear(title string, year int) string {
	title = strings.TrimSpace(title)
	for _, suffix := range []string{
		fmt.Sprintf(" (%d)", year),
		fmt.Sprintf(" [%d]", year),
	} {
		if strings.HasSuffix(title, suffix) {
			return strings.TrimSpace(strings.TrimSuffix(title, suffix))
		}
	}
	return title
}

func normalizeListTitleForMatch(title string) string {
	title = strings.ToLower(strings.TrimSpace(title))
	var b strings.Builder
	lastWasSpace := true
	for _, r := range title {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastWasSpace = false
		case !lastWasSpace:
			b.WriteByte(' ')
			lastWasSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func stripLeadingListTitleArticle(title string) string {
	for _, article := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(title, article) {
			return strings.TrimSpace(strings.TrimPrefix(title, article))
		}
	}
	return title
}

func parseTVDBSearchYear(year string) (int, bool) {
	year = strings.TrimSpace(year)
	if len(year) >= 4 {
		year = year[:4]
	}
	if year == "" {
		return 0, false
	}
	parsed, err := strconv.Atoi(year)
	if err != nil || parsed <= 0 {
		return 0, false
	}
	return parsed, true
}

// GetCustomList fetches items from a custom MDBList URL and returns them as TrendingItems.
// Pre-filters watched/unreleased items before enrichment so only displayed items incur full
// TVDB lookups. Returns (items, filteredTotal, unfilteredTotal, error).
func (s *Service) GetCustomList(ctx context.Context, listURL string, opts CustomListOptions) ([]models.TrendingItem, int, int, error) {
	if opts.DeferArtwork {
		ctx = withDeferredShelfArtwork(ctx)
	}
	listURL = resolveStreamingListURL(listURL)
	hideMovies := opts.HideUnreleased || opts.HideUnreleasedMovies
	hideShows := opts.HideUnreleased || opts.HideUnreleasedShows
	filterReleases := hideMovies || hideShows
	liteMovieEnrichment := opts.Lite || opts.Limit <= 0
	cacheMode := "full"
	if opts.Lite {
		cacheMode = "fast"
	} else if liteMovieEnrichment {
		cacheMode = "lite"
	}

	// Check full-list cache first (only populated when no filtering was applied)
	cacheID := cacheKey("mdblist", "custom", "v8", cacheMode, listURL, s.client.language)
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		log.Printf("[metadata] custom list cache hit for %s (%d items)", listURL, len(cached))
		unfilteredTotal := len(cached)
		result := cached
		if filterReleases || opts.HideWatched {
			result = s.filterCachedCustomList(ctx, cached, opts)
		}
		if opts.PreQuery != nil {
			result = applyCustomListPreQuery(result, result, opts.PreQuery)
		}
		total := len(result)
		// Apply offset + limit only after request-specific filtering.
		if opts.Offset > 0 {
			if opts.Offset >= len(result) {
				return []models.TrendingItem{}, total, unfilteredTotal, nil
			}
			result = result[opts.Offset:]
		}
		if opts.Limit > 0 && opts.Limit < len(result) {
			result = result[:opts.Limit]
		}
		artworkLimit := customListArtworkLimit(opts)
		genresUpdated := false
		if opts.Lite {
			genresUpdated = s.enrichLiteMissingGenres(ctx, result)
		}
		artworkCacheUpdated := s.enrichShelfArtworkForLoad(ctx, result, artworkLimit, opts.DeferArtwork)
		if opts.Lite && (genresUpdated || artworkCacheUpdated || (opts.Offset == 0 && artworkLimit > customListLiteArtworkLimit)) {
			_ = s.cache.set(cacheID, cached)
		}
		s.finalizeTrendingReleaseStatuses(result)
		return result, total, unfilteredTotal, nil
	}

	var progressID string
	if !opts.SuppressProgress {
		// Register progress task for custom list enrichment
		progressID = "custom-list:" + listURL
		// Use caller-provided label (shelf name) if available, otherwise derive from URL
		progressLabel := opts.Label
		if progressLabel == "" {
			progressLabel = "Custom List"
			if parsed, err := url.Parse(listURL); err == nil {
				parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
				// MDBList URLs end with /json — use the segment before it
				for i := len(parts) - 1; i >= 0; i-- {
					if !strings.EqualFold(parts[i], "json") && parts[i] != "" {
						progressLabel = parts[i]
						break
					}
				}
			}
		}
		cleanup := s.startProgressTask(progressID, progressLabel, "fetching", 0)
		defer cleanup()
	}

	// Fetch raw items from MDBList API
	rawItems, err := s.cachedCustomListSource(ctx, listURL)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("failed to fetch custom MDBList: %w", err)
	}

	unfilteredTotal := len(rawItems)
	log.Printf("[metadata] fetched %d items from custom MDBList: %s", unfilteredTotal, listURL)

	remaining := rawItems

	// Pre-filter watched items (instant, uses IDs already present)
	if opts.HideWatched && opts.UserID != "" && opts.HistorySvc != nil {
		remaining = filterWatchedMDBListItems(remaining, opts.UserID, opts.HistorySvc)
	}

	// Pre-filter unreleased items (lightweight concurrent check)
	if filterReleases {
		remaining = s.preFilterUnreleasedTypes(ctx, remaining, hideMovies, hideShows)
	}

	// Sort/filter on source fields before pagination so only the page is enriched.
	if opts.PreQuery != nil {
		rows := make([]models.TrendingItem, len(remaining))
		for i, item := range remaining {
			rows[i] = buildLiteCustomListItem(item)
		}
		remaining = applyCustomListPreQuery(remaining, rows, opts.PreQuery)
	}

	filteredTotal := len(remaining)

	// Apply offset + limit to get only the items that need full enrichment
	itemsToEnrich := remaining
	if opts.Offset > 0 {
		if opts.Offset >= len(itemsToEnrich) {
			return []models.TrendingItem{}, filteredTotal, unfilteredTotal, nil
		}
		itemsToEnrich = itemsToEnrich[opts.Offset:]
	}
	if opts.Limit > 0 && opts.Limit < len(itemsToEnrich) {
		itemsToEnrich = itemsToEnrich[:opts.Limit]
	}

	log.Printf("[metadata] enriching %d items (filtered=%d, unfiltered=%d, offset=%d, limit=%d)",
		len(itemsToEnrich), filteredTotal, unfilteredTotal, opts.Offset, opts.Limit)
	if opts.Lite {
		log.Printf("[metadata] using fast custom list enrichment for %s", listURL)
	} else if liteMovieEnrichment {
		log.Printf("[metadata] using lite movie enrichment for uncapped custom list: %s", listURL)
	}

	// User-facing requests get more enrichment slots; background refreshes stay
	// quieter so they do not crowd out interactive navigation.
	if progressID != "" {
		s.updateProgressPhase(progressID, "enriching", len(itemsToEnrich))
	}
	maxConcurrentEnrich := foregroundCustomListEnrichConcurrency
	if opts.SuppressProgress {
		maxConcurrentEnrich = backgroundCustomListEnrichConcurrency
	}
	sem := make(chan struct{}, maxConcurrentEnrich)
	var wg sync.WaitGroup
	results := make([]models.TrendingItem, len(itemsToEnrich))

	for i, item := range itemsToEnrich {
		wg.Add(1)
		go func(idx int, it mdblistItem) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if opts.DeferEnrichment {
				results[idx] = buildLiteCustomListItem(it)
			} else if opts.Lite {
				results[idx] = s.enrichLiteCustomListItem(ctx, it)
			} else {
				results[idx] = s.enrichCustomListItem(ctx, it, liteMovieEnrichment)
			}
			if progressID != "" {
				s.incrementProgress(progressID)
			}
		}(i, item)
	}
	wg.Wait()
	// A cancelled request leaves unenriched slots; never cache or return them.
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	s.enrichShelfArtworkForLoad(ctx, results, customListArtworkLimit(opts), opts.DeferArtwork)

	// Only cache full-list results when no filtering was applied
	if !opts.DeferEnrichment && !opts.HideWatched && !filterReleases && opts.PreQuery == nil && opts.Offset == 0 &&
		(opts.Limit == 0 || opts.Limit >= unfilteredTotal) && len(results) > 0 {
		_ = s.cache.set(cacheID, results)
		log.Printf("[metadata] cached %d enriched items for custom list: %s", len(results), listURL)
	}

	s.finalizeTrendingReleaseStatuses(results)
	return results, filteredTotal, unfilteredTotal, nil
}

// CuratedItem represents a single item in a curated list provided by the caller.
type CuratedItem struct {
	Title     string `json:"title"`
	Year      int    `json:"year"`
	IMDBID    string `json:"imdbId"`
	TMDBID    int64  `json:"tmdbId,omitempty"`
	TVDBID    int64  `json:"tvdbId,omitempty"`
	MediaType string `json:"mediaType"`
	// Base metadata supplied by a catalog; optional fields never determine identity.
	PosterURL   string   `json:"posterUrl,omitempty"`
	BackdropURL string   `json:"backdropUrl,omitempty"`
	Overview    string   `json:"overview,omitempty"`
	Genres      []string `json:"genres,omitempty"`
	// RuntimeMinutes is optional catalog metadata (e.g. the MDBList list API).
	RuntimeMinutes int `json:"runtimeMinutes,omitempty"`
	// CatalogMetadata marks catalogs (Stremio add-ons) whose own artwork,
	// name, description and genres are kept over provider enrichment.
	CatalogMetadata bool `json:"catalogMetadata,omitempty"`
	// IMDBRating is a catalog-supplied IMDb rating (0-10).
	IMDBRating float64 `json:"imdbRating,omitempty"`
}

const tmdbMovieTitleYearFailureTTL = 10 * time.Minute

type cachedTMDBMovieTitleYearResolution struct {
	TMDBID int64 `json:"tmdbId,omitempty"`
	Failed bool  `json:"failed,omitempty"`
}

// curatedItemMediaType normalizes a curated item's media type to "movie" or "series".
func curatedItemMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "show", "series", "tv", "anime":
		return "series"
	default:
		return "movie"
	}
}

func (s *Service) curatedListCacheID(items []CuratedItem) string {
	identities := make([]string, len(items))
	for i, item := range items {
		mediaType := curatedItemMediaType(item.MediaType)
		switch {
		case strings.TrimSpace(item.IMDBID) != "":
			identities[i] = "imdb:" + strings.TrimSpace(item.IMDBID)
		case item.TMDBID > 0:
			identities[i] = fmt.Sprintf("tmdb:%s:%d", mediaType, item.TMDBID)
		case item.TVDBID > 0:
			identities[i] = fmt.Sprintf("tvdb:%s:%d", mediaType, item.TVDBID)
		default:
			identities[i] = fmt.Sprintf("title:%s:%d", strings.ToLower(strings.TrimSpace(item.Title)), item.Year)
		}
	}
	return cacheKey("curated", "v10", strings.Join(identities, ","), s.client.language)
}

func (s *Service) cachedCuratedList(ctx context.Context, cacheID, label string) ([]models.TrendingItem, bool) {
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); !ok || len(cached) == 0 {
		return nil, false
	}
	log.Printf("[metadata] curated list cache hit for %q (%d items)", label, len(cached))
	s.enrichShelfArtwork(ctx, cached, customListShelfArtworkLimit)
	s.finalizeTrendingReleaseStatuses(cached)
	return cached, true
}

// GetCuratedList enriches a caller-provided list of curated items (identified by
// IMDB ID) and returns them as TrendingItems, using the same concurrent enrichment
// pipeline as custom MDBList lists.
func (s *Service) GetCuratedList(ctx context.Context, items []CuratedItem, label string) ([]models.TrendingItem, error) {
	return s.GetCuratedListWithOptions(ctx, items, label, ShelfLoadOptions{})
}

// GetCuratedListWithOptions lets imported lists render base/cached artwork
// without waiting for optional image requests across the whole list.
//
// Enrichment runs detached from ctx (bounded by curatedEnrichmentTimeout and
// shared by concurrent requests for the same page), so a client that gives up
// still leaves the page and its titles cached for the next request.
func (s *Service) GetCuratedListWithOptions(ctx context.Context, items []CuratedItem, label string, opts ShelfLoadOptions) ([]models.TrendingItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.DeferArtwork {
		ctx = withDeferredShelfArtwork(ctx)
	}
	rawCacheID := s.curatedListCacheID(items)
	if cached, ok := s.cachedCuratedList(ctx, rawCacheID, label); ok {
		return applyCuratedCatalogMetadata(cached, items), nil
	}
	flightKey := rawCacheID
	if opts.DeferArtwork {
		flightKey += ":deferred-artwork"
	}
	results, err := s.detachedCuratedEnrichment(ctx, flightKey, func(workCtx context.Context) ([]models.TrendingItem, error) {
		return s.enrichCuratedList(workCtx, items, label, rawCacheID)
	})
	if err != nil {
		return nil, err
	}
	return applyCuratedCatalogMetadata(results, items), nil
}

// curatedEnrichmentTimeout bounds a detached curated-list enrichment pass.
const curatedEnrichmentTimeout = 4 * time.Minute

// curatedEnrichments holds in-flight detached passes, keyed by cache
// directory plus page identity so language-scoped services stay separate.
var curatedEnrichments sync.Map

// detachedCuratedEnrichment runs fetch once per key on a context that keeps
// the caller's values but not its cancellation. Waiters receive private
// copies and may leave early without stopping the pass.
func (s *Service) detachedCuratedEnrichment(ctx context.Context, key string, fetch func(context.Context) ([]models.TrendingItem, error)) ([]models.TrendingItem, error) {
	flightKey := s.cache.dir + ":" + key
	call := &cachedFetchInflightResult{done: make(chan struct{})}
	if actual, loaded := curatedEnrichments.LoadOrStore(flightKey, call); loaded {
		call = actual.(*cachedFetchInflightResult)
	} else {
		go func() {
			defer curatedEnrichments.Delete(flightKey)
			defer close(call.done)
			workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), curatedEnrichmentTimeout)
			defer cancel()
			results, err := fetch(workCtx)
			call.err = err
			if err == nil {
				call.value, call.err = json.Marshal(results)
			}
		}()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		var results []models.TrendingItem
		if err := json.Unmarshal(call.value.([]byte), &results); err != nil {
			return nil, err
		}
		return results, nil
	}
}

// completedTitleCacheKey keys one fully enriched curated-list title, so the
// same title on other lists, other pages and interrupted passes is reused.
func (s *Service) completedTitleCacheKey(item CuratedItem) string {
	raw := curatedRaw(item, 0)
	return cacheKey("curated-title", "v1", s.client.language, raw.MediaType, customListItemTitleID(raw, raw.MediaType))
}

// cachedCompletedTitle returns a completed title for item. Catalog-supplied
// metadata is applied by the caller; cached titles hold provider data only.
func (s *Service) cachedCompletedTitle(item CuratedItem) (models.Title, bool) {
	var title models.Title
	if ok, _ := s.cache.get(s.completedTitleCacheKey(item), &title); ok && title.Poster != nil {
		return title, true
	}
	return models.Title{}, false
}

// storeCompletedTitle persists a completed title under the item's identity
// and, when enrichment resolved more IDs, under those identities too.
func (s *Service) storeCompletedTitle(item CuratedItem, title models.Title) {
	if title.Poster == nil {
		return
	}
	keys := map[string]struct{}{s.completedTitleCacheKey(item): {}}
	if title.IMDBID != "" {
		keys[s.completedTitleCacheKey(CuratedItem{IMDBID: title.IMDBID, MediaType: title.MediaType})] = struct{}{}
	}
	if title.TMDBID > 0 {
		keys[s.completedTitleCacheKey(CuratedItem{TMDBID: title.TMDBID, MediaType: title.MediaType})] = struct{}{}
	}
	for key := range keys {
		_ = s.cache.set(key, title)
	}
}

func curatedIdentity(mediaType, imdbID string, tmdbID, tvdbID int64, title string, year int) string {
	switch {
	case imdbID != "":
		return "imdb:" + imdbID
	case tmdbID > 0:
		return fmt.Sprintf("tmdb:%s:%d", mediaType, tmdbID)
	case tvdbID > 0:
		return fmt.Sprintf("tvdb:%s:%d", mediaType, tvdbID)
	default:
		return fmt.Sprintf("title:%s:%d", strings.ToLower(strings.TrimSpace(title)), year)
	}
}

// enrichCuratedList is the uncached body of GetCuratedListWithOptions.
func (s *Service) enrichCuratedList(ctx context.Context, items []CuratedItem, label, rawCacheID string) ([]models.TrendingItem, error) {
	// Convert CuratedItems into mdblistItems for the shared enrichment pipeline.
	// Items may arrive identified only by TMDB ID (e.g. Letterboxd RSS) or TVDB
	// ID (e.g. Simkl); thread those IDs through and resolve a stable IMDB ID
	// when one is missing so the enrichment pipeline and cache key behave the
	// same as for IMDB-keyed MDBList lists. Titles completed earlier (on any
	// list) skip both resolution and enrichment.
	mdbItems := make([]mdblistItem, len(items))
	identities := make([]string, len(items))
	completed := make([]*models.Title, len(items))
	var resolveWG sync.WaitGroup
	resolveSlots := make(chan struct{}, 6)
	for i, ci := range items {
		resolveWG.Add(1)
		go func(i int, ci CuratedItem) {
			defer resolveWG.Done()
			mediaType := curatedItemMediaType(ci.MediaType)
			if title, ok := s.cachedCompletedTitle(ci); ok {
				completed[i] = &title
				imdbID := ci.IMDBID
				if imdbID == "" {
					imdbID = title.IMDBID
				}
				identities[i] = curatedIdentity(mediaType, imdbID, firstPositive(ci.TMDBID, title.TMDBID), ci.TVDBID, ci.Title, ci.Year)
				return
			}
			select {
			case resolveSlots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-resolveSlots }()

			tmdbID := ci.TMDBID
			if tmdbID <= 0 && ci.IMDBID == "" && ci.TVDBID <= 0 && mediaType == "movie" && strings.TrimSpace(ci.Title) != "" {
				tmdbID = s.resolveTMDBMovieByTitleYear(ctx, ci.Title, ci.Year)
			}
			imdbID := ci.IMDBID
			if imdbID == "" && tmdbID > 0 {
				tmdbMediaType := "movie"
				if mediaType == "series" {
					tmdbMediaType = "tv"
				}
				imdbID = s.getIMDBIDForTMDB(ctx, tmdbMediaType, tmdbID)
			}

			item := mdblistItem{
				Rank:        i,
				IMDBID:      imdbID,
				Title:       ci.Title,
				ReleaseYear: ci.Year,
				MediaType:   ci.MediaType,
			}
			if tmdbID > 0 {
				item.TMDBID = &tmdbID
			}
			if ci.TVDBID > 0 {
				tvdb := ci.TVDBID
				item.TVDBID = &tvdb
			}
			mdbItems[i] = item

			// Build a per-item identity for the cache key that never collapses to
			// an empty string (which would collide across distinct TMDB-only lists).
			identities[i] = curatedIdentity(mediaType, imdbID, tmdbID, ci.TVDBID, ci.Title, ci.Year)
		}(i, ci)
	}
	resolveWG.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Preserve source order in the cache key. Ranked Stremio/curated catalogs can
	// reorder the same identities without changing their membership.
	orderedIdentities := strings.Join(identities, ",")
	cacheID := cacheKey("curated", "v10", orderedIdentities, s.client.language)

	if cached, ok := s.cachedCuratedList(ctx, cacheID, label); ok {
		if rawCacheID != cacheID {
			_ = s.cache.set(rawCacheID, cached)
		}
		return cached, nil
	}

	// Register progress tracking
	progressID := "curated-list:" + label
	cleanup := s.startProgressTask(progressID, label, "enriching", len(mdbItems))
	defer cleanup()

	sem := make(chan struct{}, foregroundCustomListEnrichConcurrency)
	var wg sync.WaitGroup
	results := make([]models.TrendingItem, len(mdbItems))

	for i, item := range mdbItems {
		if completed[i] != nil {
			title := *completed[i]
			// Popularity encodes this list's rank, not the list it was cached from.
			title.Popularity = float64(100 - i)
			results[i] = models.TrendingItem{Rank: i, Title: title}
			s.incrementProgress(progressID)
			continue
		}
		wg.Add(1)
		go func(idx int, it mdblistItem) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			results[idx] = s.enrichCustomListItem(ctx, it, false)
			if ctx.Err() == nil {
				// Saved per title as it finishes, so an interrupted pass keeps
				// the work done so far.
				s.storeCompletedTitle(items[idx], results[idx].Title)
			}
			s.incrementProgress(progressID)
		}(i, item)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.enrichShelfArtwork(ctx, results, customListShelfArtworkLimit)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Re-save fresh titles with the artwork pass applied.
	for i := range results {
		if completed[i] == nil {
			s.storeCompletedTitle(items[i], results[i].Title)
		}
	}
	s.finalizeTrendingReleaseStatuses(results)

	// Cache results
	if len(results) > 0 {
		_ = s.cache.set(cacheID, results)
		if rawCacheID != cacheID {
			_ = s.cache.set(rawCacheID, results)
		}
		log.Printf("[metadata] cached %d enriched items for curated list %q", len(results), label)
	}

	return results, nil
}

func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// applyCuratedCatalogMetadata overlays metadata a catalog (a Stremio add-on)
// supplies for its own items: its artwork, name, description and genres win
// over provider data, and its IMDb rating fills a missing IMDb rating.
// results[i] corresponds to items[i]; cached lists hold provider data only,
// so another catalog's artwork never leaks through shared caches.
func applyCuratedCatalogMetadata(results []models.TrendingItem, items []CuratedItem) []models.TrendingItem {
	if len(results) != len(items) {
		return results
	}
	for i := range items {
		if items[i].CatalogMetadata {
			applyCatalogMetadataToTitle(&results[i].Title, items[i])
		}
	}
	return results
}

func applyCatalogMetadataToTitle(title *models.Title, item CuratedItem) {
	if name := strings.TrimSpace(item.Title); name != "" {
		title.Name = name
	}
	if poster := strings.TrimSpace(item.PosterURL); poster != "" {
		title.Poster = &models.Image{URL: poster, Type: "poster"}
	}
	if backdrop := strings.TrimSpace(item.BackdropURL); backdrop != "" {
		title.Backdrop = &models.Image{URL: backdrop, Type: "backdrop"}
	}
	if overview := strings.TrimSpace(item.Overview); overview != "" {
		title.Overview = overview
	}
	if len(item.Genres) > 0 {
		title.Genres = append([]string(nil), item.Genres...)
	}
	if item.IMDBRating > 0 {
		for _, rating := range title.Ratings {
			if rating.Source == "imdb" {
				return
			}
		}
		title.Ratings = append(title.Ratings, models.Rating{Source: "imdb", Value: item.IMDBRating, Max: 10})
	}
}

// ytdlpCookiesPath returns the path to the yt-dlp cookies file if it exists, or empty string.
func (s *Service) ytdlpCookiesPath() string {
	p := filepath.Join(s.cacheDir, "yt-dlp-cookies.txt")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// ExtractTrailerStreamURL uses yt-dlp to extract a direct stream URL from a YouTube video.
// The extracted URL is an MP4 that can be played directly by video players.
func (s *Service) ExtractTrailerStreamURL(ctx context.Context, videoURL string) (string, error) {
	// Check cache first (URLs are temporary but cache uses standard TTL)
	// v2: Use format 18 (combined H.264+AAC MP4) instead of HLS
	cacheID := cacheKey("trailer-stream-v2", videoURL)
	var cached string
	if ok, _ := s.cache.get(cacheID, &cached); ok && cached != "" {
		log.Printf("[metadata] trailer stream cache hit for %s", videoURL)
		return cached, nil
	}

	// Try to find yt-dlp binary
	ytdlpPath := "/usr/local/bin/yt-dlp"
	if _, err := exec.LookPath(ytdlpPath); err != nil {
		// Fall back to PATH lookup
		ytdlpPath = "yt-dlp"
		if _, err := exec.LookPath(ytdlpPath); err != nil {
			return "", fmt.Errorf("yt-dlp not found in system")
		}
	}

	// Build yt-dlp command to extract stream URL
	// -g: Get URL only (don't download)
	// --format: Prefer format 18 (360p combined H.264+AAC MP4) for best iOS compatibility
	// Format 18 is a self-contained MP4 that doesn't need merging and works natively on iOS
	args := []string{
		"-g",
		"--format", "18/22/best[ext=mp4][height<=720]/best[height<=720]/best",
		"--no-warnings",
		"--no-playlist",
	}
	if cookiesPath := s.ytdlpCookiesPath(); cookiesPath != "" {
		args = append(args, "--cookies", cookiesPath)
	}
	args = ytdlp.AppendProxyArgs(args, s.ytdlpProxyURL())
	args = append(args, videoURL)

	cmd := exec.CommandContext(ctx, ytdlpPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	log.Printf("[metadata] extracting trailer stream URL with yt-dlp")

	if err := cmd.Run(); err != nil {
		stderrStr := strings.TrimSpace(stderr.String())
		log.Printf("[metadata] yt-dlp failed: %v, stderr: %s", err, stderrStr)
		return "", fmt.Errorf("failed to extract stream URL: %s", stderrStr)
	}

	streamURL := strings.TrimSpace(stdout.String())
	if streamURL == "" {
		return "", fmt.Errorf("no stream URL extracted")
	}

	// If multiple URLs returned (video + audio), take the first one
	lines := strings.Split(streamURL, "\n")
	streamURL = strings.TrimSpace(lines[0])

	log.Printf("[metadata] extracted trailer stream URL for %s", videoURL)

	// Cache the result
	_ = s.cache.set(cacheID, streamURL)

	return streamURL, nil
}

// StreamTrailer proxies a YouTube video to the provided writer (without range support).
func (s *Service) StreamTrailer(ctx context.Context, videoURL string, w io.Writer) error {
	return s.StreamTrailerWithRange(ctx, videoURL, "", w)
}

// StreamTrailerWithRange proxies a YouTube video to the provided writer with range request support.
// It first extracts the direct stream URL (using cached value if available),
// then proxies the MP4 content directly to iOS (format 18 is already iOS-compatible).
func (s *Service) StreamTrailerWithRange(ctx context.Context, videoURL string, rangeHeader string, w io.Writer) error {
	// First, extract the direct stream URL (this uses cache if available)
	// Use a separate context with timeout for URL extraction
	extractCtx, extractCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer extractCancel()

	streamURL, err := s.ExtractTrailerStreamURL(extractCtx, videoURL)
	if err != nil {
		return fmt.Errorf("failed to get stream URL: %v", err)
	}

	log.Printf("[metadata] proxying trailer from extracted URL: %s (range: %s)", videoURL, rangeHeader)

	// Create HTTP request to fetch the stream
	req, err := http.NewRequestWithContext(ctx, "GET", streamURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %v", err)
	}

	// Set headers that YouTube expects
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Connection", "keep-alive")

	// Forward Range header if present
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}

	// Use a client with longer timeout
	client := &http.Client{
		Timeout: 5 * time.Minute,
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to fetch stream: %v", err)
	}
	defer resp.Body.Close()

	// Check for valid response (200 OK or 206 Partial Content)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("stream returned status %d", resp.StatusCode)
	}

	// Set response headers
	if rw, ok := w.(http.ResponseWriter); ok {
		rw.Header().Set("Content-Type", "video/mp4")
		rw.Header().Set("Accept-Ranges", "bytes")

		// Forward content length
		if resp.ContentLength > 0 {
			rw.Header().Set("Content-Length", fmt.Sprintf("%d", resp.ContentLength))
		}

		// Forward Content-Range for partial responses
		if contentRange := resp.Header.Get("Content-Range"); contentRange != "" {
			rw.Header().Set("Content-Range", contentRange)
		}

		// Set the status code (206 for partial content, 200 otherwise)
		if resp.StatusCode == http.StatusPartialContent {
			rw.WriteHeader(http.StatusPartialContent)
		}
	}

	// Stream the content directly to the client
	_, err = io.Copy(w, resp.Body)
	if err != nil {
		// Don't log broken pipe errors (client disconnected)
		if !strings.Contains(err.Error(), "broken pipe") {
			log.Printf("[metadata] stream copy error: %v", err)
		}
		return err
	}

	return nil
}

// PrequeueTrailer starts downloading a YouTube trailer in the background
// Returns the prequeue ID that can be used to check status and serve the file
func (s *Service) PrequeueTrailer(videoURL string) (string, error) {
	if s.trailerPrequeue == nil {
		return "", fmt.Errorf("trailer prequeue manager not initialized")
	}
	id := s.trailerPrequeue.Prequeue(videoURL)
	return id, nil
}

// GetTrailerPrequeueStatus returns the status of a prequeued trailer
func (s *Service) GetTrailerPrequeueStatus(id string) (*TrailerPrequeueItem, error) {
	if s.trailerPrequeue == nil {
		return nil, fmt.Errorf("trailer prequeue manager not initialized")
	}
	item, ok := s.trailerPrequeue.GetStatus(id)
	if !ok {
		return nil, fmt.Errorf("trailer not found: %s", id)
	}
	return item, nil
}

// ServePrequeuedTrailer serves a downloaded trailer file with proper range request support
func (s *Service) ServePrequeuedTrailer(id string, w http.ResponseWriter, r *http.Request) error {
	if s.trailerPrequeue == nil {
		return fmt.Errorf("trailer prequeue manager not initialized")
	}
	return s.trailerPrequeue.ServeTrailer(id, w, r)
}

// topTenMovieGenres are the TMDB movie genre IDs sampled for cross-list scoring.
var topTenMovieGenres = []int64{28, 18, 35, 53, 878} // Action, Drama, Comedy, Thriller, Sci-Fi

// topTenTVGenres are the TMDB TV genre IDs sampled for cross-list scoring.
var topTenTVGenres = []int64{18, 35, 80, 10759, 10765} // Drama, Comedy, Crime, Action&Adventure, Sci-Fi&Fantasy

// topTenNetworkLists are the MDBList URLs for streaming network top-10 lists.
// These mirror the hardcoded network sources shown on the frontend lists page.
var topTenNetworkLists = []struct {
	name string
	url  string
}{
	{"netflix-movies", "https://mdblist.com/lists/snoak/netflix-top-10-movies/json"},
	{"netflix-shows", "https://mdblist.com/lists/snoak/netflix-top-10-shows/json"},
	{"disney-movies", "https://mdblist.com/lists/snoak/disney-plus-top-10-movies/json"},
	{"disney-shows", "https://mdblist.com/lists/snoak/disney-plus-top-10-tv-shows/json"},
	{"amazon-movies", "https://mdblist.com/lists/snoak/amazon-prime-top-10-movies/json"},
	{"amazon-shows", "https://mdblist.com/lists/snoak/amazon-prime-top-10-tv-shows/json"},
	{"appletv-movies", "https://mdblist.com/lists/snoak/apple-tv-top-10-movies/json"},
	{"appletv-shows", "https://mdblist.com/lists/snoak/apple-tv-top-10-tv-shows/json"},
	{"paramount-movies", "https://mdblist.com/lists/snoak/paramount-plus-top-10-movies/json"},
	{"paramount-shows", "https://mdblist.com/lists/snoak/paramount-plus-top-10-tv-shows/json"},
	{"hbo-movies", "https://mdblist.com/lists/snoak/hbo-top-10-movies-2/json"},
	{"hbo-shows", "https://mdblist.com/lists/snoak/hbo-top-10-tv-shows/json"},
	{"hulu-movies", "https://mdblist.com/lists/azodath/top-hulu-movies/json"},
	{"hulu-shows", "https://mdblist.com/lists/azodath/top-hulu-shows/json"},
	{"crunchyroll-movies", "https://mdblist.com/lists/snoak/trending-anime-movies/json"},
	{"crunchyroll-shows", "https://mdblist.com/lists/snoak/trending-anime-shows/json"},
}

// topTenDailyPopularityLists are broad daily popularity charts. They catch
// titles that are hot across providers, including services without a dedicated
// provider top-10 source in topTenNetworkLists.
var topTenDailyPopularityLists = []struct {
	name string
	url  string
}{
	{"justwatch-us-movies", "https://mdblist.com/lists/snoak/todays-most-popular-movies-in-the-us/json"},
	{"justwatch-us-shows", "https://mdblist.com/lists/snoak/todays-most-popular-shows-in-the-us/json"},
}

// topTenSource groups a fetched item list with its source weight.
type topTenSource struct {
	name   string
	items  []models.TrendingItem
	weight float64
}

type topTenDebugEntry struct {
	Name                string
	MediaType           string
	Year                int
	ListCount           int
	SourceNames         []string
	ProviderListCount   int
	BaseScore           float64
	YearMultiplier      float64
	DiversityMultiplier float64
	TodayMultiplier     float64
	FinalScore          float64
}

type TopTenDebugEntry struct {
	Name                string   `json:"name"`
	MediaType           string   `json:"mediaType"`
	Year                int      `json:"year"`
	ListCount           int      `json:"listCount"`
	SourceNames         []string `json:"sourceNames"`
	ProviderListCount   int      `json:"providerListCount"`
	BaseScore           float64  `json:"baseScore"`
	YearMultiplier      float64  `json:"yearMultiplier"`
	DiversityMultiplier float64  `json:"diversityMultiplier"`
	TodayMultiplier     float64  `json:"todayMultiplier"`
	FinalScore          float64  `json:"finalScore"`
}

// GetTopTen returns TMDB's daily trending chart. The mixed variant takes the
// first five eligible movies and shows and interleaves them in source order.
// customListURLs remains in the interface for compatibility with the retired
// multi-source implementation and is intentionally ignored by the daily chart.
func (s *Service) GetTopTen(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, error) {
	items, err := s.GetTopTenCandidates(ctx, mediaType, customListURLs)
	if err != nil {
		return nil, err
	}
	return selectDailyTopTen(items, mediaType), nil
}

// GetTopTenCandidates returns enough ordered daily-trending candidates for the
// HTTP handler to apply profile visibility rules before choosing the final ten.
func (s *Service) GetTopTenCandidates(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, error) {
	var cached []models.TrendingItem
	cacheID := topTenCacheKey(mediaType, customListURLs, s.client.language)
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		return cached, nil
	}

	items, _, err := s.refreshTopTenCache(ctx, mediaType, customListURLs)
	return items, err
}

func (s *Service) GetTopTenDebug(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, []TopTenDebugEntry, error) {
	items, err := s.GetTopTen(ctx, mediaType, customListURLs)
	return items, nil, err
}

func (s *Service) getDailyTopTenCandidates(ctx context.Context, mediaType string) ([]models.TrendingItem, error) {
	normalized := normalizeTopTenMediaType(mediaType)
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	if normalized == "movie" || normalized == "tv" {
		if normalized == "movie" {
			return s.releasedDailyTrendingMovies(ctx, 20)
		}
		return s.tmdb.trendingDaily(ctx, normalized)
	}

	type result struct {
		mediaType string
		items     []models.TrendingItem
		err       error
	}
	results := make(chan result, 2)
	for _, kind := range []string{"movie", "tv"} {
		kind := kind
		go func() {
			var items []models.TrendingItem
			var err error
			if kind == "movie" {
				items, err = s.releasedDailyTrendingMovies(ctx, 20)
			} else {
				items, err = s.tmdb.trendingDaily(ctx, kind)
			}
			results <- result{mediaType: kind, items: items, err: err}
		}()
	}

	var movies, shows []models.TrendingItem
	for range 2 {
		result := <-results
		if result.err != nil {
			return nil, result.err
		}
		if result.mediaType == "movie" {
			movies = result.items
		} else {
			shows = result.items
		}
	}
	return interleaveDailyTrending(movies, shows, 0), nil
}

func (s *Service) releasedDailyTrendingMovies(ctx context.Context, target int) ([]models.TrendingItem, error) {
	if target < 1 {
		target = 10
	}
	const maxPages = 3
	released := make([]models.TrendingItem, 0, target)
	seen := make(map[int64]struct{}, target)
	for page := 1; page <= maxPages && len(released) < target; page++ {
		items, err := s.tmdb.trendingDailyPage(ctx, "movie", page)
		if err != nil {
			if page == 1 {
				return nil, err
			}
			log.Printf("[topten] daily movie backfill page %d skipped: %v", page, err)
			break
		}
		items = s.filterReleasedDailyTrendingMovies(ctx, items)
		for _, item := range items {
			if _, ok := seen[item.Title.TMDBID]; ok {
				continue
			}
			seen[item.Title.TMDBID] = struct{}{}
			released = append(released, item)
		}
	}
	for i := range released {
		released[i].Rank = i + 1
	}
	return released, nil
}

func (s *Service) filterReleasedDailyTrendingMovies(ctx context.Context, items []models.TrendingItem) []models.TrendingItem {
	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	for i := range items {
		if items[i].Title.TMDBID <= 0 {
			continue
		}
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichMovieReleases(ctx, &items[index].Title, items[index].Title.TMDBID)
		}(i)
	}
	wg.Wait()

	released := make([]models.TrendingItem, 0, len(items))
	for _, item := range items {
		status := models.MovieReleaseStatus(item.Title)
		item.Title.Status = status
		if status == models.MovieReleaseStatusReleased {
			released = append(released, item)
		}
	}
	return released
}

func normalizeTopTenMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies":
		return "movie"
	case "tv", "series", "show", "shows":
		return "tv"
	default:
		return "all"
	}
}

func selectDailyTopTen(items []models.TrendingItem, mediaType string) []models.TrendingItem {
	if normalizeTopTenMediaType(mediaType) != "all" {
		limit := minInt(10, len(items))
		selected := append([]models.TrendingItem(nil), items[:limit]...)
		for i := range selected {
			selected[i].Rank = i + 1
		}
		return selected
	}

	movies := make([]models.TrendingItem, 0, 5)
	shows := make([]models.TrendingItem, 0, 5)
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item.Title.MediaType), "movie") {
			movies = append(movies, item)
		} else if isTopTenTVTitle(item.Title) {
			shows = append(shows, item)
		}
	}
	return interleaveDailyTrending(movies, shows, 5)
}

func interleaveDailyTrending(movies, shows []models.TrendingItem, perTypeLimit int) []models.TrendingItem {
	if perTypeLimit <= 0 {
		perTypeLimit = maxInt(len(movies), len(shows))
	}
	result := make([]models.TrendingItem, 0, minInt(perTypeLimit, len(movies))+minInt(perTypeLimit, len(shows)))
	for i := 0; i < perTypeLimit; i++ {
		if i < len(movies) {
			result = append(result, movies[i])
		}
		if i < len(shows) {
			result = append(result, shows[i])
		}
	}
	for i := range result {
		result[i].Rank = i + 1
	}
	return result
}

// GetLegacyTopTenDebug preserves the original multi-source scoring engine for
// evaluation or a future rollback without keeping it on the production path.
func (s *Service) GetLegacyTopTenDebug(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, []TopTenDebugEntry, error) {
	return s.getLegacyTopTenUncached(ctx, mediaType, customListURLs)
}

func (s *Service) getLegacyTopTenUncached(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, []TopTenDebugEntry, error) {
	normalized := strings.ToLower(strings.TrimSpace(mediaType))
	switch normalized {
	case "movie", "movies":
		normalized = "movie"
	case "tv", "series", "show", "shows":
		normalized = "tv"
	default:
		normalized = "all"
	}

	var (
		mu      sync.Mutex
		sources []topTenSource
		wg      sync.WaitGroup
	)

	const (
		topTenLimit               = 10
		topTenPreliminaryLimit    = 40
		topTenTrendingWeight      = 0.75
		topTenNetworkWeight       = 5.0
		topTenDailyPopularWeight  = 8.0
		topTenCustomWeight        = 4.0
		topTenGenreDiscoverWeight = 1.5
	)

	add := func(name string, weight float64, fn func() ([]models.TrendingItem, error)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := fn()
			if err != nil {
				log.Printf("[topten] source %q skipped: %v", name, err)
				return
			}
			if len(items) == 0 {
				return
			}
			mu.Lock()
			sources = append(sources, topTenSource{name: name, items: items, weight: weight})
			mu.Unlock()
		}()
	}

	// Trending is only a fallback signal here. Daily provider charts should dominate
	// the ranking so the result feels distinct from generic "trending".
	if normalized == "all" || normalized == "movie" {
		add("trending-movies", topTenTrendingWeight, func() ([]models.TrendingItem, error) {
			return s.Trending(ctx, "movie")
		})
	}
	if normalized == "all" || normalized == "tv" {
		add("trending-tv", topTenTrendingWeight, func() ([]models.TrendingItem, error) {
			return s.Trending(ctx, "tv")
		})
	}

	// Streaming network top-10 lists are the most direct "today" signal.
	for _, nl := range topTenNetworkLists {
		nl := nl
		isTV := strings.HasSuffix(nl.name, "-shows")
		isMovie := strings.HasSuffix(nl.name, "-movies")
		if (normalized == "tv" && isMovie) || (normalized == "movie" && isTV) {
			continue
		}
		add(nl.name, topTenNetworkWeight, func() ([]models.TrendingItem, error) {
			return s.getTopTenListSource(ctx, nl.url, 10)
		})
	}

	// Broad daily popularity charts are a strong "today" signal and also cover
	// provider gaps, for example MGM+ titles that do not appear in the built-in
	// Netflix/Disney/Amazon/Apple/Paramount/HBO/Hulu provider lists.
	for _, dl := range topTenDailyPopularityLists {
		dl := dl
		isTV := strings.HasSuffix(dl.name, "-shows")
		isMovie := strings.HasSuffix(dl.name, "-movies")
		if (normalized == "tv" && isMovie) || (normalized == "movie" && isTV) {
			continue
		}
		add(dl.name, topTenDailyPopularWeight, func() ([]models.TrendingItem, error) {
			return s.getTopTenListSource(ctx, dl.url, 20)
		})
	}

	// Additional caller-provided MDBList URLs carry similar "what's hot now" value.
	for _, u := range customListURLs {
		u := u
		add("mdblist:"+u, topTenCustomWeight, func() ([]models.TrendingItem, error) {
			return s.getTopTenListSource(ctx, u, 10)
		})
	}

	// Genre discovery is a low-weight recall source. It broadens the candidate pool
	// so fresh releases that have not yet saturated cross-list charts still have a path in.
	if normalized == "all" || normalized == "movie" {
		for _, genreID := range topTenMovieGenres {
			genreID := genreID
			add(fmt.Sprintf("genre-movie-%d", genreID), topTenGenreDiscoverWeight, func() ([]models.TrendingItem, error) {
				items, _, err := s.DiscoverByGenre(ctx, "movie", genreID, 20, 0)
				return items, err
			})
		}
	}
	if normalized == "all" || normalized == "tv" {
		for _, genreID := range topTenTVGenres {
			genreID := genreID
			add(fmt.Sprintf("genre-tv-%d", genreID), topTenGenreDiscoverWeight, func() ([]models.TrendingItem, error) {
				items, _, err := s.DiscoverByGenre(ctx, "tv", genreID, 20, 0)
				return items, err
			})
		}
	}

	wg.Wait()

	log.Printf("[topten] aggregating from %d sources (mediaType=%s)", len(sources), normalized)
	results, debugEntries := aggregateTopTenWithDebug(sources, topTenPreliminaryLimit)
	todayMultipliers := s.applyTopTenTodayBoosts(ctx, results, normalized)
	if normalized == "tv" || normalized == "all" {
		applyTopTenTVProviderGate(results, debugEntries)
	}
	if normalized == "all" {
		applyTopTenCrossMediaBalance(results, debugEntries)
	}
	s.logTopTenDebug(results, debugEntries, todayMultipliers)
	debugList := make([]TopTenDebugEntry, 0, len(results))
	for _, item := range results {
		key := topTenCandidateKey(item.Title)
		entry, ok := debugEntries[key]
		if !ok {
			continue
		}
		if multiplier, ok := todayMultipliers[key]; ok && multiplier > 0 {
			entry.TodayMultiplier = multiplier
		}
		entry.FinalScore = item.Title.Popularity
		debugList = append(debugList, TopTenDebugEntry{
			Name:                entry.Name,
			MediaType:           entry.MediaType,
			Year:                entry.Year,
			ListCount:           entry.ListCount,
			SourceNames:         append([]string(nil), entry.SourceNames...),
			ProviderListCount:   entry.ProviderListCount,
			BaseScore:           entry.BaseScore,
			YearMultiplier:      entry.YearMultiplier,
			DiversityMultiplier: entry.DiversityMultiplier,
			TodayMultiplier:     entry.TodayMultiplier,
			FinalScore:          entry.FinalScore,
		})
	}
	if len(results) > topTenLimit {
		results = results[:topTenLimit]
		debugList = debugList[:topTenLimit]
	}
	s.enrichShelfArtwork(ctx, results, len(results))
	for i := range results {
		results[i].Rank = i + 1
	}
	log.Printf("[topten] returning %d items", len(results))
	return results, debugList, nil
}

// aggregateTopTen scores and deduplicates items across all sources, returning
// the top `limit` items by cross-list frequency and weighted rank score.
func aggregateTopTen(sources []topTenSource, limit int) []models.TrendingItem {
	results, _ := aggregateTopTenWithDebug(sources, limit)
	return results
}

func aggregateTopTenWithDebug(sources []topTenSource, limit int) ([]models.TrendingItem, map[string]topTenDebugEntry) {
	type candidate struct {
		best      models.TrendingItem
		score     float64
		listCount int
		sourceSet map[string]struct{}
	}

	candidates := make(map[string]*candidate)

	// Prefer the item with more metadata fields populated.
	richer := func(a, b models.TrendingItem) models.TrendingItem {
		score := func(t models.Title) int {
			n := 0
			if t.IMDBID != "" {
				n++
			}
			if t.TMDBID > 0 {
				n++
			}
			if t.TVDBID > 0 {
				n++
			}
			if t.Poster != nil {
				n++
			}
			if t.Backdrop != nil {
				n++
			}
			if t.Overview != "" {
				n++
			}
			return n
		}
		if score(b.Title) > score(a.Title) {
			return b
		}
		return a
	}

	for _, src := range sources {
		for i, item := range src.items {
			rank := i + 1
			// Log2-based scoring compresses rank differences so lower-ranked items
			// on authoritative lists aren't brutally penalised vs rank-1 items on
			// smaller lists. rank 1 = 100, rank 2 = 63, rank 10 = 29, rank 50 = 17.
			rankScore := src.weight * (100.0 / math.Log2(float64(rank)+1))
			key := topTenCandidateKey(item.Title)
			if c, ok := candidates[key]; ok {
				c.score += rankScore
				c.listCount++
				c.sourceSet[src.name] = struct{}{}
				c.best = richer(c.best, item)
			} else {
				candidates[key] = &candidate{
					best:      item,
					score:     rankScore,
					listCount: 1,
					sourceSet: map[string]struct{}{src.name: {}},
				}
			}
		}
	}

	// Apply cross-list bonus: each additional list adds +30% to total score.
	// Apply a light year-based recency multiplier. Stronger "today" recency is
	// layered in a second pass with actual episode/release timing data.
	currentYear := time.Now().Year()
	results := make([]models.TrendingItem, 0, len(candidates))
	debugEntries := make(map[string]topTenDebugEntry, len(candidates))
	for _, c := range candidates {
		bonus := 1.0 + 0.3*float64(c.listCount-1)
		item := c.best
		score := c.score * bonus
		// Recency boost: newer releases score higher to surface fresh content.
		yearDiff := currentYear - item.Title.Year
		yearMultiplier := 1.0
		switch {
		case yearDiff <= 0: // current year
			yearMultiplier = 1.5
		case yearDiff == 1: // last year
			yearMultiplier = 1.25
		case yearDiff == 2: // two years ago
			yearMultiplier = 1.1
		}
		score *= yearMultiplier
		diversityMultiplier := topTenSourceDiversityMultiplier(item.Title, c.listCount)
		score *= diversityMultiplier
		item.Title.Popularity = score
		results = append(results, item)
		sourceNames := make([]string, 0, len(c.sourceSet))
		providerListCount := 0
		for name := range c.sourceSet {
			sourceNames = append(sourceNames, name)
			if isTopTenProviderSource(name) {
				providerListCount++
			}
		}
		sort.Strings(sourceNames)
		key := topTenCandidateKey(item.Title)
		debugEntries[key] = topTenDebugEntry{
			Name:                item.Title.Name,
			MediaType:           item.Title.MediaType,
			Year:                item.Title.Year,
			ListCount:           c.listCount,
			SourceNames:         sourceNames,
			ProviderListCount:   providerListCount,
			BaseScore:           score,
			YearMultiplier:      yearMultiplier,
			DiversityMultiplier: diversityMultiplier,
			TodayMultiplier:     1.0,
			FinalScore:          score,
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Title.Popularity > results[j].Title.Popularity
	})

	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	for i := range results {
		results[i].Rank = i + 1
	}
	return results, debugEntries
}

func (s *Service) applyTopTenTodayBoosts(ctx context.Context, items []models.TrendingItem, normalized string) map[string]float64 {
	now := time.Now()
	todayMultipliers := make(map[string]float64, len(items))
	for i := range items {
		multiplier := topTenMovieReleaseMultiplier(items[i].Title, now)
		items[i].Title.Popularity *= multiplier
		todayMultipliers[topTenCandidateKey(items[i].Title)] = multiplier
	}

	if normalized == "movie" {
		sort.Slice(items, func(i, j int) bool {
			return items[i].Title.Popularity > items[j].Title.Popularity
		})
		return todayMultipliers
	}

	type tvBoost struct {
		index      int
		multiplier float64
	}

	tvIndexes := make([]int, 0, len(items))
	for i := range items {
		if isTopTenTVTitle(items[i].Title) {
			tvIndexes = append(tvIndexes, i)
		}
	}
	if len(tvIndexes) == 0 {
		sort.Slice(items, func(i, j int) bool {
			return items[i].Title.Popularity > items[j].Title.Popularity
		})
		return todayMultipliers
	}

	boostCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	const maxConcurrent = 4
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	boosts := make(chan tvBoost, len(tvIndexes))

	for _, idx := range tvIndexes {
		idx := idx
		title := items[idx].Title
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			details, err := s.SeriesDetailsLite(boostCtx, models.SeriesDetailsQuery{
				Name:   title.Name,
				Year:   title.Year,
				TVDBID: title.TVDBID,
				TMDBID: title.TMDBID,
				IMDBID: title.IMDBID,
			})
			if err != nil || details == nil {
				return
			}
			boosts <- tvBoost{index: idx, multiplier: topTenTVEpisodeRecencyMultiplier(*details, now)}
		}()
	}

	wg.Wait()
	close(boosts)

	for boost := range boosts {
		if boost.multiplier > 1.0 {
			items[boost.index].Title.Popularity *= boost.multiplier
			key := topTenCandidateKey(items[boost.index].Title)
			todayMultipliers[key] *= boost.multiplier
		}
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].Title.Popularity > items[j].Title.Popularity
	})
	return todayMultipliers
}

func (s *Service) logTopTenDebug(items []models.TrendingItem, debugEntries map[string]topTenDebugEntry, todayMultipliers map[string]float64) {
	limit := len(items)
	if limit > 15 {
		limit = 15
	}
	for i := 0; i < limit; i++ {
		item := items[i]
		key := topTenCandidateKey(item.Title)
		entry, ok := debugEntries[key]
		if !ok {
			log.Printf("[topten] rank=%d name=%q final=%.2f sources=unknown", i+1, item.Title.Name, item.Title.Popularity)
			continue
		}
		if multiplier, ok := todayMultipliers[key]; ok && multiplier > 0 {
			entry.TodayMultiplier = multiplier
		}
		entry.FinalScore = item.Title.Popularity
		log.Printf(
			"[topten] rank=%d name=%q type=%s year=%d lists=%d providerLists=%d base=%.2f yearMult=%.2f diversityMult=%.2f todayMult=%.2f final=%.2f sources=%s",
			i+1,
			entry.Name,
			entry.MediaType,
			entry.Year,
			entry.ListCount,
			entry.ProviderListCount,
			entry.BaseScore,
			entry.YearMultiplier,
			entry.DiversityMultiplier,
			entry.TodayMultiplier,
			entry.FinalScore,
			strings.Join(entry.SourceNames, ","),
		)
	}
}

func applyTopTenTVProviderGate(items []models.TrendingItem, debugEntries map[string]topTenDebugEntry) {
	for i := range items {
		entry := items[i]
		if !isTopTenTVTitle(entry.Title) {
			continue
		}
		debugEntry, ok := debugEntries[topTenCandidateKey(entry.Title)]
		if !ok {
			continue
		}
		providerCount := debugEntry.ProviderListCount
		hasTrendingOnly := debugEntry.ListCount > providerCount
		if providerCount == 0 {
			items[i].Title.Popularity *= 0.35
			continue
		}
		if providerCount == 1 && hasTrendingOnly {
			items[i].Title.Popularity *= 0.9
		}
		if providerCount >= 2 && hasTrendingOnly && debugEntry.Year <= time.Now().Year()-10 {
			items[i].Title.Popularity *= 0.6
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Title.Popularity > items[j].Title.Popularity
	})
}

func applyTopTenCrossMediaBalance(items []models.TrendingItem, debugEntries map[string]topTenDebugEntry) {
	const tvOverallMultiplier = 1.18
	for i := range items {
		if !isTopTenTVTitle(items[i].Title) {
			continue
		}
		items[i].Title.Popularity *= tvOverallMultiplier
		if entry, ok := debugEntries[topTenCandidateKey(items[i].Title)]; ok {
			entry.FinalScore = items[i].Title.Popularity
			debugEntries[topTenCandidateKey(items[i].Title)] = entry
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Title.Popularity > items[j].Title.Popularity
	})
}

func topTenCandidateKey(t models.Title) string {
	if t.IMDBID != "" {
		return "imdb:" + t.IMDBID
	}
	if t.TMDBID > 0 {
		return fmt.Sprintf("tmdb:%s:%d", t.MediaType, t.TMDBID)
	}
	return fmt.Sprintf("name:%s:%d:%s", strings.ToLower(strings.TrimSpace(t.Name)), t.Year, t.MediaType)
}

func isTopTenProviderSource(name string) bool {
	return strings.HasSuffix(name, "-shows") || strings.HasSuffix(name, "-movies") || strings.HasPrefix(name, "mdblist:")
}

func isTopTenTVTitle(title models.Title) bool {
	mediaType := strings.ToLower(strings.TrimSpace(title.MediaType))
	return mediaType == "series" || mediaType == "tv" || mediaType == "show" || mediaType == "shows"
}

func topTenMovieReleaseMultiplier(title models.Title, now time.Time) float64 {
	if !strings.EqualFold(strings.TrimSpace(title.MediaType), "movie") {
		return 1.0
	}

	candidates := make([]time.Time, 0, 4)
	if title.HomeRelease != nil {
		if d := parseTopTenDate(title.HomeRelease.Date); !d.IsZero() && !d.After(now) {
			candidates = append(candidates, d)
		}
	}
	if title.Theatrical != nil {
		if d := parseTopTenDate(title.Theatrical.Date); !d.IsZero() && !d.After(now) {
			candidates = append(candidates, d)
		}
	}
	for _, release := range title.Releases {
		if d := parseTopTenDate(release.Date); !d.IsZero() && !d.After(now) {
			candidates = append(candidates, d)
		}
	}

	if len(candidates) == 0 {
		return 1.0
	}

	latest := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.After(latest) {
			latest = candidate
		}
	}

	days := now.Sub(latest).Hours() / 24
	switch {
	case days <= 14:
		return 1.3
	case days <= 30:
		return 1.18
	case days <= 60:
		return 1.08
	default:
		return 1.0
	}
}

func topTenSourceDiversityMultiplier(title models.Title, listCount int) float64 {
	if listCount >= 3 {
		return 1.0
	}

	year := title.Year
	if year <= 0 {
		return 1.0
	}

	ageYears := time.Now().Year() - year
	if ageYears <= 2 {
		return 1.0
	}

	if isTopTenTVTitle(title) {
		switch listCount {
		case 1:
			if ageYears >= 8 {
				return 0.72
			}
			if ageYears >= 5 {
				return 0.82
			}
		case 2:
			if ageYears >= 8 {
				return 0.88
			}
		}
		return 1.0
	}

	if strings.EqualFold(strings.TrimSpace(title.MediaType), "movie") && listCount == 1 && ageYears >= 5 {
		return 0.85
	}

	return 1.0
}

func topTenTVEpisodeRecencyMultiplier(details models.SeriesDetails, now time.Time) float64 {
	latestPast, nearestFuture := topTenEpisodeWindows(details, now)
	multiplier := 1.0

	if !latestPast.IsZero() {
		days := now.Sub(latestPast).Hours() / 24
		switch {
		case days <= 3:
			multiplier *= 1.55
		case days <= 7:
			multiplier *= 1.4
		case days <= 14:
			multiplier *= 1.25
		case days <= 30:
			multiplier *= 1.12
		}
	}

	if !nearestFuture.IsZero() {
		days := nearestFuture.Sub(now).Hours() / 24
		switch {
		case days <= 3:
			multiplier *= 1.08
		case days <= 7:
			multiplier *= 1.04
		}
	}

	if multiplier == 1.0 && strings.EqualFold(strings.TrimSpace(details.Title.LifecycleStatus), "Continuing") {
		multiplier = 1.03
	}

	return multiplier
}

func topTenEpisodeWindows(details models.SeriesDetails, now time.Time) (time.Time, time.Time) {
	var latestPast time.Time
	var nearestFuture time.Time

	for _, season := range details.Seasons {
		for _, episode := range season.Episodes {
			airTime := parseTopTenEpisodeTime(episode)
			if airTime.IsZero() {
				continue
			}
			if airTime.After(now) {
				if nearestFuture.IsZero() || airTime.Before(nearestFuture) {
					nearestFuture = airTime
				}
				continue
			}
			if latestPast.IsZero() || airTime.After(latestPast) {
				latestPast = airTime
			}
		}
	}

	return latestPast, nearestFuture
}

func parseTopTenEpisodeTime(episode models.SeriesEpisode) time.Time {
	if ts := strings.TrimSpace(episode.AiredDateTimeUTC); ts != "" {
		if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			return parsed
		}
	}
	return parseTopTenDate(strings.TrimSpace(episode.AiredDate))
}

func parseTopTenDate(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}

	layouts := []string{
		time.RFC3339,
		"2006-01-02",
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func isDateBasedSeriesClassification(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.NewReplacer("_", " ", "-", " ").Replace(normalized)
	normalized = strings.Join(strings.Fields(normalized), " ")
	switch normalized {
	case "talk", "talk show", "news", "game show", "soap", "soap opera":
		return true
	default:
		return false
	}
}

// Big Brother (US) releases use season/episode numbering despite its Game Show
// genre. Match stable IDs so localized titles and cached metadata behave alike.
func hasSeasonEpisodeReleaseException(title *models.Title) bool {
	return title != nil && (title.TVDBID == 76706 || title.TMDBID == 10160 ||
		strings.EqualFold(strings.TrimSpace(title.IMDBID), "tt0251497"))
}

func applyDateBasedSeriesClassification(title *models.Title) (bool, string) {
	if title == nil {
		return false, ""
	}
	if hasSeasonEpisodeReleaseException(title) {
		changed := title.IsDaily
		title.IsDaily = false
		return changed, "season/episode exception"
	}
	if title.IsDaily {
		return false, ""
	}
	for _, genre := range title.Genres {
		if isDateBasedSeriesClassification(genre) {
			title.IsDaily = true
			return true, genre
		}
	}
	return false, ""
}
