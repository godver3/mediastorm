package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"novastream/models"
)

// calculateRoleImportance computes a score that reflects how important a role was
// for an actor, rather than just the title's global popularity.
// This helps rank lead roles in quality productions higher than cameos in popular shows.
func calculateRoleImportance(popularity, voteAverage float64, billingOrder, episodeCount, totalEpisodes int, isTV bool) float64 {
	if popularity <= 0 {
		popularity = 1.0
	}

	// Billing order weight: lower order = more prominent role
	// order 0 = 1.0, order 5 = 0.8, order 10 = 0.67, order 20 = 0.5
	billingWeight := 1.0 / (1.0 + float64(billingOrder)*0.05)

	// Quality weight based on vote average (0-10 scale)
	qualityWeight := 0.5 + (voteAverage / 20.0) // Range: 0.5 to 1.0

	if isTV {
		// For TV: use percentage of episodes appeared in
		var episodeWeight float64

		if totalEpisodes > 0 {
			// Calculate percentage of show appeared in
			percentage := float64(episodeCount) / float64(totalEpisodes)

			if percentage < 0.05 {
				// Guest appearance (<5% of show) - hard cap
				episodeWeight = 0.05
			} else {
				// Scale from 0.1 (5%) to 1.0 (50%+)
				// 5% = 0.1, 25% = 0.5, 50%+ = 1.0
				episodeWeight = math.Min(percentage*2.0, 1.0)
			}
		} else {
			// Fallback if we don't have total episodes: use absolute count
			if episodeCount <= 2 {
				episodeWeight = 0.05
			} else {
				episodeWeight = 0.1 + 0.9*math.Min(float64(episodeCount)/10.0, 1.0)
			}
		}

		return popularity * episodeWeight * billingWeight * qualityWeight
	}

	// For movies: billing order and quality matter most
	return popularity * billingWeight * qualityWeight
}

func (c *tmdbClient) fetchTrailers(ctx context.Context, mediaType string, tmdbID int64) ([]models.Trailer, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, apiMediaType, fmt.Sprintf("%d", tmdbID), "videos")
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	q.Set("api_key", c.apiKey)
	if lang := strings.TrimSpace(c.language); lang != "" {
		q.Set("language", normalizeLanguage(lang))
	}
	req.URL.RawQuery = q.Encode()

	resp, err := doRedacted(c.httpc, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("tmdb videos %s/%d failed: %s", apiMediaType, tmdbID, resp.Status)
	}

	var payload tmdbVideosResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}

	trailers := make([]models.Trailer, 0, len(payload.Results))
	for _, video := range payload.Results {
		url := strings.TrimSpace(video.Key)
		if url == "" {
			continue
		}
		site := strings.TrimSpace(video.Site)
		videoType := strings.TrimSpace(video.Type)
		trailer := models.Trailer{
			Name:        strings.TrimSpace(video.Name),
			Site:        site,
			Type:        videoType,
			Key:         strings.TrimSpace(video.Key),
			Official:    video.Official,
			PublishedAt: strings.TrimSpace(video.PublishedAt),
			Resolution:  video.Size,
			Language:    strings.TrimSpace(video.ISO6391),
			Country:     strings.TrimSpace(video.ISO31661),
			Source:      "tmdb",
		}

		switch strings.ToLower(site) {
		case "youtube":
			trailer.URL = fmt.Sprintf("https://www.youtube.com/watch?v=%s", trailer.Key)
			trailer.EmbedURL = fmt.Sprintf("https://www.youtube.com/embed/%s", trailer.Key)
			trailer.ThumbnailURL = fmt.Sprintf("https://img.youtube.com/vi/%s/hqdefault.jpg", trailer.Key)
		case "vimeo":
			trailer.URL = fmt.Sprintf("https://vimeo.com/%s", trailer.Key)
			trailer.EmbedURL = fmt.Sprintf("https://player.vimeo.com/video/%s", trailer.Key)
		default:
			trailer.URL = trailer.Key
		}

		if trailer.URL == "" {
			continue
		}

		trailers = append(trailers, trailer)
	}

	return trailers, nil
}

