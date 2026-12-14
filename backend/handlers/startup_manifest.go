package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/history"
	"novastream/services/kids"
)

func startupDisplayListQueryForShelf(shelf models.ShelfConfig, homeShelfLimit int, hideWatched bool, clientID string) (url.Values, bool) {
	limit := startupCustomShelfFetchLimit(shelf, homeShelfLimit)
	query := url.Values{}
	query.Set("shelfPhase", "cards")
	query.Set("deferArtwork", "true")
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if shelf.HideUnreleased {
		query.Set("hideUnreleased", "true")
	}
	if hideWatched {
		query.Set("hideWatched", "true")
	}
	if strings.TrimSpace(clientID) != "" {
		query.Set("clientId", strings.TrimSpace(clientID))
	}
	if strings.TrimSpace(shelf.Name) != "" {
		query.Set("name", shelf.Name)
	}

	switch strings.ToLower(strings.TrimSpace(shelf.Type)) {
	case "mdblist":
		query.Set("source", "mdblist")
		query.Set("url", strings.TrimSpace(shelf.ListURL))
	case "stremio":
		query.Set("source", "stremio")
		query.Set("manifestUrl", strings.TrimSpace(shelf.AddonManifestURL))
		query.Set("catalogType", strings.TrimSpace(shelf.AddonCatalogType))
		query.Set("catalogId", strings.TrimSpace(shelf.AddonCatalogID))
	case "tmdb":
		query.Set("source", "tmdb-list")
		query.Set("sourceType", strings.TrimSpace(shelf.TMDBSourceType))
		query.Set("sourceId", strings.TrimSpace(shelf.TMDBSourceID))
		query.Set("mediaType", strings.TrimSpace(shelf.TMDBMediaType))
		query.Set("sort", strings.TrimSpace(shelf.Sort))
		query.Set("discoverQuery", strings.TrimSpace(shelf.TMDBDiscoverQuery))
		query.Set("lite", "true")
		query.Set("artworkLimit", strconv.Itoa(minInt(limit, homeShelfLimit+startupExploreCollageItemCount)))
	case "trakt":
		query.Set("source", "trakt-list")
		query.Set("accountId", strings.TrimSpace(shelf.TraktAccountID))
		query.Set("listType", strings.TrimSpace(shelf.TraktListType))
		if strings.TrimSpace(shelf.TraktListID) != "" {
			query.Set("listId", strings.TrimSpace(shelf.TraktListID))
		}
	case "publicmetadb":
		query.Set("source", "publicmetadb-list")
		query.Set("accountId", strings.TrimSpace(shelf.PublicMetaDBAccountID))
		query.Set("listId", strings.TrimSpace(shelf.PublicMetaDBListID))
	case "simkl":
		query.Set("source", "simkl-list")
		query.Set("accountId", strings.TrimSpace(shelf.SimklAccountID))
		query.Set("mediaType", strings.TrimSpace(shelf.SimklMediaType))
		if strings.TrimSpace(shelf.SimklListType) != "" {
			query.Set("listType", strings.TrimSpace(shelf.SimklListType))
		}
	case "letterboxd":
		query.Set("source", "letterboxd-list")
		if strings.TrimSpace(shelf.LetterboxdListID) != "" {
			query.Set("listId", strings.TrimSpace(shelf.LetterboxdListID))
		}
		if strings.TrimSpace(shelf.LetterboxdListURL) != "" {
			query.Set("listUrl", strings.TrimSpace(shelf.LetterboxdListURL))
		}
	case "genre":
		genreID, mediaType, ok := parseStartupGenreShelfID(shelf.ID)
		if !ok {
			return nil, false
		}
		query.Set("source", "genre")
		query.Set("genreId", strconv.FormatInt(genreID, 10))
		query.Set("mediaType", mediaType)
		query.Set("lite", "true")
		query.Set("artworkLimit", strconv.Itoa(minInt(limit, homeShelfLimit+startupExploreCollageItemCount)))
	case "decade":
		decade, mediaType, ok := parseStartupDecadeShelfID(shelf.ID)
		if !ok {
			return nil, false
		}
		query.Set("source", "decade")
		query.Set("decade", strconv.Itoa(decade))
		query.Set("mediaType", mediaType)
		query.Set("lite", "true")
		query.Set("artworkLimit", strconv.Itoa(minInt(limit, homeShelfLimit+startupExploreCollageItemCount)))
	default:
		switch shelf.ID {
		case "popular-on-server":
			query.Set("source", "popular-on-server")
			if shelf.ActivityWindowDays > 0 {
				query.Set("activityWindowDays", strconv.Itoa(shelf.ActivityWindowDays))
			}
			if shelf.MinimumProfiles > 0 {
				query.Set("minimumProfiles", strconv.Itoa(shelf.MinimumProfiles))
			}
			return query, true
		case "recently-watched":
			query.Set("source", "recently-watched")
			if shelf.ActivityWindowDays > 0 {
				query.Set("activityWindowDays", strconv.Itoa(shelf.ActivityWindowDays))
			}
			if shelf.MaxItemsPerProfile > 0 {
				query.Set("maxItemsPerProfile", strconv.Itoa(shelf.MaxItemsPerProfile))
			}
			return query, true
		case "permanent-prequeue":
			query.Set("source", "permanent-prequeue")
			return query, true
		default:
			return nil, false
		}
	}
	return query, true
}

