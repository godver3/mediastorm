package plex

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/internal/apiusage"
)

// GetServerItemDetails fetches detailed metadata including GUIDs from a Plex server
func (c *Client) GetServerItemDetails(server PlexResource, ratingKey string) (*WatchHistoryItem, error) {
	serverURL, err := PreferredConnection(server)
	if err != nil {
		return nil, err
	}

	params := url.Values{"X-Plex-Token": {server.AccessToken}, "includeGuids": {"1"}}
	detailsURL := fmt.Sprintf("%s/library/metadata/%s?%s", serverURL, url.PathEscape(ratingKey), params.Encode())

	req, err := http.NewRequest(http.MethodGet, detailsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	c.setPlexHeaders(req)
	req.Header.Set("X-Plex-Token", server.AccessToken)

	client := apiusage.TrackClient(&http.Client{Timeout: 30 * time.Second}, "Plex", "Server API request")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex server request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil // Non-critical, return nil
	}

	var detailsResp struct {
		MediaContainer struct {
			Metadata []struct {
				RatingKey            string `json:"ratingKey"`
				Title                string `json:"title"`
				Type                 string `json:"type"`
				Year                 int    `json:"year"`
				GUID                 string `json:"guid"`
				GrandparentTitle     string `json:"grandparentTitle,omitempty"`
				ParentTitle          string `json:"parentTitle,omitempty"`
				GrandparentRatingKey string `json:"grandparentRatingKey,omitempty"`
				Index                int    `json:"index,omitempty"`
				ParentIndex          int    `json:"parentIndex,omitempty"`
				Thumb                string `json:"thumb,omitempty"`
				Guids                []struct {
					ID string `json:"id"`
				} `json:"Guid"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&detailsResp); err != nil {
		return nil, nil
	}

	if len(detailsResp.MediaContainer.Metadata) == 0 {
		return nil, nil
	}

	item := detailsResp.MediaContainer.Metadata[0]
	result := &WatchHistoryItem{
		RatingKey:            item.RatingKey,
		Title:                item.Title,
		Type:                 item.Type,
		Year:                 item.Year,
		GUID:                 item.GUID,
		GrandparentTitle:     item.GrandparentTitle,
		ParentTitle:          item.ParentTitle,
		GrandparentRatingKey: item.GrandparentRatingKey,
		Index:                item.Index,
		ParentIndex:          item.ParentIndex,
		Thumb:                item.Thumb,
		ExternalIDs:          make(map[string]string),
	}

	// Parse main GUID
	for k, v := range ParseGUID(item.GUID) {
		result.ExternalIDs[k] = v
	}

	// Parse additional GUIDs array
	for _, g := range item.Guids {
		for k, v := range ParseGUID(g.ID) {
			result.ExternalIDs[k] = v
		}
	}

	return result, nil
}

// ProgressCallback is called to report progress during long operations
type ProgressCallback func(stage string, current, total int)

// GetAllWatchHistory fetches watch history from all owned servers
// If accountID > 0, filters history to only that Plex user account
func (c *Client) GetAllWatchHistory(authToken string, limit int, accountID int) ([]WatchHistoryItem, error) {
	return c.GetAllWatchHistoryWithProgress(authToken, limit, accountID, nil)
}

// GetWatchHistoryForServer fetches history from one explicitly selected Plex
// server and connection. Scheduled tasks use this so accounts with multiple
// servers do not import history from an unintended server or address.
func (c *Client) GetWatchHistoryForServer(authToken, serverID, serverURL string, limit int, accountID int) ([]WatchHistoryItem, error) {
	servers, err := c.GetOwnedVisibleServers(authToken)
	if err != nil {
		return nil, err
	}
	serverID = strings.TrimSpace(serverID)
	for _, server := range servers {
		if server.ClientIdentifier != serverID {
			continue
		}
		server, err = WithConnection(server, serverURL)
		if err != nil {
			return nil, err
		}
		history, err := c.GetServerWatchHistory(server, limit, accountID)
		if err != nil {
			return nil, err
		}
		c.fetchDetailsParallel(server, history, nil)
		return history, nil
	}
	return nil, fmt.Errorf("selected Plex server is unavailable")
}

// GetAllWatchHistoryWithProgress fetches watch history with progress reporting
func (c *Client) GetAllWatchHistoryWithProgress(authToken string, limit int, accountID int, progress ProgressCallback) ([]WatchHistoryItem, error) {
	if progress != nil {
		progress("servers", 0, 0)
	}

	servers, err := c.GetOwnedServers(authToken)
	if err != nil {
		return nil, err
	}

	if len(servers) == 0 {
		return nil, fmt.Errorf("no online owned Plex servers found")
	}

	var allHistory []WatchHistoryItem
	var lastErr error

	for serverIdx, server := range servers {
		if progress != nil {
			progress("fetching", serverIdx+1, len(servers))
		}

		history, err := c.GetServerWatchHistory(server, limit, accountID)
		if err != nil {
			lastErr = err
			continue // Try other servers
		}

		// Fetch details in parallel with worker pool
		c.fetchDetailsParallel(server, history, progress)

		allHistory = append(allHistory, history...)
	}

	// If no history but we had errors, return the last error
	if len(allHistory) == 0 && lastErr != nil {
		return nil, lastErr
	}

	return allHistory, nil
}

// detailsJob represents a job to fetch details for a history item
type detailsJob struct {
	index int
	item  *WatchHistoryItem
}

// fetchDetailsParallel fetches item details concurrently using a worker pool
func (c *Client) fetchDetailsParallel(server PlexResource, history []WatchHistoryItem, progress ProgressCallback) {
	if len(history) == 0 {
		return
	}

	const numWorkers = 10 // Concurrent requests to Plex server

	jobs := make(chan detailsJob, len(history))
	done := make(chan struct{}, len(history))

	// Start workers
	for w := 0; w < numWorkers; w++ {
		go func() {
			for job := range jobs {
				// History can retain a provider GUID after an item leaves the library.
				if job.item.Type == "movie" {
					ids := ParseGUID(job.item.GUID)
					for provider, id := range job.item.ExternalIDs {
						ids[provider] = id
					}
					job.item.ExternalIDs = ids
				}
				details, err := c.GetServerItemDetails(server, job.item.RatingKey)
				// Episode provider IDs identify the episode, never its parent show.
				// Clear them even when either metadata request fails.
				if job.item.Type == "episode" {
					job.item.ExternalIDs = nil
				}
				if err == nil && details != nil {
					job.item.GUID = details.GUID
					job.item.Year = details.Year
					if job.item.Type != "episode" {
						if job.item.ExternalIDs == nil {
							job.item.ExternalIDs = make(map[string]string)
						}
						for provider, id := range details.ExternalIDs {
							job.item.ExternalIDs[provider] = id
						}
					} else if details.GrandparentRatingKey != "" {
						// History responses can omit this key; library metadata has it.
						job.item.GrandparentRatingKey = details.GrandparentRatingKey
					}
				}
				if job.item.Type == "episode" && job.item.GrandparentRatingKey != "" {
					showDetails, err := c.GetServerItemDetails(server, job.item.GrandparentRatingKey)
					if err == nil && showDetails != nil && showDetails.Type == "show" {
						job.item.ExternalIDs = showDetails.ExternalIDs
					}
				}
				done <- struct{}{}
			}
		}()
	}

	// Send jobs
	for i := range history {
		jobs <- detailsJob{index: i, item: &history[i]}
	}
	close(jobs)

	// Wait for completion with progress updates
	completed := 0
	for range history {
		<-done
		completed++
		if progress != nil && completed%5 == 0 { // Update every 5 items to reduce overhead
			progress("details", completed, len(history))
		}
	}

	// Final progress update
	if progress != nil {
		progress("details", len(history), len(history))
	}
}
