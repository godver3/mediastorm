package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"novastream/models"
)

type tvdbRemoteIDResult struct {
	Series *tvdbRemoteIDBaseRecord `json:"series,omitempty"`
	Movie  *tvdbRemoteIDBaseRecord `json:"movie,omitempty"`
}

// searchTVDBByIMDBID resolves an IMDb ID through TVDB's /search/remoteid and
// returns the record of the requested type ("movie" or "series") in search
// result form. Lookups are cached per IMDb ID for both types, and misses for
// tvdbEmptySearchTTL. ok=false means the caller should fall back to a title
// search (unknown ID, no record of that type, or a request error).
func (s *Service) searchTVDBByIMDBID(imdbID, recordType string) ([]tvdbSearchResult, bool) {
	imdbID = strings.ToLower(strings.TrimSpace(imdbID))
	if !imdbIDPattern.MatchString(imdbID) || s.client == nil || !s.client.isConfigured() {
		return nil, false
	}
	cacheID := cacheKey("tvdb", "remoteid", "v1", imdbID)
	emptyCacheID := cacheKey("tvdb", "remoteid", "empty", "v1", imdbID)
	var records []tvdbRemoteIDResult
	if ok, _ := s.cache.get(cacheID, &records); !ok {
		var empty bool
		if ok, _ := s.cache.getWithMaxAge(emptyCacheID, &empty, tvdbEmptySearchTTL); ok && empty {
			return nil, false
		}
		var resp struct {
			Data []tvdbRemoteIDResult `json:"data"`
		}
		err := s.client.doGET("https://api4.thetvdb.com/v4/search/remoteid/"+url.PathEscape(imdbID), nil, &resp)
		if err != nil && !strings.Contains(err.Error(), "failed: 404") {
			log.Printf("[tvdb] remote id lookup failed imdbId=%s: %v", imdbID, err)
			return nil, false
		}
		records = resp.Data
		if len(records) == 0 {
			_ = s.cache.set(emptyCacheID, true)
			return nil, false
		}
		_ = s.cache.set(cacheID, records)
	}
	for _, record := range records {
		base := record.Movie
		if recordType == "series" {
			base = record.Series
		}
		if base == nil || base.ID <= 0 {
			continue
		}
		result := tvdbSearchResult{
			ObjectID:        fmt.Sprintf("%s-%d", recordType, base.ID),
			Name:            base.Name,
			Overview:        base.Overview,
			Year:            base.Year,
			TVDBID:          strconv.FormatInt(base.ID, 10),
			ImageURL:        base.Image,
			Status:          base.Status.Name,
			PrimaryLanguage: base.OriginalLanguage,
		}
		// The record was matched by this ID; title matchers accept it by IMDb.
		result.RemoteIDs = append(result.RemoteIDs, struct {
			ID         string `json:"id"`
			Type       int    `json:"type"`
			SourceName string `json:"sourceName"`
		}{ID: imdbID, Type: 2, SourceName: "IMDB"})
		return []tvdbSearchResult{result}, true
	}
	return nil, false
}

// searchTVDBMovie searches for a movie in TVDB by title, year, or remote ID.
// An IMDb remote ID is resolved through /search/remoteid first.
func (s *Service) searchTVDBMovie(title string, year int, remoteID string) ([]tvdbSearchResult, error) {
	if results, ok := s.searchTVDBByIMDBID(remoteID, "movie"); ok {
		return results, nil
	}
	// Create cache key from search parameters
	yearStr := ""
	if year > 0 {
		yearStr = fmt.Sprintf("%d", year)
	}
	cacheID := cacheKey("tvdb", "search", "movie", title, yearStr, remoteID)
	emptyCacheID := cacheKey("tvdb", "search", "movie", "empty", title, yearStr, remoteID)

	// Check cache first
	var cached []tvdbSearchResult
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		metadataTracef("[tvdb] movie search cache hit query=%q year=%d remoteId=%q", title, year, remoteID)
		return cached, nil
	}
	var empty bool
	if ok, _ := s.cache.getWithMaxAge(emptyCacheID, &empty, tvdbEmptySearchTTL); ok && empty {
		return nil, nil
	}

	var resp struct {
		Data []tvdbSearchResult `json:"data"`
	}

	params := url.Values{
		"type":  []string{"movie"},
		"limit": []string{"5"},
	}

	// Always set the query parameter
	params.Set("query", title)

	// If we have a remote ID (MDBList ID), add it for more accurate results
	if remoteID != "" {
		params.Set("remote_id", remoteID)
	}

	// Add year if provided
	if year > 0 {
		params.Set("year", fmt.Sprintf("%d", year))
	}

	metadataTracef("[tvdb] GET .../search?query=%s&type=movie&year=%d&remote_id=%s", title, year, remoteID)
	if err := s.client.doGET("https://api4.thetvdb.com/v4/search", params, &resp); err != nil {
		return nil, err
	}

	// Cache the result; misses are remembered for a shorter window.
	if len(resp.Data) > 0 {
		_ = s.cache.set(cacheID, resp.Data)
	} else {
		_ = s.cache.set(emptyCacheID, true)
	}

	return resp.Data, nil
}

