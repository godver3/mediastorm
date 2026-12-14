package metadata

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"

	"novastream/models"
)

// isImageDark fetches a small thumbnail of the logo and checks if the non-transparent
// pixels are predominantly dark (average luminance < 50/255). Used to detect black
// logos on transparent backgrounds that need tinting on dark UI.
//
// Only returns true for logos that are actually cutouts on a transparent background.
// Logos with solid/opaque backgrounds (>70% opaque pixels) are left untinted even if
// dark, since they have built-in contrast (e.g. white text on a dark banner).
func (c *tmdbClient) isImageDark(ctx context.Context, imageURL string) bool {
	// Use w92 thumbnail for analysis — tiny and fast to download
	analysisURL := strings.Replace(imageURL, "/w500/", "/w92/", 1)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, analysisURL, nil)
	if err != nil {
		log.Printf("[metadata] logo brightness: failed to create request: %v", err)
		return false
	}

	resp, err := doRedacted(c.httpc, req)
	if err != nil {
		log.Printf("[metadata] logo brightness: fetch failed: %v", err)
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("[metadata] logo brightness: fetch returned %d", resp.StatusCode)
		return false
	}

	img, _, err := image.Decode(resp.Body)
	if err != nil {
		log.Printf("[metadata] logo brightness: decode failed: %v", err)
		return false
	}

	bounds := img.Bounds()
	totalPixels := (bounds.Max.X - bounds.Min.X) * (bounds.Max.Y - bounds.Min.Y)
	var totalLuminance float64
	var opaquePixels int

	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			// Skip transparent pixels (alpha < 128 in 8-bit = 32768 in 16-bit)
			if a < 32768 {
				continue
			}
			// Convert from 16-bit [0,65535] to 8-bit [0,255] for luminance calc
			r8 := float64(r) / 257.0
			g8 := float64(g) / 257.0
			b8 := float64(b) / 257.0
			// Handle pre-multiplied alpha: un-premultiply
			if a < 65535 {
				alpha := float64(a) / 65535.0
				r8 /= alpha
				g8 /= alpha
				b8 /= alpha
			}
			totalLuminance += 0.299*r8 + 0.587*g8 + 0.114*b8
			opaquePixels++
		}
	}

	if opaquePixels == 0 {
		log.Printf("[metadata] logo brightness: no opaque pixels")
		return false
	}

	avgLuminance := totalLuminance / float64(opaquePixels)
	isDark := avgLuminance < 50

	// If the image is mostly opaque (>70%), it has a solid background with built-in
	// contrast (e.g. Jury Duty: white text on dark banner). Tinting these destroys
	// the logo, so skip the dark flag.
	opaqueRatio := float64(opaquePixels) / float64(totalPixels)
	if isDark && opaqueRatio > 0.70 {
		log.Printf("[metadata] logo brightness: avg=%.1f opaque=%d (%.0f%%) — solid background, skipping dark flag url=%s", avgLuminance, opaquePixels, opaqueRatio*100, analysisURL)
		return false
	}

	log.Printf("[metadata] logo brightness: avg=%.1f opaque=%d (%.0f%%) dark=%v url=%s", avgLuminance, opaquePixels, opaqueRatio*100, isDark, analysisURL)
	return isDark
}

// fetchSeriesGenres retrieves genres for a TV series from TMDB
func (c *tmdbClient) fetchSeriesGenres(ctx context.Context, tmdbID int64) ([]string, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, "tv", fmt.Sprintf("%d", tmdbID))
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey

	var payload struct {
		Genres []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"genres"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb tv/%d failed: %w", tmdbID, err)
	}

	var genres []string
	for _, g := range payload.Genres {
		if g.Name != "" {
			genres = append(genres, g.Name)
		}
	}
	return genres, nil
}

