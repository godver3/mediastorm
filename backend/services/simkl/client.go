package simkl

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"novastream/internal/apiusage"
)

var apiBaseURL = "https://api.simkl.com"

const (
	appName    = "mediastorm"
	appVersion = "1.0"
	userAgent  = "mediastorm/1.0"
)

// SetBaseURLForTest overrides the Simkl API base URL.
func SetBaseURLForTest(url string) {
	apiBaseURL = url
}

// Client handles Simkl API requests.
type Client struct {
	httpClient         *http.Client
	mu                 sync.Mutex
	lastPostByClientID map[string]time.Time
}

// NewClient creates a Simkl API client.
func NewClient() *Client {
	return &Client{
		httpClient:         apiusage.TrackClient(&http.Client{Timeout: 15 * time.Second}, "Simkl", "API request"),
		lastPostByClientID: make(map[string]time.Time),
	}
}

// SetHTTPClientForTest overrides the HTTP client.
func (c *Client) SetHTTPClientForTest(httpClient *http.Client) {
	if httpClient != nil {
		c.httpClient = httpClient
	}
}

type IDs struct {
	Simkl int    `json:"simkl,omitempty"`
	IMDB  string `json:"imdb,omitempty"`
	TMDB  int    `json:"tmdb,omitempty"`
	TVDB  int    `json:"tvdb,omitempty"`
}

type Movie struct {
	Title string `json:"title,omitempty"`
	Year  int    `json:"year,omitempty"`
	IDs   IDs    `json:"ids,omitempty"`
}

type Show struct {
	Title string `json:"title,omitempty"`
	Year  int    `json:"year,omitempty"`
	IDs   IDs    `json:"ids,omitempty"`
}

type Episode struct {
	Season int `json:"season,omitempty"`
	Number int `json:"number,omitempty"`
}

type ScrobbleRequest struct {
	Progress float64  `json:"progress"`
	Movie    *Movie   `json:"movie,omitempty"`
	Show     *Show    `json:"show,omitempty"`
	Episode  *Episode `json:"episode,omitempty"`
}

type ScrobbleResponse struct {
	ID       int64   `json:"id,omitempty"`
	Action   string  `json:"action,omitempty"`
	Progress float64 `json:"progress,omitempty"`
}

type SyncHistoryMovie struct {
	WatchedAt string `json:"watched_at,omitempty"`
	Title     string `json:"title,omitempty"`
	Year      int    `json:"year,omitempty"`
	IDs       IDs    `json:"ids,omitempty"`
}

type SyncHistoryShow struct {
	Title   string              `json:"title,omitempty"`
	Year    int                 `json:"year,omitempty"`
	IDs     IDs                 `json:"ids,omitempty"`
	Seasons []SyncHistorySeason `json:"seasons,omitempty"`
}

type SyncHistorySeason struct {
	Number   int                  `json:"number"`
	Episodes []SyncHistoryEpisode `json:"episodes,omitempty"`
}

type SyncHistoryEpisode struct {
	Number    int    `json:"number"`
	WatchedAt string `json:"watched_at,omitempty"`
}

type SyncHistoryRequest struct {
	Movies []SyncHistoryMovie `json:"movies,omitempty"`
	Shows  []SyncHistoryShow  `json:"shows,omitempty"`
}

type ActivityResponse map[string]interface{}

type AllItemsResponse struct {
	Movies []json.RawMessage `json:"movies,omitempty"`
	Shows  []json.RawMessage `json:"shows,omitempty"`
	Anime  []json.RawMessage `json:"anime,omitempty"`
	Raw    json.RawMessage   `json:"-"`
}

type apiCredentials struct {
	clientID    string
	accessToken string
}

type TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	Scope       string `json:"scope"`
}

