package metadata

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"

	"novastream/models"
)

func (s *Service) resolveSeriesTVDBID(ctx context.Context, req models.SeriesDetailsQuery) (int64, error) {
	req = normalizeSeriesDetailsQueryIDs(req)

	// Fast path: if we already have the TVDB ID, return it
	if req.TVDBID > 0 {
		return req.TVDBID, nil
	}

	if id := parseTVDBIDFromTitleID(req.TitleID); id > 0 {
		return id, nil
	}

	name := strings.TrimSpace(req.Name)
	if name == "" && req.TMDBID <= 0 {
		return 0, fmt.Errorf("series name required to resolve tvdb id")
	}

	// Deduplicate concurrent requests for the same series
	requestKey := cacheKey("resolve", "series", name, fmt.Sprintf("%d", req.Year), fmt.Sprintf("%d", req.TMDBID), strings.TrimSpace(req.IMDBID))

	s.inflightMu.Lock()
	if inflight, exists := s.inflightRequests[requestKey]; exists {
		// Another request is already in flight for this series
		s.inflightMu.Unlock()
		log.Printf("[metadata] waiting for inflight tvdb id resolution name=%q year=%d", name, req.Year)
		inflight.wg.Wait()
		return inflight.result, inflight.err
	}

	// Create a new inflight request
	inflight := &inflightRequest{}
	inflight.wg.Add(1)
	s.inflightRequests[requestKey] = inflight
	s.inflightMu.Unlock()

	// Perform the actual resolution
	id, err := s.resolveSeriesTVDBIDActual(ctx, req)

	// Store the result and signal completion
	inflight.result = id
	inflight.err = err
	inflight.wg.Done()

	// Clean up the inflight request
	s.inflightMu.Lock()
	delete(s.inflightRequests, requestKey)
	s.inflightMu.Unlock()

	return id, err
}

func (s *Service) cachedTVDBSeriesID(req models.SeriesDetailsQuery) int64 {
	if req.TVDBID > 0 {
		return req.TVDBID
	}
	if id := parseTVDBIDFromTitleID(req.TitleID); id > 0 {
		return id
	}
	if req.TMDBID <= 0 || s == nil || s.cache == nil {
		return 0
	}
	var tvdbID int64
	if ok, _ := s.cache.get(seriesTVDBResolutionCacheKey(req.TMDBID), &tvdbID); ok && tvdbID > 0 {
		return tvdbID
	}
	return 0
}

// tryFallbackSeriesTVDBID is called when a TVDB series fetch returns 404 (stub
// or deleted entry). It re-resolves through TVDB search, bypassing the
// TMDB-derived mapping: TMDB's external_ids can keep pointing at a TVDB record
// that was deleted or merged (e.g. TMDB 296286 → dead TVDB 465973), so reusing
// it would just return the same dead ID. Search drops the year constraint so it
// can also find a parent series (e.g. "Company Retreat" → "Jury Duty" S2).
// Returns 0 if no fallback found.
func (s *Service) tryFallbackSeriesTVDBID(ctx context.Context, req models.SeriesDetailsQuery, failedID int64) int64 {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return 0
	}

	// Check if we've already resolved this failed ID
	fallbackKey := cacheKey("tvdb", "series-fallback", "v2", strconv.FormatInt(failedID, 10))
	var cachedFallback int64
	if ok, _ := s.cache.get(fallbackKey, &cachedFallback); ok {
		if cachedFallback > 0 {
			log.Printf("[metadata] tvdb series fallback cache hit: %d → %d for %q", failedID, cachedFallback, name)
		}
		return cachedFallback
	}

	log.Printf("[metadata] tvdb series %d returned 404, searching by name %q (no year constraint)", failedID, name)
	fallbackReq := req
	fallbackReq.TVDBID = 0
	fallbackReq.Year = 0
	if strings.TrimSpace(fallbackReq.IMDBID) == "" && fallbackReq.TMDBID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		// An IMDB remote-id search is the most precise way to find the live
		// TVDB record, so borrow the IMDB ID from TMDB when the caller lacks it.
		if title, err := s.tmdb.seriesDetails(ctx, fallbackReq.TMDBID); err == nil && title != nil {
			fallbackReq.IMDBID = strings.TrimSpace(title.IMDBID)
		}
	}
	altID, exactMatch, altErr := s.searchSeriesTVDBID(fallbackReq, failedID)
	if altErr == nil && altID > 0 && altID != failedID {
		log.Printf("[metadata] tvdb 404 fallback: resolved %q to tvdbId=%d (was %d)", name, altID, failedID)
		_ = s.cache.set(fallbackKey, altID)
		if exactMatch && req.TMDBID > 0 {
			// Repoint the TMDB→TVDB mapping so later lookups skip the dead ID.
			// Only remote-id matches qualify; a loose name match must not
			// overwrite the authoritative mapping.
			resolveKey := seriesTVDBResolutionCacheKey(req.TMDBID)
			var cachedID int64
			if ok, _ := s.cache.get(resolveKey, &cachedID); !ok || cachedID == failedID {
				_ = s.cache.set(resolveKey, altID)
			}
		}
		return altID
	}

	// Cache the miss so we don't retry
	_ = s.cache.set(fallbackKey, int64(0))
	return 0
}

