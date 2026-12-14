package metadata

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
)

func tmdbShelfFiltersNeedDetails(filters url.Values) bool {
	return tmdbFilterValue(filters, "companies", "with_companies") != "" ||
		tmdbFilterValue(filters, "networks", "with_networks") != "" ||
		tmdbFilterValue(filters, "keywords", "with_keywords") != "" ||
		tmdbFilterValue(filters, "country", "with_origin_country") != "" ||
		tmdbFilterValue(filters, "runtime.gte", "with_runtime.gte") != ""
}

func (c *tmdbClient) shelfFilterDetails(ctx context.Context, apiMediaType string, itemID int64) (tmdbShelfFilterDetails, error) {
	cacheID := cacheKey(
		"tmdb",
		"shelf-filter-details",
		"v1",
		c.language,
		apiMediaType,
		strconv.FormatInt(itemID, 10),
	)
	var details tmdbShelfFilterDetails
	if c.cache != nil {
		if ok, _ := c.cache.get(cacheID, &details); ok {
			return details, nil
		}
	}
	params := url.Values{
		"api_key":            {c.apiKey},
		"append_to_response": {"keywords"},
	}
	if lang := strings.TrimSpace(c.language); lang != "" {
		params.Set("language", normalizeLanguage(lang))
	}
	endpoint := fmt.Sprintf("%s/%s/%d?%s", tmdbBaseURL, apiMediaType, itemID, params.Encode())
	if err := c.doGET(ctx, endpoint, &details); err != nil {
		return tmdbShelfFilterDetails{}, fmt.Errorf("tmdb shelf filter details failed: %w", err)
	}
	if c.cache != nil {
		_ = c.cache.set(cacheID, &details)
	}
	return details, nil
}

