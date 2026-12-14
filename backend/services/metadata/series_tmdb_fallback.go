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

func applyTVDBArtworks(title *models.Title, arts []tvdbArtwork) bool {
	if title == nil {
		return false
	}
	updated := false
	const maxBackdrops = 5
	for _, art := range arts {
		normalized := normalizeTVDBImageURL(art.Image)
		if normalized == "" {
			continue
		}
		if title.Poster == nil && artworkLooksLikePoster(art) {
			title.Poster = &models.Image{URL: normalized, Type: "poster", Width: art.Width, Height: art.Height}
			updated = true
		}
		if artworkLooksLikeBackdrop(art) {
			img := models.Image{
				URL:        normalized,
				Type:       "backdrop",
				Width:      art.Width,
				Height:     art.Height,
				Language:   art.Language,
				IsTextless: art.Language == "",
			}
			if title.Backdrop == nil {
				title.Backdrop = &img
				updated = true
			} else if len(title.Backdrops) < maxBackdrops && normalized != title.Backdrop.URL {
				title.Backdrops = append(title.Backdrops, img)
				updated = true
			}
		}
		if title.Poster != nil && title.Backdrop != nil && len(title.Backdrops) >= maxBackdrops {
			break
		}
	}
	return updated
}

func artworkLooksLikePoster(art tvdbArtwork) bool {
	lt := strings.ToLower(art.Type.String())
	switch {
	case strings.Contains(lt, "poster"), strings.Contains(lt, "cover"):
		return true
	case lt == "2", lt == "4", lt == "14":
		return true
	}
	path := strings.ToLower(art.Image)
	return strings.Contains(path, "poster") || strings.Contains(path, "/covers/")
}

func artworkLooksLikeBackdrop(art tvdbArtwork) bool {
	lt := strings.ToLower(art.Type.String())
	switch {
	case strings.Contains(lt, "background"), strings.Contains(lt, "fanart"), strings.Contains(lt, "backdrop"):
		return true
	case lt == "3", lt == "5", lt == "15":
		return true
	}
	path := strings.ToLower(art.Image)
	return strings.Contains(path, "background") || strings.Contains(path, "fanart") || strings.Contains(path, "backdrop")
}

func newTVDBImage(urlValue, imageType string, width, height int) *models.Image {
	normalized := normalizeTVDBImageURL(urlValue)
	if normalized == "" {
		return nil
	}
	return &models.Image{URL: normalized, Type: imageType, Width: width, Height: height}
}

func (s *Service) resolveTMDBSeriesID(ctx context.Context, req models.SeriesDetailsQuery) int64 {
	if req.TMDBID > 0 {
		return req.TMDBID
	}
	if id := parseTMDBIDFromTitleID(req.TitleID); id > 0 {
		return id
	}
	if s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return 0
	}
	tvdbID := req.TVDBID
	if tvdbID <= 0 {
		tvdbID = parseTVDBIDFromTitleID(req.TitleID)
	}
	if tvdbID > 0 {
		key := cacheKey("tmdb", "resolve", "series", "tvdb", strconv.FormatInt(tvdbID, 10))
		var cached int64
		if ok, _ := s.cache.get(key, &cached); ok && cached > 0 {
			return cached
		}
		if id, err := s.tmdb.findByTVDBID(ctx, tvdbID, "series"); err == nil && id > 0 {
			_ = s.cache.set(key, id)
			return id
		}
	}
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		if s.idCache != nil {
			if id := s.getTMDBIDForIMDBTV(ctx, imdbID); id > 0 {
				return id
			}
		} else if id, err := s.tmdb.findTVByIMDBID(ctx, imdbID); err == nil && id > 0 {
			return id
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return 0
	}
	results, err := s.tmdb.searchTitles(ctx, name, "series", 5, false)
	if err != nil {
		log.Printf("[metadata] tmdb series title/year fallback search error title=%q year=%d err=%v", name, req.Year, err)
		return 0
	}
	for _, result := range results {
		if result.Title.TMDBID <= 0 || !strings.EqualFold(strings.TrimSpace(result.Title.MediaType), "series") {
			continue
		}
		if !normalizedListTitleYearEqual(name, result.Title.Name, req.Year) && !normalizedListTitleYearEqual(name, result.Title.OriginalName, req.Year) {
			continue
		}
		if req.Year > 0 && result.Title.Year > 0 && req.Year != result.Title.Year {
			continue
		}
		return result.Title.TMDBID
	}
	return 0
}