func (s *Service) resolveSeriesTVDBIDActual(ctx context.Context, req models.SeriesDetailsQuery) (int64, error) {
	name := strings.TrimSpace(req.Name)

	// Check if we have a cached TMDB→TVDB ID mapping
	if req.TMDBID > 0 {
		cacheID := seriesTVDBResolutionCacheKey(req.TMDBID)
		var cachedTVDBID int64
		if ok, _ := s.cache.get(cacheID, &cachedTVDBID); ok && cachedTVDBID > 0 {
			log.Printf("[metadata] tmdb→tvdb resolution cache hit tmdbId=%d → tvdbId=%d for series %q", req.TMDBID, cachedTVDBID, name)
			return cachedTVDBID, nil
		}
		missingKey := missingTMDBSeriesCacheKey(req.TMDBID)
		var knownMissing bool
		missingCached, _ := s.cache.get(missingKey, &knownMissing)
		if missingCached && knownMissing {
			log.Printf("[metadata] TMDB missing-series cache hit tmdbId=%d", req.TMDBID)
		} else if s.tmdb != nil && s.tmdb.isConfigured() {
			title, err := s.tmdb.seriesDetails(ctx, req.TMDBID)
			if err == nil && title != nil {
				if title.TVDBID > 0 {
					log.Printf("[metadata] resolved tvdb id %d via TMDB external_ids tmdbId=%d for series %q", title.TVDBID, req.TMDBID, name)
					_ = s.cache.set(cacheID, title.TVDBID)
					return title.TVDBID, nil
				}
				// A successful TMDB lookup with no TVDB external ID is authoritative:
				// the title may deliberately have no standalone TVDB series (for
				// example Animaniacs 2020). A name search can select an unrelated
				// same-year title and poison the provider mapping cache.
				return 0, fmt.Errorf("tmdb series %d has no tvdb external id", req.TMDBID)
			}
			if err != nil {
				log.Printf("[metadata] TMDB external id lookup failed tmdbId=%d err=%v", req.TMDBID, err)
				if isTMDBNotFound(err) {
					_ = s.cache.set(missingKey, true)
				}
			}
		}
	}
	id, _, err := s.searchSeriesTVDBID(req, 0)
	return id, err
}

