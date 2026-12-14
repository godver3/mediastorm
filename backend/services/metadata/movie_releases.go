package metadata

import (
	"context"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

func (s *Service) maybeHydrateMovieArtworkFromTMDB(ctx context.Context, title *models.Title, req models.MovieDetailsQuery) bool {
	if title == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}

	tmdbID := req.TMDBID
	if tmdbID <= 0 {
		tmdbID = title.TMDBID
	}
	if tmdbID <= 0 {
		return false
	}

	metadataTracef("[metadata] fetching movie images from TMDB as fallback tmdbId=%d", tmdbID)

	tmdbMovie, err := s.tmdb.movieDetails(ctx, tmdbID)
	if err != nil || tmdbMovie == nil {
		log.Printf("[metadata] TMDB fallback failed for movie tmdbId=%d err=%v", tmdbID, err)
		return false
	}

	updated := false
	if title.Poster == nil && tmdbMovie.Poster != nil {
		title.Poster = tmdbMovie.Poster
		metadataTracef("[metadata] using TMDB poster for movie tmdbId=%d", tmdbID)
		updated = true
	}
	if title.Backdrop == nil && tmdbMovie.Backdrop != nil {
		title.Backdrop = tmdbMovie.Backdrop
		metadataTracef("[metadata] using TMDB backdrop for movie tmdbId=%d", tmdbID)
		updated = true
	}
	if title.IMDBID == "" && tmdbMovie.IMDBID != "" {
		title.IMDBID = tmdbMovie.IMDBID
		metadataTracef("[metadata] using TMDB IMDB ID for movie tmdbId=%d imdbId=%s", tmdbID, tmdbMovie.IMDBID)
		updated = true
	}
	if title.Name == "" && tmdbMovie.Name != "" {
		title.Name = tmdbMovie.Name
		updated = true
	}
	if title.OriginalName == "" && tmdbMovie.OriginalName != "" {
		title.OriginalName = tmdbMovie.OriginalName
		updated = true
	}
	if title.Year == 0 && tmdbMovie.Year > 0 {
		title.Year = tmdbMovie.Year
		updated = true
	}
	if title.RuntimeMinutes == 0 && tmdbMovie.RuntimeMinutes > 0 {
		title.RuntimeMinutes = tmdbMovie.RuntimeMinutes
		metadataTracef("[metadata] using TMDB runtime for movie tmdbId=%d runtime=%d", tmdbID, tmdbMovie.RuntimeMinutes)
		updated = true
	}
	if title.Collection == nil && tmdbMovie.Collection != nil {
		title.Collection = tmdbMovie.Collection
		metadataTracef("[metadata] using TMDB collection for movie tmdbId=%d collection=%q collectionId=%d", tmdbID, tmdbMovie.Collection.Name, tmdbMovie.Collection.ID)
		updated = true
	}
	if len(title.Genres) == 0 && len(tmdbMovie.Genres) > 0 {
		title.Genres = tmdbMovie.Genres
		metadataTracef("[metadata] using TMDB genres for movie tmdbId=%d genres=%v", tmdbID, tmdbMovie.Genres)
		updated = true
	}

	return updated
}

// maybeHydrateOverviewFromTMDB fills in the overview from TMDB when the TVDB
// translation didn't provide one in the user's language. The TMDB movieDetails
// result is cached, so repeated calls for the same ID are essentially free.
func (s *Service) maybeHydrateOverviewFromTMDB(ctx context.Context, title *models.Title, tmdbID int64) {
	if title == nil || s.tmdb == nil || !s.tmdb.isConfigured() || tmdbID <= 0 {
		return
	}
	tmdbMovie, err := s.tmdb.movieDetails(ctx, tmdbID)
	if err != nil || tmdbMovie == nil {
		return
	}
	tmdbOverview := strings.TrimSpace(tmdbMovie.Overview)
	if tmdbOverview != "" && tmdbOverview != strings.TrimSpace(title.Overview) {
		title.Overview = tmdbOverview
		metadataTracef("[metadata] hydrated overview from TMDB for tmdbId=%d", tmdbID)
	}
}

// cachedReleasesWithCert is the cached structure for movie releases including certification
type cachedReleasesWithCert struct {
	Releases      []models.Release `json:"releases"`
	Certification string           `json:"certification"`
}

