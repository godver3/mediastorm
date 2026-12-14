package metadata

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	"novastream/models"
)

// enrichSeriesTVDB enriches a single series Title with TVDB artwork and metadata.
func (s *Service) enrichSeriesTVDB(title *models.Title, tvShow mdblistTVShow) {
	if !s.client.isConfigured() {
		if tvShow.TVDBID != nil {
			title.TVDBID = *tvShow.TVDBID
		}
		s.enrichTitleFromTMDB(context.Background(), title)
		return
	}
	var found bool

	if tvShow.TVDBID != nil && *tvShow.TVDBID > 0 {
		tvdbID := *tvShow.TVDBID
		var ext tvdbSeriesExtendedData
		var extErr error
		var trans *tvdbSeriesTranslation

		var innerWg sync.WaitGroup
		innerWg.Add(2)
		go func() {
			defer innerWg.Done()
			ext, extErr = s.cachedSeriesExtended(tvdbID, []string{"artworks"})
		}()
		go func() {
			defer innerWg.Done()
			trans, _ = s.cachedSeriesTranslations(tvdbID, s.client.language)
		}()
		innerWg.Wait()

		if extErr == nil {
			title.TVDBID = tvdbID
			title.ID = fmt.Sprintf("tvdb:series:%d", tvdbID)
			title.Overview = ext.Overview
			title.LifecycleStatus = strings.TrimSpace(ext.Status.Name)
			title.Status = seriesReleaseStatusFromTVDBExtended(ext, *title)
			applyTVDBSeriesReleaseDate(title, ext)
			found = true
			applyTVDBArtworks(title, ext.Artworks)
			if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
				title.Genres = genres
			}

			if trans != nil {
				if trans.Name != "" {
					title.Name = trans.Name
				}
				if trans.Overview != "" {
					title.Overview = trans.Overview
				}
			}
		}
	}

	if !found {
		remoteID := tvShow.IMDBID
		searchResults, err := s.searchTVDBSeries(tvShow.Title, tvShow.ReleaseYear, remoteID)
		// If no results, retry progressively relaxing constraints.
		// The show may be listed as a season of a parent series with a
		// different year/IMDB ID (e.g. "Company Retreat" is S2 of "Jury Duty").
		if (err != nil || len(searchResults) == 0) && tvShow.ReleaseYear > 0 {
			searchResults, err = s.searchTVDBSeries(tvShow.Title, 0, remoteID)
		}
		if (err != nil || len(searchResults) == 0) && remoteID != "" {
			searchResults, err = s.searchTVDBSeries(tvShow.Title, 0, "")
		}
		if err == nil && len(searchResults) > 0 {
			result := searchResults[0]
			title.TVDBID, _ = strconv.ParseInt(result.TVDBID, 10, 64)
			title.ID = fmt.Sprintf("tvdb:series:%s", result.TVDBID)
			title.Overview = result.Overview
			found = true

			// Use translated name/overview from search result if available
			lang3 := s.client.language
			if len(result.Translations) > 0 && lang3 != "" && lang3 != "eng" {
				if v := strings.TrimSpace(result.Translations[lang3]); v != "" {
					title.Name = v
				}
			}
			if result.Overviews != nil && lang3 != "" && lang3 != "eng" && result.Overviews[lang3] != "" {
				title.Overview = result.Overviews[lang3]
			}

			if len(result.Genres) > 0 {
				title.Genres = result.Genres
			}

			if title.IMDBID == "" {
				for _, remote := range result.RemoteIDs {
					id := strings.TrimSpace(remote.ID)
					if id == "" {
						continue
					}
					if strings.Contains(strings.ToLower(remote.SourceName), "imdb") {
						title.IMDBID = id
						break
					}
				}
			}
			if img := newTVDBImage(result.ImageURL, "poster", 0, 0); img != nil {
				title.Poster = img
			}
			thumbURL := normalizeTVDBImageURL(result.Thumbnail)
			if thumbURL != "" {
				title.Backdrop = &models.Image{URL: thumbURL, Type: "backdrop"}
			}

			if title.TVDBID > 0 {
				if title.Poster == nil || title.Backdrop == nil {
					if ext, err := s.cachedSeriesExtended(title.TVDBID, []string{"artworks"}); err == nil {
						applyTVDBArtworks(title, ext.Artworks)
						if len(title.Genres) == 0 {
							if genres := tvdbGenreNames(ext.Genres); len(genres) > 0 {
								title.Genres = genres
							}
						}
					}
				}
				// Fetch translations for the user's language
				if trans, err := s.cachedSeriesTranslations(title.TVDBID, s.client.language); err == nil && trans != nil {
					if trans.Name != "" {
						title.Name = trans.Name
					}
					if trans.Overview != "" {
						title.Overview = trans.Overview
					}
				}
			}
		}
	}

	if !found && title.Overview == "" {
		if !s.enrichTitleFromTMDB(context.Background(), title) {
			title.Overview = fmt.Sprintf("TV series from %d", tvShow.ReleaseYear)
		}
	}
}

