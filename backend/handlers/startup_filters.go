package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	metadatapkg "novastream/services/metadata"
	"novastream/services/playback"

	"github.com/gorilla/mux"
)

func (h *StartupHandler) filterHiddenTrendingItems(userID string, items []models.TrendingItem) []models.TrendingItem {
	if h.hiddenItems == nil || len(items) == 0 {
		return items
	}
	out := items[:0]
	for _, item := range items {
		externalIDs := make(map[string]string, 3)
		if item.Title.TMDBID > 0 {
			externalIDs["tmdb"] = strconv.FormatInt(item.Title.TMDBID, 10)
		}
		if item.Title.TVDBID > 0 {
			externalIDs["tvdb"] = strconv.FormatInt(item.Title.TVDBID, 10)
		}
		if strings.TrimSpace(item.Title.IMDBID) != "" {
			externalIDs["imdb"] = item.Title.IMDBID
		}
		if h.hiddenItems.IsHidden(userID, item.Title.MediaType, item.Title.ID, externalIDs) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func (h *StartupHandler) withPrequeueStatus(userID string, items []models.SeriesWatchState) []models.SeriesWatchState {
	if h.prequeueStore == nil || len(items) == 0 {
		return items
	}

	for i := range items {
		entry, ok := h.prequeueStore.GetByTitleUser(items[i].SeriesID, userID)
		if !ok || entry == nil || !startupPrequeueMatchesContinueWatchingItem(entry, items[i]) {
			continue
		}
		items[i].PrequeueID = entry.ID
		items[i].PrequeueStatus = string(entry.Status)
	}

	return items
}

func startupPrequeueMatchesContinueWatchingItem(entry *playback.PrequeueEntry, item models.SeriesWatchState) bool {
	if entry == nil {
		return false
	}
	if item.NextEpisode == nil {
		return entry.TargetEpisode == nil
	}
	if entry.TargetEpisode == nil {
		return false
	}
	return entry.TargetEpisode.SeasonNumber == item.NextEpisode.SeasonNumber &&
		entry.TargetEpisode.EpisodeNumber == item.NextEpisode.EpisodeNumber
}

func selectStartupWatchlistItems(items []models.WatchlistItem, shelfLimit, overflowCount int) []models.WatchlistItem {
	if shelfLimit <= 0 || len(items) <= shelfLimit || overflowCount <= 0 {
		if shelfLimit > 0 && len(items) > shelfLimit {
			return items[:shelfLimit]
		}
		return items
	}

	result := append([]models.WatchlistItem(nil), items[:shelfLimit]...)
	seen := make(map[string]struct{}, len(result)*2)
	for _, item := range result {
		addStartupIdentityKeys(seen, startupWatchlistIdentityKeys(item))
	}

	fallback := make([]models.WatchlistItem, 0, overflowCount)
	fallbackSeen := make(map[string]struct{}, overflowCount*2)
	for _, item := range items[shelfLimit:] {
		keys := startupWatchlistIdentityKeys(item)
		if hasStartupIdentityKey(seen, keys) {
			continue
		}
		if !startupWatchlistHasUsableExploreArtwork(item) {
			if !hasStartupIdentityKey(fallbackSeen, keys) {
				fallback = append(fallback, item)
				addStartupIdentityKeys(fallbackSeen, keys)
			}
			continue
		}
		result = append(result, item)
		addStartupIdentityKeys(seen, keys)
		if len(result) >= shelfLimit+overflowCount {
			break
		}
	}
	for _, item := range fallback {
		if len(result) >= shelfLimit+overflowCount {
			break
		}
		keys := startupWatchlistIdentityKeys(item)
		if hasStartupIdentityKey(seen, keys) {
			continue
		}
		result = append(result, item)
		addStartupIdentityKeys(seen, keys)
	}
	return result
}

// selectStartupContinueWatchingItems applies the startup recency cap but always
// retains continue-watching series whose next episode has not aired yet. The home
// "My Upcoming" shelf is derived from the continue-watching list, so a
// stale-but-upcoming series (e.g. a returning show last watched months ago) would
// otherwise silently drop off once newer activity pushed it past the cap.
func selectStartupContinueWatchingItems(items []models.SeriesWatchState, shelfLimit, overflowCount int) []models.SeriesWatchState {
	capped := selectStartupContinueWatchingCapped(items, shelfLimit, overflowCount)
	return appendUpcomingContinueWatchingItems(capped, items)
}

func selectStartupContinueWatchingCapped(items []models.SeriesWatchState, shelfLimit, overflowCount int) []models.SeriesWatchState {
	if shelfLimit <= 0 || len(items) <= shelfLimit || overflowCount <= 0 {
		if shelfLimit > 0 && len(items) > shelfLimit {
			return items[:shelfLimit]
		}
		return items
	}

	result := append([]models.SeriesWatchState(nil), items[:shelfLimit]...)
	seen := make(map[string]struct{}, len(result)*2)
	for _, item := range result {
		addStartupIdentityKeys(seen, startupContinueWatchingIdentityKeys(item))
	}

	fallback := make([]models.SeriesWatchState, 0, overflowCount)
	fallbackSeen := make(map[string]struct{}, overflowCount*2)
	for _, item := range items[shelfLimit:] {
		keys := startupContinueWatchingIdentityKeys(item)
		if hasStartupIdentityKey(seen, keys) {
			continue
		}
		if !startupContinueWatchingHasUsableExploreArtwork(item) {
			if !hasStartupIdentityKey(fallbackSeen, keys) {
				fallback = append(fallback, item)
				addStartupIdentityKeys(fallbackSeen, keys)
			}
			continue
		}
		result = append(result, item)
		addStartupIdentityKeys(seen, keys)
		if len(result) >= shelfLimit+overflowCount {
			break
		}
	}
	for _, item := range fallback {
		if len(result) >= shelfLimit+overflowCount {
			break
		}
		keys := startupContinueWatchingIdentityKeys(item)
		if hasStartupIdentityKey(seen, keys) {
			continue
		}
		result = append(result, item)
		addStartupIdentityKeys(seen, keys)
	}
	return result
}

// appendUpcomingContinueWatchingItems appends any continue-watching series with an
// unreleased next episode that the recency cap excluded, deduplicating against the
// already-selected items. This keeps the "My Upcoming" home shelf complete without
// inflating the startup payload with the full continue-watching list.
func appendUpcomingContinueWatchingItems(result, all []models.SeriesWatchState) []models.SeriesWatchState {
	if len(result) >= len(all) {
		return result
	}
	seen := make(map[string]struct{}, len(result)*2)
	for _, item := range result {
		addStartupIdentityKeys(seen, startupContinueWatchingIdentityKeys(item))
	}
	for _, item := range all {
		if !continueWatchingHasUpcomingEpisode(item) {
			continue
		}
		keys := startupContinueWatchingIdentityKeys(item)
		if hasStartupIdentityKey(seen, keys) {
			continue
		}
		result = append(result, item)
		addStartupIdentityKeys(seen, keys)
	}
	return result
}

// continueWatchingHasUpcomingEpisode reports whether the series' next episode has a
// known air date that is still in the future. Mirrors the frontend
// isUpcomingContinueWatchingItem/isEpisodeUnreleased helpers so the "My Upcoming"
// shelf stays in sync with what the backend ships.
func continueWatchingHasUpcomingEpisode(item models.SeriesWatchState) bool {
	next := item.NextEpisode
	if next == nil || strings.TrimSpace(next.AirDate) == "" {
		return false
	}
	now := time.Now()
	if ts := strings.TrimSpace(next.AirDateTimeUTC); ts != "" {
		if airDT, err := time.Parse(time.RFC3339, ts); err == nil {
			return airDT.After(now)
		}
	}
	// Date-only fallback: compare against the start of today in local time.
	if airDate, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(next.AirDate), now.Location()); err == nil {
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		return airDate.After(today)
	}
	return false
}

func startupWatchlistHasUsableExploreArtwork(item models.WatchlistItem) bool {
	return isUsableStartupExploreArtworkURL(item.PosterURL)
}

func startupContinueWatchingHasUsableExploreArtwork(item models.SeriesWatchState) bool {
	return isUsableStartupExploreArtworkURL(item.PosterURL) ||
		isUsableStartupExploreArtworkURL(item.TextPosterURL) ||
		isUsableStartupExploreArtworkURL(item.BackdropURL)
}

func isUsableStartupExploreArtworkURL(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "metadata-static.plex.tv") ||
		strings.Contains(lower, "via.placeholder.com") ||
		strings.Contains(lower, "text=no+image") ||
		strings.Contains(lower, "text=loading") {
		return false
	}
	return true
}

