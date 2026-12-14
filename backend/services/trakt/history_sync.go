package trakt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// GetUserProfile retrieves information about the authenticated user
func (c *Client) GetUserProfile(accessToken string) (*UserProfile, error) {
	req, err := http.NewRequest(http.MethodGet, traktAPIBaseURL+"/users/me", nil)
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
		return nil, fmt.Errorf("trakt user profile failed: %s - %s", resp.Status, string(respBody))
	}

	var profile UserProfile
	if err := json.NewDecoder(resp.Body).Decode(&profile); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &profile, nil
}

// GetWatchlist retrieves the user's watchlist with pagination
// Returns items, total item count, and error
func (c *Client) GetWatchlist(accessToken string, page, limit int) ([]WatchlistItem, int, error) {
	return c.GetWatchlistCtx(context.Background(), accessToken, page, limit)
}

// GetWatchlistCtx is GetWatchlist bound to ctx; cancelling ctx aborts the request.
func (c *Client) GetWatchlistCtx(ctx context.Context, accessToken string, page, limit int) ([]WatchlistItem, int, error) {
	url := fmt.Sprintf("%s/users/me/watchlist?page=%d&limit=%d", traktAPIBaseURL, page, limit)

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
		return nil, 0, fmt.Errorf("trakt watchlist failed: %s - %s", resp.Status, string(respBody))
	}

	// Get total count from headers
	totalCount := 0
	if totalHeader := resp.Header.Get("X-Pagination-Item-Count"); totalHeader != "" {
		totalCount, _ = strconv.Atoi(totalHeader)
	}

	var items []WatchlistItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, 0, fmt.Errorf("decode response: %w", err)
	}

	return items, totalCount, nil
}

// GetAllWatchlist retrieves the complete watchlist (all pages)
func (c *Client) GetAllWatchlist(accessToken string) ([]WatchlistItem, error) {
	return c.GetAllWatchlistCtx(context.Background(), accessToken)
}

// GetAllWatchlistCtx retrieves all watchlist pages, stopping when ctx is cancelled.
func (c *Client) GetAllWatchlistCtx(ctx context.Context, accessToken string) ([]WatchlistItem, error) {
	var allItems []WatchlistItem
	page := 1
	limit := 100 // Max items per page

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items, totalCount, err := c.GetWatchlistCtx(ctx, accessToken, page, limit)
		if err != nil {
			return nil, err
		}

		allItems = append(allItems, items...)

		// Check if we have all items
		if len(allItems) >= totalCount || len(items) == 0 {
			break
		}

		page++
	}

	return allItems, nil
}

// GetWatchHistory retrieves the user's watch history with pagination
// historyType can be "movies", "shows", "episodes", or empty for all
// Returns items, total item count, and error
func (c *Client) GetWatchHistory(accessToken string, page, limit int, historyType string) ([]HistoryItem, int, error) {
	return c.getWatchHistoryPage(accessToken, page, limit, historyType, time.Time{})
}

// A page owns and closes its response before the next request starts.
func (c *Client) getWatchHistoryPage(accessToken string, page, limit int, historyType string, since time.Time) ([]HistoryItem, int, error) {
	url := traktAPIBaseURL + "/users/me/history"
	if historyType != "" {
		url += "/" + historyType
	}
	url += fmt.Sprintf("?page=%d&limit=%d", page, limit)
	if !since.IsZero() {
		url += "&start_at=" + since.UTC().Format(time.RFC3339)
	}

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
		return nil, 0, fmt.Errorf("trakt history failed: %s - %s", resp.Status, string(respBody))
	}

	// Get total count from headers
	totalCount := 0
	if totalHeader := resp.Header.Get("X-Pagination-Item-Count"); totalHeader != "" {
		totalCount, _ = strconv.Atoi(totalHeader)
	}

	var items []HistoryItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, 0, fmt.Errorf("decode response: %w", err)
	}
	if items == nil {
		return nil, 0, errors.New("Trakt returned null instead of history")
	}

	return items, totalCount, nil
}

// GetAllWatchHistory retrieves the complete watch history (all pages).
func (c *Client) GetAllWatchHistory(accessToken string) ([]HistoryItem, error) {
	return c.GetWatchHistorySince(accessToken, time.Time{})
}

