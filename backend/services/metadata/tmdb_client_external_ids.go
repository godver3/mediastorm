package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

func (c *tmdbClient) fetchExternalID(ctx context.Context, mediaType string, tmdbID int64) (string, error) {
	if !c.isConfigured() {
		return "", errors.New("tmdb api key not configured")
	}

	// Map "series" to "tv" for TMDB API
	apiMediaType := mediaType
	if mediaType == "series" {
		apiMediaType = "tv"
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, apiMediaType, fmt.Sprintf("%d", tmdbID), "external_ids")
	if err != nil {
		return "", err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey

	var payload tmdbExternalIDsResponse
	var lastErr error
	backoff := 300 * time.Millisecond

	for attempt := 0; attempt < 3; attempt++ {
		if err := c.waitForRequestSlot(ctx); err != nil {
			return "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return "", err
		}

		resp, err := doRedacted(c.httpc, req)
		if err != nil {
			lastErr = err
			log.Printf("[tmdb] fetchExternalID http error (attempt %d/3): %v", attempt+1, err)
			time.Sleep(backoff)
			backoff *= 2
			continue
		}

		// Handle rate limiting and server errors with retry
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			retryDelay := tmdbRetryDelay(resp, backoff)
			resp.Body.Close()
			log.Printf("[tmdb] fetchExternalID rate limited (attempt %d/3): status %d", attempt+1, resp.StatusCode)
			lastErr = &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
			if resp.StatusCode == http.StatusTooManyRequests {
				c.beginSharedCooldown(retryDelay)
			}
			if err := sleepWithContext(ctx, retryDelay); err != nil {
				return "", err
			}
			backoff *= 2
			continue
		}

		if resp.StatusCode >= 400 {
			resp.Body.Close()
			return "", &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
		}

		err = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(payload.IMDBID), nil
	}

	return "", lastErr
}

// findMovieByIMDBID looks up a movie's TMDB ID using its IMDB ID
func (c *tmdbClient) findMovieByIMDBID(ctx context.Context, imdbID string) (int64, error) {
	if !c.isConfigured() {
		return 0, errors.New("tmdb api key not configured")
	}
	if imdbID == "" {
		return 0, errors.New("imdb id required")
	}

	// Ensure IMDB ID has tt prefix
	if !strings.HasPrefix(imdbID, "tt") {
		imdbID = "tt" + imdbID
	}

	endpoint := fmt.Sprintf("%s/find/%s?api_key=%s&external_source=imdb_id", tmdbBaseURL, imdbID, c.apiKey)

	var lastErr error
	backoff := 300 * time.Millisecond

	for attempt := 0; attempt < 3; attempt++ {
		// Don't retry if context is already canceled
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}

		if err := c.waitForRequestSlot(ctx); err != nil {
			return 0, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, err
		}

		resp, err := doRedacted(c.httpc, req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err() // context canceled — don't retry
			}
			lastErr = err
			log.Printf("[tmdb] findMovieByIMDBID http error (attempt %d/3): %v", attempt+1, err)
			time.Sleep(backoff)
			backoff *= 2
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			retryDelay := tmdbRetryDelay(resp, backoff)
			resp.Body.Close()
			log.Printf("[tmdb] findMovieByIMDBID rate limited (attempt %d/3): status %d", attempt+1, resp.StatusCode)
			lastErr = &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
			if resp.StatusCode == http.StatusTooManyRequests {
				c.beginSharedCooldown(retryDelay)
			}
			if err := sleepWithContext(ctx, retryDelay); err != nil {
				return 0, err
			}
			backoff *= 2
			continue
		}

		if resp.StatusCode >= 400 {
			resp.Body.Close()
			return 0, &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
		}

		var result struct {
			MovieResults []struct {
				ID int64 `json:"id"`
			} `json:"movie_results"`
		}
		err = json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if err != nil {
			return 0, err
		}

		if len(result.MovieResults) > 0 {
			return result.MovieResults[0].ID, nil
		}
		return 0, fmt.Errorf("no movie found for IMDB ID %s", imdbID)
	}

	return 0, lastErr
}

