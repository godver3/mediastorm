package metadata

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"novastream/models"
)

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
