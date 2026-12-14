package metadata

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

// TMDBSourceResult is a company, network, collection, person, or public list
// that can be selected as the source of a TMDB shelf.
type TMDBSourceResult struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType,omitempty"`
	ImageURL  string `json:"imageUrl,omitempty"`
}

type tmdbShelfTitle struct {
	ID               int64   `json:"id"`
	Name             string  `json:"name"`
	Title            string  `json:"title"`
	Overview         string  `json:"overview"`
	OriginalLanguage string  `json:"original_language"`
	PosterPath       string  `json:"poster_path"`
	BackdropPath     string  `json:"backdrop_path"`
	MediaType        string  `json:"media_type"`
	ReleaseDate      string  `json:"release_date"`
	FirstAirDate     string  `json:"first_air_date"`
	Popularity       float64 `json:"popularity"`
	VoteAverage      float64 `json:"vote_average"`
	VoteCount        int     `json:"vote_count"`
	GenreIDs         []int   `json:"genre_ids"`
	Adult            bool    `json:"adult"`
	Job              string  `json:"job"`
	Department       string  `json:"department"`
}

func (item tmdbShelfTitle) toTitle(forcedMediaType string) (models.Title, bool) {
	apiMediaType := strings.ToLower(strings.TrimSpace(item.MediaType))
	if apiMediaType == "" {
		apiMediaType = strings.ToLower(strings.TrimSpace(forcedMediaType))
	}
	if apiMediaType != "movie" && apiMediaType != "tv" {
		if strings.TrimSpace(item.Title) != "" {
			apiMediaType = "movie"
		} else if strings.TrimSpace(item.Name) != "" {
			apiMediaType = "tv"
		}
	}
	if item.ID <= 0 || (apiMediaType != "movie" && apiMediaType != "tv") {
		return models.Title{}, false
	}
	mediaType := "movie"
	if apiMediaType == "tv" {
		mediaType = "series"
	}
	title := models.Title{
		ID:         fmt.Sprintf("tmdb:%s:%d", apiMediaType, item.ID),
		Name:       pickTMDBName(apiMediaType, item.Name, item.Title),
		Overview:   item.Overview,
		Language:   item.OriginalLanguage,
		MediaType:  mediaType,
		TMDBID:     item.ID,
		Popularity: scoreFallback(item.Popularity, item.VoteAverage),
		VoteCount:  item.VoteCount,
		Adult:      item.Adult,
	}
	title.Year = parseTMDBYear(item.ReleaseDate, item.FirstAirDate)
	title.Poster = buildTMDBImage(item.PosterPath, tmdbPosterSize, "poster")
	if title.Poster == nil {
		title.Poster = buildTMDBImage(item.BackdropPath, tmdbPosterSize, "poster")
	}
	title.Backdrop = buildTMDBImage(item.BackdropPath, tmdbBackdropSize, "backdrop")
	title.Genres = resolveGenreIDs(item.GenreIDs, apiMediaType)
	if item.VoteAverage > 0 {
		title.Ratings = []models.Rating{{Source: "tmdb", Value: item.VoteAverage, Max: 10}}
	}
	return title, strings.TrimSpace(title.Name) != ""
}

func normalizeTMDBShelfSourceType(sourceType string) string {
	return strings.ToLower(strings.TrimSpace(sourceType))
}

func parseTMDBSourceID(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
		return id
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return 0
	}
	parts := strings.FieldsFunc(parsed.Path, func(r rune) bool {
		return r == '/' || r == '-'
	})
	for i := len(parts) - 1; i >= 0; i-- {
		if id, err := strconv.ParseInt(parts[i], 10, 64); err == nil && id > 0 {
			return id
		}
	}
	return 0
}

