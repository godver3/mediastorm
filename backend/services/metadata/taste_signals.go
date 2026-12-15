package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"

	"novastream/models"
)

// TasteRef is a named TMDB entity (genre or person) a title carries.
type TasteRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// TasteCandidate is one of TMDB's audience-based recommendations for a title,
// with the genre IDs the plain Title model does not carry.
type TasteCandidate struct {
	Title     models.Title `json:"title"`
	GenreIDs  []int64      `json:"genreIds,omitempty"`
	Vote      float64      `json:"vote,omitempty"`
	VoteCount int          `json:"voteCount,omitempty"`
}

// TasteSignals is what one watched title says about a viewer's taste: its
// genres, keywords, lead cast and directors/creators, plus TMDB's
// /recommendations for it (built from what audiences watch together, which
// reaches further than genre matching).
type TasteSignals struct {
	MediaType       string           `json:"mediaType"`
	TMDBID          int64            `json:"tmdbId"`
	Name            string           `json:"name"`
	Genres          []TasteRef       `json:"genres,omitempty"`
	KeywordIDs      []int64          `json:"keywordIds,omitempty"`
	Cast            []TasteRef       `json:"cast,omitempty"`
	Directors       []TasteRef       `json:"directors,omitempty"`
	Language        string           `json:"language,omitempty"`
	Year            int              `json:"year,omitempty"`
	Recommendations []TasteCandidate `json:"recommendations,omitempty"`
}

const tasteSignalsCastLimit = 5

// TasteSignals loads a title's taste signals in one cached TMDB request.
func (s *Service) TasteSignals(ctx context.Context, mediaType string, tmdbID int64) (TasteSignals, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return TasteSignals{}, errors.New("tmdb client not configured")
	}
	if tmdbID <= 0 {
		return TasteSignals{}, errors.New("tmdb id required")
	}
	normalizedType := "series"
	if strings.EqualFold(strings.TrimSpace(mediaType), "movie") {
		normalizedType = "movie"
	}
	cacheID := cacheKey("taste", "signals", "v1", normalizedType, fmt.Sprintf("%d", tmdbID), strings.TrimSpace(s.client.language))
	var cached TasteSignals
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		return cached, nil
	}
	signals, err := s.tmdb.fetchTasteSignals(ctx, normalizedType, tmdbID)
	if err != nil {
		return TasteSignals{}, err
	}
	if err := s.cache.set(cacheID, signals); err != nil {
		log.Printf("[metadata] failed to cache taste signals: %v", err)
	}
	return signals, nil
}

func (c *tmdbClient) fetchTasteSignals(ctx context.Context, mediaType string, tmdbID int64) (TasteSignals, error) {
	if !c.isConfigured() {
		return TasteSignals{}, errors.New("tmdb api key not configured")
	}
	apiMediaType := "tv"
	if mediaType == "movie" {
		apiMediaType = "movie"
	}
	endpoint, err := url.JoinPath(tmdbBaseURL, apiMediaType, fmt.Sprintf("%d", tmdbID))
	if err != nil {
		return TasteSignals{}, err
	}
	endpoint += "?api_key=" + c.apiKey + "&append_to_response=keywords,credits,recommendations"
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint += "&language=" + normalizeLanguage(lang)
	}
	var payload struct {
		Title            string     `json:"title"`
		Name             string     `json:"name"`
		Genres           []TasteRef `json:"genres"`
		OriginalLanguage string     `json:"original_language"`
		FirstAirDate     string     `json:"first_air_date"`
		ReleaseDate      string     `json:"release_date"`
		Keywords         struct {
			Keywords []TasteRef `json:"keywords"`
			Results  []TasteRef `json:"results"`
		} `json:"keywords"`
		Credits struct {
			Cast []struct {
				ID    int64  `json:"id"`
				Name  string `json:"name"`
				Order int    `json:"order"`
			} `json:"cast"`
			Crew []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
				Job  string `json:"job"`
			} `json:"crew"`
		} `json:"credits"`
		Recommendations tmdbSimilarResponse `json:"recommendations"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return TasteSignals{}, fmt.Errorf("tmdb taste signals for %s/%d failed: %w", apiMediaType, tmdbID, err)
	}

	signals := TasteSignals{
		MediaType: mediaType,
		TMDBID:    tmdbID,
		Name:      pickTMDBName(apiMediaType, payload.Name, payload.Title),
		Genres:    payload.Genres,
		Language:  payload.OriginalLanguage,
		Year:      parseTMDBYear(payload.ReleaseDate, payload.FirstAirDate),
	}
	for _, keyword := range append(payload.Keywords.Keywords, payload.Keywords.Results...) {
		signals.KeywordIDs = append(signals.KeywordIDs, keyword.ID)
	}
	for _, member := range payload.Credits.Cast {
		if len(signals.Cast) >= tasteSignalsCastLimit {
			break
		}
		signals.Cast = append(signals.Cast, TasteRef{ID: member.ID, Name: member.Name})
	}
	// Series creators are not "Director" credits on TMDB, so only movies
	// contribute directors (the director-credits shelf source matches them).
	if apiMediaType == "movie" {
		for _, member := range payload.Credits.Crew {
			if member.Job == "Director" {
				signals.Directors = append(signals.Directors, TasteRef{ID: member.ID, Name: member.Name})
			}
		}
	}

	results := payload.Recommendations.Results
	titles := tmdbSimilarResultsToTitles(apiMediaType, results, tmdbOriginalLanguageFilter(c.language))
	byID := make(map[int64]tmdbSimilarResult, len(results))
	for _, result := range results {
		byID[result.ID] = result
	}
	for _, title := range titles {
		result := byID[title.TMDBID]
		signals.Recommendations = append(signals.Recommendations, TasteCandidate{
			Title:     title,
			GenreIDs:  result.GenreIDs,
			Vote:      result.VoteAverage,
			VoteCount: result.VoteCount,
		})
	}
	return signals, nil
}