func (s *Service) enrichMovieReleases(ctx context.Context, title *models.Title, tmdbID int64) bool {
	if title == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}

	// Use v2 cache key to include certification
	cacheID := cacheKey("tmdb", "movie", "releases", "v3", strconv.FormatInt(tmdbID, 10))
	var cached cachedReleasesWithCert
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		// Negative cache hit: TMDB had no release data for this movie; don't retry.
		if len(cached.Releases) == 0 {
			if strings.EqualFold(title.MediaType, "movie") && strings.TrimSpace(title.Status) == "" {
				title.Status = models.MovieReleaseStatusUnknown
			}
			return false
		}
		title.Releases = append([]models.Release(nil), cached.Releases...)
		title.Certification = cached.Certification
		s.ensureMovieReleasePointers(title)
		return true
	}

	result, err := s.fetchMovieReleasesWithCert(ctx, tmdbID)
	if err != nil || len(result.Releases) == 0 {
		if err != nil {
			log.Printf("[metadata] WARN: tmdb release dates fetch failed tmdbId=%d err=%v", tmdbID, err)
		} else {
			// No release data on TMDB; negatively cache so we don't retry on every enrichment cycle.
			_ = s.cache.set(cacheID, cachedReleasesWithCert{})
		}
		if strings.EqualFold(title.MediaType, "movie") && strings.TrimSpace(title.Status) == "" {
			title.Status = models.MovieReleaseStatusUnknown
		}
		return false
	}

	title.Releases = append([]models.Release(nil), result.Releases...)
	title.Certification = result.Certification
	s.ensureMovieReleasePointers(title)
	_ = s.cache.set(cacheID, cachedReleasesWithCert{
		Releases:      title.Releases,
		Certification: title.Certification,
	})

	return true
}

// fetchMovieReleasesWithCert reads release dates through the cached, deduped
// movie details request, which appends release_dates and stores them under the
// releases cache key. Only a details cache hit (which does not refresh the
// releases entry) falls back to the standalone release_dates endpoint.
func (s *Service) fetchMovieReleasesWithCert(ctx context.Context, tmdbID int64) (*movieReleaseDatesResult, error) {
	if s.tmdb.cache != nil {
		cacheID := cacheKey("tmdb", "movie", "releases", "v3", strconv.FormatInt(tmdbID, 10))
		if _, err := s.tmdb.movieDetails(ctx, tmdbID); err == nil {
			var cached cachedReleasesWithCert
			if ok, _ := s.tmdb.cache.get(cacheID, &cached); ok {
				return &movieReleaseDatesResult{Releases: cached.Releases, Certification: cached.Certification}, nil
			}
		} else if ctx.Err() != nil || isTMDBNotFound(err) {
			return nil, err
		}
	}
	return s.tmdb.movieReleaseDatesWithCert(ctx, tmdbID)
}

// enrichTVContentRating fetches and sets the TV content rating for a series
func (s *Service) enrichTVContentRating(ctx context.Context, title *models.Title, tmdbID int64) bool {
	if title == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	if title.Certification != "" {
		return false // Already has a rating
	}

	cacheID := cacheKey("tmdb", "tv", "content_rating", "v1", strconv.FormatInt(tmdbID, 10))
	var cached string
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		title.Certification = cached
		return cached != ""
	}

	// The cached series details request appends content_ratings.
	var rating string
	if details, err := s.tmdb.seriesDetails(ctx, tmdbID); err == nil && details != nil {
		rating = details.Certification
	} else {
		log.Printf("[metadata] WARN: tmdb tv content rating fetch failed tmdbId=%d err=%v", tmdbID, err)
		return false
	}

	title.Certification = rating
	_ = s.cache.set(cacheID, rating)

	return rating != ""
}

// enrichTitleCertification populates a single title's certification (content
// rating) when it is missing, resolving the TMDB ID from an IMDB ID if needed.
func (s *Service) enrichTitleCertification(ctx context.Context, title *models.Title) {
	if title == nil || title.Certification != "" {
		return
	}

	mediaType := strings.ToLower(title.MediaType)
	tmdbID := title.TMDBID

	if mediaType == "movie" {
		if tmdbID <= 0 && title.IMDBID != "" {
			tmdbID = s.getTMDBIDForIMDB(ctx, title.IMDBID)
		}
		if tmdbID > 0 {
			s.enrichMovieReleases(ctx, title, tmdbID)
		}
	} else {
		if tmdbID <= 0 && title.IMDBID != "" {
			tmdbID = s.getTMDBIDForIMDBTV(ctx, title.IMDBID)
		}
		if tmdbID > 0 {
			s.enrichTVContentRating(ctx, title, tmdbID)
		}
	}
}

