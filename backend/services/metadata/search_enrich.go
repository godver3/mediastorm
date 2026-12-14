package metadata

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

func (s *Service) enrichSearchResults(ctx context.Context, results []models.SearchResult) {
	if len(results) == 0 || strings.EqualFold(s.client.language, "eng") || strings.TrimSpace(s.client.language) == "" {
		return
	}
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			title := &results[idx].Title
			if s.client.isConfigured() {
				s.applySearchTranslation(title)
			}
			s.applyTMDBTranslation(ctx, title)
			if title.TMDBID > 0 {
				mediaType := "movie"
				if strings.EqualFold(title.MediaType, "series") || strings.EqualFold(title.MediaType, "tv") {
					mediaType = "series"
				}
				s.applyCachedTMDBImages(ctx, title, mediaType, title.TMDBID)
			}
		}(i)
	}
	wg.Wait()
}

func ensureSearchMovieReleaseStatuses(results []models.SearchResult) {
	for i := range results {
		ensureTitleReleaseStatus(&results[i].Title)
	}
}

func ensureTrendingMovieReleaseStatuses(items []models.TrendingItem) {
	for i := range items {
		ensureTitleReleaseStatus(&items[i].Title)
	}
}

func ensureTitleReleaseStatus(title *models.Title) {
	if title == nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(title.MediaType)) {
	case "movie":
		status := strings.TrimSpace(title.Status)
		if status != "" && status != models.MovieReleaseStatusUnknown {
			return
		}
		title.Status = models.MovieReleaseStatus(*title)
	case "series":
		normalizeSeriesTitleReleaseStatus(title, nil)
	}
}

func normalizeSeriesDetailsReleaseStatus(details *models.SeriesDetails) {
	if details == nil {
		return
	}
	normalizeSeriesTitleReleaseStatus(&details.Title, details.Seasons)
}

func normalizeSeriesTitleReleaseStatus(title *models.Title, seasons []models.SeriesSeason) {
	if title == nil || !strings.EqualFold(strings.TrimSpace(title.MediaType), "series") {
		return
	}
	status := strings.TrimSpace(title.Status)
	lower := strings.ToLower(status)
	if status != "" && lower != models.SeriesReleaseStatusReleased && lower != models.SeriesReleaseStatusUnreleased {
		if strings.TrimSpace(title.LifecycleStatus) == "" {
			title.LifecycleStatus = status
		}
		title.Status = ""
	}
	if strings.TrimSpace(title.Status) != "" {
		return
	}
	if len(seasons) > 0 {
		title.Status = models.SeriesReleaseStatusFromSeasons(seasons)
		return
	}
	title.Status = models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(*title))
}

func seriesTitleAirDateFallback(title models.Title) string {
	if title.Year > 0 && title.Year < time.Now().Year() {
		return fmt.Sprintf("%04d-01-01", title.Year)
	}
	return ""
}

// applyTMDBTranslation localizes a search result's name/overview using TMDB,
// which carries localized strings for many TMDB-sourced titles that lack TVDB
// translations (e.g. movies). It only overwrites with non-empty localized
// values so a good TVDB translation is never clobbered with a blank.
func (s *Service) applyTMDBTranslation(ctx context.Context, title *models.Title) {
	if title == nil || title.TMDBID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}
	if strings.TrimSpace(s.tmdb.language) == "" || strings.EqualFold(s.tmdb.language, "eng") {
		return
	}
	var localized *models.Title
	var err error
	if strings.EqualFold(title.MediaType, "series") || strings.EqualFold(title.MediaType, "tv") {
		localized, err = s.tmdb.seriesDetails(ctx, title.TMDBID)
	} else {
		localized, err = s.tmdb.movieDetails(ctx, title.TMDBID)
	}
	if err != nil || localized == nil {
		return
	}
	if overview := strings.TrimSpace(localized.Overview); overview != "" {
		title.Overview = overview
	}
	if name := strings.TrimSpace(localized.Name); name != "" && !strings.EqualFold(name, title.Name) {
		if strings.TrimSpace(title.OriginalName) == "" {
			title.OriginalName = title.Name
		}
		title.Name = name
	}
}

