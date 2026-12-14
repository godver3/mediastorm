package scheduler

import (
	"errors"
	"fmt"
	"log"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/trakt"
)

// getTraktListItems fetches items from the specified Trakt list type
func (s *Service) getTraktListItems(client *trakt.Client, accessToken string, listType string, customListID string) ([]TraktListItem, error) {
	var items []TraktListItem

	switch listType {
	case "watchlist":
		watchlistItems, err := client.GetAllWatchlist(accessToken)
		if err != nil {
			return nil, fmt.Errorf("get trakt watchlist: %w", err)
		}
		for _, item := range watchlistItems {
			if item.Movie != nil {
				items = append(items, TraktListItem{
					Title:     item.Movie.Title,
					Year:      item.Movie.Year,
					MediaType: "movie",
					IDs:       trakt.IDsToMap(item.Movie.IDs),
				})
			} else if item.Show != nil {
				items = append(items, TraktListItem{
					Title:     item.Show.Title,
					Year:      item.Show.Year,
					MediaType: "series",
					IDs:       trakt.IDsToMap(item.Show.IDs),
				})
			}
		}

	case "collection":
		collectionItems, err := client.GetAllCollection(accessToken)
		if err != nil {
			return nil, fmt.Errorf("get trakt collection: %w", err)
		}
		for _, item := range collectionItems {
			if item.Movie != nil {
				items = append(items, TraktListItem{
					Title:     item.Movie.Title,
					Year:      item.Movie.Year,
					MediaType: "movie",
					IDs:       trakt.IDsToMap(item.Movie.IDs),
				})
			} else if item.Show != nil {
				items = append(items, TraktListItem{
					Title:     item.Show.Title,
					Year:      item.Show.Year,
					MediaType: "series",
					IDs:       trakt.IDsToMap(item.Show.IDs),
				})
			}
		}

	case "favorites":
		favoriteItems, err := client.GetAllFavorites(accessToken)
		if err != nil {
			return nil, fmt.Errorf("get trakt favorites: %w", err)
		}
		for _, item := range favoriteItems {
			if item.Movie != nil {
				items = append(items, TraktListItem{
					Title:     item.Movie.Title,
					Year:      item.Movie.Year,
					MediaType: "movie",
					IDs:       trakt.IDsToMap(item.Movie.IDs),
				})
			} else if item.Show != nil {
				items = append(items, TraktListItem{
					Title:     item.Show.Title,
					Year:      item.Show.Year,
					MediaType: "series",
					IDs:       trakt.IDsToMap(item.Show.IDs),
				})
			}
		}

	case "custom":
		if customListID == "" {
			return nil, errors.New("custom list ID is required for custom list sync")
		}
		listItems, err := client.GetAllListItems(accessToken, customListID)
		if err != nil {
			return nil, fmt.Errorf("get trakt custom list: %w", err)
		}
		for _, item := range listItems {
			if item.Movie != nil {
				items = append(items, TraktListItem{
					Title:     item.Movie.Title,
					Year:      item.Movie.Year,
					MediaType: "movie",
					IDs:       trakt.IDsToMap(item.Movie.IDs),
				})
			} else if item.Show != nil {
				items = append(items, TraktListItem{
					Title:     item.Show.Title,
					Year:      item.Show.Year,
					MediaType: "series",
					IDs:       trakt.IDsToMap(item.Show.IDs),
				})
			}
		}

	default:
		return nil, fmt.Errorf("unknown list type: %s", listType)
	}

	return items, nil
}

// syncTraktToLocal imports items from a Trakt list to local watchlist
func (s *Service) syncTraktToLocal(traktAccount *config.TraktAccount, profileID, listType, customListID, syncSource, deleteBehavior string, dryRun bool) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}

	// Fetch items from Trakt list
	items, err := s.getTraktListItems(s.traktFor(traktAccount), traktAccount.AccessToken, listType, customListID)
	if err != nil {
		return result, err
	}

	// Build a set of Trakt item keys for deletion checking
	traktItemKeys := make(map[string]bool)

	// Get existing local items to check what's new
	existingItems, _ := s.watchlistService.List(profileID)
	existingKeys := make(map[string]bool)
	for _, item := range existingItems {
		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, item.ID, item.ExternalIDs) {
			existingKeys[key] = true
		}
	}

	imported := 0

	for _, item := range items {
		input := s.enrichSyncedWatchlistIdentity("Trakt", models.WatchlistUpsert{
			ID:          preferredWatchlistSourceID(item.IDs),
			MediaType:   item.MediaType,
			Name:        item.Title,
			Year:        item.Year,
			ExternalIDs: item.IDs,
			SyncSource:  syncSource,
			SyncedAt:    &now,
		})

		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, input.ID, input.ExternalIDs) {
			traktItemKeys[key] = true
		}
		isNew := !schedulerWatchlistHasAnyKey(existingKeys, item.MediaType, input.ID, input.ExternalIDs)
		if isNew && dryRun && s.watchlistService.RemovedSince(profileID, item.MediaType, input.ID, input.ExternalIDs, time.Time{}) {
			isNew = false // the import skips items the user removed locally
		}

		if dryRun {
			if isNew {
				log.Printf("[scheduler] DRY RUN: Would import from Trakt %s: %s (%s)", listType, item.Title, item.MediaType)
				result.ToAdd = append(result.ToAdd, config.DryRunItem{
					Name:      item.Title,
					MediaType: item.MediaType,
					ID:        input.ID,
				})
			}
			imported++
			continue
		}

		if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
			logWatchlistImportError("Trakt", item.Title, err)
			continue
		}

		imported++
	}

	// Handle deletions for delete/mirror modes
	if deleteBehavior != "additive" {
		removed := 0
		localItems, err := s.watchlistService.List(profileID)
		if err != nil {
			log.Printf("[scheduler] Failed to list local items for deletion check: %v", err)
		} else {
			for _, localItem := range localItems {
				if schedulerWatchlistHasAnyKey(traktItemKeys, localItem.MediaType, localItem.ID, localItem.ExternalIDs) {
					continue // Item still in Trakt, keep it
				}

				// For "delete" mode: only remove items that were synced by this task
				if deleteBehavior == "delete" {
					if localItem.SyncSource != syncSource {
						continue // Not synced by this task, preserve it
					}
				}
				// For "mirror" mode: remove all items not in Trakt (regardless of source)

				if dryRun {
					log.Printf("[scheduler] DRY RUN: Would remove from local: %s", localItem.Name)
					result.ToRemove = append(result.ToRemove, config.DryRunItem{
						Name:      localItem.Name,
						MediaType: localItem.MediaType,
						ID:        localItem.ID,
					})
					removed++
					continue
				}

				// Remove from local watchlist
				if ok, err := s.watchlistService.RemoveSynced(profileID, localItem.MediaType, localItem.ID); err != nil {
					log.Printf("[scheduler] Failed to remove watchlist item %s: %v", localItem.Name, err)
				} else if ok {
					removed++
					log.Printf("[scheduler] Removed watchlist item no longer in Trakt %s: %s", listType, localItem.Name)
				}
			}
		}

		if removed > 0 {
			log.Printf("[scheduler] Removed %d items no longer in Trakt %s", removed, listType)
		}
	}

	result.Count = imported
	return result, nil
}
