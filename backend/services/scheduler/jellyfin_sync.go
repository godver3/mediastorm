package scheduler

import (
	"errors"
	"fmt"
	"log"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/jellyfin"
)

// executeJellyfinFavoritesSync syncs Jellyfin favorites to a local watchlist.
func (s *Service) executeJellyfinFavoritesSync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	jfClient := s.jellyfinClient
	s.mu.RUnlock()

	if jfClient == nil {
		return SyncResult{}, errors.New("jellyfin client not configured")
	}

	jellyfinAccountID := task.Config["jellyfinAccountId"]
	profileID, err := s.resolveTaskProfileID(task)

	if jellyfinAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing jellyfinAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	syncDirection := task.Config["syncDirection"]
	if syncDirection == "" {
		syncDirection = "source_to_target"
	}
	deleteBehavior := task.Config["deleteBehavior"]
	if deleteBehavior == "" {
		deleteBehavior = "additive"
	}
	dryRun := task.Config["dryRun"] == "true"

	if dryRun {
		log.Printf("[scheduler] DRY RUN mode enabled for Jellyfin favorites sync")
	}

	// Load settings to get Jellyfin account
	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}

	jfAccount := settings.Jellyfin.GetAccountByID(jellyfinAccountID)
	if jfAccount == nil {
		return SyncResult{}, errors.New("jellyfin account not found")
	}
	if jfAccount.Token == "" {
		return SyncResult{}, errors.New("jellyfin account not authenticated")
	}

	// Only source_to_target is supported for Jellyfin favorites
	if syncDirection != "source_to_target" {
		return SyncResult{}, fmt.Errorf("unsupported sync direction for Jellyfin favorites: %s (only source_to_target supported)", syncDirection)
	}

	// Fetch favorites from Jellyfin
	items, err := jfClient.GetFavorites(jfAccount.ServerURL, jfAccount.Token, jfAccount.UserID)
	if err != nil {
		return SyncResult{}, fmt.Errorf("fetch jellyfin favorites: %w", err)
	}

	log.Printf("[scheduler] Fetched %d Jellyfin favorites", len(items))

	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}
	syncSource := fmt.Sprintf("jellyfin:%s:%s", jellyfinAccountID, task.ID)

	// Build set of Jellyfin item keys for deletion checking
	jfItemKeys := make(map[string]bool)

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
		mediaType := jellyfin.NormalizeMediaType(item.Type)

		extIDs := schedulerNormalizeExternalIDs(item.ProviderIDs)
		if extIDs == nil {
			extIDs = make(map[string]string)
		}
		extIDs["jellyfin"] = item.ID

		input := s.enrichSyncedWatchlistIdentity("Jellyfin", models.WatchlistUpsert{
			ID:          item.ID,
			MediaType:   mediaType,
			Name:        item.Name,
			Year:        item.Year,
			ExternalIDs: extIDs,
			SyncSource:  syncSource,
			SyncedAt:    &now,
		})
		for _, key := range schedulerWatchlistMatchKeys(mediaType, input.ID, input.ExternalIDs) {
			jfItemKeys[key] = true
		}

		isNew := !schedulerWatchlistHasAnyKey(existingKeys, mediaType, input.ID, input.ExternalIDs)
		if isNew && dryRun && s.watchlistService.RemovedSince(profileID, mediaType, input.ID, input.ExternalIDs, time.Time{}) {
			isNew = false // the import skips items the user removed locally
		}

		if dryRun {
			if isNew {
				log.Printf("[scheduler] DRY RUN: Would import from Jellyfin: %s (%s)", item.Name, mediaType)
				result.ToAdd = append(result.ToAdd, config.DryRunItem{
					Name:      item.Name,
					MediaType: mediaType,
					ID:        input.ID,
				})
			}
			imported++
			continue
		}

		if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
			logWatchlistImportError("Jellyfin", item.Name, err)
			continue
		}

		imported++
	}

	// Handle deletions
	if deleteBehavior != "additive" {
		removed := 0
		localItems, err := s.watchlistService.List(profileID)
		if err != nil {
			log.Printf("[scheduler] Failed to list local items for deletion check: %v", err)
		} else {
			for _, localItem := range localItems {
				if schedulerWatchlistHasAnyKey(jfItemKeys, localItem.MediaType, localItem.ID, localItem.ExternalIDs) {
					continue
				}
				if deleteBehavior == "delete" && localItem.SyncSource != syncSource {
					continue
				}

				if dryRun {
					result.ToRemove = append(result.ToRemove, config.DryRunItem{
						Name:      localItem.Name,
						MediaType: localItem.MediaType,
						ID:        localItem.ID,
					})
					removed++
					continue
				}

				if ok, err := s.watchlistService.RemoveSynced(profileID, localItem.MediaType, localItem.ID); err != nil {
					log.Printf("[scheduler] Failed to remove watchlist item %s: %v", localItem.Name, err)
				} else if ok {
					removed++
				}
			}
		}
		if removed > 0 {
			log.Printf("[scheduler] Removed %d items no longer in Jellyfin favorites", removed)
		}
	}

	result.Count = imported
	return result, nil
}

