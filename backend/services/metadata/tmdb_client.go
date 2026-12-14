package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	_ "image/jpeg"
	_ "image/png"
	"log"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/apiusage"
	"novastream/models"
)

const (
	tmdbBaseURL      = "https://api.themoviedb.org/3"
	tmdbImageBaseURL = "https://image.tmdb.org/t/p"
	// Use optimized image sizes where practical, but keep TV hero/backdrop art sharp.
	// Posters: w780 = 780px wide (enough for portrait cards and detail posters)
	// Backdrops: original (needed for large TV hero/background art)
	// Episode stills: original (used for landscape Continue Watching cards and TV focus art)
	// Profiles: w185 = 185px wide (good for cast member photos)
	tmdbPosterSize   = "w780"
	tmdbBackdropSize = "original"
	tmdbProfileSize  = "w185"
	tmdbLogoSize     = "w500"
	tmdbStillSize    = "original"

	tmdbBackdropAnalysisSize  = "w300"
	maxTMDBBackdropCandidates = 10
	maxTMDBAlternateBackdrops = 5

	// Backdrop analysis downloads run concurrently and share one budget; any
	// signature still missing when it expires falls back to vote-only ranking.
	tmdbBackdropSignatureConcurrency = 6

	// Concurrent per-season requests for one series; the shared request
	// limiter still spaces them.
	tmdbSeasonFetchConcurrency = 6
)

// tmdbBackdropSignatureBudget bounds all backdrop analysis downloads for one
// title (a variable so tests can shorten it).
var tmdbBackdropSignatureBudget = 2500 * time.Millisecond

// TMDB genre ID → name maps (standard IDs that rarely change)
var tmdbMovieGenres = map[int]string{
	28: "Action", 12: "Adventure", 16: "Animation", 35: "Comedy", 80: "Crime",
	99: "Documentary", 18: "Drama", 10751: "Family", 14: "Fantasy", 36: "History",
	27: "Horror", 10402: "Music", 9648: "Mystery", 10749: "Romance", 878: "Sci-Fi",
	10770: "TV Movie", 53: "Thriller", 10752: "War", 37: "Western",
}

var tmdbTVGenres = map[int]string{
	10759: "Action & Adventure", 16: "Animation", 35: "Comedy", 80: "Crime",
	99: "Documentary", 18: "Drama", 10751: "Family", 10762: "Kids", 9648: "Mystery",
	10763: "News", 10764: "Reality", 10765: "Sci-Fi & Fantasy", 10766: "Soap",
	10767: "Talk", 10768: "War & Politics", 37: "Western",
}

var regexpTMDBImageSize = regexp.MustCompile(`/t/p/(?:original|w\d+)/`)

// resolveGenreIDs maps TMDB genre IDs to genre names.
func resolveGenreIDs(ids []int, mediaType string) []string {
	lookup := tmdbMovieGenres
	if mediaType == "tv" {
		lookup = tmdbTVGenres
	}
	var names []string
	for _, id := range ids {
		if name, ok := lookup[id]; ok {
			names = append(names, name)
		}
	}
	return names
}

// movieDetailsCacheEntry provides singleflight-style deduplication for in-flight
// movieDetails calls. Entries live only while a fetch is in progress and are
// removed once it completes — persistence is handled by the file cache.
type movieDetailsCacheEntry struct {
	result *models.Title
	err    error
	done   chan struct{}
}

type tmdbHTTPError struct {
	StatusCode int
	Status     string
}

func (e *tmdbHTTPError) Error() string {
	return "tmdb request failed: " + e.Status
}

func isTMDBNotFound(err error) bool {
	var httpErr *tmdbHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound
}

type tmdbClient struct {
	requestLimiter *tmdbClient // root client owns the budget across metadata languages
	apiKey         string
	language       string
	httpc          *http.Client
	cache          *fileCache // Optional cache for expensive lookups

	// Rate limiting (shared through requestLimiter across metadata languages)
	limiter     priorityLimiter
	minInterval time.Duration

	// In-flight singleflight map for movieDetails — holds only requests
	// currently being fetched (bounded), not a process-lifetime cache.
	movieCache sync.Map
	// seriesCache is the same in-flight map for seriesDetails.
	seriesCache sync.Map
}

