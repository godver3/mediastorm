package debrid

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/apiusage"
	"novastream/internal/mediaresolve"
	"novastream/models"
)

const (
	zileanTimeout = 10 * time.Second
)

// ZileanScraper queries Zilean's DMM filtered API for torrent releases.
type ZileanScraper struct {
	name       string // User-configured name for display
	baseURL    string
	httpClient *http.Client
}

// NewZileanScraper constructs a Zilean scraper with the given URL.
// The name parameter is the user-configured display name (empty falls back to "Zilean").
func NewZileanScraper(baseURL, name string, client *http.Client) *ZileanScraper {
	if client == nil {
		client = &http.Client{Timeout: zileanTimeout}
	}
	// Normalize URL - remove trailing slash
	baseURL = strings.TrimRight(baseURL, "/")
	return &ZileanScraper{
		name:       strings.TrimSpace(name),
		baseURL:    baseURL,
		httpClient: client,
	}
}

func (z *ZileanScraper) Name() string {
	if z.name != "" {
		return z.name
	}
	return "Zilean"
}

// stringOrArray is a custom type that can unmarshal both string and []string from JSON
type stringOrArray []string

// UnmarshalJSON implements custom unmarshaling for stringOrArray
func (sa *stringOrArray) UnmarshalJSON(data []byte) error {
	// Try to unmarshal as array first
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*sa = arr
		return nil
	}

	// Try to unmarshal as string
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		if str != "" {
			*sa = []string{str}
		} else {
			*sa = []string{}
		}
		return nil
	}

	// If both fail, return empty array
	*sa = []string{}
	return nil
}

// flexibleInt64 is a custom type that can unmarshal both string and int64 from JSON
type flexibleInt64 int64

// UnmarshalJSON implements custom unmarshaling for flexibleInt64
func (fi *flexibleInt64) UnmarshalJSON(data []byte) error {
	// Try to unmarshal as int64 first
	var i int64
	if err := json.Unmarshal(data, &i); err == nil {
		*fi = flexibleInt64(i)
		return nil
	}

	// Try to unmarshal as string and parse
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		if str == "" {
			*fi = 0
			return nil
		}
		parsed, err := strconv.ParseInt(str, 10, 64)
		if err == nil {
			*fi = flexibleInt64(parsed)
			return nil
		}
	}

	// If both fail, return 0
	*fi = 0
	return nil
}

// zileanItem represents a single result from Zilean's API
type zileanItem struct {
	RawTitle   string        `json:"raw_title"`
	Size       flexibleInt64 `json:"size"`
	InfoHash   string        `json:"info_hash"`
	Resolution string        `json:"resolution"`
	Quality    string        `json:"quality"`
	Codec      *string       `json:"codec"`     // Can be null or string
	Audio      []string      `json:"audio"`     // Always array
	Channels   []string      `json:"channels"`  // Always array
	HDR        []string      `json:"hdr"`       // Always array
	Languages  []string      `json:"languages"` // Always array
	Year       int           `json:"year"`
	Season     int           `json:"season"`
	Episode    int           `json:"episode"`
	IMDBID     string        `json:"imdb_id"`
	Category   string        `json:"category"`
	Container  string        `json:"container"`
	IngestedAt string        `json:"ingested_at"`
}

