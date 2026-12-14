package metadata

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"

	"novastream/models"
)

func (s *Service) Trailers(ctx context.Context, req models.TrailerQuery) (*models.TrailerResponse, error) {
	mediaType := normalizeMediaTypeForTrailers(req.MediaType)
	tmdbID := req.TMDBID
	if tmdbID <= 0 {
		tmdbID = parseTMDBIDFromTitleID(req.TitleID)
	}
	tvdbID := req.TVDBID
	if tvdbID <= 0 {
		tvdbID = parseTVDBIDFromTitleID(req.TitleID)
	}

	metadataTracef("[metadata] trailers request mediaType=%s tmdbId=%d tvdbId=%d imdbId=%s titleId=%q name=%q year=%d season=%d",
		mediaType, tmdbID, tvdbID, strings.TrimSpace(req.IMDBID), strings.TrimSpace(req.TitleID), strings.TrimSpace(req.Name), req.Year, req.SeasonNumber)

	var combined []models.Trailer

	// For TV series with a specific season requested, try season-specific trailers first
	if mediaType != "movie" && req.SeasonNumber > 0 && tmdbID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if seasonTrailers, err := s.fetchTMDBSeasonTrailers(ctx, tmdbID, req.SeasonNumber); err != nil {
			log.Printf("[metadata] WARN: tmdb season trailers fetch failed tmdbId=%d season=%d err=%v", tmdbID, req.SeasonNumber, err)
		} else if len(seasonTrailers) > 0 {
			metadataTracef("[metadata] found %d season-specific trailers for tmdbId=%d season=%d", len(seasonTrailers), tmdbID, req.SeasonNumber)
			combined = append(combined, seasonTrailers...)
		}
	}

	// Fetch show-level trailers (always, as fallback or to supplement season trailers)
	if tmdbID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if trailers, err := s.fetchTMDBTrailers(ctx, mediaType, tmdbID); err != nil {
			log.Printf("[metadata] WARN: tmdb trailers fetch failed mediaType=%s tmdbId=%d err=%v", mediaType, tmdbID, err)
		} else {
			combined = append(combined, trailers...)
		}
	}

	if tvdbID > 0 && s.client.isConfigured() {
		var (
			tvdbTrailers []models.Trailer
			err          error
		)
		switch mediaType {
		case "movie":
			tvdbTrailers, err = s.fetchTVDBMovieTrailers(tvdbID)
		default:
			tvdbTrailers, err = s.fetchTVDBSeriesTrailers(tvdbID)
		}
		if err != nil {
			log.Printf("[metadata] WARN: tvdb trailers fetch failed mediaType=%s tvdbId=%d err=%v", mediaType, tvdbID, err)
		} else {
			combined = append(combined, tvdbTrailers...)
		}
	}

	trailers := dedupeTrailers(combined)

	// Log trailer details for debugging
	for i, t := range trailers {
		score := scoreTrailerCandidate(&t)
		metadataTracef("[metadata] trailer[%d]: name=%q type=%q official=%v season=%d lang=%q res=%d source=%q score=%d",
			i, t.Name, t.Type, t.Official, t.SeasonNumber, t.Language, t.Resolution, t.Source, score)
	}

	// For season requests, prefer season-specific trailers as primary
	var primary *models.Trailer
	if req.SeasonNumber > 0 {
		primary = selectPrimaryTrailerForSeason(trailers, req.SeasonNumber)
	}
	if primary == nil {
		primary = selectPrimaryTrailer(trailers)
	}

	if len(trailers) == 0 {
		trailers = []models.Trailer{}
	}

	resp := &models.TrailerResponse{
		Trailers:       trailers,
		PrimaryTrailer: primary,
	}

	return resp, nil
}

// detectPrimarySeasonType picks the ordering whose season records match the
// extended episode list's numbering: "official" (aired order) whenever the show
// has it, else the first type listed. TVDB's season list isn't ordered by type,
// so taking the first entry picked "absolute" on Lioness, whose lone absolute
// Season 1 comes first; the official-numbered episodes then landed in seasons
// with no record and an empty ID.
func detectPrimarySeasonType(seasons []tvdbSeason) string {
	first := ""
	for _, season := range seasons {
		key := seasonTypeKey(season)
		if key == "official" {
			return key
		}
		if first == "" {
			first = key
		}
	}
	return first
}

// seasonTypeKey returns the canonical lowercase key for a season's type,
// preferring the machine "type" slug over the display name.
func seasonTypeKey(season tvdbSeason) string {
	t := strings.ToLower(strings.TrimSpace(season.Type.Type))
	if t == "" {
		t = strings.ToLower(strings.TrimSpace(season.Type.Name))
	}
	return t
}

