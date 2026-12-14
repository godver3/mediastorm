package jellyfin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// GetWatchHistory fetches played movies, series, and episodes from Jellyfin.
func (c *Client) GetWatchHistory(serverURL, token, userID string) ([]JellyfinItem, error) {
	serverURL, err := NormalizeServerURL(serverURL)
	if err != nil {
		return nil, fmt.Errorf("invalid server URL: %w", err)
	}

	params := url.Values{
		"Filters":          {"IsPlayed"},
		"IncludeItemTypes": {"Movie,Series,Episode"},
		"Recursive":        {"true"},
		"Fields":           {"ProviderIds"},
		"SortBy":           {"DatePlayed"},
		"SortOrder":        {"Descending"},
	}

	endpoint := fmt.Sprintf("%s/Users/%s/Items?%s", serverURL, userID, params.Encode())

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", authHeader(token))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch watch history: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("fetch watch history failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		Items []JellyfinItem `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode watch history: %w", err)
	}

	// Normalize provider ID keys to lowercase
	for i := range result.Items {
		result.Items[i].ProviderIDs = normalizeProviderIDs(result.Items[i].ProviderIDs)
	}

	return result.Items, nil
}

// normalizeProviderIDs converts provider ID keys to lowercase (Tmdb → tmdb, Imdb → imdb).
func normalizeProviderIDs(ids map[string]string) map[string]string {
	if ids == nil {
		return nil
	}
	normalized := make(map[string]string, len(ids))
	for k, v := range ids {
		normalized[strings.ToLower(k)] = v
	}
	return normalized
}

// NormalizeMediaType converts Jellyfin types to our internal format.
func NormalizeMediaType(jellyfinType string) string {
	switch jellyfinType {
	case "Movie":
		return "movie"
	case "Series":
		return "series"
	case "Episode":
		return "episode"
	default:
		return strings.ToLower(jellyfinType)
	}
}
