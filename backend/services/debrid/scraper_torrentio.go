package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"novastream/internal/apiusage"
	"novastream/internal/mediaresolve"
	"novastream/models"
)

const (
	torrentioDefaultBaseURL = "https://torrentio.strem.fun"
	cinemetaBaseURL         = "https://v3-cinemeta.strem.io"
	maxStreamsPerMeta       = 50
	maxMetasToInspect       = 3
)

// TorrentioScraper queries torrentio for releases using Cinemeta-backed metadata resolution.
type TorrentioScraper struct {
	name       string // User-configured name for display
	baseURL    string
	options    string // URL path options (e.g., "sort=qualitysize|qualityfilter=480p,scr,cam")
	httpClient *http.Client
}

// NewTorrentioScraper constructs a scraper with sane defaults.
// The name parameter is the user-configured display name (empty falls back to "torrentio").
// The options parameter is inserted between the base URL and /stream path
// (e.g., "sort=qualitysize|qualityfilter=480p,scr,cam").
// The customURL parameter overrides the default base URL (https://torrentio.strem.fun).
func NewTorrentioScraper(client *http.Client, options, name, customURL string) *TorrentioScraper {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	baseURL := torrentioDefaultBaseURL
	if u := strings.TrimSpace(customURL); u != "" {
		baseURL = strings.TrimRight(u, "/")
	}
	return &TorrentioScraper{
		name:       strings.TrimSpace(name),
		baseURL:    baseURL,
		options:    strings.TrimSpace(options),
		httpClient: client,
	}
}

func (t *TorrentioScraper) Name() string {
	if t.name != "" {
		return t.name
	}
	return "torrentio"
}

func (t *TorrentioScraper) Search(ctx context.Context, req SearchRequest) ([]ScrapeResult, error) {
	cleanTitle := strings.TrimSpace(req.Parsed.Title)
	if cleanTitle == "" && req.IMDBID == "" {
		return nil, nil
	}

	log.Printf("[torrentio] Search called with Query=%q, ParsedTitle=%q, Season=%d, Episode=%d, Year=%d, MediaType=%s, IMDBID=%q",
		req.Query, cleanTitle, req.Parsed.Season, req.Parsed.Episode, req.Parsed.Year, req.Parsed.MediaType, req.IMDBID)

	// If IMDB ID is provided, skip Cinemeta search and use it directly
	if req.IMDBID != "" {
		return t.searchByIMDBID(ctx, req)
	}

	mediaCandidates := determineMediaCandidates(req.Parsed.MediaType)

	var (
		results []ScrapeResult
		errs    []error
		seen    = make(map[string]struct{})
	)

	for _, mediaType := range mediaCandidates {
		metas, err := t.fetchCinemeta(ctx, cleanTitle, mediaType, req.Parsed.Year)
		if err != nil {
			errs = append(errs, fmt.Errorf("cinemeta %s: %w", mediaType, err))
			continue
		}
		for idx, meta := range metas {
			if idx >= maxMetasToInspect {
				break
			}
			streamID := meta.id
			if mediaType == MediaTypeSeries && req.Parsed.Season > 0 && req.Parsed.Episode > 0 {
				streamID = fmt.Sprintf("%s:%d:%d", meta.id, req.Parsed.Season, req.Parsed.Episode)
			}
			log.Printf("[torrentio] Fetching streams for meta[%d]: ID=%s, Name=%s, streamID=%s", idx, meta.id, meta.name, streamID)
			streams, err := t.fetchStreams(ctx, mediaType, streamID)
			if err != nil {
				errs = append(errs, fmt.Errorf("torrentio %s %s: %w", mediaType, streamID, err))
				continue
			}
			for _, stream := range streams {
				if stream.infoHash == "" {
					continue
				}
				guid := fmt.Sprintf("%s:%s:%d", t.Name(), strings.ToLower(stream.infoHash), stream.fileIdx)
				if _, exists := seen[guid]; exists {
					continue
				}
				seen[guid] = struct{}{}
				results = append(results, ScrapeResult{
					Title:       stream.titleText,
					Indexer:     t.Name(),
					Magnet:      buildMagnet(stream.infoHash, stream.trackers),
					InfoHash:    stream.infoHash,
					FileIndex:   stream.fileIdx,
					SizeBytes:   stream.sizeBytes,
					Seeders:     stream.seeders,
					Provider:    stream.provider,
					Languages:   stream.languages,
					Resolution:  stream.resolution,
					MetaName:    meta.name,
					MetaID:      meta.id,
					Source:      t.Name(),
					Attributes:  stream.attributes(),
					ServiceType: models.ServiceTypeDebrid,
				})
				if req.MaxResults > 0 && len(results) >= req.MaxResults {
					return results, nil
				}
				if len(results) >= maxStreamsPerMeta {
					break
				}
			}
		}
	}

	if len(results) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	return results, nil
}

