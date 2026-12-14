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
