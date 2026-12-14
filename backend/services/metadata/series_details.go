package metadata

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

// The extended payload (episodes, seasons, artworks) only needs the TVDB ID,
// so fetch it alongside the base record. It is discarded if the base fetch
// falls back to a parent series ID below.
type seriesExtendedResult struct {
	data tvdbSeriesExtendedData
	err  error
}

// Fetch translations and localized episodes in parallel
type translationResult struct {
	name     string
	overview string
}

func (s *Service) SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (out *models.SeriesDetails, retErr error) {
	sd := &seriesDetailsBuild{s: s, ctx: ctx, req: req}

	defer func() {
		if out != nil && out.Numbering == nil {
			models.StampEpisodeNumbering(out, fmt.Sprintf("tvdb:series:%d", out.Title.TVDBID))
		}
	}()

	if sd.s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}

	sd.req = normalizeSeriesDetailsQueryIDs(sd.req)

	if !sd.s.client.isConfigured() {
		if cachedTVDBID := sd.s.cachedTVDBSeriesID(sd.req); cachedTVDBID > 0 {
			sd.req.TVDBID = cachedTVDBID
		} else {
			return sd.s.tmdbSeriesDetailsFallback(sd.ctx, sd.req, fmt.Errorf("tvdb api key not configured"))
		}
	}

	metadataTracef("[metadata] series details request titleId=%q name=%q year=%d tvdbId=%d",

		strings.TrimSpace(sd.req.TitleID), strings.TrimSpace(sd.req.Name), sd.req.Year, sd.req.TVDBID)

	// Track original TVDB ID to detect fallback (stub → parent series)
	originalTVDBID := sd.req.TVDBID

	if originalTVDBID == 0 {
		originalTVDBID = parseTVDBIDFromTitleID(sd.req.TitleID)
	}

	sd.seriesStart = time.Now()

	sd.tvdbID, sd.err = sd.s.resolveSeriesTVDBID(sd.ctx, sd.req)

	sd.resolveMs = time.Since(sd.seriesStart).Milliseconds()

	if sd.err != nil {

		log.Printf("[metadata] series details resolve error titleId=%q name=%q year=%d err=%v",

			strings.TrimSpace(sd.req.TitleID), strings.TrimSpace(sd.req.Name), sd.req.Year, sd.err)
		if fallback, fallbackErr := sd.s.tmdbSeriesDetailsFallback(sd.ctx, sd.req, sd.err); fallbackErr == nil && fallback != nil {
			return fallback, nil
		}
		return nil, sd.err
	}

	if sd.tvdbID <= 0 {

		log.Printf("[metadata] series details resolve missing tvdbId titleId=%q name=%q year=%d",

			strings.TrimSpace(sd.req.TitleID), strings.TrimSpace(sd.req.Name), sd.req.Year)
		if fallback, fallbackErr := sd.s.tmdbSeriesDetailsFallback(sd.ctx, sd.req, fmt.Errorf("unable to resolve tvdb id for series")); fallbackErr == nil && fallback != nil {
			return fallback, nil
		}
		return nil, fmt.Errorf("unable to resolve tvdb id for series")
	}

	sd.cacheID = seriesDetailsCacheKey(sd.s.client.language, sd.tvdbID, sd.req.SeasonType)

	if sd.loadCachedOrExtended() {
		return sd.out, sd.retErr
	}
	if sd.resolveOrderingAndTranslations() {
		return sd.out, sd.retErr
	}
	sd.assembleSeasons()

	// TV content rating from TMDB
	if sd.tmdbEnrichment && sd.contentRatingChanged {
		sd.seriesTitle.Certification = sd.contentRatingTitle.Certification
		log.Printf("[metadata] fetched content rating for series tmdbId=%d rating=%s", sd.tmdbIDForEnrichment, sd.seriesTitle.Certification)
		sd.details.Title = sd.seriesTitle
	}

	populateAiredDateTimeUTC(&sd.details)

	sd.seriesTitle.Status = models.SeriesReleaseStatusFromSeasons(sd.details.Seasons)

	if premiere := models.SeriesPremiereDate(sd.details.Seasons); premiere != "" {
		sd.seriesTitle.ReleaseDate = premiere
	}

	if changed, genre := applyDateBasedSeriesClassification(&sd.seriesTitle); changed {
		log.Printf("[metadata] series release classification updated from final genres tvdbId=%d reason=%q", sd.tvdbID, genre)
	}

	sd.details.Title = sd.seriesTitle

	// If we fell back to a parent series (e.g. "Company Retreat" → "Jury Duty"),
	// find which season matches the original name and set it as preferred.
	if originalTVDBID > 0 && sd.tvdbID != originalTVDBID && strings.TrimSpace(sd.req.Name) != "" {
		lowerOriginal := strings.ToLower(strings.TrimSpace(sd.req.Name))
		for _, season := range sd.details.Seasons {
			if season.Name != "" && (strings.Contains(strings.ToLower(season.Name), lowerOriginal) ||
				strings.Contains(lowerOriginal, strings.ToLower(season.Name))) {
				num := season.Number
				sd.details.PreferredSeason = &num
				log.Printf("[metadata] series details fallback: preferred season %d (%q) matches original name %q", num, season.Name, sd.req.Name)
				break
			}
		}
	}

	_ = sd.s.cache.set(sd.cacheID, sd.details)

	metadataTracef("[metadata] series details complete tvdbId=%d seasons=%d", sd.tvdbID, len(sd.seasons))

	return &sd.details, nil
}

// seriesDetailsBuild carries what the phases of SeriesDetails share.
type seriesDetailsBuild struct {
	s                       *Service
	ctx                     context.Context
	req                     models.SeriesDetailsQuery
	out                     *models.SeriesDetails
	retErr                  error
	seriesStart             time.Time
	tvdbID                  int64
	err                     error
	resolveMs               int64
	cacheID                 string
	cached                  models.SeriesDetails
	base                    tvdbSeries
	baseMs                  int64
	extended                tvdbSeriesExtendedData
	extendedMs              int64
	availableOrderings      []models.SeriesOrdering
	primarySeasonTypeForReq string
	activeSeasonType        string
	translationMs           int64
	seriesTitle             models.Title
	seasonOrder             []int
	seasonMap               map[int]*models.SeriesSeason
	ensureSeason            func(number int) *models.SeriesSeason
	seasonTranslationMs     int64
	englishEpisodes         map[int64]tvdbEpisode
	localizedEpisodesMs     int64
	orderingEpisodes        []tvdbEpisode
	seasons                 []models.SeriesSeason
	details                 models.SeriesDetails
	tmdbIDForEnrichment     int64
	tmdbEnrichment          bool
	tailWG                  sync.WaitGroup
	episodesChanged         bool
	episodesComplete        bool
	seriesRatings           []models.Rating
	seriesRatingsErr        error
	seriesCredits           *models.Credits
	seriesCreditsErr        error
	seriesImages            *tmdbImagesResult
	seriesImagesErr         error
	seriesGenres            []string
	seriesGenresErr         error
	contentRatingTitle      models.Title
	contentRatingChanged    bool
	episodesMs              int64
	ratingsMs               int64
	creditsMs               int64
	imagesMs                int64
	genresMs                int64
	contentRatingMs         int64
}
