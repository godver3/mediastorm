package metadata

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

// StreamTrailerWithRange proxies a YouTube video to the provided writer with range request support.
// It first extracts the direct stream URL (using cached value if available),
// then proxies the MP4 content directly to iOS (format 18 is already iOS-compatible).
func (s *Service) StreamTrailerWithRange(ctx context.Context, videoURL string, rangeHeader string, w io.Writer) error {
	// First, extract the direct stream URL (this uses cache if available)
	// Use a separate context with timeout for URL extraction
	extractCtx, extractCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer extractCancel()

	streamURL, err := s.ExtractTrailerStreamURL(extractCtx, videoURL)
	if err != nil {
		return fmt.Errorf("failed to get stream URL: %v", err)
	}

	log.Printf("[metadata] proxying trailer from extracted URL: %s (range: %s)", videoURL, rangeHeader)

	// Create HTTP request to fetch the stream
	req, err := http.NewRequestWithContext(ctx, "GET", streamURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %v", err)
	}

	// Set headers that YouTube expects
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Connection", "keep-alive")

	// Forward Range header if present
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}

	// Use a client with longer timeout
	client := &http.Client{
		Timeout: 5 * time.Minute,
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to fetch stream: %v", err)
	}
	defer resp.Body.Close()

	// Check for valid response (200 OK or 206 Partial Content)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("stream returned status %d", resp.StatusCode)
	}

	// Set response headers
	if rw, ok := w.(http.ResponseWriter); ok {
		rw.Header().Set("Content-Type", "video/mp4")
		rw.Header().Set("Accept-Ranges", "bytes")

		// Forward content length
		if resp.ContentLength > 0 {
			rw.Header().Set("Content-Length", fmt.Sprintf("%d", resp.ContentLength))
		}

		// Forward Content-Range for partial responses
		if contentRange := resp.Header.Get("Content-Range"); contentRange != "" {
			rw.Header().Set("Content-Range", contentRange)
		}

		// Set the status code (206 for partial content, 200 otherwise)
		if resp.StatusCode == http.StatusPartialContent {
			rw.WriteHeader(http.StatusPartialContent)
		}
	}

	// Stream the content directly to the client
	_, err = io.Copy(w, resp.Body)
	if err != nil {
		// Don't log broken pipe errors (client disconnected)
		if !strings.Contains(err.Error(), "broken pipe") {
			log.Printf("[metadata] stream copy error: %v", err)
		}
		return err
	}

	return nil
}

// PrequeueTrailer starts downloading a YouTube trailer in the background
// Returns the prequeue ID that can be used to check status and serve the file
func (s *Service) PrequeueTrailer(videoURL string) (string, error) {
	if s.trailerPrequeue == nil {
		return "", fmt.Errorf("trailer prequeue manager not initialized")
	}
	id := s.trailerPrequeue.Prequeue(videoURL)
	return id, nil
}

// GetTrailerPrequeueStatus returns the status of a prequeued trailer
func (s *Service) GetTrailerPrequeueStatus(id string) (*TrailerPrequeueItem, error) {
	if s.trailerPrequeue == nil {
		return nil, fmt.Errorf("trailer prequeue manager not initialized")
	}
	item, ok := s.trailerPrequeue.GetStatus(id)
	if !ok {
		return nil, fmt.Errorf("trailer not found: %s", id)
	}
	return item, nil
}

// ServePrequeuedTrailer serves a downloaded trailer file with proper range request support
func (s *Service) ServePrequeuedTrailer(id string, w http.ResponseWriter, r *http.Request) error {
	if s.trailerPrequeue == nil {
		return fmt.Errorf("trailer prequeue manager not initialized")
	}
	return s.trailerPrequeue.ServeTrailer(id, w, r)
}

// topTenSource groups a fetched item list with its source weight.
type topTenSource struct {
	name   string
	items  []models.TrendingItem
	weight float64
}

type topTenDebugEntry struct {
	Name                string
	MediaType           string
	Year                int
	ListCount           int
	SourceNames         []string
	ProviderListCount   int
	BaseScore           float64
	YearMultiplier      float64
	DiversityMultiplier float64
	TodayMultiplier     float64
	FinalScore          float64
}

type TopTenDebugEntry struct {
	Name                string   `json:"name"`
	MediaType           string   `json:"mediaType"`
	Year                int      `json:"year"`
	ListCount           int      `json:"listCount"`
	SourceNames         []string `json:"sourceNames"`
	ProviderListCount   int      `json:"providerListCount"`
	BaseScore           float64  `json:"baseScore"`
	YearMultiplier      float64  `json:"yearMultiplier"`
	DiversityMultiplier float64  `json:"diversityMultiplier"`
	TodayMultiplier     float64  `json:"todayMultiplier"`
	FinalScore          float64  `json:"finalScore"`
}

// GetTopTen returns TMDB's daily trending chart. The mixed variant takes the
// first five eligible movies and shows and interleaves them in source order.
// customListURLs remains in the interface for compatibility with the retired
// multi-source implementation and is intentionally ignored by the daily chart.
func (s *Service) GetTopTen(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, error) {
	items, err := s.GetTopTenCandidates(ctx, mediaType, customListURLs)
	if err != nil {
		return nil, err
	}
	return selectDailyTopTen(items, mediaType), nil
}