func (c *tmdbClient) searchShelfSources(ctx context.Context, sourceType, query string) ([]TMDBSourceResult, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	sourceType = normalizeTMDBShelfSourceType(sourceType)
	if _, ok := tmdbShelfSourceTypes[sourceType]; !ok {
		return nil, fmt.Errorf("unsupported tmdb source type %q", sourceType)
	}
	if sourceType == TMDBSourceCustomDiscover {
		return []TMDBSourceResult{}, nil
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("tmdb source search query required")
	}

	if sourceID := parseTMDBSourceID(query); sourceID > 0 {
		detailPath := map[string]string{
			TMDBSourcePublicList:        "list",
			TMDBSourceProductionCompany: "company",
			TMDBSourceNetwork:           "network",
			TMDBSourceMovieCollection:   "collection",
			TMDBSourcePersonCredits:     "person",
			TMDBSourceDirectorCredits:   "person",
		}[sourceType]
		endpoint := fmt.Sprintf("%s/%s/%d?api_key=%s", tmdbBaseURL, detailPath, sourceID, url.QueryEscape(c.apiKey))
		if lang := strings.TrimSpace(c.language); lang != "" {
			endpoint += "&language=" + url.QueryEscape(normalizeLanguage(lang))
		}
		var payload struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			Title       string `json:"title"`
			PosterPath  string `json:"poster_path"`
			ProfilePath string `json:"profile_path"`
			LogoPath    string `json:"logo_path"`
		}
		if err := c.doGET(ctx, endpoint, &payload); err != nil {
			return nil, fmt.Errorf("tmdb source lookup failed: %w", err)
		}
		name := strings.TrimSpace(payload.Name)
		if name == "" {
			name = strings.TrimSpace(payload.Title)
		}
		imagePath := payload.LogoPath
		if imagePath == "" {
			imagePath = payload.ProfilePath
		}
		if imagePath == "" {
			imagePath = payload.PosterPath
		}
		result := TMDBSourceResult{ID: strconv.FormatInt(payload.ID, 10), Name: name}
		if image := buildTMDBImage(imagePath, tmdbPosterSize, "poster"); image != nil {
			result.ImageURL = image.URL
		}
		return []TMDBSourceResult{result}, nil
	}

	searchPath := map[string]string{
		TMDBSourceProductionCompany: "company",
		TMDBSourceMovieCollection:   "collection",
		TMDBSourcePersonCredits:     "person",
		TMDBSourceDirectorCredits:   "person",
	}[sourceType]
	if searchPath == "" {
		return nil, errors.New("this tmdb source requires a numeric ID or TMDB URL")
	}
	params := url.Values{
		"api_key":       {c.apiKey},
		"query":         {query},
		"include_adult": {"false"},
		"page":          {"1"},
	}
	if lang := strings.TrimSpace(c.language); lang != "" {
		params.Set("language", normalizeLanguage(lang))
	}
	var payload struct {
		Results []struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			Title       string `json:"title"`
			PosterPath  string `json:"poster_path"`
			ProfilePath string `json:"profile_path"`
			LogoPath    string `json:"logo_path"`
		} `json:"results"`
	}
	if err := c.doGET(ctx, tmdbBaseURL+"/search/"+searchPath+"?"+params.Encode(), &payload); err != nil {
		return nil, fmt.Errorf("tmdb source search failed: %w", err)
	}
	results := make([]TMDBSourceResult, 0, len(payload.Results))
	for _, item := range payload.Results {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = strings.TrimSpace(item.Title)
		}
		if item.ID <= 0 || name == "" {
			continue
		}
		result := TMDBSourceResult{ID: strconv.FormatInt(item.ID, 10), Name: name}
		imagePath := item.LogoPath
		if imagePath == "" {
			imagePath = item.ProfilePath
		}
		if imagePath == "" {
			imagePath = item.PosterPath
		}
		if image := buildTMDBImage(imagePath, tmdbPosterSize, "poster"); image != nil {
			result.ImageURL = image.URL
		}
		results = append(results, result)
		if len(results) == 20 {
			break
		}
	}
	return results, nil
}

func normalizeTMDBShelfMediaTypes(sourceType, mediaType string) []string {
	switch sourceType {
	case TMDBSourceNetwork:
		return []string{"tv"}
	case TMDBSourceMovieCollection:
		return []string{"movie"}
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies":
		return []string{"movie"}
	case "tv", "series", "show", "shows":
		return []string{"tv"}
	default:
		return []string{"movie", "tv"}
	}
}

func normalizeTMDBShelfSort(apiMediaType, requested string) string {
	requested = strings.ToLower(strings.TrimSpace(requested))
	switch requested {
	case "popularity.asc", "popularity.desc", "vote_average.asc", "vote_average.desc":
		return requested
	case "release_date.asc":
		if apiMediaType == "tv" {
			return "first_air_date.asc"
		}
		return "primary_release_date.asc"
	case "release_date.desc":
		if apiMediaType == "tv" {
			return "first_air_date.desc"
		}
		return "primary_release_date.desc"
	case "title.asc":
		if apiMediaType == "tv" {
			return "name.asc"
		}
		return "title.asc"
	case "title.desc":
		if apiMediaType == "tv" {
			return "name.desc"
		}
		return "title.desc"
	default:
		return "popularity.desc"
	}
}

