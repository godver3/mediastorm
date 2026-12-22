package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/badstreams"
	"novastream/services/debrid"
	"novastream/services/indexer"
	"novastream/utils/filter"
)

// SearchTest handles the admin search test endpoint with full scoring breakdown.
func (h *IndexerHandler) SearchTest(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	categories := r.URL.Query()["cat"]
	imdbID := strings.TrimSpace(r.URL.Query().Get("imdbId"))
	titleID := strings.TrimSpace(r.URL.Query().Get("titleId"))
	numbering := requestEpisodeNumbering(r)
	mediaType := strings.TrimSpace(r.URL.Query().Get("mediaType"))
	query = normalizeDecoratedSeriesQuery(query, mediaType)
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	clientID := strings.TrimSpace(r.Header.Get("X-Client-ID"))
	if clientID == "" {
		clientID = strings.TrimSpace(r.URL.Query().Get("clientId"))
	}
	year := 0
	if rawYear := r.URL.Query().Get("year"); rawYear != "" {
		if parsed, err := strconv.Atoi(rawYear); err == nil && parsed > 0 {
			year = parsed
		}
	}
	max := 0 // No limit for search test by default
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			max = parsed
		}
	}
	useDownloadRanking := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("downloadRanking")), "true")

	// Get series metadata for TV shows
	var episodeResolver *filter.SeriesEpisodeResolver
	var isDaily bool
	var isAnime bool
	var targetAirDate string
	var episodeAirYear int
	var episodeTitle string
	var seasonPremiereYear int
	var episodeReleased bool
	var absoluteEpisodeNumber int
	var countryCode string
	var originalLanguage string
	var tvdbID int64
	var testRuntime int
	var alternateTitles []string
	if mediaType == "series" && h.MetadataSvc != nil {
		seriesMeta := h.getSeriesSearchMetadata(r.Context(), query, year, imdbID, seriesNumberingContext{TitleID: titleID, Numbering: numbering})
		if seriesMeta != nil {
			if titleID == "" {
				titleID = seriesMeta.TitleID
			}
			numbering = seriesMeta.Numbering
			episodeResolver = seriesMeta.EpisodeResolver
			isDaily = seriesMeta.IsDaily
			isAnime = seriesMeta.IsAnime
			targetAirDate = seriesMeta.TargetAirDate
			episodeAirYear = seriesMeta.EpisodeAirYear
			episodeTitle = seriesMeta.EpisodeTitle
			seasonPremiereYear = seriesMeta.SeasonPremiereYear
			episodeReleased = seriesMeta.EpisodeReleased
			absoluteEpisodeNumber = seriesMeta.AbsoluteEpisodeNumber
			countryCode = seriesMeta.CountryCode
			originalLanguage = seriesMeta.OriginalLanguage
			tvdbID = seriesMeta.TVDBID
			testRuntime = seriesMeta.RuntimeMinutes
			if year == 0 && seriesMeta.Year > 0 {
				year = seriesMeta.Year
			}
		}
	}

	// Detect anime for movies via the same helper used by manual search and prequeue.
	if mediaType == "movie" && h.MovieMetadataSvc != nil {
		movieQuery := models.MovieDetailsQuery{
			Name:   strings.TrimSpace(query),
			Year:   year,
			IMDBID: imdbID,
		}
		if movieTitle, err := h.MovieMetadataSvc.MovieInfo(r.Context(), movieQuery); err == nil && movieTitle != nil {
			countryCode = strings.TrimSpace(movieTitle.CountryCode)
			movieTitle = withOriginalLanguage(r.Context(), h.MovieMetadataSvc, movieTitle)
			originalLanguage = movieTitle.OriginalLanguage
			testRuntime = movieTitle.RuntimeMinutes
			alternateTitles = hydratedMovieSearchTitles(movieTitle)
			if titleID == "" {
				titleID = movieTitle.ID
			}
			if logAnimeDecision("", movieTitle) {
				isAnime = true
				log.Printf("[indexer] Movie %q is anime (genres=%v originalName=%q language=%q) - applying anime language preferences",
					query, movieTitle.Genres, movieTitle.OriginalName, movieTitle.OriginalLanguage)
			}
		}
	}

	opts := indexer.SearchOptions{
		Numbering:             numbering,
		TitleID:               titleID,
		PresetTitleID:         canonicalPrequeueTitleID(mediaType, titleID, imdbID, strings.TrimSpace(r.URL.Query().Get("tmdbId")), strings.TrimSpace(r.URL.Query().Get("tvdbId"))),
		Query:                 query,
		Categories:            categories,
		MaxResults:            max,
		IMDBID:                imdbID,
		TVDBID:                tvdbID,
		AlternateTitles:       alternateTitles,
		MediaType:             mediaType,
		Year:                  year,
		CountryCode:           countryCode,
		OriginalLanguage:      originalLanguage,
		UserID:                userID,
		ClientID:              clientID,
		AdaptiveThroughput:    adaptiveThroughputFromRequest(r),
		EpisodeResolver:       episodeResolver,
		IsDaily:               isDaily,
		IsAnime:               isAnime,
		TargetAirDate:         targetAirDate,
		EpisodeAirYear:        episodeAirYear,
		EpisodeTitle:          episodeTitle,
		SeasonPremiereYear:    seasonPremiereYear,
		EpisodeReleased:       episodeReleased,
		AbsoluteEpisodeNumber: absoluteEpisodeNumber,
		UseDownloadRanking:    useDownloadRanking,
		RuntimeMinutes:        testRuntime,
		QualityPreset:         strings.TrimSpace(r.URL.Query().Get("qualityPreset")),
	}

	results, err := h.Service.SearchTest(r.Context(), opts)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		statusCode, errResponse := classifySearchError(err)
		w.WriteHeader(statusCode)
		json.NewEncoder(w).Encode(errResponse)
		return
	}

	markBadScoredResults(results, h.BadStreams)

	// Ensure we return [] instead of null for empty results
	if results == nil {
		results = []models.ScoredNZBResult{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(results)
}

func normalizeDecoratedSeriesQuery(query, mediaType string) string {
	if !strings.EqualFold(strings.TrimSpace(mediaType), "series") || !seriesDisplayLabelRE.MatchString(query) {
		return query
	}
	parsed := debrid.ParseQueryWithYear(query, debrid.KeepQueryYears)
	if parsed.Title == "" || !parsed.HasSeasonMatch || parsed.Episode <= 0 {
		return query
	}
	return fmt.Sprintf("%s S%02dE%02d", parsed.Title, parsed.Season, parsed.Episode)
}

func markBadScoredResults(results []models.ScoredNZBResult, badStreams *badstreams.Service) {
	if badStreams == nil {
		return
	}
	for i := range results {
		if !badStreams.IsBad(results[i].NZBResult) {
			continue
		}
		results[i].FilterStatus = "filtered"
		if results[i].FilterReason == "" {
			results[i].FilterReason = "marked bad stream"
		} else if !strings.Contains(strings.ToLower(results[i].FilterReason), "marked bad stream") {
			results[i].FilterReason += "; marked bad stream"
		}
	}
	demoteDamagedResults(results, badStreams)
}

// buildMaskedTitle creates a display name from search parameters
func buildMaskedTitle(query string, year int, mediaType string) string {
	// Parse the query to extract clean title and episode info
	parsed := debrid.ParseQueryWithYear(query, year)
	title := strings.TrimSpace(parsed.Title)
	if title == "" {
		title = strings.TrimSpace(query)
	}
	if title == "" {
		return "Media"
	}

	// For series with episode info
	if parsed.Season > 0 && parsed.Episode > 0 {
		return fmt.Sprintf("%s S%02dE%02d", title, parsed.Season, parsed.Episode)
	}

	// For movies or content with year
	if year > 0 {
		return fmt.Sprintf("%s (%d)", title, year)
	}

	return title
}

func (h *IndexerHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// classifySearchError determines the appropriate HTTP status code and response
// for search errors, distinguishing timeouts (504) from other gateway errors (502)
func classifySearchError(err error) (int, map[string]interface{}) {
	errMsg := err.Error()
	isTimeout := false

	// Check for net.Error timeout
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		isTimeout = true
	}

	// Also check error message for common timeout patterns
	// (catches wrapped errors where the net.Error is buried)
	if !isTimeout {
		isTimeout = strings.Contains(errMsg, "timeout") ||
			strings.Contains(errMsg, "context deadline exceeded") ||
			strings.Contains(errMsg, "Timeout exceeded")
	}

	if isTimeout {
		return http.StatusGatewayTimeout, map[string]interface{}{
			"error":   errMsg,
			"code":    "GATEWAY_TIMEOUT",
			"message": "Search timed out. If using Aiostreams, consider increasing the indexer timeout in Settings.",
		}
	}
	if strings.Contains(errMsg, "did not return a Newznab RSS feed") {
		return http.StatusBadGateway, map[string]interface{}{
			"error":   errMsg,
			"code":    "INVALID_INDEXER_FEED",
			"message": "The indexer returned an invalid search response. Check that its URL points to the Newznab API endpoint.",
		}
	}

	return http.StatusBadGateway, map[string]interface{}{
		"error":   errMsg,
		"code":    "BAD_GATEWAY",
		"message": "Search failed due to an upstream error.",
	}
}

// seriesSearchMetadata contains series metadata needed for search
type seriesSearchMetadata struct {
	Numbering             *models.EpisodeNumbering
	TitleID               string
	EpisodeResolver       *filter.SeriesEpisodeResolver
	IsDaily               bool
	IsAnime               bool
	TargetAirDate         string // YYYY-MM-DD format for daily shows
	Year                  int    // Series premiere year from metadata
	EpisodeAirYear        int    // Year the target episode actually aired (may differ from series premiere year)
	EpisodeTitle          string // Name of the target episode: languages named in it are not the release's
	SeasonPremiereYear    int    // Premiere year of the requested season only.
	EpisodeReleased       bool   // True only when metadata confirms the target episode has aired
	AbsoluteEpisodeNumber int
	CountryCode           string
	OriginalLanguage      string
	TVDBID                int64
	// RuntimeMinutes is the target episode's runtime, or a typical episode
	// runtime when the episode is unknown (quality preset size limits).
	RuntimeMinutes int
}

// getSeriesSearchMetadata fetches series metadata for search, including episode resolver
// and daily show detection
func (h *IndexerHandler) getSeriesSearchMetadata(ctx context.Context, query string, year int, imdbID string, options ...seriesNumberingContext) *seriesSearchMetadata {
	if h.MetadataSvc == nil {
		return nil
	}

	// Parse title and episode from query (e.g., "ReBoot S03E02" -> "ReBoot", Season=3, Episode=2)
	parsed := debrid.ParseQueryWithYear(query, year)
	titleName := strings.TrimSpace(parsed.Title)
	if titleName == "" {
		titleName = strings.TrimSpace(query)
	}
	if titleName == "" {
		return nil
	}

	// Build query using available identifiers
	metaQuery := models.SeriesDetailsQuery{
		Name:   titleName,
		Year:   year,
		IMDBID: imdbID,
	}

	var numbering *models.EpisodeNumbering
	if len(options) > 0 {
		metaQuery.TitleID = options[0].TitleID
		numbering = options[0].Numbering
	}
	if numbering != nil {
		metaQuery.SeasonType = numbering.Ordering
	}
	// Fetch series details from metadata service
	details, err := h.MetadataSvc.SeriesDetails(ctx, metaQuery)
	if err != nil {
		log.Printf("[indexer] Failed to get series details for search metadata: %v", err)
		return nil
	}

	if details == nil || len(details.Seasons) == 0 {
		log.Printf("[indexer] No season data available for search metadata")
		return nil
	}

	seriesTitle := withOriginalLanguage(ctx, h.MetadataSvc, &details.Title)
	result := &seriesSearchMetadata{
		Numbering:        details.Numbering,
		TitleID:          details.Title.ID,
		IsDaily:          details.Title.IsDaily,
		Year:             details.Title.Year,
		CountryCode:      details.Title.CountryCode,
		OriginalLanguage: seriesTitle.OriginalLanguage,
		TVDBID:           details.Title.TVDBID,
	}

	result.IsAnime = logAnimeDecision("", seriesTitle)
	if numbering != nil && !models.SameEpisodeNumbering(numbering, details.Numbering) {
		result.Numbering = numbering
		return result
	}
	result.SeasonPremiereYear = models.SeriesSeasonPremiereYear(details.Seasons, parsed.Season)

	// Build season -> episode count map for episode resolver
	seasonCounts := make(map[int]int)
	seasonNames := make(map[int]string)
	for _, season := range details.Seasons {
		// Skip specials (season 0) unless explicitly included
		if season.Number > 0 {
			// Use EpisodeCount if available, otherwise count episodes
			count := season.EpisodeCount
			if count == 0 {
				count = len(season.Episodes)
			}
			seasonCounts[season.Number] = count
			seasonNames[season.Number] = season.Name
		}
	}

	if len(seasonCounts) > 0 {
		result.EpisodeResolver = filter.NewSeriesEpisodeResolver(seasonCounts).WithSeasonNames(seasonNames)
	}

	// Look up the air date of the target episode
	// For daily shows: used for date-based matching
	// For all shows: used to accept results tagged with the episode's air year
	if parsed.Season > 0 && parsed.Episode > 0 {
		for _, season := range details.Seasons {
			if season.Number == parsed.Season {
				for _, ep := range season.Episodes {
					if ep.EpisodeNumber == parsed.Episode {
						result.EpisodeTitle = ep.Name
						if ep.Runtime > 0 {
							result.RuntimeMinutes = ep.Runtime
						}
						result.EpisodeReleased = models.SeriesEpisodeHasAired(ep, time.Now())
						if releaseAbsolute := releaseAbsoluteEpisodeNumber(details.Seasons, ep); releaseAbsolute > 0 {
							result.AbsoluteEpisodeNumber = releaseAbsolute
							if ep.AbsoluteEpisodeNumber > 0 && ep.AbsoluteEpisodeNumber != releaseAbsolute {
								log.Printf("[indexer] Using release-style absolute episode %d for S%02dE%02d instead of provider absolute %d",
									releaseAbsolute, parsed.Season, parsed.Episode, ep.AbsoluteEpisodeNumber)
							} else {
								log.Printf("[indexer] Derived release-style absolute episode number %d for S%02dE%02d",
									releaseAbsolute, parsed.Season, parsed.Episode)
							}
						} else if ep.AbsoluteEpisodeNumber > 0 {
							result.AbsoluteEpisodeNumber = ep.AbsoluteEpisodeNumber
							log.Printf("[indexer] Found absolute episode number %d for S%02dE%02d",
								result.AbsoluteEpisodeNumber, parsed.Season, parsed.Episode)
						} else if inferred := inferAbsoluteEpisodeNumber(details.Seasons, ep); inferred > 0 {
							result.AbsoluteEpisodeNumber = inferred
							log.Printf("[indexer] Inferred absolute episode number %d for S%02dE%02d from adjacent episodes",
								result.AbsoluteEpisodeNumber, parsed.Season, parsed.Episode)
						}
						if ep.AiredDate != "" {
							if result.IsDaily {
								result.TargetAirDate = ep.AiredDate
								log.Printf("[indexer] Found air date %s for S%02dE%02d",
									result.TargetAirDate, parsed.Season, parsed.Episode)
							}
							// Extract year from air date for year filter tolerance
							if parts := strings.SplitN(ep.AiredDate, "-", 2); len(parts) >= 1 {
								if airYear, err := strconv.Atoi(parts[0]); err == nil && airYear > 0 {
									result.EpisodeAirYear = airYear
									log.Printf("[indexer] Episode air year %d for S%02dE%02d",
										airYear, parsed.Season, parsed.Episode)
								}
							}
						}
						break
					}
				}
				break
			}
		}
	}

	if result.RuntimeMinutes == 0 {
		result.RuntimeMinutes = typicalEpisodeRuntime(details.Seasons, parsed.Season)
	}
	return result
}

// typicalEpisodeRuntime is the runtime of the first episode that has one in
// the given season (any season when season is 0). Season searches and
// episodes without a runtime use it for quality preset size limits.
func typicalEpisodeRuntime(seasons []models.SeriesSeason, season int) int {
	for _, s := range seasons {
		if season > 0 && s.Number != season {
			continue
		}
		for _, ep := range s.Episodes {
			if ep.Runtime > 0 {
				return ep.Runtime
			}
		}
	}
	return 0
}

func requestEpisodeNumbering(r *http.Request) *models.EpisodeNumbering {
	id := strings.TrimSpace(r.URL.Query().Get("episodeNumberingId"))
	if id == "" {
		return nil
	}
	return &models.EpisodeNumbering{SeriesID: id, Ordering: strings.ToLower(strings.TrimSpace(r.URL.Query().Get("episodeOrdering")))}
}

type seriesNumberingContext struct {
	TitleID   string
	Numbering *models.EpisodeNumbering
}
