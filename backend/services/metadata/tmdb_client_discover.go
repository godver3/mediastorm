package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"novastream/models"
)

// discoverSimilar uses TMDB's /discover endpoint with genre and keyword filters
// to find content similar to a seed title. Returns up to 20 titles.
func (c *tmdbClient) discoverSimilar(ctx context.Context, mediaType string, genreIDs []int64, excludeTMDBID int64, opts discoverSimilarOpts) ([]models.Title, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}

	// Build genre filter — use at most 2 genres (AND logic) to avoid overly narrow results
	var genreParts []string
	for i, id := range genreIDs {
		if i >= 2 {
			break
		}
		genreParts = append(genreParts, fmt.Sprintf("%d", id))
	}

	// Build keyword filter — OR logic (pipe separated)
	var kwParts []string
	for _, id := range opts.KeywordIDs {
		kwParts = append(kwParts, fmt.Sprintf("%d", id))
	}

	endpoint := fmt.Sprintf("%s/discover/%s?api_key=%s&sort_by=vote_average.desc&vote_count.gte=50&page=1",
		tmdbBaseURL, apiMediaType, c.apiKey)
	if len(genreParts) > 0 {
		endpoint += "&with_genres=" + strings.Join(genreParts, ",")
	}
	if len(kwParts) > 0 {
		endpoint += "&with_keywords=" + strings.Join(kwParts, "|")
	}
	if opts.OriginalLanguage != "" {
		endpoint += "&with_original_language=" + url.QueryEscape(opts.OriginalLanguage)
	}
	dateField := "first_air_date"
	if apiMediaType == "movie" {
		dateField = "primary_release_date"
	}
	if opts.YearFrom > 0 {
		endpoint += fmt.Sprintf("&%s.gte=%d-01-01", dateField, opts.YearFrom)
	}
	if opts.YearTo > 0 {
		endpoint += fmt.Sprintf("&%s.lte=%d-12-31", dateField, opts.YearTo)
	}
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint += "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		Results []struct {
			ID               int64   `json:"id"`
			Name             string  `json:"name"`
			Title            string  `json:"title"`
			Overview         string  `json:"overview"`
			OriginalLanguage string  `json:"original_language"`
			PosterPath       string  `json:"poster_path"`
			BackdropPath     string  `json:"backdrop_path"`
			Popularity       float64 `json:"popularity"`
			VoteAverage      float64 `json:"vote_average"`
			FirstAirDate     string  `json:"first_air_date"`
			ReleaseDate      string  `json:"release_date"`
			GenreIDs         []int   `json:"genre_ids"`
		} `json:"results"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb discover similar for %s failed: %w", apiMediaType, err)
	}

	titles := make([]models.Title, 0, len(payload.Results))
	resultMediaType := "movie"
	if apiMediaType == "tv" {
		resultMediaType = "series"
	}
	for _, r := range payload.Results {
		if r.ID == excludeTMDBID {
			continue
		}
		title := models.Title{
			ID:        fmt.Sprintf("tmdb:%s:%d", apiMediaType, r.ID),
			Name:      pickTMDBName(apiMediaType, r.Name, r.Title),
			Overview:  r.Overview,
			Language:  r.OriginalLanguage,
			MediaType: resultMediaType,
			TMDBID:    r.ID,
		}
		if year := parseTMDBYear(r.ReleaseDate, r.FirstAirDate); year != 0 {
			title.Year = year
		}
		if resultMediaType == "movie" {
			title.Status = models.MovieReleaseStatusFromReleaseDate(r.ReleaseDate)
			title.ReleaseDate = models.NormalizeReleaseDate(r.ReleaseDate)
		} else if resultMediaType == "series" {
			title.Status = models.SeriesReleaseStatusFromDate(r.FirstAirDate)
			title.ReleaseDate = models.NormalizeReleaseDate(r.FirstAirDate)
		}
		if poster := buildTMDBImage(r.PosterPath, tmdbPosterSize, "poster"); poster != nil {
			title.Poster = poster
		}
		if backdrop := buildTMDBImage(r.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
			title.Backdrop = backdrop
		}
		title.Popularity = scoreFallback(r.Popularity, r.VoteAverage)
		if genres := resolveGenreIDs(r.GenreIDs, apiMediaType); len(genres) > 0 {
			title.Genres = genres
		}
		titles = append(titles, title)
		if len(titles) >= 20 {
			break
		}
	}

	return titles, nil
}

// fetchSimilar retrieves similar movies or TV shows from TMDB
// Returns up to 20 similar titles
func (c *tmdbClient) fetchSimilar(ctx context.Context, mediaType string, tmdbID int64) ([]models.Title, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	// Map "series" to "tv" for TMDB API
	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, apiMediaType, fmt.Sprintf("%d", tmdbID), "similar")
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint = endpoint + "&language=" + normalizeLanguage(lang)
	}
	originalLanguage := tmdbOriginalLanguageFilter(c.language)

	var payload tmdbSimilarResponse
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb similar for %s/%d failed: %w", apiMediaType, tmdbID, err)
	}

	return tmdbSimilarResultsToTitles(apiMediaType, payload.Results, originalLanguage), nil
}

// tmdbSimilarResultsToTitles maps /similar and /recommendations results,
// keeping only the metadata original language when one is configured.
func tmdbSimilarResultsToTitles(apiMediaType string, results []tmdbSimilarResult, originalLanguage string) []models.Title {
	// Convert results to Title slice
	titles := make([]models.Title, 0, len(results))
	for _, r := range results {
		if originalLanguage != "" && !tmdbOriginalLanguageMatches(r.OriginalLanguage, originalLanguage) {
			continue
		}
		// Determine the media type for the result
		resultMediaType := "movie"
		if apiMediaType == "tv" {
			resultMediaType = "series"
		}

		title := models.Title{
			ID:        fmt.Sprintf("tmdb:%s:%d", apiMediaType, r.ID),
			Name:      pickTMDBName(apiMediaType, r.Name, r.Title),
			Overview:  r.Overview,
			Language:  r.OriginalLanguage,
			MediaType: resultMediaType,
			TMDBID:    r.ID,
		}
		if year := parseTMDBYear(r.ReleaseDate, r.FirstAirDate); year != 0 {
			title.Year = year
		}
		if resultMediaType == "movie" {
			title.Status = models.MovieReleaseStatusFromReleaseDate(r.ReleaseDate)
			title.ReleaseDate = models.NormalizeReleaseDate(r.ReleaseDate)
		} else if resultMediaType == "series" {
			title.Status = models.SeriesReleaseStatusFromDate(r.FirstAirDate)
			title.ReleaseDate = models.NormalizeReleaseDate(r.FirstAirDate)
		}
		if poster := buildTMDBImage(r.PosterPath, tmdbPosterSize, "poster"); poster != nil {
			title.Poster = poster
		}
		if backdrop := buildTMDBImage(r.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
			title.Backdrop = backdrop
		}
		title.Popularity = scoreFallback(r.Popularity, r.VoteAverage)

		titles = append(titles, title)
	}

	return titles
}

// searchByTitle searches TMDB for a movie or TV show by title and optional year.
// Returns the best matching Title or nil if no match found.
func (c *tmdbClient) searchByTitle(ctx context.Context, title string, year int, mediaType string) (*models.Title, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" && apiMediaType != "tv" {
		apiMediaType = "multi"
	}
	if apiMediaType == "series" {
		apiMediaType = "tv"
	}

	endpoint := fmt.Sprintf("%s/search/%s?api_key=%s&query=%s",
		tmdbBaseURL, apiMediaType, c.apiKey, url.QueryEscape(title))
	if year > 0 {
		if apiMediaType == "movie" {
			endpoint += fmt.Sprintf("&year=%d", year)
		} else {
			endpoint += fmt.Sprintf("&first_air_date_year=%d", year)
		}
	}
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint += "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		Results []struct {
			ID           int64   `json:"id"`
			Name         string  `json:"name"`
			Title        string  `json:"title"`
			MediaType    string  `json:"media_type"`
			Overview     string  `json:"overview"`
			PosterPath   string  `json:"poster_path"`
			BackdropPath string  `json:"backdrop_path"`
			ReleaseDate  string  `json:"release_date"`
			FirstAirDate string  `json:"first_air_date"`
			Popularity   float64 `json:"popularity"`
			VoteAverage  float64 `json:"vote_average"`
		} `json:"results"`
	}

	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb search for %q failed: %w", title, err)
	}

	if len(payload.Results) == 0 {
		return nil, nil
	}

	r := payload.Results[0]

	// Determine result media type
	resultMediaType := "movie"
	if apiMediaType == "tv" || r.MediaType == "tv" {
		resultMediaType = "series"
	}

	result := &models.Title{
		ID:        fmt.Sprintf("tmdb:%s:%d", apiMediaType, r.ID),
		Name:      pickTMDBName(apiMediaType, r.Name, r.Title),
		Overview:  r.Overview,
		MediaType: resultMediaType,
		TMDBID:    r.ID,
	}
	if y := parseTMDBYear(r.ReleaseDate, r.FirstAirDate); y != 0 {
		result.Year = y
	}
	if poster := buildTMDBImage(r.PosterPath, tmdbPosterSize, "poster"); poster != nil {
		result.Poster = poster
	}
	if backdrop := buildTMDBImage(r.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
		result.Backdrop = backdrop
	}
	result.Popularity = scoreFallback(r.Popularity, r.VoteAverage)

	return result, nil
}

// discoverByGenre fetches movies or TV shows for a given genre from TMDB discover API
func (c *tmdbClient) discoverByGenre(ctx context.Context, mediaType string, genreID int64, page int, sortBy, direction string) ([]models.Title, int, error) {
	return c.discoverTitles(ctx, mediaType, fmt.Sprintf("&with_genres=%d", genreID), fmt.Sprintf("genre genreId=%d", genreID), page, sortBy, direction)
}

// discoverByDecade fetches movies or TV shows released within a decade (e.g. 1980 → 1980-1989)
// from the TMDB discover API. A vote-count floor keeps current-popularity spikes on obscure
// titles from drowning out the well-known releases of older decades.
func (c *tmdbClient) discoverByDecade(ctx context.Context, mediaType string, decadeStart int, page int, sortBy, direction string) ([]models.Title, int, error) {
	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	dateField := "primary_release_date"
	minVotes := 300
	if apiMediaType != "movie" {
		dateField = "first_air_date"
		minVotes = 50
	}
	filter := fmt.Sprintf("&%s.gte=%d-01-01&%s.lte=%d-12-31&vote_count.gte=%d", dateField, decadeStart, dateField, decadeStart+9, minVotes)
	return c.discoverTitles(ctx, mediaType, filter, fmt.Sprintf("decade decade=%d", decadeStart), page, sortBy, direction)
}

// discoverTitles runs a TMDB discover query with the given extra filter params
// (already URL-encoded, starting with "&") sorted by popularity.
func (c *tmdbClient) discoverTitles(ctx context.Context, mediaType, filterQuery, logLabel string, page int, sortBy, direction string) ([]models.Title, int, error) {
	start := time.Now()
	if !c.isConfigured() {
		return nil, 0, errors.New("tmdb api key not configured")
	}

	// Map "series" to "tv" for TMDB API
	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}

	tmdbSort := tmdbDiscoverSort(apiMediaType, sortBy, direction)
	endpoint := fmt.Sprintf("%s/discover/%s?api_key=%s%s&sort_by=%s&page=%d",
		tmdbBaseURL, apiMediaType, c.apiKey, filterQuery, url.QueryEscape(tmdbSort), page)
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint = endpoint + "&language=" + normalizeLanguage(lang)
		if originalLanguage := tmdbOriginalLanguageFilter(lang); originalLanguage != "" {
			endpoint = endpoint + "&with_original_language=" + url.QueryEscape(originalLanguage)
		}
	}

	var payload struct {
		Results []struct {
			ID               int64   `json:"id"`
			Name             string  `json:"name"`
			Title            string  `json:"title"`
			Overview         string  `json:"overview"`
			OriginalLanguage string  `json:"original_language"`
			PosterPath       string  `json:"poster_path"`
			BackdropPath     string  `json:"backdrop_path"`
			Popularity       float64 `json:"popularity"`
			VoteAverage      float64 `json:"vote_average"`
			FirstAirDate     string  `json:"first_air_date"`
			ReleaseDate      string  `json:"release_date"`
			GenreIDs         []int   `json:"genre_ids"`
		} `json:"results"`
		TotalResults int `json:"total_results"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, 0, fmt.Errorf("tmdb discover %s for %s failed: %w", logLabel, apiMediaType, err)
	}
	log.Printf(
		"[tmdb] discover %s fetched mediaType=%s page=%d results=%d total=%d duration=%s",
		logLabel,
		apiMediaType,
		page,
		len(payload.Results),
		payload.TotalResults,
		time.Since(start).Round(time.Millisecond),
	)

	titles := make([]models.Title, 0, len(payload.Results))
	for _, r := range payload.Results {
		resultMediaType := "movie"
		if apiMediaType == "tv" {
			resultMediaType = "series"
		}

		title := models.Title{
			ID:        fmt.Sprintf("tmdb:%s:%d", apiMediaType, r.ID),
			Name:      pickTMDBName(apiMediaType, r.Name, r.Title),
			Overview:  r.Overview,
			Language:  r.OriginalLanguage,
			MediaType: resultMediaType,
			TMDBID:    r.ID,
		}
		if year := parseTMDBYear(r.ReleaseDate, r.FirstAirDate); year != 0 {
			title.Year = year
		}
		if poster := buildTMDBImage(r.PosterPath, tmdbPosterSize, "poster"); poster != nil {
			title.Poster = poster
		}
		if backdrop := buildTMDBImage(r.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
			title.Backdrop = backdrop
		}
		title.Popularity = scoreFallback(r.Popularity, r.VoteAverage)
		if genres := resolveGenreIDs(r.GenreIDs, apiMediaType); len(genres) > 0 {
			title.Genres = genres
		}
		titles = append(titles, title)
	}

	return titles, payload.TotalResults, nil
}