func (t *TorrentioScraper) searchByIMDBID(ctx context.Context, req SearchRequest) ([]ScrapeResult, error) {
	imdbID := strings.TrimSpace(req.IMDBID)
	if imdbID == "" {
		return nil, fmt.Errorf("empty IMDB ID")
	}

	log.Printf("[torrentio] Using IMDB ID directly: %s", imdbID)

	// Determine media type from parsed query or try both
	mediaCandidates := determineMediaCandidates(req.Parsed.MediaType)

	var (
		results []ScrapeResult
		errs    []error
		seen    = make(map[string]struct{})
	)

	for _, mediaType := range mediaCandidates {
		// For daily shows, Torrentio uses TMDB episode numbering which often differs from TVDB.
		// Strategy: Try episode N-1, N, N+1 (TMDB may have ±1 episode offset from TVDB).
		// Stop as soon as we find results matching the target date.
		episodesToSearch := []int{req.Parsed.Episode}
		isDailySearch := req.IsDaily && mediaType == MediaTypeSeries && req.Parsed.Season > 0 && req.Parsed.Episode > 0 && req.TargetAirDate != ""
		if isDailySearch {
			log.Printf("[torrentio] Daily show detected, will try E%d, E%d, E%d for target date %s",
				req.Parsed.Episode-1, req.Parsed.Episode, req.Parsed.Episode+1, req.TargetAirDate)
			// Try N-1, then N, then N+1
			episodesToSearch = []int{}
			if req.Parsed.Episode > 1 {
				episodesToSearch = append(episodesToSearch, req.Parsed.Episode-1)
			}
			episodesToSearch = append(episodesToSearch, req.Parsed.Episode)
			episodesToSearch = append(episodesToSearch, req.Parsed.Episode+1)
		}

		for _, episode := range episodesToSearch {
			streamID := imdbID
			if mediaType == MediaTypeSeries && req.Parsed.Season > 0 && episode > 0 {
				streamID = fmt.Sprintf("%s:%d:%d", imdbID, req.Parsed.Season, episode)
			}

			streams, err := t.fetchStreams(ctx, mediaType, streamID)
			if err != nil {
				errs = append(errs, fmt.Errorf("torrentio %s %s: %w", mediaType, streamID, err))
				continue
			}

			var batchResults []ScrapeResult
			foundCorrectDate := false

			for _, stream := range streams {
				if stream.infoHash == "" {
					continue
				}
				guid := fmt.Sprintf("%s:%s:%d", t.Name(), strings.ToLower(stream.infoHash), stream.fileIdx)
				if _, exists := seen[guid]; exists {
					continue
				}
				seen[guid] = struct{}{}

				result := ScrapeResult{
					Title:       stream.titleText,
					Indexer:     t.Name(),
					Magnet:      buildMagnet(stream.infoHash, stream.trackers),
					InfoHash:    stream.infoHash,
					FileIndex:   stream.fileIdx,
					SizeBytes:   stream.sizeBytes,
					Seeders:     stream.seeders,
					Provider:    stream.provider,
					Languages:   stream.languages,
					Resolution:  stream.resolution,
					MetaName:    req.Parsed.Title,
					MetaID:      imdbID,
					Source:      t.Name(),
					Attributes:  stream.attributes(),
					ServiceType: models.ServiceTypeDebrid,
				}

				// For daily shows, accept the result if it matches the target
				// air date (date-named releases like talk shows) OR if its
				// SxxExx code matches the primary target episode (S/E-named
				// releases like SNL: "Saturday Night Live - S51E20 - ...").
				// The ±1 neighbor probes stay safe: neighbor titles parse to a
				// different episode and are rejected.
				if isDailySearch {
					if mediaresolve.CandidateMatchesDailyDate(stream.titleText, req.TargetAirDate, 0) ||
						mediaresolve.CandidateMatchesEpisode(stream.titleText, mediaresolve.EpisodeCode{Season: req.Parsed.Season, Episode: req.Parsed.Episode}) {
						foundCorrectDate = true
						batchResults = append(batchResults, result)
					}
					// Skip results that don't match the target date or episode
				} else {
					batchResults = append(batchResults, result)
				}
			}

			results = append(results, batchResults...)

			// For daily shows: if we found results with the correct date, stop searching
			if isDailySearch && foundCorrectDate {
				log.Printf("[torrentio] Found %d results matching target date %s at episode %d, stopping search",
					len(batchResults), req.TargetAirDate, episode)
				break
			}

			if req.MaxResults > 0 && len(results) >= req.MaxResults {
				return results, nil
			}
		}
	}

	if len(results) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	return results, nil
}

