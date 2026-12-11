package scrob

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Scrob has no dedicated watchlist endpoint: its Trakt and MDBList imports keep
// the watchlist as an ordinary list named "Watchlist". Reads accept the API
// key; writes need a JWT from Login.

// WatchlistName is the list name Scrob's own watchlist imports use.
const WatchlistName = "Watchlist"

// ListSummary is one entry of GET /lists.
type ListSummary struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	ItemCount int    `json:"item_count"`
}

// ListItem is one entry of a list's items.
type ListItem struct {
	ID    int `json:"id"`
	Media struct {
		TMDBID      int    `json:"tmdb_id"`
		Type        string `json:"type"` // movie, series, episode, person
		Title       string `json:"title"`
		ReleaseDate string `json:"release_date"`
	} `json:"media"`
}

// ListDetail is GET /lists/{id}.
type ListDetail struct {
	ListSummary
	Items []ListItem `json:"items"`
}

// IsHTTPConflict reports whether err is Scrob's 409 "Item already in list".
func IsHTTPConflict(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "HTTP 409")
}

// GetLists returns the API-key user's own lists.
func (c *Client) GetLists(ctx context.Context, baseURL, apiKey string) ([]ListSummary, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("Scrob API key is required")
	}
	var resp struct {
		Lists []ListSummary `json:"lists"`
	}
	if err := c.doJSONResponse(ctx, http.MethodGet, baseURL, "/lists", apiKey, "", nil, &resp); err != nil {
		return nil, fmt.Errorf("fetch Scrob lists: %w", err)
	}
	return resp.Lists, nil
}

// GetList returns a list with all its items.
func (c *Client) GetList(ctx context.Context, baseURL, apiKey string, listID int) (ListDetail, error) {
	var detail ListDetail
	if err := c.doJSONResponse(ctx, http.MethodGet, baseURL, fmt.Sprintf("/lists/%d", listID), apiKey, "", nil, &detail); err != nil {
		return detail, fmt.Errorf("fetch Scrob list %d: %w", listID, err)
	}
	return detail, nil
}

// CreateList creates a private list and returns it.
func (c *Client) CreateList(ctx context.Context, baseURL, apiKey, token, name string) (ListSummary, error) {
	var created ListSummary
	body := map[string]string{"name": name, "privacy_level": "private"}
	if err := c.doJSONResponse(ctx, http.MethodPost, baseURL, "/lists", apiKey, token, body, &created); err != nil {
		return created, fmt.Errorf("create Scrob list %q: %w", name, err)
	}
	return created, nil
}

// AddListItem adds a movie or series by TMDB ID. mediaType is "movie" or
// "series". An item already on the list is not an error.
func (c *Client) AddListItem(ctx context.Context, baseURL, apiKey, token string, listID, tmdbID int, mediaType string) error {
	body := map[string]any{"tmdb_id": tmdbID, "media_type": mediaType}
	err := c.doJSON(ctx, http.MethodPost, baseURL, fmt.Sprintf("/lists/%d/items", listID), apiKey, token, body)
	if IsHTTPConflict(err) {
		return nil
	}
	return err
}

// RemoveListItem removes a list item by its item ID (not the TMDB ID).
func (c *Client) RemoveListItem(ctx context.Context, baseURL, apiKey, token string, listID, itemID int) error {
	return c.doJSON(ctx, http.MethodDelete, baseURL, fmt.Sprintf("/lists/%d/items/%d", listID, itemID), apiKey, token, nil)
}