func startupWatchlistIdentityKeys(item models.WatchlistItem) []string {
	return startupMediaIdentityKeys(item.MediaType, item.ID, item.Name, item.Year, item.ExternalIDs)
}

func startupContinueWatchingIdentityKeys(item models.SeriesWatchState) []string {
	return startupMediaIdentityKeys("series", item.SeriesID, item.SeriesTitle, item.Year, item.ExternalIDs)
}

func startupMediaIdentityKeys(mediaType, id, name string, year int, externalIDs map[string]string) []string {
	media := strings.ToLower(strings.TrimSpace(mediaType))
	if media == "" {
		media = "unknown"
	}
	keys := make([]string, 0, 5)
	if normalizedName := normalizeStartupIdentityPart(name); normalizedName != "" {
		if year > 0 {
			keys = append(keys, fmt.Sprintf("%s:title:%s:%d", media, normalizedName, year))
		} else {
			keys = append(keys, fmt.Sprintf("%s:title:%s", media, normalizedName))
		}
	}
	for _, provider := range []string{"tmdb", "tvdb", "imdb"} {
		if value := normalizeStartupIdentityPart(externalIDs[provider]); value != "" {
			keys = append(keys, fmt.Sprintf("%s:%s:%s", media, provider, value))
		}
	}
	if normalizedID := normalizeStartupIdentityPart(id); normalizedID != "" {
		keys = append(keys, fmt.Sprintf("%s:id:%s", media, normalizedID))
	}
	return keys
}

