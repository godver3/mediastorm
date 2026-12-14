package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/models"
	metadatapkg "novastream/services/metadata"
	"novastream/services/trakt"

	"golang.org/x/sync/errgroup"
)

func (h *MetadataHandler) fetchTraktShelfItems(ctx context.Context, settings config.Settings, accounts []config.TraktAccount, listType, listID string) ([]traktShelfSourceItem, error) {
	_ = settings
	if ctx == nil {
		ctx = context.Background()
	}

	// Fetch each account concurrently with its own credential-bound client.
	// Never mutate the shared TraktClient's credentials here: Home loads
	// several shelves (and accounts) at once, so in-place credential updates
	// would race and could send one account's app key with another's token.
	perAccount := make([][]traktShelfSourceItem, len(accounts))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for i := range accounts {
		accountCopy := accounts[i]
		g.Go(func() error {
			accessToken, err := h.TraktClient.EnsureValidToken(&accountCopy, h.CfgManager)
			if err != nil {
				return fmt.Errorf("validate trakt token for %s: %w", accountCopy.Name, err)
			}
			if accessToken == "" {
				return nil
			}
			client := h.TraktClient.ForAccount(&accountCopy)

			var normalizedItems []traktShelfSourceItem
			switch listType {
			case "watchlist":
				watchlistItems, err := client.GetAllWatchlistCached(gctx, accountCopy.ID, accessToken)
				if err != nil {
					return fmt.Errorf("fetch trakt watchlist for %s: %w", accountCopy.Name, err)
				}
				for _, item := range watchlistItems {
					if normalized, ok := normalizeTraktWatchlistItem(item); ok {
						normalizedItems = append(normalizedItems, normalized)
					}
				}
			case "custom":
				listItems, err := client.GetAllListItemsCached(gctx, accountCopy.ID, accessToken, listID)
				if err != nil {
					return fmt.Errorf("fetch trakt list for %s: %w", accountCopy.Name, err)
				}
				for _, item := range listItems {
					if normalized, ok := normalizeTraktCustomListItem(item); ok {
						normalizedItems = append(normalizedItems, normalized)
					}
				}
			}
			perAccount[i] = normalizedItems
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	// Merge in account order so dedupe tie-breaking stays deterministic.
	seen := make(map[string]traktShelfDedupeItem)
	for _, accountItems := range perAccount {
		for _, item := range accountItems {
			upsertTraktShelfItem(seen, item)
		}
	}

	items := make([]traktShelfSourceItem, 0, len(seen))
	for _, entry := range seen {
		items = append(items, entry.item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].ListedAt > items[j].ListedAt
	})
	return items, nil
}

func normalizeTraktWatchlistItem(item trakt.WatchlistItem) (traktShelfSourceItem, bool) {
	switch {
	case item.Movie != nil:
		ids := trakt.IDsToMap(item.Movie.IDs)
		return traktShelfSourceItem{
			Title:     item.Movie.Title,
			Year:      item.Movie.Year,
			MediaType: "movie",
			IMDBID:    ids["imdb"],
			TMDBID:    ids["tmdb"],
			TVDBID:    ids["tvdb"],
			TraktID:   ids["trakt"],
			ListedAt:  item.ListedAt.Unix(),
		}, true
	case item.Show != nil:
		ids := trakt.IDsToMap(item.Show.IDs)
		return traktShelfSourceItem{
			Title:     item.Show.Title,
			Year:      item.Show.Year,
			MediaType: "series",
			IMDBID:    ids["imdb"],
			TMDBID:    ids["tmdb"],
			TVDBID:    ids["tvdb"],
			TraktID:   ids["trakt"],
			ListedAt:  item.ListedAt.Unix(),
		}, true
	default:
		return traktShelfSourceItem{}, false
	}
}

func normalizeTraktCustomListItem(item trakt.ListItem) (traktShelfSourceItem, bool) {
	switch {
	case item.Movie != nil:
		ids := trakt.IDsToMap(item.Movie.IDs)
		return traktShelfSourceItem{
			Title:     item.Movie.Title,
			Year:      item.Movie.Year,
			MediaType: "movie",
			IMDBID:    ids["imdb"],
			TMDBID:    ids["tmdb"],
			TVDBID:    ids["tvdb"],
			TraktID:   ids["trakt"],
			ListedAt:  item.ListedAt.Unix(),
		}, true
	case item.Show != nil:
		ids := trakt.IDsToMap(item.Show.IDs)
		return traktShelfSourceItem{
			Title:     item.Show.Title,
			Year:      item.Show.Year,
			MediaType: "series",
			IMDBID:    ids["imdb"],
			TMDBID:    ids["tmdb"],
			TVDBID:    ids["tvdb"],
			TraktID:   ids["trakt"],
			ListedAt:  item.ListedAt.Unix(),
		}, true
	default:
		return traktShelfSourceItem{}, false
	}
}

func upsertTraktShelfItem(seen map[string]traktShelfDedupeItem, item traktShelfSourceItem) {
	keyParts := []string{item.MediaType}
	switch {
	case item.IMDBID != "":
		keyParts = append(keyParts, "imdb", item.IMDBID)
	case item.TMDBID != "":
		keyParts = append(keyParts, "tmdb", item.TMDBID)
	case item.TVDBID != "":
		keyParts = append(keyParts, "tvdb", item.TVDBID)
	case item.TraktID != "":
		keyParts = append(keyParts, "trakt", item.TraktID)
	default:
		keyParts = append(keyParts, "title", strings.ToLower(strings.TrimSpace(item.Title)), strconv.Itoa(item.Year))
	}
	key := strings.Join(keyParts, ":")
	existing, ok := seen[key]
	if !ok || item.ListedAt > existing.item.ListedAt {
		seen[key] = traktShelfDedupeItem{item: item}
	}
}

var validSimklShelfMediaTypes = map[string]bool{"movies": true, "shows": true, "anime": true}

// SimklList returns enriched items from a Simkl status bucket for home shelves.
func (h *MetadataHandler) SimklList(w http.ResponseWriter, r *http.Request) {
	if h.SimklClient == nil {
		writeJSONError(w, "simkl client unavailable", http.StatusInternalServerError)
		return
	}
	if h.UsersService == nil {
		writeJSONError(w, "users service unavailable", http.StatusInternalServerError)
		return
	}

	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		writeJSONError(w, "userId parameter required", http.StatusBadRequest)
		return
	}
	user, ok := h.UsersService.Get(userID)
	if !ok {
		writeJSONError(w, "user not found", http.StatusNotFound)
		return
	}

	accountID := strings.TrimSpace(r.URL.Query().Get("accountId"))
	mediaType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mediaType")))
	listType := strings.TrimSpace(r.URL.Query().Get("listType"))
	if accountID == "" {
		writeJSONError(w, "accountId parameter required", http.StatusBadRequest)
		return
	}
	if !validSimklShelfMediaTypes[mediaType] {
		writeJSONError(w, "invalid mediaType (expected movies, shows, or anime)", http.StatusBadRequest)
		return
	}

	hideUnreleased := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideUnreleased"))) == "true"
	hideWatched := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideWatched"))) == "true"
	limit, offset := parseLimitOffset(r)

	settings, err := h.CfgManager.Load()
	if err != nil {
		writeJSONError(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	account, err := h.resolveSimklShelfAccount(user, settings, accountID)
	if err != nil {
		status := http.StatusForbidden
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeJSONError(w, err.Error(), status)
		return
	}

	if _, err := h.SimklClient.EnsureValidToken(account, h.CfgManager); err != nil {
		log.Printf("[simkl] token refresh failed for account %s: %v", account.ID, err)
	}
	listItems, err := h.SimklClient.GetListItems(account.ClientID, account.AccessToken, mediaType, listType)
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadGateway)
		return
	}

	curated := make([]metadatapkg.CuratedItem, 0, len(listItems))
	for _, item := range listItems {
		ci := metadatapkg.CuratedItem{
			Title:     item.Title,
			Year:      item.Year,
			IMDBID:    item.IDs.IMDB,
			MediaType: "movie",
		}
		if item.MediaType == "show" {
			ci.MediaType = "series"
		}
		if item.IDs.TMDB > 0 {
			ci.TMDBID = int64(item.IDs.TMDB)
		}
		if item.IDs.TVDB > 0 {
			ci.TVDBID = int64(item.IDs.TVDB)
		}
		curated = append(curated, ci)
	}

	label := strings.TrimSpace(r.URL.Query().Get("name"))
	if label == "" {
		label = "Simkl List"
	}

	items := h.buildShelfFromCurated(w, r, curated, label, userID, hideUnreleased, hideWatched, limit, offset)
	if items == nil {
		return // error already written
	}
	json.NewEncoder(w).Encode(items)
}

func (h *MetadataHandler) resolveSimklShelfAccount(user models.User, settings config.Settings, accountID string) (*config.SimklAccount, error) {
	acc := settings.Simkl.GetAccountByID(accountID)
	if acc == nil {
		return nil, fmt.Errorf("simkl account not found")
	}
	if strings.TrimSpace(acc.AccessToken) == "" {
		return nil, fmt.Errorf("simkl account not authenticated")
	}

	if h.AccountsService != nil {
		if account, ok := h.AccountsService.Get(user.AccountID); ok && account.IsMaster {
			return acc, nil
		}
	}
	if user.SimklAccountID != "" && user.SimklAccountID == accountID {
		return acc, nil
	}
	return nil, fmt.Errorf("simkl account is not available to this profile")
}

// LetterboxdList returns enriched movie items from either a public Letterboxd
// list URL or a Letterboxd list imported into MDBList. Imported lists are
// identified by MDBList's external-list ID.
func (h *MetadataHandler) LetterboxdList(w http.ResponseWriter, r *http.Request) {
	listID := strings.TrimSpace(r.URL.Query().Get("listId"))
	listURL := strings.TrimSpace(r.URL.Query().Get("listUrl"))

	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	hideUnreleased := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideUnreleased"))) == "true"
	hideWatched := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hideWatched"))) == "true"
	limit, offset := parseLimitOffset(r)
	service := h.serviceForUser(userID)
	if _, ok := service.(shelfCardsService); ok && progressiveShelfRequest(r) && listURL != "" {
		if h.LetterboxdClient == nil {
			writeJSONError(w, "letterboxd client unavailable", http.StatusInternalServerError)
			return
		}
		items, err := h.progressiveLetterboxdShelf(r, service, listURL, userID, hideUnreleased, hideWatched, limit, offset)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(items)
		return
	}

	maxItems := maxShelfSourceItems(limit, offset)
	if parseDisplayListQuery(r).RequiresIndex() || (progressiveShelfRequest(r) && listID != "") {
		// Querying must see the complete upstream list before pagination. Both
		// Letterboxd adapters stop naturally at the end of the list.
		maxItems = 10000
	}
	var curated []metadatapkg.CuratedItem
	sourceTotal := 0
	switch {
	case listURL != "":
		if h.LetterboxdClient == nil {
			writeJSONError(w, "letterboxd client unavailable", http.StatusInternalServerError)
			return
		}
		result, err := h.LetterboxdClient.GetListResult(r.Context(), listURL, maxItems)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadGateway)
			return
		}
		sourceTotal = result.Total
		curated = make([]metadatapkg.CuratedItem, 0, len(result.Items))
		for _, item := range result.Items {
			curated = append(curated, metadatapkg.CuratedItem{
				Title:     item.Title,
				Year:      item.Year,
				MediaType: item.MediaType,
			})
		}
	case listID != "":
		if h.MDBListListsClient == nil || !h.MDBListListsClient.IsConfigured() {
			writeJSONError(w, "MDBList API key not configured", http.StatusInternalServerError)
			return
		}
		listItems, err := h.MDBListListsClient.GetExternalListItems(r.Context(), listID, maxItems)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadGateway)
			return
		}
		curated = make([]metadatapkg.CuratedItem, 0, len(listItems))
		for _, item := range listItems {
			curated = append(curated, metadatapkg.CuratedItem{
				Title:     item.Title,
				Year:      item.Year,
				IMDBID:    item.IMDBID,
				TMDBID:    item.TMDBID,
				TVDBID:    item.TVDBID,
				MediaType: item.MediaType,
			})
		}
	default:
		writeJSONError(w, "listId or listUrl parameter required", http.StatusBadRequest)
		return
	}

	label := strings.TrimSpace(r.URL.Query().Get("name"))
	if label == "" {
		label = "Letterboxd List"
	}

	items := h.buildShelfFromCurated(w, r, curated, label, userID, hideUnreleased, hideWatched, limit, offset)
	if items == nil {
		return // error already written
	}
	if sourceTotal > items.Total && !hideUnreleased && !hideWatched && !items.TotalPending {
		items.Total = sourceTotal
	}
	json.NewEncoder(w).Encode(items)
}

func maxShelfSourceItems(limit, offset int) int {
	if limit > 0 {
		return offset + limit
	}
	return 1000
}

// LetterboxdSources returns the user's imported Letterboxd lists (MDBList
// external lists with source "letterboxd"), for the shelf-config picker.
func (h *MetadataHandler) LetterboxdSources(w http.ResponseWriter, r *http.Request) {
	if h.MDBListListsClient == nil || !h.MDBListListsClient.IsConfigured() {
		writeJSONError(w, "MDBList API key not configured", http.StatusInternalServerError)
		return
	}

	lists, err := h.MDBListListsClient.GetExternalLists(r.Context())
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadGateway)
		return
	}

	type sourceResponse struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Items int    `json:"items"`
	}
	out := make([]sourceResponse, 0, len(lists))
	for _, l := range lists {
		if !strings.EqualFold(strings.TrimSpace(l.Source), "letterboxd") {
			continue
		}
		out = append(out, sourceResponse{ID: strconv.Itoa(l.ID), Name: l.Name, Items: l.Items})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"lists": out})
}
