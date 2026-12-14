package trakt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// UserList represents a custom Trakt list
type UserList struct {
	Name           string    `json:"name"`
	Description    string    `json:"description,omitempty"`
	Privacy        string    `json:"privacy"`
	DisplayNumbers bool      `json:"display_numbers"`
	AllowComments  bool      `json:"allow_comments"`
	SortBy         string    `json:"sort_by"`
	SortHow        string    `json:"sort_how"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	ItemCount      int       `json:"item_count"`
	CommentCount   int       `json:"comment_count"`
	Likes          int       `json:"likes"`
	IDs            struct {
		Trakt int    `json:"trakt"`
		Slug  string `json:"slug"`
	} `json:"ids"`
	User *UserProfile `json:"user,omitempty"`
}

// SmartList represents a Trakt dynamic list (called a Smart List by the API).
// Smart Lists are VIP-enhanced and resolve their items from saved filters.
type SmartList struct {
	Name      string    `json:"name"`
	Privacy   string    `json:"privacy"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Source    string    `json:"source"`
	MediaType string    `json:"media_type"`
	IDs       struct {
		Trakt int    `json:"trakt"`
		Slug  string `json:"slug"`
	} `json:"ids"`
}

const smartListIDPrefix = "smart:"

// EncodeSmartListID returns an opaque list ID that can travel through the
// existing custom-list settings without changing saved personal-list slugs.
func EncodeSmartListID(mediaType, slug string) string {
	return smartListIDPrefix + strings.TrimSpace(mediaType) + ":" + strings.TrimSpace(slug)
}

func decodeSmartListID(listID string) (mediaType, slug string, ok bool) {
	if !strings.HasPrefix(listID, smartListIDPrefix) {
		return "", "", false
	}

	parts := strings.SplitN(strings.TrimPrefix(listID, smartListIDPrefix), ":", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", false
	}

	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}

// ListItem represents an item from a Trakt custom list
type ListItem struct {
	Rank     int       `json:"rank"`
	ID       int64     `json:"id"`
	ListedAt time.Time `json:"listed_at"`
	Notes    string    `json:"notes,omitempty"`
	Type     string    `json:"type"` // "movie" or "show"
	Movie    *Movie    `json:"movie,omitempty"`
	Show     *Show     `json:"show,omitempty"`
}

// GetCollection retrieves the user's collection (owned media)
// mediaType can be "movies" or "shows"
func (c *Client) GetCollection(accessToken string, mediaType string) ([]CollectionItem, error) {
	url := fmt.Sprintf("%s/users/me/collection/%s", traktAPIBaseURL, mediaType)

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("trakt collection failed: %s - %s", resp.Status, string(respBody))
	}

	var items []CollectionItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return items, nil
}

// GetAllCollection retrieves the complete collection (movies and shows)
func (c *Client) GetAllCollection(accessToken string) ([]CollectionItem, error) {
	movies, err := c.GetCollection(accessToken, "movies")
	if err != nil {
		return nil, fmt.Errorf("get movie collection: %w", err)
	}

	shows, err := c.GetCollection(accessToken, "shows")
	if err != nil {
		return nil, fmt.Errorf("get show collection: %w", err)
	}

	return append(movies, shows...), nil
}

// GetFavorites retrieves the user's favorites with pagination
// mediaType can be "movies" or "shows"
func (c *Client) GetFavorites(accessToken string, mediaType string, page, limit int) ([]FavoriteItem, int, error) {
	url := fmt.Sprintf("%s/users/me/favorites/%s?page=%d&limit=%d", traktAPIBaseURL, mediaType, page, limit)

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, 0, fmt.Errorf("trakt favorites failed: %s - %s", resp.Status, string(respBody))
	}

	totalCount := 0
	if totalHeader := resp.Header.Get("X-Pagination-Item-Count"); totalHeader != "" {
		totalCount, _ = strconv.Atoi(totalHeader)
	}

	var items []FavoriteItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, 0, fmt.Errorf("decode response: %w", err)
	}

	return items, totalCount, nil
}

// GetAllFavorites retrieves all favorites (movies and shows)
func (c *Client) GetAllFavorites(accessToken string) ([]FavoriteItem, error) {
	var allItems []FavoriteItem

	// Get movie favorites
	page := 1
	limit := 100
	for {
		items, totalCount, err := c.GetFavorites(accessToken, "movies", page, limit)
		if err != nil {
			return nil, fmt.Errorf("get movie favorites: %w", err)
		}
		allItems = append(allItems, items...)
		if len(allItems) >= totalCount || len(items) == 0 {
			break
		}
		page++
	}

	// Get show favorites
	page = 1
	movieCount := len(allItems)
	for {
		items, totalCount, err := c.GetFavorites(accessToken, "shows", page, limit)
		if err != nil {
			return nil, fmt.Errorf("get show favorites: %w", err)
		}
		allItems = append(allItems, items...)
		if len(allItems)-movieCount >= totalCount || len(items) == 0 {
			break
		}
		page++
	}

	return allItems, nil
}

// GetUserLists retrieves all personal lists for the authenticated user.
func (c *Client) GetUserLists(accessToken string) ([]UserList, error) {
	const limit = 100
	var allLists []UserList

	for page := 1; ; page++ {
		requestURL := fmt.Sprintf("%s/users/me/lists?page=%d&limit=%d", traktAPIBaseURL, page, limit)

		req, err := http.NewRequest(http.MethodGet, requestURL, nil)
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}

		c.setTraktHeaders(req, accessToken)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("trakt api request: %w", err)
		}

		if resp.StatusCode != http.StatusOK {
			respBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return nil, fmt.Errorf("trakt user lists failed: %s - %s", resp.Status, string(respBody))
		}

		var lists []UserList
		decodeErr := json.NewDecoder(resp.Body).Decode(&lists)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode response: %w", decodeErr)
		}

		allLists = append(allLists, lists...)
		pageCount, _ := strconv.Atoi(resp.Header.Get("X-Pagination-Page-Count"))
		if len(lists) == 0 || (pageCount > 0 && page >= pageCount) || (pageCount == 0 && len(lists) < limit) {
			break
		}
	}

	return allLists, nil
}