func (c *tmdbClient) waitForRequestSlot(ctx context.Context) error {
	if c.requestLimiter != nil {
		return c.requestLimiter.waitForRequestSlot(ctx)
	}
	return c.limiter.Wait(ctx, c.minInterval)
}

func tmdbRetryDelay(resp *http.Response, fallback time.Duration) time.Duration {
	if resp != nil {
		if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
			if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
				return time.Duration(seconds) * time.Second
			}
			if retryAt, err := http.ParseTime(raw); err == nil {
				if delay := time.Until(retryAt); delay > 0 {
					return delay
				}
			}
		}
	}
	return fallback
}

func (c *tmdbClient) beginSharedCooldown(delay time.Duration) {
	if c.requestLimiter != nil {
		c.requestLimiter.beginSharedCooldown(delay)
		return
	}
	c.limiter.BeginCooldown(delay)
}

func newTMDBClient(apiKey, language string, httpc *http.Client, cache *fileCache) *tmdbClient {
	if httpc == nil {
		httpc = &http.Client{Timeout: 15 * time.Second}
	}
	if httpc.Timeout == 0 {
		bounded := *httpc
		bounded.Timeout = 15 * time.Second
		httpc = &bounded
	}
	httpc = apiusage.TrackClient(httpc, "TMDB", "Metadata API")
	return &tmdbClient{
		apiKey:      strings.TrimSpace(apiKey),
		language:    language,
		httpc:       httpc,
		cache:       cache,
		minInterval: 25 * time.Millisecond, // Bound aggregate requests; respect provider 429 cooldowns.
	}
}

// doGET performs an HTTP GET with rate limiting and retry with exponential backoff
func (c *tmdbClient) doGET(ctx context.Context, endpoint string, v any) error {
	var lastErr error
	backoff := 300 * time.Millisecond

	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := c.waitForRequestSlot(ctx); err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}

		resp, err := doRedacted(c.httpc, req)
		if err != nil {
			lastErr = err
			log.Printf("[tmdb] http error (attempt %d/3): %v", attempt+1, err)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err := sleepWithContext(ctx, backoff); err != nil {
				return err
			}
			backoff *= 2
			continue
		}

		// Handle rate limiting and server errors
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			retryDelay := tmdbRetryDelay(resp, backoff)
			resp.Body.Close()
			log.Printf("[tmdb] rate limited or server error (attempt %d/3): status %d", attempt+1, resp.StatusCode)
			lastErr = &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
			if resp.StatusCode == http.StatusTooManyRequests {
				c.beginSharedCooldown(retryDelay)
			}
			if err := sleepWithContext(ctx, retryDelay); err != nil {
				return err
			}
			backoff *= 2
			continue
		}

		if resp.StatusCode >= 400 {
			resp.Body.Close()
			return &tmdbHTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
		}

		err = json.NewDecoder(resp.Body).Decode(v)
		resp.Body.Close()
		if err != nil {
			return err
		}
		return nil
	}

	return lastErr
}

func sleepWithContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *tmdbClient) isConfigured() bool {
	return c != nil && c.apiKey != ""
}

type tmdbExternalIDsResponse struct {
	IMDBID      string `json:"imdb_id"`
	TVDBID      int64  `json:"tvdb_id"`
	FacebookID  string `json:"facebook_id"`
	InstagramID string `json:"instagram_id"`
	TwitterID   string `json:"twitter_id"`
}

type tmdbVideosResponse struct {
	Results []tmdbVideo `json:"results"`
}

type tmdbVideo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Key         string `json:"key"`
	Site        string `json:"site"`
	Type        string `json:"type"`
	Official    bool   `json:"official"`
	PublishedAt string `json:"published_at"`
	ISO6391     string `json:"iso_639_1"`
	ISO31661    string `json:"iso_3166_1"`
	Size        int    `json:"size"`
}

type tmdbReleaseDatesResponse struct {
	Results []tmdbReleaseCountry `json:"results"`
}

type tmdbCreditsResponse struct {
	Cast []struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Character   string `json:"character"`
		Order       int    `json:"order"`
		ProfilePath string `json:"profile_path"`
	} `json:"cast"`
	Crew []struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Job         string `json:"job"`
		Department  string `json:"department"`
		ProfilePath string `json:"profile_path"`
	} `json:"crew"`
}

