package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/badstreams"
	"novastream/services/indexer"
	"novastream/services/sourcehealth"
	"novastream/utils/filter"
)

type indexerService interface {
	Search(context.Context, indexer.SearchOptions) ([]models.NZBResult, error)
	SearchTest(context.Context, indexer.SearchOptions) ([]models.ScoredNZBResult, error)
	SearchWithScoring(context.Context, indexer.SearchOptions) ([]models.ScoredNZBResult, error)
}

var _ indexerService = (*indexer.Service)(nil)

type IndexerHandler struct {
	Service          indexerService
	MetadataSvc      SeriesDetailsProvider
	MovieMetadataSvc MovieDetailsProvider
	DemoMode         bool
	BadStreams       *badstreams.Service
	SourceHealthSvc  *sourcehealth.Service
}

// requestedPresetChecker is implemented by the indexer service.
type requestedPresetChecker interface {
	CheckRequestedPreset(ctx context.Context, opts indexer.SearchOptions) error
}

func NewIndexerHandler(s indexerService, demoMode bool) *IndexerHandler {
	return &IndexerHandler{Service: s, DemoMode: demoMode}
}

// SetMetadataService sets the metadata service for episode counting
func (h *IndexerHandler) SetMetadataService(svc SeriesDetailsProvider) {
	h.MetadataSvc = svc
}

// SetMovieMetadataService sets the movie metadata service for anime detection
func (h *IndexerHandler) SetMovieMetadataService(svc MovieDetailsProvider) {
	h.MovieMetadataSvc = svc
}

func (h *IndexerHandler) SetBadStreamsService(svc *badstreams.Service) {
	h.BadStreams = svc
}

// SetSourceHealthService enables server-side health/cache annotations for
// searches requested with includeSourceHealth=true.
func (h *IndexerHandler) SetSourceHealthService(svc *sourcehealth.Service) {
	h.SourceHealthSvc = svc
}

func (h *IndexerHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	categories := r.URL.Query()["cat"]
	imdbID := strings.TrimSpace(r.URL.Query().Get("imdbId"))
	titleID := strings.TrimSpace(r.URL.Query().Get("titleId"))
	numbering := requestEpisodeNumbering(r)
	mediaType := strings.TrimSpace(r.URL.Query().Get("mediaType"))
	query = normalizeDecoratedSeriesQuery(query, mediaType)
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	// Client ID from header (preferred) or query param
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
	max := 5
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			max = parsed
		}
	}

	// Get series metadata for TV shows (episode resolver + daily show detection)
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
	var runtimeMinutes int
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
			runtimeMinutes = seriesMeta.RuntimeMinutes
			if year == 0 && seriesMeta.Year > 0 {
				year = seriesMeta.Year
				log.Printf("[indexer] Populated year %d from series metadata", year)
			}
			if episodeResolver != nil {
				log.Printf("[indexer] Episode resolver created: %d total episodes, %d seasons",
					episodeResolver.TotalEpisodes, len(episodeResolver.SeasonEpisodeCounts))
			}
			if isDaily {
				log.Printf("[indexer] Daily show detected, targetAirDate=%s", targetAirDate)
			}
		}
	}

	// Detect anime for movies via movie metadata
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
			runtimeMinutes = movieTitle.RuntimeMinutes
			// Keep the hydrated canonical title in the filter identity set because
			// the incoming query may itself be an alternate title. Outbound alias
			// queries are capped separately from the complete filter-title set.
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
		RuntimeMinutes:        runtimeMinutes,
		QualityPreset:         strings.TrimSpace(r.URL.Query().Get("qualityPreset")),
	}
	// A preset the client names is checked up front, so it learns why the
	// preset would not be used instead of getting another ranking.
	if checker, ok := h.Service.(requestedPresetChecker); ok {
		if err := checker.CheckRequestedPreset(r.Context(), opts); err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, indexer.ErrQualityPresetNotAllowed) {
				status = http.StatusForbidden
			}
			writeJSONError(w, err.Error(), status)
			return
		}
	}

	useDownloadRanking := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("downloadRanking")), "true")
	if useDownloadRanking {
		opts.UseDownloadRanking = true
	}
	// "Download Season" resolves every episode from the one selected release,
	// so single-episode results must not be offered.
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("seasonPacks")), "true") && mediaType == "series" {
		opts.SeasonPacksOnly = true
	}

	// Check if caller wants filtered results included
	includeFiltered := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("includeFiltered"))) == "true"

	if includeFiltered {
		opts.IncludeFiltered = true
		includeSummary := r.URL.Query().Get("includeAdaptiveSummary") == "true"
		if includeSummary {
			opts.AdaptiveSummary = &models.AdaptiveSearchSummary{}
		}
		scored, err := h.Service.SearchWithScoring(r.Context(), opts)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			statusCode, errResponse := classifySearchError(err)
			w.WriteHeader(statusCode)
			json.NewEncoder(w).Encode(errResponse)
			return
		}

		markBadScoredResults(scored, h.BadStreams)
		if h.DemoMode {
			maskedTitle := buildMaskedTitle(query, year, mediaType)
			for i := range scored {
				scored[i].Title = maskedTitle
				scored[i].Indexer = "Demo"
			}
		}
		annotateScoredResultsProfile(scored, userID)

		// Ensure we return [] instead of null for empty results
		if scored == nil {
			scored = []models.ScoredNZBResult{}
		}

		// Opt-in: annotate debrid cache / remembered usenet health. Waits only
		// a short inline budget; unfinished checks come back "pending" with a
		// token for GET /indexers/source-health.
		sourceHealthToken := ""
		if h.SourceHealthSvc != nil && wantsSourceHealth(r) {
			sourceHealthToken = h.SourceHealthSvc.Annotate(r.Context(), scored)
		}

		w.Header().Set("Content-Type", "application/json")
		if includeSummary {
			json.NewEncoder(w).Encode(struct {
				Results           []models.ScoredNZBResult      `json:"results"`
				Adaptive          *models.AdaptiveSearchSummary `json:"adaptive"`
				SourceHealthToken string                        `json:"sourceHealthToken,omitempty"`
			}{scored, opts.AdaptiveSummary, sourceHealthToken})
		} else {
			json.NewEncoder(w).Encode(scored)
		}
		return
	}

	results, err := h.Service.Search(r.Context(), opts)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		statusCode, errResponse := classifySearchError(err)
		w.WriteHeader(statusCode)
		json.NewEncoder(w).Encode(errResponse)
		return
	}

	// Ensure we return [] instead of null for empty results
	if results == nil {
		results = []models.NZBResult{}
	}
	if h.BadStreams != nil {
		results = h.BadStreams.FilterResults(results)
	}

	// In demo mode, mask actual filenames with the search query info
	if h.DemoMode {
		maskedTitle := buildMaskedTitle(query, year, mediaType)
		for i := range results {
			results[i].Title = maskedTitle
			results[i].Indexer = "Demo"
		}
	}
	annotateResultsProfile(results, userID)

	w.Header().Set("Content-Type", "application/json")
	if h.SourceHealthSvc != nil && wantsSourceHealth(r) {
		json.NewEncoder(w).Encode(h.annotatePlainResults(r.Context(), results))
		return
	}
	json.NewEncoder(w).Encode(results)
}

