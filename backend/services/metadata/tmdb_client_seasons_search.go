package metadata

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"

	"novastream/models"
)

func (c *tmdbClient) seriesSeasonSummaries(ctx context.Context, tmdbID int64) ([]tmdbSeasonSummary, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	endpoint, err := url.JoinPath(tmdbBaseURL, "tv", fmt.Sprintf("%d", tmdbID))
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint += "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		Seasons []tmdbSeasonSummary `json:"seasons"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb tv/%d seasons failed: %w", tmdbID, err)
	}
	return payload.Seasons, nil
}

func (c *tmdbClient) seriesSeasonDetails(ctx context.Context, tmdbID int64, summary tmdbSeasonSummary) (models.SeriesSeason, error) {
	if !c.isConfigured() {
		return models.SeriesSeason{}, errors.New("tmdb api key not configured")
	}
	endpoint, err := url.JoinPath(tmdbBaseURL, "tv", fmt.Sprintf("%d", tmdbID), "season", fmt.Sprintf("%d", summary.Number))
	if err != nil {
		return models.SeriesSeason{}, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint += "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		Overview   string `json:"overview"`
		Number     int    `json:"season_number"`
		AirDate    string `json:"air_date"`
		PosterPath string `json:"poster_path"`
		Episodes   []struct {
			ID            int64  `json:"id"`
			Name          string `json:"name"`
			Overview      string `json:"overview"`
			SeasonNumber  int    `json:"season_number"`
			EpisodeNumber int    `json:"episode_number"`
			AirDate       string `json:"air_date"`
			Runtime       int    `json:"runtime"`
			StillPath     string `json:"still_path"`
		} `json:"episodes"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return models.SeriesSeason{}, fmt.Errorf("tmdb tv/%d season/%d failed: %w", tmdbID, summary.Number, err)
	}

	season := summary.toModel(tmdbID)
	seasonID := payload.ID
	if seasonID == 0 {
		seasonID = summary.ID
	}
	if seasonID > 0 {
		season.ID = fmt.Sprintf("tmdb:season:%d", seasonID)
	}
	if name := strings.TrimSpace(payload.Name); name != "" {
		season.Name = name
	}
	if overview := strings.TrimSpace(payload.Overview); overview != "" {
		season.Overview = overview
	}
	if payload.Number >= 0 {
		season.Number = payload.Number
	}
	if poster := buildTMDBImage(payload.PosterPath, tmdbPosterSize, "poster"); poster != nil {
		season.Image = poster
	}

	episodes := make([]models.SeriesEpisode, 0, len(payload.Episodes))
	for _, ep := range payload.Episodes {
		seasonNumber := ep.SeasonNumber
		if seasonNumber == 0 && season.Number != 0 {
			seasonNumber = season.Number
		}
		episodeNumber := ep.EpisodeNumber
		episodeID := fmt.Sprintf("tmdb:episode:%d", ep.ID)
		if ep.ID == 0 {
			episodeID = fmt.Sprintf("tmdb:tv:%d:s%02de%02d", tmdbID, seasonNumber, episodeNumber)
		}
		episode := models.SeriesEpisode{
			ID:                episodeID,
			TMDBID:            ep.ID,
			TMDBSeasonNumber:  seasonNumber,
			TMDBEpisodeNumber: episodeNumber,
			Name:              strings.TrimSpace(ep.Name),
			Overview:          strings.TrimSpace(ep.Overview),
			SeasonNumber:      seasonNumber,
			EpisodeNumber:     episodeNumber,
			AiredDate:         strings.TrimSpace(ep.AirDate),
			Runtime:           ep.Runtime,
		}
		if episode.Name == "" && episodeNumber > 0 {
			episode.Name = fmt.Sprintf("Episode %d", episodeNumber)
		}
		if still := buildTMDBImage(ep.StillPath, tmdbStillSize, "still"); still != nil {
			episode.Image = still
		}
		episodes = append(episodes, episode)
	}
	sort.Slice(episodes, func(i, j int) bool {
		if episodes[i].SeasonNumber != episodes[j].SeasonNumber {
			return episodes[i].SeasonNumber < episodes[j].SeasonNumber
		}
		return episodes[i].EpisodeNumber < episodes[j].EpisodeNumber
	})
	season.Episodes = episodes
	normalizeTMDBGlobalSeasonEpisodeNumbers(&season)
	if len(episodes) > season.EpisodeCount {
		season.EpisodeCount = len(episodes)
	}
	return season, nil
}

// normalizeTMDBGlobalSeasonEpisodeNumbers handles anime where TMDB groups
// episodes into seasons/arcs but keeps episode_number globally increasing. The
// raw TMDB number is retained while the app-facing coordinate is rebased.
func normalizeTMDBGlobalSeasonEpisodeNumbers(season *models.SeriesSeason) bool {
	if season == nil || season.Number <= 1 || len(season.Episodes) < 2 {
		return false
	}
	first, last, numbered := 0, 0, 0
	for _, episode := range season.Episodes {
		if episode.EpisodeNumber <= 0 {
			continue
		}
		numbered++
		if first == 0 || episode.EpisodeNumber < first {
			first = episode.EpisodeNumber
		}
		if episode.EpisodeNumber > last {
			last = episode.EpisodeNumber
		}
	}
	if first <= 1 || numbered < 2 || last-first+1 != numbered {
		return false
	}

	changed := false
	for index := range season.Episodes {
		episode := &season.Episodes[index]
		if episode.EpisodeNumber <= 0 {
			continue
		}
		rawNumber := episode.EpisodeNumber
		localNumber := rawNumber - first + 1
		if episode.TMDBEpisodeNumber <= 0 {
			episode.TMDBEpisodeNumber = rawNumber
		}
		if strings.EqualFold(strings.TrimSpace(episode.Name), fmt.Sprintf("Episode %d", rawNumber)) {
			episode.Name = fmt.Sprintf("Episode %d", localNumber)
		}
		if localNumber != rawNumber {
			episode.EpisodeNumber = localNumber
			changed = true
		}
	}
	return changed
}

func (c *tmdbClient) searchTitles(ctx context.Context, query, mediaType string, limit int, includeAdult bool) ([]models.SearchResult, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return []models.SearchResult{}, nil
	}
	if limit <= 0 {
		limit = 20
	}

	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType == "series" {
		apiMediaType = "tv"
	}
	if apiMediaType != "movie" && apiMediaType != "tv" {
		apiMediaType = "multi"
	}

	endpoint := fmt.Sprintf("%s/search/%s?api_key=%s&query=%s&include_adult=%t",
		tmdbBaseURL, apiMediaType, c.apiKey, url.QueryEscape(query), includeAdult)
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint += "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		Results []struct {
			ID               int64   `json:"id"`
			Name             string  `json:"name"`
			Title            string  `json:"title"`
			OriginalName     string  `json:"original_name"`
			OriginalTitle    string  `json:"original_title"`
			MediaType        string  `json:"media_type"`
			Overview         string  `json:"overview"`
			OriginalLanguage string  `json:"original_language"`
			PosterPath       string  `json:"poster_path"`
			BackdropPath     string  `json:"backdrop_path"`
			ReleaseDate      string  `json:"release_date"`
			FirstAirDate     string  `json:"first_air_date"`
			Popularity       float64 `json:"popularity"`
			VoteAverage      float64 `json:"vote_average"`
			VoteCount        int     `json:"vote_count"`
			Adult            bool    `json:"adult"`
		} `json:"results"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb search for %q failed: %w", query, err)
	}

	results := make([]models.SearchResult, 0, minInt(limit, len(payload.Results)))
	for _, r := range payload.Results {
		if len(results) >= limit {
			break
		}
		resultMediaType := "movie"
		resultAPIType := apiMediaType
		if resultAPIType == "multi" {
			resultAPIType = strings.ToLower(strings.TrimSpace(r.MediaType))
		}
		switch resultAPIType {
		case "tv":
			resultMediaType = "series"
		case "movie":
			resultMediaType = "movie"
		default:
			continue
		}

		title := models.Title{
			ID:           fmt.Sprintf("tmdb:%s:%d", resultAPIType, r.ID),
			Name:         pickTMDBName(resultAPIType, r.Name, r.Title),
			OriginalName: strings.TrimSpace(firstNonEmpty(r.OriginalName, r.OriginalTitle)),
			Overview:     strings.TrimSpace(r.Overview),
			Language:     strings.TrimSpace(r.OriginalLanguage),
			MediaType:    resultMediaType,
			TMDBID:       r.ID,
			Popularity:   scoreFallback(r.Popularity, r.VoteAverage),
			VoteCount:    r.VoteCount,
			Adult:        r.Adult,
		}
		if title.Name == "" {
			title.Name = title.OriginalName
		}
		if title.Name == "" {
			continue
		}
		if year := parseTMDBYear(r.ReleaseDate, r.FirstAirDate); year != 0 {
			title.Year = year
		}
		if resultMediaType == "movie" {
			title.Status = models.MovieReleaseStatusFromReleaseDate(r.ReleaseDate)
			title.ReleaseDate = models.NormalizeReleaseDate(r.ReleaseDate)
		} else if resultMediaType == "series" {
			title.Status = models.SeriesReleaseStatusFromDate(r.FirstAirDate)
			title.ReleaseDate = models.NormalizeReleaseDate(r.FirstAirDate)
		}
		if poster := buildTMDBImage(r.PosterPath, tmdbPosterSize, "poster"); poster != nil {
			title.Poster = poster
		}
		if backdrop := buildTMDBImage(r.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
			title.Backdrop = backdrop
		}

		score := int(math.Round(searchRankScore(title.Popularity, title.VoteCount)))
		if score <= 0 {
			score = len(payload.Results) - len(results)
		}
		results = append(results, models.SearchResult{Title: title, Score: score})
	}
	return results, nil
}

