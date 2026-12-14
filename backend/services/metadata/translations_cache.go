package metadata

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"novastream/models"
)

func mergeRankedPosters(existing, ranked []models.Image, primary *models.Image) []models.Image {
	const maxPosters = 7
	if len(ranked) == 0 && len(existing) == 0 {
		return nil
	}

	seen := make(map[string]struct{})
	for _, img := range []*models.Image{primary} {
		if img != nil {
			if key := comparableArtworkURL(img.URL); key != "" {
				seen[key] = struct{}{}
			}
		}
	}
	merged := make([]models.Image, 0, maxPosters)
	add := func(img models.Image) {
		if len(merged) >= maxPosters {
			return
		}
		key := comparableArtworkURL(img.URL)
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		merged = append(merged, img)
	}
	for _, img := range ranked {
		add(img)
	}
	for _, img := range existing {
		add(img)
	}
	return merged
}

func comparableArtworkURL(imageURL string) string {
	if imageURL == "" {
		return ""
	}
	withoutQuery := strings.Split(imageURL, "?")[0]
	withoutQuery = strings.ReplaceAll(withoutQuery, "/original/", "/")
	for _, size := range []string{"/w92/", "/w154/", "/w185/", "/w300/", "/w342/", "/w500/", "/w780/", "/w1280/"} {
		withoutQuery = strings.ReplaceAll(withoutQuery, size, "/")
	}
	return withoutQuery
}

// cachedMovieTranslations returns the movie's translation for lang from the
// cached extended record (requested with meta=translations). The standalone
// translation endpoint is used only when the record advertises the language
// without embedding translation records.
func (s *Service) cachedMovieTranslations(tvdbID int64, lang string) (*tvdbSeriesTranslation, error) {
	ext, err := s.cachedMovieExtended(tvdbID, []string{tvdbExtendedMetaTranslations})
	if err != nil {
		return nil, err
	}
	return s.resolveTVDBTranslation(ext.tvdbExtendedTranslations, "movie", tvdbID, lang, s.client.movieTranslations)
}

// cachedSeriesTranslations is cachedMovieTranslations for series.
func (s *Service) cachedSeriesTranslations(tvdbID int64, lang string) (*tvdbSeriesTranslation, error) {
	ext, err := s.cachedSeriesExtendedVariant(tvdbID, tvdbExtendedMetaTranslations)
	if err != nil {
		return nil, err
	}
	return s.resolveTVDBTranslation(ext.tvdbExtendedTranslations, "series", tvdbID, lang, s.client.seriesTranslations)
}

func (s *Service) resolveTVDBTranslation(ext tvdbExtendedTranslations, kind string, tvdbID int64, lang string, fetch func(int64, string) (*tvdbSeriesTranslation, error)) (*tvdbSeriesTranslation, error) {
	translation, embedded, ok := ext.translation(lang)
	if ok {
		return &translation, nil
	}
	if embedded || !ext.listsLanguage(lang) {
		return nil, errTVDBTranslationNotFound
	}
	cacheID := cacheKey("tvdb", kind, "translations", "v1", fmt.Sprintf("%d", tvdbID), lang)
	var cached tvdbSeriesTranslation
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return &cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached tvdbSeriesTranslation
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return &cached, nil
		}
		result, err := fetch(tvdbID, lang)
		if err != nil {
			return nil, err
		}
		if result != nil {
			_ = s.cache.set(cacheID, *result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tvdbSeriesTranslation)
	return result, nil
}

type cachedTVDBTranslationResult struct {
	Found       bool                  `json:"found"`
	Translation tvdbSeriesTranslation `json:"translation,omitempty"`
}

// cachedSeasonTranslations fetches TVDB season translations with file caching.
// TVDB often returns 404 for season translation resources, so empty/not-found
// results are cached too to avoid repeating misses on every series details load.
func (s *Service) cachedSeasonTranslations(seasonID int64, lang string) (*tvdbSeriesTranslation, error) {
	cacheID := cacheKey("tvdb", "season", "translations", "v1", fmt.Sprintf("%d", seasonID), lang)
	var cached cachedTVDBTranslationResult
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		if !cached.Found {
			return nil, nil
		}
		return &cached.Translation, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached cachedTVDBTranslationResult
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			if !cached.Found {
				return (*tvdbSeriesTranslation)(nil), nil
			}
			result := cached.Translation
			return &result, nil
		}
		result, err := s.client.seasonTranslations(seasonID, lang)
		if err != nil {
			if strings.Contains(err.Error(), "404 Not Found") {
				_ = s.cache.set(cacheID, cachedTVDBTranslationResult{Found: false})
				return (*tvdbSeriesTranslation)(nil), nil
			}
			return nil, err
		}
		if result == nil || (strings.TrimSpace(result.Name) == "" && strings.TrimSpace(result.Overview) == "") {
			_ = s.cache.set(cacheID, cachedTVDBTranslationResult{Found: false})
			return (*tvdbSeriesTranslation)(nil), nil
		}
		_ = s.cache.set(cacheID, cachedTVDBTranslationResult{Found: true, Translation: *result})
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*tvdbSeriesTranslation)
	return result, nil
}

