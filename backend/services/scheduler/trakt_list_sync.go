package scheduler

import (
	"errors"
	"fmt"
	"log"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/plex"
	"novastream/services/trakt"
)

// syncBidirectional syncs items in both directions between Plex and local.
//
// With delete/mirror behavior, removals propagate too:
//   - a local item this task has already synced (SyncSource == syncSource)
//     that is missing from Plex was removed there, so it is removed locally;
//   - a Plex item the user removed locally after since (a watchlist tombstone)
//     is removed from Plex.
//
// since is nil before the first run, when only additions are synced.
func (s *Service) syncBidirectional(authToken, profileID, syncSource, deleteBehavior, conflictResolution string, since *time.Time, dryRun bool) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}
	propagateDeletes := deleteBehavior != "additive"

	// Get both watchlists
	plexItems, err := s.plexClient.GetWatchlist(authToken)
	if err != nil {
		return result, fmt.Errorf("fetch plex watchlist: %w", err)
	}

	localItems, err := s.watchlistService.List(profileID)
	if err != nil {
		return result, fmt.Errorf("list local items: %w", err)
	}

	// Get external IDs for Plex items
	var externalIDs []map[string]string
	if len(plexItems) > 0 {
		externalIDs = s.plexClient.GetWatchlistDetailsWithProgress(authToken, plexItems, nil)
	}

	// Build maps for quick lookup
	// plexByKey: mediaType:id -> plex item
	plexKeys := make(map[string]bool)
	resolvedPlexInputs := make([]models.WatchlistUpsert, len(plexItems))

	for i, item := range plexItems {
		extIDs := map[string]string{}
		if i < len(externalIDs) && externalIDs[i] != nil {
			extIDs = externalIDs[i]
		}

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
		resolvedPlexInputs[i] = input
		for _, key := range schedulerWatchlistMatchKeys(mediaType, input.ID, input.ExternalIDs) {
			plexKeys[key] = true
		}
	}

	localKeys := make(map[string]bool)
	for _, item := range localItems {
		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, item.ID, item.ExternalIDs) {
			localKeys[key] = true
		}
	}

	synced := 0
	removedFromPlex := 0
	removedFromLocal := 0
	plexRemovalFailed := false

	// Step 1: Sync Plex → Local (items in Plex not in local), or push local
	// removals to Plex.
	for i, plexItem := range plexItems {
		input := resolvedPlexInputs[i]
		mediaType := input.MediaType

		if schedulerWatchlistHasAnyKey(localKeys, mediaType, input.ID, input.ExternalIDs) {
			// Re-upsert matched source metadata so newly resolved provider IDs can
			// merge legacy source-only duplicates and remain available next run.
			if !dryRun {
				if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
					logWatchlistImportError("Plex", plexItem.Title, err)
				}
			}
			continue
		}

		if propagateDeletes && since != nil && s.watchlistService.RemovedSince(profileID, mediaType, input.ID, input.ExternalIDs, *since) {
			if dryRun {
				log.Printf("[scheduler] DRY RUN: Would remove from Plex (removed locally): %s", plexItem.Title)
				result.ToRemove = append(result.ToRemove, config.DryRunItem{
					Name:      plexItem.Title + " (from Plex)",
					MediaType: mediaType,
					ID:        plexItem.RatingKey,
				})
				removedFromPlex++
				continue
			}
			if err := s.plexClient.RemoveFromWatchlist(authToken, plexItem.RatingKey); err != nil {
				log.Printf("[scheduler] Failed to remove %s from Plex watchlist: %v", plexItem.Title, err)
				plexRemovalFailed = true
				continue
			}
			log.Printf("[scheduler] Removed from Plex watchlist (removed locally): %s", plexItem.Title)
			removedFromPlex++
			continue
		}

		if dryRun {
			if s.watchlistService.RemovedSince(profileID, mediaType, input.ID, input.ExternalIDs, time.Time{}) {
				continue // the import skips items the user removed locally
			}
			log.Printf("[scheduler] DRY RUN: Would import from Plex: %s (%s)", plexItem.Title, mediaType)
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      plexItem.Title + " (from Plex)",
				MediaType: mediaType,
				ID:        input.ID,
			})
			synced++
			continue
		}

		if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
			logWatchlistImportError("Plex", plexItem.Title, err)
			continue
		}

		log.Printf("[scheduler] Imported from Plex: %s", plexItem.Title)
		synced++
	}

	// Step 2: Sync Local → Plex (items in local not in Plex), or apply Plex
	// removals locally.
	for _, localItem := range localItems {
		if schedulerWatchlistHasAnyKey(plexKeys, localItem.MediaType, localItem.ID, localItem.ExternalIDs) {
			continue // Already in Plex
		}

		// Items this task already synced were in Plex at an earlier run, so their
		// absence now means they were removed from Plex.
		if propagateDeletes && localItem.SyncSource == syncSource {
			if dryRun {
				log.Printf("[scheduler] DRY RUN: Would remove from local (removed from Plex): %s", localItem.Name)
				result.ToRemove = append(result.ToRemove, config.DryRunItem{
					Name:      localItem.Name,
					MediaType: localItem.MediaType,
					ID:        localItem.ID,
				})
				removedFromLocal++
				continue
			}
			if ok, err := s.watchlistService.RemoveSynced(profileID, localItem.MediaType, localItem.ID); err != nil {
				log.Printf("[scheduler] Failed to remove watchlist item %s: %v", localItem.Name, err)
			} else if ok {
				log.Printf("[scheduler] Removed watchlist item no longer in Plex: %s", localItem.Name)
				removedFromLocal++
			}
			continue
		}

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
			log.Printf("[scheduler] Skipping export of %s: no Plex ID available", localItem.Name)
			continue
		}

		if dryRun {
			log.Printf("[scheduler] DRY RUN: Would export to Plex: %s", localItem.Name)
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      localItem.Name + " (to Plex)",
				MediaType: localItem.MediaType,
				ID:        localItem.ID,
			})
			synced++
			continue
		}

		// Add to Plex watchlist
		if err := s.plexClient.AddToWatchlist(authToken, plexID); err != nil {
			log.Printf("[scheduler] Failed to add %s to Plex: %v", localItem.Name, err)
			continue
		}

		// Mark the item as synced so a later removal from Plex is recognised even
		// if it happens before the next run sees it there.
		if _, err := s.watchlistService.AddOrUpdate(profileID, models.WatchlistUpsert{
			ID:          localItem.ID,
			MediaType:   localItem.MediaType,
			ExternalIDs: map[string]string{"plex": plexID},
			SyncSource:  syncSource,
			SyncedAt:    &now,
		}); err != nil {
			log.Printf("[scheduler] Failed to mark %s as synced to Plex: %v", localItem.Name, err)
		}

		log.Printf("[scheduler] Exported to Plex: %s", localItem.Name)
		synced++
	}

	if removedFromPlex > 0 || removedFromLocal > 0 {
		log.Printf("[scheduler] Bidirectional Plex sync removed %d items from Plex and %d items locally", removedFromPlex, removedFromLocal)
	}

	// A failed Plex removal keeps the previous cursor so the next run retries it.
	if !plexRemovalFailed {
		result.Config = map[string]string{watchlistSyncCursorKey: now.Format(time.RFC3339Nano)}
	}

	result.Count = synced
	return result, nil
}