func determineMediaCandidates(inferred MediaType) []MediaType {
	switch inferred {
	case MediaTypeMovie:
		return []MediaType{MediaTypeMovie}
	case MediaTypeSeries:
		return []MediaType{MediaTypeSeries}
	default:
		return []MediaType{MediaTypeMovie, MediaTypeSeries}
	}
}

type cinemetaResponse struct {
	Metas []struct {
		ID     string `json:"id"`
		ImdbID string `json:"imdb_id"`
		Name   string `json:"name"`
		Year   string `json:"year"`
		Type   string `json:"type"`
	} `json:"metas"`
}

type cinemetaMeta struct {
	id   string
	name string
	year int
}

func (t *TorrentioScraper) fetchCinemeta(ctx context.Context, title string, mediaType MediaType, preferredYear int) ([]cinemetaMeta, error) {
	endpoint := fmt.Sprintf("%s/catalog/%s/search=%s.json", cinemetaBaseURL, mediaType, url.PathEscape(title))
	log.Printf("[torrentio] Fetching cinemeta: %s", safeURLForLog(endpoint))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	addBrowserHeaders(req)
	resp, err := apiusage.Do(t.httpClient, "Cinemeta", "Torrentio metadata search", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("cinemeta %s search returned %d: %s", mediaType, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// Read body for better error logging
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read cinemeta response: %w", err)
	}

	var payload cinemetaResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		preview := string(body)
		if len(preview) > 200 {
			preview = preview[:200] + "..."
		}
		return nil, fmt.Errorf("decode cinemeta response: %w (body preview: %s)", err, preview)
	}
	log.Printf("[torrentio] Cinemeta returned %d metas for %q", len(payload.Metas), title)

	// Build candidates with title matching scores
	type scoredMeta struct {
		meta  cinemetaMeta
		score int
	}
	var candidates []scoredMeta

	searchLower := strings.ToLower(strings.TrimSpace(title))
	for idx, meta := range payload.Metas {
		if idx < 3 {
			log.Printf("[torrentio]   Meta[%d]: ID=%s, ImdbID=%s, Name=%s, Year=%s", idx, meta.ID, meta.ImdbID, meta.Name, meta.Year)
		}
		id := strings.TrimSpace(meta.ID)
		log.Printf("[torrentio]   Processing meta[%d]: initial ID=%s, ImdbID=%s, Name=%s", idx, id, meta.ImdbID, meta.Name)
		if id == "" && strings.TrimSpace(meta.ImdbID) != "" {
			id = strings.TrimSpace(meta.ImdbID)
			log.Printf("[torrentio]   Meta[%d]: ID was empty, using ImdbID=%s", idx, id)
		}
		if id == "" {
			log.Printf("[torrentio]   Meta[%d]: skipping - no ID or ImdbID", idx)
			continue
		}
		if !strings.HasPrefix(strings.ToLower(id), "tt") && strings.TrimSpace(meta.ImdbID) != "" {
			log.Printf("[torrentio]   Meta[%d]: ID=%s doesn't start with 'tt', switching to ImdbID=%s", idx, id, meta.ImdbID)
			id = strings.TrimSpace(meta.ImdbID)
		}
		if id == "" {
			log.Printf("[torrentio]   Meta[%d]: skipping - final ID is empty", idx)
			continue
		}
		log.Printf("[torrentio]   Meta[%d]: final ID=%s for Name=%s", idx, id, meta.Name)
		year := parseYear(meta.Year)
		if preferredYear > 0 && year > 0 && abs(preferredYear-year) > 1 {
			continue
		}
		name := strings.TrimSpace(meta.Name)
		if name == "" {
			name = id
		}

		// Score based on title similarity
		nameLower := strings.ToLower(name)
		score := 0
		if nameLower == searchLower {
			score = 1000 // Exact match
		} else if strings.HasPrefix(nameLower, searchLower) {
			score = 500 // Starts with search
		} else if strings.Contains(nameLower, searchLower) {
			score = 250 // Contains search
		}

		if idx < 5 {
			log.Printf("[torrentio]   Meta[%d] scoring: Name=%q vs Search=%q => score=%d", idx, nameLower, searchLower, score)
		}

		candidates = append(candidates, scoredMeta{
			meta:  cinemetaMeta{id: id, name: name, year: year},
			score: score,
		})
	}

	// Sort by score (highest first), then by original order
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].score > candidates[j].score
	})

	// Filter out results with no match (score=0) to avoid using wrong shows
	// Only keep results that have some similarity to the search query
	filteredCandidates := make([]scoredMeta, 0, len(candidates))
	for _, c := range candidates {
		if c.score > 0 {
			filteredCandidates = append(filteredCandidates, c)
		}
	}

	// Extract sorted and filtered metas
	metas := make([]cinemetaMeta, 0, len(filteredCandidates))
	for _, c := range filteredCandidates {
		metas = append(metas, c.meta)
	}

	if len(metas) > 0 {
		log.Printf("[torrentio] Top match after scoring and filtering: %s (score=%d)", metas[0].name, filteredCandidates[0].score)
	} else if len(candidates) > 0 {
		log.Printf("[torrentio] No matches found - all %d candidates had score=0 (no similarity to %q)", len(candidates), title)
	}

	return metas, nil
}

