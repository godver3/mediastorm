package scheduler

import (
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/plex"
)

// syncPlexToLocal imports items from Plex watchlist to local watchlist
func (s *Service) syncPlexToLocal(authToken, profileID, syncSource, deleteBehavior string, dryRun bool) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}

	// Fetch watchlist from Plex
	items, err := s.plexClient.GetWatchlist(authToken)
	if err != nil {
		return result, fmt.Errorf("fetch watchlist: %w", err)
	}

	// Build a set of Plex item keys for deletion checking
	plexItemKeys := make(map[string]bool)

	// Get external IDs for items (no progress callback)
	var externalIDs []map[string]string
	if len(items) > 0 {
		externalIDs = s.plexClient.GetWatchlistDetailsWithProgress(authToken, items, nil)
	}

	// Get existing local items to check what's new
	existingItems, _ := s.watchlistService.List(profileID)
	existingKeys := make(map[string]bool)
	for _, item := range existingItems {
		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, item.ID, item.ExternalIDs) {
			existingKeys[key] = true
		}
	}

	// Import to watchlist service
	imported := 0

	for i, item := range items {
		extIDs := map[string]string{}
		if i < len(externalIDs) && externalIDs[i] != nil {
			extIDs = externalIDs[i]
		}
		// Add plex ID to external IDs
		extIDs["plex"] = item.RatingKey

		mediaType := plex.NormalizeMediaType(item.Type)
		input := s.enrichSyncedWatchlistIdentity("Plex", models.WatchlistUpsert{
			ID:          item.RatingKey,
			MediaType:   mediaType,
			Name:        item.Title,
			Year:        item.Year,
			PosterURL:   plex.GetPosterURL(item.Thumb, authToken),
			BackdropURL: plex.GetPosterURL(item.Art, authToken),
			ExternalIDs: extIDs,
			SyncSource:  syncSource,
			SyncedAt:    &now,
		})
		for _, key := range schedulerWatchlistMatchKeys(mediaType, input.ID, input.ExternalIDs) {
			plexItemKeys[key] = true
		}
		isNew := !schedulerWatchlistHasAnyKey(existingKeys, mediaType, input.ID, input.ExternalIDs)
		if isNew && dryRun && s.watchlistService.RemovedSince(profileID, mediaType, input.ID, input.ExternalIDs, time.Time{}) {
			isNew = false // the import skips items the user removed locally
		}

		if dryRun {
			if isNew {
				log.Printf("[scheduler] DRY RUN: Would import from Plex: %s (%s)", item.Title, mediaType)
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
			logWatchlistImportError("Plex", item.Title, err)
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
				if schedulerWatchlistHasAnyKey(plexItemKeys, localItem.MediaType, localItem.ID, localItem.ExternalIDs) {
					continue // Item still in Plex, keep it
				}

				// For "delete" mode: only remove items that were synced by this task
				if deleteBehavior == "delete" {
					if localItem.SyncSource != syncSource {
						continue // Not synced by this task, preserve it
					}
				}
				// For "mirror" mode: remove all items not in Plex (regardless of source)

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
					log.Printf("[scheduler] Removed watchlist item no longer in Plex: %s", localItem.Name)
				}
			}
		}

		if removed > 0 {
			log.Printf("[scheduler] Removed %d items no longer in Plex watchlist", removed)
		}
	}

	result.Count = imported
	return result, nil
}

