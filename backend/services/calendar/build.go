package calendar

import (
	"context"
	"log"
	"novastream/models"
	"sort"
	"sync"
	"time"
)

func (s *Service) refreshAllLite(md MetadataService, skipFresherThan time.Duration) {
	allUsers := s.usersNeedingRefresh(s.liteCache, skipFresherThan, "calendar-lite")
	if len(allUsers) == 0 {
		return
	}

	workers := calendarLiteRefreshWorkers
	if workers > len(allUsers) {
		workers = len(allUsers)
	}
	if workers <= 1 {
		for _, u := range allUsers {
			s.buildAndCacheLiteUserCalendar(u.ID, true, md)
		}
		return
	}

	userCh := make(chan string, len(allUsers))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for userID := range userCh {
				s.buildAndCacheLiteUserCalendar(userID, true, md)
			}
		}()
	}

	for _, u := range allUsers {
		userCh <- u.ID
	}
	close(userCh)
	wg.Wait()
}

// refreshAll rebuilds calendar data for all users (except those fresher than
// skipFresherThan when it is positive).
func (s *Service) refreshAll(md MetadataService, skipFresherThan time.Duration) {
	allUsers := s.usersNeedingRefresh(s.cache, skipFresherThan, "calendar")
	if len(allUsers) == 0 {
		return
	}

	workers := calendarRefreshConcurrency
	if workers > len(allUsers) {
		workers = len(allUsers)
	}
	if workers <= 1 {
		for _, u := range allUsers {
			s.buildAndCacheUserCalendarWith(u.ID, true, md)
		}
		return
	}

	userCh := make(chan string, len(allUsers))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for userID := range userCh {
				s.buildAndCacheUserCalendarWith(userID, true, md)
			}
		}()
	}

	for _, u := range allUsers {
		userCh <- u.ID
	}
	close(userCh)
	wg.Wait()
}

func (s *Service) buildAndCacheUserCalendar(userID string, force bool) *userCalendar {
	return s.buildAndCacheUserCalendarWith(userID, force, nil)
}