func (z *ZileanScraper) Search(ctx context.Context, req SearchRequest) ([]ScrapeResult, error) {
	cleanTitle := strings.TrimSpace(req.Parsed.Title)
	if cleanTitle == "" {
		return nil, nil
	}

	log.Printf("[zilean] Search called with Query=%q, ParsedTitle=%q, Season=%d, Episode=%d, Year=%d, MediaType=%s, IsDaily=%v, TargetAirDate=%q",
		req.Query, cleanTitle, req.Parsed.Season, req.Parsed.Episode, req.Parsed.Year, req.Parsed.MediaType, req.IsDaily, req.TargetAirDate)

	var results []ScrapeResult
	var err error

	// For daily shows, search adjacent episodes (N-1, N, N+1) and filter by date
	// This handles TMDB/TVDB episode numbering offset
	isDailySearch := req.IsDaily && req.Parsed.MediaType == MediaTypeSeries && req.Parsed.Season > 0 && req.Parsed.Episode > 0 && req.TargetAirDate != ""
	if isDailySearch {
		results, err = z.searchDailyTV(ctx, cleanTitle, req.Parsed.Season, req.Parsed.Episode, req.TargetAirDate, req.IMDBID)
	} else if req.Parsed.MediaType == MediaTypeSeries && req.Parsed.Season > 0 && req.Parsed.Episode > 0 {
		// TV show search: title + season + episode
		results, err = z.searchTV(ctx, cleanTitle, req.Parsed.Season, req.Parsed.Episode, false, req.IMDBID)
		if err == nil && len(results) == 0 && req.EpisodeReleased {
			log.Printf("[zilean] Exact episode search returned no results for %q S%02dE%02d; retrying season-only search",
				cleanTitle, req.Parsed.Season, req.Parsed.Episode)
			results, err = z.searchTV(ctx, cleanTitle, req.Parsed.Season, req.Parsed.Episode, true, req.IMDBID)
		}
	} else if req.Parsed.MediaType == MediaTypeMovie || req.Parsed.Year > 0 {
		// Movie search: title + year
		results, err = z.searchMovie(ctx, cleanTitle, req.Parsed.Year, req.IMDBID)
	} else {
		// Generic search - just title
		log.Printf("[zilean] MediaType unknown, performing generic search for %q", cleanTitle)
		results, err = z.searchGeneric(ctx, cleanTitle, req.IMDBID)
	}

	if err != nil {
		return nil, err
	}

	// Limit results
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = 50
	}
	if len(results) > maxResults {
		results = results[:maxResults]
	}

	log.Printf("[zilean] Returning %d results for %q", len(results), cleanTitle)
	return results, nil
}

// searchMovie performs a movie search with title and year.
func (z *ZileanScraper) searchMovie(ctx context.Context, title string, year int, imdbID string) ([]ScrapeResult, error) {
	params := url.Values{}
	params.Set("Query", title)
	if year > 0 {
		params.Set("Year", strconv.Itoa(year))
	}
	setZileanIMDBID(params, imdbID)

	log.Printf("[zilean] Movie search: Query=%q, Year=%d, imdbConstrained=%v", title, year, strings.TrimSpace(imdbID) != "")
	results, err := z.fetchResults(ctx, params)
	if err != nil || len(results) > 0 || strings.TrimSpace(imdbID) == "" {
		return results, err
	}
	// Localized releases may have no IMDb association in Zilean. Retain the
	// exact title/year query when retrying; downstream title filters still apply.
	params.Del("ImdbId")
	log.Printf("[zilean] No IMDb-constrained movie results for %q; retrying title/year without IMDb constraint", title)
	results, err = z.fetchResults(ctx, params)
	if err != nil {
		return nil, err
	}
	compatible := results[:0]
	for _, result := range results {
		if result.MetaID != "" && !strings.EqualFold(strings.TrimSpace(result.MetaID), strings.TrimSpace(imdbID)) {
			continue
		}
		compatible = append(compatible, result)
	}
	log.Printf("[zilean] Title/year fallback for %q returned %d compatible result(s)", title, len(compatible))
	return compatible, nil
}

// searchTV performs a TV search with title, season, and episode.
func (z *ZileanScraper) searchTV(ctx context.Context, title string, season, episode int, multi bool, imdbID string) ([]ScrapeResult, error) {
	params := url.Values{}
	params.Set("Query", title)

	if season > 0 {
		params.Set("Season", strconv.Itoa(season))
	}

	if episode > 0 && !multi {
		params.Set("Episode", strconv.Itoa(episode))
	}
	setZileanIMDBID(params, imdbID)

	log.Printf("[zilean] TV search: Query=%q, Season=%d, Episode=%d, Multi=%v", title, season, episode, multi)
	return z.fetchResults(ctx, params)
}