func normalizeStartupIdentityPart(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(value))), " ")
}

func addStartupIdentityKeys(seen map[string]struct{}, keys []string) {
	for _, key := range keys {
		seen[key] = struct{}{}
	}
}

func hasStartupIdentityKey(seen map[string]struct{}, keys []string) bool {
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			return true
		}
	}
	return false
}

// SetUsersProvider sets the users service for kids profile filtering.
func (h *StartupHandler) SetUsersProvider(provider usersServiceInterface) {
	h.usersProvider = provider
}

// SetLocalMedia injects the local media service for home shelf defaults.
func (h *StartupHandler) SetLocalMedia(lm localLibraryLister) {
	h.localMedia = lm
}

// Options handles CORS preflight for the startup endpoint.
func (h *StartupHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *StartupHandler) buildStartupHomeShelves(ctx context.Context, sourceReq *http.Request, userID string, shelves []models.ShelfConfig, homeShelfLimit int, hideWatched bool, clientID string) (map[string]StartupHomeShelfResponse, map[string]string) {
	if h.displayList == nil {
		return nil, nil
	}
	return buildStartupHomeShelvesWithHandler(ctx, sourceReq, userID, shelves, homeShelfLimit, hideWatched, clientID, h.displayList.Get)
}

func buildStartupHomeShelvesWithHandler(ctx context.Context, sourceReq *http.Request, userID string, shelves []models.ShelfConfig, homeShelfLimit int, hideWatched bool, clientID string, get http.HandlerFunc) (map[string]StartupHomeShelfResponse, map[string]string) {
	out := make(map[string]StartupHomeShelfResponse)
	errs := make(map[string]string)
	type result struct {
		id       string
		response StartupHomeShelfResponse
		err      string
	}
	results := make(chan result, len(shelves))
	slots := make(chan struct{}, 4)
	pending := make(map[string]bool)
	for _, shelf := range shelves {
		if !shelf.Enabled || !isStartupFetchableCustomShelf(shelf) {
			continue
		}
		query, ok := startupDisplayListQueryForShelf(shelf, homeShelfLimit, hideWatched, clientID)
		if !ok {
			continue
		}
		if view := sourceReq.URL.Query().Get("homeView"); config.IsHomeViewID(view) {
			query.Set("homeView", view)
		}
		pending[shelf.ID] = true
		go func(id string, query url.Values) {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			req := sourceReq.Clone(ctx)
			req.Method = http.MethodGet
			req.URL = &url.URL{Path: "/api/users/" + url.PathEscape(userID) + "/display-list", RawQuery: query.Encode()}
			req = mux.SetURLVars(req, map[string]string{"userID": userID})
			rec := httptest.NewRecorder()
			get(rec, req)
			item := result{id: id}
			if rec.Code >= http.StatusBadRequest {
				item.err = strings.TrimSpace(rec.Body.String())
				if item.err == "" {
					item.err = http.StatusText(rec.Code)
				}
			} else if err := json.NewDecoder(rec.Body).Decode(&item.response); err != nil {
				item.err = err.Error()
			} else {
				if item.response.Items == nil {
					item.response.Items = []models.TrendingItem{}
				}
				if item.response.Total == 0 {
					item.response.Total = len(item.response.Items)
				}
			}
			results <- item
		}(shelf.ID, query)
	}
	// Only this goroutine owns response maps. Buffered results let handlers that
	// ignore cancellation finish safely without extending the startup deadline.
	for len(pending) > 0 {
		select {
		case item := <-results:
			delete(pending, item.id)
			if item.err != "" {
				errs[item.id] = item.err
			} else {
				out[item.id] = item.response
			}
		case <-ctx.Done():
			for id := range pending {
				errs[id] = ctx.Err().Error()
			}
			return out, errs
		}
	}
	return out, errs
}