// buildAndCacheUserCalendarWith is the single-flighted full build. md, when
// non-nil, is a refresh cycle's shared metadata memo.
func (s *Service) buildAndCacheUserCalendarWith(userID string, force bool, md MetadataService) *userCalendar {
	for {
		s.mu.RLock()
		cached := s.cache[userID]
		waitCh := s.building[userID]
		s.mu.RUnlock()

		if cached != nil && !force {
			return cached
		}
		if waitCh != nil {
			<-waitCh
			// The build we waited on is as fresh as a forced one would be.
			force = false
			continue
		}

		s.mu.Lock()
		cached = s.cache[userID]
		waitCh = s.building[userID]
		if cached != nil && !force {
			s.mu.Unlock()
			return cached
		}
		if waitCh == nil {
			waitCh = make(chan struct{})
			s.building[userID] = waitCh
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
	}

	start := time.Now()
	log.Printf("[calendar] build start user=%s force=%t", userID, force)
	items := s.buildUserCalendarWith(userID, md)
	uc := &userCalendar{
		Items:       items,
		RefreshedAt: time.Now().UTC(),
	}

	s.mu.Lock()
	s.cache[userID] = uc
	delete(s.stale, userID)
	observer := s.releaseObserver
	completeCh := s.building[userID]
	delete(s.building, userID)
	store := s.store
	s.mu.Unlock()

	if store != nil {
		go s.persist(store, userID, kindFull, uc)
	}

	if completeCh != nil {
		close(completeCh)
	}
	if observer != nil {
		snapshot := append([]models.CalendarItem(nil), items...)
		go s.observeReleases(userID, snapshot, observer)
	}
	log.Printf("[calendar] build complete user=%s items=%d elapsed=%s", userID, len(items), time.Since(start).Round(time.Millisecond))

	return uc
}

func (s *Service) observeReleases(userID string, visibleItems []models.CalendarItem, observer ReleaseObserver) {
	requirements := observer.ReleaseRequirements(userID)
	if !requirements.Watchlist && requirements.TrendingLimit <= 0 {
		observer.ObserveCalendar(userID, visibleItems)
		return
	}

	ctx := context.Background()
	now := time.Now().UTC()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	windowStart := todayStart.AddDate(0, 0, -recentlyAiredDaysWindow)
	cutoff := todayStart.AddDate(0, 0, s.maxDays)
	monitorItems := make([]models.CalendarItem, 0)

	if requirements.Watchlist {
		watchlistState := newBuildState()
		watchlistItems, err := s.watchlist.List(userID)
		if err != nil {
			log.Printf("[calendar] notification watchlist error user=%s: %v", userID, err)
		} else {
			monitorItems = append(monitorItems,
				s.collectSeriesFromWatchlist(ctx, watchlistItems, windowStart, cutoff, watchlistState)...)
			monitorItems = append(monitorItems,
				s.collectMoviesFromWatchlist(ctx, watchlistItems, windowStart, cutoff, watchlistState)...)
		}
	}

	if requirements.TrendingLimit > 0 {
		trendingState := newBuildState()
		sources := models.CalendarSettings{
			Trending:    models.BoolPtr(true),
			TopTrending: models.BoolPtr(true),
		}
		movies, series := s.loadTrendingInputs(ctx, sources)
		monitorItems = append(monitorItems, s.collectFromTrending(
			ctx, movies, series, windowStart, cutoff, trendingState,
			0, requirements.TrendingLimit, "top-trending",
		)...)
		monitorItems = append(monitorItems,
			collectTrendingReleaseStatuses(movies, series, requirements.TrendingLimit, "top-trending")...)
	}

	observer.ObserveCalendar(userID, append(visibleItems, monitorItems...))
}

func (s *Service) buildAndCacheLiteUserCalendar(userID string, force bool, md MetadataService) *userCalendar {
	for {
		s.mu.RLock()
		cached := s.liteCache[userID]
		waitCh := s.liteBuilding[userID]
		s.mu.RUnlock()

		if cached != nil && !force {
			return cached
		}
		if waitCh != nil {
			<-waitCh
			force = false
			continue
		}

		s.mu.Lock()
		cached = s.liteCache[userID]
		waitCh = s.liteBuilding[userID]
		if cached != nil && !force {
			s.mu.Unlock()
			return cached
		}
		if waitCh == nil {
			waitCh = make(chan struct{})
			s.liteBuilding[userID] = waitCh
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
	}

	start := time.Now()
	log.Printf("[calendar-lite] build start user=%s force=%t", userID, force)
	items := s.buildLiteUserCalendarWith(userID, md)
	uc := &userCalendar{
		Items:       items,
		RefreshedAt: time.Now().UTC(),
	}

	s.mu.Lock()
	s.liteCache[userID] = uc
	completeCh := s.liteBuilding[userID]
	delete(s.liteBuilding, userID)
	store := s.store
	s.mu.Unlock()

	if store != nil {
		go s.persist(store, userID, kindLite, uc)
	}

	if completeCh != nil {
		close(completeCh)
	}
	log.Printf("[calendar-lite] build complete user=%s items=%d elapsed=%s", userID, len(items), time.Since(start).Round(time.Millisecond))

	return uc
}

// calendarSourcesEnabled returns which sources are enabled for a user.
func (s *Service) calendarSourcesEnabled(userID string) models.CalendarSettings {
	defaults := models.CalendarSettings{
		Watchlist:   models.BoolPtr(true),
		History:     models.BoolPtr(true),
		Trending:    models.BoolPtr(true),
		TopTrending: models.BoolPtr(true),
		MDBLists:    models.BoolPtr(true),
	}

	settings, err := s.userSettings.Get(userID)
	if err != nil || settings == nil {
		return defaults
	}

	cal := settings.Calendar
	if cal.Watchlist == nil {
		cal.Watchlist = defaults.Watchlist
	}
	if cal.History == nil {
		cal.History = defaults.History
	}
	if cal.Trending == nil {
		cal.Trending = defaults.Trending
	}
	if cal.TopTrending == nil {
		cal.TopTrending = defaults.TopTrending
	}
	if cal.MDBLists == nil {
		cal.MDBLists = defaults.MDBLists
	}
	// MDBListShelves: nil means all enabled (handled by MDBListShelfEnabled)
	return cal
}

// buildUserCalendar collects upcoming content from all enabled sources for a single user.
func (s *Service) buildUserCalendar(userID string) []models.CalendarItem {
	return s.buildUserCalendarWith(userID, nil)
}

func (s *Service) buildUserCalendarWith(userID string, md MetadataService) []models.CalendarItem {
	ctx := context.Background()
	now := time.Now().UTC()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	windowStart := todayStart.AddDate(0, 0, -recentlyAiredDaysWindow)
	cutoff := todayStart.AddDate(0, 0, s.maxDays)
	state := newBuildState()
	state.md = md
	sources := s.calendarSourcesEnabled(userID)
	watchlistItems, continueWatchingItems, settings := s.loadBuildInputs(userID, sources)
	trendingMovies, trendingSeries := s.loadTrendingInputsWith(ctx, sources, s.md(state))
	var items []models.CalendarItem

	// 1. Series + movies from watchlist
	if models.BoolVal(sources.Watchlist, true) {
		wlSeries := s.collectSeriesFromWatchlist(ctx, watchlistItems, windowStart, cutoff, state)
		items = append(items, wlSeries...)
		wlMovies := s.collectMoviesFromWatchlist(ctx, watchlistItems, windowStart, cutoff, state)
		items = append(items, wlMovies...)
	}

	// 2. Series from continue-watching (history)
	if models.BoolVal(sources.History, true) {
		cwItems := s.collectFromHistory(ctx, continueWatchingItems, userID, windowStart, cutoff, state)
		items = append(items, cwItems...)
	}

	// 3. Top 20 content from trending lists
	if models.BoolVal(sources.TopTrending, true) {
		trendingItems := s.collectFromTrending(ctx, trendingMovies, trendingSeries, windowStart, cutoff, state, 0, 20, "top-trending")
		items = append(items, trendingItems...)
	}

	// 4. Remaining content from trending lists
	if models.BoolVal(sources.Trending, true) {
		trendingItems := s.collectFromTrending(ctx, trendingMovies, trendingSeries, windowStart, cutoff, state, 20, 0, "trending")
		items = append(items, trendingItems...)
	}

	// 5. Content from MDBList custom lists (global + per-shelf filtering)
	if models.BoolVal(sources.MDBLists, true) {
		mdbItems := s.collectFromMDBLists(ctx, settings, sources, windowStart, cutoff, state)
		items = append(items, mdbItems...)
	}

	// Sort by full UTC datetime (not raw date string) so shows crossing
	// date boundaries due to timezone conversion sort correctly.
	sort.Slice(items, func(i, j int) bool {
		ti := ParseAirDateTime(items[i].AirDate, items[i].AirTime, items[i].AirTimezone)
		tj := ParseAirDateTime(items[j].AirDate, items[j].AirTime, items[j].AirTimezone)
		return ti.Before(tj)
	})

	return items
}

func (s *Service) buildLiteUserCalendar(userID string) []models.CalendarItem {
	return s.buildLiteUserCalendarWith(userID, nil)
}

func (s *Service) buildLiteUserCalendarWith(userID string, md MetadataService) []models.CalendarItem {
	ctx := context.Background()
	now := time.Now().UTC()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	windowStart := todayStart.AddDate(0, 0, -calendarLiteDaysBack)
	cutoff := todayStart.AddDate(0, 0, calendarLiteDaysForward)
	state := newBuildState()
	state.md = md
	sources := s.calendarSourcesEnabled(userID)
	watchlistItems, continueWatchingItems, _ := s.loadBuildInputs(userID, sources)
	watchlistMovies := sliceWatchlistByMediaType(watchlistItems, "movie", calendarLiteMovieLimit)
	continueWatchingItems = sliceSeriesWatchStates(continueWatchingItems, calendarLiteHistoryLimit)

	var items []models.CalendarItem
	if models.BoolVal(sources.Watchlist, true) {
		// Lite intentionally skips watchlist series because that source fans out
		// into a very large number of TVDB episode-detail fetches on cold cache.
		items = append(items, s.collectMoviesFromWatchlist(ctx, watchlistMovies, windowStart, cutoff, state)...)
	}
	if models.BoolVal(sources.History, true) {
		items = append(items, s.collectFromHistory(ctx, continueWatchingItems, userID, windowStart, cutoff, state)...)
	}

	sort.Slice(items, func(i, j int) bool {
		ti := ParseAirDateTime(items[i].AirDate, items[i].AirTime, items[i].AirTimezone)
		tj := ParseAirDateTime(items[j].AirDate, items[j].AirTime, items[j].AirTimezone)
		return ti.Before(tj)
	})

	return items
}

func sliceWatchlistByMediaType(items []models.WatchlistItem, mediaType string, limit int) []models.WatchlistItem {
	if limit <= 0 {
		return nil
	}
	result := make([]models.WatchlistItem, 0, min(limit, len(items)))
	for _, item := range items {
		if item.MediaType != mediaType {
			continue
		}
		result = append(result, item)
		if len(result) >= limit {
			break
		}
	}
	return result
}

func sliceSeriesWatchStates(items []models.SeriesWatchState, limit int) []models.SeriesWatchState {
	if limit <= 0 || len(items) <= limit {
		return items
	}
	return items[:limit]
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *Service) loadBuildInputs(userID string, sources models.CalendarSettings) ([]models.WatchlistItem, []models.SeriesWatchState, *models.UserSettings) {
	var watchlistItems []models.WatchlistItem
	if models.BoolVal(sources.Watchlist, true) {
		if items, err := s.watchlist.List(userID); err != nil {
			log.Printf("[calendar] watchlist list error user=%s: %v", userID, err)
		} else {
			watchlistItems = items
		}
	}

	var continueWatchingItems []models.SeriesWatchState
	if models.BoolVal(sources.History, true) {
		if items, err := s.history.ListContinueWatching(userID); err != nil {
			log.Printf("[calendar] continue watching error user=%s: %v", userID, err)
		} else {
			continueWatchingItems = items
		}
	}

	settings, err := s.userSettings.Get(userID)
	if err != nil {
		settings = nil
	}

	return watchlistItems, continueWatchingItems, settings
}

func (s *Service) loadTrendingInputs(ctx context.Context, sources models.CalendarSettings) ([]models.TrendingItem, []models.TrendingItem) {
	return s.loadTrendingInputsWith(ctx, sources, s.metadata)
}