func startupCustomShelfFetchLimit(shelf models.ShelfConfig, homeShelfLimit int) int {
	if homeShelfLimit <= 0 {
		homeShelfLimit = defaultStartupShelfLimit
	}
	shelfType := strings.ToLower(strings.TrimSpace(shelf.Type))
	if shelf.Limit > 0 {
		if shelfType == "tmdb" {
			return minInt(shelf.Limit, startupTMDBShelfLimit)
		}
		if shelf.Limit >= homeShelfLimit {
			return maxInt(shelf.Limit, homeShelfLimit+startupExploreCollageItemCount)
		}
		return shelf.Limit
	}
	switch shelfType {
	case "tmdb":
		return startupTMDBShelfLimit
	case "genre", "decade":
		return maxInt(homeShelfLimit, 50)
	default:
		return homeShelfLimit + startupExploreCollageItemCount
	}
}

func parseStartupGenreShelfID(id string) (int64, string, bool) {
	parts := strings.Split(strings.TrimSpace(id), "-")
	if len(parts) != 3 || parts[0] != "genre" {
		return 0, "", false
	}
	genreID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || genreID <= 0 || (parts[2] != "movie" && parts[2] != "tv") {
		return 0, "", false
	}
	return genreID, parts[2], true
}

func parseStartupDecadeShelfID(id string) (int, string, bool) {
	parts := strings.Split(strings.TrimSpace(id), "-")
	if len(parts) != 3 || parts[0] != "decade" {
		return 0, "", false
	}
	decade, err := strconv.Atoi(parts[1])
	if err != nil || decade < 1800 || (parts[2] != "movie" && parts[2] != "tv") {
		return 0, "", false
	}
	return decade, parts[2], true
}

func buildHomeShelfManifest(shelves []models.ShelfConfig) []HomeShelfManifest {
	out := make([]HomeShelfManifest, 0, len(shelves))
	for _, shelf := range shelves {
		entry := HomeShelfManifest{
			ID:             shelf.ID,
			Type:           shelf.Type,
			Enabled:        shelf.Enabled,
			Order:          shelf.Order,
			Limit:          shelf.Limit,
			HideUnreleased: shelf.HideUnreleased,
			SourceKey:      homeShelfSourceKey(shelf),
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Order == out[j].Order {
			return out[i].ID < out[j].ID
		}
		return out[i].Order < out[j].Order
	})
	return out
}

func homeShelfSourceKey(shelf models.ShelfConfig) string {
	switch shelf.Type {
	case "mdblist":
		return "mdblist:" + strings.TrimSpace(shelf.ListURL)
	case "stremio":
		return fmt.Sprintf("stremio:%s:%s:%s", hashForManifest(strings.TrimSpace(shelf.AddonManifestURL)), shelf.AddonCatalogType, shelf.AddonCatalogID)
	case "tmdb":
		return fmt.Sprintf("tmdb:%s:%s:%s:%s:%s", shelf.TMDBSourceType, shelf.TMDBSourceID, shelf.TMDBMediaType, shelf.Sort, shelf.TMDBDiscoverQuery)
	case "trakt":
		return fmt.Sprintf("trakt:%s:%s:%s", shelf.TraktAccountID, shelf.TraktListType, shelf.TraktListID)
	case "publicmetadb":
		return fmt.Sprintf("publicmetadb:%s:%s", shelf.PublicMetaDBAccountID, shelf.PublicMetaDBListID)
	case "simkl":
		return fmt.Sprintf("simkl:%s:%s:%s", shelf.SimklAccountID, shelf.SimklMediaType, shelf.SimklListType)
	case "letterboxd":
		return fmt.Sprintf("letterboxd:%s:%s", shelf.LetterboxdListID, shelf.LetterboxdListURL)
	case "library":
		return "library:" + strings.TrimSpace(shelf.LibraryID)
	case "genre", "decade", "collection-hub", "local-library":
		return shelf.Type + ":" + shelf.ID
	default:
		switch shelf.ID {
		case "popular-on-server":
			return fmt.Sprintf("popular-on-server:%d:%d", shelf.ActivityWindowDays, shelf.MinimumProfiles)
		case "recently-watched":
			return fmt.Sprintf("recently-watched:%d:%d", shelf.ActivityWindowDays, shelf.MaxItemsPerProfile)
		case "permanent-prequeue":
			return "permanent-prequeue"
		}
		if strings.TrimSpace(shelf.ListURL) != "" {
			return "mdblist:" + strings.TrimSpace(shelf.ListURL)
		}
		return shelf.ID
	}
}