// searchSeriesTVDBID resolves a series TVDB ID via TVDB search, preferring
// exact TMDB/IMDB remote-id matches over language-ranked name matches.
// excludeID (when > 0) is skipped, e.g. a TVDB ID that just returned 404.
func (s *Service) searchSeriesTVDBID(req models.SeriesDetailsQuery, excludeID int64) (id int64, exactMatch bool, err error) {
	name := strings.TrimSpace(req.Name)
	if !s.client.isConfigured() {
		return 0, false, fmt.Errorf("tvdb api key not configured")
	}
	if name == "" {
		return 0, false, fmt.Errorf("series name required to resolve tvdb id")
	}

	var results []tvdbSearchResult
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		results, err = s.searchTVDBSeries(name, 0, imdbID)
		if err != nil {
			log.Printf("[metadata] tvdb imdb series search failed imdbId=%s name=%q err=%v", imdbID, name, err)
		}
		results = excludeTVDBSearchResult(results, excludeID)
	}
	if len(results) == 0 {
		results, err = s.searchTVDBSeries(name, req.Year, "")
		results = excludeTVDBSearchResult(results, excludeID)
	}
	if err != nil {
		return 0, false, err
	}

	// If we have a TMDB ID, try to match it exactly first
	if req.TMDBID > 0 {
		tmdbIDStr := fmt.Sprintf("%d", req.TMDBID)
		for _, result := range results {
			if strings.TrimSpace(result.TVDBID) == "" {
				continue
			}
			// Check if this result has matching TMDB ID in remote_ids
			for _, remote := range result.RemoteIDs {
				if strings.Contains(strings.ToLower(remote.SourceName), "themoviedb") ||
					strings.Contains(strings.ToLower(remote.SourceName), "tmdb") {
					if strings.TrimSpace(remote.ID) == tmdbIDStr {
						// Found exact TMDB match!
						id, err := strconv.ParseInt(strings.TrimSpace(result.TVDBID), 10, 64)
						if err == nil {
							log.Printf("[metadata] resolved tvdb id %d via tmdb match tmdbId=%d for series %q", id, req.TMDBID, name)
							// Cache the TMDB→TVDB ID mapping
							cacheID := seriesTVDBResolutionCacheKey(req.TMDBID)
							_ = s.cache.set(cacheID, id)
							return id, true, nil
						}
					}
				}
			}
		}
	}

	// If we have an IMDB ID, try to match it exactly via remote_ids
	if imdbID := strings.TrimSpace(req.IMDBID); imdbID != "" {
		for _, result := range results {
			if strings.TrimSpace(result.TVDBID) == "" {
				continue
			}
			for _, remote := range result.RemoteIDs {
				sourceLower := strings.ToLower(remote.SourceName)
				if strings.Contains(sourceLower, "imdb") {
					if strings.TrimSpace(remote.ID) == imdbID {
						id, err := strconv.ParseInt(strings.TrimSpace(result.TVDBID), 10, 64)
						if err == nil {
							log.Printf("[metadata] resolved tvdb id %d via imdb match imdbId=%s for series %q", id, imdbID, name)
							return id, true, nil
						}
					}
				}
			}
		}
	}

	// Filter results to prefer English or original language versions
	// Avoid foreign dubs (Italian, Spanish, French, etc.)
	var englishResults, originalResults, otherResults []tvdbSearchResult
	// Temporarily disabled to allow all language content
	// excludedLanguages := map[string]bool{
	// 	"ita": true, "spa": true, "fra": true, "deu": true, "por": true,
	// 	"tur": true, "pol": true, "rus": true, "ara": true, "kor": true,
	// 	"zho": true, "hin": true, "tha": true, "vie": true,
	// }

	for _, result := range results {
		if strings.TrimSpace(result.TVDBID) == "" {
			continue
		}

		lang := strings.ToLower(strings.TrimSpace(result.PrimaryLanguage))

		// Skip known foreign dubs
		// Temporarily disabled
		// if excludedLanguages[lang] {
		// 	continue
		// }

		// Categorize by language preference
		if lang == "eng" {
			englishResults = append(englishResults, result)
		} else if lang == "jpn" {
			// Japanese is often the original for anime
			originalResults = append(originalResults, result)
		} else {
			otherResults = append(otherResults, result)
		}
	}

	// Try English first, then original language, then any other
	for _, resultSet := range [][]tvdbSearchResult{englishResults, originalResults, otherResults} {
		if len(resultSet) > 0 {
			result := resultSet[0]
			id, err := strconv.ParseInt(strings.TrimSpace(result.TVDBID), 10, 64)
			if err != nil {
				continue
			}
			log.Printf("[metadata] resolved tvdb id %d with language=%q for series %q", id, result.PrimaryLanguage, name)

			return id, false, nil
		}
	}

	return 0, false, fmt.Errorf("no tvdb match found for %q", name)
}

