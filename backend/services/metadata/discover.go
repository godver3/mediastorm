package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

// Similar fetches similar movies or TV shows from TMDB.
// Results are cached to avoid repeated API calls.
func (s *Service) Similar(ctx context.Context, mediaType string, tmdbID int64) ([]models.Title, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}

	if tmdbID <= 0 {
		return nil, fmt.Errorf("tmdb id required")
	}

	// Normalize media type
	normalizedType := strings.ToLower(strings.TrimSpace(mediaType))
	if normalizedType != "movie" {
		normalizedType = "series"
	}

	// Check cache first (v4 = metadata-language-aware discover engine)
	cacheID := cacheKey("discover", "similar", "v4", normalizedType, fmt.Sprintf("%d", tmdbID), strings.TrimSpace(s.client.language))
	var cached []models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		log.Printf("[metadata] similar cache hit type=%s tmdbId=%d count=%d", normalizedType, tmdbID, len(cached))
		return cached, nil
	}

	// Fetch the title's genres, keywords, original language, and year
	seed, err := s.tmdb.fetchTitleSeedInfo(ctx, normalizedType, tmdbID)
	if err != nil {
		log.Printf("[metadata] similar: failed to fetch seed info type=%s tmdbId=%d: %v", normalizedType, tmdbID, err)
	}

	// Build era window: ±10 years from the seed's air date
	var yearFrom, yearTo int
	if seed.Year > 0 {
		yearFrom = seed.Year - 10
		yearTo = seed.Year + 10
	}

	var titles []models.Title

	metadataOriginalLanguage := tmdbOriginalLanguageFilter(s.tmdb.language)

	// Pass 1: genres + keywords + era + metadata language (tightest match)
	if len(seed.GenreIDs) > 0 {
		opts := discoverSimilarOpts{
			KeywordIDs:       seed.KeywordIDs,
			OriginalLanguage: metadataOriginalLanguage,
			YearFrom:         yearFrom,
			YearTo:           yearTo,
		}
		titles, err = s.tmdb.discoverSimilar(ctx, normalizedType, seed.GenreIDs, tmdbID, opts)
		if err != nil {
			log.Printf("[metadata] similar discover pass1 failed type=%s tmdbId=%d: %v", normalizedType, tmdbID, err)
		}

		// Pass 2: drop keywords if too restrictive
		if len(titles) < 5 && len(seed.KeywordIDs) > 0 {
			log.Printf("[metadata] similar pass1 too few (%d), retrying without keywords", len(titles))
			opts.KeywordIDs = nil
			pass2, err2 := s.tmdb.discoverSimilar(ctx, normalizedType, seed.GenreIDs, tmdbID, opts)
			if err2 == nil && len(pass2) > len(titles) {
				titles = pass2
			}
		}

		// Pass 3: drop era constraint if still too few
		if len(titles) < 5 {
			log.Printf("[metadata] similar pass2 too few (%d), retrying without era filter", len(titles))
			opts.YearFrom = 0
			opts.YearTo = 0
			pass3, err3 := s.tmdb.discoverSimilar(ctx, normalizedType, seed.GenreIDs, tmdbID, opts)
			if err3 == nil && len(pass3) > len(titles) {
				titles = pass3
			}
		}

	}

	// Fall back to TMDB's /similar endpoint if discover didn't produce results
	if len(titles) == 0 {
		log.Printf("[metadata] similar: falling back to TMDB /similar type=%s tmdbId=%d", normalizedType, tmdbID)
		titles, err = s.tmdb.fetchSimilar(ctx, normalizedType, tmdbID)
		if err != nil {
			log.Printf("[metadata] similar fallback fetch failed type=%s tmdbId=%d: %v", normalizedType, tmdbID, err)
			return nil, err
		}
	}

	// Cache the result
	if err := s.cache.set(cacheID, titles); err != nil {
		log.Printf("[metadata] failed to cache similar results: %v", err)
	}

	log.Printf("[metadata] similar fetch success type=%s tmdbId=%d count=%d", normalizedType, tmdbID, len(titles))
	return titles, nil
}