type PinResponse struct {
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type PinTokenResponse struct {
	AccessToken string `json:"access_token"`
	UserID      string `json:"user_id,omitempty"`
	Result      string `json:"result,omitempty"`
	Message     string `json:"message,omitempty"`
}

func (c apiCredentials) valid() bool {
	return c.clientID != "" && c.accessToken != ""
}

func (c *Client) ScrobbleStart(clientID, accessToken string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	return c.scrobble(apiCredentials{clientID: clientID, accessToken: accessToken}, "start", req)
}

func (c *Client) ScrobblePause(clientID, accessToken string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	return c.scrobble(apiCredentials{clientID: clientID, accessToken: accessToken}, "pause", req)
}

func (c *Client) ScrobbleStop(clientID, accessToken string, req ScrobbleRequest) (*ScrobbleResponse, error) {
	return c.scrobble(apiCredentials{clientID: clientID, accessToken: accessToken}, "stop", req)
}

// SyncHistoryResponse is the body returned by POST /sync/history.
// Critical: if requested season/episode numbers don't match Simkl's catalog,
// they appear under NotFound — but Simkl may STILL mark the whole ended show
// completed (all aired episodes). Callers must check NotFound and undo.
type SyncHistoryResponse struct {
	Added struct {
		Movies   int `json:"movies"`
		Shows    int `json:"shows"`
		Episodes int `json:"episodes"`
		Statuses []struct {
			Request struct {
				IDs  IDs    `json:"ids"`
				Type string `json:"type"`
			} `json:"request"`
			Response struct {
				Status    string `json:"status"`
				SimklType string `json:"simkl_type"`
			} `json:"response"`
		} `json:"statuses"`
	} `json:"added"`
	NotFound struct {
		Movies   []json.RawMessage `json:"movies"`
		Shows    []json.RawMessage `json:"shows"`
		Episodes []struct {
			IDs     IDs `json:"ids"`
			Seasons []struct {
				Number   int `json:"number"`
				Episodes []struct {
					Number int `json:"number"`
				} `json:"episodes"`
			} `json:"seasons"`
		} `json:"episodes"`
	} `json:"not_found"`
}

func (c *Client) SyncHistory(clientID, accessToken string, req SyncHistoryRequest) error {
	_, err := c.SyncHistorySafe(clientID, accessToken, req)
	return err
}

// SyncHistoryDetailed posts /sync/history and returns the parsed response
// without applying the not_found safety undo.
func (c *Client) SyncHistoryDetailed(clientID, accessToken string, req SyncHistoryRequest) (*SyncHistoryResponse, error) {
	var out SyncHistoryResponse
	path := "/sync/history"
	for _, show := range req.Shows {
		for _, season := range show.Seasons {
			if len(season.Episodes) > 0 {
				path = "/sync/history?skip_auto_watching=yes"
			}
		}
	}
	if _, err := c.post(apiCredentials{clientID: clientID, accessToken: accessToken}, path, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SyncHistorySafe posts /sync/history and undoes accidental full-series
// completes when every requested episode for a show is not_found.
//
// Simkl docs: adding an ended show without valid episodes marks the entire
// series completed. Unmatched S/E numbers put episodes in not_found but the
// show can still be fully completed (Columbo 61/61, DBZ 291/291).
func (c *Client) SyncHistorySafe(clientID, accessToken string, req SyncHistoryRequest) (*SyncHistoryResponse, error) {
	resp, err := c.SyncHistoryDetailed(clientID, accessToken, req)
	if err != nil {
		return resp, err
	}
	// With auto-watching suppressed, unmatched episodes must not erase existing
	// remote watches. Keep the undo only if Simkl reports adding a whole show.
	if resp.Added.Shows > 0 {
		undone, undoErr := c.undoShowsWithAllEpisodesNotFound(clientID, accessToken, req.Shows, resp)
		if undoErr != nil {
			return resp, undoErr
		}
		if undone > 0 {
			log.Printf("[simkl] undid %d accidental full-series complete(s) after episode not_found", undone)
		}
	}
	return resp, nil
}

// RemoveFromHistory posts /sync/history/remove (undo accidental full-show completes).
func (c *Client) RemoveFromHistory(clientID, accessToken string, req SyncHistoryRequest) error {
	_, err := c.post(apiCredentials{clientID: clientID, accessToken: accessToken}, "/sync/history/remove", req, nil)
	return err
}

// UndoShowsWithAllEpisodesNotFound removes shows where every episode we
// requested landed in not_found (Simkl may have completed the whole series).
// Partial not_found (some episodes matched) does not remove the show.
func (c *Client) UndoShowsWithAllEpisodesNotFound(clientID, accessToken string, requested []SyncHistoryShow, resp *SyncHistoryResponse) int {
	undone, err := c.undoShowsWithAllEpisodesNotFound(clientID, accessToken, requested, resp)
	if err != nil {
		log.Printf("[simkl] undo full-complete failed: %v", err)
	}
	return undone
}

func (c *Client) undoShowsWithAllEpisodesNotFound(clientID, accessToken string, requested []SyncHistoryShow, resp *SyncHistoryResponse) (int, error) {
	if c == nil || resp == nil || len(resp.NotFound.Episodes) == 0 || len(requested) == 0 {
		return 0, nil
	}

	// Build not_found set per show: "s:e" keys.
	type nfShow struct {
		ids IDs
		eps map[string]bool
	}
	var notFound []nfShow
	for _, nf := range resp.NotFound.Episodes {
		eps := make(map[string]bool)
		for _, season := range nf.Seasons {
			for _, ep := range season.Episodes {
				eps[fmt.Sprintf("%d:%d", season.Number, ep.Number)] = true
			}
		}
		if len(eps) == 0 {
			continue
		}
		notFound = append(notFound, nfShow{ids: nf.IDs, eps: eps})
	}
	if len(notFound) == 0 {
		return 0, nil
	}

	undone := 0
	for _, show := range requested {
		intended := make(map[string]bool)
		for _, season := range show.Seasons {
			for _, ep := range season.Episodes {
				intended[fmt.Sprintf("%d:%d", season.Number, ep.Number)] = true
			}
		}
		if len(intended) == 0 {
			// Show-level add with no episodes — that path intentionally
			// completes ended series; not our partial-export case.
			continue
		}

		var match *nfShow
		for i := range notFound {
			if idsOverlap(show.IDs, notFound[i].ids) {
				match = &notFound[i]
				break
			}
		}
		if match == nil {
			continue
		}

		// Undo only when every intended episode was not_found.
		allMissing := true
		for key := range intended {
			if !match.eps[key] {
				allMissing = false
				break
			}
		}
		if !allMissing {
			continue
		}

		removeReq := SyncHistoryRequest{Shows: []SyncHistoryShow{{IDs: show.IDs}}}
		// Prefer not_found IDs if they include a stronger match set.
		if match.ids != (IDs{}) {
			removeReq.Shows[0].IDs = match.ids
		}
		if err := c.RemoveFromHistory(clientID, accessToken, removeReq); err != nil {
			return undone, fmt.Errorf("undo Simkl accidental full-series complete: %w", err)
		}
		log.Printf("[simkl] undid accidental full-series complete (all %d requested episode(s) not_found) tmdb=%d tvdb=%d imdb=%s",
			len(intended), show.IDs.TMDB, show.IDs.TVDB, show.IDs.IMDB)
		undone++
	}
	return undone, nil
}

func idsOverlap(a, b IDs) bool {
	if a.Simkl > 0 && a.Simkl == b.Simkl {
		return true
	}
	if a.TMDB > 0 && a.TMDB == b.TMDB {
		return true
	}
	if a.TVDB > 0 && a.TVDB == b.TVDB {
		return true
	}
	if a.IMDB != "" && b.IMDB != "" && strings.EqualFold(a.IMDB, b.IMDB) {
		return true
	}
	return false
}

func (c *Client) GetActivities(clientID, accessToken string) (ActivityResponse, error) {
	var out ActivityResponse
	if err := c.get(apiCredentials{clientID: clientID, accessToken: accessToken}, "/sync/activities", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) GetInitialSyncItems(clientID, accessToken, bucket string) (*AllItemsResponse, error) {
	if bucket != "movies" && bucket != "shows" && bucket != "anime" {
		return nil, fmt.Errorf("unsupported simkl sync bucket: %s", bucket)
	}
	q := url.Values{}
	q.Set("extended", "full")
	q.Set("episode_watched_at", "yes")
	q.Set("include_all_episodes", "yes")

	var out AllItemsResponse
	if err := c.get(apiCredentials{clientID: clientID, accessToken: accessToken}, "/sync/all-items/"+bucket, q, &out); err != nil {
		return nil, err
	}
	if len(out.Raw) > 0 && out.Movies == nil && out.Shows == nil && out.Anime == nil {
		var items []json.RawMessage
		if err := json.Unmarshal(out.Raw, &items); err == nil {
			switch bucket {
			case "movies":
				out.Movies = items
			case "shows":
				out.Shows = items
			case "anime":
				out.Anime = items
			}
		}
	}
	return &out, nil
}

// ListItem is a normalized entry from a Simkl status bucket, suitable for
// building home-shelf curated lists.
type ListItem struct {
	Title     string
	Year      int
	MediaType string // "movie" or "show"
	Status    string // plantowatch, watching, completed, hold, dropped
	IDs       IDs
}

// validSimklStatuses enumerates the Simkl list/status buckets.
var validSimklStatuses = map[string]bool{
	"plantowatch": true,
	"watching":    true,
	"completed":   true,
	"hold":        true,
	"dropped":     true,
}
