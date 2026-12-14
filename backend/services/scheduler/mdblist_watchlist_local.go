package scheduler

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
)

func (s *Service) syncMDBListWatchlistToLocal(account *config.MDBListAccount, profileID, syncSource, deleteBehavior string, dryRun bool) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}

	items, err := fetchMDBListWatchlist(account.APIKey)
	if err != nil {
		return result, err
	}

	// Build set of MDBList item keys for deletion checking
	mdblistItemKeys := make(map[string]bool)

	// Build existing keys index using all stable identifiers for cross-ID matching.
	existingItems, _ := s.watchlistService.List(profileID)
	existingKeys := make(map[string]bool)
	for _, item := range existingItems {
		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, item.ID, item.ExternalIDs) {
			existingKeys[key] = true
		}
	}

	imported := 0
	for _, item := range items {
		// Map MDBList mediatype to internal format
		mediaType := "movie"
		if item.MediaType == "show" {
			mediaType = "series"
		}

		// Build item ID and external IDs from the nested ids object
		var itemID string
		extIDs := make(map[string]string)
		if item.IDs.IMDB != "" {
			extIDs["imdb"] = item.IDs.IMDB
			itemID = item.IDs.IMDB
		}
		if item.IDs.TMDB != 0 {
			extIDs["tmdb"] = strconv.Itoa(item.IDs.TMDB)
			if itemID == "" {
				itemID = strconv.Itoa(item.IDs.TMDB)
			}
		}
		if item.IDs.TVDB != nil && *item.IDs.TVDB != 0 {
			extIDs["tvdb"] = strconv.Itoa(*item.IDs.TVDB)
			if itemID == "" {
				itemID = strconv.Itoa(*item.IDs.TVDB)
			}
		}

		if itemID == "" {
			log.Printf("[scheduler] Skipping MDBList watchlist item %q: no provider IDs", item.Title)
			continue
		}
		input := s.enrichSyncedWatchlistIdentity("MDBList", models.WatchlistUpsert{
			ID:          itemID,
			MediaType:   mediaType,
			Name:        item.Title,
			Year:        item.ReleaseYear,
			ExternalIDs: extIDs,
			SyncSource:  syncSource,
			SyncedAt:    &now,
		})

		for _, key := range schedulerWatchlistMatchKeys(mediaType, input.ID, input.ExternalIDs) {
			mdblistItemKeys[key] = true
		}
		isNew := !schedulerWatchlistHasAnyKey(existingKeys, mediaType, input.ID, input.ExternalIDs)
		if isNew && dryRun && s.watchlistService.RemovedSince(profileID, mediaType, input.ID, input.ExternalIDs, time.Time{}) {
			isNew = false // the import skips items the user removed locally
		}

		if dryRun {
			if isNew {
				result.ToAdd = append(result.ToAdd, config.DryRunItem{
					Name:      item.Title,
					MediaType: mediaType,
					ID:        input.ID,
				})
			}
			imported++
			continue
		}

		if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
			logWatchlistImportError("MDBList", item.Title, err)
			continue
		}
		imported++
	}

	// Handle deletions for delete/mirror modes
	if deleteBehavior != "additive" {
		localItems, err := s.watchlistService.List(profileID)
		if err != nil {
			log.Printf("[scheduler] Failed to list local items for deletion check: %v", err)
		}
		for _, item := range localItems {
			if schedulerWatchlistHasAnyKey(mdblistItemKeys, item.MediaType, item.ID, item.ExternalIDs) {
				continue // Item still in MDBList, keep it
			}
			// "delete" only removes items this task synced; "mirror" removes
			// everything not in MDBList.
			if deleteBehavior == "delete" && item.SyncSource != syncSource {
				continue
			}
			if dryRun {
				log.Printf("[scheduler] DRY RUN: Would remove from local: %s", item.Name)
				result.ToRemove = append(result.ToRemove, config.DryRunItem{
					Name:      item.Name,
					MediaType: item.MediaType,
					ID:        item.ID,
				})
				continue
			}
			if _, err := s.watchlistService.RemoveSynced(profileID, item.MediaType, item.ID); err != nil {
				log.Printf("[scheduler] Failed to remove stale MDBList watchlist item: %v", err)
			}
		}
	}

	result.Count = imported
	log.Printf("[scheduler] Imported %d items from MDBList watchlist", imported)

	return result, nil
}