func (s *Service) applySearchTranslation(title *models.Title) {
	if title == nil || title.TVDBID <= 0 || strings.TrimSpace(s.client.language) == "" || strings.EqualFold(s.client.language, "eng") {
		return
	}
	var translation *tvdbSeriesTranslation
	var err error
	if strings.EqualFold(title.MediaType, "movie") {
		translation, err = s.cachedMovieTranslations(title.TVDBID, s.client.language)
	} else {
		translation, err = s.cachedSeriesTranslations(title.TVDBID, s.client.language)
	}
	if err != nil || translation == nil {
		return
	}
	if name := strings.TrimSpace(translation.Name); name != "" && !strings.EqualFold(name, title.Name) {
		if strings.TrimSpace(title.OriginalName) == "" {
			title.OriginalName = title.Name
		}
		title.Name = name
	}
	if overview := strings.TrimSpace(translation.Overview); overview != "" {
		title.Overview = overview
	}
}

func filterAdultSearchResults(results []models.SearchResult) []models.SearchResult {
	if len(results) == 0 {
		return results
	}
	filtered := results[:0]
	for _, result := range results {
		if result.Title.Adult {
			continue
		}
		filtered = append(filtered, result)
	}
	return filtered
}

func isAdultMetadataValue(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case string:
		normalized := strings.ToLower(strings.TrimSpace(v))
		return normalized == "true" || normalized == "1" || normalized == "yes"
	default:
		return false
	}
}

func mergeSearchResults(results []models.SearchResult) []models.SearchResult {
	if len(results) <= 1 {
		return results
	}
	merged := make([]models.SearchResult, 0, len(results))
	seen := make(map[string]int)
	for _, result := range results {
		key := searchResultIdentity(result.Title)
		if key == "" {
			merged = append(merged, result)
			continue
		}
		if idx, ok := seen[key]; ok {
			existing := &merged[idx]
			if shouldReplaceSearchResult(*existing, result) {
				replacement := result
				if existing.Score > replacement.Score {
					replacement.Score = existing.Score
				}
				mergeSearchTitleIDs(&replacement.Title, existing.Title)
				*existing = replacement
			} else {
				if result.Score > existing.Score {
					existing.Score = result.Score
				}
				mergeSearchTitleIDs(&existing.Title, result.Title)
			}
			continue
		}
		seen[key] = len(merged)
		merged = append(merged, result)
	}
	return merged
}

func searchResultIdentity(title models.Title) string {
	if title.TMDBID > 0 {
		return fmt.Sprintf("%s:tmdb:%d", title.MediaType, title.TMDBID)
	}
	if title.TVDBID > 0 {
		return fmt.Sprintf("%s:tvdb:%d", title.MediaType, title.TVDBID)
	}
	if imdbID := strings.TrimSpace(title.IMDBID); imdbID != "" {
		return fmt.Sprintf("%s:imdb:%s", title.MediaType, strings.ToLower(imdbID))
	}
	name := strings.ToLower(strings.TrimSpace(title.Name))
	if name == "" {
		return ""
	}
	return fmt.Sprintf("%s:name:%s:%d", title.MediaType, name, title.Year)
}

func shouldReplaceSearchResult(existing, candidate models.SearchResult) bool {
	if strings.HasPrefix(existing.Title.ID, "tmdb:") && strings.HasPrefix(candidate.Title.ID, "tvdb:") {
		return true
	}
	if existing.Title.Poster == nil && candidate.Title.Poster != nil {
		return true
	}
	if candidate.Score > existing.Score && existing.Title.Poster == nil {
		return true
	}
	return false
}

func mergeSearchTitleIDs(dst *models.Title, src models.Title) {
	dst.Adult = dst.Adult || src.Adult
	if dst.TMDBID == 0 {
		dst.TMDBID = src.TMDBID
	}
	if dst.TVDBID == 0 {
		dst.TVDBID = src.TVDBID
	}
	if strings.TrimSpace(dst.IMDBID) == "" {
		dst.IMDBID = src.IMDBID
	}
	if dst.Poster == nil {
		dst.Poster = src.Poster
	}
	if dst.Backdrop == nil {
		dst.Backdrop = src.Backdrop
	}
	if dst.Popularity == 0 {
		dst.Popularity = src.Popularity
	}
	if dst.VoteCount == 0 {
		dst.VoteCount = src.VoteCount
	}
	if strings.TrimSpace(dst.ReleaseDate) == "" {
		dst.ReleaseDate = src.ReleaseDate
	}
}

// FetchAliases returns all known alternate names for a title from TVDB.
// Results are cached to avoid redundant API calls.
func (s *Service) FetchAliases(mediaType string, tvdbID int64) []string {
	return s.fetchTVDBAliases(mediaType, tvdbID)
}