func searchRankScore(popularity float64, voteCount int) float64 {
	score := popularity
	if voteCount > 0 {
		score += math.Log1p(float64(voteCount)) * 8
	}
	return score
}

// logoLanguage returns the 2-letter ISO 639-1 language code for logo filtering.
// Handles inputs like "en", "eng", "en-US", "pt-BR", etc.
func (c *tmdbClient) logoLanguage() string {
	lang := strings.TrimSpace(c.language)
	if lang == "" {
		return "en"
	}
	lang = strings.ReplaceAll(lang, "_", "-")
	// Convert 3-letter codes first
	if len(lang) == 3 {
		return iso639_2to1(lang)
	}
	// Extract 2-letter prefix from "en-US" style
	if len(lang) >= 2 {
		return strings.ToLower(lang[:2])
	}
	return "en"
}

func normalizeLanguage(lang string) string {
	lang = strings.TrimSpace(strings.ReplaceAll(lang, "_", "-"))

	// Convert 3-letter ISO 639-2 codes to 2-letter ISO 639-1 codes
	if len(lang) == 3 {
		lang = iso639_2to1(lang)
	}

	if len(lang) == 2 {
		return strings.ToLower(lang) + "-US"
	}
	if len(lang) >= 5 {
		return strings.ToLower(lang[:2]) + "-" + strings.ToUpper(lang[3:])
	}
	return "en-US"
}

