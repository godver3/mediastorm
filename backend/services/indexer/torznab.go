package indexer

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
	"novastream/internal/httpheaders"
	"novastream/internal/indexerpace"
	"novastream/internal/providerbreaker"
	"novastream/internal/stealthproxy"
	"novastream/internal/urlredact"
	"novastream/models"
	"novastream/services/debrid"
)

func (s *Service) fetchTorznab(ctx context.Context, idx config.IndexerConfig, opts SearchOptions) ([]models.NZBResult, error) {
	breaker := s.providerBreaker
	if breaker == nil {
		breaker = providerbreaker.Shared()
	}
	allowed, blockedUntil, probe := breaker.Allow(idx.Name)
	if !allowed {
		return nil, fmt.Errorf("indexer %s is cooling down after rate limiting until %s", idx.Name, blockedUntil.Format(time.RFC3339))
	}

	// Stealth caps handshake: occasionally fetch the indexer's capabilities
	// through the proxy, like a real Prowlarr. Detached and throttled; it only
	// affects this search when auto-categories wait for the indexer's first
	// caps (bounded, see stealthAutoCategories).
	s.maybeStealthCapsHandshake(idx)
	// Auto-categories are resolved before the search timeout starts, so waiting
	// for the indexer's first caps does not use up the search's own budget.
	autoCategories, capsPending := "", false
	if strings.TrimSpace(idx.Categories) == "" && len(opts.Categories) == 0 && idx.StealthAutoCategoriesEnabled() {
		autoCategories, capsPending = s.stealthAutoCategories(ctx, idx, opts.MediaType)
	}

	endpoint := strings.TrimSpace(idx.URL)
	if endpoint == "" {
		breaker.ReleaseProbe(idx.Name, probe)
		return nil, fmt.Errorf("indexer %s missing url", idx.Name)
	}

	trimmed := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(strings.ToLower(trimmed), "/api") {
		endpoint = trimmed + "/api"
	} else {
		endpoint = trimmed
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		breaker.ReleaseProbe(idx.Name, probe)
		return nil, fmt.Errorf("parse indexer url: %w", err)
	}

	// Waiting for a turn does not use up the search's own timeout either.
	if err := indexerpace.Wait(ctx, u.Hostname(), indexerpace.Search); err != nil {
		breaker.ReleaseProbe(idx.Name, probe)
		return nil, fmt.Errorf("indexer %s: search not sent: %w", idx.Name, err)
	}

	apiCallNum := s.usenetAPICallCount.Add(1)
	log.Printf("[search-stats] usenet API call #%d to indexer=%q (query=%q)", apiCallNum, idx.Name, opts.Query)

	// The season fallback shares this search's timeout, except on a paced
	// indexer, where it may have to wait for a turn of its own.
	fallbackCtx := ctx
	// Apply configured search timeout to the request context
	if s.cfg != nil {
		if settings, err := s.cfg.Load(); err == nil && settings.Streaming.IndexerTimeoutSec > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(settings.Streaming.IndexerTimeoutSec*float64(time.Second)))
			defer cancel()
		}
	}
	if !indexerpace.Paced(u.Hostname()) {
		fallbackCtx = ctx
	}

	params := url.Values{}
	params.Set("apikey", idx.APIKey)
	searchType := strings.TrimSpace(opts.usenetSearchType)
	if searchType == "" {
		searchType = "search"
	}
	// Stealth movie id-search: a stealth indexer with the toggle on queries the
	// primary movie request as t=movie&imdbid (like Radarr). Needs a usable IMDb
	// id; without one it stays a free-text search so nothing breaks.
	movieIMDB := ""
	if opts.usenetPreferMovieID && idx.StealthMovieIDSearchEnabled() &&
		strings.EqualFold(strings.TrimSpace(opts.MediaType), "movie") {
		movieIMDB = newznabIMDBID(opts.IMDBID)
	}
	if movieIMDB != "" {
		searchType = "movie"
	}
	params.Set("t", searchType)
	switch {
	case searchType == "movie" && movieIMDB != "":
		params.Set("imdbid", movieIMDB)
	case opts.usenetUseID && searchType == "tvsearch":
		if opts.TVDBID > 0 {
			params.Set("tvdbid", strconv.FormatInt(opts.TVDBID, 10))
		} else if imdbID := strings.TrimSpace(opts.IMDBID); imdbID != "" {
			params.Set("imdbid", imdbID)
		}
	case strings.TrimSpace(opts.usenetTitle) != "":
		params.Set("q", sanitizeNewznabQuery(strings.TrimSpace(opts.usenetTitle)))
	case opts.Query != "":
		// Sanitize query to remove special characters that break newznab/torznab searches
		sanitizedQuery := sanitizeNewznabQuery(opts.Query)
		params.Set("q", sanitizedQuery)
		if sanitizedQuery != opts.Query {
			log.Printf("[indexer/newznab] sanitized query for %s: %q -> %q", idx.Name, opts.Query, sanitizedQuery)
		}
	}
	if season := strings.TrimSpace(opts.usenetSeason); season != "" {
		params.Set("season", season)
	}
	if episode := strings.TrimSpace(opts.usenetEpisode); episode != "" {
		params.Set("ep", episode)
	}
	// Categories: indexer-specific if configured, else the caller's, else — for a
	// stealth indexer with auto-categories on — the indexer's top-level
	// categories for the media type (from its caps, else the standard Newznab
	// parent), since Radarr/Sonarr always scope by category and an uncategorised
	// search is a mediastorm tell.
	if cats := strings.TrimSpace(idx.Categories); cats != "" {
		params.Set("cat", cats)
		log.Printf("[indexer/newznab] using configured categories for %s: %s", idx.Name, cats)
	} else if len(opts.Categories) > 0 {
		params.Set("cat", strings.Join(opts.Categories, ","))
	} else if autoCategories != "" {
		params.Set("cat", autoCategories)
	}

	searchURL := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: path.Join(u.Path, "")}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL.String(), nil)
	if err != nil {
		breaker.ReleaseProbe(idx.Name, probe)
		return nil, err
	}
	httpheaders.SetIndexerSearchHeaders(req, idx.UserAgent)
	req.URL.RawQuery = params.Encode()

	// Kill switch: an opted-in indexer must never reach the indexer directly. The
	// opt-in is taken from idx (authoritative), not re-derived from a name lookup
	// that could resolve to the wrong entry or fail open when settings cannot be
	// read. If the request cannot be routed through the stealth proxy, fail the
	// search rather than leaking mediastorm's own fingerprint.
	if idx.StealthProxy {
		if err := stealthproxy.Rewrite(req, s.stealthProxyEndpoint()); err != nil {
			breaker.ReleaseProbe(idx.Name, probe)
			return nil, fmt.Errorf("indexer %s: stealth proxy required but request could not be routed: %w", idx.Name, err)
		}
	}

	resp, err := apiusage.Do(s.httpc, idx.Name, "Newznab search", req)
	if err != nil {
		breaker.ReleaseProbe(idx.Name, probe)
		// The request URL carries the indexer API key; keep it out of logs.
		return nil, urlredact.Error(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if resp.StatusCode == http.StatusTooManyRequests {
			until := indexerpace.RecordRateLimit(breaker, idx.Name, u.Hostname(), resp.Header)
			log.Printf("[provider-breaker] opened provider=%q after search 429 until=%s", idx.Name, until.Format(time.RFC3339))
		} else {
			breaker.ReleaseProbe(idx.Name, probe)
		}
		return nil, fmt.Errorf("torznab %s search failed: %s: %s", idx.Name, resp.Status, strings.TrimSpace(string(body)))
	}

	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		breaker.ReleaseProbe(idx.Name, probe)
		return nil, err
	}

	// Sanitize malformed XML: escape unescaped ampersands that break strict XML parsers.
	// Some indexers (especially via NZBHydra2) return titles like "Tom & Jerry" instead of "Tom &amp; Jerry".
	sanitized, fixCount := sanitizeXMLAmpersands(buf)
	if fixCount > 0 {
		log.Printf("[indexer/torznab] sanitized %d unescaped ampersand(s) in XML response from %s", fixCount, idx.Name)
	}

	// Newznab/torznab report bad API keys, exhausted limits, etc. as an
	// HTTP 200 <error> document; surface its message instead of a generic
	// "not an RSS feed" error.
	if msg, isErr := ParseNewznabError(sanitized); isErr {
		if NewznabErrorTripsBreaker(sanitized) {
			until := breaker.RecordRateLimit(idx.Name, 0)
			log.Printf("[provider-breaker] opened provider=%q after newznab API error until=%s", idx.Name, until.Format(time.RFC3339))
		} else {
			breaker.ReleaseProbe(idx.Name, probe)
		}
		log.Printf("[indexer/newznab] %s returned an API error: %s", idx.Name, msg)
		return nil, fmt.Errorf("indexer %s returned an error: %s", idx.Name, msg)
	}

	breaker.RecordSuccess(idx.Name, probe)

	var feed rssFeed
	if err := xml.Unmarshal(sanitized, &feed); err != nil {
		log.Printf("[indexer/newznab] invalid RSS feed from %s: %v", idx.Name, err)
		return nil, fmt.Errorf("indexer %s did not return a Newznab RSS feed; check that its URL points to the Newznab API endpoint: %w", idx.Name, err)
	}
	if feed.Channel == nil {
		return nil, fmt.Errorf("indexer %s did not return a Newznab RSS feed; check that its URL points to the Newznab API endpoint", idx.Name)
	}

	results := make([]models.NZBResult, 0, len(feed.Channel.Items))
	for _, item := range feed.Channel.Items {
		attrs := feedAttributes(item)

		size := parseSize(attrs["size"], item.Enclosure.Length)
		published := parsePubDate(item.PubDate)

		// Torznab indexers serve torrents that go through debrid, not usenet
		svcType := models.ServiceTypeUnknown
		if strings.EqualFold(strings.TrimSpace(idx.Type), "torznab") {
			svcType = models.ServiceTypeDebrid
		}

		result := models.NZBResult{
			Title:       item.Title,
			Indexer:     idx.Name,
			GUID:        item.GUID,
			Link:        item.Link,
			DownloadURL: pickDownloadURL(item, attrs),
			SizeBytes:   size,
			PublishDate: published,
			Categories:  dedupe(append([]string{}, item.Categories...)),
			Attributes:  attrs,
			ServiceType: svcType,
		}
		results = append(results, result)
	}
	if capsPending {
		// Searched with the standard parent because the indexer's first caps
		// were not in yet: cached only briefly, so the next search uses them.
		markSearchIncomplete(results)
	}

	if len(results) == 0 && opts.EpisodeReleased && !opts.disableSeasonFallback {
		parsed := debrid.ParseQueryWithYear(opts.Query, opts.Year)
		if parsed.Season > 0 && parsed.Episode > 0 &&
			(strings.EqualFold(strings.TrimSpace(opts.MediaType), "series") || parsed.MediaType == debrid.MediaTypeSeries) {
			fallbackOpts := opts
			fallbackOpts.Query = fmt.Sprintf("%s S%02d", parsed.Title, parsed.Season)
			// The fallback query has no episode component, but clear this flag as
			// an explicit recursion guard if parsing rules change later.
			fallbackOpts.EpisodeReleased = false
			log.Printf("[indexer/torznab] %s returned no results for %q; retrying released episode with season query %q",
				idx.Name, opts.Query, fallbackOpts.Query)
			return s.searchTorznab(fallbackCtx, idx, fallbackOpts)
		}
	}

	return results, nil
}

