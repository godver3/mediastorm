package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"

	"novastream/models"
	"novastream/services/kids"
)

func (h *MetadataHandler) Search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if strings.TrimSpace(q) == "" {
		q = r.URL.Query().Get("query")
	}
	mediaType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	service := h.serviceForUser(userID)

	// Check kids profile restrictions before searching
	if userID != "" && h.UsersService != nil {
		if user, ok := h.UsersService.Get(userID); ok && user.IsKidsProfile {
			if user.KidsMode == "content_list" || mediaType == "person" {
				// Curated profiles cannot search; kids cannot open actor filmographies.
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode([]models.SearchResult{})
				return
			}
		}
	}

	results, err := service.Search(r.Context(), q, mediaType)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	// Actor biographies link to unrestricted filmographies, just like the cast
	// links hidden on details pages for kids profiles.
	if userID != "" && h.UsersService != nil {
		if user, ok := h.UsersService.Get(userID); ok && user.IsKidsProfile {
			filtered := make([]models.SearchResult, 0, len(results))
			for _, result := range results {
				if result.Title.MediaType != "person" {
					filtered = append(filtered, result)
				}
			}
			results = filtered
		}
	}
	policy := resolveUnreleasedVisibilityPolicy(
		h.CfgManager,
		h.UserSettings,
		h.ClientSettings,
		userID,
		requestClientID(r),
		unreleasedVisibilitySearch,
	)
	// Hiding unreleased movies needs accurate windows, so fetch them; otherwise
	// badges use cached windows only and misses are warmed in the background.
	enrichSearchMovieReleaseVisibility(r.Context(), results, service, !policy.IncludeMovies)
	results = filterSearchResultsByUnreleasedVisibility(results, policy)

	// Apply kids rating filter if user is a kids profile with rating mode
	if userID != "" && h.UsersService != nil {
		if user, ok := h.UsersService.Get(userID); ok && user.IsKidsProfile && user.KidsMode == "rating" {
			// Enrich results with certification data
			service.EnrichSearchCertifications(r.Context(), results)

			movieRating := user.KidsMaxMovieRating
			tvRating := user.KidsMaxTVRating
			if movieRating == "" && tvRating == "" && user.KidsMaxRating != "" {
				movieRating = user.KidsMaxRating
				tvRating = user.KidsMaxRating
			}
			results = kids.FilterSearchByRatings(results, movieRating, tvRating)
		}
	}

	// Search is intentionally cache-only: expose watch state from the profile's
	// history (and series counts already learned from user-owned shelves) without
	// turning each debounced query into provider work.
	if userID != "" && h.HistoryService != nil && mediaType != "person" && len(results) > 0 {
		wh, whErr := h.HistoryService.ListWatchHistory(userID)
		if whErr == nil {
			cw, _ := h.HistoryService.ListSeriesStates(userID)
			pp, _ := h.HistoryService.ListPlaybackProgress(userID)
			enrichSearchResultsWithCachedEpisodeCounts(results, buildWatchStateIndex(wh, cw, pp), service)
		}
	}

	// Ensure we return [] instead of null for empty results
	if results == nil {
		results = []models.SearchResult{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(results)
}

func (h *MetadataHandler) SeriesDetails(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	service := h.serviceForUser(query.Get("userId"))

	trimAndParseInt := func(value string) int {
		value = strings.TrimSpace(value)
		if value == "" {
			return 0
		}
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return 0
		}
		return parsed
	}

	trimAndParseInt64 := func(value string) int64 {
		value = strings.TrimSpace(value)
		if value == "" {
			return 0
		}
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0
		}
		return parsed
	}

	req := models.SeriesDetailsQuery{
		TitleID:    strings.TrimSpace(query.Get("titleId")),
		Name:       strings.TrimSpace(query.Get("name")),
		Year:       trimAndParseInt(query.Get("year")),
		TVDBID:     trimAndParseInt64(query.Get("tvdbId")),
		TMDBID:     trimAndParseInt64(query.Get("tmdbId")),
		IMDBID:     strings.TrimSpace(query.Get("imdbId")),
		SeasonType: strings.ToLower(strings.TrimSpace(query.Get("seasonType"))),
	}

	details, err := service.SeriesDetails(r.Context(), req)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "404 Not Found") || strings.Contains(err.Error(), "unable to resolve") {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if details != nil {
		title := details.Title
		if title.MediaType == "" {
			title.MediaType = "series"
		}
		if !h.KidsAllowsTitle(r.Context(), query.Get("userId"), title) {
			writeKidsTitleBlocked(w)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(details)
}

func (h *MetadataHandler) BatchSeriesDetails(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	service := h.serviceForUser(userID)
	var req models.BatchSeriesDetailsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	var results []models.BatchSeriesDetailsItem
	if len(req.Fields) > 0 {
		results = service.BatchSeriesTitleFields(r.Context(), req.Queries, req.Fields)
	} else {
		results = service.BatchSeriesDetails(r.Context(), req.Queries)
	}

	response := models.BatchSeriesDetailsResponse{
		Results: results,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (h *MetadataHandler) BatchMovieReleases(w http.ResponseWriter, r *http.Request) {
	var req models.BatchMovieReleasesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	results := h.Service.BatchMovieReleases(r.Context(), req.Queries)

	response := models.BatchMovieReleasesResponse{
		Results: results,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (h *MetadataHandler) BatchMovieTitleFields(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	service := h.serviceForUser(userID)
	fieldService, ok := service.(movieTitleFieldsService)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		json.NewEncoder(w).Encode(map[string]string{"error": "movie title fields are not supported"})
		return
	}

	var req models.BatchMovieTitleFieldsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	response := models.BatchMovieTitleFieldsResponse{
		Results: fieldService.BatchMovieTitleFields(r.Context(), req.Queries, req.Fields),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (h *MetadataHandler) MovieDetails(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	service := h.serviceForUser(query.Get("userId"))

	trimAndParseInt := func(value string) int {
		value = strings.TrimSpace(value)
		if value == "" {
			return 0
		}
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return 0
		}
		return parsed
	}

	trimAndParseInt64 := func(value string) int64 {
		value = strings.TrimSpace(value)
		if value == "" {
			return 0
		}
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0
		}
		return parsed
	}

	req := models.MovieDetailsQuery{
		TitleID: strings.TrimSpace(query.Get("titleId")),
		Name:    strings.TrimSpace(query.Get("name")),
		Year:    trimAndParseInt(query.Get("year")),
		IMDBID:  strings.TrimSpace(query.Get("imdbId")),
		TMDBID:  trimAndParseInt64(query.Get("tmdbId")),
		TVDBID:  trimAndParseInt64(query.Get("tvdbId")),
	}

	details, err := service.MovieDetails(r.Context(), req)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if details != nil {
		title := *details
		if title.MediaType == "" {
			title.MediaType = "movie"
		}
		if !h.KidsAllowsTitle(r.Context(), query.Get("userId"), title) {
			writeKidsTitleBlocked(w)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(details)
}

func (h *MetadataHandler) CollectionDetails(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	collectionIDStr := strings.TrimSpace(query.Get("id"))
	if collectionIDStr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "collection id is required"})
		return
	}

	collectionID, err := strconv.ParseInt(collectionIDStr, 10, 64)
	if err != nil || collectionID <= 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid collection id"})
		return
	}

	log.Printf("[metadata] fetching collection details collectionId=%d", collectionID)

	userID := strings.TrimSpace(query.Get("userId"))
	service := h.serviceForUser(userID)
	details, err := service.CollectionDetails(r.Context(), collectionID)
	if err != nil {
		log.Printf("[metadata] collection details error collectionId=%d err=%v", collectionID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Apply kids rating filter to collection members for kids profiles.
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	details.Movies = filterTitlesByUnreleasedVisibility(details.Movies, policy)
	details.Movies = h.filterTitlesByKids(r.Context(), userID, service, details.Movies)

	log.Printf("[metadata] collection details success collectionId=%d name=%q movieCount=%d", collectionID, details.Name, len(details.Movies))
	for i, movie := range details.Movies {
		log.Printf("[metadata]   movie[%d]: id=%s name=%q year=%d hasPoster=%v", i, movie.ID, movie.Name, movie.Year, movie.Poster != nil)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(details)
}

func (h *MetadataHandler) Similar(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	mediaType := strings.ToLower(strings.TrimSpace(query.Get("type")))
	tmdbIDStr := strings.TrimSpace(query.Get("tmdbId"))

	if tmdbIDStr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "tmdbId is required"})
		return
	}

	tmdbID, err := strconv.ParseInt(tmdbIDStr, 10, 64)
	if err != nil || tmdbID <= 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid tmdbId"})
		return
	}

	userID := strings.TrimSpace(query.Get("userId"))
	service := h.serviceForUser(userID)
	titles, err := service.Similar(r.Context(), mediaType, tmdbID)
	if err != nil {
		log.Printf("[metadata] similar error type=%s tmdbId=%d err=%v", mediaType, tmdbID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	titles = filterTitlesByUnreleasedVisibility(titles, policy)
	titles = h.filterTitlesByKids(r.Context(), userID, service, titles)

	// Return empty array instead of null if no results
	if titles == nil {
		titles = []models.Title{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(titles)
}

func (h *MetadataHandler) PersonDetails(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	personIDStr := strings.TrimSpace(query.Get("id"))
	if personIDStr == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "person id is required"})
		return
	}

	personID, err := strconv.ParseInt(personIDStr, 10, 64)
	if err != nil || personID <= 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid person id"})
		return
	}

	userID := strings.TrimSpace(query.Get("userId"))
	service := h.serviceForUser(userID)
	details, err := service.PersonDetails(r.Context(), personID)
	if err != nil {
		log.Printf("[metadata] person details error personId=%d err=%v", personID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if details != nil {
		policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
		details.Filmography = filterTitlesByUnreleasedVisibility(details.Filmography, policy)
		details.Filmography = h.filterTitlesByKids(r.Context(), userID, service, details.Filmography)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(details)
}