func schedulerWatchlistHasAnyKey(keys map[string]bool, mediaType, id string, externalIDs map[string]string) bool {
	for _, key := range schedulerWatchlistMatchKeys(mediaType, id, externalIDs) {
		if keys[key] {
			return true
		}
	}
	return false
}

func schedulerWatchlistMatchKeys(mediaType, id string, externalIDs map[string]string) []string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	id = strings.TrimSpace(id)
	externalIDs = schedulerNormalizeExternalIDs(externalIDs)

	keys := make([]string, 0, 8)
	seen := make(map[string]bool)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		key := mediaType + ":" + value
		if seen[key] {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}

	add(id)
	switch mediaType {
	case "movie":
		if v := externalIDs["tvdb"]; v != "" {
			add("tvdb:movie:" + v)
			add(v)
		}
		if v := externalIDs["tmdb"]; v != "" {
			add("tmdb:movie:" + v)
			add(v)
		}
	case "series":
		if v := externalIDs["tvdb"]; v != "" {
			add("tvdb:series:" + v)
			add(v)
		}
		if v := externalIDs["tmdb"]; v != "" {
			add("tmdb:tv:" + v)
			add(v)
		}
	}
	if v := externalIDs["imdb"]; v != "" {
		add(v)
		add("imdb:" + v)
	}
	// Source-native IDs are required to reconcile an older source-only row after
	// metadata enrichment adds a canonical TMDB/TVDB/IMDb identity.
	for _, provider := range []string{"plex", "trakt", "jellyfin"} {
		if v := externalIDs[provider]; v != "" {
			add(v)
			add(provider + ":" + v)
		}
	}
	return keys
}

func schedulerNormalizeExternalIDs(externalIDs map[string]string) map[string]string {
	if len(externalIDs) == 0 {
		return nil
	}
	out := make(map[string]string, len(externalIDs))
	for key, value := range externalIDs {
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if key == "" || value == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type mdblistIDs struct {
	imdb string
	tmdb int
}

func extractMDBListIDs(extIDs map[string]string) mdblistIDs {
	var ids mdblistIDs
	if v, ok := extIDs["imdb"]; ok {
		ids.imdb = v
	}
	if v, ok := extIDs["tmdb"]; ok {
		ids.tmdb, _ = strconv.Atoi(v)
	}
	// Note: MDBList does not support TVDB IDs
	return ids
}

func formatMDBListIDsMap(ids mdblistIDs) map[string]interface{} {
	m := make(map[string]interface{})
	if ids.imdb != "" {
		m["imdb"] = ids.imdb
	}
	if ids.tmdb != 0 {
		m["tmdb"] = ids.tmdb
	}
	return m
}

func postToMDBList(apiKey, path, body string) error {
	_, err := postToMDBListBody(apiKey, path, body)
	return err
}

func postToMDBListBody(apiKey, path, body string) ([]byte, error) {
	url := fmt.Sprintf("https://api.mdblist.com%s?apikey=%s", path, apiKey)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("mdblist %s: %w", path, mdblistRequestError(err))
	}
	defer resp.Body.Close()
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if readErr != nil {
		return nil, fmt.Errorf("read mdblist %s response: %w", path, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return respBody, fmt.Errorf("mdblist %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}
	return respBody, nil
}

// parseMDBListNotFoundEpisodes returns show-scoped "imdb|tmdb|season:number" keys
// from a /sync/watched response.
func parseMDBListNotFoundEpisodes(respBody []byte) map[string]bool {
	out := make(map[string]bool)
	if len(respBody) == 0 {
		return out
	}
	var parsed struct {
		NotFound struct {
			Episodes []struct {
				Season int `json:"season"`
				Number int `json:"number"`
				Show   struct {
					IDs struct {
						IMDB string `json:"imdb"`
						TMDB int    `json:"tmdb"`
					} `json:"ids"`
				} `json:"show"`
			} `json:"episodes"`
		} `json:"not_found"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return out
	}
	for _, ep := range parsed.NotFound.Episodes {
		out[mdblistNotFoundKey(ep.Show.IDs.IMDB, ep.Show.IDs.TMDB, ep.Season, ep.Number)] = true
	}
	return out
}

func mdblistNotFoundKey(imdb string, tmdb, season, number int) string {
	return fmt.Sprintf("%s|%d|%d:%d", imdb, tmdb, season, number)
}
