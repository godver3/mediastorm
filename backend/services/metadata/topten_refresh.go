package metadata

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

// SetRatingItemsProvider sets a function that returns all items (across all users)
// that should have ratings cached — watchlist, continue watching, user custom lists, etc.
func (s *Service) SetRatingItemsProvider(fn func() []RatingItem) {
	s.ratingItemsFn = fn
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
