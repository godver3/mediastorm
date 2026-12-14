package calendar

import (
	"context"
	"log"
	"novastream/models"
	"strings"
	"sync"
	"time"
)

func (s *Service) loadTrendingInputsWith(ctx context.Context, sources models.CalendarSettings, md MetadataService) ([]models.TrendingItem, []models.TrendingItem) {
	if !models.BoolVal(sources.TopTrending, true) && !models.BoolVal(sources.Trending, true) {
		return nil, nil
	}

	var (
		trendingMovies []models.TrendingItem
		trendingSeries []models.TrendingItem
		wg             sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		items, err := md.Trending(ctx, "movie")
		if err != nil {
			log.Printf("[calendar] trending movies error: %v", err)
			return
		}
		trendingMovies = items
	}()
	go func() {
		defer wg.Done()
		items, err := md.Trending(ctx, "series")
		if err != nil {
			log.Printf("[calendar] trending series error: %v", err)
			return
		}
		trendingSeries = items
	}()
	wg.Wait()

	return trendingMovies, trendingSeries
}

func (s *Service) parallelCollect(workers int, total int, fn func(int) []models.CalendarItem) []models.CalendarItem {
	if total == 0 {
		return nil
	}
	if workers <= 0 {
		workers = 1
	}
	type result struct {
		index int
		items []models.CalendarItem
	}
	results := make([][]models.CalendarItem, total)
	sem := make(chan struct{}, workers)
	out := make(chan result, total)
	var wg sync.WaitGroup

	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			items := fn(idx)
			<-sem
			out <- result{index: idx, items: items}
		}(i)
	}

	go func() {
		wg.Wait()
		close(out)
	}()

	for res := range out {
		results[res.index] = res.items
	}

	var merged []models.CalendarItem
	for _, items := range results {
		merged = append(merged, items...)
	}
	return merged
}

// collectSeriesFromWatchlist fetches upcoming episodes for series on the user's watchlist.
func (s *Service) collectSeriesFromWatchlist(ctx context.Context, wlItems []models.WatchlistItem, windowStart, cutoff time.Time, state *buildState) []models.CalendarItem {
	var seriesItems []models.WatchlistItem
	for _, wl := range wlItems {
		if wl.MediaType == "series" {
			seriesItems = append(seriesItems, wl)
		}
	}

	return s.parallelCollect(calendarMetadataConcurrency, len(seriesItems), func(idx int) []models.CalendarItem {
		wl := seriesItems[idx]
		return s.fetchUpcomingEpisodes(
			ctx,
			wl.Name,
			wl.Year,
			wl.ExternalIDs,
			wl.PosterURL,
			wl.TextPosterURL,
			"watchlist",
			windowStart,
			cutoff,
			state,
		)
	})
}

// collectFromHistory fetches upcoming episodes for series the user is currently watching.
func (s *Service) collectFromHistory(ctx context.Context, cwItems []models.SeriesWatchState, userID string, windowStart, cutoff time.Time, state *buildState) []models.CalendarItem {
	skippedMovieResumes := 0
	var seriesItems []models.SeriesWatchState
	for _, cw := range cwItems {
		// Continue watching now includes movie resume entries, which are represented
		// as SeriesWatchState objects. Calendar only cares about episodic follow-up
		// content, so skip entries that clearly point at movies before hitting TVDB/TMDB.
		if isMovieHistoryEntry(cw) {
			skippedMovieResumes++
			continue
		}
		seriesItems = append(seriesItems, cw)
	}
	if skippedMovieResumes > 0 {
		log.Printf("[calendar] skipped %d movie resume entries in history for user=%s", skippedMovieResumes, userID)
	}

	return s.parallelCollect(calendarMetadataConcurrency, len(seriesItems), func(idx int) []models.CalendarItem {
		cw := seriesItems[idx]
		return s.fetchUpcomingEpisodes(
			ctx,
			cw.SeriesTitle,
			cw.Year,
			cw.ExternalIDs,
			cw.PosterURL,
			cw.TextPosterURL,
			"history",
			windowStart,
			cutoff,
			state,
		)
	})
}

func isMovieHistoryEntry(state models.SeriesWatchState) bool {
	if strings.Contains(state.SeriesID, ":movie:") {
		return true
	}
	if state.ExternalIDs != nil {
		if titleID := strings.TrimSpace(state.ExternalIDs["titleId"]); strings.Contains(titleID, ":movie:") {
			return true
		}
	}
	return false
}

