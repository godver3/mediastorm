package debrid

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/internal/apiusage"
)

// JackettScraper queries Jackett's Torznab API for torrent releases.
type JackettScraper struct {
	name       string // User-configured name for display
	baseURL    string
	apiURL     string
	apiKey     string
	httpClient *http.Client
	source     string
}

// NewJackettScraper constructs a Jackett scraper with the given URL and API key.
// The name parameter is the user-configured display name (empty falls back to "Jackett").
func NewJackettScraper(baseURL, apiKey, name string, client *http.Client) *JackettScraper {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	// Normalize URL - remove trailing slash
	baseURL = strings.TrimRight(baseURL, "/")
	return &JackettScraper{
		name:       strings.TrimSpace(name),
		baseURL:    baseURL,
		apiKey:     apiKey,
		httpClient: client,
		source:     "Jackett",
	}
}

// NewProwlarrScraper constructs a scraper for a single Prowlarr Torznab endpoint.
// baseURL should be the per-indexer Torznab URL copied from Prowlarr, usually /{id}/api.
func NewProwlarrScraper(baseURL, apiKey, name string, client *http.Client) *JackettScraper {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	apiURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if apiURL != "" && !strings.HasSuffix(strings.ToLower(apiURL), "/api") {
		apiURL += "/api"
	}
	return &JackettScraper{
		name:       strings.TrimSpace(name),
		apiURL:     apiURL,
		apiKey:     apiKey,
		httpClient: client,
		source:     "Prowlarr",
	}
}

func (j *JackettScraper) Name() string {
	if j.name != "" {
		return j.name
	}
	if j.source != "" {
		return j.source
	}
	return "Jackett"
}

// torznabRSS represents the Torznab RSS response structure.
type torznabRSS struct {
	XMLName xml.Name       `xml:"rss"`
	Channel torznabChannel `xml:"channel"`
}

type torznabChannel struct {
	Items []torznabItem `xml:"item"`
}

type torznabItem struct {
	Title     string           `xml:"title"`
	GUID      string           `xml:"guid"`
	Link      string           `xml:"link"`
	Size      int64            `xml:"size"`
	PubDate   string           `xml:"pubDate"`
	Enclosure torznabEnclosure `xml:"enclosure"`
	Attrs     []torznabAttr    `xml:"attr"`
}

type torznabEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type torznabAttr struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