// GetWatchHistorySince retrieves all pages, without a date filter when since is zero.
func (c *Client) GetWatchHistorySince(accessToken string, since time.Time) ([]HistoryItem, error) {
	var allItems []HistoryItem
	const limit = 100
	for page := 1; ; page++ {
		items, totalCount, err := c.getWatchHistoryPage(accessToken, page, limit, "", since)
		if err != nil {
			return nil, err
		}
		allItems = append(allItems, items...)
		if len(items) == 0 || (totalCount > 0 && len(allItems) >= totalCount) ||
			(totalCount == 0 && len(items) < limit) {
			break
		}
	}
	return allItems, nil
}

// IDsToMap converts IDs struct to a map for compatibility with watchlist service
func IDsToMap(ids IDs) map[string]string {
	result := make(map[string]string)
	if ids.IMDB != "" {
		result["imdb"] = ids.IMDB
	}
	if ids.TMDB != 0 {
		result["tmdb"] = strconv.Itoa(ids.TMDB)
	}
	if ids.TVDB != 0 {
		result["tvdb"] = strconv.Itoa(ids.TVDB)
	}
	if ids.Trakt != 0 {
		result["trakt"] = strconv.Itoa(ids.Trakt)
	}
	return result
}

// NormalizeMediaType converts Trakt media type to mediastorm media type
func NormalizeMediaType(traktType string) string {
	switch traktType {
	case "movie":
		return "movie"
	case "show":
		return "series"
	case "episode":
		return "episode"
	default:
		return traktType
	}
}

// OOBRedirectURI is the redirect URI Trakt expects on token refreshes for
// device-flow apps. Apps must list it under their Redirect URIs.
const OOBRedirectURI = "urn:ietf:wg:oauth:2.0:oob"

// addClientSecret adds client_secret to an OAuth payload only when one is
// configured. Trakt stopped issuing secrets for apps created from 2026-10-01
// (they use PKCE / public-client device flow); legacy apps still send theirs.
func addClientSecret(payload map[string]string, clientSecret string) {
	if secret := strings.TrimSpace(clientSecret); secret != "" {
		payload["client_secret"] = secret
	}
}

// HasCredentials reports whether a Client ID is configured. A Client Secret is
// optional: Trakt no longer issues one for new apps.
func (c *Client) HasCredentials() bool {
	clientID, _ := c.credentials()
	return clientID != ""
}

// UpdateCredentials updates the client credentials in place.
//
// This is memory-safe, but it mutates state seen by every user of this
// client. Never call it on a client shared across concurrent requests or
// accounts; use WithCredentials/ForAccount to get a per-account client.
func (c *Client) UpdateCredentials(clientID, clientSecret string) {
	c.credMu.Lock()
	defer c.credMu.Unlock()
	c.clientID = clientID
	c.clientSecret = clientSecret
}

// SyncHistoryRequest represents the request body for /sync/history
type SyncHistoryRequest struct {
	Movies []SyncMovie `json:"movies,omitempty"`
	Shows  []SyncShow  `json:"shows,omitempty"`
}

// SyncMovie represents a movie to add to history
type SyncMovie struct {
	WatchedAt string  `json:"watched_at,omitempty"` // ISO 8601 format
	IDs       SyncIDs `json:"ids"`
}

// SyncShow represents a show with episodes to add to history
type SyncShow struct {
	IDs     SyncIDs      `json:"ids"`
	Seasons []SyncSeason `json:"seasons,omitempty"`
}

// SyncSeason represents a season with episodes
type SyncSeason struct {
	Number   int           `json:"number"`
	Episodes []SyncEpisode `json:"episodes,omitempty"`
}

// SyncEpisode represents an episode to add to history
type SyncEpisode struct {
	Number    int     `json:"number"`
	WatchedAt string  `json:"watched_at,omitempty"` // ISO 8601 format
	IDs       SyncIDs `json:"ids,omitempty"`
}

// SyncIDs holds IDs for sync operations
type SyncIDs struct {
	Trakt int    `json:"trakt,omitempty"`
	IMDB  string `json:"imdb,omitempty"`
	TMDB  int    `json:"tmdb,omitempty"`
	TVDB  int    `json:"tvdb,omitempty"`
}