func wantsSourceHealth(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("includeSourceHealth")), "true")
}

// annotatedNZBResult is the unscored search result shape plus the optional
// source health annotation (keeps the response free of scoring fields).
type annotatedNZBResult struct {
	models.NZBResult
	SourceHealth *models.SourceHealth `json:"sourceHealth,omitempty"`
}

func (h *IndexerHandler) annotatePlainResults(ctx context.Context, results []models.NZBResult) []annotatedNZBResult {
	scored := make([]models.ScoredNZBResult, len(results))
	for i := range results {
		scored[i].NZBResult = results[i]
	}
	h.SourceHealthSvc.Annotate(ctx, scored)
	out := make([]annotatedNZBResult, len(results))
	for i := range results {
		out[i] = annotatedNZBResult{NZBResult: results[i], SourceHealth: scored[i].SourceHealth}
	}
	return out
}

func annotateResultsProfile(results []models.NZBResult, userID string) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	for i := range results {
		if results[i].Attributes == nil {
			results[i].Attributes = map[string]string{}
		}
		results[i].Attributes["profileId"] = userID
	}
}

func annotateScoredResultsProfile(results []models.ScoredNZBResult, userID string) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	for i := range results {
		if results[i].Attributes == nil {
			results[i].Attributes = map[string]string{}
		}
		results[i].Attributes["profileId"] = userID
	}
}

// maxSourceHealthWait caps the long-poll wait for GET /indexers/source-health.
const maxSourceHealthWait = 25 * time.Second

// SourceHealth returns the annotations for a pending search token
// (GET /indexers/source-health?token=...&waitMs=...). With waitMs the request
// long-polls until the checks finish or the wait elapses.
func (h *IndexerHandler) SourceHealth(w http.ResponseWriter, r *http.Request) {
	if h.SourceHealthSvc == nil {
		http.Error(w, "source health unavailable", http.StatusServiceUnavailable)
		return
	}
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}
	var wait time.Duration
	if raw := strings.TrimSpace(r.URL.Query().Get("waitMs")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			wait = time.Duration(ms) * time.Millisecond
		}
	}
	if wait > maxSourceHealthWait {
		wait = maxSourceHealthWait
	}
	snapshot, ok := h.SourceHealthSvc.Snapshot(r.Context(), token, wait)
	if !ok {
		http.Error(w, "unknown or expired token", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snapshot)
}
