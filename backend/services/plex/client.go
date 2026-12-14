package plex

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"novastream/internal/apiusage"
)

const (
	plexTVBaseURL       = "https://plex.tv/api/v2"
	plexDiscoverBaseURL = "https://discover.provider.plex.tv"
	plexAuthURL         = "https://app.plex.tv/auth"
)

// Client handles Plex API interactions for OAuth and watchlist fetching
type Client struct {
	httpClient   *http.Client
	streamClient *http.Client
	clientID     string
}

// PINResponse represents the response from creating/checking a PIN
type PINResponse struct {
	ID         int       `json:"id"`
	Code       string    `json:"code"`
	AuthToken  string    `json:"authToken,omitempty"`
	ExpiresAt  time.Time `json:"expiresAt,omitempty"`
	Trusted    bool      `json:"trusted,omitempty"`
	ClientID   string    `json:"clientIdentifier,omitempty"`
	NewAccount bool      `json:"newRegistration,omitempty"`
}

// WatchlistItem represents an item from the Plex watchlist
type WatchlistItem struct {
	RatingKey      string  `json:"ratingKey"`
	Key            string  `json:"key"`
	GUID           string  `json:"guid"`
	Type           string  `json:"type"` // "movie" or "show"
	Title          string  `json:"title"`
	Year           int     `json:"year"`
	Thumb          string  `json:"thumb"`
	Art            string  `json:"art"`
	AudienceRating float64 `json:"audienceRating"`
	AddedAt        int64   `json:"addedAt"`
}

// UserInfo represents basic Plex user information
type UserInfo struct {
	ID       int    `json:"id"`
	UUID     string `json:"uuid"`
	Username string `json:"username"`
	Title    string `json:"title"`
	Email    string `json:"email"`
	Thumb    string `json:"thumb"`
}

// NewClient creates a new Plex API client
func NewClient(clientID string) *Client {
	return &Client{
		httpClient:   apiusage.TrackClient(&http.Client{Timeout: 30 * time.Second}, "Plex", "API request"),
		streamClient: apiusage.TrackClient(&http.Client{}, "Plex", "Media stream"),
		clientID:     clientID,
	}
}

// setPlexHeaders adds required Plex headers to a request
func (c *Client) setPlexHeaders(req *http.Request) {
	req.Header.Set("X-Plex-Client-Identifier", c.clientID)
	req.Header.Set("X-Plex-Product", "mediastorm")
	req.Header.Set("X-Plex-Version", "1.0.0")
	req.Header.Set("X-Plex-Platform", "Web")
	req.Header.Set("Accept", "application/json")
}

// CreatePIN creates a new PIN for OAuth authentication
func (c *Client) CreatePIN() (*PINResponse, error) {
	req, err := http.NewRequest(http.MethodPost, plexTVBaseURL+"/pins?strong=true", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("plex pin creation failed: %s - %s", resp.Status, string(body))
	}

	var pin PINResponse
	if err := json.NewDecoder(resp.Body).Decode(&pin); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &pin, nil
}

// CheckPIN checks the status of a PIN and returns the auth token if authenticated
func (c *Client) CheckPIN(pinID int) (*PINResponse, error) {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/pins/%d", plexTVBaseURL, pinID), nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("plex pin check failed: %s - %s", resp.Status, string(body))
	}

	var pin PINResponse
	if err := json.NewDecoder(resp.Body).Decode(&pin); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &pin, nil
}

// GetAuthURL returns the Plex authentication URL for the given PIN code
func (c *Client) GetAuthURL(pinCode string) string {
	params := url.Values{}
	params.Set("clientID", c.clientID)
	params.Set("code", pinCode)
	params.Set("context[device][product]", "mediastorm")

	return fmt.Sprintf("%s#?%s", plexAuthURL, params.Encode())
}

// GetUserInfo retrieves information about the authenticated user
func (c *Client) GetUserInfo(authToken string) (*UserInfo, error) {
	req, err := http.NewRequest(http.MethodGet, plexTVBaseURL+"/user", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("plex user info failed: %s - %s", resp.Status, string(body))
	}

	var user UserInfo
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &user, nil
}

// WatchlistPaginatedResponse represents the Plex watchlist API response with pagination info
type WatchlistPaginatedResponse struct {
	MediaContainer struct {
		Size      int             `json:"size"`
		TotalSize int             `json:"totalSize"`
		Offset    int             `json:"offset"`
		Metadata  []WatchlistItem `json:"Metadata"`
	} `json:"MediaContainer"`
}

// GetWatchlist retrieves the user's Plex watchlist (all pages)
func (c *Client) GetWatchlist(authToken string) ([]WatchlistItem, error) {
	return c.GetWatchlistWithProgress(authToken, nil)
}

type discoverSearchResponse struct {
	MediaContainer struct {
		SearchResults []struct {
			ID           string `json:"id"`
			Title        string `json:"title"`
			SearchResult []struct {
				Metadata json.RawMessage `json:"Metadata"`
				Score    float64         `json:"score"`
			} `json:"SearchResult"`
		} `json:"SearchResults"`
	} `json:"MediaContainer"`
}

