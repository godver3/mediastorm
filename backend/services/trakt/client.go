package trakt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
)

// ErrNotFound is returned when Trakt cannot find the requested item (404).
var ErrNotFound = errors.New("trakt: item not found")

var traktAPIBaseURL = "https://api.trakt.tv"

const traktAPIVersion = "2"

// setBaseURL overrides the Trakt API base URL (used by tests).
func setBaseURL(url string) {
	traktAPIBaseURL = url
}

// SetBaseURLForTest overrides the Trakt API base URL. Intended for tests outside this package.
func SetBaseURLForTest(url string) {
	setBaseURL(url)
}

// GetBaseURLForTest returns the current Trakt API base URL. Intended for tests outside this package.
func GetBaseURLForTest() string {
	return traktAPIBaseURL
}

// SetHTTPClientForTest overrides the HTTP client. Intended for tests outside this package.
func (c *Client) SetHTTPClientForTest(httpClient *http.Client) {
	if httpClient != nil {
		c.httpClient = httpClient
	}
}

// Client handles Trakt API interactions for OAuth and data fetching.
//
// A single base Client is shared process-wide, but Trakt credentials
// (client ID/secret) are per Trakt account. Concurrent callers must NOT mutate
// the shared client's credentials; instead derive a request-scoped client with
// WithCredentials, which shares the HTTP client, refresh locks and list cache
// with its parent but carries its own immutable credentials.
type Client struct {
	httpClient *http.Client

	credMu       sync.RWMutex
	clientID     string
	clientSecret string

	// shared holds state common to a base client and all clients derived
	// from it via WithCredentials.
	shared *clientShared
}

// clientShared is state shared between a base client and derived clients.
type clientShared struct {
	// Per-account mutexes for coordinating token refresh
	refreshMuMap   map[string]*sync.Mutex
	refreshMuGuard sync.Mutex

	// lists caches list/watchlist fetch results for Home shelves.
	lists *listCache
}

func newClientShared() *clientShared {
	return &clientShared{
		refreshMuMap: make(map[string]*sync.Mutex),
		lists:        newListCache(DefaultListCacheTTL),
	}
}

// DeviceCodeResponse represents the response from /oauth/device/code
type DeviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// TokenResponse represents the response from /oauth/device/token
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	CreatedAt    int64  `json:"created_at"`
}

// UserProfile represents basic Trakt user information
type UserProfile struct {
	Username string `json:"username"`
	Name     string `json:"name,omitempty"`
	VIP      bool   `json:"vip"`
	Private  bool   `json:"private"`
	IDs      struct {
		Slug string `json:"slug"`
	} `json:"ids"`
}

// IDs holds external identifiers for a media item
type IDs struct {
	Trakt int    `json:"trakt,omitempty"`
	Slug  string `json:"slug,omitempty"`
	IMDB  string `json:"imdb,omitempty"`
	TMDB  int    `json:"tmdb,omitempty"`
	TVDB  int    `json:"tvdb,omitempty"`
}

// Movie represents a Trakt movie
type Movie struct {
	Title string `json:"title"`
	Year  int    `json:"year"`
	IDs   IDs    `json:"ids"`
}

// Show represents a Trakt TV show
type Show struct {
	Title string `json:"title"`
	Year  int    `json:"year"`
	IDs   IDs    `json:"ids"`
}

// Episode represents a Trakt episode
type Episode struct {
	Season    int    `json:"season"`
	Number    int    `json:"number"`
	NumberAbs int    `json:"number_abs,omitempty"`
	Title     string `json:"title"`
	IDs       IDs    `json:"ids"`
}

// WatchlistItem represents an item from the Trakt watchlist
type WatchlistItem struct {
	Rank     int       `json:"rank"`
	ListedAt time.Time `json:"listed_at"`
	Type     string    `json:"type"` // "movie" or "show"
	Movie    *Movie    `json:"movie,omitempty"`
	Show     *Show     `json:"show,omitempty"`
}