// searchDailyTV searches adjacent episodes for daily shows and filters by date.
// This handles TMDB/TVDB episode numbering offset by trying N-1, N, N+1.
func (z *ZileanScraper) searchDailyTV(ctx context.Context, title string, season, episode int, targetAirDate, imdbID string) ([]ScrapeResult, error) {
	log.Printf("[zilean] Daily show detected, will try E%d, E%d, E%d for target date %s",
		episode-1, episode, episode+1, targetAirDate)

	// Try episodes N-1, N, N+1 (TMDB may have ±1 episode offset from TVDB)
	episodesToSearch := []int{}
	if episode > 1 {
		episodesToSearch = append(episodesToSearch, episode-1)
	}
	episodesToSearch = append(episodesToSearch, episode)
	episodesToSearch = append(episodesToSearch, episode+1)

	var allResults []ScrapeResult
	seen := make(map[string]struct{})

	for _, ep := range episodesToSearch {
		params := url.Values{}
		params.Set("Query", title)
		params.Set("Season", strconv.Itoa(season))
		setZileanIMDBID(params, imdbID)
		params.Set("Episode", strconv.Itoa(ep))

		log.Printf("[zilean] Daily TV search: Query=%q, Season=%d, Episode=%d (target date: %s)", title, season, ep, targetAirDate)
		results, err := z.fetchResults(ctx, params)
		if err != nil {
			log.Printf("[zilean] Error searching E%d: %v", ep, err)
			continue
		}

		// Filter results by target air date
		var dateMatchResults []ScrapeResult
		foundCorrectDate := false
		for _, result := range results {
			// Deduplicate by infohash
			infoHash := strings.ToLower(result.InfoHash)
			if _, exists := seen[infoHash]; exists {
				continue
			}
			seen[infoHash] = struct{}{}

			// Accept if the result matches the target air date (date-named
			// talk shows) OR the primary target episode's SxxExx code
			// (S/E-named releases like SNL). Neighbor probes parse to a
			// different episode and are rejected.
			if mediaresolve.CandidateMatchesDailyDate(result.Title, targetAirDate, 0) ||
				mediaresolve.CandidateMatchesEpisode(result.Title, mediaresolve.EpisodeCode{Season: season, Episode: episode}) {
				foundCorrectDate = true
				dateMatchResults = append(dateMatchResults, result)
			}
		}

		allResults = append(allResults, dateMatchResults...)

		// If we found results with the correct date, stop searching
		if foundCorrectDate {
			log.Printf("[zilean] Found %d results matching target date %s at episode %d, stopping search",
				len(dateMatchResults), targetAirDate, ep)
			break
		}
	}

	return allResults, nil
}

// searchGeneric performs a basic text search.
func (z *ZileanScraper) searchGeneric(ctx context.Context, query, imdbID string) ([]ScrapeResult, error) {
	params := url.Values{}
	params.Set("Query", query)
	setZileanIMDBID(params, imdbID)

	log.Printf("[zilean] Generic search: Query=%q", query)
	return z.fetchResults(ctx, params)
}

func setZileanIMDBID(params url.Values, imdbID string) {
	if imdbID = strings.TrimSpace(imdbID); imdbID != "" {
		params.Set("ImdbId", imdbID)
	}
}