func (s *Service) cachedSeriesEpisodesBySeasonType(tvdbID int64, seasonType, lang string) ([]tvdbEpisode, error) {
	seasonType = strings.TrimSpace(seasonType)
	if seasonType == "" {
		seasonType = "official"
	}
	cacheID := cacheKey("tvdb", "series", "episodes", "by-season-type", "v1", fmt.Sprintf("%d", tvdbID), seasonType, lang)
	var cached []tvdbEpisode
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return cached, nil
	}
	value, err := s.singleflightCachedFetch(context.Background(), cacheID, func() (any, error) {
		var cached []tvdbEpisode
		if ok, _ := s.cache.get(cacheID, &cached); ok {
			return cached, nil
		}
		result, err := s.client.seriesEpisodesBySeasonType(tvdbID, seasonType, lang)
		if err != nil {
			return nil, err
		}
		_ = s.cache.set(cacheID, result)
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.([]tvdbEpisode)
	return result, nil
}

// mdblistItemMediaType returns the normalized media type for an mdblistItem.
func mdblistItemMediaType(item mdblistItem) string {
	if item.MediaType == "show" || item.MediaType == "series" || item.MediaType == "tv" {
		return "series"
	}
	return "movie"
}

func buildLiteCustomListItem(item mdblistItem) models.TrendingItem {
	mediaType := mdblistItemMediaType(item)
	title := models.Title{
		ID:         customListItemTitleID(item, mediaType),
		Name:       item.Title,
		Year:       item.ReleaseYear,
		MediaType:  mediaType,
		Popularity: float64(100 - item.Rank),
	}
	if mediaType == "movie" {
		title.Status = models.MovieReleaseStatusUnknown
	} else if mediaType == "series" {
		title.Status = models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(title))
	}
	if item.IMDBID != "" {
		title.IMDBID = item.IMDBID
	}
	if item.TMDBID != nil && *item.TMDBID > 0 {
		title.TMDBID = *item.TMDBID
		if mediaType == "series" {
			title.ID = fmt.Sprintf("tmdb:tv:%d", *item.TMDBID)
		} else {
			title.ID = fmt.Sprintf("tmdb:movie:%d", *item.TMDBID)
		}
	}
	if item.TVDBID != nil && *item.TVDBID > 0 {
		title.TVDBID = *item.TVDBID
		if mediaType == "series" && title.TMDBID == 0 {
			title.ID = fmt.Sprintf("tvdb:series:%d", *item.TVDBID)
		} else if title.TMDBID == 0 {
			title.ID = fmt.Sprintf("tvdb:movie:%d", *item.TVDBID)
		}
	}
	applyCustomListSourceMetadata(&title, item)
	return models.TrendingItem{Rank: item.Rank, Title: title}
}

// applyCustomListSourceMetadata copies base metadata supplied by the list
// source (MDBList list API) so rows render before provider enrichment.
func applyCustomListSourceMetadata(title *models.Title, item mdblistItem) {
	if item.PosterURL != "" && title.Poster == nil {
		title.Poster = &models.Image{URL: item.PosterURL, Type: "poster"}
	}
	if item.Overview != "" && title.Overview == "" {
		title.Overview = item.Overview
	}
	if len(item.Genres) > 0 && len(title.Genres) == 0 {
		title.Genres = append([]string(nil), item.Genres...)
	}
	if item.Runtime > 0 && title.RuntimeMinutes == 0 {
		title.RuntimeMinutes = item.Runtime
	}
}

func customListItemTitleID(item mdblistItem, mediaType string) string {
	switch {
	case item.IMDBID != "":
		return "imdb:" + strings.TrimSpace(item.IMDBID)
	case mediaType == "movie" && item.TMDBID != nil && *item.TMDBID > 0:
		return fmt.Sprintf("tmdb:movie:%d", *item.TMDBID)
	case mediaType == "series" && item.TMDBID != nil && *item.TMDBID > 0:
		return fmt.Sprintf("tmdb:tv:%d", *item.TMDBID)
	case mediaType == "series" && item.TVDBID != nil && *item.TVDBID > 0:
		return fmt.Sprintf("tvdb:series:%d", *item.TVDBID)
	case mediaType == "movie" && item.TVDBID != nil && *item.TVDBID > 0:
		return fmt.Sprintf("tvdb:movie:%d", *item.TVDBID)
	case item.ID > 0:
		return fmt.Sprintf("mdblist:%s:%d", mediaType, item.ID)
	default:
		return fmt.Sprintf("title:%s:%s", mediaType, cacheKey("custom-list-title", mediaType, strings.ToLower(strings.TrimSpace(item.Title)), fmt.Sprintf("%d", item.ReleaseYear)))
	}
}