// fetchSeasonTrailers fetches trailers for a specific season of a TV show from TMDB
func (c *tmdbClient) fetchSeasonTrailers(ctx context.Context, tmdbID int64, seasonNumber int) ([]models.Trailer, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	// TMDB API: /tv/{series_id}/season/{season_number}/videos
	endpoint, err := url.JoinPath(tmdbBaseURL, "tv", fmt.Sprintf("%d", tmdbID), "season", fmt.Sprintf("%d", seasonNumber), "videos")
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	q.Set("api_key", c.apiKey)
	if lang := strings.TrimSpace(c.language); lang != "" {
		q.Set("language", normalizeLanguage(lang))
	}
	req.URL.RawQuery = q.Encode()

	resp, err := doRedacted(c.httpc, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("tmdb season videos tv/%d/season/%d failed: %s", tmdbID, seasonNumber, resp.Status)
	}

	var payload tmdbVideosResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}

	trailers := make([]models.Trailer, 0, len(payload.Results))
	for _, video := range payload.Results {
		url := strings.TrimSpace(video.Key)
		if url == "" {
			continue
		}
		site := strings.TrimSpace(video.Site)
		videoType := strings.TrimSpace(video.Type)
		trailer := models.Trailer{
			Name:         strings.TrimSpace(video.Name),
			Site:         site,
			Type:         videoType,
			Key:          strings.TrimSpace(video.Key),
			Official:     video.Official,
			PublishedAt:  strings.TrimSpace(video.PublishedAt),
			Resolution:   video.Size,
			Language:     strings.TrimSpace(video.ISO6391),
			Country:      strings.TrimSpace(video.ISO31661),
			Source:       "tmdb",
			SeasonNumber: seasonNumber,
		}

		switch strings.ToLower(site) {
		case "youtube":
			trailer.URL = fmt.Sprintf("https://www.youtube.com/watch?v=%s", trailer.Key)
			trailer.EmbedURL = fmt.Sprintf("https://www.youtube.com/embed/%s", trailer.Key)
			trailer.ThumbnailURL = fmt.Sprintf("https://img.youtube.com/vi/%s/hqdefault.jpg", trailer.Key)
		case "vimeo":
			trailer.URL = fmt.Sprintf("https://vimeo.com/%s", trailer.Key)
			trailer.EmbedURL = fmt.Sprintf("https://player.vimeo.com/video/%s", trailer.Key)
		default:
			trailer.URL = trailer.Key
		}

		if trailer.URL == "" {
			continue
		}

		trailers = append(trailers, trailer)
	}

	return trailers, nil
}

// fetchExternalID retrieves the IMDB ID for a TMDB movie or TV show
// movieDetails fetches movie details from TMDB including poster and backdrop.
// Results are cached in-memory with singleflight deduplication — concurrent calls
// for the same TMDB ID share one HTTP request.
func (c *tmdbClient) movieDetails(ctx context.Context, tmdbID int64) (*models.Title, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	// Persistent file cache — survives restarts and is scoped per language,
	// unlike the in-memory singleflight map below.
	var cacheID string
	if c.cache != nil {
		cacheID = cacheKey("tmdb", "movie", "details", "v2", c.language, fmt.Sprintf("%d", tmdbID))
		var cached models.Title
		if ok, _ := c.cache.get(cacheID, &cached); ok && cached.TMDBID > 0 {
			return &cached, nil
		}
	}

	// Singleflight: dedupe concurrent fetches for the same id. The entry is
	// removed once the fetch completes so the map only ever holds in-flight
	// requests (bounded), not a process-lifetime cache.
	entry := &movieDetailsCacheEntry{done: make(chan struct{})}
	if existing, loaded := c.movieCache.LoadOrStore(tmdbID, entry); loaded {
		e := existing.(*movieDetailsCacheEntry)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.done:
		}
		return e.result, e.err
	}
	// We won the race — fetch and populate
	result, err := c.movieDetailsFetch(ctx, tmdbID)
	if err == nil && result != nil && cacheID != "" {
		_ = c.cache.set(cacheID, result)
	}
	entry.result = result
	entry.err = err
	close(entry.done)
	c.movieCache.Delete(tmdbID)
	return result, err
}