// FetchAliasesWithLanguage returns all known alternate names with their language codes.
func (s *Service) FetchAliasesWithLanguage(mediaType string, tvdbID int64) []models.LanguageAlias {
	return s.fetchTVDBAliasesWithLanguage(mediaType, tvdbID)
}

// FetchAliasesForTitle combines provider aliases, using TMDB when TVDB is
// disabled or when the title has no TVDB mapping.
func (s *Service) FetchAliasesForTitle(ctx context.Context, mediaType string, tmdbID, tvdbID int64) []models.LanguageAlias {
	aliases := append([]models.LanguageAlias(nil), s.fetchTVDBAliasesWithLanguage(mediaType, tvdbID)...)
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return aliases
	}
	if tmdbID <= 0 && tvdbID > 0 {
		tmdbID, _ = s.tmdb.findByTVDBID(ctx, tvdbID, mediaType)
	}
	if tmdbID <= 0 {
		return aliases
	}
	var title *models.Title
	if strings.EqualFold(strings.TrimSpace(mediaType), "movie") {
		title, _ = s.tmdb.movieDetails(ctx, tmdbID)
	} else {
		title, _ = s.tmdb.seriesDetails(ctx, tmdbID)
	}
	if title == nil {
		return aliases
	}
	seen := make(map[string]struct{}, len(aliases)+len(title.AlternateTitles)+1)
	for _, alias := range aliases {
		seen[strings.ToLower(strings.TrimSpace(alias.Name))] = struct{}{}
	}
	add := func(name, language string) {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if name == "" || strings.EqualFold(name, title.Name) {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		aliases = append(aliases, models.LanguageAlias{Name: name, Language: strings.TrimSpace(language)})
	}
	add(title.OriginalName, title.Language)
	for _, alternate := range title.AlternateTitles {
		add(alternate, "")
	}
	return aliases
}

func (s *Service) fetchTVDBAliasesWithLanguage(mediaType string, tvdbID int64) []models.LanguageAlias {
	if s.cache == nil || tvdbID <= 0 {
		return nil
	}

	kind := "series"
	fetch := func(id int64) ([]tvdbAlias, error) {
		return s.client.seriesAliases(id)
	}
	if strings.ToLower(strings.TrimSpace(mediaType)) == "movie" {
		kind = "movie"
		fetch = func(id int64) ([]tvdbAlias, error) {
			return s.client.movieAliases(id)
		}
	}

	key := cacheKey("tvdb", "aliases_lang", kind, strconv.FormatInt(tvdbID, 10))
	var cached []models.LanguageAlias
	if ok, _ := s.cache.get(key, &cached); ok {
		return cached
	}
	if !s.client.isConfigured() {
		return nil
	}

	aliases, err := fetch(tvdbID)
	if err != nil {
		log.Printf("[metadata] %s aliases_lang fetch failed tvdbId=%d err=%v", kind, tvdbID, err)
		return nil
	}

	result := make([]models.LanguageAlias, 0, len(aliases))
	for _, alias := range aliases {
		trimmed := strings.TrimSpace(alias.Name)
		if trimmed == "" {
			continue
		}
		result = append(result, models.LanguageAlias{Name: trimmed, Language: strings.TrimSpace(alias.Language)})
	}

	_ = s.cache.set(key, result)
	return result
}

func (s *Service) fetchTVDBAliases(mediaType string, tvdbID int64) []string {
	if s.cache == nil || tvdbID <= 0 {
		return nil
	}

	kind := "series"
	fetch := func(id int64) ([]tvdbAlias, error) {
		return s.client.seriesAliases(id)
	}
	if strings.ToLower(strings.TrimSpace(mediaType)) == "movie" {
		kind = "movie"
		fetch = func(id int64) ([]tvdbAlias, error) {
			return s.client.movieAliases(id)
		}
	}

	key := cacheKey("tvdb", "aliases", kind, strconv.FormatInt(tvdbID, 10))
	var cached []string
	if ok, _ := s.cache.get(key, &cached); ok {
		return cached
	}
	if !s.client.isConfigured() {
		return nil
	}

	aliases, err := fetch(tvdbID)
	if err != nil {
		log.Printf("[metadata] %s aliases fetch failed tvdbId=%d err=%v", kind, tvdbID, err)
		return nil
	}

	names := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		trimmed := strings.TrimSpace(alias.Name)
		if trimmed == "" {
			continue
		}
		names = append(names, trimmed)
	}

	_ = s.cache.set(key, names)
	return names
}