func (s *Service) tmdbSeriesInfoFallback(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, fmt.Errorf("tmdb client not configured")
	}
	tmdbID := s.resolveTMDBSeriesID(ctx, req)
	if tmdbID <= 0 {
		return nil, fmt.Errorf("unable to resolve tmdb id for series")
	}
	cacheID := cacheKey("tmdb", "series", "info", "v1", s.client.language, strconv.FormatInt(tmdbID, 10))
	var cached models.Title
	if ok, _ := s.cache.get(cacheID, &cached); ok && strings.TrimSpace(cached.Name) != "" {
		return &cached, nil
	}
	title, err := s.tmdb.seriesDetails(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	if title == nil {
		return nil, fmt.Errorf("tmdb returned nil series")
	}
	s.applyCachedTMDBImages(ctx, title, "series", tmdbID)
	s.enrichTVContentRating(ctx, title, tmdbID)
	_ = s.cache.set(cacheID, *title)
	return title, nil
}

// enrichTitleFromTMDB replaces TVDB list enrichment when TVDB is unavailable.
// It keeps any provider IDs already supplied by the list so legacy identities
// continue to match while TMDB becomes the canonical title source.
func (s *Service) enrichTitleFromTMDB(ctx context.Context, title *models.Title) bool {
	if title == nil || s == nil || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	original := *title
	mediaType := strings.ToLower(strings.TrimSpace(title.MediaType))
	var (
		hydrated *models.Title
		err      error
	)
	if mediaType == "movie" {
		tmdbID := title.TMDBID
		if tmdbID <= 0 && title.TVDBID > 0 {
			tmdbID, _ = s.tmdb.findByTVDBID(ctx, title.TVDBID, "movie")
		}
		if tmdbID <= 0 && strings.TrimSpace(title.IMDBID) != "" {
			if s.idCache != nil {
				tmdbID = s.getTMDBIDForIMDB(ctx, strings.TrimSpace(title.IMDBID))
			} else {
				tmdbID, _ = s.tmdb.findMovieByIMDBID(ctx, title.IMDBID)
			}
		}
		if tmdbID <= 0 {
			tmdbID = s.resolveTMDBMovieByTitleYear(ctx, title.Name, title.Year)
		}
		if tmdbID > 0 {
			hydrated, err = s.tmdb.movieDetails(ctx, tmdbID)
		}
	} else {
		tmdbID := s.resolveTMDBSeriesID(ctx, models.SeriesDetailsQuery{
			Name: title.Name, Year: title.Year, TMDBID: title.TMDBID, TVDBID: title.TVDBID, IMDBID: title.IMDBID,
		})
		if tmdbID > 0 {
			hydrated, err = s.tmdb.seriesDetails(ctx, tmdbID)
		}
	}
	if err != nil || hydrated == nil {
		return false
	}
	if hydrated.TVDBID == 0 {
		hydrated.TVDBID = original.TVDBID
	}
	if strings.TrimSpace(hydrated.IMDBID) == "" {
		hydrated.IMDBID = original.IMDBID
	}
	if hydrated.Popularity == 0 {
		hydrated.Popularity = original.Popularity
	}
	*title = *hydrated
	s.applyCachedTMDBImages(ctx, title, mediaType, title.TMDBID)
	s.enrichTitleCertification(ctx, title)
	return true
}