// EnrichSearchCertifications adds certification (content rating) data to search results.
// It resolves TMDB IDs and fetches certifications concurrently using existing enrichment functions.
func (s *Service) EnrichSearchCertifications(ctx context.Context, results []models.SearchResult) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range results {
		if results[i].Title.Certification != "" {
			continue // Already has a rating
		}

		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichTitleCertification(ctx, &results[idx].Title)
		}(i)
	}
	wg.Wait()
}

// EnrichTrendingCertifications adds certification data to a slice of trending
// items, fetching missing ratings concurrently. Used by kids-profile filtering
// so list/shelf endpoints can be filtered by content rating.
func (s *Service) EnrichTrendingCertifications(ctx context.Context, items []models.TrendingItem) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range items {
		if items[i].Title.Certification != "" {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichTitleCertification(ctx, &items[idx].Title)
		}(i)
	}
	wg.Wait()
}

// EnrichTitleCertifications adds certification data to a slice of titles,
// fetching missing ratings concurrently. Used by kids-profile filtering.
func (s *Service) EnrichTitleCertifications(ctx context.Context, titles []models.Title) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range titles {
		if titles[i].Certification != "" {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichTitleCertification(ctx, &titles[idx])
		}(i)
	}
	wg.Wait()
}

func (s *Service) ensureMovieReleasePointers(title *models.Title) {
	if title == nil {
		return
	}

	if len(title.Releases) == 0 {
		title.Theatrical = nil
		title.HomeRelease = nil
		if strings.EqualFold(title.MediaType, "movie") && strings.TrimSpace(title.Status) == "" {
			title.Status = models.MovieReleaseStatusUnknown
		}
		return
	}

	var (
		bestTheatricalIdx = -1
		bestTheatricalTS  time.Time
		bestTheatricalPri = math.MaxInt32

		bestHomeIdx = -1
		bestHomeTS  time.Time
		bestHomePri = math.MaxInt32
	)
	now := time.Now()

	for i := range title.Releases {
		release := &title.Releases[i]
		release.Primary = false
		releaseType := strings.ToLower(strings.TrimSpace(release.Type))
		ts, ok := parseReleaseTime(release.Date)
		if !ok {
			continue
		}

		switch releaseType {
		case "theatrical", "theatricallimited", "premiere":
			priority := theatricalReleasePriority(releaseType)
			if priority < bestTheatricalPri || (priority == bestTheatricalPri && (bestTheatricalIdx == -1 || ts.Before(bestTheatricalTS))) {
				bestTheatricalIdx = i
				bestTheatricalTS = ts
				bestTheatricalPri = priority
			}
		case "digital", "physical", "tv":
			priority := homeReleasePriority(releaseType)
			candidateReleased := !ts.After(now)
			bestReleased := bestHomeIdx >= 0 && !bestHomeTS.After(now)
			if bestHomeIdx == -1 ||
				(candidateReleased && !bestReleased) ||
				(candidateReleased == bestReleased && (priority < bestHomePri ||
					(priority == bestHomePri && ts.Before(bestHomeTS)))) {
				bestHomeIdx = i
				bestHomeTS = ts
				bestHomePri = priority
			}
		}
	}

	title.Theatrical = nil
	title.HomeRelease = nil

	if bestTheatricalIdx >= 0 {
		title.Releases[bestTheatricalIdx].Primary = true
		title.Theatrical = &title.Releases[bestTheatricalIdx]
	}
	if bestHomeIdx >= 0 {
		title.Releases[bestHomeIdx].Primary = true
		title.HomeRelease = &title.Releases[bestHomeIdx]
	}
	if strings.EqualFold(title.MediaType, "movie") {
		title.Status = models.MovieReleaseStatus(*title)
	}
}

func parseReleaseTime(value string) (time.Time, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return ts, true
	}
	if len(trimmed) >= 10 {
		if ts, err := time.Parse("2006-01-02", trimmed[:10]); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

func theatricalReleasePriority(t string) int {
	switch t {
	case "theatrical":
		return 0
	case "theatricallimited":
		return 1
	case "premiere":
		return 2
	default:
		return 3
	}
}

func homeReleasePriority(t string) int {
	switch t {
	case "digital":
		return 0
	case "physical":
		return 1
	case "tv":
		return 2
	default:
		return 3
	}
}