func tmdbDiscoverSort(apiMediaType, sortBy, direction string) string {
	if direction != "asc" && direction != "desc" {
		direction = "desc"
	}
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "name":
		if apiMediaType == "tv" {
			return "name." + direction
		}
		return "title." + direction
	case "year":
		if apiMediaType == "tv" {
			return "first_air_date." + direction
		}
		return "primary_release_date." + direction
	case "rating":
		return "vote_average." + direction
	default:
		return "popularity.desc"
	}
}

const (
	TMDBSourcePublicList        = "public-list"
	TMDBSourceProductionCompany = "production-company"
	TMDBSourceNetwork           = "network"
	TMDBSourceMovieCollection   = "movie-collection"
	TMDBSourcePersonCredits     = "person-credits"
	TMDBSourceDirectorCredits   = "director-credits"
	TMDBSourceCustomDiscover    = "custom-discover"
)

var tmdbShelfSourceTypes = map[string]struct{}{
	TMDBSourcePublicList:        {},
	TMDBSourceProductionCompany: {},
	TMDBSourceNetwork:           {},
	TMDBSourceMovieCollection:   {},
	TMDBSourcePersonCredits:     {},
	TMDBSourceDirectorCredits:   {},
	TMDBSourceCustomDiscover:    {},
}

// TMDBListOptions identifies a TMDB-backed shelf and controls its paging.
type TMDBListOptions struct {
	DeferArtwork  bool
	SourceType    string
	SourceID      string
	MediaType     string
	Sort          string
	DiscoverQuery string
	Limit         int
	Offset        int
	ArtworkLimit  int
}