func (c *tmdbClient) movieDetailsFetch(ctx context.Context, tmdbID int64) (*models.Title, error) {

	endpoint, err := url.JoinPath(tmdbBaseURL, "movie", fmt.Sprintf("%d", tmdbID))
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	q.Set("api_key", c.apiKey)
	if lang := strings.TrimSpace(c.language); lang != "" {
		q.Set("language", normalizeLanguage(lang))
	} else {
		q.Set("language", "en-US")
	}
	// Alternative titles are needed by release-name filtering. Appending them
	// to the existing details request avoids a second TMDB request per movie.
	q.Set("append_to_response", "alternative_titles,release_dates")
	req.URL.RawQuery = q.Encode()

	var movie struct {
		ReleaseDates        *tmdbReleaseDatesResponse `json:"release_dates"`
		ID                  int64                     `json:"id"`
		Title               string                    `json:"title"`
		OriginalTitle       string                    `json:"original_title"`
		OriginalLanguage    string                    `json:"original_language"`
		Overview            string                    `json:"overview"`
		PosterPath          string                    `json:"poster_path"`
		BackdropPath        string                    `json:"backdrop_path"`
		ReleaseDate         string                    `json:"release_date"`
		IMDBId              string                    `json:"imdb_id"`
		Runtime             int                       `json:"runtime"`
		ProductionCountries []struct {
			Code string `json:"iso_3166_1"`
		} `json:"production_countries"`
		Genres []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"genres"`
		BelongsToCollection *struct {
			ID           int64  `json:"id"`
			Name         string `json:"name"`
			PosterPath   string `json:"poster_path"`
			BackdropPath string `json:"backdrop_path"`
		} `json:"belongs_to_collection"`
		AlternativeTitles struct {
			Titles []struct {
				Title string `json:"title"`
			} `json:"titles"`
		} `json:"alternative_titles"`
	}
	if err := c.doGET(ctx, req.URL.String(), &movie); err != nil {
		return nil, err
	}

	if movie.ReleaseDates != nil && c.cache != nil {
		release := parseTMDBMovieReleases(*movie.ReleaseDates)
		_ = c.cache.set(cacheKey("tmdb", "movie", "releases", "v3", strconv.FormatInt(tmdbID, 10)), cachedReleasesWithCert{Releases: release.Releases, Certification: release.Certification})
	}

	title := &models.Title{
		ID:             fmt.Sprintf("tmdb:movie:%d", movie.ID),
		Name:           movie.Title,
		Overview:       movie.Overview,
		MediaType:      "movie",
		TMDBID:         movie.ID,
		IMDBID:         movie.IMDBId,
		RuntimeMinutes: movie.Runtime,
	}
	if originalTitle := strings.TrimSpace(movie.OriginalTitle); originalTitle != "" && !strings.EqualFold(originalTitle, movie.Title) {
		title.OriginalName = originalTitle
	}
	seenTitles := map[string]struct{}{
		strings.ToLower(strings.TrimSpace(title.Name)): {},
	}
	if original := strings.TrimSpace(title.OriginalName); original != "" {
		seenTitles[strings.ToLower(original)] = struct{}{}
	}
	for _, alternate := range movie.AlternativeTitles.Titles {
		value := strings.TrimSpace(alternate.Title)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if _, exists := seenTitles[key]; exists {
			continue
		}
		seenTitles[key] = struct{}{}
		title.AlternateTitles = append(title.AlternateTitles, value)
	}
	if originalLanguage := strings.TrimSpace(movie.OriginalLanguage); originalLanguage != "" {
		title.Language = originalLanguage
		title.OriginalLanguage = originalLanguage
	}
	if len(movie.ProductionCountries) > 0 {
		title.CountryCode = strings.TrimSpace(movie.ProductionCountries[0].Code)
	}

	if year := parseTMDBYear(movie.ReleaseDate, ""); year != 0 {
		title.Year = year
	}
	title.Status = models.MovieReleaseStatusFromReleaseDate(movie.ReleaseDate)
	title.ReleaseDate = models.NormalizeReleaseDate(movie.ReleaseDate)
	if poster := buildTMDBImage(movie.PosterPath, tmdbPosterSize, "poster"); poster != nil {
		title.Poster = poster
	}
	if backdrop := buildTMDBImage(movie.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
		title.Backdrop = backdrop
	}
	if movie.BelongsToCollection != nil {
		title.Collection = &models.Collection{
			ID:   movie.BelongsToCollection.ID,
			Name: movie.BelongsToCollection.Name,
		}
		if poster := buildTMDBImage(movie.BelongsToCollection.PosterPath, tmdbPosterSize, "poster"); poster != nil {
			title.Collection.Poster = poster
		}
		if backdrop := buildTMDBImage(movie.BelongsToCollection.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
			title.Collection.Backdrop = backdrop
		}
	}

	// Extract genre names
	for _, g := range movie.Genres {
		if g.Name != "" {
			title.Genres = append(title.Genres, g.Name)
		}
	}

	return title, nil
}