func pickDownloadURL(item rssItem, attrs map[string]string) string {
	if item.Enclosure.URL != "" {
		return item.Enclosure.URL
	}
	if link, ok := attrs["magneturl"]; ok {
		return link
	}
	return item.Link
}

func parseSize(attrSize, enclosureLength string) int64 {
	if attrSize != "" {
		if v, err := strconv.ParseInt(attrSize, 10, 64); err == nil {
			return v
		}
	}
	if enclosureLength != "" {
		if v, err := strconv.ParseInt(enclosureLength, 10, 64); err == nil {
			return v
		}
	}
	return 0
}

func parsePubDate(pubDate string) time.Time {
	layouts := []string{time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822, time.RFC3339}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, pubDate); err == nil {
			return t
		}
	}
	return time.Time{}
}

func dedupe(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		normalized := strings.TrimSpace(item)
		if normalized == "" {
			continue
		}
		key := strings.ToLower(normalized)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, normalized)
	}
	return out
}

// extractResolutionFromResult extracts resolution from an NZBResult.
// It first checks the "resolution" attribute (set by scrapers like AIOStreams),
// then falls back to parsing the title.
func extractResolutionFromResult(result models.NZBResult) int {
	// First check the resolution attribute (set by AIOStreams and other scrapers)
	if resAttr := result.Attributes["resolution"]; resAttr != "" {
		res := parseResolutionString(resAttr)
		if res > 0 {
			return res
		}
	}
	// Fall back to extracting from title
	return extractResolution(result.Title)
}