// SearchTMDBSources resolves names, numeric IDs, and TMDB URLs to selectable
// source records for the admin shelf builder.
func (s *Service) SearchTMDBSources(ctx context.Context, sourceType, query string) ([]TMDBSourceResult, error) {
	sourceType = normalizeTMDBShelfSourceType(sourceType)
	if _, ok := tmdbShelfSourceTypes[sourceType]; !ok {
		return nil, fmt.Errorf("%w: unsupported source type %q", ErrInvalidTMDBList, sourceType)
	}
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, errors.New("tmdb client not configured")
	}
	results, err := s.tmdb.searchShelfSources(ctx, sourceType, query)
	if err != nil {
		return nil, fmt.Errorf("search tmdb sources: %w", err)
	}
	return results, nil
}

// GetTMDBList builds a shelf from one of the source types exposed by TMDB's
// source builder: public list, company, network, collection, person/director
// credits, or a custom discover query.
func (s *Service) GetTMDBList(ctx context.Context, opts TMDBListOptions) ([]models.TrendingItem, int, error) {
	opts.SourceType = normalizeTMDBShelfSourceType(opts.SourceType)
	if _, ok := tmdbShelfSourceTypes[opts.SourceType]; !ok {
		return nil, 0, fmt.Errorf("%w: unsupported source type %q", ErrInvalidTMDBList, opts.SourceType)
	}
	if opts.SourceType != TMDBSourceCustomDiscover && parseTMDBSourceID(opts.SourceID) <= 0 {
		return nil, 0, fmt.Errorf("%w: source ID required", ErrInvalidTMDBList)
	}
	filters, err := parseTMDBDiscoverQuery(opts.DiscoverQuery)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrInvalidTMDBList, err)
	}
	if filters.Get("country_chart") != "" {
		return s.getNetflixCountryChart(ctx, opts, filters)
	}
	opts.DiscoverQuery = filters.Encode()
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, 0, errors.New("tmdb client not configured")
	}

	type tmdbListCache struct {
		Titles []models.Title `json:"titles"`
		Total  int            `json:"total"`
	}
	cacheID := cacheKey(
		"tmdb", "shelf", "v5", opts.SourceType, opts.SourceID, opts.MediaType,
		opts.Sort, opts.DiscoverQuery, strconv.Itoa(opts.Limit), strconv.Itoa(opts.Offset),
		s.client.language,
	)
	var cached tmdbListCache
	maxAge := regionalDiscoveryMaxAge(filters)
	if ok, _ := s.cache.getWithMaxAge(cacheID, &cached, maxAge); !ok {
		titles, total, err := s.tmdb.fetchShelfTitles(ctx, opts)
		if err != nil {
			return nil, 0, err
		}
		cached = tmdbListCache{Titles: titles, Total: total}
		if err := s.cache.set(cacheID, cached); err != nil {
			log.Printf("[metadata] failed to cache tmdb shelf: %v", err)
		}
	}

	items := make([]models.TrendingItem, 0, len(cached.Titles))
	for index, title := range cached.Titles {
		items = append(items, models.TrendingItem{Rank: opts.Offset + index + 1, Title: title})
	}
	s.enrichShelfArtworkForLoad(ctx, items, opts.ArtworkLimit, opts.DeferArtwork)
	s.finalizeTrendingReleaseStatuses(items)
	return items, cached.Total, nil
}

// DiscoverByGenre returns TMDB discover results for a specific genre.
func (s *Service) DiscoverByGenre(ctx context.Context, mediaType string, genreID int64, limit, offset int) ([]models.TrendingItem, int, error) {
	return s.DiscoverByGenreWithOptions(ctx, mediaType, genreID, limit, offset, ShelfLoadOptions{})
}

func (s *Service) DiscoverByGenreWithOptions(ctx context.Context, mediaType string, genreID int64, limit, offset int, opts ShelfLoadOptions) ([]models.TrendingItem, int, error) {
	if genreID <= 0 {
		return nil, 0, fmt.Errorf("genre id required")
	}
	return s.discoverShelfWithOptions(ctx, mediaType, limit, offset, opts,
		fmt.Sprintf("genre genreId=%d", genreID),
		[]string{"genre", "v3", fmt.Sprintf("%d", genreID), opts.SortBy, opts.SortDirection},
		func(normalizedType string, page int) ([]models.Title, int, error) {
			return s.tmdb.discoverByGenre(ctx, normalizedType, genreID, page, opts.SortBy, opts.SortDirection)
		})
}

