package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"

	"novastream/models"
)

// fetchPersonDetails retrieves detailed information about a person from TMDB
func (c *tmdbClient) fetchPersonDetails(ctx context.Context, personID int64) (*models.Person, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, "person", fmt.Sprintf("%d", personID))
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint = endpoint + "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		ID                 int64  `json:"id"`
		Name               string `json:"name"`
		Biography          string `json:"biography"`
		Birthday           string `json:"birthday"`
		Deathday           string `json:"deathday"`
		PlaceOfBirth       string `json:"place_of_birth"`
		ProfilePath        string `json:"profile_path"`
		KnownForDepartment string `json:"known_for_department"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb person details for %d failed: %w", personID, err)
	}

	person := &models.Person{
		ID:           payload.ID,
		Name:         strings.TrimSpace(payload.Name),
		Biography:    strings.TrimSpace(payload.Biography),
		Birthday:     strings.TrimSpace(payload.Birthday),
		Deathday:     strings.TrimSpace(payload.Deathday),
		PlaceOfBirth: strings.TrimSpace(payload.PlaceOfBirth),
		KnownFor:     strings.TrimSpace(payload.KnownForDepartment),
	}
	if payload.ProfilePath != "" {
		person.ProfileURL = fmt.Sprintf("%s/%s%s", tmdbImageBaseURL, tmdbPosterSize, payload.ProfilePath)
	}

	return person, nil
}

// fetchPersonCombinedCredits retrieves all movie and TV credits for a person from TMDB
func (c *tmdbClient) fetchPersonCombinedCredits(ctx context.Context, personID int64) ([]models.Title, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, "person", fmt.Sprintf("%d", personID), "combined_credits")
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint = endpoint + "&language=" + normalizeLanguage(lang)
	}

	var payload struct {
		Cast []struct {
			ID               int64   `json:"id"`
			Title            string  `json:"title"` // Movies
			Name             string  `json:"name"`  // TV shows
			Overview         string  `json:"overview"`
			PosterPath       string  `json:"poster_path"`
			BackdropPath     string  `json:"backdrop_path"`
			MediaType        string  `json:"media_type"` // "movie" or "tv"
			ReleaseDate      string  `json:"release_date"`
			FirstAirDate     string  `json:"first_air_date"`
			Popularity       float64 `json:"popularity"`
			VoteAverage      float64 `json:"vote_average"`
			Character        string  `json:"character"`
			OriginalLanguage string  `json:"original_language"`
			Order            int     `json:"order"`         // Billing order (lower = more prominent)
			EpisodeCount     int     `json:"episode_count"` // Number of episodes (TV only)
			GenreIDs         []int   `json:"genre_ids"`     // Genre IDs (10767 = Talk Show)
		} `json:"cast"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb person combined_credits for %d failed: %w", personID, err)
	}

	// Deduplicate credits by show/movie ID - TMDB returns separate entries for different roles
	// in the same production (e.g., multiple characters in American Dad, different SNL appearances)
	type creditKey struct {
		ID        int64
		MediaType string
	}
	creditMap := make(map[creditKey]struct {
		ID               int64
		Title            string
		Name             string
		Overview         string
		PosterPath       string
		BackdropPath     string
		MediaType        string
		ReleaseDate      string
		FirstAirDate     string
		Popularity       float64
		VoteAverage      float64
		Character        string
		OriginalLanguage string
		Order            int
		EpisodeCount     int
		GenreIDs         []int
	})

	for _, credit := range payload.Cast {
		key := creditKey{ID: credit.ID, MediaType: credit.MediaType}
		if existing, ok := creditMap[key]; ok {
			// Merge: keep best order (lowest), sum episode counts, keep highest popularity
			if credit.Order < existing.Order {
				existing.Order = credit.Order
			}
			// Sum episode counts (different roles may have different episode appearances)
			existing.EpisodeCount += credit.EpisodeCount
			// Keep highest popularity
			if credit.Popularity > existing.Popularity {
				existing.Popularity = credit.Popularity
			}
			// Keep highest vote average
			if credit.VoteAverage > existing.VoteAverage {
				existing.VoteAverage = credit.VoteAverage
			}
			creditMap[key] = existing
		} else {
			creditMap[key] = struct {
				ID               int64
				Title            string
				Name             string
				Overview         string
				PosterPath       string
				BackdropPath     string
				MediaType        string
				ReleaseDate      string
				FirstAirDate     string
				Popularity       float64
				VoteAverage      float64
				Character        string
				OriginalLanguage string
				Order            int
				EpisodeCount     int
				GenreIDs         []int
			}{
				ID:               credit.ID,
				Title:            credit.Title,
				Name:             credit.Name,
				Overview:         credit.Overview,
				PosterPath:       credit.PosterPath,
				BackdropPath:     credit.BackdropPath,
				MediaType:        credit.MediaType,
				ReleaseDate:      credit.ReleaseDate,
				FirstAirDate:     credit.FirstAirDate,
				Popularity:       credit.Popularity,
				VoteAverage:      credit.VoteAverage,
				Character:        credit.Character,
				OriginalLanguage: credit.OriginalLanguage,
				Order:            credit.Order,
				EpisodeCount:     credit.EpisodeCount,
				GenreIDs:         credit.GenreIDs,
			}
		}
	}

	// Convert map back to slice for processing
	deduplicatedCast := make([]struct {
		ID               int64
		Title            string
		Name             string
		Overview         string
		PosterPath       string
		BackdropPath     string
		MediaType        string
		ReleaseDate      string
		FirstAirDate     string
		Popularity       float64
		VoteAverage      float64
		Character        string
		OriginalLanguage string
		Order            int
		EpisodeCount     int
		GenreIDs         []int
	}, 0, len(creditMap))
	for _, credit := range creditMap {
		deduplicatedCast = append(deduplicatedCast, credit)
	}
	log.Printf("[metadata] person credits deduplicated: %d -> %d entries", len(payload.Cast), len(deduplicatedCast))

	// Collect TV show IDs to fetch total episode counts
	tvShowIDs := make(map[int64]bool)
	for _, credit := range deduplicatedCast {
		if credit.MediaType == "tv" {
			tvShowIDs[credit.ID] = true
		}
	}

	// Fetch total episode counts for all TV shows in parallel
	tvEpisodeCounts := make(map[int64]int)
	if len(tvShowIDs) > 0 {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for tvID := range tvShowIDs {
			wg.Add(1)
			go func(id int64) {
				defer wg.Done()
				total, err := c.fetchTVShowTotalEpisodes(ctx, id)
				if err == nil && total > 0 {
					mu.Lock()
					tvEpisodeCounts[id] = total
					mu.Unlock()
				}
			}(tvID)
		}
		wg.Wait()
	}

	// Convert to Title slice and calculate role importance score
	titles := make([]models.Title, 0, len(deduplicatedCast))
	for _, credit := range deduplicatedCast {
		// Skip talk shows (genre 10767) - these are typically interview appearances, not acting roles
		isTalkShow := false
		for _, gid := range credit.GenreIDs {
			if gid == 10767 {
				isTalkShow = true
				break
			}
		}
		if isTalkShow {
			continue
		}

		// Determine media type and name
		mediaType := "movie"
		name := credit.Title
		if credit.MediaType == "tv" {
			mediaType = "series"
			name = credit.Name
		}

		if name == "" {
			continue // Skip entries without a name
		}

		title := models.Title{
			ID:        fmt.Sprintf("tmdb:%s:%d", credit.MediaType, credit.ID),
			Name:      name,
			Overview:  credit.Overview,
			MediaType: mediaType,
			TMDBID:    credit.ID,
			Language:  credit.OriginalLanguage,
		}
		if year := parseTMDBYear(credit.ReleaseDate, credit.FirstAirDate); year != 0 {
			title.Year = year
		}
		if mediaType == "movie" {
			title.Status = models.MovieReleaseStatusFromReleaseDate(credit.ReleaseDate)
			title.ReleaseDate = models.NormalizeReleaseDate(credit.ReleaseDate)
		} else if mediaType == "series" {
			title.Status = models.SeriesReleaseStatusFromDate(credit.FirstAirDate)
			title.ReleaseDate = models.NormalizeReleaseDate(credit.FirstAirDate)
		}
		if poster := buildTMDBImage(credit.PosterPath, tmdbPosterSize, "poster"); poster != nil {
			title.Poster = poster
		}
		if backdrop := buildTMDBImage(credit.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
			title.Backdrop = backdrop
		}

		// Get total episodes for TV shows (0 for movies)
		totalEpisodes := tvEpisodeCounts[credit.ID]

		// Calculate role importance score using hybrid algorithm
		// This considers: popularity, billing order, episode percentage (TV), and rating
		title.Popularity = calculateRoleImportance(
			credit.Popularity,
			credit.VoteAverage,
			credit.Order,
			credit.EpisodeCount,
			totalEpisodes,
			credit.MediaType == "tv",
		)

		// Debug logging for score calculation
		if credit.MediaType == "tv" {
			pct := 0.0
			if totalEpisodes > 0 {
				pct = float64(credit.EpisodeCount) / float64(totalEpisodes) * 100
			}
			log.Printf("[metadata] score: %q pop=%.1f order=%d ep=%d/%d (%.1f%%) -> %.1f",
				name, credit.Popularity, credit.Order, credit.EpisodeCount, totalEpisodes, pct, title.Popularity)
		} else {
			log.Printf("[metadata] score: %q pop=%.1f order=%d vote=%.1f -> %.1f",
				name, credit.Popularity, credit.Order, credit.VoteAverage, title.Popularity)
		}

		titles = append(titles, title)
	}

	// Sort by role importance score (highest first)
	sort.Slice(titles, func(i, j int) bool {
		return titles[i].Popularity > titles[j].Popularity
	})

	return titles, nil
}