func (s *Service) enrichLiteCustomListItem(ctx context.Context, item mdblistItem) models.TrendingItem {
	result := buildLiteCustomListItem(item)
	title := &result.Title
	if s != nil && s.client != nil {
		title.Language = s.client.language
	}
	if item.TVDBID == nil || *item.TVDBID <= 0 {
		s.applyTMDBGenreFallback(ctx, title)
		return result
	}

	tvdbID := *item.TVDBID
	var translation *tvdbSeriesTranslation
	translationDone := make(chan struct{})
	go func() {
		defer close(translationDone)
		if s == nil || s.client == nil || s.cache == nil {
			return
		}
		if title.MediaType == "movie" {
			translation, _ = s.cachedMovieTranslations(tvdbID, s.client.language)
			return
		}
		translation, _ = s.cachedSeriesTranslations(tvdbID, s.client.language)
	}()
	applyTranslation := func() {
		<-translationDone
		if translation == nil {
			return
		}
		if translation.Name != "" {
			title.Name = translation.Name
		}
		if translation.Overview != "" {
			title.Overview = translation.Overview
		}
	}

	if title.MediaType == "movie" {
		ext, err := s.cachedMovieExtended(tvdbID, []string{"artwork"})
		if err != nil {
			applyTranslation()
			if !s.enrichTitleFromTMDB(ctx, title) {
				s.applyTMDBGenreFallback(ctx, title)
			}
			return result
		}
		if ext.Name != "" {
			title.Name = ext.Name
		}
		if ext.Overview != "" {
			title.Overview = ext.Overview
		}
		applyTVDBMovieExtendedMetadata(title, ext)
		applyTVDBRemoteIDs(title, ext.RemoteIDs)
		applyTranslation()
		s.applyTMDBGenreFallback(ctx, title)
		return result
	}

	ext, err := s.cachedSeriesExtended(tvdbID, []string{"artworks"})
	if err != nil {
		applyTranslation()
		if !s.enrichTitleFromTMDB(ctx, title) {
			s.applyTMDBGenreFallback(ctx, title)
		}
		return result
	}
	if ext.Name != "" {
		title.Name = ext.Name
	}
	if ext.Overview != "" {
		title.Overview = ext.Overview
	}
	if ext.Status.Name != "" {
		title.LifecycleStatus = ext.Status.Name
	}
	title.Status = seriesReleaseStatusFromTVDBExtended(ext, *title)
	applyTVDBSeriesReleaseDate(title, ext)
	applyTVDBArtworks(title, ext.Artworks)
	applyTVDBRemoteIDs(title, ext.RemoteIDs)
	if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
		title.Genres = genres
	}
	applyTranslation()
	s.applyTMDBGenreFallback(ctx, title)
	return result
}

func applyTVDBRemoteIDs(title *models.Title, remoteIDs []struct {
	ID         string `json:"id"`
	Type       int    `json:"type"`
	SourceName string `json:"sourceName"`
}) {
	if title == nil {
		return
	}
	for _, remote := range remoteIDs {
		id := strings.TrimSpace(remote.ID)
		if id == "" {
			continue
		}
		source := strings.ToLower(remote.SourceName)
		switch {
		case title.IMDBID == "" && strings.Contains(source, "imdb"):
			title.IMDBID = id
		case title.TMDBID == 0 && (strings.Contains(source, "themoviedb") || strings.Contains(source, "tmdb")):
			if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
				title.TMDBID = tmdbID
			}
		}
	}
}

func (s *Service) applyTMDBGenreFallback(ctx context.Context, title *models.Title) bool {
	if title == nil || len(title.Genres) > 0 || title.TMDBID <= 0 || s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}

	language := strings.TrimSpace(s.tmdb.language)
	cacheID := cacheKey("tmdb", "genres", "v1", title.MediaType, strconv.FormatInt(title.TMDBID, 10), language)
	var cached []string
	if s.cache != nil {
		if ok, _ := s.cache.get(cacheID, &cached); ok && len(cached) > 0 {
			title.Genres = cached
			return true
		}
	}

	var genres []string
	if title.MediaType == "series" {
		var err error
		genres, err = s.tmdb.fetchSeriesGenres(ctx, title.TMDBID)
		if err != nil {
			return false
		}
	} else {
		details, err := s.tmdb.movieDetails(ctx, title.TMDBID)
		if err != nil || details == nil {
			return false
		}
		genres = details.Genres
	}
	if len(genres) == 0 {
		return false
	}

	title.Genres = genres
	if s.cache != nil {
		_ = s.cache.set(cacheID, genres)
	}
	return true
}