// getTVDBSeriesDetails fetches additional details for a series from TVDB
func (s *Service) getTVDBSeriesDetails(tvdbID int64) (tvdbSeries, error) {
	var resp struct {
		Data tvdbSeries `json:"data"`
	}

	endpoint := fmt.Sprintf("https://api4.thetvdb.com/v4/series/%d", tvdbID)
	if err := s.client.doGET(endpoint, nil, &resp); err != nil {
		return tvdbSeries{}, err
	}

	return resp.Data, nil
}

// searchTVDBSeries searches for a series in TVDB by title, year, or remote ID.
// An IMDb remote ID is resolved through /search/remoteid first.
func (s *Service) searchTVDBSeries(title string, year int, remoteID string) ([]tvdbSearchResult, error) {
	if results, ok := s.searchTVDBByIMDBID(remoteID, "series"); ok {
		return results, nil
	}
	// Create cache key from search parameters
	yearStr := ""
	if year > 0 {
		yearStr = fmt.Sprintf("%d", year)
	}
	cacheID := cacheKey("tvdb", "search", "series", title, yearStr, remoteID)
	emptyCacheID := cacheKey("tvdb", "search", "series", "empty", title, yearStr, remoteID)

	// Check cache first
	var cached []tvdbSearchResult
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		metadataTracef("[tvdb] series search cache hit query=%q year=%d remoteId=%q", title, year, remoteID)
		return cached, nil
	}
	var empty bool
	if ok, _ := s.cache.getWithMaxAge(emptyCacheID, &empty, tvdbEmptySearchTTL); ok && empty {
		return nil, nil
	}

	var resp struct {
		Data []tvdbSearchResult `json:"data"`
	}

	params := url.Values{
		"type":  []string{"series"},
		"limit": []string{"5"},
	}

	// Always set the query parameter
	params.Set("query", title)

	// If we have a remote ID (MDBList ID), add it for more accurate results
	if remoteID != "" {
		params.Set("remote_id", remoteID)
	}

	// Add year if provided
	if year > 0 {
		params.Set("year", fmt.Sprintf("%d", year))
	}

	metadataTracef("[tvdb] GET .../search?query=%s&type=series&year=%d&remote_id=%s", title, year, remoteID)
	if err := s.client.doGET("https://api4.thetvdb.com/v4/search", params, &resp); err != nil {
		return nil, err
	}

	// Cache the result; misses are remembered for a shorter window.
	if len(resp.Data) > 0 {
		_ = s.cache.set(cacheID, resp.Data)
	} else {
		_ = s.cache.set(emptyCacheID, true)
	}

	return resp.Data, nil
}

type tvdbYear int

func (y *tvdbYear) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*y = 0
		return nil
	}

	var intVal int
	if err := json.Unmarshal(data, &intVal); err == nil {
		*y = tvdbYear(intVal)
		return nil
	}

	var strVal string
	if err := json.Unmarshal(data, &strVal); err == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			*y = 0
			return nil
		}
		if parsed := extractYearCandidate(strVal); parsed > 0 {
			*y = tvdbYear(parsed)
			return nil
		}
	}

	*y = 0
	return nil
}

