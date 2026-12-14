package plex

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ResolveRatingKey attempts to find a Plex discover rating key for the given title
// and external IDs. It searches Plex Discover by title, then verifies candidates
// using their detailed external IDs.
func (c *Client) ResolveRatingKey(authToken, title, mediaType string, year int, externalIDs map[string]string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", nil
	}

	searchType := "movies"
	if strings.EqualFold(mediaType, "series") || strings.EqualFold(mediaType, "show") {
		searchType = "tv"
	}

	params := url.Values{}
	params.Set("query", title)
	params.Set("limit", "10")
	params.Set("searchTypes", searchType)
	params.Set("includeMetadata", "1")
	params.Set("searchProviders", "discover")

	searchURL := fmt.Sprintf("%s/library/search?%s", plexDiscoverBaseURL, params.Encode())
	req, err := http.NewRequest(http.MethodGet, searchURL, nil)
	if err != nil {
		return "", fmt.Errorf("create search request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("plex search request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("plex search failed: %s - %s", resp.Status, string(body))
	}

	var searchResp discoverSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&searchResp); err != nil {
		return "", fmt.Errorf("decode search response: %w", err)
	}

	candidates := make([]WatchlistItem, 0, 10)
	for _, group := range searchResp.MediaContainer.SearchResults {
		for _, result := range group.SearchResult {
			var item WatchlistItem
			if len(result.Metadata) == 0 || string(result.Metadata) == "null" {
				continue
			}
			if err := json.Unmarshal(result.Metadata, &item); err != nil {
				continue
			}
			if item.RatingKey == "" {
				continue
			}
			candidates = append(candidates, item)
		}
	}

	wantType := NormalizeMediaType(mediaType)
	for _, candidate := range candidates {
		if wantType != "" && NormalizeMediaType(candidate.Type) != wantType {
			continue
		}
		if year != 0 && candidate.Year != 0 && candidate.Year != year {
			continue
		}

		candidateIDs, err := c.GetItemDetails(authToken, candidate.RatingKey)
		if err != nil || len(candidateIDs) == 0 {
			continue
		}
		if externalIDMatch(externalIDs, candidateIDs) {
			return candidate.RatingKey, nil
		}
	}

	return "", nil
}

func externalIDMatch(localIDs, plexIDs map[string]string) bool {
	if len(localIDs) == 0 || len(plexIDs) == 0 {
		return false
	}
	for _, key := range []string{"imdb", "tmdb", "tvdb"} {
		localValue := strings.TrimSpace(localIDs[key])
		plexValue := strings.TrimSpace(plexIDs[key])
		if localValue != "" && plexValue != "" && localValue == plexValue {
			return true
		}
	}
	return false
}

// AddToWatchlist adds an item to the user's Plex watchlist
func (c *Client) AddToWatchlist(authToken string, ratingKey string) error {
	actionURL := fmt.Sprintf("%s/actions/addToWatchlist?ratingKey=%s", plexDiscoverBaseURL, ratingKey)

	req, err := http.NewRequest(http.MethodPut, actionURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("plex api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to add to watchlist: status %d, body: %s", resp.StatusCode, string(body))
	}

	return nil
}

// RemoveFromWatchlist removes an item from the user's Plex watchlist
func (c *Client) RemoveFromWatchlist(authToken string, ratingKey string) error {
	actionURL := fmt.Sprintf("%s/actions/removeFromWatchlist?ratingKey=%s", plexDiscoverBaseURL, ratingKey)

	req, err := http.NewRequest(http.MethodPut, actionURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("plex api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to remove from watchlist: status %d, body: %s", resp.StatusCode, string(body))
	}

	return nil
}

// NormalizeMediaType converts Plex media type to mediastorm media type
func NormalizeMediaType(plexType string) string {
	switch strings.ToLower(plexType) {
	case "movie":
		return "movie"
	case "show":
		return "series"
	default:
		return plexType
	}
}

// GetPosterURL constructs a full poster URL from a Plex thumb path
func GetPosterURL(thumb string, authToken string) string {
	if thumb == "" {
		return ""
	}
	// Plex thumb paths are relative, need to construct full URL (use discover API)
	if strings.HasPrefix(thumb, "/") {
		return fmt.Sprintf("%s%s?X-Plex-Token=%s", plexDiscoverBaseURL, thumb, authToken)
	}
	return thumb
}