// parseResolutionString converts a resolution string like "2160p", "1080p", "4K" to a numeric value.
func parseResolutionString(res string) int {
	switch {
	case resolution2160Pattern.MatchString(res):
		return 2160
	case resolution1080Pattern.MatchString(res):
		return 1080
	case resolution720Pattern.MatchString(res):
		return 720
	case resolution576Pattern.MatchString(res):
		return 576
	case resolution480Pattern.MatchString(res):
		return 480
	default:
		return 0
	}
}

// extractResolution extracts resolution from the title using simple regex patterns.
// Returns a numeric value representing resolution priority (higher is better).
// Common resolutions: 2160p/4K (2160), 1080p (1080), 720p (720), 480p (480), etc.
func extractResolution(title string) int {
	// Check for 4K/UHD (highest priority)
	if resolution2160Pattern.MatchString(title) {
		return 2160
	}
	// Check for 1080p
	if resolution1080Pattern.MatchString(title) {
		return 1080
	}
	// Check for 720p
	if resolution720Pattern.MatchString(title) {
		return 720
	}
	// Check for 576p (PAL)
	if resolution576Pattern.MatchString(title) {
		return 576
	}
	// Check for 480p (NTSC)
	if resolution480Pattern.MatchString(title) {
		return 480
	}

	// Default (no resolution detected)
	return 0
}

func shouldBypassAIOStreamsRanking(settings config.Settings, overrides effectiveOverrides, includeUsenet bool) bool {
	return models.BoolVal(overrides.BypassFilteringForAIOStreamsOnly, false) &&
		debrid.IsOnlyAIOStreamsEnabled(settings.TorrentScrapers) &&
		(!includeUsenet || !debrid.HasEnabledUsenetIndexer(settings.Indexers))
}

// markRankingBypassed flags a result so consumers know mediastorm did not score/rank it
// (an external scraper such as AIOStreams provided the ordering). The TotalScore on these
// results is meaningless (always 0), so UIs should hide it rather than display "Score 0".
func markRankingBypassed(r models.NZBResult) models.NZBResult {
	if r.Attributes == nil {
		r.Attributes = map[string]string{}
	}
	r.Attributes["ranking_bypassed"] = "true"
	return r
}