// HistoryItem represents an item from Trakt watch history
type HistoryItem struct {
	ID        int64     `json:"id"`
	WatchedAt time.Time `json:"watched_at"`
	Action    string    `json:"action"` // "watch" or "scrobble"
	Type      string    `json:"type"`   // "movie" or "episode"
	Movie     *Movie    `json:"movie,omitempty"`
	Episode   *Episode  `json:"episode,omitempty"`
	Show      *Show     `json:"show,omitempty"`
}

// NewClient creates a new Trakt API client
func NewClient(clientID, clientSecret string) *Client {
	return &Client{
		httpClient:   apiusage.TrackClient(&http.Client{Timeout: 30 * time.Second}, "Trakt", "API request"),
		clientID:     clientID,
		clientSecret: clientSecret,
		shared:       newClientShared(),
	}
}

// WithCredentials returns a lightweight client bound to the given Trakt app
// credentials. It shares the HTTP client, token-refresh locks and list cache
// with c, so it is cheap to create per request/account. Use this instead of
// UpdateCredentials on any path that may run concurrently.
func (c *Client) WithCredentials(clientID, clientSecret string) *Client {
	if c == nil {
		return nil
	}
	return &Client{
		httpClient:   c.httpClient,
		clientID:     clientID,
		clientSecret: clientSecret,
		shared:       c.shared,
	}
}

// ForAccount returns a client bound to the account's Trakt app credentials.
func (c *Client) ForAccount(account *config.TraktAccount) *Client {
	if account == nil {
		return c
	}
	return c.WithCredentials(account.ClientID, account.ClientSecret)
}

// credentials returns the client's current app credentials.
func (c *Client) credentials() (clientID, clientSecret string) {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.clientID, c.clientSecret
}

// getRefreshMu returns the per-account mutex for token refresh coordination.
func (c *Client) getRefreshMu(accountID string) *sync.Mutex {
	sh := c.shared
	if sh == nil {
		// Client not built via NewClient; fall back to a lock local to this
		// call (no cross-goroutine serialization possible without shared state).
		return &sync.Mutex{}
	}
	sh.refreshMuGuard.Lock()
	defer sh.refreshMuGuard.Unlock()
	if sh.refreshMuMap == nil {
		sh.refreshMuMap = make(map[string]*sync.Mutex)
	}
	mu, ok := sh.refreshMuMap[accountID]
	if !ok {
		mu = &sync.Mutex{}
		sh.refreshMuMap[accountID] = mu
	}
	return mu
}

