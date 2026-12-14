package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/backup"
	"novastream/services/trakt"
)

// syncTraktBidirectional syncs items in both directions between Trakt and
// local. Only the watchlist can be written to, so other list types are
// rejected before this runs.
//
// With delete/mirror behavior, removals propagate too, as in the Plex sync:
//   - a local item this task has already synced that is missing from Trakt
//     was removed there, so it is removed locally;
//   - a Trakt item the user removed locally after since is removed from Trakt.
//
// tracker (nil without a snapshot store) decides which local items were removed
// on Trakt; without it the SyncSource marker is used.
func (s *Service) syncTraktBidirectional(traktAccount *config.TraktAccount, profileID, listType, customListID, syncSource, deleteBehavior, conflictResolution string, since *time.Time, dryRun bool, tracker *watchlistRemovalTracker) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}
	propagateDeletes := deleteBehavior != "additive"

	// Get both lists
	traktItems, err := s.getTraktListItems(s.traktFor(traktAccount), traktAccount.AccessToken, listType, customListID)
	if err != nil {
		return result, err
	}

	localItems, err := s.watchlistService.List(profileID)
	if err != nil {
		return result, fmt.Errorf("list local items: %w", err)
	}

	// Build maps for quick lookup
	traktKeys := make(map[string]bool)
	resolvedTraktInputs := make([]models.WatchlistUpsert, len(traktItems))
	for i, item := range traktItems {
		input := s.enrichSyncedWatchlistIdentity("Trakt", models.WatchlistUpsert{
			ID:          preferredWatchlistSourceID(item.IDs),
			MediaType:   item.MediaType,
			Name:        item.Title,
			Year:        item.Year,
			ExternalIDs: item.IDs,
			SyncSource:  syncSource,
			SyncedAt:    &now,
		})
		resolvedTraktInputs[i] = input
		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, input.ID, input.ExternalIDs) {
			traktKeys[key] = true
		}
	}

	tracker.setRemote(traktKeys)

	localKeys := make(map[string]bool)
	for _, item := range localItems {
		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, item.ID, item.ExternalIDs) {
			localKeys[key] = true
		}
	}

	synced := 0
	var moviesToRemove []trakt.SyncMovie
	var showsToRemove []trakt.SyncShow

	// Step 1: Sync Trakt → Local (items in Trakt not in local), or collect
	// local removals to push to Trakt.
	for i, traktItem := range traktItems {
		input := resolvedTraktInputs[i]
		if schedulerWatchlistHasAnyKey(localKeys, traktItem.MediaType, input.ID, input.ExternalIDs) {
			if !dryRun {
				if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
					logWatchlistImportError("Trakt", traktItem.Title, err)
				}
			}
			continue
		}

		if propagateDeletes && since != nil && s.watchlistService.RemovedSince(profileID, traktItem.MediaType, input.ID, input.ExternalIDs, *since) {
			ids, ok := traktSyncIDsFor(input.ID, traktItem.IDs)
			if !ok {
				log.Printf("[scheduler] Cannot remove %s from Trakt: no TMDB/IMDb ID", traktItem.Title)
				continue
			}
			if dryRun {
				log.Printf("[scheduler] DRY RUN: Would remove from Trakt (removed locally): %s", traktItem.Title)
				result.ToRemove = append(result.ToRemove, config.DryRunItem{
					Name:      traktItem.Title + " (from Trakt)",
					MediaType: traktItem.MediaType,
					ID:        input.ID,
				})
				continue
			}
			if traktItem.MediaType == "movie" {
				moviesToRemove = append(moviesToRemove, trakt.SyncMovie{IDs: ids})
			} else {
				showsToRemove = append(showsToRemove, trakt.SyncShow{IDs: ids})
			}
			log.Printf("[scheduler] Will remove from Trakt watchlist (removed locally): %s", traktItem.Title)
			continue
		}

		if dryRun {
			if s.watchlistService.RemovedSince(profileID, traktItem.MediaType, input.ID, input.ExternalIDs, time.Time{}) {
				continue // the import skips items the user removed locally
			}
			log.Printf("[scheduler] DRY RUN: Would import from Trakt: %s (%s)", traktItem.Title, traktItem.MediaType)
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      traktItem.Title + " (from Trakt)",
				MediaType: traktItem.MediaType,
				ID:        input.ID,
			})
			synced++
			continue
		}

		if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
			logWatchlistImportError("Trakt", traktItem.Title, err)
			continue
		}

		log.Printf("[scheduler] Imported from Trakt: %s", traktItem.Title)
		synced++
	}

	// Step 2: Sync Local → Trakt (items in local not in Trakt), or apply Trakt
	// removals locally.
	var moviesToAdd []trakt.SyncMovie
	var showsToAdd []trakt.SyncShow
	var exportedItems []models.WatchlistItem
	removedFromLocal := 0

	for _, localItem := range localItems {
		if schedulerWatchlistHasAnyKey(traktKeys, localItem.MediaType, localItem.ID, localItem.ExternalIDs) {
			continue // Already in Trakt
		}

		// An item that was on Trakt at an earlier run and is gone now was
		// removed from Trakt.
		removedOnTrakt := localItem.SyncSource == syncSource
		if tracker != nil {
			removedOnTrakt = tracker.removedRemotely(localItem)
		}
		if propagateDeletes && removedOnTrakt {
			if dryRun {
				log.Printf("[scheduler] DRY RUN: Would remove from local (removed from Trakt): %s", localItem.Name)
				result.ToRemove = append(result.ToRemove, config.DryRunItem{
					Name:      localItem.Name,
					MediaType: localItem.MediaType,
					ID:        localItem.ID,
				})
				continue
			}
			remove := s.watchlistService.RemoveSynced
			if tracker != nil {
				// Record it like a user removal so the other watchlist syncs
				// (Simkl, …) remove it too instead of importing it back.
				remove = s.watchlistService.Remove
			}
			if ok, err := remove(profileID, localItem.MediaType, localItem.ID); err != nil {
				log.Printf("[scheduler] Failed to remove watchlist item %s: %v", localItem.Name, err)
			} else if ok {
				log.Printf("[scheduler] Removed watchlist item no longer in Trakt: %s", localItem.Name)
				removedFromLocal++
			}
			continue
		}

		ids, ok := traktSyncIDsFor(localItem.ID, localItem.ExternalIDs)
		if !ok {
			log.Printf("[scheduler] Skipping export of %s: no valid IDs for Trakt", localItem.Name)
			continue
		}

		if dryRun {
			log.Printf("[scheduler] DRY RUN: Would export to Trakt: %s", localItem.Name)
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      localItem.Name + " (to Trakt)",
				MediaType: localItem.MediaType,
				ID:        localItem.ID,
			})
			synced++
			continue
		}

		if localItem.MediaType == "movie" {
			moviesToAdd = append(moviesToAdd, trakt.SyncMovie{IDs: ids})
		} else if localItem.MediaType == "series" {
			showsToAdd = append(showsToAdd, trakt.SyncShow{IDs: ids})
		} else {
			continue
		}
		exportedItems = append(exportedItems, localItem)

		log.Printf("[scheduler] Will export to Trakt: %s", localItem.Name)
		synced++
	}

	if !dryRun && (len(moviesToAdd) > 0 || len(showsToAdd) > 0) {
		err := s.traktFor(traktAccount).AddToWatchlist(traktAccount.AccessToken, moviesToAdd, showsToAdd)
		s.traktClient.InvalidateListCache(traktAccount.ID)
		if err != nil {
			log.Printf("[scheduler] Failed to add items to Trakt watchlist: %v", err)
		} else {
			log.Printf("[scheduler] Exported %d movies and %d shows to Trakt watchlist", len(moviesToAdd), len(showsToAdd))
			// Mark the items as synced so a later removal from Trakt is
			// recognised even if it happens before the next run sees them there.
			for _, item := range exportedItems {
				if _, err := s.watchlistService.AddOrUpdate(profileID, models.WatchlistUpsert{
					ID:         item.ID,
					MediaType:  item.MediaType,
					SyncSource: syncSource,
					SyncedAt:   &now,
				}); err != nil {
					log.Printf("[scheduler] Failed to mark %s as synced to Trakt: %v", item.Name, err)
				}
			}
		}
	}

	traktRemovalFailed := false
	if !dryRun && (len(moviesToRemove) > 0 || len(showsToRemove) > 0) {
		err := s.traktFor(traktAccount).RemoveFromWatchlist(traktAccount.AccessToken, moviesToRemove, showsToRemove)
		s.traktClient.InvalidateListCache(traktAccount.ID)
		if err != nil {
			log.Printf("[scheduler] Failed to remove items from Trakt watchlist: %v", err)
			traktRemovalFailed = true
		} else {
			log.Printf("[scheduler] Removed %d items from Trakt watchlist (removed locally)", len(moviesToRemove)+len(showsToRemove))
		}
	}
	if removedFromLocal > 0 {
		log.Printf("[scheduler] Removed %d local items no longer in Trakt watchlist", removedFromLocal)
	}

	if !dryRun {
		if err := s.saveWatchlistRemovalSnapshot(tracker); err != nil {
			log.Printf("[scheduler] %v", err)
		}
	}
	// A failed Trakt removal keeps the previous cursor so the next run retries it.
	if !traktRemovalFailed {
		result.Config = map[string]string{watchlistSyncCursorKey: now.Format(time.RFC3339Nano)}
	}

	result.Count = synced
	return result, nil
}

