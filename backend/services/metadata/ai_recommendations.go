package metadata

import (
	"context"
	"crypto/sha1"
	"fmt"
	"log"
	"sort"
	"strings"

	"novastream/models"
)

// GetAISimilar generates recommendations similar to a specific title using the configured AI provider.
func (s *Service) GetAISimilar(ctx context.Context, seedTitle string, mediaType string) ([]models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	language := ""
	if s.client != nil {
		language = s.client.language
	}
	providerLabel := s.ai.providerLabel()
	cacheID := cacheKey("ai", s.ai.provider, s.ai.cacheModelKey(), "similar", mediaType, seedTitle, language)
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		log.Printf("[metadata] AI similar cache hit seed=%q count=%d", seedTitle, len(cached))
		return cached, nil
	}

	value, err := s.ai.singleflight(ctx, cacheID, func(fetchCtx context.Context) (any, error) {
		var cached []models.TrendingItem
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
			return cached, nil
		}
		return s.fetchAISimilarRecommendations(fetchCtx, seedTitle, mediaType, providerLabel, cacheID)
	})
	if err != nil {
		return nil, err
	}
	items, _ := value.([]models.TrendingItem)
	return items, nil
}

func (s *Service) fetchAISimilarRecommendations(ctx context.Context, seedTitle, mediaType, providerLabel, cacheID string) ([]models.TrendingItem, error) {
	recs, err := s.ai.getSimilarRecommendations(ctx, seedTitle, mediaType)
	if err != nil {
		return nil, fmt.Errorf("%s similar: %w", providerLabel, err)
	}

	log.Printf("[metadata] %s returned %d similar recs for %q", providerLabel, len(recs), seedTitle)

	var items []models.TrendingItem
	seenTMDB := make(map[int64]bool)
	seedLower := strings.ToLower(seedTitle)
	rank := 0
	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}

		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil || title == nil {
			continue
		}

		if seenTMDB[title.TMDBID] || strings.ToLower(title.Name) == seedLower {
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
		return nil, fmt.Errorf("no similar titles could be resolved")
	}

	if err := s.cache.set(cacheID, items); err != nil {
		log.Printf("[metadata] failed to cache AI similar: %v", err)
	}

	return items, nil
}

// GetAICustomRecommendations generates recommendations from a free-text user query using the configured AI provider.
// AIConfigured reports whether an AI provider is configured, so clients can offer
// AI-powered features (the Search page's AI mode) only when they will work.
func (s *Service) AIConfigured() bool {
	return s.ai != nil && s.ai.isConfigured()
}

func (s *Service) GetAICustomRecommendations(ctx context.Context, query string) ([]models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	language := ""
	if s.client != nil {
		language = s.client.language
	}
	providerLabel := s.ai.providerLabel()
	cacheID := cacheKey("ai", s.ai.provider, s.ai.cacheModelKey(), "custom", fmt.Sprintf("%x", sha1.Sum([]byte(strings.ToLower(strings.TrimSpace(query))))), language)
	var cached []models.TrendingItem
	if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
		log.Printf("[metadata] AI custom cache hit query=%q count=%d", query, len(cached))
		return cached, nil
	}

	value, err := s.ai.singleflight(ctx, cacheID, func(fetchCtx context.Context) (any, error) {
		var cached []models.TrendingItem
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
			return cached, nil
		}
		return s.fetchAICustomRecommendations(fetchCtx, query, providerLabel, cacheID)
	})
	if err != nil {
		return nil, err
	}
	items, _ := value.([]models.TrendingItem)
	return items, nil
}

func (s *Service) fetchAICustomRecommendations(ctx context.Context, query, providerLabel, cacheID string) ([]models.TrendingItem, error) {
	recs, err := s.ai.getCustomRecommendations(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%s custom: %w", providerLabel, err)
	}

	log.Printf("[metadata] %s returned %d custom recs for query=%q", providerLabel, len(recs), query)

	var items []models.TrendingItem
	seenTMDB := make(map[int64]bool)
	rank := 0
	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}

		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil || title == nil {
			continue
		}

		if seenTMDB[title.TMDBID] {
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
		return nil, fmt.Errorf("no custom recommendations could be resolved")
	}

	if err := s.cache.set(cacheID, items); err != nil {
		log.Printf("[metadata] failed to cache AI custom: %v", err)
	}

	return items, nil
}