// EnsureValidToken checks if the account's access token is valid and refreshes
// it if needed, using a per-account mutex to prevent concurrent refresh races.
// Trakt refresh tokens are single-use: if two goroutines try to refresh with
// the same token, the second will get invalid_grant, permanently breaking auth.
func (c *Client) EnsureValidToken(account *config.TraktAccount, configManager *config.Manager) (string, error) {
	if account.AccessToken == "" {
		return "", nil
	}

	// Fast path: token not expiring within 1 hour, no refresh needed
	if account.ExpiresAt > 0 && account.ExpiresAt-time.Now().Unix() >= 3600 {
		return account.AccessToken, nil
	}

	if account.RefreshToken == "" {
		return "", nil
	}

	// Acquire per-account lock to serialize refresh attempts
	mu := c.getRefreshMu(account.ID)
	mu.Lock()
	defer mu.Unlock()

	// Double-check: re-load config to see if another goroutine already refreshed
	settings, err := configManager.Load()
	if err != nil {
		return "", fmt.Errorf("load config for token refresh: %w", err)
	}

	freshAccount := settings.Trakt.GetAccountByID(account.ID)
	if freshAccount == nil {
		return "", fmt.Errorf("trakt account %s not found after lock", account.ID)
	}

	// If the token was already refreshed by another goroutine, use the new one
	if freshAccount.ExpiresAt > 0 && freshAccount.ExpiresAt-time.Now().Unix() >= 3600 {
		// Update the caller's account struct with fresh tokens
		account.AccessToken = freshAccount.AccessToken
		account.RefreshToken = freshAccount.RefreshToken
		account.ExpiresAt = freshAccount.ExpiresAt
		return freshAccount.AccessToken, nil
	}

	// We still need to refresh — use a client bound to this account's
	// credentials (never mutate the shared client's credentials).
	// The refresh deliberately ignores request cancellation: Trakt refresh
	// tokens are single-use, so abandoning a refresh after Trakt consumed the
	// token but before we persist the new one would break the account.
	log.Printf("[trakt] Refreshing token for account %s (%s)", freshAccount.Name, freshAccount.ID)
	token, err := c.WithCredentials(freshAccount.ClientID, freshAccount.ClientSecret).RefreshAccessToken(freshAccount.RefreshToken)
	if err != nil {
		return "", fmt.Errorf("refresh trakt token: %w", err)
	}

	// Save new tokens to config
	freshAccount.AccessToken = token.AccessToken
	freshAccount.RefreshToken = token.RefreshToken
	freshAccount.ExpiresAt = token.CreatedAt + int64(token.ExpiresIn)
	accessToken, refreshToken, expiresAt := freshAccount.AccessToken, freshAccount.RefreshToken, freshAccount.ExpiresAt

	// Re-load and write only the token fields under the manager lock so a
	// concurrent settings save cannot overwrite the single-use refresh token
	// (or be clobbered by this stale copy).
	if err := configManager.Update(func(cur *config.Settings) error {
		a := cur.Trakt.GetAccountByID(account.ID)
		if a == nil {
			return fmt.Errorf("trakt account %s no longer exists", account.ID)
		}
		a.AccessToken, a.RefreshToken, a.ExpiresAt = accessToken, refreshToken, expiresAt
		return nil
	}); err != nil {
		return "", fmt.Errorf("save refreshed trakt token: %w", err)
	}

	// Update the caller's account struct
	account.AccessToken = token.AccessToken
	account.RefreshToken = token.RefreshToken
	account.ExpiresAt = freshAccount.ExpiresAt

	return token.AccessToken, nil
}

// setTraktHeaders adds required Trakt API headers to a request
func (c *Client) setTraktHeaders(req *http.Request, accessToken string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("trakt-api-version", traktAPIVersion)
	clientID, _ := c.credentials()
	req.Header.Set("trakt-api-key", clientID)
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
}

// GetDeviceCode initiates the device code OAuth flow
func (c *Client) GetDeviceCode() (*DeviceCodeResponse, error) {
	clientID, _ := c.credentials()
	payload := map[string]string{
		"client_id": clientID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/oauth/device/code", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, "")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("trakt device code failed: %s - %s", resp.Status, string(respBody))
	}

	var deviceCode DeviceCodeResponse
	if err := json.NewDecoder(resp.Body).Decode(&deviceCode); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &deviceCode, nil
}

// PollForToken polls for the OAuth token after user has authorized
// Returns nil, nil if still pending authorization
func (c *Client) PollForToken(deviceCode string) (*TokenResponse, error) {
	clientID, clientSecret := c.credentials()
	payload := map[string]string{
		"code":      deviceCode,
		"client_id": clientID,
	}
	addClientSecret(payload, clientSecret)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/oauth/device/token", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, "")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var token TokenResponse
		if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}
		return &token, nil
	case http.StatusBadRequest:
		// 400 means still waiting for user to authorize - this is expected during polling
		return nil, nil
	case http.StatusGone:
		return nil, fmt.Errorf("device code expired")
	case http.StatusConflict:
		return nil, fmt.Errorf("device code already used")
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("polling too fast, slow down")
	default:
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("trakt token poll failed: %s - %s", resp.Status, string(respBody))
	}
}

// RefreshAccessToken refreshes an expired access token
func (c *Client) RefreshAccessToken(refreshToken string) (*TokenResponse, error) {
	clientID, clientSecret := c.credentials()
	payload := map[string]string{
		"refresh_token": refreshToken,
		"client_id":     clientID,
		"redirect_uri":  OOBRedirectURI,
		"grant_type":    "refresh_token",
	}
	addClientSecret(payload, clientSecret)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, traktAPIBaseURL+"/oauth/token", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setTraktHeaders(req, "")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trakt api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("trakt token refresh failed: %s - %s", resp.Status, string(respBody))
	}

	var token TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &token, nil
}
