package metadata

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

func (sd *seriesDetailsBuild) resolveOrderingAndTranslations() (done bool) {

	// Determine the active episode ordering. availableOrderings is empty when the
	// series has only one ordering. activeSeasonType is the requested ordering
	// when valid, otherwise the auto-detected official/primary ordering.
	sd.availableOrderings = sd.s.filterOrderingsWithEpisodes(sd.tvdbID, availableSeriesOrderings(sd.extended.Seasons))
	sd.primarySeasonTypeForReq = detectPrimarySeasonType(sd.extended.Seasons)
	if sd.primarySeasonTypeForReq == "" {
		sd.primarySeasonTypeForReq = "official"
	}
	sd.activeSeasonType = resolveSeasonType(sd.req.SeasonType, sd.primarySeasonTypeForReq, sd.availableOrderings)
	log.Printf("[metadata] series ordering tvdbId=%d requested=%q active=%q orderings=%d", sd.tvdbID, sd.req.SeasonType, sd.activeSeasonType, len(sd.availableOrderings))

	translationChan := make(chan translationResult, 1)
	localizedEpsChan := make(chan map[int64]tvdbEpisode, 1)
	seasonTransChan := make(chan map[int64]translationResult, 1)

	// Fetch series translations in background
	go func() {
		var result translationResult
		if translation, err := sd.s.cachedSeriesTranslations(sd.tvdbID, sd.s.client.language); err == nil && translation != nil {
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
		primaryType := sd.activeSeasonType

		for _, season := range sd.extended.Seasons {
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
				if translation, err := sd.s.cachedSeasonTranslations(seasonID, sd.s.client.language); err == nil && translation != nil {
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
		if localized, err := sd.s.cachedSeriesEpisodesBySeasonType(sd.tvdbID, sd.activeSeasonType, sd.s.client.language); err == nil {
			for _, ep := range localized {
				englishEpisodes[ep.ID] = ep
			}
		}
		localizedEpsChan <- englishEpisodes
	}()

	// Start with defaults from extended data
	translatedName := sd.extended.Name
	translatedOverview := sd.extended.Overview

	// Wait for translation result
	tr := <-translationChan
	sd.translationMs = time.Since(sd.seriesStart).Milliseconds()
	if tr.name != "" || tr.overview != "" {
		if tr.name != "" {
			translatedName = tr.name
			log.Printf("[metadata] using translated series name tvdbId=%d lang=%s name=%q", sd.tvdbID, sd.s.client.language, tr.name)
		}
		if tr.overview != "" {
			translatedOverview = tr.overview
		}
	}

	finalName := strings.TrimSpace(firstNonEmpty(translatedName, sd.base.Name, sd.req.Name))
	finalOverview := strings.TrimSpace(firstNonEmpty(translatedOverview, sd.base.Overview))

	sd.seriesTitle = models.Title{
		ID:        fmt.Sprintf("tvdb:series:%d", sd.tvdbID),
		Name:      finalName,
		Overview:  finalOverview,
		Year:      int(sd.base.Year),
		Language:  sd.s.client.language,
		MediaType: "series",
		TVDBID:    sd.tvdbID,
	}
	applyTVDBSeriesIdentity(&sd.seriesTitle, sd.extended)

	log.Printf("[metadata] series title constructed tvdbId=%d finalName=%q translatedName=%q baseName=%q", sd.tvdbID, finalName, translatedName, sd.base.Name)

	// Extract IMDB ID from remote IDs
	for _, remote := range sd.extended.RemoteIDs {
		id := strings.TrimSpace(remote.ID)
		if id == "" {
			continue
		}
		lower := strings.ToLower(remote.SourceName)
		switch {
		case strings.Contains(lower, "imdb"):
			sd.seriesTitle.IMDBID = id
			log.Printf("[metadata] series imdb id found tvdbId=%d imdbId=%s", sd.tvdbID, id)
		case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
			if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
				sd.seriesTitle.TMDBID = tmdbID
			}
		}
	}
	if sd.req.TMDBID > 0 && sd.seriesTitle.TMDBID > 0 && sd.seriesTitle.TMDBID != sd.req.TMDBID {
		log.Printf("[metadata] TVDB series tmdb mismatch tvdbId=%d resolvedTmdbId=%d requestedTmdbId=%d; using TMDB fallback",
			sd.tvdbID, sd.seriesTitle.TMDBID, sd.req.TMDBID)
		if fallback, fallbackErr := sd.s.tmdbSeriesDetailsFallback(sd.ctx, sd.req, fmt.Errorf("tvdb tmdb mismatch")); fallbackErr == nil && fallback != nil {
			sd.out, sd.retErr = fallback, nil
			return true
		}
	}

	if sd.seriesTitle.Year == 0 && int(sd.extended.Year) > 0 {
		sd.seriesTitle.Year = int(sd.extended.Year)
	}

	if sd.extended.Network != "" {
		sd.seriesTitle.Network = sd.extended.Network
	}
	applyAirTimeFromTVDB(&sd.seriesTitle, sd.extended.AirsTime, sd.extended.OriginalNetwork.Name, sd.extended.OriginalNetwork.Country)

	// Preserve provider lifecycle separately from release availability.
	if sd.extended.Status.Name != "" {
		sd.seriesTitle.LifecycleStatus = sd.extended.Status.Name
	}

	// Detect series types that commonly use date-based episode naming.
	seriesType := strings.ToLower(strings.TrimSpace(sd.extended.Type))
	if !hasSeasonEpisodeReleaseException(&sd.seriesTitle) && isDateBasedSeriesClassification(seriesType) {
		sd.seriesTitle.IsDaily = true
		log.Printf("[metadata] series marked for date-based episode matching based on TVDB type tvdbId=%d type=%q", sd.tvdbID, seriesType)
	}

	if img := newTVDBImage(sd.extended.Poster, "poster", 0, 0); img != nil {
		sd.seriesTitle.Poster = img
	} else if img := newTVDBImage(sd.extended.Image, "poster", 0, 0); img != nil {
		sd.seriesTitle.Poster = img
	}
	if backdrop := newTVDBImage(sd.extended.Fanart, "backdrop", 0, 0); backdrop != nil {
		sd.seriesTitle.Backdrop = backdrop
	}

	// Apply artworks from extended response (fetched in single combined call)
	if len(sd.extended.Artworks) > 0 {
		log.Printf("[metadata] received %d artworks for tvdbId=%d", len(sd.extended.Artworks), sd.tvdbID)
		applyTVDBArtworks(&sd.seriesTitle, sd.extended.Artworks)
		if sd.seriesTitle.Backdrop != nil {
			log.Printf("[metadata] series backdrop URL: %s", sd.seriesTitle.Backdrop.URL)
		}
	}

	sd.seasonOrder = make([]int, 0)
	sd.seasonMap = make(map[int]*models.SeriesSeason)

	// Filter seasons to the active ordering (official by default, or the
	// requested alternate ordering when one was selected).
	primarySeasonType := sd.activeSeasonType
	log.Printf("[metadata] using season type tvdbId=%d type=%q", sd.tvdbID, primarySeasonType)

	sd.ensureSeason = func(number int) *models.SeriesSeason {
		if number < 0 {
			return nil
		}
		if season, ok := sd.seasonMap[number]; ok {
			return season
		}
		season := &models.SeriesSeason{
			Number:   number,
			Name:     fmt.Sprintf("Season %d", number),
			Episodes: make([]models.SeriesEpisode, 0),
		}
		sd.seasonMap[number] = season
		sd.seasonOrder = append(sd.seasonOrder, number)
		return season
	}

	// Get season translations from parallel fetch
	seasonTranslations := <-seasonTransChan
	sd.seasonTranslationMs = time.Since(sd.seriesStart).Milliseconds()
	log.Printf("[metadata] received season translations tvdbId=%d count=%d", sd.tvdbID, len(seasonTranslations))

	for _, season := range sd.extended.Seasons {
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
		target := sd.ensureSeason(season.Number)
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
				log.Printf("[metadata] using translated season name tvdbId=%d season=%d lang=%s name=%q", sd.tvdbID, season.Number, sd.s.client.language, trans.name)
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
		target.Image = tvdbSeasonPoster(season.Image, sd.seriesTitle.Poster)
	}

	// Get localized episodes from parallel fetch
	sd.englishEpisodes = <-localizedEpsChan
	sd.localizedEpisodesMs = time.Since(sd.seriesStart).Milliseconds()
	log.Printf("[metadata] received localized episodes tvdbId=%d count=%d", sd.tvdbID, len(sd.englishEpisodes))

	// For the default ordering, extended.Episodes already carries the correct
	// season/episode numbering. For an alternate ordering, source numbering from
	// the active-ordering episode list (englishEpisodes), which was fetched via
	// the season-type-specific TVDB endpoint.
	sd.orderingEpisodes = sd.extended.Episodes
	return false
}