// seriesDetails mirrors movieDetails: a per-language persistent file cache plus
// in-flight deduplication. The details request appends content_ratings, so
// certification lookups are served from the same entry.
func (c *tmdbClient) seriesDetails(ctx context.Context, tmdbID int64) (*models.Title, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	if tmdbID <= 0 {
		return nil, errors.New("tmdb id required")
	}

	var cacheID string
	if c.cache != nil {
		cacheID = cacheKey("tmdb", "tv", "details", "v1", c.language, fmt.Sprintf("%d", tmdbID))
		var cached models.Title
		if ok, _ := c.cache.get(cacheID, &cached); ok && cached.TMDBID > 0 {
			// Release status is derived from the premiere date; recompute it
			// so a cached entry does not stay "unreleased" past that date.
			if cached.ReleaseDate != "" {
				cached.Status = models.SeriesReleaseStatusFromDate(cached.ReleaseDate)
			}
			return &cached, nil
		}
	}

	entry := &movieDetailsCacheEntry{done: make(chan struct{})}
	if existing, loaded := c.seriesCache.LoadOrStore(tmdbID, entry); loaded {
		e := existing.(*movieDetailsCacheEntry)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.done:
		}
		if e.result == nil {
			return nil, e.err
		}
		// Callers adjust the returned title; hand each waiter its own copy.
		copied := *e.result
		return &copied, e.err
	}
	result, err := c.seriesDetailsFetch(ctx, tmdbID)
	if err == nil && result != nil && cacheID != "" {
		_ = c.cache.set(cacheID, result)
	}
	entry.result = result
	entry.err = err
	close(entry.done)
	c.seriesCache.Delete(tmdbID)
	return result, err
}