// findTVByIMDBID looks up a TV show's TMDB ID using its IMDB ID
func (c *tmdbClient) findTVByIMDBID(ctx context.Context, imdbID string) (int64, error) {
	if !c.isConfigured() {
		return 0, errors.New("tmdb api key not configured")
	}
	if imdbID == "" {
		return 0, errors.New("imdb id required")
	}
	if !strings.HasPrefix(imdbID, "tt") {
		imdbID = "tt" + imdbID
	}

	endpoint := fmt.Sprintf("%s/find/%s?api_key=%s&external_source=imdb_id", tmdbBaseURL, imdbID, c.apiKey)

	var lastErr error
	backoff := 300 * time.Millisecond

	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}

		if err := c.waitForRequestSlot(ctx); err != nil {
			return 0, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, err
		}

		resp, err := doRedacted(c.httpc, req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			lastErr = err
			log.Printf("[tmdb] findTVByIMDBID http error (attempt %d/3): %v", attempt+1, err)
			time.Sleep(backoff)
			backoff *= 2
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			retryDelay := tmdbRetryDelay(resp, backoff)
			resp.Body.Close()
			log.Printf("[tmdb] findTVByIMDBID rate limited (attempt %d/3): status %d", attempt+1, resp.StatusCode)
			lastErr = &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
			if resp.StatusCode == http.StatusTooManyRequests {
				c.beginSharedCooldown(retryDelay)
			}
			if err := sleepWithContext(ctx, retryDelay); err != nil {
				return 0, err
			}
			backoff *= 2
			continue
		}

		if resp.StatusCode >= 400 {
			resp.Body.Close()
			return 0, &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
		}

		var result struct {
			TVResults []struct {
				ID int64 `json:"id"`
			} `json:"tv_results"`
		}
		err = json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if err != nil {
			return 0, err
		}

		if len(result.TVResults) > 0 {
			return result.TVResults[0].ID, nil
		}
		return 0, fmt.Errorf("no TV show found for IMDB ID %s", imdbID)
	}

	return 0, lastErr
}

// findByTVDBID resolves a stored legacy TVDB title ID through TMDB. This keeps
// old identities useful even when TVDB itself is disabled.
func (c *tmdbClient) findByTVDBID(ctx context.Context, tvdbID int64, mediaType string) (int64, error) {
	if !c.isConfigured() {
		return 0, errors.New("tmdb api key not configured")
	}
	if tvdbID <= 0 {
		return 0, errors.New("tvdb id required")
	}
	kind := "series"
	if strings.EqualFold(strings.TrimSpace(mediaType), "movie") {
		kind = "movie"
	}
	cacheID := cacheKey("tmdb", "find", "tvdb", kind, strconv.FormatInt(tvdbID, 10))
	if c.cache != nil {
		var cached int64
		if ok, _ := c.cache.get(cacheID, &cached); ok && cached > 0 {
			return cached, nil
		}
	}

	endpoint := fmt.Sprintf("%s/find/%d?api_key=%s&external_source=tvdb_id", tmdbBaseURL, tvdbID, c.apiKey)
	var result struct {
		MovieResults []struct {
			ID int64 `json:"id"`
		} `json:"movie_results"`
		TVResults []struct {
			ID int64 `json:"id"`
		} `json:"tv_results"`
	}
	if err := c.doGET(ctx, endpoint, &result); err != nil {
		return 0, err
	}
	if kind == "movie" {
		if len(result.MovieResults) > 0 {
			id := result.MovieResults[0].ID
			if c.cache != nil {
				_ = c.cache.set(cacheID, id)
			}
			return id, nil
		}
	} else if len(result.TVResults) > 0 {
		id := result.TVResults[0].ID
		if c.cache != nil {
			_ = c.cache.set(cacheID, id)
		}
		return id, nil
	}
	return 0, fmt.Errorf("no %s found for TVDB ID %d", mediaType, tvdbID)
}

func mapTMDBReleaseType(releaseType int) string {
	switch releaseType {
	case 1:
		return "premiere"
	case 2:
		return "theatricalLimited"
	case 3:
		return "theatrical"
	case 4:
		return "digital"
	case 5:
		return "physical"
	case 6:
		return "tv"
	default:
		return ""
	}
}

// tmdbSimilarResponse represents the response from TMDB's /similar endpoint
type tmdbSimilarResponse struct {
	Results []tmdbSimilarResult `json:"results"`
}

type tmdbSimilarResult struct {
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
	GenreIDs         []int64 `json:"genre_ids"`
	VoteCount        int     `json:"vote_count"`
}

