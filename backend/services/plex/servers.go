package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/internal/apiusage"
)

// GetResources retrieves the user's Plex resources (servers, clients)
func (c *Client) GetResources(authToken string) ([]PlexResource, error) {
	resourcesURL := fmt.Sprintf("%s/resources?includeHttps=1&includeRelay=1", plexTVBaseURL)

	req, err := http.NewRequest(http.MethodGet, resourcesURL, nil)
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
		return nil, fmt.Errorf("plex resources failed: %s - %s", resp.Status, string(body))
	}

	var resources []PlexResource
	if err := json.NewDecoder(resp.Body).Decode(&resources); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return resources, nil
}

// GetOwnedServers returns only owned Plex Media Server resources that are online
func (c *Client) GetOwnedServers(authToken string) ([]PlexResource, error) {
	resources, err := c.GetResources(authToken)
	if err != nil {
		return nil, err
	}

	var servers []PlexResource
	for _, r := range resources {
		// Filter for owned servers that provide "server" capability
		if r.Owned && strings.Contains(r.Provides, "server") && r.Presence {
			servers = append(servers, r)
		}
	}
	return servers, nil
}

// GetOwnedVisibleServers returns owned Plex Media Servers even when Plex Cloud
// reports them offline. A selected LAN, VPN, or reverse-proxy URL may still be
// reachable from mediastorm in that state.
func (c *Client) GetOwnedVisibleServers(authToken string) ([]PlexResource, error) {
	resources, err := c.GetResources(authToken)
	if err != nil {
		return nil, err
	}
	servers := []PlexResource{}
	for _, resource := range resources {
		if resource.Owned && strings.Contains(resource.Provides, "server") {
			servers = append(servers, resource)
		}
	}
	return servers, nil
}

// GetAccessibleServers returns online Plex Media Servers visible to the token,
// including shared servers. Library access is still enforced by Plex itself.
func (c *Client) GetAccessibleServers(authToken string) ([]PlexResource, error) {
	resources, err := c.GetResources(authToken)
	if err != nil {
		return nil, err
	}
	servers := []PlexResource{}
	for _, resource := range resources {
		if strings.Contains(resource.Provides, "server") && resource.Presence {
			servers = append(servers, resource)
		}
	}
	return servers, nil
}

// GetVisibleServers returns every Plex Media Server visible to the token.
// Presence is intentionally not enforced so a custom LAN, VPN, or reverse-proxy
// address can be verified even when Plex Cloud considers the server offline.
func (c *Client) GetVisibleServers(authToken string) ([]PlexResource, error) {
	resources, err := c.GetResources(authToken)
	if err != nil {
		return nil, err
	}
	servers := []PlexResource{}
	for _, resource := range resources {
		if strings.Contains(resource.Provides, "server") {
			servers = append(servers, resource)
		}
	}
	return servers, nil
}

func PreferredConnection(server PlexResource) (string, error) {
	for _, want := range []struct {
		local, relay bool
		protocol     string
	}{{true, false, "https"}, {true, false, "http"}, {false, false, "https"}, {false, false, "http"}, {false, true, "https"}} {
		for _, conn := range server.Connections {
			if conn.Local == want.local && conn.Relay == want.relay && conn.Protocol == want.protocol {
				return strings.TrimRight(conn.URI, "/"), nil
			}
		}
	}
	if len(server.Connections) > 0 {
		return strings.TrimRight(server.Connections[0].URI, "/"), nil
	}
	return "", fmt.Errorf("no available connection for server %s", server.Name)
}