// GetAISurprise returns a single random movie/show recommendation via the configured AI provider.
// Not cached — each call produces a different result.
func (s *Service) GetAISurprise(ctx context.Context, decade, mediaType string) (*models.TrendingItem, error) {
	if s.ai == nil || !s.ai.isConfigured() {
		return nil, fmt.Errorf("AI provider not configured: select a provider and supply its required model or API key")
	}

	providerLabel := s.ai.providerLabel()
	recs, err := s.ai.getSurpriseRecommendation(ctx, decade, mediaType)
	if err != nil {
		return nil, fmt.Errorf("%s surprise: %w", providerLabel, err)
	}

	for _, rec := range recs {
		apiType := rec.MediaType
		if apiType == "series" {
			apiType = "tv"
		}
		title, err := s.tmdb.searchByTitle(ctx, rec.Title, rec.Year, apiType)
		if err != nil || title == nil {
			continue
		}
		return &models.TrendingItem{Rank: 1, Title: *title}, nil
	}

	return nil, fmt.Errorf("surprise recommendation could not be resolved")
}

// PersonDetails retrieves detailed information about a person and their filmography
func (s *Service) PersonDetails(ctx context.Context, personID int64) (*models.PersonDetails, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}

	if personID <= 0 {
		return nil, fmt.Errorf("person id required")
	}

	// Check cache first
	cacheID := cacheKey("tmdb", "person", "details", s.tmdb.language, fmt.Sprintf("%d", personID))
	var cached models.PersonDetails
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		log.Printf("[metadata] person details cache hit personId=%d filmography=%d", personID, len(cached.Filmography))
		return &cached, nil
	}

	// Fetch person details
	person, err := s.tmdb.fetchPersonDetails(ctx, personID)
	if err != nil {
		log.Printf("[metadata] person details fetch failed personId=%d: %v", personID, err)
		return nil, err
	}

	// Fetch combined credits (filmography)
	filmography, err := s.tmdb.fetchPersonCombinedCredits(ctx, personID)
	if err != nil {
		log.Printf("[metadata] person credits fetch failed personId=%d: %v", personID, err)
		// Don't fail completely - return person details without filmography
		filmography = []models.Title{}
	}

	// Apply bio mention bonus - titles mentioned in biography get a boost
	if person.Biography != "" && len(filmography) > 0 {
		filmography = applyBioMentionBonus(person.Biography, filmography)
	}

	result := &models.PersonDetails{
		Person:      *person,
		Filmography: filmography,
	}

	// Cache the result
	if err := s.cache.set(cacheID, result); err != nil {
		log.Printf("[metadata] failed to cache person details: %v", err)
	}

	log.Printf("[metadata] person details fetch success personId=%d name=%q filmography=%d", personID, person.Name, len(filmography))
	return result, nil
}

// applyBioMentionBonus boosts filmography entries that are mentioned in the person's biography.
// This helps surface notable works that TMDB editors have highlighted.
func applyBioMentionBonus(biography string, filmography []models.Title) []models.Title {
	// Normalize biography for matching (lowercase)
	bioLower := strings.ToLower(biography)

	// Apply bonus to titles mentioned in bio
	boostedCount := 0
	for i := range filmography {
		title := &filmography[i]
		normalizedTitle := normalizeTitleForBioMatch(title.Name)

		// Check if the normalized title appears in the biography
		if normalizedTitle != "" && strings.Contains(bioLower, strings.ToLower(normalizedTitle)) {
			oldScore := title.Popularity
			// Apply 1.5x bonus for bio mentions
			title.Popularity *= 1.5
			log.Printf("[metadata] bio bonus: %q matched, score %.1f -> %.1f", title.Name, oldScore, title.Popularity)
			boostedCount++
		}
	}
	log.Printf("[metadata] bio bonus applied to %d/%d titles", boostedCount, len(filmography))

	// Re-sort by updated popularity scores
	sort.Slice(filmography, func(i, j int) bool {
		return filmography[i].Popularity > filmography[j].Popularity
	})

	return filmography
}

// normalizeTitleForBioMatch strips common articles and prepares title for bio matching.
// Returns empty string if title is too short or generic to match reliably.
func normalizeTitleForBioMatch(title string) string {
	// Strip leading articles
	normalized := strings.TrimSpace(title)
	for _, article := range []string{"The ", "A ", "An "} {
		if strings.HasPrefix(normalized, article) {
			normalized = strings.TrimPrefix(normalized, article)
			break
		}
	}

	// Skip very short titles (too likely to false match)
	if len(normalized) < 4 {
		return ""
	}

	return normalized
}