func isStartupFetchableCustomShelf(shelf models.ShelfConfig) bool {
	switch strings.ToLower(strings.TrimSpace(shelf.Type)) {
	case "mdblist":
		return strings.TrimSpace(shelf.ListURL) != ""
	case "stremio":
		return strings.TrimSpace(shelf.AddonManifestURL) != "" &&
			strings.TrimSpace(shelf.AddonCatalogType) != "" &&
			strings.TrimSpace(shelf.AddonCatalogID) != ""
	case "tmdb":
		return strings.TrimSpace(shelf.TMDBSourceType) == metadatapkg.TMDBSourceCustomDiscover ||
			(strings.TrimSpace(shelf.TMDBSourceType) != "" && strings.TrimSpace(shelf.TMDBSourceID) != "")
	case "trakt":
		return strings.TrimSpace(shelf.TraktAccountID) != "" && strings.TrimSpace(shelf.TraktListType) != ""
	case "publicmetadb":
		return strings.TrimSpace(shelf.PublicMetaDBAccountID) != "" && strings.TrimSpace(shelf.PublicMetaDBListID) != ""
	case "simkl":
		return strings.TrimSpace(shelf.SimklAccountID) != "" && strings.TrimSpace(shelf.SimklMediaType) != ""
	case "letterboxd":
		return strings.TrimSpace(shelf.LetterboxdListID) != "" || strings.TrimSpace(shelf.LetterboxdListURL) != ""
	case "genre":
		_, _, ok := parseStartupGenreShelfID(shelf.ID)
		return ok
	case "decade":
		_, _, ok := parseStartupDecadeShelfID(shelf.ID)
		return ok
	default:
		switch shelf.ID {
		case "popular-on-server", "recently-watched", "permanent-prequeue":
			return true
		default:
			return false
		}
	}
}