// ClientID returns the client identifier
func (c *Client) ClientID() string {
	return c.clientID
}

// GenerateClientID generates a new unique client identifier
func GenerateClientID() string {
	return "mediastorm-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// PlexHomeUser represents a user in a Plex Home
type PlexHomeUser struct {
	ID       int    `json:"id"`
	Title    string `json:"title"`
	Username string `json:"username,omitempty"`
	Thumb    string `json:"thumb,omitempty"`
	Admin    bool   `json:"admin,omitempty"`
	Guest    bool   `json:"guest,omitempty"`
}

// GetHomeUsers retrieves the list of users from all owned Plex servers.
// These are server-local account IDs which are used for filtering watch history.
func (c *Client) GetHomeUsers(authToken string) ([]PlexHomeUser, error) {
	servers, err := c.GetOwnedServers(authToken)
	if err != nil {
		log.Printf("[plex] Failed to get owned servers: %v", err)
		return nil, err
	}

	if len(servers) == 0 {
		log.Printf("[plex] No online owned servers found for user listing")
		return nil, fmt.Errorf("no online owned Plex servers found")
	}

	log.Printf("[plex] Fetching users from %d server(s)", len(servers))

	// Use a map to dedupe users across servers (by ID)
	userMap := make(map[int]PlexHomeUser)

	for _, server := range servers {
		users, err := c.GetServerUsers(server)
		if err != nil {
			log.Printf("[plex] Failed to get users from server %q: %v", server.Name, err)
			continue // Try other servers
		}
		log.Printf("[plex] Got %d user(s) from server %q", len(users), server.Name)
		for _, user := range users {
			if _, exists := userMap[user.ID]; !exists {
				userMap[user.ID] = user
			}
		}
	}

	// Convert map to slice
	users := make([]PlexHomeUser, 0, len(userMap))
	for _, user := range userMap {
		users = append(users, user)
	}

	log.Printf("[plex] Home users retrieved: %d total from %d server(s)", len(users), len(servers))

	return users, nil
}

// GetServerUsers retrieves the list of users/accounts from a specific Plex server.
// These IDs match the accountID field in watch history items.
func (c *Client) GetServerUsers(server PlexResource) ([]PlexHomeUser, error) {
	// Find the best connection to use
	var serverURL string
	for _, conn := range server.Connections {
		if !conn.Relay && conn.Protocol == "https" {
			serverURL = conn.URI
			break
		}
	}
	if serverURL == "" {
		for _, conn := range server.Connections {
			if !conn.Relay {
				serverURL = conn.URI
				break
			}
		}
	}
	if serverURL == "" && len(server.Connections) > 0 {
		serverURL = server.Connections[0].URI
	}
	if serverURL == "" {
		return nil, fmt.Errorf("no available connection for server %s", server.Name)
	}

	accountsURL := fmt.Sprintf("%s/accounts?X-Plex-Token=%s", serverURL, server.AccessToken)

	req, err := http.NewRequest(http.MethodGet, accountsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", server.AccessToken)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex server request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("plex accounts failed: %s - %s", resp.Status, string(body))
	}

	var accountsResp struct {
		MediaContainer struct {
			Account []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			} `json:"Account"`
		} `json:"MediaContainer"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&accountsResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	users := make([]PlexHomeUser, 0, len(accountsResp.MediaContainer.Account))
	skipped := 0
	for _, acc := range accountsResp.MediaContainer.Account {
		// Skip system accounts (ID 0) and accounts with no name
		// Note: ID 1 is typically the admin/owner account - don't skip it
		if acc.ID <= 0 || acc.Name == "" {
			skipped++
			continue
		}
		users = append(users, PlexHomeUser{
			ID:    acc.ID,
			Title: acc.Name,
		})
	}

	if skipped > 0 {
		log.Printf("[plex] Server %q: %d total accounts, %d users returned, %d system accounts skipped",
			server.Name, len(accountsResp.MediaContainer.Account), len(users), skipped)
	}

	return users, nil
}

// PlexResource represents a Plex server or client resource
type PlexResource struct {
	Name             string           `json:"name"`
	Product          string           `json:"product"`
	ProductVersion   string           `json:"productVersion"`
	Platform         string           `json:"platform"`
	PlatformVersion  string           `json:"platformVersion"`
	Device           string           `json:"device"`
	ClientIdentifier string           `json:"clientIdentifier"`
	CreatedAt        time.Time        `json:"createdAt"`
	LastSeenAt       time.Time        `json:"lastSeenAt"`
	Provides         string           `json:"provides"`
	Owned            bool             `json:"owned"`
	AccessToken      string           `json:"accessToken"`
	Connections      []PlexConnection `json:"connections"`
	Presence         bool             `json:"presence"`
}

// PlexConnection represents a connection endpoint for a Plex resource
type PlexConnection struct {
	Protocol string `json:"protocol"`
	Address  string `json:"address"`
	Port     int    `json:"port"`
	URI      string `json:"uri"`
	Local    bool   `json:"local"`
	Relay    bool   `json:"relay"`
}

type PlexLibrary struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Type  string `json:"type"`
}

type PlexGuid struct {
	ID string `json:"id"`
}

type PlexPart struct {
	ID        int64  `json:"id"`
	Key       string `json:"key"`
	File      string `json:"file"`
	Container string `json:"container"`
	Size      int64  `json:"size"`
}

type PlexMedia struct {
	ID                int64      `json:"id"`
	VideoCodec        string     `json:"videoCodec"`
	AudioCodec        string     `json:"audioCodec"`
	Container         string     `json:"container"`
	Width             int        `json:"width"`
	Height            int        `json:"height"`
	VideoResolution   string     `json:"videoResolution"`
	VideoDynamicRange string     `json:"videoDynamicRange"`
	Part              []PlexPart `json:"Part"`
}

type PlexLibraryItem struct {
	RatingKey            string `json:"ratingKey"`
	GrandparentRatingKey string `json:"grandparentRatingKey,omitempty"`
	// GrandparentGuid and GrandparentYear are populated by GetServerLibraryItems
	// for episodes. Plex's type=4 response exposes episode-level provider GUIDs,
	// but consumers matching/scrobbling a series need the parent show's IDs.
	GrandparentGuid  []PlexGuid  `json:"-"`
	GrandparentYear  int         `json:"-"`
	Title            string      `json:"title"`
	GrandparentTitle string      `json:"grandparentTitle,omitempty"`
	Type             string      `json:"type"`
	Year             int         `json:"year,omitempty"`
	Summary          string      `json:"summary,omitempty"`
	ContentRating    string      `json:"contentRating,omitempty"`
	Duration         int64       `json:"duration,omitempty"`
	AddedAt          int64       `json:"addedAt,omitempty"`
	Thumb            string      `json:"thumb,omitempty"`
	Art              string      `json:"art,omitempty"`
	GrandparentThumb string      `json:"grandparentThumb,omitempty"`
	GrandparentArt   string      `json:"grandparentArt,omitempty"`
	Index            int         `json:"index,omitempty"`
	ParentIndex      int         `json:"parentIndex,omitempty"`
	GUID             string      `json:"guid,omitempty"`
	Guid             []PlexGuid  `json:"Guid,omitempty"`
	Media            []PlexMedia `json:"Media,omitempty"`
}

// WatchHistoryItem represents an item from Plex watch history
type WatchHistoryItem struct {
	RatingKey            string     `json:"ratingKey"`
	Key                  string     `json:"key"`
	ParentRatingKey      string     `json:"parentRatingKey,omitempty"`
	GrandparentRatingKey string     `json:"grandparentRatingKey,omitempty"`
	Title                string     `json:"title"`
	GrandparentTitle     string     `json:"grandparentTitle,omitempty"`
	ParentTitle          string     `json:"parentTitle,omitempty"`
	Type                 string     `json:"type"` // "movie", "episode"
	Thumb                string     `json:"thumb,omitempty"`
	GrandparentThumb     string     `json:"grandparentThumb,omitempty"`
	ViewedAt             int64      `json:"viewedAt"`
	AccountID            int        `json:"accountID"`
	LibrarySectionID     string     `json:"librarySectionID,omitempty"` // String - Plex returns mixed types
	Index                int        `json:"index,omitempty"`            // Episode number
	ParentIndex          int        `json:"parentIndex,omitempty"`      // Season number
	Year                 int        `json:"year,omitempty"`
	GUID                 string     `json:"guid,omitempty"`
	Guid                 []PlexGuid `json:"Guid,omitempty"`
	// External IDs (populated after fetching details)
	ExternalIDs map[string]string `json:"externalIds,omitempty"`
	// Server info
	ServerName string `json:"serverName,omitempty"`
}
