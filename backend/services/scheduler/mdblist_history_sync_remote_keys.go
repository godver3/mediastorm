package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"novastream/config"
	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/mdblist"
	"strconv"
	"strings"
	"time"
)

// fetchMDBListRemoteHistoryKeys pages through the full MDBList watched history
// (no since filter) and returns the keys used to match local history.
func (s *Service) fetchMDBListRemoteHistoryKeys(task config.ScheduledTask, account *config.MDBListAccount) (map[string]bool, error) {
	parent := s.taskContext()
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	httpClient := &http.Client{Timeout: 30 * time.Second}
	keys := make(map[string]bool)
	offset, limit := 0, 500
	for {
		values := url.Values{"apikey": {account.APIKey}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
		resp, err := fetchMDBListHistoryPage(ctx, httpClient, "https://api.mdblist.com/sync/watched?"+values.Encode(), task.ID, offset, waitMDBListRetry)
		if err != nil {
			return nil, fmt.Errorf("list MDBList history for removal check: %w", err)
		}
		var page *struct {
			Movies []struct {
				LastWatchedAt string `json:"last_watched_at"`
				Movie         struct {
					IDs struct {
						IMDB string `json:"imdb"`
						TMDB int    `json:"tmdb"`
					} `json:"ids"`
				} `json:"movie"`
			} `json:"movies"`
			Episodes []struct {
				LastWatchedAt string `json:"last_watched_at"`
				Episode       struct {
					Season int `json:"season"`
					Number int `json:"number"`
					Show   struct {
						IDs struct {
							IMDB string `json:"imdb"`
							TMDB int    `json:"tmdb"`
						} `json:"ids"`
					} `json:"show"`
				} `json:"episode"`
			} `json:"episodes"`
			Shows      []json.RawMessage `json:"shows"`
			Seasons    []json.RawMessage `json:"seasons"`
			Pagination struct {
				HasMore bool `json:"has_more"`
				Limit   int  `json:"limit"`
			} `json:"pagination"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode MDBList history for removal check: %w", decodeErr)
		}
		if page == nil {
			return nil, errors.New("MDBList returned null instead of history")
		}
		for _, m := range page.Movies {
			if m.LastWatchedAt == "" {
				continue
			}
			for _, key := range mdblistHistoryKeys("movie", mdblistIDs{imdb: m.Movie.IDs.IMDB, tmdb: m.Movie.IDs.TMDB}, 0, 0) {
				keys[key] = true
			}
		}
		for _, e := range page.Episodes {
			if e.LastWatchedAt == "" {
				continue
			}
			ids := mdblistIDs{imdb: e.Episode.Show.IDs.IMDB, tmdb: e.Episode.Show.IDs.TMDB}
			for _, key := range mdblistHistoryKeys("episode", ids, e.Episode.Season, e.Episode.Number) {
				keys[key] = true
			}
		}
		if !page.Pagination.HasMore {
			return keys, nil
		}
		step := page.Pagination.Limit
		if step <= 0 {
			step = limit
		}
		if len(page.Movies)+len(page.Episodes)+len(page.Shows)+len(page.Seasons) == 0 {
			return nil, fmt.Errorf("MDBList history returned an empty page with has_more=true (offset %d)", offset)
		}
		offset += step
	}
}

// mdblistLocalHistoryKeys mirrors the IDs and coordinates the exporter sends,
// including the hybrid absolute number used for not_found retries.
func mdblistLocalHistoryKeys(item models.WatchHistoryItem) []string {
	if item.MediaType == "movie" {
		return mdblistHistoryKeys("movie", extractMDBListIDs(item.ExternalIDs), 0, 0)
	}
	ids := extractMDBListIDs(mediaidentity.EnrichShowExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs))
	keys := mdblistHistoryKeys("episode", ids, item.SeasonNumber, item.EpisodeNumber)
	if absolute := mdblist.HybridEpisodeNumber(item.EpisodeNumber, item.ExternalIDs); absolute > 0 && absolute != item.EpisodeNumber {
		keys = append(keys, mdblistHistoryKeys("episode", ids, item.SeasonNumber, absolute)...)
	}
	return keys
}

func mdblistHistoryKeys(mediaType string, ids mdblistIDs, season, episode int) []string {
	var keys []string
	switch mediaType {
	case "movie":
		if ids.tmdb > 0 {
			keys = append(keys, fmt.Sprintf("movie:tmdb:%d", ids.tmdb))
		}
		if imdb := strings.ToLower(strings.TrimSpace(ids.imdb)); imdb != "" {
			keys = append(keys, "movie:imdb:"+imdb)
		}
	case "episode":
		if season < 0 || episode <= 0 {
			return nil
		}
		if ids.tmdb > 0 {
			keys = append(keys, fmt.Sprintf("episode:tmdb:%d:%d:%d", ids.tmdb, season, episode))
		}
		if imdb := strings.ToLower(strings.TrimSpace(ids.imdb)); imdb != "" {
			keys = append(keys, fmt.Sprintf("episode:imdb:%s:%d:%d", imdb, season, episode))
		}
	}
	return keys
}

// API keys live in MDBList query strings; do not expose the URL in task errors.
func mdblistRequestError(err error) error {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return requestErr.Err
	}
	return err
}

func mdblistReportedTotal(total *int) string {
	if total == nil {
		return "unknown"
	}
	return strconv.Itoa(*total)
}