// DiscoverByDecade returns TMDB discover results for titles released in a decade (e.g. 1980).
func (s *Service) DiscoverByDecade(ctx context.Context, mediaType string, decadeStart int, limit, offset int) ([]models.TrendingItem, int, error) {
	return s.DiscoverByDecadeWithOptions(ctx, mediaType, decadeStart, limit, offset, ShelfLoadOptions{})
}

func (s *Service) DiscoverByDecadeWithOptions(ctx context.Context, mediaType string, decadeStart int, limit, offset int, opts ShelfLoadOptions) ([]models.TrendingItem, int, error) {
	if decadeStart < 1900 || decadeStart%10 != 0 {
		return nil, 0, fmt.Errorf("invalid decade")
	}
	return s.discoverShelfWithOptions(ctx, mediaType, limit, offset, opts,
		fmt.Sprintf("decade decade=%d", decadeStart),
		[]string{"decade", fmt.Sprintf("%d", decadeStart), "v4", opts.SortBy, opts.SortDirection},
		func(normalizedType string, page int) ([]models.Title, int, error) {
			return s.tmdb.discoverByDecade(ctx, normalizedType, decadeStart, page, opts.SortBy, opts.SortDirection)
		})
}

// discoverShelfWithOptions implements the shared paging/caching logic for the
// TMDB discover-backed shelves (genre, decade).
func (s *Service) discoverShelfWithOptions(ctx context.Context, mediaType string, limit, offset int, opts ShelfLoadOptions, logLabel string, cacheKeyParts []string, fetch func(normalizedType string, page int) ([]models.Title, int, error)) ([]models.TrendingItem, int, error) {
	start := time.Now()
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, 0, fmt.Errorf("tmdb client not configured")
	}

	normalizedType := strings.ToLower(strings.TrimSpace(mediaType))
	if normalizedType != "movie" {
		normalizedType = "series"
	}
	artworkLimit := shelfLoadArtworkLimit(opts)

	const tmdbDiscoverPageSize = 20
	const maxDiscoverGenreLimit = 50

	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = tmdbDiscoverPageSize
	} else if effectiveLimit > maxDiscoverGenreLimit {
		effectiveLimit = maxDiscoverGenreLimit
	}

	// Convert offset/limit to TMDB pages (TMDB pages are 20 items).
	startPage := 1
	if offset > 0 {
		startPage = (offset / tmdbDiscoverPageSize) + 1
	}

	type discoverCache struct {
		Items []models.Title `json:"items"`
		Total int            `json:"total"`
	}

	items := make([]models.TrendingItem, 0, effectiveLimit)
	seenTitles := make(map[string]struct{}, effectiveLimit)
	total := 0
	remaining := effectiveLimit
	source := "cache"
	for page := startPage; remaining > 0; page++ {
		cacheArgs := append([]string{"tmdb", "discover", normalizedType}, cacheKeyParts...)
		cacheArgs = append(cacheArgs, "page", fmt.Sprintf("%d", page), s.client.language)
		cacheID := cacheKey(cacheArgs...)
		var pageData discoverCache
		if ok, _ := s.cache.get(cacheID, &pageData); ok {
			log.Printf("[metadata] discover %s cache hit type=%s page=%d count=%d", logLabel, normalizedType, page, len(pageData.Items))
		} else {
			source = "tmdb"
			tmdbStart := time.Now()
			titles, fetchedTotal, err := fetch(normalizedType, page)
			if err != nil {
				return nil, 0, err
			}
			pageData = discoverCache{Items: titles, Total: fetchedTotal}
			log.Printf(
				"[metadata] discover %s tmdb fetch type=%s page=%d count=%d total=%d duration=%s",
				logLabel,
				normalizedType,
				page,
				len(titles),
				fetchedTotal,
				time.Since(tmdbStart).Round(time.Millisecond),
			)
			if err := s.cache.set(cacheID, pageData); err != nil {
				log.Printf("[metadata] failed to cache discover %s page=%d: %v", logLabel, page, err)
			}
		}
		if pageData.Total > 0 {
			total = pageData.Total
		}
		if len(pageData.Items) == 0 {
			break
		}

		pageOffset := 0
		if page == startPage {
			pageOffset = offset % tmdbDiscoverPageSize
		}
		if pageOffset >= len(pageData.Items) {
			continue
		}
		pageItems := pageData.Items[pageOffset:]
		for _, title := range pageItems {
			key := discoverTitleDedupeKey(normalizedType, title)
			if key != "" {
				if _, ok := seenTitles[key]; ok {
					continue
				}
				seenTitles[key] = struct{}{}
			}
			items = append(items, models.TrendingItem{
				Rank:  offset + len(items) + 1,
				Title: title,
			})
			remaining--
			if remaining <= 0 {
				break
			}
		}
		if len(pageData.Items) < tmdbDiscoverPageSize {
			break
		}
		if total > 0 && offset+len(items) >= total {
			break
		}
	}
	s.enrichShelfArtworkForLoad(ctx, items, artworkLimit, opts.DeferArtwork)

	log.Printf(
		"[metadata] discover %s complete type=%s startPage=%d limit=%d offset=%d source=%s count=%d total=%d duration=%s",
		logLabel,
		normalizedType,
		startPage,
		effectiveLimit,
		offset,
		source,
		len(items),
		total,
		time.Since(start).Round(time.Millisecond),
	)
	s.finalizeTrendingReleaseStatuses(items)
	return items, total, nil
}