// GetTopTenCandidates returns enough ordered daily-trending candidates for the
// HTTP handler to apply profile visibility rules before choosing the final ten.
func (s *Service) GetTopTenCandidates(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, error) {
	var cached []models.TrendingItem
	cacheID := topTenCacheKey(mediaType, customListURLs, s.client.language)
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		return cached, nil
	}

	items, _, err := s.refreshTopTenCache(ctx, mediaType, customListURLs)
	return items, err
}

func (s *Service) GetTopTenDebug(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, []TopTenDebugEntry, error) {
	items, err := s.GetTopTen(ctx, mediaType, customListURLs)
	return items, nil, err
}

func (s *Service) getDailyTopTenCandidates(ctx context.Context, mediaType string) ([]models.TrendingItem, error) {
	normalized := normalizeTopTenMediaType(mediaType)
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	if normalized == "movie" || normalized == "tv" {
		if normalized == "movie" {
			return s.releasedDailyTrendingMovies(ctx, 20)
		}
		return s.tmdb.trendingDaily(ctx, normalized)
	}

	type result struct {
		mediaType string
		items     []models.TrendingItem
		err       error
	}
	results := make(chan result, 2)
	for _, kind := range []string{"movie", "tv"} {
		kind := kind
		go func() {
			var items []models.TrendingItem
			var err error
			if kind == "movie" {
				items, err = s.releasedDailyTrendingMovies(ctx, 20)
			} else {
				items, err = s.tmdb.trendingDaily(ctx, kind)
			}
			results <- result{mediaType: kind, items: items, err: err}
		}()
	}

	var movies, shows []models.TrendingItem
	for range 2 {
		result := <-results
		if result.err != nil {
			return nil, result.err
		}
		if result.mediaType == "movie" {
			movies = result.items
		} else {
			shows = result.items
		}
	}
	return interleaveDailyTrending(movies, shows, 0), nil
}

func (s *Service) releasedDailyTrendingMovies(ctx context.Context, target int) ([]models.TrendingItem, error) {
	if target < 1 {
		target = 10
	}
	const maxPages = 3
	released := make([]models.TrendingItem, 0, target)
	seen := make(map[int64]struct{}, target)
	for page := 1; page <= maxPages && len(released) < target; page++ {
		items, err := s.tmdb.trendingDailyPage(ctx, "movie", page)
		if err != nil {
			if page == 1 {
				return nil, err
			}
			log.Printf("[topten] daily movie backfill page %d skipped: %v", page, err)
			break
		}
		items = s.filterReleasedDailyTrendingMovies(ctx, items)
		for _, item := range items {
			if _, ok := seen[item.Title.TMDBID]; ok {
				continue
			}
			seen[item.Title.TMDBID] = struct{}{}
			released = append(released, item)
		}
	}
	for i := range released {
		released[i].Rank = i + 1
	}
	return released, nil
}

func (s *Service) filterReleasedDailyTrendingMovies(ctx context.Context, items []models.TrendingItem) []models.TrendingItem {
	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	for i := range items {
		if items[i].Title.TMDBID <= 0 {
			continue
		}
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichMovieReleases(ctx, &items[index].Title, items[index].Title.TMDBID)
		}(i)
	}
	wg.Wait()

	released := make([]models.TrendingItem, 0, len(items))
	for _, item := range items {
		status := models.MovieReleaseStatus(item.Title)
		item.Title.Status = status
		if status == models.MovieReleaseStatusReleased {
			released = append(released, item)
		}
	}
	return released
}

func normalizeTopTenMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies":
		return "movie"
	case "tv", "series", "show", "shows":
		return "tv"
	default:
		return "all"
	}
}

func selectDailyTopTen(items []models.TrendingItem, mediaType string) []models.TrendingItem {
	if normalizeTopTenMediaType(mediaType) != "all" {
		limit := minInt(10, len(items))
		selected := append([]models.TrendingItem(nil), items[:limit]...)
		for i := range selected {
			selected[i].Rank = i + 1
		}
		return selected
	}

	movies := make([]models.TrendingItem, 0, 5)
	shows := make([]models.TrendingItem, 0, 5)
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item.Title.MediaType), "movie") {
			movies = append(movies, item)
		} else if isTopTenTVTitle(item.Title) {
			shows = append(shows, item)
		}
	}
	return interleaveDailyTrending(movies, shows, 5)
}

func interleaveDailyTrending(movies, shows []models.TrendingItem, perTypeLimit int) []models.TrendingItem {
	if perTypeLimit <= 0 {
		perTypeLimit = maxInt(len(movies), len(shows))
	}
	result := make([]models.TrendingItem, 0, minInt(perTypeLimit, len(movies))+minInt(perTypeLimit, len(shows)))
	for i := 0; i < perTypeLimit; i++ {
		if i < len(movies) {
			result = append(result, movies[i])
		}
		if i < len(shows) {
			result = append(result, shows[i])
		}
	}
	for i := range result {
		result[i].Rank = i + 1
	}
	return result
}

// aggregateTopTen scores and deduplicates items across all sources, returning
// the top `limit` items by cross-list frequency and weighted rank score.
func aggregateTopTen(sources []topTenSource, limit int) []models.TrendingItem {
	results, _ := aggregateTopTenWithDebug(sources, limit)
	return results
}