// executeEPGRefresh refreshes the EPG data from all configured sources.
func (s *Service) executeEPGRefresh(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	epgSvc := s.epgService
	s.mu.RUnlock()

	if epgSvc == nil {
		return SyncResult{}, errors.New("EPG service not configured")
	}

	// Create a context with timeout for the refresh
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if err := epgSvc.Refresh(ctx); err != nil {
		return SyncResult{}, fmt.Errorf("EPG refresh failed: %w", err)
	}

	// Get the status to report the counts
	status := epgSvc.GetStatus()

	return SyncResult{
		Count: status.ProgramCount,
	}, nil
}

// executePlaylistRefresh clears the cached Live TV playlist and warms it again.
func (s *Service) executePlaylistRefresh(task config.ScheduledTask) (SyncResult, error) {
	cacheDir := "cache/live"

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		if os.IsNotExist(err) {
			// Cache directory doesn't exist, nothing to clear
			log.Printf("[scheduler] playlist cache directory doesn't exist, nothing to clear")
			return SyncResult{Count: 0}, nil
		}
		return SyncResult{}, fmt.Errorf("failed to read cache directory: %w", err)
	}

	cleared := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		// Only remove .m3u and .meta files
		if strings.HasSuffix(name, ".m3u") || strings.HasSuffix(name, ".meta") {
			path := cacheDir + "/" + name
			if err := os.Remove(path); err != nil {
				log.Printf("[scheduler] failed to remove cache file %s: %v", name, err)
			} else {
				cleared++
			}
		}
	}

	log.Printf("[scheduler] cleared %d cached playlist files", cleared)

	s.mu.RLock()
	warmer := s.livePlaylistWarmer
	s.mu.RUnlock()
	if warmer == nil {
		return SyncResult{Count: cleared, Message: "Cleared playlist cache; no warmer configured"}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	channelCount, err := warmer.WarmPlaylistCache(ctx)
	if err != nil {
		return SyncResult{Count: cleared}, fmt.Errorf("playlist cache cleared but warm failed: %w", err)
	}

	return SyncResult{
		Count:   channelCount,
		Message: fmt.Sprintf("Cleared %d cache files and warmed %d channels", cleared, channelCount),
	}, nil
}