// availableSeriesOrderings enumerates the distinct TVDB season-orderings present
// in the extended season list, counting non-special (Number >= 1) seasons per
// ordering. The "official"/"default" ordering is flagged sync-safe. Returns nil
// when only a single ordering exists (no switcher needed).
func availableSeriesOrderings(seasons []tvdbSeason) []models.SeriesOrdering {
	type agg struct {
		name    string
		seasons map[int]struct{}
	}
	order := make([]string, 0, 4)
	byType := make(map[string]*agg)
	for _, season := range seasons {
		key := seasonTypeKey(season)
		if key == "" {
			continue
		}
		a, ok := byType[key]
		if !ok {
			name := strings.TrimSpace(season.Type.Name)
			if name == "" {
				name = strings.TrimSpace(season.Type.Type)
			}
			a = &agg{name: name, seasons: make(map[int]struct{})}
			byType[key] = a
			order = append(order, key)
		}
		if season.Number >= 1 {
			a.seasons[season.Number] = struct{}{}
		}
	}
	if len(order) <= 1 {
		return nil
	}
	result := make([]models.SeriesOrdering, 0, len(order))
	for _, key := range order {
		a := byType[key]
		name := a.name
		if name == "" {
			name = key
		}
		result = append(result, models.SeriesOrdering{
			Type:        key,
			Name:        name,
			SeasonCount: len(a.seasons),
			IsOfficial:  key == "official",
		})
	}
	return result
}

// filterOrderingsWithEpisodes drops candidate orderings that TVDB exposes only as
// an empty season-type placeholder. TVDB auto-generates an "Absolute Order" (and
// sometimes other types) for nearly every show even when no episodes are assigned
// to it, which made us surface bogus alternate orderings (e.g. "Absolute" on FROM,
// where tvdb.com only lists "Aired Order"). A genuinely-curated ordering returns
// episodes from its season-type episodes endpoint; an auto-generated placeholder
// returns none. Validation hits that endpoint (cached + singleflighted, and the
// active ordering is fetched anyway), so it only costs API calls on a details cache
// miss. Returns nil when one or fewer orderings survive (no switcher needed).
func (s *Service) filterOrderingsWithEpisodes(tvdbID int64, orderings []models.SeriesOrdering) []models.SeriesOrdering {
	if len(orderings) <= 1 {
		return nil
	}
	hasEps := make(map[string]bool, len(orderings))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range orderings {
		wg.Add(1)
		go func(seasonType string) {
			defer wg.Done()
			eps, err := s.cachedSeriesEpisodesBySeasonType(tvdbID, seasonType, s.client.language)
			ok := err == nil && len(eps) > 0
			mu.Lock()
			hasEps[seasonType] = ok
			mu.Unlock()
		}(orderings[i].Type)
	}
	wg.Wait()
	return filterOrderingsByEpisodes(orderings, func(seasonType string) bool { return hasEps[seasonType] })
}

// filterOrderingsByEpisodes keeps only the orderings whose season-type actually has
// episodes (per hasEpisodes), returning nil when one or fewer survive. Split out
// from filterOrderingsWithEpisodes so the pure selection logic is testable without
// a TVDB client.
func filterOrderingsByEpisodes(orderings []models.SeriesOrdering, hasEpisodes func(seasonType string) bool) []models.SeriesOrdering {
	if len(orderings) <= 1 {
		return nil
	}
	filtered := make([]models.SeriesOrdering, 0, len(orderings))
	for _, o := range orderings {
		if hasEpisodes(o.Type) {
			filtered = append(filtered, o)
		}
	}
	if len(filtered) <= 1 {
		return nil
	}
	return filtered
}

// resolveSeasonType picks the active ordering for a request: the requested type
// when it exists among the available orderings, otherwise the primary/default.
func resolveSeasonType(requested, primary string, available []models.SeriesOrdering) string {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" {
		return primary
	}
	for _, o := range available {
		if o.Type == requested {
			return requested
		}
	}
	return primary
}