// fetchResults makes the API request and parses the JSON response.
func (z *ZileanScraper) fetchResults(ctx context.Context, params url.Values) ([]ScrapeResult, error) {
	apiURL := fmt.Sprintf("%s/dmm/filtered?%s", z.baseURL, params.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	resp, err := apiusage.Do(z.httpClient, z.Name(), "DMM filtered search", req)
	if err != nil {
		return nil, fmt.Errorf("zilean request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("zilean returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	return z.parseResponse(body)
}

// parseResponse parses the Zilean JSON response into ScrapeResults.
func (z *ZileanScraper) parseResponse(body []byte) ([]ScrapeResult, error) {
	var items []zileanItem
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("parse JSON: %w", err)
	}

	var results []ScrapeResult
	seen := make(map[string]struct{})
	filteredNoHash := 0

	for _, item := range items {
		infoHash := strings.ToLower(strings.TrimSpace(item.InfoHash))

		// Skip items without info hash
		if infoHash == "" {
			filteredNoHash++
			log.Printf("[zilean] Skipping result without info_hash: %s", item.RawTitle)
			continue
		}

		// Deduplicate by infohash
		if _, exists := seen[infoHash]; exists {
			continue
		}
		seen[infoHash] = struct{}{}

		// Build magnet link
		magnet := buildMagnetFromHash(infoHash, item.RawTitle)

		// Convert size to bytes (Zilean returns bytes)
		sizeBytes := int64(item.Size)

		// Normalize resolution
		resolution := normalizeResolution(item.Resolution)

		// Build attributes map with all available metadata
		attrs := map[string]string{
			"scraper":   "zilean",
			"raw_title": item.RawTitle,
			"label":     item.RawTitle,
		}

		if item.Quality != "" {
			attrs["quality"] = item.Quality
		}
		if item.Codec != nil && *item.Codec != "" {
			attrs["codec"] = *item.Codec
		}
		if len(item.Audio) > 0 {
			attrs["audio"] = strings.Join(item.Audio, ",")
		}
		if len(item.Channels) > 0 {
			attrs["channels"] = strings.Join(item.Channels, ",")
		}
		if item.Container != "" {
			attrs["container"] = item.Container
		}
		if item.Category != "" {
			attrs["category"] = item.Category
		}
		if item.IMDBID != "" {
			attrs["imdb_id"] = item.IMDBID
		}
		if len(item.HDR) > 0 {
			attrs["hdr"] = strings.Join(item.HDR, ",")
		}
		if item.Year > 0 {
			attrs["year"] = strconv.Itoa(item.Year)
		}
		if item.Season > 0 {
			attrs["season"] = strconv.Itoa(item.Season)
		}
		if item.Episode > 0 {
			attrs["episode"] = strconv.Itoa(item.Episode)
		}
		if resolution != "" {
			attrs["resolution"] = resolution
		}
		if len(item.Languages) > 0 {
			attrs["languages"] = strings.Join(item.Languages, ",")
		}

		// Zilean does not expose the tracker publication time, but its
		// ingestion timestamp precisely records when the release became
		// available to this source.
		published := parseScraperPublishDate(item.IngestedAt)
		result := ScrapeResult{
			Title:       item.RawTitle,
			Indexer:     z.Name(),
			Magnet:      magnet,
			InfoHash:    infoHash,
			FileIndex:   -1, // Zilean doesn't provide file index
			SizeBytes:   sizeBytes,
			PublishDate: published,
			Seeders:     0, // Zilean doesn't provide seeder info
			Provider:    z.Name(),
			Languages:   item.Languages,
			Resolution:  resolution,
			MetaName:    item.RawTitle,
			MetaID:      item.IMDBID,
			Source:      z.Name(),
			ServiceType: models.ServiceTypeDebrid,
			Attributes:  attrs,
		}

		results = append(results, result)
	}

	if filteredNoHash > 0 {
		log.Printf("[zilean] Filtering summary: total=%d, parsed=%d, no_hash=%d",
			len(items), len(results), filteredNoHash)
	}

	// Sort results by size (highest to lowest)
	sort.Slice(results, func(i, j int) bool {
		return results[i].SizeBytes > results[j].SizeBytes
	})

	return results, nil
}