type tmdbDailyTrendingResponse struct {
	Results []struct {
		ID               int64    `json:"id"`
		Name             string   `json:"name"`
		Title            string   `json:"title"`
		OriginalName     string   `json:"original_name"`
		OriginalTitle    string   `json:"original_title"`
		Overview         string   `json:"overview"`
		OriginalLanguage string   `json:"original_language"`
		OriginCountry    []string `json:"origin_country"`
		PosterPath       string   `json:"poster_path"`
		BackdropPath     string   `json:"backdrop_path"`
		Popularity       float64  `json:"popularity"`
		VoteCount        int      `json:"vote_count"`
		FirstAirDate     string   `json:"first_air_date"`
		ReleaseDate      string   `json:"release_date"`
		GenreIDs         []int    `json:"genre_ids"`
		Adult            bool     `json:"adult"`
		Video            bool     `json:"video"`
	} `json:"results"`
}

// trendingDaily returns TMDB's ordered daily trending chart for one media type.
// Adult entries and movie results classified as videos are excluded before the
// service chooses the first eligible titles for Top 10 Today.
func (c *tmdbClient) trendingDaily(ctx context.Context, mediaType string) ([]models.TrendingItem, error) {
	return c.trendingDailyPage(ctx, mediaType, 1)
}

func (c *tmdbClient) trendingDailyPage(ctx context.Context, mediaType string, page int) ([]models.TrendingItem, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	if page < 1 {
		page = 1
	}

	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}
	endpoint, err := url.JoinPath(tmdbBaseURL, "trending", apiMediaType, "day")
	if err != nil {
		return nil, err
	}
	query := url.Values{"api_key": {c.apiKey}, "page": {strconv.Itoa(page)}}
	if lang := strings.TrimSpace(c.language); lang != "" {
		query.Set("language", normalizeLanguage(lang))
	}
	endpoint += "?" + query.Encode()

	var payload tmdbDailyTrendingResponse
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb daily trending %s failed: %w", apiMediaType, err)
	}

	resultMediaType := "movie"
	if apiMediaType == "tv" {
		resultMediaType = "series"
	}
	items := make([]models.TrendingItem, 0, len(payload.Results))
	for _, result := range payload.Results {
		if result.ID <= 0 || result.Adult || (apiMediaType == "movie" && result.Video) {
			continue
		}
		name := strings.TrimSpace(pickTMDBName(apiMediaType, result.Name, result.Title))
		if name == "" {
			continue
		}
		originalName := strings.TrimSpace(result.OriginalTitle)
		if apiMediaType == "tv" {
			originalName = strings.TrimSpace(result.OriginalName)
		}
		if strings.EqualFold(originalName, name) {
			originalName = ""
		}

		title := models.Title{
			ID:           fmt.Sprintf("tmdb:%s:%d", apiMediaType, result.ID),
			Name:         name,
			OriginalName: originalName,
			Overview:     strings.TrimSpace(result.Overview),
			Language:     strings.TrimSpace(result.OriginalLanguage),
			MediaType:    resultMediaType,
			// Original language; origin country comes with TV results only
			// (movies are filled in by enrichMovieOriginCountry).
			OriginalLanguage: strings.TrimSpace(result.OriginalLanguage),
			TMDBID:           result.ID,
			Popularity:       result.Popularity,
			VoteCount:        result.VoteCount,
			Genres:           resolveGenreIDs(result.GenreIDs, apiMediaType),
			Adult:            result.Adult,
		}
		title.Year = parseTMDBYear(result.ReleaseDate, result.FirstAirDate)
		if len(result.OriginCountry) > 0 {
			title.CountryCode = strings.ToUpper(strings.TrimSpace(result.OriginCountry[0]))
		}
		if apiMediaType == "movie" {
			title.Status = models.MovieReleaseStatusFromReleaseDate(result.ReleaseDate)
			title.ReleaseDate = models.NormalizeReleaseDate(result.ReleaseDate)
		} else {
			title.Status = models.SeriesReleaseStatusFromDate(result.FirstAirDate)
			title.ReleaseDate = models.NormalizeReleaseDate(result.FirstAirDate)
		}
		title.Poster = buildTMDBImage(result.PosterPath, tmdbPosterSize, "poster")
		title.Backdrop = buildTMDBImage(result.BackdropPath, tmdbBackdropSize, "backdrop")
		items = append(items, models.TrendingItem{Rank: (page-1)*20 + len(items) + 1, Title: title})
	}
	return items, nil
}