func (s *Service) fetchTMDBTrailers(ctx context.Context, mediaType string, tmdbID int64) ([]models.Trailer, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	cacheKeyID := cacheKey("tmdb", "trailers", mediaType, strconv.FormatInt(tmdbID, 10), strings.TrimSpace(s.tmdb.language))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	trailers, err := s.tmdb.fetchTrailers(ctx, mediaType, tmdbID)
	if err != nil {
		return nil, err
	}
	if trailers == nil {
		trailers = []models.Trailer{}
	}
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func (s *Service) fetchTMDBSeasonTrailers(ctx context.Context, tmdbID int64, seasonNumber int) ([]models.Trailer, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	cacheKeyID := cacheKey("tmdb", "trailers", "season", strconv.FormatInt(tmdbID, 10), strconv.Itoa(seasonNumber), strings.TrimSpace(s.tmdb.language))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	trailers, err := s.tmdb.fetchSeasonTrailers(ctx, tmdbID, seasonNumber)
	if err != nil {
		return nil, err
	}
	if trailers == nil {
		trailers = []models.Trailer{}
	}
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func (s *Service) fetchTVDBSeriesTrailers(tvdbID int64) ([]models.Trailer, error) {
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	cacheKeyID := cacheKey("tvdb", "trailers", "series", strconv.FormatInt(tvdbID, 10))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	extended, err := s.cachedSeriesExtended(tvdbID, []string{"trailers"})
	if err != nil {
		return nil, err
	}
	trailers := convertTVDBTrailers(extended.Trailers)
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func (s *Service) fetchTVDBMovieTrailers(tvdbID int64) ([]models.Trailer, error) {
	if s.client == nil {
		return nil, fmt.Errorf("tvdb client not configured")
	}
	cacheKeyID := cacheKey("tvdb", "trailers", "movie", strconv.FormatInt(tvdbID, 10))
	var cached []models.Trailer
	if ok, _ := s.cache.get(cacheKeyID, &cached); ok {
		return cached, nil
	}

	extended, err := s.cachedMovieExtended(tvdbID, []string{"trailers"})
	if err != nil {
		return nil, err
	}
	trailers := convertTVDBTrailers(extended.Trailers)
	_ = s.cache.set(cacheKeyID, trailers)
	return trailers, nil
}

func convertTVDBTrailers(source []tvdbTrailer) []models.Trailer {
	if len(source) == 0 {
		return []models.Trailer{}
	}
	result := make([]models.Trailer, 0, len(source))
	for _, t := range source {
		urlStr := strings.TrimSpace(t.URL)
		if urlStr == "" {
			continue
		}
		site, key, embedURL, thumb := deriveTrailerMetadata(urlStr)
		trailer := models.Trailer{
			Name:            strings.TrimSpace(t.Name),
			URL:             urlStr,
			Site:            site,
			Key:             key,
			EmbedURL:        embedURL,
			ThumbnailURL:    thumb,
			Language:        strings.TrimSpace(t.Language),
			DurationSeconds: t.Runtime,
			Source:          "tvdb",
		}
		result = append(result, trailer)
	}
	if len(result) == 0 {
		return []models.Trailer{}
	}
	return result
}

func dedupeTrailers(trailers []models.Trailer) []models.Trailer {
	if len(trailers) == 0 {
		return []models.Trailer{}
	}
	seen := make(map[string]struct{}, len(trailers))
	deduped := make([]models.Trailer, 0, len(trailers))
	for _, trailer := range trailers {
		key := strings.ToLower(strings.TrimSpace(trailer.URL))
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, trailer)
	}
	if len(deduped) == 0 {
		return []models.Trailer{}
	}
	return deduped
}

func selectPrimaryTrailer(trailers []models.Trailer) *models.Trailer {
	if len(trailers) == 0 {
		return nil
	}
	bestIndex := -1
	bestScore := -1
	for idx := range trailers {
		score := scoreTrailerCandidate(&trailers[idx])
		if score > bestScore {
			bestScore = score
			bestIndex = idx
		}
	}
	if bestIndex < 0 {
		return nil
	}
	return &trailers[bestIndex]
}

// selectPrimaryTrailerForSeason selects the best trailer for a specific season.
// It considers trailers with matching SeasonNumber, and for season 1 also considers
// season 0 (show-level) trailers since they typically represent the first season.
func selectPrimaryTrailerForSeason(trailers []models.Trailer, seasonNumber int) *models.Trailer {
	if len(trailers) == 0 || seasonNumber <= 0 {
		return nil
	}
	bestIndex := -1
	bestScore := -1
	for idx := range trailers {
		trailerSeason := trailers[idx].SeasonNumber
		// Consider trailers for this specific season
		// For season 1, also consider season 0 (show-level) trailers
		if trailerSeason != seasonNumber && !(seasonNumber == 1 && trailerSeason == 0) {
			continue
		}
		score := scoreTrailerCandidate(&trailers[idx])
		if score > bestScore {
			bestScore = score
			bestIndex = idx
		}
	}
	if bestIndex < 0 {
		return nil
	}
	return &trailers[bestIndex]
}