// executeBackup creates a system backup and runs cleanup based on retention settings.
func (s *Service) executeBackup(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	backupSvc := s.backupService
	s.mu.RUnlock()

	if backupSvc == nil {
		return SyncResult{}, errors.New("backup service not configured")
	}

	// Update global retention settings from task config if present
	if task.Config != nil {
		retDaysStr := task.Config["retentionDays"]
		retCountStr := task.Config["retentionCount"]
		if retDaysStr != "" || retCountStr != "" {
			days, _ := strconv.Atoi(retDaysStr)
			count, _ := strconv.Atoi(retCountStr)
			if days > 0 || count > 0 {
				_ = s.configManager.Update(func(settings *config.Settings) error {
					settings.BackupRetention.RetentionDays = days
					settings.BackupRetention.RetentionCount = count
					return nil
				})
			}
		}
	}

	// Create backup
	info, err := backupSvc.CreateBackup(backup.BackupTypeScheduled)
	if err != nil {
		return SyncResult{}, fmt.Errorf("create backup: %w", err)
	}

	// Run cleanup based on retention settings
	cleaned, cleanErr := backupSvc.CleanupOldBackups()
	if cleanErr != nil {
		log.Printf("[scheduler] Warning: backup cleanup failed: %v", cleanErr)
	}

	msg := fmt.Sprintf("Backup created: %s", info.Filename)
	if cleaned > 0 {
		msg += fmt.Sprintf(", cleaned %d old backups", cleaned)
	}

	log.Printf("[scheduler] %s", msg)
	return SyncResult{Count: 1, Message: msg}, nil
}