func discoverTitleDedupeKey(mediaType string, title models.Title) string {
	if title.TMDBID > 0 {
		return fmt.Sprintf("tmdb:%s:%d", mediaType, title.TMDBID)
	}
	if id := strings.TrimSpace(title.ID); id != "" {
		return strings.ToLower(id)
	}
	name := strings.ToLower(strings.TrimSpace(title.Name))
	if name == "" {
		return ""
	}
	return fmt.Sprintf("title:%s:%s:%d", mediaType, name, title.Year)
}

// GetAIRecommendations generates personalized recommendations using the configured AI provider
// based on the user's watched titles. Results are cached for 24 hours per user.
func (s *Service) GetAIRecommendations(ctx context.Context, watchedTitles []string, mediaTypes []string, userID string) ([]models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	if len(watchedTitles) == 0 {
		return nil, fmt.Errorf("no watched titles provided")
	}

	providerLabel := s.ai.providerLabel()

	// Get fresh recommendations from the configured AI provider (no cache — each request should feel unique)
	recs, err := s.ai.getRecommendations(ctx, watchedTitles, mediaTypes)
	if err != nil {
		return nil, fmt.Errorf("%s recommendations: %w", providerLabel, err)
	}

	log.Printf("[metadata] %s returned %d recommendations for user=%s", providerLabel, len(recs), userID)

	// Build a set of watched titles (lowercased) to filter out from results
	watchedSet := make(map[string]bool, len(watchedTitles))
	for _, t := range watchedTitles {
		watchedSet[strings.ToLower(t)] = true
	}

	// Resolve each recommendation to a TMDB title (with poster/backdrop)
	var items []models.TrendingItem
	seenTMDB := make(map[int64]bool)
	rank := 0
	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}

		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil {
			log.Printf("[metadata] AI rec %q: tmdb search failed: %v", rec.Title, err)
			continue
		}
		if title == nil {
			log.Printf("[metadata] AI rec %q (%d): no tmdb match", rec.Title, rec.Year)
			continue
		}

		// Skip duplicates (same TMDB ID) and titles the user already watched
		if seenTMDB[title.TMDBID] {
			continue
		}
		if watchedSet[strings.ToLower(title.Name)] {
			log.Printf("[metadata] AI rec %q: skipping (user already watched)", title.Name)
			continue
		}
		seenTMDB[title.TMDBID] = true

		rank++
		items = append(items, models.TrendingItem{
			Rank:  rank,
			Title: *title,
		})
	}

	if len(items) == 0 {
		return nil, fmt.Errorf("no recommendations could be resolved to TMDB titles")
	}

	log.Printf("[metadata] AI recommendations resolved user=%s count=%d", userID, len(items))
	return items, nil
}