// collectMoviesFromWatchlist checks movies on the watchlist for upcoming release dates.
// Adds separate calendar items for each unreleased release type (theatrical, digital, physical, etc.).
func (s *Service) collectMoviesFromWatchlist(ctx context.Context, wlItems []models.WatchlistItem, windowStart, cutoff time.Time, state *buildState) []models.CalendarItem {
	var movieItems []models.WatchlistItem
	for _, wl := range wlItems {
		if wl.MediaType == "movie" {
			movieItems = append(movieItems, wl)
		}
	}

	return s.parallelCollect(calendarMetadataConcurrency, len(movieItems), func(idx int) []models.CalendarItem {
		wl := movieItems[idx]
		query := buildMovieQuery(wl.Name, wl.Year, wl.ExternalIDs)
		details, err := s.md(state).MovieDetails(ctx, query)
		if err != nil || details == nil {
			return nil
		}
		return collectMovieReleases(details, "watchlist", windowStart, cutoff, state)
	})
}

// collectFromTrending fetches upcoming content from trending movies and series.
// offset/limit are applied independently to the movie and series lists.
func (s *Service) collectFromTrending(
	ctx context.Context,
	trendingMovies, trendingSeries []models.TrendingItem,
	windowStart, cutoff time.Time,
	state *buildState,
	offset, limit int,
	source string,
) []models.CalendarItem {
	var items []models.CalendarItem

	// Trending movies — already have release date data from TMDB enrichment
	if trendingMovies != nil {
		selectedMovies := sliceTrendingItems(trendingMovies, offset, limit)
		for i := range selectedMovies {
			releases := collectMovieReleases(&selectedMovies[i].Title, source, windowStart, cutoff, state)
			for j := range releases {
				releases[j].SourceRank = offset + i + 1
			}
			items = append(items, releases...)
		}
	}

	// Trending series — fetch details to get upcoming episode air dates
	// Only process series with "Continuing" or "Upcoming" status to avoid
	// fetching details for ended series that won't have future episodes.
	if trendingSeries != nil {
		selectedSeries := sliceTrendingItems(trendingSeries, offset, limit)
		type rankedTrending struct {
			item models.TrendingItem
			rank int
		}
		var eligible []rankedTrending
		for i, ts := range selectedSeries {
			status := strings.ToLower(ts.Title.Status)
			if status != "continuing" && status != "upcoming" {
				continue
			}
			eligible = append(eligible, rankedTrending{item: ts, rank: offset + i + 1})
		}
		items = append(items, s.parallelCollect(calendarMetadataConcurrency, len(eligible), func(idx int) []models.CalendarItem {
			ts := eligible[idx].item
			posterURL := ""
			if ts.Title.Poster != nil {
				posterURL = ts.Title.Poster.URL
			}
			textPosterURL := calendarTextPosterURL(&ts.Title)
			extIDs := buildExternalIDs(ts.Title.IMDBID, ts.Title.TMDBID, ts.Title.TVDBID)
			episodes := s.fetchUpcomingEpisodes(
				ctx,
				ts.Title.Name,
				ts.Title.Year,
				extIDs,
				posterURL,
				textPosterURL,
				source,
				windowStart,
				cutoff,
				state,
			)
			for i := range episodes {
				episodes[i].SourceRank = eligible[idx].rank
			}
			return episodes
		})...)
	}

	return items
}

// collectTrendingReleaseStatuses supplies stable availability observations for
// notification monitoring. Unlike calendar release entries, these snapshots
// include titles that first enter Trending after they are already available.
func collectTrendingReleaseStatuses(
	trendingMovies, trendingSeries []models.TrendingItem,
	limit int,
	source string,
) []models.CalendarItem {
	selectedMovies := sliceTrendingItems(trendingMovies, 0, limit)
	selectedSeries := sliceTrendingItems(trendingSeries, 0, limit)
	items := make([]models.CalendarItem, 0, len(selectedMovies)+len(selectedSeries))
	appendStatus := func(item models.TrendingItem, rank int) {
		title := item.Title
		status := strings.ToLower(strings.TrimSpace(title.Status))
		if title.MediaType == "movie" {
			status = models.MovieReleaseStatus(title)
		} else if status != models.SeriesReleaseStatusReleased {
			status = models.SeriesReleaseStatusUnreleased
		}
		posterURL := ""
		if title.Poster != nil {
			posterURL = title.Poster.URL
		}
		items = append(items, models.CalendarItem{
			Title:         title.Name,
			MediaType:     title.MediaType,
			Year:          title.Year,
			ReleaseType:   "availability",
			ReleaseStatus: status,
			PosterURL:     posterURL,
			TextPosterURL: calendarTextPosterURL(&title),
			ExternalIDs:   buildExternalIDs(title.IMDBID, title.TMDBID, title.TVDBID),
			Source:        source,
			SourceRank:    rank,
		})
	}
	for i, item := range selectedMovies {
		appendStatus(item, i+1)
	}
	for i, item := range selectedSeries {
		appendStatus(item, i+1)
	}
	return items
}

