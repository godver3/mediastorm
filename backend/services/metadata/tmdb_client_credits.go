package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"novastream/models"
)

// fetchCollectionDetails retrieves details of a movie collection from TMDB
// including all movies in the collection
func (c *tmdbClient) fetchCollectionDetails(ctx context.Context, collectionID int64) (*models.CollectionDetails, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, "collection", fmt.Sprintf("%d", collectionID))
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	q.Set("api_key", c.apiKey)
	if lang := strings.TrimSpace(c.language); lang != "" {
		q.Set("language", normalizeLanguage(lang))
	} else {
		q.Set("language", "en-US")
	}
	req.URL.RawQuery = q.Encode()

	resp, err := doRedacted(c.httpc, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("tmdb collection details failed: %s", resp.Status)
	}

	var collection struct {
		ID           int64  `json:"id"`
		Name         string `json:"name"`
		Overview     string `json:"overview"`
		PosterPath   string `json:"poster_path"`
		BackdropPath string `json:"backdrop_path"`
		Parts        []struct {
			ID           int64   `json:"id"`
			Title        string  `json:"title"`
			Overview     string  `json:"overview"`
			PosterPath   string  `json:"poster_path"`
			BackdropPath string  `json:"backdrop_path"`
			ReleaseDate  string  `json:"release_date"`
			Popularity   float64 `json:"popularity"`
		} `json:"parts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&collection); err != nil {
		return nil, err
	}

	details := &models.CollectionDetails{
		ID:       collection.ID,
		Name:     collection.Name,
		Overview: collection.Overview,
	}
	if poster := buildTMDBImage(collection.PosterPath, tmdbPosterSize, "poster"); poster != nil {
		details.Poster = poster
	}
	if backdrop := buildTMDBImage(collection.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
		details.Backdrop = backdrop
	}

	// Convert parts to Title slice, sorted by release date
	details.Movies = make([]models.Title, 0, len(collection.Parts))
	for _, part := range collection.Parts {
		title := models.Title{
			ID:        fmt.Sprintf("tmdb:movie:%d", part.ID),
			Name:      part.Title,
			Overview:  part.Overview,
			MediaType: "movie",
			TMDBID:    part.ID,
		}
		if year := parseTMDBYear(part.ReleaseDate, ""); year != 0 {
			title.Year = year
		}
		title.Status = models.MovieReleaseStatusFromReleaseDate(part.ReleaseDate)
		title.ReleaseDate = models.NormalizeReleaseDate(part.ReleaseDate)
		if poster := buildTMDBImage(part.PosterPath, tmdbPosterSize, "poster"); poster != nil {
			title.Poster = poster
		}
		if backdrop := buildTMDBImage(part.BackdropPath, tmdbBackdropSize, "backdrop"); backdrop != nil {
			title.Backdrop = backdrop
		}
		title.Popularity = part.Popularity
		details.Movies = append(details.Movies, title)
	}

	// Sort movies by year (release date)
	sort.Slice(details.Movies, func(i, j int) bool {
		return details.Movies[i].Year < details.Movies[j].Year
	})

	return details, nil
}

// tmdbCastLimit caps how many billed cast members a title carries. TMDB
// returns the full (often 100+) list; details pages show a scrolling row.
const tmdbCastLimit = 30

// legacyTMDBCastLimit is the cap credits were cached under before
// tmdbCastLimit was raised; entries holding exactly that many are refreshed.
const legacyTMDBCastLimit = 8

// Crew kept per title: the jobs clients show as directors, writers and
// producers, at most tmdbCrewPerJob per job and tmdbCrewLimit in all.
const (
	tmdbCrewLimit  = 20
	tmdbCrewPerJob = 5
)

// tmdbCrewJobs are the crew jobs kept (TMDB job titles).
var tmdbCrewJobs = map[string]bool{
	"Director": true, "Screenplay": true, "Writer": true, "Story": true,
	"Teleplay": true, "Novel": true, "Producer": true, "Executive Producer": true,
}

// crewCollector keeps the wanted crew in TMDB's order, without repeats.
type crewCollector struct {
	members []models.CrewMember
	seen    map[string]bool
	perJob  map[string]int
}

func newCrewCollector() *crewCollector {
	// Members is never nil: an empty list marks credits fetched with crew.
	return &crewCollector{members: []models.CrewMember{}, seen: map[string]bool{}, perJob: map[string]int{}}
}

func (c *crewCollector) add(id int64, name, job, department, profilePath string) {
	name, job = strings.TrimSpace(name), strings.TrimSpace(job)
	key := fmt.Sprintf("%d|%s", id, job)
	if id <= 0 || name == "" || !tmdbCrewJobs[job] || c.seen[key] || c.perJob[job] >= tmdbCrewPerJob || len(c.members) >= tmdbCrewLimit {
		return
	}
	c.seen[key] = true
	c.perJob[job]++
	member := models.CrewMember{ID: id, Name: name, Job: job, Department: strings.TrimSpace(department)}
	if profilePath != "" {
		member.ProfilePath = profilePath
		member.ProfileURL = fmt.Sprintf("%s/%s%s", tmdbImageBaseURL, tmdbProfileSize, profilePath)
	}
	c.members = append(c.members, member)
}

// fetchCredits retrieves cast information from TMDB for movies or TV shows,
// returning the top tmdbCastLimit billed cast members with profile images.
func (c *tmdbClient) fetchCredits(ctx context.Context, mediaType string, tmdbID int64) (*models.Credits, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	// Map "series" to "tv" for TMDB API
	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}

	// For TV shows, use aggregate_credits to get all appearances across seasons
	// For movies, use regular credits
	if apiMediaType == "tv" {
		return c.fetchTVCredits(ctx, tmdbID)
	}
	return c.fetchMovieCredits(ctx, tmdbID)
}

func (c *tmdbClient) fetchMovieCredits(ctx context.Context, tmdbID int64) (*models.Credits, error) {
	endpoint, err := url.JoinPath(tmdbBaseURL, "movie", fmt.Sprintf("%d", tmdbID), "credits")
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint = endpoint + "&language=" + normalizeLanguage(lang)
	}

	var payload tmdbCreditsResponse
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb credits for movie/%d failed: %w", tmdbID, err)
	}

	maxCast := tmdbCastLimit
	if len(payload.Cast) < maxCast {
		maxCast = len(payload.Cast)
	}

	cast := make([]models.CastMember, 0, maxCast)
	for i := 0; i < maxCast; i++ {
		cm := payload.Cast[i]
		member := models.CastMember{
			ID:        cm.ID,
			Name:      strings.TrimSpace(cm.Name),
			Character: strings.TrimSpace(cm.Character),
			Order:     cm.Order,
		}
		if cm.ProfilePath != "" {
			member.ProfilePath = cm.ProfilePath
			member.ProfileURL = fmt.Sprintf("%s/%s%s", tmdbImageBaseURL, tmdbProfileSize, cm.ProfilePath)
		}
		cast = append(cast, member)
	}

	crew := newCrewCollector()
	for _, cm := range payload.Crew {
		crew.add(cm.ID, cm.Name, cm.Job, cm.Department, cm.ProfilePath)
	}
	return &models.Credits{Cast: cast, Crew: crew.members}, nil
}

func (c *tmdbClient) fetchTVCredits(ctx context.Context, tmdbID int64) (*models.Credits, error) {
	endpoint, err := url.JoinPath(tmdbBaseURL, "tv", fmt.Sprintf("%d", tmdbID), "aggregate_credits")
	if err != nil {
		return nil, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey
	if lang := strings.TrimSpace(c.language); lang != "" {
		endpoint = endpoint + "&language=" + normalizeLanguage(lang)
	}

	var payload tmdbAggregateCreditsResponse
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb aggregate_credits for tv/%d failed: %w", tmdbID, err)
	}

	maxCast := tmdbCastLimit
	if len(payload.Cast) < maxCast {
		maxCast = len(payload.Cast)
	}

	cast := make([]models.CastMember, 0, maxCast)
	for i := 0; i < maxCast; i++ {
		cm := payload.Cast[i]
		// Get primary character from roles (first one with most episodes)
		character := ""
		if len(cm.Roles) > 0 {
			character = strings.TrimSpace(cm.Roles[0].Character)
		}
		member := models.CastMember{
			ID:        cm.ID,
			Name:      strings.TrimSpace(cm.Name),
			Character: character,
			Order:     cm.Order,
		}
		if cm.ProfilePath != "" {
			member.ProfilePath = cm.ProfilePath
			member.ProfileURL = fmt.Sprintf("%s/%s%s", tmdbImageBaseURL, tmdbProfileSize, cm.ProfilePath)
		}
		cast = append(cast, member)
	}

	// A series credits a director or writer per episode; the most credited
	// come first.
	sort.SliceStable(payload.Crew, func(i, j int) bool { return payload.Crew[i].TotalEpisodeCount > payload.Crew[j].TotalEpisodeCount })
	crew := newCrewCollector()
	for _, cm := range payload.Crew {
		for _, job := range cm.Jobs {
			crew.add(cm.ID, cm.Name, job.Job, cm.Department, cm.ProfilePath)
		}
	}
	return &models.Credits{Cast: cast, Crew: crew.members}, nil
}

// fetchTVShowTotalEpisodes fetches the total number of episodes for a TV show (cached)
func (c *tmdbClient) fetchTVShowTotalEpisodes(ctx context.Context, tmdbID int64) (int, error) {
	if !c.isConfigured() {
		return 0, errors.New("tmdb api key not configured")
	}

	// Check cache first
	cacheKey := fmt.Sprintf("tv:%d:episode_count", tmdbID)
	if c.cache != nil {
		var cached int
		if ok, _ := c.cache.get(cacheKey, &cached); ok {
			return cached, nil
		}
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, "tv", fmt.Sprintf("%d", tmdbID))
	if err != nil {
		return 0, err
	}
	endpoint = endpoint + "?api_key=" + c.apiKey

	var payload struct {
		NumberOfEpisodes int `json:"number_of_episodes"`
	}
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return 0, fmt.Errorf("tmdb tv/%d failed: %w", tmdbID, err)
	}

	// Cache the result
	if c.cache != nil && payload.NumberOfEpisodes > 0 {
		c.cache.set(cacheKey, payload.NumberOfEpisodes)
	}

	return payload.NumberOfEpisodes, nil
}

// movieReleaseDatesResult contains releases and the US certification
type movieReleaseDatesResult struct {
	Releases      []models.Release
	Certification string // US MPAA rating (G, PG, PG-13, R, NC-17)
}

func (c *tmdbClient) movieReleaseDatesWithCert(ctx context.Context, tmdbID int64) (*movieReleaseDatesResult, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, "movie", fmt.Sprintf("%d", tmdbID), "release_dates")
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	q.Set("api_key", c.apiKey)
	req.URL.RawQuery = q.Encode()

	var payload tmdbReleaseDatesResponse
	if err := c.doGET(ctx, req.URL.String(), &payload); err != nil {
		return nil, err
	}
	return parseTMDBMovieReleases(payload), nil
}

func parseTMDBMovieReleases(payload tmdbReleaseDatesResponse) *movieReleaseDatesResult {
	now := time.Now()
	releases := make([]models.Release, 0, 8)
	var usCertification string

	for _, country := range payload.Results {
		countryCode := strings.TrimSpace(country.ISO31661)

		// Extract US certification (prefer theatrical releases for rating)
		// A placeholder like "NR" on one release must not mask a real rating
		// (e.g. "G") on another: kids filters can't rank "NR" and block it.
		if countryCode == "US" && (usCertification == "" || isUnratedCertification(usCertification)) {
			for _, entry := range country.ReleaseDates {
				cert := strings.TrimSpace(entry.Certification)
				if cert == "" {
					continue
				}
				if usCertification == "" || (isUnratedCertification(usCertification) && !isUnratedCertification(cert)) {
					usCertification = cert
				}
				if !isUnratedCertification(usCertification) {
					break
				}
			}
		}

		for _, entry := range country.ReleaseDates {
			releaseType := mapTMDBReleaseType(entry.Type)
			if releaseType == "" {
				continue
			}
			date := strings.TrimSpace(entry.ReleaseDate)
			released := false
			if t, err := time.Parse(time.RFC3339, date); err == nil {
				released = !t.After(now)
			} else if len(date) >= 10 {
				if t, err := time.Parse("2006-01-02", date[:10]); err == nil {
					released = !t.After(now)
				}
			}
			note := strings.TrimSpace(entry.Note)
			if note == "" && releaseType == "theatricalLimited" {
				note = "Limited"
			}
			releases = append(releases, models.Release{
				Type:     releaseType,
				Date:     date,
				Country:  countryCode,
				Note:     note,
				Source:   "tmdb",
				Released: released,
			})
		}
	}

	return &movieReleaseDatesResult{
		Releases:      releases,
		Certification: usCertification,
	}
}