// executeTraktListSync syncs a Trakt list to/from a profile
func (s *Service) executeTraktListSync(task config.ScheduledTask) (SyncResult, error) {
	traktAccountID := task.Config["traktAccountId"]
	profileID, err := s.resolveTaskProfileID(task)
	listType := task.Config["listType"] // watchlist, collection, favorites, custom

	if traktAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing traktAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	if listType == "" {
		listType = "watchlist"
	}

	// Read sync options with defaults
	syncDirection := task.Config["syncDirection"]
	if syncDirection == "" {
		syncDirection = "source_to_target"
	}
	deleteBehavior := task.Config["deleteBehavior"]
	if deleteBehavior == "" {
		deleteBehavior = "additive"
	}
	conflictResolution := task.Config["conflictResolution"]
	if conflictResolution == "" {
		conflictResolution = "source_wins"
	}

	// Only the Trakt watchlist can be written to; exporting any other list type
	// would read and write the watchlist instead.
	if syncDirection != "source_to_target" && listType != "watchlist" {
		return SyncResult{}, fmt.Errorf("Trakt %s lists can only be imported; set the sync direction to Trakt → mediastorm", listType)
	}

	dryRun := task.Config["dryRun"] == "true"

	if dryRun {
		log.Printf("[scheduler] DRY RUN mode enabled - no changes will be made")
	}

	// Load settings to get Trakt account
	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}

	traktAccount := settings.Trakt.GetAccountByID(traktAccountID)
	if traktAccount == nil {
		return SyncResult{}, errors.New("trakt account not found")
	}

	if traktAccount.AccessToken == "" {
		return SyncResult{}, errors.New("trakt account not authenticated")
	}

	// Ensure valid token (handles refresh with proper locking)
	accessToken, err := s.traktClient.EnsureValidToken(traktAccount, s.configManager)
	if err != nil {
		return SyncResult{}, fmt.Errorf("ensure valid trakt token: %w", err)
	}
	traktAccount.AccessToken = accessToken

	// Per-account credentials are bound via s.traktFor(traktAccount) in the
	// sync helpers; the shared client's credentials are never mutated.

	// Build sync source identifier for tracking
	syncSource := fmt.Sprintf("trakt:%s:%s:%s", traktAccountID, listType, task.ID)

	switch syncDirection {
	case "source_to_target":
		return s.syncTraktToLocal(traktAccount, profileID, listType, task.Config["customListId"], syncSource, deleteBehavior, dryRun)
	case "target_to_source":
		return s.syncLocalToTrakt(traktAccount, profileID, syncSource, deleteBehavior, watchlistSyncSince(task), dryRun)
	case "bidirectional":
		tracker, err := s.newWatchlistRemovalTracker(task.ID, "trakt", traktAccountID, profileID)
		if err != nil {
			return SyncResult{}, err
		}
		return s.syncTraktBidirectional(traktAccount, profileID, listType, task.Config["customListId"], syncSource, deleteBehavior, conflictResolution, watchlistSyncSince(task), dryRun, tracker)
	default:
		return SyncResult{}, fmt.Errorf("unknown sync direction: %s", syncDirection)
	}
}

// traktFor returns a Trakt client bound to the account's app credentials. The
// shared client is used by handlers and background jobs concurrently, so its
// credentials must never be mutated in place.
func (s *Service) traktFor(account *config.TraktAccount) *trakt.Client {
	return s.traktClient.ForAccount(account)
}

// TraktListItem is a unified representation of items from different Trakt list types
type TraktListItem struct {
	Title     string
	Year      int
	MediaType string // "movie" or "series"
	IDs       map[string]string
}
