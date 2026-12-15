package handlers

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

const (
	personalizedDefaultDays         = 14
	personalizedDefaultLimitPerType = 20
	personalizedMaxLimitPerType     = 40
	personalizedSeedSampleSize      = 12
	personalizedSimilarLimitPerSeed = 28
	personalizedMaxPerPrimarySeed   = 4
	personalizedTopTenBudget        = 1100 * time.Millisecond
	personalizedResponseCacheTTL    = 30 * time.Minute
	personalizedSimilarConcurrency  = 4
	personalizedWatchlistSeedLimit  = 4
	personalizedWatchlistSeedDays   = 60
	personalizedTasteAffinityWeight = 18
	personalizedNegativePenalty     = 15
	personalizedTopTenBonus         = 12
	personalizedMaxPopularityBonus  = 6
	personalizedTasteBudget         = 2500 * time.Millisecond
)

type PersonalizedRecommendationsResponse struct {
	Items       []models.TrendingItem                  `json:"items"`
	Movies      []models.TrendingItem                  `json:"movies"`
	Series      []models.TrendingItem                  `json:"series"`
	Total       int                                    `json:"total"`
	SeedCount   int                                    `json:"seedCount,omitempty"`
	Explanation *PersonalizedRecommendationExplanation `json:"explanation,omitempty"`
}

type PersonalizedRecommendationExplanation struct {
	Summary         string                           `json:"summary"`
	Days            int                              `json:"days"`
	SeedCount       int                              `json:"seedCount"`
	Seeds           []PersonalizedRecommendationSeed `json:"seeds"`
	PopularityBoost bool                             `json:"popularityBoost"`
	ExcludesKnown   bool                             `json:"excludesKnown"`
}

type PersonalizedRecommendationSeed struct {
	Title     string `json:"title"`
	MediaType string `json:"mediaType"`
	TMDBID    int64  `json:"tmdbId"`
	Source    string `json:"source"`
	Activity  string `json:"activity,omitempty"`
}

type personalizedSeed struct {
	Key       string
	MediaType string
	TMDBID    int64
	Title     string
	Activity  time.Time
	Strength  float64
	Source    string
}

type personalizedCandidate struct {
	Title            models.Title
	Score            float64
	SourceCount      int
	PrimarySeed      string
	PrimarySeedScore float64
	TopTenRank       int
}

type personalizedTopTenResult struct {
	Kind  string
	Items []models.TrendingItem
	Err   error
}

type personalizedKidsRatingFilter struct {
	enabled        bool
	maxMovieRating string
	maxTVRating    string
}

type personalizedBuildDiagnostics struct {
	HistoryCount            int
	ProgressCount           int
	SeedCount               int
	RecentWatchedCount      int
	RecentProgressCount     int
	MissingTMDBCount        int
	SimilarItemCount        int
	RecommendationItemCount int
	SimilarErrorCount       int
	TopTenItemCount         int
	TrendingItemCount       int
	TrendingErrorCount      int
	MovieCandidateCount     int
	SeriesCandidateCount    int
}

type personalizedRecommendationsCacheEntry struct {
	response  PersonalizedRecommendationsResponse
	expiresAt time.Time
}

type personalizedRecommendationsBuild struct {
	done     chan struct{}
	response PersonalizedRecommendationsResponse
}

