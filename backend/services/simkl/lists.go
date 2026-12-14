package simkl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// GetListItems fetches a user's Simkl list for a given media bucket
// (movies/shows/anime) filtered to a single status bucket. An empty status
// returns every item in the media bucket.
func (c *Client) GetListItems(clientID, accessToken, mediaType, status string) ([]ListItem, error) {
	if mediaType != "movies" && mediaType != "shows" && mediaType != "anime" {
		return nil, fmt.Errorf("unsupported simkl media bucket: %s", mediaType)
	}
	status = normalizeSimklStatus(status)
	if status != "" && !validSimklStatuses[status] {
		return nil, fmt.Errorf("unsupported simkl status bucket: %s", status)
	}

	// The plain /sync/{type} endpoint only returns watched history. Watchlist
	// statuses (plan-to-watch, watching, hold, dropped) live under
	// /sync/all-items/{type}[/{status}].
	path := "/sync/all-items/" + mediaType
	if status != "" {
		path += "/" + status
	}
	q := url.Values{}
	q.Set("extended", "full")

	var resp struct {
		Movies []simklListItemRaw `json:"movies"`
		Shows  []simklListItemRaw `json:"shows"`
		Anime  []simklListItemRaw `json:"anime"`
	}
	if err := c.get(apiCredentials{clientID: clientID, accessToken: accessToken}, path, q, &resp); err != nil {
		return nil, err
	}

	var raws []simklListItemRaw
	switch mediaType {
	case "movies":
		raws = resp.Movies
	case "shows":
		raws = resp.Shows
	case "anime":
		raws = resp.Anime
	}

	items := make([]ListItem, 0, len(raws))
	for _, raw := range raws {
		item, ok := raw.normalize(mediaType)
		if !ok {
			continue
		}
		if status != "" && item.Status != status {
			continue
		}
		items = append(items, item)
	}
	return items, nil
}

func normalizeSimklStatus(status string) string {
	s := strings.ToLower(strings.TrimSpace(status))
	switch s {
	case "", "all":
		return ""
	case "plan_to_watch", "plan-to-watch":
		return "plantowatch"
	case "on_hold", "on-hold":
		return "hold"
	default:
		return s
	}
}

// flexInt unmarshals a JSON value that may be a number or a numeric string.
// Simkl's all-items endpoint returns tmdb/tvdb ids as strings.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return nil // tolerate non-numeric ids rather than failing the whole item
	}
	*f = flexInt(n)
	return nil
}

type simklIDsRaw struct {
	Simkl int     `json:"simkl"`
	IMDB  string  `json:"imdb"`
	TMDB  flexInt `json:"tmdb"`
	TVDB  flexInt `json:"tvdb"`
}

func (r simklIDsRaw) toIDs() IDs {
	return IDs{Simkl: r.Simkl, IMDB: r.IMDB, TMDB: int(r.TMDB), TVDB: int(r.TVDB)}
}

type simklMediaRaw struct {
	Title string      `json:"title"`
	Year  int         `json:"year"`
	IDs   simklIDsRaw `json:"ids"`
}

type simklListItemRaw struct {
	Status string         `json:"status"`
	Movie  *simklMediaRaw `json:"movie"`
	Show   *simklMediaRaw `json:"show"`
	Anime  *simklMediaRaw `json:"anime"`
	// Fallback when the bucket returns bare media objects (no wrapper).
	Title string      `json:"title"`
	Year  int         `json:"year"`
	IDs   simklIDsRaw `json:"ids"`
}

func (r simklListItemRaw) normalize(mediaType string) (ListItem, bool) {
	item := ListItem{Status: normalizeSimklStatus(r.Status)}
	switch {
	case r.Movie != nil:
		item.Title, item.Year, item.IDs, item.MediaType = r.Movie.Title, r.Movie.Year, r.Movie.IDs.toIDs(), "movie"
	case r.Show != nil:
		item.Title, item.Year, item.IDs, item.MediaType = r.Show.Title, r.Show.Year, r.Show.IDs.toIDs(), "show"
	case r.Anime != nil:
		item.Title, item.Year, item.IDs, item.MediaType = r.Anime.Title, r.Anime.Year, r.Anime.IDs.toIDs(), "show"
	default:
		item.Title, item.Year, item.IDs = r.Title, r.Year, r.IDs.toIDs()
		if mediaType == "movies" {
			item.MediaType = "movie"
		} else {
			item.MediaType = "show"
		}
	}

	if item.Title == "" && item.IDs == (IDs{}) {
		return ListItem{}, false
	}
	return item, true
}