func parseTMDBDiscoverQuery(raw string) (url.Values, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return url.Values{}, nil
	}
	if strings.Contains(raw, "?") {
		raw = raw[strings.Index(raw, "?")+1:]
	}
	raw = strings.TrimPrefix(raw, "?")
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid tmdb discover query: %w", err)
	}
	for _, controlled := range []string{"api_key", "language", "page", "sort_by"} {
		values.Del(controlled)
	}
	return resolveRelativeDiscoveryDates(values, time.Now())
}

func tmdbDiscoverFilters(apiMediaType string, filters url.Values) url.Values {
	mapped := url.Values{}
	for key, values := range filters {
		targetKey := key
		switch key {
		case "genres":
			targetKey = "with_genres"
		case "date.gte":
			if apiMediaType == "tv" {
				targetKey = "first_air_date.gte"
			} else {
				targetKey = "primary_release_date.gte"
			}
		case "date.lte":
			if apiMediaType == "tv" {
				targetKey = "first_air_date.lte"
			} else {
				targetKey = "primary_release_date.lte"
			}
		case "rating.gte":
			targetKey = "vote_average.gte"
		case "rating.lte":
			targetKey = "vote_average.lte"
		case "votes.gte":
			targetKey = "vote_count.gte"
		case "language":
			targetKey = "with_original_language"
		case "country":
			targetKey = "with_origin_country"
		case "keywords":
			targetKey = "with_keywords"
		case "companies":
			targetKey = "with_companies"
		case "networks":
			if apiMediaType != "tv" {
				continue
			}
			targetKey = "with_networks"
		case "year":
			if apiMediaType == "tv" {
				targetKey = "first_air_date_year"
			} else {
				targetKey = "primary_release_year"
			}
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				mapped.Add(targetKey, value)
			}
		}
	}
	return mapped
}

func addRequiredTMDBFilter(filters url.Values, genericKey, sourceID string) {
	existing := strings.TrimSpace(filters.Get(genericKey))
	if existing == "" {
		filters.Set(genericKey, sourceID)
		return
	}
	filters.Set(genericKey, sourceID+","+existing)
}

func tmdbFilterValue(filters url.Values, genericKey, apiKey string) string {
	if value := strings.TrimSpace(filters.Get(genericKey)); value != "" {
		return value
	}
	return strings.TrimSpace(filters.Get(apiKey))
}

func tmdbFilterFloat(filters url.Values, genericKey, apiKey string) (float64, bool) {
	raw := tmdbFilterValue(filters, genericKey, apiKey)
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(raw, 64)
	return value, err == nil
}

func tmdbFilterInt(filters url.Values, genericKey, apiKey string) (int, bool) {
	raw := tmdbFilterValue(filters, genericKey, apiKey)
	if raw == "" {
		return 0, false
	}
	value, err := strconv.Atoi(raw)
	return value, err == nil
}

func tmdbIDsMatchFilter(available []int64, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	have := make(map[int64]struct{}, len(available))
	for _, id := range available {
		have[id] = struct{}{}
	}
	if strings.Contains(raw, "|") {
		for _, part := range strings.Split(raw, "|") {
			id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
			if err == nil {
				if _, ok := have[id]; ok {
					return true
				}
			}
		}
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return false
		}
		if _, ok := have[id]; !ok {
			return false
		}
	}
	return true
}

func tmdbIDsContainAny(available []int64, raw string) bool {
	have := make(map[int64]struct{}, len(available))
	for _, id := range available {
		have[id] = struct{}{}
	}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '|' }) {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err == nil {
			if _, ok := have[id]; ok {
				return true
			}
		}
	}
	return false
}

type tmdbShelfFilterDetails struct {
	ProductionCompanies []struct {
		ID int64 `json:"id"`
	} `json:"production_companies"`
	ProductionCountries []struct {
		Code string `json:"iso_3166_1"`
	} `json:"production_countries"`
	Networks []struct {
		ID int64 `json:"id"`
	} `json:"networks"`
	OriginCountry []string `json:"origin_country"`
	Keywords      struct {
		Keywords []struct {
			ID int64 `json:"id"`
		} `json:"keywords"`
		Results []struct {
			ID int64 `json:"id"`
		} `json:"results"`
	} `json:"keywords"`
	Runtime int `json:"runtime"`
}