// titleSeedInfo holds the genre IDs, keyword IDs, original language, and year
// of a title, used to build discover queries for similar content.
type titleSeedInfo struct {
	GenreIDs         []int64
	KeywordIDs       []int64
	OriginalLanguage string // ISO 639-1, e.g. "en", "ja"
	Year             int
}

// fetchTitleSeedInfo fetches genre IDs, keyword IDs, original language, and
// year for a title in one details request with keywords appended. Used by the
// custom recommendations engine.
func (c *tmdbClient) fetchTitleSeedInfo(ctx context.Context, mediaType string, tmdbID int64) (titleSeedInfo, error) {
	if !c.isConfigured() {
		return titleSeedInfo{}, errors.New("tmdb api key not configured")
	}

	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, apiMediaType, fmt.Sprintf("%d", tmdbID))
	if err != nil {
		return titleSeedInfo{}, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey + "&append_to_response=keywords"
	var payload struct {
		Genres []struct {
			ID int64 `json:"id"`
		} `json:"genres"`
		OriginalLanguage string `json:"original_language"`
		FirstAirDate     string `json:"first_air_date"`
		ReleaseDate      string `json:"release_date"`
		// TMDB nests movie keywords under "keywords" and TV keywords under "results".
		Keywords struct {
			Keywords []struct {
				ID int64 `json:"id"`
			} `json:"keywords"`
			Results []struct {
				ID int64 `json:"id"`
			} `json:"results"`
		} `json:"keywords"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return titleSeedInfo{}, fmt.Errorf("details: %w", err)
	}
	genres := make([]int64, 0, len(payload.Genres))
	for _, g := range payload.Genres {
		genres = append(genres, g.ID)
	}
	combined := append(payload.Keywords.Keywords, payload.Keywords.Results...)
	keywords := make([]int64, 0, len(combined))
	for _, k := range combined {
		keywords = append(keywords, k.ID)
	}
	return titleSeedInfo{
		GenreIDs:         genres,
		KeywordIDs:       keywords,
		OriginalLanguage: payload.OriginalLanguage,
		Year:             parseTMDBYear(payload.ReleaseDate, payload.FirstAirDate),
	}, nil
}

// discoverSimilarOpts controls optional filters for the discover query.
type discoverSimilarOpts struct {
	KeywordIDs       []int64
	OriginalLanguage string // filter to same original language (e.g. "en")
	YearFrom         int    // e.g. 1984
	YearTo           int    // e.g. 2000
}
