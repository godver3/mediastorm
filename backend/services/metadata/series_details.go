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