// SyncHistoryResponse represents the response from /sync/history
type SyncHistoryResponse struct {
	Added struct {
		Movies   int `json:"movies"`
		Episodes int `json:"episodes"`
	} `json:"added"`
	Deleted struct {
		Movies   int `json:"movies"`
		Episodes int `json:"episodes"`
	} `json:"deleted"`
	NotFound struct {
		Movies []SyncMovie `json:"movies"`
		Shows  []SyncShow  `json:"shows"`
	} `json:"not_found"`
}

// AddToHistory adds movies and/or episodes to the user's watch history on Trakt
func (c *Client) AddToHistory(accessToken string, request SyncHistoryRequest) (*SyncHistoryResponse, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/sync/history", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("trakt sync history failed: %s - %s", resp.Status, string(respBody))
	}

	var syncResp SyncHistoryResponse
	if err := json.NewDecoder(resp.Body).Decode(&syncResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &syncResp, nil
}

// RemoveFromHistory removes movies and/or episodes from the user's Trakt watch history.
func (c *Client) RemoveFromHistory(accessToken string, request SyncHistoryRequest) (*SyncHistoryResponse, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/sync/history/remove", bytes.NewReader(body))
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
		return nil, fmt.Errorf("trakt remove history failed: %s - %s", resp.Status, string(respBody))
	}

	var syncResp SyncHistoryResponse
	if err := json.NewDecoder(resp.Body).Decode(&syncResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &syncResp, nil
}

// AddMovieToHistory adds a single movie to the user's Trakt watch history
func (c *Client) AddMovieToHistory(accessToken string, tmdbID, tvdbID int, imdbID string, watchedAt string) error {
	request := SyncHistoryRequest{
		Movies: []SyncMovie{
			{
				WatchedAt: watchedAt,
				IDs: SyncIDs{
					TMDB: tmdbID,
					TVDB: tvdbID,
					IMDB: imdbID,
				},
			},
		},
	}

	_, err := c.AddToHistory(accessToken, request)
	return err
}

// AddEpisodeToHistory adds a single episode to the user's Trakt watch history
// using the show's TVDB ID and season/episode numbers
func (c *Client) AddEpisodeToHistory(accessToken string, showTVDBID, season, episode int, watchedAt string, episodeIDs SyncIDs) error {
	return c.AddEpisodeToHistoryForShow(accessToken, SyncIDs{TVDB: showTVDBID}, season, episode, watchedAt, episodeIDs)
}

// AddEpisodeToHistoryForShow adds a single episode to the user's Trakt watch
// history, identifying the show by any combination of Trakt/TVDB/TMDB/IMDB IDs
// so episodes from tvdb-less metadata sources can still be synced.
func (c *Client) AddEpisodeToHistoryForShow(accessToken string, showIDs SyncIDs, season, episode int, watchedAt string, episodeIDs SyncIDs) error {
	request := SyncHistoryRequest{
		Shows: []SyncShow{
			{
				IDs: showIDs,
				Seasons: []SyncSeason{
					{
						Number: season,
						Episodes: []SyncEpisode{
							{
								Number:    episode,
								WatchedAt: watchedAt,
								IDs:       episodeIDs,
							},
						},
					},
				},
			},
		},
	}

	resp, err := c.AddToHistory(accessToken, request)
	if err != nil {
		return err
	}
	if resp != nil && resp.Added.Episodes == 0 {
		return ErrNotFound
	}
	return nil
}

// CollectionItem represents an item from the Trakt collection
type CollectionItem struct {
	CollectedAt time.Time `json:"collected_at"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
	Movie       *Movie    `json:"movie,omitempty"`
	Show        *Show     `json:"show,omitempty"`
}

// FavoriteItem represents an item from the Trakt favorites
type FavoriteItem struct {
	Rank     int       `json:"rank"`
	ListedAt time.Time `json:"listed_at"`
	Type     string    `json:"type"` // "movie" or "show"
	Movie    *Movie    `json:"movie,omitempty"`
	Show     *Show     `json:"show,omitempty"`
}