// GetPersonalizedRecommendations returns a non-AI "Recommended For You" shelf.
// It uses recent watch/progress activity as seeds, the details-page Similar
// engine as the candidate generator, and today's top-ten/trending shelves as
// popularity-biased backfill. All watch-history and playback-progress titles
// are excluded from the output.
func (h *MetadataHandler) GetPersonalizedRecommendations(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "userId is required"})
		return
	}
	if h.HistoryService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "history service not configured"})
		return
	}

	days := parsePersonalizedIntParam(r, "days", personalizedDefaultDays, 1, 90)
	limitPerType := parsePersonalizedIntParam(r, "limitPerType", personalizedDefaultLimitPerType, 1, personalizedMaxLimitPerType)

	history, err := h.HistoryService.ListWatchHistory(userID)
	if err != nil {
		log.Printf("[metadata] personalized recommendations history error user=%s: %v", userID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	progress, err := h.HistoryService.ListPlaybackProgress(userID)
	if err != nil {
		log.Printf("[metadata] personalized recommendations progress error user=%s: %v", userID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	kidsRatingFilter := h.personalizedKidsRatingFilter(userID)
	watchlist := h.listWatchlist(userID)
	cacheKey := personalizedRecommendationsCacheKey(userID, days, limitPerType, history, progress) + ":" + watchlistFingerprint(watchlist)
	if response, ok := h.cachedPersonalizedRecommendations(cacheKey); ok {
		log.Printf("[metadata] personalized recommendations cache hit user=%s seeds=%d items=%d", userID, response.SeedCount, len(response.Items))
		h.writePersonalizedRecommendations(w, r, userID, response, history, progress)
		return
	}
	build, leader := h.beginPersonalizedRecommendationsBuild(cacheKey)
	if !leader {
		select {
		case <-r.Context().Done():
			return
		case <-build.done:
			log.Printf("[metadata] personalized recommendations shared in-flight result user=%s seeds=%d items=%d", userID, build.response.SeedCount, len(build.response.Items))
			h.writePersonalizedRecommendations(w, r, userID, build.response, history, progress)
			return
		}
	}

	tasteCtx, cancelTaste := context.WithTimeout(r.Context(), personalizedTasteBudget)
	taste := h.tasteProfileFor(tasteCtx, userID, cacheKey, history, progress, watchlist)
	cancelTaste()
	resp := h.buildPersonalizedRecommendations(r.Context(), userID, history, progress, days, limitPerType, kidsRatingFilter, taste, watchlist, parseShelfLoadOptions(r).DeferArtwork)
	service := h.serviceForUser(userID)
	if resp.Items == nil {
		resp.Items = []models.TrendingItem{}
	}
	if resp.Movies == nil {
		resp.Movies = []models.TrendingItem{}
	}
	if resp.Series == nil {
		resp.Series = []models.TrendingItem{}
	}

	if len(resp.Items) > 0 {
		enrichTrendingRatings(resp.Items, service)
	}
	if len(resp.Movies) > 0 {
		enrichTrendingRatings(resp.Movies, service)
	}
	if len(resp.Series) > 0 {
		enrichTrendingRatings(resp.Series, service)
	}
	cacheResponse := r.Context().Err() == nil && (resp.SeedCount == 0 || len(resp.Items) > 0)
	if !cacheResponse && r.Context().Err() == nil {
		log.Printf("[metadata] personalized recommendations empty result not cached user=%s seeds=%d", userID, resp.SeedCount)
	}
	h.finishPersonalizedRecommendationsBuild(cacheKey, build, resp, cacheResponse)
	h.writePersonalizedRecommendations(w, r, userID, resp, history, progress)
}

func (h *MetadataHandler) writePersonalizedRecommendations(
	w http.ResponseWriter,
	r *http.Request,
	userID string,
	response PersonalizedRecommendationsResponse,
	history []models.WatchHistoryItem,
	progress []models.PlaybackProgress,
) {
	service := h.serviceForUser(userID)
	// Cached/in-flight responses may be shared with other clients. Artwork
	// refreshes update copies and must not mutate their base cards.
	response.Items = append(make([]models.TrendingItem, 0, len(response.Items)), response.Items...)
	response.Movies = append(make([]models.TrendingItem, 0, len(response.Movies)), response.Movies...)
	response.Series = append(make([]models.TrendingItem, 0, len(response.Series)), response.Series...)
	if user, ok := h.kidsProfile(userID); ok && isCuratedKidsUser(user) {
		// Curated kids profiles see only their allowed lists.
		response.Items, response.Movies, response.Series = []models.TrendingItem{}, []models.TrendingItem{}, []models.TrendingItem{}
	}
	deferArtwork := parseShelfLoadOptions(r).DeferArtwork
	enrichPersonalizedArtwork(r.Context(), response.Items, service, deferArtwork)
	enrichPersonalizedArtwork(r.Context(), response.Movies, service, true)
	enrichPersonalizedArtwork(r.Context(), response.Series, service, true)
	if len(response.Items) > 0 {
		cw, _ := h.HistoryService.ListSeriesStates(userID)
		idx := buildWatchStateIndex(history, cw, progress)
		warmEpisodeCounts := strings.EqualFold(r.URL.Query().Get("includeUnwatchedCounts"), "true")
		enrichTrendingItems(response.Items, idx, service, warmEpisodeCounts)
		enrichTrendingItems(response.Movies, idx, service, warmEpisodeCounts)
		enrichTrendingItems(response.Series, idx, service, warmEpisodeCounts)
	}
	policy := resolveUnreleasedVisibilityPolicy(
		h.CfgManager,
		h.UserSettings,
		h.ClientSettings,
		userID,
		requestClientID(r),
		unreleasedVisibilityLists,
	)
	// Hiding unreleased movies needs accurate windows, so fetch them; otherwise
	// badges use cached windows only and misses are warmed in the background.
	enrichTrendingMovieReleaseVisibility(r.Context(), response.Items, service, !policy.IncludeMovies)
	movieReleases := make(map[int64]models.Title, len(response.Items))
	for i := range response.Items {
		if response.Items[i].Title.TMDBID > 0 && strings.EqualFold(response.Items[i].Title.MediaType, "movie") {
			movieReleases[response.Items[i].Title.TMDBID] = response.Items[i].Title
		}
	}
	for i := range response.Movies {
		if enriched, ok := movieReleases[response.Movies[i].Title.TMDBID]; ok {
			response.Movies[i].Title.Status = enriched.Status
			response.Movies[i].Title.Theatrical = enriched.Theatrical
			response.Movies[i].Title.HomeRelease = enriched.HomeRelease
		}
	}
	response = filterPersonalizedRecommendationsByUnreleasedVisibility(response, policy)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func filterPersonalizedRecommendationsByUnreleasedVisibility(response PersonalizedRecommendationsResponse, policy unreleasedVisibilityPolicy) PersonalizedRecommendationsResponse {
	response.Items = filterTrendingItemsByUnreleasedVisibility(response.Items, policy)
	response.Movies = filterTrendingItemsByUnreleasedVisibility(response.Movies, policy)
	response.Series = filterTrendingItemsByUnreleasedVisibility(response.Series, policy)
	response.Total = len(response.Items)
	return response
}

func personalizedRecommendationsCacheKey(
	userID string,
	days int,
	limitPerType int,
	history []models.WatchHistoryItem,
	progress []models.PlaybackProgress,
) string {
	records := make([]string, 0, len(history)+len(progress))
	for _, item := range history {
		records = append(records, strings.Join([]string{
			"h", item.ID, item.MediaType, item.ItemID, item.SeriesID, item.Name, item.SeriesName,
			strconv.FormatBool(item.Watched),
			strconv.FormatInt(item.WatchedAt.UnixNano(), 10),
			strconv.FormatInt(item.UpdatedAt.UnixNano(), 10),
			personalizedExternalIDsFingerprint(item.ExternalIDs),
		}, "\x00"))
	}
	for _, item := range progress {
		records = append(records, strings.Join([]string{
			"p", item.ID, item.MediaType, item.ItemID, item.SeriesID, item.MovieName, item.SeriesName,
			strconv.FormatFloat(item.PercentWatched, 'f', 3, 64),
			strconv.FormatBool(item.HiddenFromContinueWatching),
			strconv.FormatInt(item.UpdatedAt.UnixNano(), 10),
			personalizedExternalIDsFingerprint(item.ExternalIDs),
		}, "\x00"))
	}
	sort.Strings(records)
	hash := fnv.New64a()
	for _, record := range records {
		_, _ = hash.Write([]byte(record))
		_, _ = hash.Write([]byte{'\n'})
	}
	return strings.Join([]string{
		userID,
		strconv.Itoa(days),
		strconv.Itoa(limitPerType),
		strconv.FormatUint(hash.Sum64(), 16),
	}, ":")
}

func personalizedExternalIDsFingerprint(ids map[string]string) string {
	if len(ids) == 0 {
		return ""
	}
	keys := make([]string, 0, len(ids))
	for key := range ids {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, strings.ToLower(strings.TrimSpace(key))+"="+strings.TrimSpace(ids[key]))
	}
	return strings.Join(parts, "\x1f")
}

func (h *MetadataHandler) cachedPersonalizedRecommendations(key string) (PersonalizedRecommendationsResponse, bool) {
	h.personalizedMu.Lock()
	defer h.personalizedMu.Unlock()
	now := time.Now()
	for cachedKey, cached := range h.personalizedCache {
		if now.After(cached.expiresAt) {
			delete(h.personalizedCache, cachedKey)
		}
	}
	entry, ok := h.personalizedCache[key]
	if !ok {
		return PersonalizedRecommendationsResponse{}, false
	}
	return entry.response, true
}

func (h *MetadataHandler) beginPersonalizedRecommendationsBuild(key string) (*personalizedRecommendationsBuild, bool) {
	h.personalizedMu.Lock()
	defer h.personalizedMu.Unlock()
	if build, ok := h.personalizedInFlight[key]; ok {
		return build, false
	}
	build := &personalizedRecommendationsBuild{done: make(chan struct{})}
	h.personalizedInFlight[key] = build
	return build, true
}

func (h *MetadataHandler) finishPersonalizedRecommendationsBuild(
	key string,
	build *personalizedRecommendationsBuild,
	response PersonalizedRecommendationsResponse,
	cacheResponse bool,
) {
	h.personalizedMu.Lock()
	build.response = response
	if cacheResponse {
		h.personalizedCache[key] = personalizedRecommendationsCacheEntry{
			response:  response,
			expiresAt: time.Now().Add(personalizedResponseCacheTTL),
		}
	}
	delete(h.personalizedInFlight, key)
	close(build.done)
	h.personalizedMu.Unlock()
}

func (h *MetadataHandler) personalizedKidsRatingFilter(userID string) personalizedKidsRatingFilter {
	if userID == "" || h.UsersService == nil {
		return personalizedKidsRatingFilter{}
	}

	user, ok := h.UsersService.Get(userID)
	if !ok || !user.IsKidsProfile || user.KidsMode != "rating" {
		return personalizedKidsRatingFilter{}
	}
	movieRating := user.KidsMaxMovieRating
	tvRating := user.KidsMaxTVRating
	if movieRating == "" && tvRating == "" && user.KidsMaxRating != "" {
		movieRating = user.KidsMaxRating
		tvRating = user.KidsMaxRating
	}

	return personalizedKidsRatingFilter{
		enabled:        strings.TrimSpace(movieRating) != "" || strings.TrimSpace(tvRating) != "",
		maxMovieRating: movieRating,
		maxTVRating:    tvRating,
	}
}

func parsePersonalizedIntParam(r *http.Request, name string, fallback, minValue, maxValue int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func (h *MetadataHandler) fetchPersonalizedTopTen(ctx context.Context, userID string) ([]models.TrendingItem, []models.TrendingItem, []models.TrendingItem) {
	topTenCtx, cancel := context.WithTimeout(ctx, personalizedTopTenBudget)
	defer cancel()
	service := h.serviceForUser(userID)

	requests := []struct {
		kind      string
		mediaType string
	}{
		{kind: "all", mediaType: "all"},
		{kind: "movie", mediaType: "movie"},
		{kind: "series", mediaType: "tv"},
	}
	results := make(chan personalizedTopTenResult, len(requests))
	for _, request := range requests {
		request := request
		go func() {
			items, err := service.GetTopTen(topTenCtx, request.mediaType, nil)
			select {
			case results <- personalizedTopTenResult{Kind: request.kind, Items: items, Err: err}:
			case <-topTenCtx.Done():
			}
		}()
	}

	var all, movies, series []models.TrendingItem
	for remaining := len(requests); remaining > 0; {
		select {
		case result := <-results:
			remaining--
			if result.Err != nil {
				log.Printf("[metadata] personalized recommendations top-ten %s skipped user=%s: %v", result.Kind, userID, result.Err)
				continue
			}
			switch result.Kind {
			case "all":
				all = result.Items
			case "movie":
				movies = result.Items
			case "series":
				series = result.Items
			}
		case <-topTenCtx.Done():
			if ctx.Err() == nil {
				log.Printf("[metadata] personalized recommendations top-ten budget exceeded user=%s budget=%s", userID, personalizedTopTenBudget)
			}
			return all, movies, series
		}
	}
	return all, movies, series
}
