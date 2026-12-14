package scheduler

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
)

// executeTraktHistorySync syncs watch history between Trakt and local
func (s *Service) executeTraktHistorySync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	historySvc := s.historyService
	s.mu.RUnlock()

	if historySvc == nil {
		return SyncResult{}, errors.New("history service not configured")
	}

	traktAccountID := task.Config["traktAccountId"]
	profileID, err := s.resolveTaskProfileID(task)

	if traktAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing traktAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	syncDirection := task.Config["syncDirection"]
	if syncDirection == "" {
		syncDirection = "trakt_to_local"
	}
	dryRun := task.Config["dryRun"] == "true"

	if dryRun {
		log.Printf("[scheduler] DRY RUN mode enabled for trakt history sync")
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

	switch syncDirection {
	case "trakt_to_local":
		result, err := s.syncTraktHistoryToLocal(task, traktAccount, profileID, dryRun)
		if err != nil {
			return result, err
		}
		if !dryRun {
			if _, err := s.syncPlaybackFromTrakt(traktAccount, profileID, nil); err != nil {
				log.Printf("[scheduler] Warning: sync playback from Trakt failed: %v", err)
			}
		}
		return result, nil
	case "local_to_trakt":
		result, err := s.syncLocalHistoryToTrakt(task, traktAccount, profileID, dryRun)
		if err != nil {
			return result, err
		}
		if !dryRun {
			if _, err := s.syncPlaybackToTrakt(traktAccount, profileID, nil); err != nil {
				log.Printf("[scheduler] Warning: sync playback to Trakt failed: %v", err)
			}
		}
		return result, nil
	case "bidirectional":
		return s.syncHistoryBidirectional(task, traktAccount, profileID, dryRun)
	default:
		return SyncResult{}, fmt.Errorf("unknown sync direction: %s", syncDirection)
	}
}

// syncTraktHistoryToLocal imports watch history from Trakt into local
func (s *Service) syncTraktHistoryToLocal(task config.ScheduledTask, traktAccount *config.TraktAccount, profileID string, dryRun bool) (SyncResult, error) {
	result := SyncResult{DryRun: dryRun}

	s.mu.RLock()
	historySvc := s.historyService
	s.mu.RUnlock()

	// Determine incremental cursor: lastRunAt - 5min safety buffer.
	// Periodically (every 6h) do a full sync to catch backdated watches.
	// Trakt's start_at filters by watched_at (event time), so manually-added
	// watches with a past watched_at are missed by incremental syncs.
	const fullSyncInterval = 6 * time.Hour
	var since time.Time
	isFullSync := false

	lastFull, ok := s.lastFullHistorySync(task, task.ID, lastFullHistoryImportConfigKey)

	if task.Config["fullSync"] == "true" {
		// A manual full sync includes all history, including watches older than a year.
		isFullSync = true
	} else if historySyncLastRun(task) == nil || !ok || time.Since(lastFull) >= fullSyncInterval {
		// Reconcile the entire library, including backdated and older watches.
		isFullSync = true
		log.Printf("[scheduler] Performing full Trakt history reconciliation (last full sync: %v)", lastFull)
	} else if historySyncLastRun(task) != nil {
		since = historySyncLastRun(task).Add(-5 * time.Minute)
	}

	log.Printf("[scheduler] Fetching Trakt watch history since=%v (fullSync=%v)", since, isFullSync)

	items, err := s.traktFor(traktAccount).GetWatchHistorySince(traktAccount.AccessToken, since)
	if err != nil {
		return result, fmt.Errorf("fetch trakt history: %w", err)
	}

	log.Printf("[scheduler] Fetched %d Trakt history items", len(items))

	// Deduplicate Trakt history items by mediaType:itemID, keeping only the most
	// recent watch per item. Trakt returns items in reverse chronological order
	// (newest first), so the first occurrence of each key is the most recent.
	watched := true
	seen := make(map[string]bool)
	var updates []models.WatchHistoryUpdate

	for _, item := range items {
		update := s.traktHistoryItemToUpdate(item, &watched)
		if update == nil {
			continue
		}

		key := strings.ToLower(update.MediaType) + ":" + strings.ToLower(update.ItemID)
		if seen[key] {
			continue
		}
		seen[key] = true

		if dryRun {
			name := ""
			if item.Movie != nil {
				name = item.Movie.Title
			} else if item.Show != nil && item.Episode != nil {
				name = fmt.Sprintf("%s S%02dE%02d", item.Show.Title, item.Episode.Season, item.Episode.Number)
			}
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      name,
				MediaType: update.MediaType,
				ID:        update.ItemID,
			})
			continue
		}

		updates = append(updates, *update)
	}

	log.Printf("[scheduler] %d unique items after dedup (from %d Trakt history entries)", len(seen), len(items))

	if dryRun {
		result.Count = len(result.ToAdd)
		return result, nil
	}

	if len(updates) > 0 {
		imported, err := historySvc.ImportWatchHistory(profileID, updates)
		if err != nil {
			return result, fmt.Errorf("import watch history: %w", err)
		}
		result.Count = imported
		log.Printf("[scheduler] Imported %d/%d unique items from Trakt history", imported, len(updates))
	}

	if isFullSync {
		s.markFullHistorySync(&result, task.ID, lastFullHistoryImportConfigKey)
		log.Printf("[scheduler] Full Trakt history reconciliation complete, next in %v", fullSyncInterval)
	}

	return result, nil
}