func (s *Service) tmdbSeriesDetailsFallback(ctx context.Context, req models.SeriesDetailsQuery, cause error) (out *models.SeriesDetails, retErr error) {
	defer func() {
		if out != nil {
			models.StampEpisodeNumbering(out, fmt.Sprintf("tmdb:tv:%d", req.TMDBID))
		}
	}()
	if req.TMDBID <= 0 {
		req.TMDBID = s.resolveTMDBSeriesID(ctx, req)
	}
	if req.TMDBID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() {
		return nil, cause
	}
	cacheID := cacheKey("tmdb", "series", "details-fallback", "v4", s.client.language, strconv.FormatInt(req.TMDBID, 10))
	var cached models.SeriesDetails
	if ok, _ := s.cache.get(cacheID, &cached); ok && strings.TrimSpace(cached.Title.Name) != "" {
		normalizeSeriesDetailsReleaseStatus(&cached)
		cacheUpdated, _ := applyDateBasedSeriesClassification(&cached.Title)
		for index := range cached.Seasons {
			if normalizeTMDBGlobalSeasonEpisodeNumbers(&cached.Seasons[index]) {
				cacheUpdated = true
			}
		}
		if models.NormalizeReleaseAbsoluteEpisodeNumbers(&cached) {
			cacheUpdated = true
		}
		if s.backfillSeriesIMDBID(ctx, &cached.Title, req) {
			cacheUpdated = true
		}
		if creditsNeedRefresh(cached.Title.Credits) {
			if credits, creditsErr := s.cachedFetchCredits(ctx, "series", req.TMDBID); creditsErr == nil && creditsImprove(cached.Title.Credits, credits) {
				cached.Title.Credits = credits
				cacheUpdated = true
			} else if creditsErr != nil {
				log.Printf("[metadata] TMDB series fallback credits enrichment failed tmdbId=%d err=%v", req.TMDBID, creditsErr)
			}
		}
		if cached.Title.Certification == "" && s.enrichTVContentRating(ctx, &cached.Title, req.TMDBID) {
			cacheUpdated = true
		}
		if cacheUpdated {
			_ = s.cache.set(cacheID, cached)
		}
		s.hydrateTMDBRatings(ctx, &cached.Title, req.IMDBID, "show")
		return &cached, nil
	}

	// Images, credits and the content rating key off the TMDB ID alone, so
	// they are fetched alongside the series and its seasons.
	var (
		enrichWG            sync.WaitGroup
		images              *tmdbImagesResult
		imageErr            error
		credits             *models.Credits
		creditsErr          error
		contentRatingTitle  models.Title
		contentRatingLoaded bool
	)
	enrichWG.Add(3)
	go func() {
		defer enrichWG.Done()
		images, imageErr = s.cachedFetchImages(ctx, "series", req.TMDBID)
	}()
	go func() {
		defer enrichWG.Done()
		credits, creditsErr = s.cachedFetchCredits(ctx, "series", req.TMDBID)
	}()
	go func() {
		defer enrichWG.Done()
		contentRatingLoaded = s.enrichTVContentRating(ctx, &contentRatingTitle, req.TMDBID)
	}()

	details, err := s.tmdb.seriesDetailsWithSeasons(ctx, req.TMDBID)
	if err != nil {
		return nil, err
	}
	if details == nil {
		return nil, cause
	}
	if details.Title.Year == 0 && req.Year > 0 {
		details.Title.Year = req.Year
	}
	if strings.TrimSpace(details.Title.Name) == "" && strings.TrimSpace(req.Name) != "" {
		details.Title.Name = strings.TrimSpace(req.Name)
	}
	if strings.TrimSpace(details.Title.Name) == "" {
		return nil, cause
	}
	if details.Title.TVDBID > 0 {
		_ = s.cache.set(seriesTVDBResolutionCacheKey(req.TMDBID), details.Title.TVDBID)
	}
	s.backfillSeriesIMDBID(ctx, &details.Title, req)
	enrichWG.Wait()
	if imageErr == nil && images != nil {
		applyTMDBImagesToTitle(&details.Title, images)
	} else if imageErr != nil {
		log.Printf("[metadata] TMDB series fallback image enrichment failed tmdbId=%d err=%v", req.TMDBID, imageErr)
	}
	if creditsErr == nil && credits != nil && len(credits.Cast) > 0 {
		details.Title.Credits = credits
	} else if creditsErr != nil {
		log.Printf("[metadata] TMDB series fallback credits enrichment failed tmdbId=%d err=%v", req.TMDBID, creditsErr)
	}
	if contentRatingLoaded && details.Title.Certification == "" {
		details.Title.Certification = contentRatingTitle.Certification
	}
	if details.Seasons == nil {
		details.Seasons = []models.SeriesSeason{}
	}
	details.ActiveOrdering = "official"
	applyDateBasedSeriesClassification(&details.Title)
	models.NormalizeReleaseAbsoluteEpisodeNumbers(details)
	metadataTracef("[metadata] using TMDB series details fallback tmdbId=%d name=%q seasons=%d cause=%v", req.TMDBID, details.Title.Name, len(details.Seasons), cause)
	s.hydrateTMDBRatings(ctx, &details.Title, req.IMDBID, "show")
	_ = s.cache.set(cacheID, *details)
	return details, nil
}
