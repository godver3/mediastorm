package metadata

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"novastream/models"
)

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