// iso639_2to1 converts 3-letter ISO 639-2 language codes to 2-letter ISO 639-1 codes
func iso639_2to1(code string) string {
	code = strings.ToLower(code)
	switch code {
	case "eng":
		return "en"
	case "spa":
		return "es"
	case "fra":
		return "fr"
	case "deu":
		return "de"
	case "ita":
		return "it"
	case "por":
		return "pt"
	case "jpn":
		return "ja"
	case "kor":
		return "ko"
	case "zho":
		return "zh"
	case "rus":
		return "ru"
	case "ara":
		return "ar"
	case "hin":
		return "hi"
	case "nld":
		return "nl"
	case "swe":
		return "sv"
	case "nor":
		return "no"
	case "dan":
		return "da"
	case "fin":
		return "fi"
	case "pol":
		return "pl"
	case "tur":
		return "tr"
	case "heb":
		return "he"
	case "ces":
		return "cs"
	case "hun":
		return "hu"
	case "ron":
		return "ro"
	case "tha":
		return "th"
	case "vie":
		return "vi"
	default:
		return "en"
	}
}

func scoreFallback(popularity, voteAverage float64) float64 {
	if popularity > 0 {
		return popularity
	}
	if voteAverage > 0 {
		return voteAverage
	}
	return 0
}