func (c *tmdbClient) seriesDetailsFetch(ctx context.Context, tmdbID int64) (*models.Title, error) {
	endpoint, err := url.JoinPath(tmdbBaseURL, "tv", fmt.Sprintf("%d", tmdbID))
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey + "&append_to_response=external_ids,alternative_titles,content_ratings"
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint += "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		ContentRatings struct {
			Results []struct {
				Country string `json:"iso_3166_1"`
				Rating  string `json:"rating"`
			} `json:"results"`
		} `json:"content_ratings"`
		ID               int64    `json:"id"`
		Name             string   `json:"name"`
		OriginalName     string   `json:"original_name"`
		Overview         string   `json:"overview"`
		OriginalLanguage string   `json:"original_language"`
		FirstAirDate     string   `json:"first_air_date"`
		PosterPath       string   `json:"poster_path"`
		BackdropPath     string   `json:"backdrop_path"`
		Status           string   `json:"status"`
		Popularity       float64  `json:"popularity"`
		VoteAverage      float64  `json:"vote_average"`
		OriginCountry    []string `json:"origin_country"`
		Genres           []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"genres"`
		Networks []struct {
			Name string `json:"name"`
		} `json:"networks"`
		ExternalIDs       tmdbExternalIDsResponse `json:"external_ids"`
		AlternativeTitles struct {
			Results []struct {
				Title string `json:"title"`
			} `json:"results"`
		} `json:"alternative_titles"`
	}

	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb tv/%d failed: %w", tmdbID, err)
	}

	title := &models.Title{
		ID:               fmt.Sprintf("tmdb:tv:%d", tmdbID),
		Name:             strings.TrimSpace(payload.Name),
		OriginalName:     strings.TrimSpace(payload.OriginalName),
		Overview:         strings.TrimSpace(payload.Overview),
		Language:         strings.TrimSpace(payload.OriginalLanguage),
		OriginalLanguage: strings.TrimSpace(payload.OriginalLanguage),
		MediaType:        "series",
		TMDBID:           tmdbID,
		IMDBID:           strings.TrimSpace(payload.ExternalIDs.IMDBID),
		TVDBID:           payload.ExternalIDs.TVDBID,
		Status:           models.SeriesReleaseStatusFromDate(payload.FirstAirDate),
		ReleaseDate:      models.NormalizeReleaseDate(payload.FirstAirDate),
		LifecycleStatus:  strings.TrimSpace(payload.Status),
		Popularity:       scoreFallback(payload.Popularity, payload.VoteAverage),
	}
	for _, rating := range payload.ContentRatings.Results {
		if rating.Country == "US" {
			title.Certification = strings.TrimSpace(rating.Rating)
			break
		}
	}
	if title.Name == "" {
		title.Name = title.OriginalName
	}
	if year := parseTMDBYear("", payload.FirstAirDate); year != 0 {
		title.Year = year
	}
	if poster := buildTMDBImage(payload.PosterPath, tmdbPosterSize, "poster"); poster != nil {
		title.Poster = poster
	}
	if backdrop := buildTMDBImage(payload.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
		title.Backdrop = backdrop
	}
	for _, genre := range payload.Genres {
		if name := strings.TrimSpace(genre.Name); name != "" {
			title.Genres = append(title.Genres, name)
		}
	}
	if len(payload.Networks) > 0 {
		title.Network = strings.TrimSpace(payload.Networks[0].Name)
	}
	if len(payload.OriginCountry) > 0 {
		title.CountryCode = strings.TrimSpace(payload.OriginCountry[0])
	}
	seenAliases := make(map[string]struct{})
	for _, alternate := range payload.AlternativeTitles.Results {
		name := strings.TrimSpace(alternate.Title)
		key := strings.ToLower(name)
		if name == "" || strings.EqualFold(name, title.Name) || strings.EqualFold(name, title.OriginalName) {
			continue
		}
		if _, exists := seenAliases[key]; exists {
			continue
		}
		seenAliases[key] = struct{}{}
		title.AlternateTitles = append(title.AlternateTitles, name)
	}
	return title, nil
}

func (c *tmdbClient) seriesDetailsWithSeasons(ctx context.Context, tmdbID int64) (*models.SeriesDetails, error) {
	// The series record and its season list are separate requests; fetch both
	// together, then every season concurrently (long-running shows have dozens).
	var (
		title        *models.Title
		titleErr     error
		summaries    []tmdbSeasonSummary
		summariesErr error
		headWG       sync.WaitGroup
	)
	headWG.Add(2)
	go func() {
		defer headWG.Done()
		title, titleErr = c.seriesDetails(ctx, tmdbID)
	}()
	go func() {
		defer headWG.Done()
		summaries, summariesErr = c.seriesSeasonSummaries(ctx, tmdbID)
	}()
	headWG.Wait()
	if titleErr != nil {
		return nil, titleErr
	}
	if title == nil {
		return nil, errors.New("tmdb returned nil series")
	}
	if summariesErr != nil {
		return nil, summariesErr
	}

	seasonSlots := make([]models.SeriesSeason, len(summaries))
	fetched := make([]bool, len(summaries))
	var seasonWG sync.WaitGroup
	sem := make(chan struct{}, tmdbSeasonFetchConcurrency)
	for i, summary := range summaries {
		if summary.Number < 0 {
			continue
		}
		fetched[i] = true
		seasonWG.Add(1)
		go func(i int, summary tmdbSeasonSummary) {
			defer seasonWG.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			season, err := c.seriesSeasonDetails(ctx, tmdbID, summary)
			if err != nil {
				log.Printf("[tmdb] season details failed tv/%d season/%d: %v", tmdbID, summary.Number, err)
				season = summary.toModel(tmdbID)
			}
			seasonSlots[i] = season
		}(i, summary)
	}
	seasonWG.Wait()

	seasons := make([]models.SeriesSeason, 0, len(summaries))
	for i := range summaries {
		if fetched[i] {
			seasons = append(seasons, seasonSlots[i])
		}
	}

	sort.Slice(seasons, func(i, j int) bool {
		return seasons[i].Number < seasons[j].Number
	})

	title.Status = models.SeriesReleaseStatusFromSeasons(seasons)
	if premiere := models.SeriesPremiereDate(seasons); premiere != "" {
		title.ReleaseDate = premiere
	}
	return &models.SeriesDetails{
		Title:               *title,
		Seasons:             seasons,
		EpisodeTMDBEnriched: true,
	}, nil
}

type tmdbSeasonSummary struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Overview     string `json:"overview"`
	Number       int    `json:"season_number"`
	EpisodeCount int    `json:"episode_count"`
	AirDate      string `json:"air_date"`
	PosterPath   string `json:"poster_path"`
}

func (s tmdbSeasonSummary) toModel(tmdbID int64) models.SeriesSeason {
	season := models.SeriesSeason{
		ID:           fmt.Sprintf("tmdb:tv:%d:season:%d", tmdbID, s.Number),
		Name:         strings.TrimSpace(s.Name),
		Number:       s.Number,
		Overview:     strings.TrimSpace(s.Overview),
		EpisodeCount: s.EpisodeCount,
		Episodes:     []models.SeriesEpisode{},
	}
	if season.Name == "" {
		if s.Number == 0 {
			season.Name = "Specials"
		} else {
			season.Name = fmt.Sprintf("Season %d", s.Number)
		}
	}
	if poster := buildTMDBImage(s.PosterPath, tmdbPosterSize, "poster"); poster != nil {
		season.Image = poster
	}
	return season
}