type torrentioResponse struct {
	Streams []struct {
		Name          string                 `json:"name"`
		Title         string                 `json:"title"`
		InfoHash      string                 `json:"infoHash"`
		FileIdx       *int                   `json:"fileIdx"`
		URL           string                 `json:"url"`
		Size          interface{}            `json:"size"`
		Seeders       interface{}            `json:"seeders"`
		Tracker       interface{}            `json:"tracker"`
		Availability  string                 `json:"availability"`
		BehaviorHints map[string]interface{} `json:"behaviorHints"`
	} `json:"streams"`
}

type torrentioStream struct {
	titleText  string
	infoHash   string
	fileIdx    int
	sizeBytes  int64
	seeders    int
	provider   string
	languages  []string
	resolution string
	trackers   []string
	rawTitle   string
	name       string
}

func (s torrentioStream) attributes() map[string]string {
	attrs := map[string]string{
		"scraper":   "torrentio",
		"raw_title": s.rawTitle,
	}
	if s.provider != "" {
		attrs["tracker"] = s.provider
	}
	if s.resolution != "" {
		attrs["resolution"] = s.resolution
	}
	if s.name != "" {
		attrs["label"] = s.name
	}
	if len(s.languages) > 0 {
		attrs["languages"] = strings.Join(s.languages, ",")
	}
	return attrs
}

var (
	reSize      = regexp.MustCompile(`💾\s*([\d.,]+)\s*([KMGTP]?B)`)
	reSeeders   = regexp.MustCompile(`👤\s*(\d+)`)
	reProvider  = regexp.MustCompile(`⚙️\s*([^\n]+)`)
	reLanguages = regexp.MustCompile(`[\p{So}]{1,2}`)
)

var reInfoHash = regexp.MustCompile(`^(?i)[0-9a-f]{40}$`)

var (
	resolution2160Pattern = regexp.MustCompile(`(?i)(^|[^a-z0-9])(?:2160[pi]?|4k|uhd)([^a-z0-9]|$)`)
	resolution1080Pattern = regexp.MustCompile(`(?i)(^|[^a-z0-9])1080[pi]?([^a-z0-9]|$)`)
	resolution720Pattern  = regexp.MustCompile(`(?i)(^|[^a-z0-9])720[pi]?([^a-z0-9]|$)`)
	resolution480Pattern  = regexp.MustCompile(`(?i)(^|[^a-z0-9])480[pi]?([^a-z0-9]|$)`)
	resolutionSDPattern   = regexp.MustCompile(`(?i)(^|[^a-z0-9])sd([^a-z0-9]|$)`)
)