// GetUserSmartLists retrieves all dynamic Smart Lists for the authenticated user.
func (c *Client) GetUserSmartLists(accessToken string) ([]SmartList, error) {
	requestURL := fmt.Sprintf("%s/users/me/smart-lists", traktAPIBaseURL)

	req, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("trakt user smart lists failed: %s - %s", resp.Status, string(respBody))
	}

	var lists []SmartList
	if err := json.NewDecoder(resp.Body).Decode(&lists); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return lists, nil
}

// GetSmartListItemsCtx is GetSmartListItems bound to ctx.
func (c *Client) GetSmartListItemsCtx(ctx context.Context, accessToken, slug, mediaType string, page, limit int) ([]ListItem, int, error) {
	itemType := strings.TrimSpace(mediaType)
	if itemType == "" || itemType == "media" {
		itemType = "media"
	}

	requestURL := fmt.Sprintf(
		"%s/smart-lists/%s/items/%s/rank/asc?page=%d&limit=%d",
		traktAPIBaseURL,
		url.PathEscape(slug),
		url.PathEscape(itemType),
		page,
		limit,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, 0, fmt.Errorf("trakt smart list items failed: %s - %s", resp.Status, string(respBody))
	}

	totalCount, _ := strconv.Atoi(resp.Header.Get("X-Pagination-Item-Count"))
	var items []ListItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, 0, fmt.Errorf("decode response: %w", err)
	}

	return items, totalCount, nil
}

// GetListItems retrieves items from a specific user list
func (c *Client) GetListItems(accessToken string, listID string, page, limit int) ([]ListItem, int, error) {
	return c.GetListItemsCtx(context.Background(), accessToken, listID, page, limit)
}

// GetListItemsCtx is GetListItems bound to ctx.
func (c *Client) GetListItemsCtx(ctx context.Context, accessToken string, listID string, page, limit int) ([]ListItem, int, error) {
	url := fmt.Sprintf("%s/users/me/lists/%s/items?page=%d&limit=%d", traktAPIBaseURL, listID, page, limit)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, 0, fmt.Errorf("trakt list items failed: %s - %s", resp.Status, string(respBody))
	}

	totalCount := 0
	if totalHeader := resp.Header.Get("X-Pagination-Item-Count"); totalHeader != "" {
		totalCount, _ = strconv.Atoi(totalHeader)
	}

	var items []ListItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, 0, fmt.Errorf("decode response: %w", err)
	}

	return items, totalCount, nil
}

// GetAllListItems retrieves all items from a specific user list
func (c *Client) GetAllListItems(accessToken string, listID string) ([]ListItem, error) {
	return c.GetAllListItemsCtx(context.Background(), accessToken, listID)
}

// GetAllListItemsCtx retrieves all list pages, stopping when ctx is cancelled.
func (c *Client) GetAllListItemsCtx(ctx context.Context, accessToken string, listID string) ([]ListItem, error) {
	var allItems []ListItem
	page := 1
	limit := 100
	mediaType, smartListSlug, isSmartList := decodeSmartListID(listID)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var items []ListItem
		var totalCount int
		var err error
		if isSmartList {
			items, totalCount, err = c.GetSmartListItemsCtx(ctx, accessToken, smartListSlug, mediaType, page, limit)
		} else {
			items, totalCount, err = c.GetListItemsCtx(ctx, accessToken, listID, page, limit)
		}
		if err != nil {
			return nil, err
		}

		allItems = append(allItems, items...)

		if len(items) == 0 || (totalCount > 0 && len(allItems) >= totalCount) || (totalCount == 0 && len(items) < limit) {
			break
		}

		page++
	}

	return allItems, nil
}

// AddToWatchlist adds movies and/or shows to the user's Trakt watchlist
func (c *Client) AddToWatchlist(accessToken string, movies []SyncMovie, shows []SyncShow) error {
	payload := map[string]interface{}{}
	if len(movies) > 0 {
		payload["movies"] = movies
	}
	if len(shows) > 0 {
		payload["shows"] = shows
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/sync/watchlist", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("trakt add to watchlist failed: %s - %s", resp.Status, string(respBody))
	}

	return nil
}

// ScrobbleRequest represents the request body for /scrobble/{action}
type ScrobbleRequest struct {
	Movie    *ScrobbleMovie   `json:"movie,omitempty"`
	Show     *ScrobbleShow    `json:"show,omitempty"`
	Episode  *ScrobbleEpisode `json:"episode,omitempty"`
	Progress float64          `json:"progress"`
}

// ScrobbleMovie identifies a movie in a scrobble request
type ScrobbleMovie struct {
	Title string  `json:"title,omitempty"`
	Year  int     `json:"year,omitempty"`
	IDs   SyncIDs `json:"ids"`
}

// ScrobbleShow identifies a show in a scrobble request
type ScrobbleShow struct {
	Title string  `json:"title,omitempty"`
	Year  int     `json:"year,omitempty"`
	IDs   SyncIDs `json:"ids"`
}

// ScrobbleEpisode identifies an episode in a scrobble request
type ScrobbleEpisode struct {
	Season    int     `json:"season"`
	Number    int     `json:"number"`
	NumberAbs int     `json:"number_abs,omitempty"`
	Title     string  `json:"title,omitempty"`
	IDs       SyncIDs `json:"ids,omitempty"`
}
