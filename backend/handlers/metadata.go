package handlers

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"novastream/config"
	"novastream/models"
	"novastream/services/kids"
	"novastream/services/letterboxd"
	"novastream/services/mdblist"
	metadatapkg "novastream/services/metadata"
	"novastream/services/publicmetadb"
	"novastream/services/simkl"
	"novastream/services/trakt"
)

type metadataService interface {
	Trending(context.Context, string) ([]models.TrendingItem, error)
	Search(context.Context, string, string) ([]models.SearchResult, error)
	SearchYouTubeVideos(context.Context, string, int) ([]models.YouTubeVideoSearchResult, error)
	EnrichSearchCertifications(context.Context, []models.SearchResult)
	EnrichTrendingCertifications(context.Context, []models.TrendingItem)
	EnrichTitleCertifications(context.Context, []models.Title)
	SeriesDetails(context.Context, models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	BatchSeriesDetails(context.Context, []models.SeriesDetailsQuery) []models.BatchSeriesDetailsItem
	BatchSeriesTitleFields(context.Context, []models.SeriesDetailsQuery, []string) []models.BatchSeriesDetailsItem
	MovieDetails(context.Context, models.MovieDetailsQuery) (*models.Title, error)
	BatchMovieReleases(context.Context, []models.BatchMovieReleasesQuery) []models.BatchMovieReleasesItem
	// CachedMovieReleases is the cache-only BatchMovieReleases; misses are
	// queued for a background fill.
	CachedMovieReleases(context.Context, []models.BatchMovieReleasesQuery) []models.BatchMovieReleasesItem
	CollectionDetails(context.Context, int64) (*models.CollectionDetails, error)
	Similar(context.Context, string, int64) ([]models.Title, error)
	DiscoverByGenre(context.Context, string, int64, int, int) ([]models.TrendingItem, int, error)
	DiscoverByDecade(context.Context, string, int, int, int) ([]models.TrendingItem, int, error)
	GetAISimilar(context.Context, string, string) ([]models.TrendingItem, error)
	GetAICustomRecommendations(context.Context, string) ([]models.TrendingItem, error)
	GetAISurprise(context.Context, string, string) (*models.TrendingItem, error)
	PersonDetails(context.Context, int64) (*models.PersonDetails, error)
	Trailers(context.Context, models.TrailerQuery) (*models.TrailerResponse, error)
	ExtractTrailerStreamURL(context.Context, string) (string, error)
	StreamTrailer(context.Context, string, io.Writer) error
	StreamTrailerWithRange(context.Context, string, string, io.Writer) error
	GetCustomList(ctx context.Context, listURL string, opts metadatapkg.CustomListOptions) ([]models.TrendingItem, int, int, error)
	GetCuratedList(ctx context.Context, items []metadatapkg.CuratedItem, label string) ([]models.TrendingItem, error)
	// Trailer prequeue methods for 1080p YouTube trailers
	PrequeueTrailer(videoURL string) (string, error)
	GetTrailerPrequeueStatus(id string) (*metadatapkg.TrailerPrequeueItem, error)
	ServePrequeuedTrailer(id string, w http.ResponseWriter, r *http.Request) error
	// Progress tracking for long-running enrichment operations
	GetProgressSnapshot() metadatapkg.ProgressSnapshot
	// MDBList rating helpers for watchlist/list rating sort
	MDBListIsEnabled() bool
	GetMDBListAllRatings(ctx context.Context, imdbID, mediaType string) ([]models.Rating, error)
	GetMDBListAllRatingsCached(imdbID, mediaType string) []models.Rating
	// Poster helpers
	GetTextPosterURL(mediaType string, tmdbID int64, tvdbID int64) string
	GetCachedArtworkURLs(mediaType string, tmdbID int64, tvdbID int64) (string, string, []string)
	ApplyLocalizedArtwork(ctx context.Context, title *models.Title) bool
	GetCachedOverview(mediaType string, tmdbID int64, tvdbID int64) string
	// Top Ten aggregated ranking
	GetTopTen(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, error)
}

type trendingOptionsService interface {
	TrendingWithOptions(context.Context, string, metadatapkg.ShelfLoadOptions) ([]models.TrendingItem, error)
}

type tmdbListService interface {
	GetTMDBList(context.Context, metadatapkg.TMDBListOptions) ([]models.TrendingItem, int, error)
}

type tmdbSourceSearchService interface {
	SearchTMDBSources(context.Context, string, string) ([]metadatapkg.TMDBSourceResult, error)
}

type discoverByGenreOptionsService interface {
	DiscoverByGenreWithOptions(context.Context, string, int64, int, int, metadatapkg.ShelfLoadOptions) ([]models.TrendingItem, int, error)
}

type discoverByDecadeOptionsService interface {
	DiscoverByDecadeWithOptions(context.Context, string, int, int, int, metadatapkg.ShelfLoadOptions) ([]models.TrendingItem, int, error)
}

type movieTitleFieldsService interface {
	BatchMovieTitleFields(context.Context, []models.MovieDetailsQuery, []string) []models.BatchMovieTitleFieldsItem
}

func (h *MetadataHandler) SearchYouTubeVideos(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		query = strings.TrimSpace(r.URL.Query().Get("query"))
	}
	if query == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "query is required"})
		return
	}
	if len([]rune(query)) < 2 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "query must be at least 2 characters"})
		return
	}

	limit := 10
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil {
			limit = parsed
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 20 {
		limit = 20
	}

	results, err := h.Service.SearchYouTubeVideos(r.Context(), query, limit)
	if err != nil {
		log.Printf("[metadata] youtube search error query=%q err=%v", query, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if results == nil {
		results = []models.YouTubeVideoSearchResult{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(results)
}

type topTenDebugService interface {
	GetTopTenDebug(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, []metadatapkg.TopTenDebugEntry, error)
}

type topTenCandidatesService interface {
	GetTopTenCandidates(ctx context.Context, mediaType string, customListURLs []string) ([]models.TrendingItem, error)
}

var _ metadataService = (*metadatapkg.Service)(nil)

// userSettingsProvider retrieves per-user settings.
type userSettingsProvider interface {
	Get(userID string) (*models.UserSettings, error)
}

// historyServiceInterface provides access to watch history for filtering and watch state enrichment.
type historyServiceInterface interface {
	GetWatchHistoryItem(userID, mediaType, itemID string) (*models.WatchHistoryItem, error)
	ListWatchHistory(userID string) ([]models.WatchHistoryItem, error)
	ListContinueWatching(userID string) ([]models.SeriesWatchState, error)
	ListSeriesStates(userID string) ([]models.SeriesWatchState, error)
	ListPlaybackProgress(userID string) ([]models.PlaybackProgress, error)
}

type sharedShelfHistoryService interface {
	AggregatePopularTitles(eligibleUsers map[string]bool, windowDays, minViews int) []models.PopularTitle
	ListRecentWatches(eligibleUsers map[string]models.User, windowDays int, maxPerProfile int) []models.RecentWatch
}

// watchlistLister provides access to a user's watchlist for recommendations.
type watchlistLister interface {
	List(userID string) ([]models.WatchlistItem, error)
}

// usersServiceInterface provides access to user profiles for kids filtering.
type usersServiceInterface interface {
	Get(id string) (models.User, bool)
}

type sharedShelfUsersService interface {
	ListAll() []models.User
}

type accountsServiceInterface interface {
	Get(id string) (models.Account, bool)
}

type MetadataHandler struct {
	Service            metadataService
	CfgManager         *config.Manager
	UserSettings       userSettingsProvider
	ClientSettings     clientSettingsService
	HistoryService     historyServiceInterface
	UsersService       usersServiceInterface
	AccountsService    accountsServiceInterface
	WatchlistService   watchlistLister
	TraktClient        *trakt.Client
	SimklClient        *simkl.Client
	MDBListListsClient *mdblist.ListsClient
	PublicMetaDBClient *publicmetadb.Client
	LetterboxdClient   *letterboxd.Client
	stremioHTTPClient  *http.Client

	personalizedMu       sync.Mutex
	personalizedCache    map[string]personalizedRecommendationsCacheEntry
	personalizedInFlight map[string]*personalizedRecommendationsBuild
	tasteMu              sync.Mutex
	tasteCache           map[string]tasteProfileCacheEntry
	forYouShelvesCache   map[string]forYouShelvesCacheEntry

	popularCacheMu       sync.Mutex
	popularCache         *cachedPopularOnServer
	recentWatchesCacheMu sync.Mutex
	recentWatchesCache   *cachedRecentlyWatched
	stremioCatalogMu     sync.Mutex
	stremioCatalogCache  map[string]stremioShelfCatalogCacheEntry
}

func NewMetadataHandler(s metadataService, cfgManager *config.Manager) *MetadataHandler {
	h := &MetadataHandler{
		Service:              s,
		CfgManager:           cfgManager,
		personalizedCache:    make(map[string]personalizedRecommendationsCacheEntry),
		personalizedInFlight: make(map[string]*personalizedRecommendationsBuild),
		stremioCatalogCache:  make(map[string]stremioShelfCatalogCacheEntry),
	}
	h.stremioHTTPClient = newStremioShelfHTTPClient(h.stremioShelfHostPolicy)
	return h
}

// SetUserSettingsProvider sets the user settings provider for per-user settings.
func (h *MetadataHandler) SetUserSettingsProvider(provider userSettingsProvider) {
	h.UserSettings = provider
}

func (h *MetadataHandler) SetClientSettingsProvider(provider clientSettingsService) {
	h.ClientSettings = provider
}

// SetHistoryService sets the history service for filtering watched content.
func (h *MetadataHandler) SetHistoryService(service historyServiceInterface) {
	h.HistoryService = service
}

// SetUsersService sets the users service for kids profile filtering.
func (h *MetadataHandler) SetUsersService(service usersServiceInterface) {
	h.UsersService = service
}

// kidsRatingLimits resolves the (movie, tv) max ratings for a kids profile in
// rating mode. ok is false when no rating filtering should be applied (profile
// is not a kids profile, not in rating mode, or has no rating configured).
func (h *MetadataHandler) kidsRatingLimits(userID string) (movieRating, tvRating string, ok bool) {
	if userID == "" || h.UsersService == nil {
		return "", "", false
	}
	user, found := h.UsersService.Get(userID)
	if !found || !user.IsKidsProfile || user.KidsMode != "rating" {
		return "", "", false
	}
	movieRating = user.KidsMaxMovieRating
	tvRating = user.KidsMaxTVRating
	if movieRating == "" && tvRating == "" && user.KidsMaxRating != "" {
		movieRating = user.KidsMaxRating
		tvRating = user.KidsMaxRating
	}
	if movieRating == "" && tvRating == "" {
		return "", "", false
	}
	return movieRating, tvRating, true
}

// filterTrendingByKids enriches certifications and filters trending items by the
// kids rating limit for the given profile. It is a no-op for non-kids profiles
// or profiles not in rating mode.
func (h *MetadataHandler) filterTrendingByKids(ctx context.Context, userID string, service metadataService, items []models.TrendingItem) []models.TrendingItem {
	if user, ok := h.kidsProfile(userID); ok && isCuratedKidsUser(user) {
		if isKidsAllowedListRequest(ctx) {
			return items
		}
		return []models.TrendingItem{}
	}
	movieRating, tvRating, ok := h.kidsRatingLimits(userID)
	if !ok {
		return items
	}
	// Populate certifications so items without one aren't all fail-closed.
	service.EnrichTrendingCertifications(ctx, items)
	return kids.FilterTrendingByRatings(items, movieRating, tvRating)
}

// filterTitlesByKids enriches certifications and filters titles by the kids
// rating limit for the given profile. No-op for non-kids/rating profiles.
func (h *MetadataHandler) filterTitlesByKids(ctx context.Context, userID string, service metadataService, titles []models.Title) []models.Title {
	if user, ok := h.kidsProfile(userID); ok && isCuratedKidsUser(user) {
		return []models.Title{}
	}
	movieRating, tvRating, ok := h.kidsRatingLimits(userID)
	if !ok {
		return titles
	}
	service.EnrichTitleCertifications(ctx, titles)
	return kids.FilterTitlesByRatings(titles, movieRating, tvRating)
}

func (h *MetadataHandler) SetAccountsService(service accountsServiceInterface) {
	h.AccountsService = service
}

// SetWatchlistService sets the watchlist service for AI recommendations.
func (h *MetadataHandler) SetWatchlistService(service watchlistLister) {
	h.WatchlistService = service
}

func (h *MetadataHandler) SetTraktClient(client *trakt.Client) {
	h.TraktClient = client
}

// SetSimklClient sets the Simkl client for Simkl-backed home shelves.
func (h *MetadataHandler) SetSimklClient(client *simkl.Client) {
	h.SimklClient = client
}

// SetMDBListListsClient sets the MDBList lists client used for Letterboxd-backed
// home shelves (sourced via MDBList external lists).
func (h *MetadataHandler) SetMDBListListsClient(client *mdblist.ListsClient) {
	h.MDBListListsClient = client
}

// SetLetterboxdClient sets the public Letterboxd list client.
func (h *MetadataHandler) SetLetterboxdClient(client *letterboxd.Client) {
	h.LetterboxdClient = client
}

func (h *MetadataHandler) serviceForUser(userID string) metadataService {
	return metadataServiceForUser(h.Service, h.CfgManager, h.UserSettings, userID)
}

// DiscoverNewResponse wraps trending items with total count for pagination
type DiscoverNewResponse struct {
	MetadataPending bool                  `json:"metadataPending,omitempty"`
	Items           []models.TrendingItem `json:"items"`
	Total           int                   `json:"total"`
	UnfilteredTotal int                   `json:"unfilteredTotal,omitempty"` // Pre-filter total (only set when hideUnreleased is used)
	Genres          []string              `json:"genres,omitempty"`
	AlphabetBuckets []string              `json:"alphabetBuckets,omitempty"`
}

type TopTenResponse struct {
	Items []models.TrendingItem          `json:"items"`
	Total int                            `json:"total"`
	Debug []metadatapkg.TopTenDebugEntry `json:"debug,omitempty"`
}

func parseShelfLoadOptions(r *http.Request) metadatapkg.ShelfLoadOptions {
	opts := metadatapkg.ShelfLoadOptions{
		DeferArtwork:  strings.EqualFold(r.URL.Query().Get("deferArtwork"), "true"),
		Lite:          strings.ToLower(strings.TrimSpace(r.URL.Query().Get("lite"))) == "true",
		SortBy:        strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sortBy"))),
		SortDirection: strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sortDirection"))),
	}
	if artworkLimitStr := r.URL.Query().Get("artworkLimit"); artworkLimitStr != "" {
		if parsed, err := strconv.Atoi(artworkLimitStr); err == nil && parsed > 0 {
			opts.ArtworkLimit = parsed
		}
	}
	return opts
}

func (h *MetadataHandler) DiscoverNew(w http.ResponseWriter, r *http.Request) {
	mediaType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	service := h.serviceForUser(userID)
	hideUnreleased := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideUnreleased"))) == "true"
	hideWatched := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideWatched"))) == "true"
	// Parse optional pagination parameters
	limit := 0
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	offset := 0
	if offsetStr := r.URL.Query().Get("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	loadOpts := parseShelfLoadOptions(r)
	var items []models.TrendingItem
	var err error
	if svc, ok := service.(trendingOptionsService); ok {
		items, err = svc.TrendingWithOptions(r.Context(), mediaType, loadOpts)
	} else {
		items, err = service.Trending(r.Context(), mediaType)
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Track pre-filter total for explore card logic
	unfilteredTotal := len(items)

	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	if hideUnreleased {
		policy.IncludeMovies = false
		policy.IncludeShows = false
	}
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)

	// Apply watched filter if requested (requires userID and history service)
	if hideWatched && userID != "" && h.HistoryService != nil {
		items = filterWatchedItems(items, userID, h.HistoryService)
	}

	// Apply kids-profile limits (rating caps or curated-only).
	items = h.filterTrendingByKids(r.Context(), userID, service, items)

	// Enrich with pre-computed watch state if user context is available
	if userID != "" && h.HistoryService != nil {
		wh, whErr := h.HistoryService.ListWatchHistory(userID)
		if whErr == nil {
			cw, _ := h.HistoryService.ListSeriesStates(userID)
			pp, _ := h.HistoryService.ListPlaybackProgress(userID)
			idx := buildWatchStateIndex(wh, cw, pp)
			enrichTrendingItems(items, idx, service, strings.EqualFold(r.URL.Query().Get("includeUnwatchedCounts"), "true"))
		}
	}

	// Apply the shared query before pagination.
	enrichTrendingRatings(items, service)
	genres := displayListGenres(items)
	query := parseDisplayListQuery(r)
	alphabet := displayListAlphabetBuckets(items, query)
	if query.Active() {
		items = query.Apply(items)
	}

	// Apply pagination
	total := len(items)
	if offset > 0 {
		if offset >= total {
			items = []models.TrendingItem{}
		} else {
			items = items[offset:]
		}
	}
	if limit > 0 && limit < len(items) {
		items = items[:limit]
	}

	w.Header().Set("Content-Type", "application/json")
	resp := DiscoverNewResponse{Items: items, Total: total, Genres: genres, AlphabetBuckets: alphabet}
	if hideUnreleased || hideWatched {
		resp.UnfilteredTotal = unfilteredTotal
	}
	json.NewEncoder(w).Encode(resp)
}