func (c *Client) GetAllItemsSince(clientID, accessToken, dateFrom string) (*AllItemsResponse, error) {
	q := url.Values{}
	if dateFrom != "" {
		q.Set("date_from", dateFrom)
	}
	q.Set("extended", "full")
	q.Set("episode_watched_at", "yes")
	q.Set("include_all_episodes", "yes")

	var out AllItemsResponse
	if err := c.get(apiCredentials{clientID: clientID, accessToken: accessToken}, "/sync/all-items", q, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) StartPINAuth(clientID string) (*PinResponse, error) {
	endpoint, err := buildAPIURL("/oauth/pin", clientID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create pin request: %w", err)
	}
	req.Header.Set("simkl-api-key", clientID)
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("simkl pin request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("simkl pin request returned %d: %s", resp.StatusCode, string(respBody))
	}

	var pin PinResponse
	if err := json.NewDecoder(resp.Body).Decode(&pin); err != nil {
		return nil, fmt.Errorf("decode pin response: %w", err)
	}
	return &pin, nil
}

func (c *Client) CheckPINAuth(clientID, userCode string) (*PinTokenResponse, error) {
	endpoint, err := buildAPIURL("/oauth/pin/"+url.PathEscape(userCode), clientID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create pin check request: %w", err)
	}
	req.Header.Set("simkl-api-key", clientID)
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("simkl pin check request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("simkl pin check returned %d: %s", resp.StatusCode, string(respBody))
	}

	var token PinTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return nil, fmt.Errorf("decode pin check response: %w", err)
	}
	return &token, nil
}

func (c *Client) ExchangeCode(clientID, clientSecret, redirectURI, code string) (*TokenResponse, error) {
	payload := map[string]string{
		"code":          code,
		"client_id":     clientID,
		"client_secret": clientSecret,
		"redirect_uri":  redirectURI,
		"grant_type":    "authorization_code",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal token request: %w", err)
	}

	endpoint, err := buildAPIURL("/oauth/token", clientID)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("simkl-api-key", clientID)
	req.Header.Set("User-Agent", userAgent)

	c.waitForPostSlot(clientID)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("simkl token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("simkl token exchange returned %d: %s", resp.StatusCode, string(respBody))
	}

	var token TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return nil, fmt.Errorf("decode token response: %w", err)
	}
	return &token, nil
}

func (c *Client) scrobble(creds apiCredentials, action string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	var out ScrobbleResponse
	_, err := c.post(creds, "/scrobble/"+action, req, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) get(creds apiCredentials, path string, extraQuery url.Values, out interface{}) error {
	if !creds.valid() {
		return errors.New("simkl credentials not configured")
	}

	endpoint, err := buildAPIURL(path, creds.clientID)
	if err != nil {
		return err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("parse simkl url: %w", err)
	}
	q := u.Query()
	for key, values := range extraQuery {
		for _, value := range values {
			q.Set(key, value)
		}
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("simkl-api-key", creds.clientID)
	req.Header.Set("Authorization", "Bearer "+creds.accessToken)
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("simkl api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("simkl %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if allItems, ok := out.(*AllItemsResponse); ok {
		body = bytes.TrimSpace(body)
		if bytes.Equal(body, []byte("null")) {
			return fmt.Errorf("simkl %s returned null instead of history", path)
		}
		allItems.Raw = append(allItems.Raw[:0], body...)
		if len(body) > 0 && body[0] == '[' {
			return nil
		}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func (c *Client) post(creds apiCredentials, path string, payload interface{}, out interface{}) (int, error) {
	if !creds.valid() {
		return 0, errors.New("simkl credentials not configured")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("marshal request: %w", err)
	}

	endpoint, err := buildAPIURL(path, creds.clientID)
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("simkl-api-key", creds.clientID)
	req.Header.Set("Authorization", "Bearer "+creds.accessToken)
	req.Header.Set("User-Agent", userAgent)

	c.waitForPostSlot(creds.clientID)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("simkl api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusConflict {
		return resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return resp.StatusCode, fmt.Errorf("simkl %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

func buildAPIURL(path, clientID string) (string, error) {
	u, err := url.Parse(apiBaseURL + path)
	if err != nil {
		return "", fmt.Errorf("parse simkl url: %w", err)
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("app-name", appName)
	q.Set("app-version", appVersion)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *Client) waitForPostSlot(clientID string) {
	if clientID == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastPostByClientID == nil {
		c.lastPostByClientID = make(map[string]time.Time)
	}

	now := time.Now()
	if last, ok := c.lastPostByClientID[clientID]; ok {
		if wait := time.Second - now.Sub(last); wait > 0 {
			time.Sleep(wait)
			now = time.Now()
		}
	}
	c.lastPostByClientID[clientID] = now
}
