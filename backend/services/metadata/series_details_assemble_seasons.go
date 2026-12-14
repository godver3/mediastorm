package metadata

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"novastream/models"
)

func (sd *seriesDetailsBuild) assembleSeasons() {
	if sd.activeSeasonType != sd.primarySeasonTypeForReq && len(sd.englishEpisodes) > 0 {
		sd.orderingEpisodes = make([]tvdbEpisode, 0, len(sd.englishEpisodes))
		for _, ep := range sd.englishEpisodes {
			sd.orderingEpisodes = append(sd.orderingEpisodes, ep)
		}
	}

	episodesWithImage := 0
	episodesWithoutImage := 0
	for _, episode := range sd.orderingEpisodes {
		if episode.SeasonNumber < 0 {
			continue
		}
		season := sd.ensureSeason(episode.SeasonNumber)
		if season == nil {
			continue
		}
		var translatedName string
		var translatedOverview string
		if localized, ok := sd.englishEpisodes[episode.ID]; ok {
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

	log.Printf("[metadata] episodes processed tvdbId=%d withImages=%d withoutImages=%d", sd.tvdbID, episodesWithImage, episodesWithoutImage)

	sort.Ints(sd.seasonOrder)
	sd.seasons = make([]models.SeriesSeason, 0, len(sd.seasonOrder))
	for _, number := range sd.seasonOrder {
		season := sd.seasonMap[number]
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
		sd.seasons = append(sd.seasons, *season)
	}

	sd.details = models.SeriesDetails{
		Title:              sd.seriesTitle,
		Seasons:            sd.seasons,
		AvailableOrderings: sd.availableOrderings,
		ActiveOrdering:     sd.activeSeasonType,
	}
	models.NormalizeReleaseAbsoluteEpisodeNumbers(&sd.details)
	sd.seriesTitle.Status = models.SeriesReleaseStatusFromSeasons(sd.details.Seasons)
	if premiere := models.SeriesPremiereDate(sd.details.Seasons); premiere != "" {
		sd.seriesTitle.ReleaseDate = premiere
	}
	sd.details.Title = sd.seriesTitle

	// In demo mode, clamp to season 1 only (skip season 0/specials if present)
	if sd.s.demo && len(sd.details.Seasons) > 0 {
		var season1 *models.SeriesSeason
		for i := range sd.details.Seasons {
			if sd.details.Seasons[i].Number == 1 {
				season1 = &sd.details.Seasons[i]
				break
			}
		}
		if season1 != nil {
			log.Printf("[metadata] demo mode: clamping to season 1 only (had %d seasons) tvdbId=%d", len(sd.details.Seasons), sd.tvdbID)
			sd.details.Seasons = []models.SeriesSeason{*season1}
		} else if len(sd.details.Seasons) > 1 {
			// No season 1 found, just take first season
			log.Printf("[metadata] demo mode: no season 1 found, using first season tvdbId=%d", sd.tvdbID)
			sd.details.Seasons = sd.details.Seasons[:1]
		}
	}

	log.Printf("[metadata] series details artwork summary tvdbId=%d seasons=%d episodesWithImages=%d episodesWithoutImages=%d", sd.tvdbID, len(sd.seasons), episodesWithImage, episodesWithoutImage)

	// Fall back to request's TMDB ID when TVDB remote IDs didn't include one.
	// This matches the movie enrichment pattern where req.TMDBID is used as fallback.
	sd.tmdbIDForEnrichment = sd.seriesTitle.TMDBID
	if sd.tmdbIDForEnrichment == 0 && sd.req.TMDBID > 0 {
		sd.tmdbIDForEnrichment = sd.req.TMDBID
		sd.seriesTitle.TMDBID = sd.req.TMDBID
		log.Printf("[metadata] using request TMDB ID for series enrichment tvdbId=%d tmdbId=%d", sd.tvdbID, sd.req.TMDBID)
		sd.details.Title = sd.seriesTitle
	}
	sd.s.backfillSeriesIMDBID(sd.ctx, &sd.seriesTitle, sd.req)
	sd.details.Title = sd.seriesTitle

	// Episode metadata, ratings, credits, images, genres and content rating are
	// independent upstream calls: fetch them together, then apply the results
	// in their original order. Only the episode enrichment touches details
	// until the wait below.
	tailStart := time.Now()
	sd.tmdbEnrichment = sd.tmdbIDForEnrichment > 0 && sd.s.tmdb != nil && sd.s.tmdb.isConfigured()
	ratingsIMDBID := sd.seriesTitle.IMDBID

	sd.contentRatingTitle = models.Title{Certification: sd.seriesTitle.Certification}

	timed := func(elapsed *int64, fn func()) {
		sd.tailWG.Add(1)
		go func() {
			defer sd.tailWG.Done()
			start := time.Now()
			fn()
			*elapsed = time.Since(start).Milliseconds()
		}()
	}
	if sd.tmdbIDForEnrichment > 0 {
		timed(&sd.episodesMs, func() {
			sd.episodesChanged, sd.episodesComplete = sd.s.enrichTMDBEpisodeMetadata(sd.ctx, &sd.details, sd.tmdbIDForEnrichment)
		})
	}
	// Fetch ratings from MDBList if enabled and IMDB ID is available.
	// Prefer the disk-persisted ratings cache; only fall back to the API when needed.
	if ratingsIMDBID != "" && sd.s.mdblist != nil && sd.s.mdblist.IsEnabled() {
		timed(&sd.ratingsMs, func() {
			sd.seriesRatings, sd.seriesRatingsErr = sd.s.getMDBListDisplayRatings(sd.ctx, ratingsIMDBID, "show", 3*time.Second)
		})
	}
	if sd.tmdbEnrichment {
		timed(&sd.creditsMs, func() {
			sd.seriesCredits, sd.seriesCreditsErr = sd.s.cachedFetchCredits(sd.ctx, "series", sd.tmdbIDForEnrichment)
		})
		timed(&sd.imagesMs, func() {
			sd.seriesImages, sd.seriesImagesErr = sd.s.cachedFetchImages(sd.ctx, "series", sd.tmdbIDForEnrichment)
		})
		timed(&sd.genresMs, func() {
			sd.seriesGenres, sd.seriesGenresErr = sd.s.tmdb.fetchSeriesGenres(sd.ctx, sd.tmdbIDForEnrichment)
		})
		timed(&sd.contentRatingMs, func() {
			sd.contentRatingChanged = sd.s.enrichTVContentRating(sd.ctx, &sd.contentRatingTitle, sd.tmdbIDForEnrichment)
		})
	}
	sd.tailWG.Wait()
	if total := time.Since(sd.seriesStart); total > time.Second {
		// Phase marks are cumulative ms since the miss path began; the tail's
		// concurrent fetches are individual durations.
		log.Printf("[metadata] slow series details tvdbId=%d tmdbId=%d total=%dms resolve@%d base@%d extended@%d translation@%d seasonTranslations@%d localizedEpisodes@%d tailStart@%d | tail: episodes=%dms ratings=%dms credits=%dms images=%dms genres=%dms contentRating=%dms",
			sd.tvdbID, sd.tmdbIDForEnrichment, total.Milliseconds(), sd.resolveMs, sd.baseMs, sd.extendedMs, sd.translationMs, sd.seasonTranslationMs, sd.localizedEpisodesMs,
			tailStart.Sub(sd.seriesStart).Milliseconds(), sd.episodesMs, sd.ratingsMs, sd.creditsMs, sd.imagesMs, sd.genresMs, sd.contentRatingMs)
	}

	if sd.tmdbIDForEnrichment > 0 {
		if sd.episodesChanged {
			log.Printf("[metadata] applied TMDB episode metadata tvdbId=%d tmdbId=%d", sd.tvdbID, sd.tmdbIDForEnrichment)
			sd.details.EpisodeTMDBEnriched = sd.episodesComplete
		} else if sd.episodesComplete {
			sd.details.EpisodeTMDBEnriched = true
		}
	}

	if sd.seriesRatingsErr == nil && len(sd.seriesRatings) > 0 {
		sd.seriesTitle.Ratings = sd.seriesRatings
		sd.details.Title = sd.seriesTitle // Update the details with ratings
		metadataTracef("[metadata] fetched %d ratings for series imdbId=%s", len(sd.seriesRatings), sd.seriesTitle.IMDBID)
	} else if sd.seriesRatingsErr != nil {
		log.Printf("[metadata] failed to fetch ratings for series imdbId=%s: %v", sd.seriesTitle.IMDBID, sd.seriesRatingsErr)
	}

	// Cast credits from TMDB
	if sd.tmdbEnrichment {
		if sd.seriesCreditsErr == nil && sd.seriesCredits != nil && len(sd.seriesCredits.Cast) > 0 {
			sd.seriesTitle.Credits = sd.seriesCredits
			sd.details.Title = sd.seriesTitle // Update the details with credits
			metadataTracef("[metadata] fetched %d cast members for series tmdbId=%d", len(sd.seriesCredits.Cast), sd.tmdbIDForEnrichment)
		} else if sd.seriesCreditsErr != nil {
			log.Printf("[metadata] failed to fetch credits for series tmdbId=%d: %v", sd.tmdbIDForEnrichment, sd.seriesCreditsErr)
		}
	}

	// Logo and clean artwork variants from TMDB
	if sd.tmdbEnrichment {
		if images := sd.seriesImages; sd.seriesImagesErr == nil && images != nil {
			if images.Logo != nil {
				sd.seriesTitle.Logo = images.Logo
				metadataTracef("[metadata] fetched logo for series tmdbId=%d", sd.seriesTitle.TMDBID)
			}
			if images.TextPoster != nil {
				sd.seriesTitle.TextPoster = images.TextPoster
			}
			if images.TextlessPoster != nil {
				if sd.seriesTitle.TextPoster == nil {
					sd.seriesTitle.TextPoster = sd.seriesTitle.Poster // Fallback: preserve original
				}
				sd.seriesTitle.Poster = images.TextlessPoster
				metadataTracef("[metadata] textless poster applied to series tmdbId=%d", sd.seriesTitle.TMDBID)
			}
			sd.seriesTitle.Posters = mergeRankedPosters(sd.seriesTitle.Posters, images.Posters, sd.seriesTitle.Poster)
			if images.TextBackdrop != nil {
				sd.seriesTitle.TextBackdrop = images.TextBackdrop
			}
			if images.TextlessBackdrop != nil {
				if sd.seriesTitle.TextBackdrop == nil {
					sd.seriesTitle.TextBackdrop = sd.seriesTitle.Backdrop // Fallback: preserve original
				}
				sd.seriesTitle.Backdrop = images.TextlessBackdrop
				metadataTracef("[metadata] textless backdrop applied to series tmdbId=%d", sd.seriesTitle.TMDBID)
			}
			sd.seriesTitle.Backdrops = mergeRankedBackdrops(sd.seriesTitle.Backdrops, images.Backdrops, sd.seriesTitle.Backdrop, sd.seriesTitle.TextBackdrop)
			sd.details.Title = sd.seriesTitle // Update the details with images
		} else if sd.seriesImagesErr != nil {
			log.Printf("[metadata] failed to fetch images for series tmdbId=%d: %v", sd.seriesTitle.TMDBID, sd.seriesImagesErr)
		}
	}

	// Genres from TMDB
	if sd.tmdbEnrichment {
		if sd.seriesGenresErr == nil && len(sd.seriesGenres) > 0 {
			sd.seriesTitle.Genres = mergeMetadataGenres(sd.seriesTitle.Genres, sd.seriesGenres)
			log.Printf("[metadata] fetched %d genres for series tmdbId=%d", len(sd.seriesGenres), sd.tmdbIDForEnrichment)

			// Also check for genres that commonly use date-based episode naming.
			if changed, genre := applyDateBasedSeriesClassification(&sd.seriesTitle); changed {
				log.Printf("[metadata] series release classification updated from TMDB genres tvdbId=%d reason=%q", sd.tvdbID, genre)
			}
			sd.details.Title = sd.seriesTitle
		} else if sd.seriesGenresErr != nil {
			log.Printf("[metadata] failed to fetch genres for series tmdbId=%d: %v", sd.tmdbIDForEnrichment, sd.seriesGenresErr)
		}
	}
}