// executeJellyfinHistorySync imports watch history from Jellyfin into a local profile.
func (s *Service) executeJellyfinHistorySync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	historySvc := s.historyService
	jfClient := s.jellyfinClient
	s.mu.RUnlock()

	if historySvc == nil {
		return SyncResult{}, errors.New("history service not configured")
	}
	if jfClient == nil {
		return SyncResult{}, errors.New("jellyfin client not configured")
	}

	jellyfinAccountID := task.Config["jellyfinAccountId"]
	profileID, err := s.resolveTaskProfileID(task)

	if jellyfinAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing jellyfinAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	dryRun := task.Config["dryRun"] == "true"
	if dryRun {
		log.Printf("[scheduler] DRY RUN mode enabled for Jellyfin history sync")
	}

	// Load settings to get Jellyfin account
	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}

	jfAccount := settings.Jellyfin.GetAccountByID(jellyfinAccountID)
	if jfAccount == nil {
		return SyncResult{}, errors.New("jellyfin account not found")
	}
	if jfAccount.Token == "" {
		return SyncResult{}, errors.New("jellyfin account not authenticated")
	}

	// Fetch watch history from Jellyfin
	items, err := jfClient.GetWatchHistory(jfAccount.ServerURL, jfAccount.Token, jfAccount.UserID)
	if err != nil {
		return SyncResult{}, fmt.Errorf("fetch jellyfin history: %w", err)
	}

	log.Printf("[scheduler] Fetched %d Jellyfin history items", len(items))

	result := SyncResult{DryRun: dryRun}
	watched := true
	var updates []models.WatchHistoryUpdate

	for _, item := range items {
		mediaType := jellyfin.NormalizeMediaType(item.Type)

		// Prefer TMDB then IMDB then Jellyfin ID
		itemID := item.ID
		if tmdbID, ok := item.ProviderIDs["tmdb"]; ok && tmdbID != "" {
			itemID = tmdbID
		} else if imdbID, ok := item.ProviderIDs["imdb"]; ok && imdbID != "" {
			itemID = imdbID
		}

		if dryRun {
			name := item.Name
			if item.Type == "Episode" && item.SeriesName != "" {
				name = fmt.Sprintf("%s S%02dE%02d", item.SeriesName, item.SeasonNum, item.EpisodeNum)
			}
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      name,
				MediaType: mediaType,
				ID:        itemID,
			})
			continue
		}

		// Without a play date the import must not override local state: "now"
		// would always beat a local unwatch and re-watch the item every run.
		var watchedAt time.Time
		if item.DatePlayed != nil {
			watchedAt = *item.DatePlayed
		}

		extIDs := item.ProviderIDs
		if extIDs == nil {
			extIDs = map[string]string{}
		}
		extIDs["jellyfin"] = item.ID

		update := models.WatchHistoryUpdate{
			MediaType:        mediaType,
			ItemID:           itemID,
			Name:             item.Name,
			Year:             item.Year,
			Watched:          &watched,
			WatchedAt:        watchedAt,
			WatchedAtUnknown: item.DatePlayed == nil,
			ExternalIDs:      extIDs,
		}

		if item.Type == "Episode" {
			update.SeasonNumber = item.SeasonNum
			update.EpisodeNumber = item.EpisodeNum
			update.SeriesName = item.SeriesName
		}

		updates = append(updates, update)
	}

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
		log.Printf("[scheduler] Imported %d/%d Jellyfin history items", imported, len(updates))
	}

	return result, nil
}

// executeMDBListWatchlistSync imports an MDBList user's watchlist to local.
func (s *Service) executeMDBListWatchlistSync(task config.ScheduledTask) (SyncResult, error) {
	mdblistAccountID := task.Config["mdblistAccountId"]
	profileID, err := s.resolveTaskProfileID(task)

	if mdblistAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing mdblistAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	syncDirection := task.Config["syncDirection"]
	if syncDirection == "" {
		syncDirection = "source_to_target"
	}
	deleteBehavior := task.Config["deleteBehavior"]
	if deleteBehavior == "" {
		deleteBehavior = "additive"
	}

	if syncDirection != "source_to_target" && syncDirection != "target_to_source" && syncDirection != "bidirectional" {
		return SyncResult{}, fmt.Errorf("unknown sync direction: %s", syncDirection)
	}

	dryRun := task.Config["dryRun"] == "true"

	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}

	mdblistAccount := settings.MDBList.GetAccountByID(mdblistAccountID)
	if mdblistAccount == nil {
		return SyncResult{}, errors.New("MDBList account not found")
	}

	if mdblistAccount.APIKey == "" {
		return SyncResult{}, errors.New("MDBList account has no API key")
	}

	syncSource := fmt.Sprintf("mdblist:%s:%s", mdblistAccountID, task.ID)

	if syncDirection == "source_to_target" {
		return s.syncMDBListWatchlistToLocal(mdblistAccount, profileID, syncSource, deleteBehavior, dryRun)
	}
	var tracker *watchlistRemovalTracker
	if syncDirection == "bidirectional" {
		if tracker, err = s.newWatchlistRemovalTracker(task.ID, "mdblist", mdblistAccountID, profileID); err != nil {
			return SyncResult{}, err
		}
	}
	return s.syncMDBListWatchlist(mdblistAccount, profileID, syncDirection, syncSource, deleteBehavior, watchlistSyncSince(task), dryRun, tracker)
}