// tmdbAggregateCreditsResponse is for TV shows using /aggregate_credits endpoint
type tmdbAggregateCreditsResponse struct {
	Cast []struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Order       int    `json:"order"`
		ProfilePath string `json:"profile_path"`
		Roles       []struct {
			Character    string `json:"character"`
			EpisodeCount int    `json:"episode_count"`
		} `json:"roles"`
	} `json:"cast"`
	Crew []struct {
		ID                int64  `json:"id"`
		Name              string `json:"name"`
		Department        string `json:"department"`
		ProfilePath       string `json:"profile_path"`
		TotalEpisodeCount int    `json:"total_episode_count"`
		Jobs              []struct {
			Job          string `json:"job"`
			EpisodeCount int    `json:"episode_count"`
		} `json:"jobs"`
	} `json:"crew"`
}

type tmdbReleaseCountry struct {
	ISO31661     string             `json:"iso_3166_1"`
	ReleaseDates []tmdbReleaseEntry `json:"release_dates"`
}

type tmdbReleaseEntry struct {
	Certification string   `json:"certification"`
	ISO6391       string   `json:"iso_639_1"`
	Note          string   `json:"note"`
	ReleaseDate   string   `json:"release_date"`
	Type          int      `json:"type"`
	Descriptors   []string `json:"descriptors"`
}

func pickTMDBName(mediaType, seriesName, movieTitle string) string {
	if mediaType == "movie" && movieTitle != "" {
		return movieTitle
	}
	if seriesName != "" {
		return seriesName
	}
	if movieTitle != "" {
		return movieTitle
	}
	return ""
}

func parseTMDBYear(movieDate, seriesDate string) int {
	date := movieDate
	if date == "" {
		date = seriesDate
	}
	if date == "" {
		return 0
	}
	if t, err := time.Parse("2006-01-02", date); err == nil {
		return t.Year()
	}
	if len(date) >= 4 {
		if y, err := strconv.Atoi(date[:4]); err == nil {
			return y
		}
	}
	return 0
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func buildTMDBImage(imagePath, size, imageType string) *models.Image {
	trimmed := strings.TrimSpace(imagePath)
	if trimmed == "" {
		return nil
	}
	fullPath := path.Join(size, strings.TrimPrefix(trimmed, "/"))
	return &models.Image{
		URL:  fmt.Sprintf("%s/%s", tmdbImageBaseURL, fullPath),
		Type: imageType,
	}
}

// tmdbImageItem represents a single image from TMDB's /images endpoint
type tmdbImageItem struct {
	FilePath    string  `json:"file_path"`
	AspectRatio float64 `json:"aspect_ratio"`
	Height      int     `json:"height"`
	Width       int     `json:"width"`
	VoteAverage float64 `json:"vote_average"`
	ISO6391     string  `json:"iso_639_1"`
}

// tmdbImagesResponse represents the response from TMDB's /images endpoint
type tmdbImagesResponse struct {
	Backdrops []tmdbImageItem `json:"backdrops"`
	Logos     []tmdbImageItem `json:"logos"`
	Posters   []tmdbImageItem `json:"posters"`
}

// tmdbImagesResult contains logo plus clean/text variants for posters and backdrops.
type tmdbImagesResult struct {
	LogoSelectionVersion int
	Logo                 *models.Image
	TextlessPoster       *models.Image
	TextPoster           *models.Image // Best poster with title text (has language tag)
	Posters              []models.Image
	TextlessBackdrop     *models.Image
	TextBackdrop         *models.Image // Best backdrop with language tag when available
	Backdrops            []models.Image
}

// fetchImages retrieves logo and textless poster for a movie or TV show from TMDB
// Uses a single API call to get both, improving efficiency
func (c *tmdbClient) fetchImages(ctx context.Context, mediaType string, tmdbID int64) (*tmdbImagesResult, error) {
	return c.fetchImagesWithAnalysis(ctx, mediaType, tmdbID, true)
}

// fetchShelfImages is the shelf variant of fetchImages: the same metadata
// request and selection, ranked by vote average alone. It skips the image
// downloads that fingerprint alternate backdrops and measure logo brightness,
// which only details pages and the hero need.
func (c *tmdbClient) fetchShelfImages(ctx context.Context, mediaType string, tmdbID int64) (*tmdbImagesResult, error) {
	return c.fetchImagesWithAnalysis(ctx, mediaType, tmdbID, false)
}