func (c *tmdbClient) staticShelfTitleMatchesFilters(ctx context.Context, item tmdbShelfTitle, filters url.Values) (bool, error) {
	if len(filters) == 0 {
		return true, nil
	}
	apiMediaType := strings.ToLower(strings.TrimSpace(item.MediaType))
	if apiMediaType == "" {
		if item.Title != "" {
			apiMediaType = "movie"
		} else {
			apiMediaType = "tv"
		}
	}
	genres := make([]int64, len(item.GenreIDs))
	for i, id := range item.GenreIDs {
		genres[i] = int64(id)
	}
	if !tmdbIDsMatchFilter(genres, tmdbFilterValue(filters, "genres", "with_genres")) {
		return false, nil
	}
	if tmdbIDsContainAny(genres, tmdbFilterValue(filters, "without_genres", "without_genres")) {
		return false, nil
	}
	date := item.ReleaseDate
	if apiMediaType == "tv" {
		date = item.FirstAirDate
	}
	dateFrom := tmdbFilterValue(filters, "date.gte", map[string]string{"movie": "primary_release_date.gte", "tv": "first_air_date.gte"}[apiMediaType])
	dateTo := tmdbFilterValue(filters, "date.lte", map[string]string{"movie": "primary_release_date.lte", "tv": "first_air_date.lte"}[apiMediaType])
	if dateFrom != "" && (date == "" || date < dateFrom) {
		return false, nil
	}
	if dateTo != "" && (date == "" || date > dateTo) {
		return false, nil
	}
	if minimum, ok := tmdbFilterFloat(filters, "rating.gte", "vote_average.gte"); ok && item.VoteAverage < minimum {
		return false, nil
	}
	if maximum, ok := tmdbFilterFloat(filters, "rating.lte", "vote_average.lte"); ok && item.VoteAverage > maximum {
		return false, nil
	}
	if minimum, ok := tmdbFilterInt(filters, "votes.gte", "vote_count.gte"); ok && item.VoteCount < minimum {
		return false, nil
	}
	language := tmdbFilterValue(filters, "language", "with_original_language")
	if language != "" && !strings.EqualFold(strings.TrimSpace(item.OriginalLanguage), language) {
		return false, nil
	}
	if year, ok := tmdbFilterInt(filters, "year", map[string]string{"movie": "primary_release_year", "tv": "first_air_date_year"}[apiMediaType]); ok {
		if parseTMDBYear(item.ReleaseDate, item.FirstAirDate) != year {
			return false, nil
		}
	}

	companyFilter := tmdbFilterValue(filters, "companies", "with_companies")
	networkFilter := tmdbFilterValue(filters, "networks", "with_networks")
	keywordFilter := tmdbFilterValue(filters, "keywords", "with_keywords")
	countryFilter := tmdbFilterValue(filters, "country", "with_origin_country")
	runtimeMinimum, filterRuntime := tmdbFilterInt(filters, "runtime.gte", "with_runtime.gte")
	filterRuntime = filterRuntime && apiMediaType == "movie"
	if companyFilter == "" && networkFilter == "" && keywordFilter == "" && countryFilter == "" && !filterRuntime {
		return true, nil
	}
	details, err := c.shelfFilterDetails(ctx, apiMediaType, item.ID)
	if err != nil {
		return false, err
	}
	if filterRuntime && details.Runtime < runtimeMinimum {
		return false, nil
	}
	companies := make([]int64, 0, len(details.ProductionCompanies))
	for _, company := range details.ProductionCompanies {
		companies = append(companies, company.ID)
	}
	if !tmdbIDsMatchFilter(companies, companyFilter) {
		return false, nil
	}
	networks := make([]int64, 0, len(details.Networks))
	for _, network := range details.Networks {
		networks = append(networks, network.ID)
	}
	if !tmdbIDsMatchFilter(networks, networkFilter) {
		return false, nil
	}
	keywords := make([]int64, 0, len(details.Keywords.Keywords)+len(details.Keywords.Results))
	for _, keyword := range details.Keywords.Keywords {
		keywords = append(keywords, keyword.ID)
	}
	for _, keyword := range details.Keywords.Results {
		keywords = append(keywords, keyword.ID)
	}
	if !tmdbIDsMatchFilter(keywords, keywordFilter) {
		return false, nil
	}
	if countryFilter != "" {
		found := false
		for _, country := range details.OriginCountry {
			if strings.EqualFold(country, countryFilter) {
				found = true
				break
			}
		}
		if !found {
			for _, country := range details.ProductionCountries {
				if strings.EqualFold(country.Code, countryFilter) {
					found = true
					break
				}
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

func (c *tmdbClient) filterStaticShelfTitles(ctx context.Context, items []tmdbShelfTitle, filters url.Values) ([]tmdbShelfTitle, error) {
	if len(filters) == 0 {
		return items, nil
	}
	if !tmdbShelfFiltersNeedDetails(filters) {
		filtered := make([]tmdbShelfTitle, 0, len(items))
		for _, item := range items {
			matches, err := c.staticShelfTitleMatchesFilters(ctx, item, filters)
			if err != nil {
				return nil, err
			}
			if matches {
				filtered = append(filtered, item)
			}
		}
		return filtered, nil
	}

	matches := make([]bool, len(items))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(6)
	for i := range items {
		i := i
		group.Go(func() error {
			matched, err := c.staticShelfTitleMatchesFilters(groupCtx, items[i], filters)
			if err != nil {
				return err
			}
			matches[i] = matched
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	filtered := make([]tmdbShelfTitle, 0, len(items))
	for i, matched := range matches {
		if matched {
			filtered = append(filtered, items[i])
		}
	}
	return filtered, nil
}

type tmdbShelfPage struct {
	Items []tmdbShelfTitle `json:"items"`
	Total int              `json:"total"`
}

func (c *tmdbClient) cachedDiscoverShelfPage(apiMediaType string, filters url.Values, page int, sortKey string) (tmdbShelfPage, bool) {
	if c.cache == nil {
		return tmdbShelfPage{}, false
	}
	cacheID := cacheKey(
		"tmdb", "discover-shelf-page", "v1", c.language, apiMediaType,
		strings.ToLower(strings.TrimSpace(sortKey)), filters.Encode(), strconv.Itoa(page),
	)
	var cached tmdbShelfPage
	ok, _ := c.cache.getWithMaxAge(cacheID, &cached, regionalDiscoveryMaxAge(filters))
	return cached, ok
}

func (c *tmdbClient) cacheDiscoverShelfPage(apiMediaType string, filters url.Values, page int, sortKey string, result tmdbShelfPage) {
	if c.cache == nil {
		return
	}
	cacheID := cacheKey(
		"tmdb", "discover-shelf-page", "v1", c.language, apiMediaType,
		strings.ToLower(strings.TrimSpace(sortKey)), filters.Encode(), strconv.Itoa(page),
	)
	if err := c.cache.set(cacheID, result); err != nil {
		log.Printf("[tmdb] failed to cache discover shelf page: %v", err)
	}
}

func (c *tmdbClient) fetchDiscoverShelfTitles(
	ctx context.Context,
	apiMediaType string,
	filters url.Values,
	sortKey string,
	needed int,
	unlimited bool,
) ([]tmdbShelfTitle, int, error) {
	first, sourceTotal, err := c.discoverShelfPage(ctx, apiMediaType, filters, 1, sortKey)
	if err != nil {
		return nil, 0, err
	}
	totalPages := max(1, (sourceTotal+19)/20)
	pageCount := totalPages
	if !unlimited {
		pageCount = minInt(pageCount, max(1, (needed+19)/20))
	}
	pages := make([][]tmdbShelfTitle, totalPages)
	pages[0] = first

	fetchThrough := func(lastPage int) error {
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(6)
		for page := pageCount + 1; page <= lastPage; page++ {
			page := page
			group.Go(func() error {
				items, _, fetchErr := c.discoverShelfPage(groupCtx, apiMediaType, filters, page, sortKey)
				if fetchErr != nil {
					return fetchErr
				}
				pages[page-1] = items
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return err
		}
		pageCount = lastPage
		return nil
	}

	// Fetch the initial range in one bounded concurrent wave.
	initialPageCount := pageCount
	pageCount = 1
	if initialPageCount > 1 {
		if err := fetchThrough(initialPageCount); err != nil {
			return nil, 0, err
		}
	}

	items := make([]tmdbShelfTitle, 0, minInt(sourceTotal, pageCount*20))
	for page := range pageCount {
		items = append(items, pages[page]...)
	}
	return items, sourceTotal, nil
}

// discoverShelfPage caches individual TMDB pages so a later offset does not
// refetch every preceding page. This also lets full Explore loads reuse pages
// previously fetched by the home shelf.
func (c *tmdbClient) discoverShelfPage(ctx context.Context, apiMediaType string, filters url.Values, page int, sortKey string) ([]tmdbShelfTitle, int, error) {
	if cached, ok := c.cachedDiscoverShelfPage(apiMediaType, filters, page, sortKey); ok {
		return cached.Items, cached.Total, nil
	}
	params := url.Values{
		"api_key": {c.apiKey},
		"page":    {strconv.Itoa(page)},
		"sort_by": {normalizeTMDBShelfSort(apiMediaType, sortKey)},
	}
	if lang := strings.TrimSpace(c.language); lang != "" {
		params.Set("language", normalizeLanguage(lang))
	}
	for key, values := range tmdbDiscoverFilters(apiMediaType, filters) {
		for _, value := range values {
			params.Add(key, value)
		}
	}
	var payload struct {
		Results      []tmdbShelfTitle `json:"results"`
		TotalResults int              `json:"total_results"`
	}
	endpoint := fmt.Sprintf("%s/discover/%s?%s", tmdbBaseURL, apiMediaType, params.Encode())
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, 0, fmt.Errorf("tmdb discover shelf failed: %w", err)
	}
	for i := range payload.Results {
		payload.Results[i].MediaType = apiMediaType
	}
	result := tmdbShelfPage{Items: payload.Results, Total: payload.TotalResults}
	c.cacheDiscoverShelfPage(apiMediaType, filters, page, sortKey, result)
	return result.Items, result.Total, nil
}

func (c *tmdbClient) staticShelfTitles(ctx context.Context, opts TMDBListOptions, sourceID int64) ([]tmdbShelfTitle, error) {
	params := url.Values{"api_key": {c.apiKey}}
	if lang := strings.TrimSpace(c.language); lang != "" {
		params.Set("language", normalizeLanguage(lang))
	}
	var endpoint string
	switch opts.SourceType {
	case TMDBSourcePublicList:
		endpoint = fmt.Sprintf("%s/list/%d?%s", tmdbBaseURL, sourceID, params.Encode())
		var payload struct {
			Items []tmdbShelfTitle `json:"items"`
		}
		if err := c.doGET(ctx, endpoint, &payload); err != nil {
			return nil, fmt.Errorf("tmdb public list failed: %w", err)
		}
		return payload.Items, nil
	case TMDBSourceMovieCollection:
		endpoint = fmt.Sprintf("%s/collection/%d?%s", tmdbBaseURL, sourceID, params.Encode())
		var payload struct {
			Parts []tmdbShelfTitle `json:"parts"`
		}
		if err := c.doGET(ctx, endpoint, &payload); err != nil {
			return nil, fmt.Errorf("tmdb movie collection failed: %w", err)
		}
		for i := range payload.Parts {
			payload.Parts[i].MediaType = "movie"
		}
		return payload.Parts, nil
	case TMDBSourcePersonCredits, TMDBSourceDirectorCredits:
		endpoint = fmt.Sprintf("%s/person/%d/combined_credits?%s", tmdbBaseURL, sourceID, params.Encode())
		var payload struct {
			Cast []tmdbShelfTitle `json:"cast"`
			Crew []tmdbShelfTitle `json:"crew"`
		}
		if err := c.doGET(ctx, endpoint, &payload); err != nil {
			return nil, fmt.Errorf("tmdb person credits failed: %w", err)
		}
		if opts.SourceType == TMDBSourcePersonCredits {
			return payload.Cast, nil
		}
		directed := make([]tmdbShelfTitle, 0, len(payload.Crew))
		for _, item := range payload.Crew {
			if strings.EqualFold(strings.TrimSpace(item.Job), "director") {
				directed = append(directed, item)
			}
		}
		return directed, nil
	default:
		return nil, fmt.Errorf("unsupported static tmdb source %q", opts.SourceType)
	}
}

func tmdbShelfTitleMatchesMediaTypes(item tmdbShelfTitle, mediaTypes []string) bool {
	itemType := strings.ToLower(strings.TrimSpace(item.MediaType))
	if itemType == "" {
		if strings.TrimSpace(item.Title) != "" {
			itemType = "movie"
		} else if strings.TrimSpace(item.Name) != "" {
			itemType = "tv"
		}
	}
	for _, mediaType := range mediaTypes {
		if itemType == mediaType {
			return true
		}
	}
	return false
}

func sortTMDBShelfTitles(items []tmdbShelfTitle, sortKey string) {
	sortKey = strings.ToLower(strings.TrimSpace(sortKey))
	if sortKey == "" || sortKey == "original" {
		return
	}
	descending := !strings.HasSuffix(sortKey, ".asc")
	sort.SliceStable(items, func(i, j int) bool {
		comparison := 0
		switch {
		case strings.HasPrefix(sortKey, "vote_average"):
			comparison = cmp.Compare(items[i].VoteAverage, items[j].VoteAverage)
		case strings.HasPrefix(sortKey, "release_date"):
			left := items[i].ReleaseDate
			if left == "" {
				left = items[i].FirstAirDate
			}
			right := items[j].ReleaseDate
			if right == "" {
				right = items[j].FirstAirDate
			}
			comparison = strings.Compare(left, right)
		case strings.HasPrefix(sortKey, "title"):
			left := pickTMDBName(items[i].MediaType, items[i].Name, items[i].Title)
			right := pickTMDBName(items[j].MediaType, items[j].Name, items[j].Title)
			comparison = strings.Compare(strings.ToLower(left), strings.ToLower(right))
		default:
			comparison = cmp.Compare(items[i].Popularity, items[j].Popularity)
		}
		if descending {
			return comparison > 0
		}
		return comparison < 0
	})
}