func (j *JackettScraper) Search(ctx context.Context, req SearchRequest) ([]ScrapeResult, error) {
	cleanTitle := strings.TrimSpace(req.Parsed.Title)
	if cleanTitle == "" {
		return nil, nil
	}

	log.Printf("[%s] Search called with Query=%q, ParsedTitle=%q, Season=%d, Episode=%d, Year=%d, MediaType=%s, IsDaily=%v, TargetAirDate=%q",
		strings.ToLower(j.Name()), req.Query, cleanTitle, req.Parsed.Season, req.Parsed.Episode, req.Parsed.Year, req.Parsed.MediaType, req.IsDaily, req.TargetAirDate)

	var results []ScrapeResult
	var err error

	if req.IsDaily && req.TargetAirDate != "" {
		// Daily show search: try both naming conventions and merge.
		// Some scene releases use date format ("Title.2026.05.16.Guest.mkv"),
		// while others (e.g. SNL) use S##E## + guest ("Title.S51E20.Guest.mkv").
		// Searching only by date misses the S/E-named releases entirely.
		results, err = j.searchDailyTV(ctx, cleanTitle, req.TargetAirDate)
		if err == nil && req.Parsed.Season > 0 && req.Parsed.Episode > 0 {
			seResults, seErr := j.searchTV(ctx, cleanTitle, req.Parsed.Season, req.Parsed.Episode)
			if seErr == nil {
				results = mergeScrapeResults(results, seResults)
			}
		}
	} else if req.Parsed.MediaType == MediaTypeSeries && req.Parsed.Season > 0 && req.Parsed.Episode > 0 {
		// TV show search: title + SxxExx
		results, err = j.searchTV(ctx, cleanTitle, req.Parsed.Season, req.Parsed.Episode)
		if err == nil && len(results) == 0 && req.EpisodeReleased {
			log.Printf("[%s] Exact episode search returned no results for %q S%02dE%02d; retrying season-only search",
				strings.ToLower(j.Name()), cleanTitle, req.Parsed.Season, req.Parsed.Episode)
			results, err = j.searchTVSeason(ctx, cleanTitle, req.Parsed.Season)
		}
	} else if req.Parsed.MediaType == MediaTypeMovie || req.Parsed.Year > 0 {
		if eventQuery := SportsEventSearchQuery(cleanTitle); eventQuery != "" {
			results, err = j.searchGeneric(ctx, eventQuery)
			if err == nil && len(results) > 0 {
				log.Printf("[%s] Sports event generic search returned %d results for %q", strings.ToLower(j.Name()), len(results), eventQuery)
			} else {
				log.Printf("[%s] Sports event generic search for %q returned %d results, falling back to movie search", strings.ToLower(j.Name()), eventQuery, len(results))
				results, err = j.searchMovie(ctx, cleanTitle, req.Parsed.Year)
			}
		} else {
			results, err = j.searchMovie(ctx, cleanTitle, req.Parsed.Year)
		}
	} else {
		// Generic search - try both approaches
		log.Printf("[jackett] MediaType unknown, performing generic search for %q", cleanTitle)
		results, err = j.searchGeneric(ctx, cleanTitle)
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

	log.Printf("[%s] Returning %d results for %q", strings.ToLower(j.Name()), len(results), cleanTitle)
	return results, nil
}

// mergeScrapeResults appends src onto dst, skipping duplicates. Results are
// deduplicated by infohash when available, otherwise by torrent URL or title.
func mergeScrapeResults(dst, src []ScrapeResult) []ScrapeResult {
	seen := make(map[string]struct{}, len(dst)+len(src))
	key := func(r ScrapeResult) string {
		switch {
		case r.InfoHash != "":
			return "h:" + strings.ToLower(r.InfoHash)
		case r.TorrentURL != "":
			return "u:" + r.TorrentURL
		default:
			return "t:" + strings.ToLower(r.Title)
		}
	}
	for _, r := range dst {
		seen[key(r)] = struct{}{}
	}
	for _, r := range src {
		k := key(r)
		if _, exists := seen[k]; exists {
			continue
		}
		seen[k] = struct{}{}
		dst = append(dst, r)
	}
	return dst
}

func SportsEventSearchQuery(title string) string {
	normalized := strings.TrimSpace(strings.ReplaceAll(title, "：", ":"))
	upper := strings.ToUpper(normalized)
	if !strings.HasPrefix(upper, "UFC ") {
		return ""
	}

	rest := strings.TrimSpace(normalized[4:])
	if rest == "" {
		return ""
	}

	var digits strings.Builder
	for _, r := range rest {
		if r < '0' || r > '9' {
			break
		}
		digits.WriteRune(r)
	}
	if digits.Len() == 0 {
		return ""
	}

	return "UFC " + digits.String()
}

// searchMovie performs a movie search using t=movie with title and year.
func (j *JackettScraper) searchMovie(ctx context.Context, title string, year int) ([]ScrapeResult, error) {
	params := url.Values{}
	params.Set("apikey", j.apiKey)
	params.Set("t", "movie")

	// Construct query: "title year" for better matching
	query := title
	if year > 0 {
		query = fmt.Sprintf("%s %d", title, year)
	}
	params.Set("q", query)

	log.Printf("[jackett] Movie search: q=%q", query)
	return j.fetchResults(ctx, params)
}

// searchTV performs a TV search using t=tvsearch with title, season, and episode.
func (j *JackettScraper) searchTV(ctx context.Context, title string, season, episode int) ([]ScrapeResult, error) {
	params := url.Values{}
	params.Set("apikey", j.apiKey)
	params.Set("t", "tvsearch")
	params.Set("q", title)
	params.Set("season", strconv.Itoa(season))
	params.Set("ep", strconv.Itoa(episode))

	log.Printf("[jackett] TV search: q=%q, season=%d, ep=%d", title, season, episode)
	return j.fetchResults(ctx, params)
}

// searchTVSeason performs a season-scoped TV search. It is used only when an
// aired episode's exact search returns nothing, allowing season and complete
// series packs to be discovered without broadening successful searches.
func (j *JackettScraper) searchTVSeason(ctx context.Context, title string, season int) ([]ScrapeResult, error) {
	params := url.Values{}
	params.Set("apikey", j.apiKey)
	params.Set("t", "tvsearch")
	params.Set("q", title)
	params.Set("season", strconv.Itoa(season))

	log.Printf("[jackett] Season fallback search: q=%q, season=%d", title, season)
	return j.fetchResults(ctx, params)
}

// searchDailyTV performs a date-based search for daily shows (talk shows, news, etc.)
// Uses generic text search with date format since scene releases use "Title.YYYY.MM.DD" naming.
func (j *JackettScraper) searchDailyTV(ctx context.Context, title string, airDate string) ([]ScrapeResult, error) {
	parsedDate, err := time.Parse("2006-01-02", strings.TrimSpace(airDate))
	if err != nil {
		log.Printf("[jackett] Invalid air date format %q, falling back to generic search", airDate)
		return j.searchGeneric(ctx, title)
	}

	queries := []string{
		fmt.Sprintf("%s %s", title, parsedDate.Format("2006.01.02")),
		fmt.Sprintf("%s %s %s %d", title, OrdinalDay(parsedDate.Day()), parsedDate.Format("Jan"), parsedDate.Year()),
		fmt.Sprintf("%s %d %s %d", title, parsedDate.Day(), parsedDate.Format("Jan"), parsedDate.Year()),
	}

	var merged []ScrapeResult
	for _, query := range queries {
		params := url.Values{}
		params.Set("apikey", j.apiKey)
		params.Set("t", "search") // Date releases need generic text search, not tvsearch.
		params.Set("q", query)

		log.Printf("[jackett] Daily TV search: q=%q (airDate=%s)", query, airDate)
		results, fetchErr := j.fetchResults(ctx, params)
		if fetchErr != nil {
			return merged, fetchErr
		}
		merged = mergeScrapeResults(merged, results)
	}
	return merged, nil
}

func OrdinalDay(day int) string {
	suffix := "th"
	if day%100 < 11 || day%100 > 13 {
		switch day % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("%d%s", day, suffix)
}

// searchGeneric performs a basic text search.
func (j *JackettScraper) searchGeneric(ctx context.Context, query string) ([]ScrapeResult, error) {
	params := url.Values{}
	params.Set("apikey", j.apiKey)
	params.Set("t", "search")
	params.Set("q", query)

	log.Printf("[jackett] Generic search: q=%q", query)
	return j.fetchResults(ctx, params)
}

// fetchResults makes the API request and parses the Torznab XML response.
func (j *JackettScraper) fetchResults(ctx context.Context, params url.Values) ([]ScrapeResult, error) {
	apiURL := j.buildAPIURL(params)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := apiusage.Do(j.httpClient, j.Name(), "Torznab search", req)
	if err != nil {
		return nil, fmt.Errorf("jackett request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("jackett returned status %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	return j.parseResponse(body)
}

func (j *JackettScraper) buildAPIURL(params url.Values) string {
	endpoint := strings.TrimRight(strings.TrimSpace(j.apiURL), "/")
	if endpoint == "" {
		endpoint = fmt.Sprintf("%s/api/v2.0/indexers/all/results/torznab/api", strings.TrimRight(j.baseURL, "/"))
	}
	if params == nil {
		return endpoint
	}
	if strings.Contains(endpoint, "?") {
		return endpoint + "&" + params.Encode()
	}
	return endpoint + "?" + params.Encode()
}