// syncLocalToPlex exports items from local watchlist to Plex watchlist.
// "mirror" removes every Plex item missing locally; "delete" removes only the
// items the user removed locally after since.
func (s *Service) syncLocalToPlex(authToken, profileID, syncSource, deleteBehavior string, since *time.Time, dryRun bool) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}

	// Get local watchlist items
	localItems, err := s.watchlistService.List(profileID)
	if err != nil {
		return result, fmt.Errorf("list local items: %w", err)
	}

	// Get current Plex watchlist to check what's already there
	plexItems, err := s.plexClient.GetWatchlist(authToken)
	if err != nil {
		return result, fmt.Errorf("fetch plex watchlist: %w", err)
	}

	// Build set of Plex ratingKeys for quick lookup
	plexRatingKeys := make(map[string]bool)
	for _, item := range plexItems {
		plexRatingKeys[item.RatingKey] = true
	}

	// Build set of local item Plex IDs for deletion checking
	localPlexIDs := make(map[string]bool)

	exported := 0

	for _, localItem := range localItems {
		// Get Plex ratingKey from external IDs, resolving via discover search when
		// the item was added locally from a non-Plex source.
		plexID := ""
		if localItem.ExternalIDs != nil {
			plexID = localItem.ExternalIDs["plex"]
		}
		if plexID == "" && localItem.ExternalIDs != nil {
			resolvedID, err := s.plexClient.ResolveRatingKey(authToken, localItem.Name, localItem.MediaType, localItem.Year, localItem.ExternalIDs)
			if err != nil {
				log.Printf("[scheduler] Failed to resolve Plex ID for %s: %v", localItem.Name, err)
			} else if resolvedID != "" {
				plexID = resolvedID
			}
		}

		if plexID == "" {
			log.Printf("[scheduler] Skipping item %s: no Plex ID available", localItem.Name)
			continue
		}

		localPlexIDs[plexID] = true

		// Check if already in Plex
		if plexRatingKeys[plexID] {
			continue // Already in Plex
		}

		if dryRun {
			log.Printf("[scheduler] DRY RUN: Would add to Plex: %s", localItem.Name)
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      localItem.Name,
				MediaType: localItem.MediaType,
				ID:        localItem.ID,
			})
			exported++
			continue
		}

		// Add to Plex watchlist
		if err := s.plexClient.AddToWatchlist(authToken, plexID); err != nil {
			log.Printf("[scheduler] Failed to add %s to Plex watchlist: %v", localItem.Name, err)
			continue
		}

		log.Printf("[scheduler] Added to Plex watchlist: %s", localItem.Name)
		exported++
	}

	// Handle deletions from Plex for delete/mirror modes
	plexRemovalFailed := false
	if deleteBehavior != "additive" {
		// "delete" matches local removals by provider ID, which needs the Plex
		// items' external IDs.
		var plexExternalIDs []map[string]string
		if deleteBehavior == "delete" && since != nil && len(plexItems) > 0 {
			plexExternalIDs = s.plexClient.GetWatchlistDetailsWithProgress(authToken, plexItems, nil)
		}

		removed := 0
		for i, plexItem := range plexItems {
			// Check if item exists in local watchlist
			if localPlexIDs[plexItem.RatingKey] {
				continue // Item in local, keep in Plex
			}

			// For "delete" mode: only remove items the user removed locally since
			// the last run, leaving items that were only ever on Plex.
			if deleteBehavior == "delete" {
				if since == nil {
					continue
				}
				extIDs := map[string]string{}
				if i < len(plexExternalIDs) && plexExternalIDs[i] != nil {
					extIDs = plexExternalIDs[i]
				}
				extIDs["plex"] = plexItem.RatingKey
				if !s.watchlistService.RemovedSince(profileID, plex.NormalizeMediaType(plexItem.Type), plexItem.RatingKey, extIDs, *since) {
					continue
				}
			}

			if dryRun {
				log.Printf("[scheduler] DRY RUN: Would remove from Plex: %s", plexItem.Title)
				result.ToRemove = append(result.ToRemove, config.DryRunItem{
					Name:      plexItem.Title,
					MediaType: plex.NormalizeMediaType(plexItem.Type),
					ID:        plexItem.RatingKey,
				})
				removed++
				continue
			}

			if err := s.plexClient.RemoveFromWatchlist(authToken, plexItem.RatingKey); err != nil {
				log.Printf("[scheduler] Failed to remove %s from Plex watchlist: %v", plexItem.Title, err)
				plexRemovalFailed = true
				continue
			}

			log.Printf("[scheduler] Removed from Plex watchlist: %s", plexItem.Title)
			removed++
		}

		if removed > 0 {
			log.Printf("[scheduler] Removed %d items from Plex watchlist", removed)
		}
	}

	// A failed Plex removal keeps the previous cursor so the next run retries it.
	if !plexRemovalFailed {
		result.Config = map[string]string{watchlistSyncCursorKey: now.Format(time.RFC3339Nano)}
	}

	result.Count = exported
	return result, nil
}

// watchlistSyncCursorKey stores when the last successful watchlist sync that
// exports to a remote list started. Local removals newer than it are pushed to
// the remote list.
const watchlistSyncCursorKey = "bidirectionalDeletionCursor"

// watchlistSyncSince returns the point after which local watchlist removals
// have not yet been propagated to the remote list, or nil before the first run.
func watchlistSyncSince(task config.ScheduledTask) *time.Time {
	if raw := strings.TrimSpace(task.Config[watchlistSyncCursorKey]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return &parsed
		}
	}
	return task.LastRunAt
}