// NormalizeServerURL validates and normalizes a user-selected Plex server base
// URL. Paths are allowed for reverse-proxy deployments, but credentials,
// queries, and fragments are not part of a server address.
func NormalizeServerURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("invalid Plex server address: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("Plex server address must use http or https")
	}
	if parsed.Host == "" {
		return "", errors.New("Plex server address must include a host")
	}
	if parsed.User != nil {
		return "", errors.New("Plex server address cannot include credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("Plex server address cannot include a query or fragment")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

// WithConnection pins a Plex resource to a previously verified address.
func WithConnection(server PlexResource, serverURL string) (PlexResource, error) {
	normalized, err := NormalizeServerURL(serverURL)
	if err != nil {
		return PlexResource{}, err
	}
	parsed, _ := url.Parse(normalized)
	port, _ := strconv.Atoi(parsed.Port())
	server.Connections = []PlexConnection{{
		Protocol: parsed.Scheme,
		Address:  parsed.Hostname(),
		Port:     port,
		URI:      normalized,
	}}
	return server, nil
}

func (c *Client) GetServerLibraries(server PlexResource) ([]PlexLibrary, error) {
	base, err := PreferredConnection(server)
	if err != nil {
		return nil, err
	}
	return c.GetServerLibrariesAt(context.Background(), server, base)
}

// GetServerLibrariesAt verifies a specific advertised or custom server address
// and returns every library available through it. Consumers decide how each
// Plex library type maps onto the local movie/show/other model.
func (c *Client) GetServerLibrariesAt(ctx context.Context, server PlexResource, serverURL string) ([]PlexLibrary, error) {
	pinned, err := WithConnection(server, serverURL)
	if err != nil {
		return nil, err
	}
	base, _ := PreferredConnection(pinned)
	var result struct {
		MediaContainer struct {
			Directory []PlexLibrary `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := c.serverJSON(ctx, pinned, base+"/library/sections", nil, &result); err != nil {
		return nil, err
	}
	return result.MediaContainer.Directory, nil
}

func (c *Client) GetServerLibraryItems(server PlexResource, sectionID, libraryType string) ([]PlexLibraryItem, error) {
	base, err := PreferredConnection(server)
	if err != nil {
		return nil, err
	}
	params := url.Values{"includeGuids": {"1"}}
	if libraryType == "show" {
		params.Set("type", "4")
	}
	items, err := c.getServerLibraryItems(server, base, sectionID, params)
	if err != nil || libraryType != "show" {
		return items, err
	}

	showParams := url.Values{"includeGuids": {"1"}, "type": {"2"}}
	shows, err := c.getServerLibraryItems(server, base, sectionID, showParams)
	if err != nil {
		return nil, err
	}
	parents := make(map[string]PlexLibraryItem, len(shows))
	for _, show := range shows {
		parents[show.RatingKey] = show
	}
	for i := range items {
		parent, ok := parents[items[i].GrandparentRatingKey]
		if !ok {
			continue
		}
		items[i].GrandparentGuid = append([]PlexGuid(nil), parent.Guid...)
		items[i].GrandparentYear = parent.Year
	}
	return items, nil
}

func (c *Client) getServerLibraryItems(server PlexResource, base, sectionID string, params url.Values) ([]PlexLibraryItem, error) {
	start := 0
	items := []PlexLibraryItem{}
	for {
		params.Set("X-Plex-Container-Start", strconv.Itoa(start))
		params.Set("X-Plex-Container-Size", "500")
		var page struct {
			MediaContainer struct {
				TotalSize int               `json:"totalSize"`
				Size      int               `json:"size"`
				Metadata  []PlexLibraryItem `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		endpoint := fmt.Sprintf("%s/library/sections/%s/all", base, url.PathEscape(sectionID))
		if err := c.serverJSON(context.Background(), server, endpoint, params, &page); err != nil {
			return nil, err
		}
		items = append(items, page.MediaContainer.Metadata...)
		start += len(page.MediaContainer.Metadata)
		if len(page.MediaContainer.Metadata) == 0 || (page.MediaContainer.TotalSize > 0 && start >= page.MediaContainer.TotalSize) || (page.MediaContainer.TotalSize == 0 && len(page.MediaContainer.Metadata) < 500) {
			break
		}
	}
	return items, nil
}

// GetServerMetadata fetches full metadata (including Media.Part keys) for one rating key.
func (c *Client) GetServerMetadata(ctx context.Context, server PlexResource, ratingKey string) (*PlexLibraryItem, error) {
	ratingKey = strings.TrimSpace(ratingKey)
	if ratingKey == "" {
		return nil, errors.New("rating key is empty")
	}
	base, err := PreferredConnection(server)
	if err != nil {
		return nil, err
	}
	var result struct {
		MediaContainer struct {
			Metadata []PlexLibraryItem `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	endpoint := fmt.Sprintf("%s/library/metadata/%s", base, url.PathEscape(ratingKey))
	if err := c.serverJSON(ctx, server, endpoint, url.Values{"includeGuids": {"1"}}, &result); err != nil {
		return nil, err
	}
	if len(result.MediaContainer.Metadata) == 0 {
		return nil, fmt.Errorf("Plex metadata not found for ratingKey %s", ratingKey)
	}
	item := result.MediaContainer.Metadata[0]
	return &item, nil
}

func (c *Client) OpenServerPath(ctx context.Context, server PlexResource, path, method, rangeHeader string) (*http.Response, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("Plex media path is empty (missing partKey; re-sync the remote library)")
	}
	base, err := PreferredConnection(server)
	if err != nil {
		return nil, err
	}
	endpoint := path
	if !strings.HasPrefix(endpoint, "http") {
		endpoint = base + "/" + strings.TrimLeft(path, "/")
	}
	// Guard against accidentally requesting the server root (invalid dual Content-Length responses).
	if parsed, err := url.Parse(endpoint); err == nil {
		if strings.Trim(parsed.Path, "/") == "" {
			return nil, fmt.Errorf("Plex media path resolved to server root %q (missing partKey; re-sync the remote library)", endpoint)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, err
	}
	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", server.AccessToken)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	return c.streamClient.Do(req)
}

// ReportTimeline registers a direct-play session with Plex Media Server.
func (c *Client) ReportTimeline(
	ctx context.Context,
	server PlexResource,
	ratingKey, sessionID, state string,
	position, duration time.Duration,
) error {
	base, err := PreferredConnection(server)
	if err != nil {
		return err
	}
	params := url.Values{
		"key":       {"/library/metadata/" + ratingKey},
		"ratingKey": {ratingKey},
		"state":     {state},
		"time":      {strconv.FormatInt(position.Milliseconds(), 10)},
		"duration":  {strconv.FormatInt(duration.Milliseconds(), 10)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/:/timeline?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", server.AccessToken)
	req.Header.Set("X-Plex-Session-Identifier", sessionID)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Plex timeline failed: %s", resp.Status)
	}
	return nil
}

func (c *Client) serverJSON(ctx context.Context, server PlexResource, endpoint string, params url.Values, out interface{}) error {
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", server.AccessToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("plex server failed: %s - %s", resp.Status, string(body))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// GetServerWatchHistory fetches watch history from a specific Plex server
// If accountID > 0, filters history to only that Plex user account
func (c *Client) GetServerWatchHistory(server PlexResource, limit int, accountID int) ([]WatchHistoryItem, error) {
	serverURL, err := PreferredConnection(server)
	if err != nil {
		return nil, err
	}

	// Build history URL with pagination and optional account filter
	historyURL := fmt.Sprintf("%s/status/sessions/history/all", serverURL)
	params := url.Values{}
	params.Set("X-Plex-Token", server.AccessToken)
	params.Set("includeGuids", "1")
	if limit > 0 {
		params.Set("X-Plex-Container-Size", strconv.Itoa(limit))
	}
	if accountID > 0 {
		params.Set("accountID", strconv.Itoa(accountID))
	}

	fullURL := historyURL + "?" + params.Encode()

	req, err := http.NewRequest(http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", server.AccessToken)

	// Use a client with longer timeout for server connections
	client := apiusage.TrackClient(&http.Client{Timeout: 60 * time.Second}, "Plex", "Server API request")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex server request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("plex history failed: %s - %s", resp.Status, string(body))
	}

	var historyResp struct {
		MediaContainer struct {
			Size     int                `json:"size"`
			Metadata []WatchHistoryItem `json:"Metadata"`
		} `json:"MediaContainer"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&historyResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	// Add server name to each item
	for i := range historyResp.MediaContainer.Metadata {
		historyResp.MediaContainer.Metadata[i].ServerName = server.Name
		item := &historyResp.MediaContainer.Metadata[i]
		if item.Type == "movie" {
			item.ExternalIDs = ParseGUID(item.GUID)
			for _, guid := range item.Guid {
				for provider, id := range ParseGUID(guid.ID) {
					item.ExternalIDs[provider] = id
				}
			}
		}
	}

	return historyResp.MediaContainer.Metadata, nil
}
