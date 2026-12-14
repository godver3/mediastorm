package metadata

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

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