// collectFromMDBLists fetches upcoming content from the user's custom MDBList shelves.
// Each shelf is individually controlled via calSources.MDBListShelves (nil = all enabled).
func (s *Service) collectFromMDBLists(
	ctx context.Context,
	settings *models.UserSettings,
	calSources models.CalendarSettings,
	windowStart, cutoff time.Time,
	state *buildState,
) []models.CalendarItem {
	if settings == nil {
		return nil
	}

	var items []models.CalendarItem
	for _, shelf := range settings.HomeShelves.Shelves {
		// Personal-list shelf URLs are resolved by display-list, not MDBList.
		if shelf.Type != "mdblist" || !shelf.Enabled || shelf.ListURL == "" || strings.HasPrefix(shelf.ListURL, "mediastorm:") {
			continue
		}
		// Check per-shelf calendar setting
		if !calSources.MDBListShelfEnabled(shelf.ID) {
			continue
		}

		limit := shelf.Limit
		if limit <= 0 {
			limit = 20
		}

		listItems, err := s.md(state).GetCustomListForCalendar(ctx, shelf.ListURL, limit, shelf.Name)
		if err != nil {
			log.Printf("[calendar] mdblist error shelf=%s url=%s: %v", shelf.ID, shelf.ListURL, err)
			continue
		}
		items = append(items, s.parallelCollect(calendarMetadataConcurrency, len(listItems), func(idx int) []models.CalendarItem {
			item := listItems[idx]
			if item.Title.MediaType == "movie" {
				return collectMovieReleases(&item.Title, "mdblist", windowStart, cutoff, state)
			}

			status := strings.ToLower(item.Title.Status)
			if status != "" && status != "continuing" && status != "upcoming" {
				return nil
			}

			posterURL := ""
			if item.Title.Poster != nil {
				posterURL = item.Title.Poster.URL
			}
			textPosterURL := calendarTextPosterURL(&item.Title)
			extIDs := buildExternalIDs(item.Title.IMDBID, item.Title.TMDBID, item.Title.TVDBID)
			return s.fetchUpcomingEpisodes(
				ctx,
				item.Title.Name,
				item.Title.Year,
				extIDs,
				posterURL,
				textPosterURL,
				"mdblist",
				windowStart,
				cutoff,
				state,
			)
		})...)
	}
	return items
}

func sliceTrendingItems(items []models.TrendingItem, offset, limit int) []models.TrendingItem {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return nil
	}

	sliced := items[offset:]
	if limit > 0 && limit < len(sliced) {
		sliced = sliced[:limit]
	}
	return sliced
}

// collectMovieReleases extracts calendar items from a movie's release dates.
// For each release type (theatrical, digital, etc.), only the earliest upcoming
// date is used so the calendar isn't cluttered with duplicate regional releases.
func collectMovieReleases(title *models.Title, source string, windowStart, cutoff time.Time, state *buildState) []models.CalendarItem {
	if title == nil {
		return nil
	}

	posterURL := ""
	if title.Poster != nil {
		posterURL = title.Poster.URL
	}
	textPosterURL := calendarTextPosterURL(title)
	backdropURL := calendarBackdropURL(title)
	textBackdropURL := calendarTextBackdropURL(title)
	backdropURLs := calendarBackdropURLs(title)
	extIDs := buildExternalIDs(title.IMDBID, title.TMDBID, title.TVDBID)

	// Collect all candidate releases: curated pointers + full list.
	var candidates []models.Release
	if title.Theatrical != nil {
		candidates = append(candidates, *title.Theatrical)
	}
	if title.HomeRelease != nil {
		candidates = append(candidates, *title.HomeRelease)
	}
	candidates = append(candidates, title.Releases...)

	// Find types that already have a released entry — the movie is already
	// out in that format so remaining regional dates are just noise.
	releasedTypes := make(map[string]bool)
	for i := range candidates {
		if candidates[i].Released {
			releasedTypes[candidates[i].Type] = true
		}
	}

	// Pick the earliest unreleased date per type, skipping types already released.
	earliestByType := make(map[string]*models.Release)
	for i := range candidates {
		rel := &candidates[i]
		if rel.Released || releasedTypes[rel.Type] {
			continue
		}
		d, err := parseDate(rel.Date)
		if err != nil || d.Before(windowStart) || d.After(cutoff) {
			continue
		}
		existing := earliestByType[rel.Type]
		if existing == nil {
			earliestByType[rel.Type] = rel
		} else {
			existingDate, _ := parseDate(existing.Date)
			if d.Before(existingDate) {
				earliestByType[rel.Type] = rel
			}
		}
	}

	var items []models.CalendarItem
	for _, rel := range earliestByType {
		if item, ok := makeMovieReleaseItem(
			title,
			rel,
			posterURL,
			textPosterURL,
			backdropURL,
			textBackdropURL,
			backdropURLs,
			extIDs,
			source,
			windowStart,
			cutoff,
			state,
		); ok {
			items = append(items, item)
		}
	}

	return items
}
