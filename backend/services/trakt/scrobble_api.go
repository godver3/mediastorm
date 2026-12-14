package trakt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ScrobbleResponse represents the response from /scrobble/{action}
type ScrobbleResponse struct {
	ID       int64   `json:"id"`
	Action   string  `json:"action"`
	Progress float64 `json:"progress"`
}

// PlaybackItem represents an item from /sync/playback/{type}
type PlaybackItem struct {
	ID       int64     `json:"id"`
	Progress float64   `json:"progress"`
	PausedAt time.Time `json:"paused_at"`
	Type     string    `json:"type"`
	Movie    *Movie    `json:"movie,omitempty"`
	Episode  *Episode  `json:"episode,omitempty"`
	Show     *Show     `json:"show,omitempty"`
}

// scrobble sends a scrobble action (start/pause/stop) to Trakt
func (c *Client) scrobble(accessToken, action string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/scrobble/"+action, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(httpReq, accessToken)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	// 201 = scrobble successful, 409 = already scrobbled (treat as success)
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("trakt scrobble/%s failed: %s - %s", action, resp.Status, string(respBody))
	}

	var scrobbleResp ScrobbleResponse
	if err := json.NewDecoder(resp.Body).Decode(&scrobbleResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &scrobbleResp, nil
}

// ScrobbleStart reports that the user has started watching
func (c *Client) ScrobbleStart(accessToken string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	return c.scrobble(accessToken, "start", req)
}

// ScrobblePause reports that the user has paused watching
func (c *Client) ScrobblePause(accessToken string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	return c.scrobble(accessToken, "pause", req)
}

// ScrobbleStop reports that the user has stopped watching
func (c *Client) ScrobbleStop(accessToken string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	return c.scrobble(accessToken, "stop", req)
}

// GetPlaybackProgress retrieves playback progress items from Trakt
// mediaType should be "movies" or "episodes"
func (c *Client) GetPlaybackProgress(accessToken, mediaType string) ([]PlaybackItem, error) {
	req, err := http.NewRequest(http.MethodGet, traktAPIBaseURL+"/sync/playback/"+mediaType, nil)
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
		return nil, fmt.Errorf("trakt playback progress failed: %s - %s", resp.Status, string(respBody))
	}

	var items []PlaybackItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return items, nil
}

// RemovePlaybackItem removes a specific playback progress item from Trakt
func (c *Client) RemovePlaybackItem(accessToken string, id int64) error {
	url := fmt.Sprintf("%s/sync/playback/%d", traktAPIBaseURL, id)

	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("trakt remove playback failed: %s - %s", resp.Status, string(respBody))
	}

	return nil
}

// RemoveFromWatchlist removes movies and/or shows from the user's Trakt watchlist
func (c *Client) RemoveFromWatchlist(accessToken string, movies []SyncMovie, shows []SyncShow) error {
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

	req, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/sync/watchlist/remove", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("trakt remove from watchlist failed: %s - %s", resp.Status, string(respBody))
	}

	return nil
}