// GetWatchlistWithProgress retrieves watchlist with progress reporting and parallel detail fetching
func (c *Client) GetWatchlistWithProgress(authToken string, progress ProgressCallback) ([]WatchlistItem, error) {
	if progress != nil {
		progress("fetching", 0, 0)
	}

	var allItems []WatchlistItem
	offset := 0
	pageSize := 50 // Request 50 items per page

	for {
		items, totalSize, err := c.getWatchlistPage(authToken, offset, pageSize)
		if err != nil {
			return nil, err
		}

		allItems = append(allItems, items...)

		if progress != nil {
			progress("fetching", len(allItems), totalSize)
		}

		// Check if we've fetched all items
		if len(allItems) >= totalSize || len(items) == 0 {
			break
		}

		offset += len(items)
	}

	return allItems, nil
}

// GetWatchlistDetailsWithProgress fetches external IDs for watchlist items in parallel
func (c *Client) GetWatchlistDetailsWithProgress(authToken string, items []WatchlistItem, progress ProgressCallback) []map[string]string {
	if len(items) == 0 {
		return nil
	}

	const numWorkers = 10
	results := make([]map[string]string, len(items))

	type job struct {
		index int
		item  WatchlistItem
	}

	jobs := make(chan job, len(items))
	done := make(chan struct{}, len(items))

	// Start workers
	for w := 0; w < numWorkers; w++ {
		go func() {
			for j := range jobs {
				externalIDs, err := c.GetItemDetails(authToken, j.item.RatingKey)
				if err != nil {
					log.Printf("[plex] watchlist detail lookup failed ratingKey=%q title=%q: %v", j.item.RatingKey, j.item.Title, err)
				}
				if len(externalIDs) == 0 {
					externalIDs = ParseGUID(j.item.GUID)
				}
				results[j.index] = externalIDs
				done <- struct{}{}
			}
		}()
	}

	// Send jobs
	for i, item := range items {
		jobs <- job{index: i, item: item}
	}
	close(jobs)

	// Wait for completion with progress
	completed := 0
	for range items {
		<-done
		completed++
		if progress != nil && completed%5 == 0 {
			progress("details", completed, len(items))
		}
	}

	if progress != nil {
		progress("details", len(items), len(items))
	}

	return results
}

// getWatchlistPage retrieves a single page of the watchlist
func (c *Client) getWatchlistPage(authToken string, offset, limit int) ([]WatchlistItem, int, error) {
	// Use the new discover API endpoint (metadata.provider.plex.tv was deprecated)
	watchlistURL := fmt.Sprintf("%s/library/sections/watchlist/all?X-Plex-Container-Start=%d&X-Plex-Container-Size=%d",
		plexDiscoverBaseURL, offset, limit)

	req, err := http.NewRequest(http.MethodGet, watchlistURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("plex api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, 0, fmt.Errorf("plex watchlist failed: %s - %s", resp.Status, string(body))
	}

	var watchlistResp WatchlistPaginatedResponse
	if err := json.NewDecoder(resp.Body).Decode(&watchlistResp); err != nil {
		return nil, 0, fmt.Errorf("decode response: %w", err)
	}

	return watchlistResp.MediaContainer.Metadata, watchlistResp.MediaContainer.TotalSize, nil
}

// ParseGUID extracts external IDs from a Plex GUID string
// Example GUID: "plex://movie/5d7768532e80df001ebe18e3" or contains references like "imdb://tt1234567"
func ParseGUID(guid string) map[string]string {
	ids := make(map[string]string)

	// Common patterns for GUIDs
	patterns := map[string]*regexp.Regexp{
		"imdb": regexp.MustCompile(`imdb://?(tt\d+)`),
		"tmdb": regexp.MustCompile(`tmdb://(\d+)`),
		"tvdb": regexp.MustCompile(`tvdb://(\d+)`),
		"plex": regexp.MustCompile(`plex://(?:movie|show)/([a-f0-9]+)`),
	}

	for service, pattern := range patterns {
		if matches := pattern.FindStringSubmatch(guid); len(matches) > 1 {
			ids[service] = matches[1]
		}
	}

	return ids
}

// GetItemDetails retrieves detailed information about a watchlist item including external IDs
func (c *Client) GetItemDetails(authToken string, ratingKey string) (map[string]string, error) {
	// Fetch item details to get GUIDs (use discover API)
	detailsURL := fmt.Sprintf("%s/library/metadata/%s", plexDiscoverBaseURL, ratingKey)

	req, err := http.NewRequest(http.MethodGet, detailsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("plex item details failed: %s", resp.Status)
	}

	var detailsResp struct {
		MediaContainer struct {
			Metadata []struct {
				GUID  string `json:"guid"`
				Guids []struct {
					ID string `json:"id"`
				} `json:"Guid"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&detailsResp); err != nil {
		return nil, fmt.Errorf("decode plex item details: %w", err)
	}

	ids := make(map[string]string)
	if len(detailsResp.MediaContainer.Metadata) > 0 {
		item := detailsResp.MediaContainer.Metadata[0]

		// Parse main GUID
		for k, v := range ParseGUID(item.GUID) {
			ids[k] = v
		}

		// Parse additional GUIDs array
		for _, g := range item.Guids {
			for k, v := range ParseGUID(g.ID) {
				ids[k] = v
			}
		}
	}

	return ids, nil
}
