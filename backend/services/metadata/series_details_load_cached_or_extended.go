package metadata

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

func (sd *seriesDetailsBuild) loadCachedOrExtended() (done bool) {
	if ok, _ := sd.s.cache.get(sd.cacheID, &sd.cached); ok && len(sd.cached.Seasons) > 0 {
		normalizeSeriesDetailsReleaseStatus(&sd.cached)
		if models.NormalizeReleaseAbsoluteEpisodeNumbers(&sd.cached) {
			_ = sd.s.cache.set(sd.cacheID, sd.cached)
		}
		metadataTracef("[metadata] series details cache hit tvdbId=%d lang=%s seasons=%d hasPoster=%v hasBackdrop=%v",
			sd.tvdbID, sd.s.client.language, len(sd.cached.Seasons), sd.cached.Title.Poster != nil, sd.cached.Title.Backdrop != nil)

		if sd.req.TMDBID > 0 && sd.cached.Title.TMDBID > 0 && sd.cached.Title.TMDBID != sd.req.TMDBID {
			log.Printf("[metadata] cached TVDB series tmdb mismatch tvdbId=%d cachedTmdbId=%d requestedTmdbId=%d; using TMDB fallback",
				sd.tvdbID, sd.cached.Title.TMDBID, sd.req.TMDBID)
			if fallback, fallbackErr := sd.s.tmdbSeriesDetailsFallback(sd.ctx, sd.req, fmt.Errorf("tvdb tmdb mismatch")); fallbackErr == nil && fallback != nil {
				sd.out, sd.retErr = fallback, nil
				return true
			}
		}

		// If cached data doesn't have backdrop, enrich with artworks
		if sd.cached.Title.Backdrop == nil && sd.s.client.isConfigured() {
			log.Printf("[metadata] cached series missing backdrop, fetching artworks tvdbId=%d", sd.tvdbID)
			if extended, err := sd.s.cachedSeriesExtended(sd.tvdbID, []string{"artworks"}); err == nil {
				log.Printf("[metadata] received %d artworks for cached series tvdbId=%d", len(extended.Artworks), sd.tvdbID)
				applyTVDBArtworks(&sd.cached.Title, extended.Artworks)
				if sd.cached.Title.Backdrop != nil {
					log.Printf("[metadata] backdrop added to cached series: %s", sd.cached.Title.Backdrop.URL)
					// Update cache with enriched data
					_ = sd.s.cache.set(sd.cacheID, sd.cached)
				}
			} else {
				log.Printf("[metadata] failed to fetch artworks for cached series tvdbId=%d err=%v", sd.tvdbID, err)
			}
		}

		// Fall back to request TMDB ID for enrichment of cached entries that lack one
		cachedTMDBID := sd.cached.Title.TMDBID
		if cachedTMDBID == 0 && sd.req.TMDBID > 0 {
			cachedTMDBID = sd.req.TMDBID
			sd.cached.Title.TMDBID = sd.req.TMDBID
			log.Printf("[metadata] using request TMDB ID for cached series enrichment tvdbId=%d tmdbId=%d", sd.tvdbID, sd.req.TMDBID)
			_ = sd.s.cache.set(sd.cacheID, sd.cached)
		}
		if sd.s.backfillSeriesIMDBID(sd.ctx, &sd.cached.Title, sd.req) {
			_ = sd.s.cache.set(sd.cacheID, sd.cached)
		}

		// Parallel enrichment of cached series data from TMDB
		tmdbOK := cachedTMDBID > 0 && sd.s.tmdb != nil && sd.s.tmdb.isConfigured()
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

		if creditsNeedRefresh(sd.cached.Title.Credits) && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				log.Printf("[metadata] cached series missing credits, fetching from TMDB tvdbId=%d tmdbId=%d", sd.tvdbID, cachedTMDBID)
				if c, err := sd.s.cachedFetchCredits(sd.ctx, "series", cachedTMDBID); err == nil && creditsImprove(sd.cached.Title.Credits, c) {
					enrichCredits = c
				} else if err != nil {
					log.Printf("[metadata] failed to fetch credits for cached series tmdbId=%d err=%v", cachedTMDBID, err)
				}
			}()
		}

		if logoNeedsIntrinsicDimensions(sd.cached.Title.Logo) && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				if images, err := sd.s.cachedFetchImages(sd.ctx, "series", cachedTMDBID); err == nil && images != nil && images.Logo != nil {
					enrichLogo = images.Logo
				}
			}()
		}

		if len(sd.cached.Title.Genres) == 0 && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				if g, err := sd.s.tmdb.fetchSeriesGenres(sd.ctx, cachedTMDBID); err == nil && len(g) > 0 {
					enrichGenres = g
				}
			}()
		}

		if sd.cached.Title.Certification == "" && tmdbOK {
			enrichWg.Add(1)
			go func() {
				defer enrichWg.Done()
				// enrichTVContentRating writes to a local copy; we capture the result
				titleCopy := sd.cached.Title
				if sd.s.enrichTVContentRating(sd.ctx, &titleCopy, cachedTMDBID) {
					enrichCertOK = true
					enrichCert = titleCopy.Certification
				}
			}()
		}

		genericSeasonIDs := make([]int64, 0)
		if sd.s.client.isConfigured() {
			for _, season := range sd.cached.Seasons {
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
						translation, err := sd.s.cachedSeasonTranslations(seasonID, sd.s.client.language)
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
			sd.cached.Title.Credits = enrichCredits
			log.Printf("[metadata] credits added to cached series: %d cast members", len(enrichCredits.Cast))
			cacheUpdated = true
		}
		if enrichLogo != nil {
			sd.cached.Title.Logo = enrichLogo
			log.Printf("[metadata] logo added to cached series tmdbId=%d", cachedTMDBID)
			cacheUpdated = true
		}
		if enrichGenres != nil {
			sd.cached.Title.Genres = enrichGenres
			log.Printf("[metadata] genres added to cached series tmdbId=%d", cachedTMDBID)
			cacheUpdated = true
		}
		if enrichCertOK {
			sd.cached.Title.Certification = enrichCert
			log.Printf("[metadata] content rating added to cached series tmdbId=%d rating=%s", cachedTMDBID, enrichCert)
			cacheUpdated = true
		}
		if len(seasonTranslations) > 0 {
			for i := range sd.cached.Seasons {
				season := &sd.cached.Seasons[i]
				if season.TVDBID <= 0 {
					continue
				}
				trans, ok := seasonTranslations[season.TVDBID]
				if !ok {
					continue
				}
				if trans.name != "" && !strings.EqualFold(strings.TrimSpace(trans.name), strings.TrimSpace(season.Name)) {
					season.Name = trans.name
					log.Printf("[metadata] upgraded cached season name tvdbId=%d season=%d lang=%s name=%q", sd.tvdbID, season.Number, sd.s.client.language, trans.name)
					cacheUpdated = true
				}
				if trans.overview != "" && strings.TrimSpace(trans.overview) != strings.TrimSpace(season.Overview) {
					season.Overview = trans.overview
					cacheUpdated = true
				}
			}
		}

		// Date-based release detection depends on genres, so run after parallel block.
		if changed, genre := applyDateBasedSeriesClassification(&sd.cached.Title); changed {
			log.Printf("[metadata] cached series release classification updated tvdbId=%d reason=%q", sd.tvdbID, genre)
			cacheUpdated = true
		}

		if cacheUpdated {
			_ = sd.s.cache.set(sd.cacheID, sd.cached)
		}

		if sd.cached.Title.IMDBID != "" && sd.s.mdblist != nil && sd.s.mdblist.IsEnabled() {
			if ratings, err := sd.s.getMDBListDisplayRatings(sd.ctx, sd.cached.Title.IMDBID, "show", 3*time.Second); err != nil {
				log.Printf("[metadata] failed to hydrate cached series ratings imdbId=%s: %v", sd.cached.Title.IMDBID, err)
			} else {
				sd.cached.Title.Ratings = ratings
			}
		}

		// In demo mode, clamp to season 1 only (skip season 0/specials if present)
		if sd.s.demo && len(sd.cached.Seasons) > 0 {
			var season1 *models.SeriesSeason
			for i := range sd.cached.Seasons {
				if sd.cached.Seasons[i].Number == 1 {
					season1 = &sd.cached.Seasons[i]
					break
				}
			}
			if season1 != nil {
				log.Printf("[metadata] demo mode: clamping cached to season 1 only (had %d seasons) tvdbId=%d", len(sd.cached.Seasons), sd.tvdbID)
				sd.cached.Seasons = []models.SeriesSeason{*season1}
			} else if len(sd.cached.Seasons) > 1 {
				log.Printf("[metadata] demo mode: no season 1 in cache, using first season tvdbId=%d", sd.tvdbID)
				sd.cached.Seasons = sd.cached.Seasons[:1]
			}
		}

		sd.out, sd.retErr = &sd.cached, nil
		return true
	}
	if !sd.s.client.isConfigured() {
		sd.out, sd.retErr = sd.s.tmdbSeriesDetailsFallback(sd.ctx, sd.req, fmt.Errorf("tvdb api key not configured"))
		return true
	}

	log.Printf("[metadata] series details fetch tvdbId=%d", sd.tvdbID)

	speculativeTVDBID := sd.tvdbID
	speculativeExtended := make(chan seriesExtendedResult, 1)
	go func() {
		data, err := sd.s.cachedSeriesExtended(speculativeTVDBID, []string{"episodes", "seasons", "artworks"})
		speculativeExtended <- seriesExtendedResult{data: data, err: err}
	}()

	sd.base, sd.err = sd.s.getTVDBSeriesDetails(sd.tvdbID)
	sd.baseMs = time.Since(sd.seriesStart).Milliseconds()
	if sd.err != nil {
		log.Printf("[metadata] series details tvdb fetch error tvdbId=%d err=%v", sd.tvdbID, sd.err)

		// If this is a 404 (stub entry), try fallback to a parent series
		if strings.Contains(sd.err.Error(), "404 Not Found") {
			if altID := sd.s.tryFallbackSeriesTVDBID(sd.ctx, sd.req, sd.tvdbID); altID > 0 {
				sd.tvdbID = altID
				sd.cacheID = seriesDetailsCacheKey(sd.s.client.language, sd.tvdbID, sd.req.SeasonType)
				sd.base, sd.err = sd.s.getTVDBSeriesDetails(sd.tvdbID)
			}
		}
		if sd.err != nil {
			sd.out, sd.retErr = nil, fmt.Errorf("failed to fetch series details: %w", sd.err)
			return true
		}
	}

	if sd.tvdbID == speculativeTVDBID {
		result := <-speculativeExtended
		sd.extended, sd.err = result.data, result.err
	} else {
		sd.extended, sd.err = sd.s.cachedSeriesExtended(sd.tvdbID, []string{"episodes", "seasons", "artworks"})
	}
	sd.extendedMs = time.Since(sd.seriesStart).Milliseconds()
	if sd.err != nil {

		log.Printf("[metadata] series details extended fetch error tvdbId=%d err=%v", sd.tvdbID, sd.err)

		sd.out, sd.retErr = nil, fmt.Errorf("failed to fetch extended series metadata: %w", sd.err)
		return true
	}
	return false
}