// Search queries TVDB for series or movies and returns normalized titles.
// The search results will use translated names from the translations field when available,
// preferring the configured language (e.g., English) over the original/primary language.
func (s *Service) Search(ctx context.Context, query string, mediaType string) ([]models.SearchResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []models.SearchResult{}, nil
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))

	// In demo mode, only return matching public domain content
	if s.demo {
		return s.searchDemo(ctx, q, mediaType), nil
	}
	if mediaType == "person" {
		return s.searchActors(ctx, q)
	}

	if mediaType == "" || mediaType == "all" {
		movieResults, movieErr := s.Search(ctx, q, "movie")
		seriesResults, seriesErr := s.Search(ctx, q, "series")
		personResults, _ := s.Search(ctx, q, "person")
		results := mergeSearchResults(append(append(movieResults, seriesResults...), personResults...))
		rankSearchResults(q, results)
		s.finalizeSearchReleaseStatuses(results)
		if len(results) > 0 || movieErr == nil || seriesErr == nil {
			return results, nil
		}
		if movieErr != nil {
			return nil, movieErr
		}
		return nil, seriesErr
	}

	allowAdultSearch := s.adultSearchAllowed()
	adultPolicy := "adult-blocked"
	if allowAdultSearch {
		adultPolicy = "adult-allowed"
	}
	key := cacheKey("metadata", "search", "v7", mediaType, q, s.client.language, adultPolicy)
	var cached []models.SearchResult
	if ok, _ := s.cache.get(key, &cached); ok {
		valid := false
		for _, item := range cached {
			if strings.TrimSpace(item.Title.Name) != "" {
				valid = true
				break
			}
		}
		if valid {
			rankSearchResults(q, cached)
			s.finalizeSearchReleaseStatuses(cached)
			return cached, nil
		}
	}
	var resp struct {
		Data []struct {
			Type            string            `json:"type"`
			ObjectID        string            `json:"objectID"`
			Slug            string            `json:"slug"`
			TVDBID          string            `json:"tvdb_id"`
			TMDBID          string            `json:"tmdb_id"`
			Name            string            `json:"name"`
			Overview        string            `json:"overview"`
			Overviews       map[string]string `json:"overviews"`
			Translations    map[string]string `json:"translations"`
			PrimaryLanguage string            `json:"primary_language"`
			Year            string            `json:"year"`
			FirstAirTime    string            `json:"first_air_time"`
			ImageURL        string            `json:"image_url"`
			Thumbnail       string            `json:"thumbnail"`
			Network         string            `json:"network"`
			Country         string            `json:"country"`
			RemoteIDs       []struct {
				ID         string `json:"id"`
				SourceName string `json:"sourceName"`
				Type       int    `json:"type"`
			} `json:"remote_ids"`
			Score float64     `json:"score"`
			Adult interface{} `json:"adult"`
		} `json:"data"`
	}
	// Apply type filter
	t := "series"
	if mediaType == "movie" || mediaType == "movies" {
		mediaType = "movie"
		t = "movie"
	} else {
		mediaType = "series"
	}
	params := url.Values{"query": []string{q}, "type": []string{t}, "limit": []string{"20"}}
	var tvdbErr error
	if s.client.isConfigured() {
		tvdbErr = s.client.doGET("https://api4.thetvdb.com/v4/search", params, &resp)
		if tvdbErr != nil {
			log.Printf("[metadata] TVDB search failed query=%q type=%s err=%v", q, mediaType, tvdbErr)
		}
	}

	results := make([]models.SearchResult, 0, len(resp.Data))
	if tvdbErr == nil {
		for _, d := range resp.Data {
			entryType := strings.ToLower(strings.TrimSpace(d.Type))
			entryMediaType := mediaType
			switch entryType {
			case "movie", "movies", "film", "films":
				entryMediaType = "movie"
			case "series", "show", "shows", "tv":
				entryMediaType = "series"
			}
			originalName := strings.TrimSpace(d.Name)
			name := originalName
			// Check for translated name in the requested language or English
			if len(d.Translations) > 0 {
				if v := strings.TrimSpace(d.Translations[s.client.language]); v != "" {
					name = v
				} else if v := strings.TrimSpace(d.Translations["eng"]); v != "" {
					name = v
				}
			}
			if name == "" {
				continue
			}
			overview := strings.TrimSpace(d.Overview)
			if len(d.Overviews) > 0 {
				if v := strings.TrimSpace(d.Overviews[s.client.language]); v != "" {
					overview = v
				} else if v := strings.TrimSpace(d.Overviews["eng"]); v != "" {
					overview = v
				}
			}
			year := 0
			if ys := strings.TrimSpace(d.Year); ys != "" {
				if parsedYear := extractYearCandidate(ys); parsedYear > 0 {
					year = parsedYear
				}
			}
			if year == 0 {
				if fas := strings.TrimSpace(d.FirstAirTime); fas != "" {
					if parsedYear := extractYearCandidate(fas); parsedYear > 0 {
						year = parsedYear
					}
				}
			}
			language := strings.TrimSpace(d.PrimaryLanguage)
			if language == "" {
				language = s.client.language
			}
			var tvdbID int64
			if idStr := strings.TrimSpace(d.TVDBID); idStr != "" {
				if parsed, err := strconv.ParseInt(idStr, 10, 64); err == nil {
					tvdbID = parsed
				}
			}
			title := models.Title{
				Name:        name,
				Overview:    overview,
				Year:        year,
				Language:    language,
				MediaType:   entryMediaType,
				TVDBID:      tvdbID,
				Network:     strings.TrimSpace(d.Network),
				CountryCode: strings.TrimSpace(d.Country),
				Adult:       isAdultMetadataValue(d.Adult),
			}
			if entryMediaType == "movie" {
				title.Status = models.MovieReleaseStatusUnknown
			} else if entryMediaType == "series" {
				title.Status = models.SeriesReleaseStatusFromDate(d.FirstAirTime)
			}
			if entryMediaType == "movie" || entryMediaType == "series" {
				// TVDB reports a movie's release date in first_air_time as well.
				title.ReleaseDate = models.NormalizeReleaseDate(d.FirstAirTime)
			}
			if tmdbIDStr := strings.TrimSpace(d.TMDBID); tmdbIDStr != "" {
				if tmdbID, err := strconv.ParseInt(tmdbIDStr, 10, 64); err == nil {
					title.TMDBID = tmdbID
				}
			}
			if originalName != "" && !strings.EqualFold(originalName, name) {
				title.OriginalName = originalName
			}
			aliasSet := make(map[string]struct{})
			var alternateTitles []string
			addAlias := func(candidate string) {
				trimmed := strings.TrimSpace(candidate)
				if trimmed == "" {
					return
				}
				if strings.EqualFold(trimmed, name) {
					return
				}
				lowered := strings.ToLower(trimmed)
				if _, exists := aliasSet[lowered]; exists {
					return
				}
				aliasSet[lowered] = struct{}{}
				alternateTitles = append(alternateTitles, trimmed)
			}
			addAlias(originalName)
			if len(d.Translations) > 0 {
				langs := make([]string, 0, len(d.Translations))
				for lang := range d.Translations {
					langs = append(langs, lang)
				}
				sort.Strings(langs)
				for _, lang := range langs {
					addAlias(d.Translations[lang])
				}
			}
			// Note: Skip fetching aliases here for faster search response.
			// Aliases are already included from translations above.
			// Full alias fetch happens during playback resolution when needed.
			if len(alternateTitles) > 0 {
				title.AlternateTitles = alternateTitles
			}
			if tvdbID > 0 {
				title.ID = fmt.Sprintf("tvdb:%s:%d", entryMediaType, tvdbID)
			}
			if title.ID == "" {
				if slug := strings.TrimSpace(d.Slug); slug != "" {
					title.ID = fmt.Sprintf("tvdb:%s:%s", entryMediaType, slug)
				} else if objectID := strings.TrimSpace(d.ObjectID); objectID != "" {
					title.ID = fmt.Sprintf("tvdb:%s:%s", entryMediaType, objectID)
				}
			}
			if imgURL := normalizeTVDBImageURL(d.ImageURL); imgURL != "" {
				title.Poster = &models.Image{URL: imgURL, Type: "poster"}
			}
			if thumbURL := normalizeTVDBImageURL(d.Thumbnail); thumbURL != "" {
				if title.Poster == nil {
					title.Poster = &models.Image{URL: thumbURL, Type: "poster"}
				}
				title.Backdrop = &models.Image{URL: thumbURL, Type: "backdrop"}
			}
			for _, remote := range d.RemoteIDs {
				id := strings.TrimSpace(remote.ID)
				if id == "" {
					continue
				}
				lower := strings.ToLower(remote.SourceName)
				switch {
				case strings.Contains(lower, "imdb"):
					title.IMDBID = id
				case strings.Contains(lower, "themoviedb") || strings.Contains(lower, "tmdb"):
					if tmdbID, err := strconv.ParseInt(id, 10, 64); err == nil {
						title.TMDBID = tmdbID
					}
				}
			}
			if title.ID == "" {
				// Ensure a stable ID even if TVDB slug is missing
				fallbackID := fmt.Sprintf("tvdb:%s:%s", entryMediaType, strings.ReplaceAll(strings.ToLower(name), " ", "-"))
				title.ID = fallbackID
			}
			score := int(d.Score)
			if d.Score > 0 && score == 0 {
				score = int(d.Score + 0.5)
			}
			results = append(results, models.SearchResult{Title: title, Score: score})
		}
	}

	if s.tmdb != nil && s.tmdb.isConfigured() {
		if tmdbResults, err := s.tmdb.searchTitles(ctx, q, mediaType, 20, allowAdultSearch); err == nil {
			results = append(results, tmdbResults...)
		} else {
			log.Printf("[metadata] TMDB search failed query=%q type=%s err=%v", q, mediaType, err)
		}
	}

	results = mergeSearchResults(results)
	if !allowAdultSearch {
		results = filterAdultSearchResults(results)
	}
	if len(results) == 0 && tvdbErr != nil {
		return nil, tvdbErr
	}
	s.enrichSearchResults(ctx, results)
	rankSearchResults(q, results)
	s.finalizeSearchReleaseStatuses(results)
	_ = s.cache.set(key, results)
	return results, nil
}