func watchlistManifestHash(items []models.WatchlistItem) string {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, fmt.Sprintf("%s:%s:%s:%d", item.MediaType, item.ID, item.Name, item.Year))
	}
	sort.Strings(keys)
	return hashForManifest(keys)
}

func cachedEpisodeCountsManifestHash(items []models.WatchlistItem, metadata any) string {
	provider, ok := metadata.(releasedEpisodeCountProvider)
	if !ok {
		return ""
	}
	counts := make([]string, 0, len(items))
	for _, item := range items {
		if mediaidentity.NormalizeMediaType(item.MediaType) != "series" {
			continue
		}
		count, cached := provider.GetCachedReleasedEpisodeCount(seriesEpisodeCountQuery(item))
		if !cached {
			counts = append(counts, item.ID+":missing")
			continue
		}
		counts = append(counts, fmt.Sprintf("%s:%d", item.ID, count))
	}
	sort.Strings(counts)
	return hashForManifest(counts)
}

func hashForManifest(values ...interface{}) string {
	data, err := json.Marshal(values)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// applyFilters applies release visibility, hideWatched, and kids rating filters to trending items.
func (h *StartupHandler) applyFilters(items []models.TrendingItem, userID string, policy unreleasedVisibilityPolicy, hideWatched bool) []models.TrendingItem {
	items = filterTrendingItemsByUnreleasedVisibility(items, policy)
	if hideWatched && userID != "" && h.history != nil {
		items = filterWatchedItems(items, userID, h.history)
	}
	// Apply kids rating filter
	if userID != "" && h.usersProvider != nil {
		if user, ok := h.usersProvider.Get(userID); ok && user.IsKidsProfile {
			if isCuratedKidsUser(user) {
				return []models.TrendingItem{}
			}
			if user.KidsMode == "rating" {
				movieRating := user.KidsMaxMovieRating
				tvRating := user.KidsMaxTVRating
				if movieRating == "" && tvRating == "" && user.KidsMaxRating != "" {
					movieRating = user.KidsMaxRating
					tvRating = user.KidsMaxRating
				}
				items = kids.FilterTrendingByRatings(items, movieRating, tvRating)
			}
		}
	}
	return items
}

// mergeProgressIntoContinueWatching computes PercentWatched, ResumePercent and
// the server resume state for each continue-watching item. The logic lives in
// the history service so every Continue Watching response shares it.
func mergeProgressIntoContinueWatching(items []models.SeriesWatchState, progress []models.PlaybackProgress) []models.SeriesWatchState {
	return history.MergeProgressIntoContinueWatching(items, progress)
}

// slimTrendingItems strips heavy Title fields (releases, trailers, ratings,
// credits, etc.) that the home screen doesn't render. This typically saves
// ~10 KB per movie (92 per-country release entries) and removes trailers,
// ratings, credits, and collection metadata.
func slimTrendingItems(items []models.TrendingItem) []models.TrendingItem {
	slim := make([]models.TrendingItem, len(items))
	for i, item := range items {
		slim[i] = models.TrendingItem{
			Rank: item.Rank,
			Title: models.Title{
				ID:                item.Title.ID,
				Name:              item.Title.Name,
				OriginalName:      item.Title.OriginalName,
				Overview:          item.Title.Overview,
				Year:              item.Title.Year,
				Language:          item.Title.Language,
				Poster:            item.Title.Poster,
				TextPoster:        item.Title.TextPoster,
				Backdrop:          item.Title.Backdrop,
				TextBackdrop:      item.Title.TextBackdrop,
				Backdrops:         item.Title.Backdrops,
				MediaType:         item.Title.MediaType,
				TVDBID:            item.Title.TVDBID,
				IMDBID:            item.Title.IMDBID,
				TMDBID:            item.Title.TMDBID,
				Status:            item.Title.Status,
				LifecycleStatus:   item.Title.LifecycleStatus,
				Theatrical:        item.Title.Theatrical,
				HomeRelease:       item.Title.HomeRelease,
				Certification:     item.Title.Certification,
				Genres:            item.Title.Genres,
				CardSubtitle:      item.Title.CardSubtitle,
				CardImage:         item.Title.CardImage,
				ForceTitleOverlay: item.Title.ForceTitleOverlay,
			},
		}
	}
	return slim
}