// tvdbSeries represents a TVDB series response
type tvdbSeries struct {
	ID       int64    `json:"id"`
	Name     string   `json:"name"`
	Overview string   `json:"overview"`
	Year     tvdbYear `json:"year"`
	Score    float64  `json:"score"`
}

// tvdbSearchResult represents the enhanced search response from TVDB
type tvdbSearchResult struct {
	ObjectID        string            `json:"objectID"`
	Name            string            `json:"name"`
	Overview        string            `json:"overview"`
	Year            string            `json:"year"`
	TVDBID          string            `json:"tvdb_id"`
	ImageURL        string            `json:"image_url"`
	Thumbnail       string            `json:"thumbnail"`
	Genres          []string          `json:"genres"`
	Studios         []string          `json:"studios"`
	Director        string            `json:"director"`
	Country         string            `json:"country"`
	Status          string            `json:"status"`
	PrimaryLanguage string            `json:"primary_language"`
	Overviews       map[string]string `json:"overviews"`
	Translations    map[string]string `json:"translations"`
	RemoteIDs       []struct {
		ID         string `json:"id"`
		Type       int    `json:"type"`
		SourceName string `json:"sourceName"`
	} `json:"remote_ids"`
}

// getTrendingSeries uses MDBList to get latest TV shows, enriched with TVDB data
func (s *Service) getTrendingSeries() ([]models.TrendingItem, error) {
	// Fetch latest TV shows from MDBList
	mdblistTVShows, err := s.client.fetchMDBListTVShows()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch MDBList TV shows: %w", err)
	}

	log.Printf("[metadata] fetched %d MDBList TV shows for trending feed", len(mdblistTVShows))

	// Cap processing — 200 items is enough to fill 20-item shelves even with
	// aggressive kids rating filters.
	const processLimit = 200
	if len(mdblistTVShows) > processLimit {
		mdblistTVShows = mdblistTVShows[:processLimit]
	}

	// Create base items from MDBList data (fast, no API calls)
	items := make([]models.TrendingItem, len(mdblistTVShows))
	for i, tvShow := range mdblistTVShows {
		items[i] = models.TrendingItem{
			Rank: tvShow.Rank,
			Title: models.Title{
				ID:         fmt.Sprintf("mdblist:series:%d", tvShow.ID),
				Name:       tvShow.Title,
				Year:       tvShow.ReleaseYear,
				Language:   s.client.language,
				MediaType:  "series",
				Popularity: float64(100 - tvShow.Rank),
			},
		}
		if tvShow.IMDBID != "" {
			items[i].Title.IMDBID = tvShow.IMDBID
		}
		// The public feed's "id" is the TMDB ID (see getRecentMovies).
		if tvShow.ID > 0 {
			items[i].Title.TMDBID = int64(tvShow.ID)
		}
	}

	// Enrich with TVDB data concurrently (10 parallel workers)
	s.updateProgressPhase("trending-series", "enriching", len(items))
	const maxConcurrent = 10
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i := range items {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.enrichSeriesTVDB(&items[idx].Title, mdblistTVShows[idx])
			s.incrementProgress("trending-series")
		}(i)
	}
	wg.Wait()

	return items, nil
}

func (s *Service) getTrendingSeriesLite(ctx context.Context) ([]models.TrendingItem, error) {
	mdblistTVShows, err := s.client.fetchMDBListTVShows()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch MDBList TV shows: %w", err)
	}
	const processLimit = 200
	if len(mdblistTVShows) > processLimit {
		mdblistTVShows = mdblistTVShows[:processLimit]
	}
	items := make([]mdblistItem, len(mdblistTVShows))
	for i, tvShow := range mdblistTVShows {
		items[i] = mdblistItem{
			ID:          tvShow.ID,
			Rank:        tvShow.Rank,
			Adult:       tvShow.Adult,
			Title:       tvShow.Title,
			TVDBID:      tvShow.TVDBID,
			IMDBID:      tvShow.IMDBID,
			MediaType:   "show",
			ReleaseYear: tvShow.ReleaseYear,
		}
	}
	normalizePublicMDBListItems(items)
	return s.enrichLiteMDBListItems(ctx, items, "trending-series"), nil
}