func excludeTVDBSearchResult(results []tvdbSearchResult, excludeID int64) []tvdbSearchResult {
	if excludeID <= 0 || len(results) == 0 {
		return results
	}
	excluded := strconv.FormatInt(excludeID, 10)
	filtered := make([]tvdbSearchResult, 0, len(results))
	for _, result := range results {
		if strings.TrimSpace(result.TVDBID) != excluded {
			filtered = append(filtered, result)
		}
	}
	return filtered
}

func seriesTVDBResolutionCacheKey(tmdbID int64) string {
	// v2 invalidates legacy name-derived mappings that could associate an
	// authoritative TMDB title with an unrelated TVDB search result.
	return cacheKey("tvdb", "resolve", "tmdb", "v2", fmt.Sprintf("%d", tmdbID))
}

func missingTMDBSeriesCacheKey(tmdbID int64) string {
	return cacheKey("tmdb", "missing", "series", "v1", fmt.Sprintf("%d", tmdbID))
}

func seriesTMDBIDMismatch(title models.Title, requestedTMDBID int64) bool {
	return requestedTMDBID > 0 && title.TMDBID > 0 && title.TMDBID != requestedTMDBID
}

// seriesProviderMismatch reports whether TVDB series details describe a
// different show than the requested TMDB entry. TVDB sometimes keeps as one
// series what TMDB splits in two: The Great British Bake Off is TVDB 184871
// (all seasons), but TMDB 34549 (BBC years) and 87012 (Channel 4 years), and
// TVDB links back only to 87012. When the requested TMDB entry itself names
// this TVDB series, the TVDB data is the right show (and the numbering stored
// in watch history), so a differing TMDB back-link is not a mismatch.
func (s *Service) seriesProviderMismatch(ctx context.Context, title models.Title, tvdbID, requestedTMDBID int64) bool {
	if !seriesTMDBIDMismatch(title, requestedTMDBID) {
		return false
	}
	if tvdbID > 0 && s.tmdb != nil && s.tmdb.isConfigured() {
		if tmdbTitle, err := s.tmdb.seriesDetails(ctx, requestedTMDBID); err == nil && tmdbTitle != nil && tmdbTitle.TVDBID == tvdbID {
			log.Printf("[metadata] tmdb %d links to tvdb %d, which links back to tmdb %d; keeping TVDB details",
				requestedTMDBID, tvdbID, title.TMDBID)
			return false
		}
	}
	return true
}

func normalizeSeriesDetailsQueryIDs(req models.SeriesDetailsQuery) models.SeriesDetailsQuery {
	if req.TMDBID == 0 {
		req.TMDBID = parseTMDBIDFromTitleID(req.TitleID)
	}
	if req.TVDBID == 0 {
		req.TVDBID = parseTVDBIDFromTitleID(req.TitleID)
	}
	return req
}

func parseTVDBIDFromTitleID(titleID string) int64 {
	trimmed := strings.TrimSpace(titleID)
	if trimmed == "" {
		return 0
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "tvdb:") {
		parts := strings.Split(trimmed, ":")
		if len(parts) > 0 {
			candidate := strings.TrimSpace(parts[len(parts)-1])
			if id, err := strconv.ParseInt(candidate, 10, 64); err == nil {
				return id
			}
		}
	}

	if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return id
	}

	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func normalizeTVDBImageURL(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		return trimmed
	}
	if strings.HasPrefix(trimmed, "//") {
		return "https:" + trimmed
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "artworks.thetvdb.com") {
		return "https://" + strings.TrimPrefix(trimmed, "//")
	}
	if strings.Contains(lower, "thetvdb.com") {
		return "https://" + strings.TrimPrefix(trimmed, "//")
	}
	if strings.HasPrefix(trimmed, "/") {
		return tvdbArtworkBaseURL + trimmed
	}
	return tvdbArtworkBaseURL + "/" + strings.TrimPrefix(trimmed, "/")
}
