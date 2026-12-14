package scheduler

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/trakt"
)

// syncLocalHistoryToTrakt exports local watch history to Trakt
func (s *Service) syncLocalHistoryToTrakt(task config.ScheduledTask, traktAccount *config.TraktAccount, profileID string, dryRun bool) (SyncResult, error) {
	result := SyncResult{DryRun: dryRun}
	startedAt := time.Now().UTC()

	s.mu.RLock()
	historySvc := s.historyService
	s.mu.RUnlock()

	// Get all local watch history for this profile
	items, err := historySvc.ListWatchHistory(profileID)
	if err != nil {
		return result, fmt.Errorf("list local history: %w", err)
	}
	items = s.enrichAndCollapseHistoryItems(items)

	// Reconcile older local watches periodically as well as on manual full sync.
	exportKey := task.ID + ":trakt_export"
	lastFull, haveFull := s.lastFullHistorySync(task, exportKey, lastFullHistoryExportConfigKey)
	isFullExport := task.Config["fullSync"] == "true" || task.Config["fullExport"] == "true" ||
		!haveFull || time.Since(lastFull) >= 6*time.Hour
	var since time.Time
	if !isFullExport && historySyncLastRun(task) != nil {
		since = historySyncLastRun(task).Add(-5 * time.Minute)
	}

	// Fetch existing Trakt history to avoid creating duplicate watch events.
	// Trakt's AddToHistory creates a NEW event each call — it is not idempotent.
	traktItems, err := s.traktFor(traktAccount).GetWatchHistorySince(traktAccount.AccessToken, since)
	if err != nil {
		return result, fmt.Errorf("fetch trakt history for dedup: %w", err)
	}

	hasRecentLocalUnwatch := false
	for _, item := range items {
		if item.Watched {
			continue
		}
		if since.IsZero() || !item.UpdatedAt.Before(since) {
			hasRecentLocalUnwatch = true
			break
		}
	}

	// An unwatch can be recent while the original Trakt watched event is old.
	// Use full history for deletion matching so bidirectional sync can remove
	// stale Trakt watched rows instead of missing them outside the incremental window.
	deletionTraktItems := traktItems
	if hasRecentLocalUnwatch && !since.IsZero() {
		deletionTraktItems, err = s.traktFor(traktAccount).GetWatchHistorySince(traktAccount.AccessToken, time.Time{})
		if err != nil {
			return result, fmt.Errorf("fetch full trakt history for unwatch sync: %w", err)
		}
	}

	// Build a set of items already on Trakt, including alternate provider IDs,
	// so local export does not re-scrobble the same movie/show under a different key.
	watched := true
	alreadyOnTrakt := make(map[string]bool)
	for _, ti := range traktItems {
		update := s.traktHistoryItemToUpdate(ti, &watched)
		if update != nil {
			for _, id := range alternateItemIDs(update.MediaType, update.ItemID, update.ExternalIDs) {
				key := strings.ToLower(update.MediaType) + ":" + strings.ToLower(id)
				alreadyOnTrakt[key] = true
			}
		}
	}
	log.Printf("[scheduler] Found %d unique items already on Trakt history", len(alreadyOnTrakt))

	// Bidirectional: a play removed on Trakt since the last sync must not be
	// re-added by the full export. Only a full listing proves absence.
	removals, err := s.newHistoryRemovalTracker(task, "trakt", traktAccount.ID, profileID, startedAt)
	if err != nil {
		return result, err
	}
	if since.IsZero() {
		removals.setCompleteRemote(alreadyOnTrakt)
	}
	var remoteRemoved []models.WatchHistoryItem

	traktHistoryByKey := make(map[string]traktHistoryState)
	for _, ti := range deletionTraktItems {
		update := s.traktHistoryItemToUpdate(ti, &watched)
		if update == nil {
			continue
		}
		for _, id := range alternateItemIDs(update.MediaType, update.ItemID, update.ExternalIDs) {
			key := strings.ToLower(update.MediaType) + ":" + strings.ToLower(id)
			existing, ok := traktHistoryByKey[key]
			if !ok || ti.WatchedAt.After(existing.watchedAt) {
				traktHistoryByKey[key] = traktHistoryState{watchedAt: ti.WatchedAt}
			}
		}
	}

	// Group episodes by show for batch API call
	showEpisodes := make(map[showKey]map[int][]trakt.SyncEpisode)
	absoluteRetryByCoordinate := make(map[showKey]map[int]map[int]trakt.SyncEpisode)
	showIDs := make(map[showKey]trakt.SyncIDs)
	removeShowEpisodes := make(map[showKey]map[int][]trakt.SyncEpisode)
	removeShowIDs := make(map[showKey]trakt.SyncIDs)
	var movies []trakt.SyncMovie
	var removeMovies []trakt.SyncMovie
	exported := 0
	removed := 0
	skipped := 0

	for _, item := range items {
		if !item.Watched {
			if !since.IsZero() && item.UpdatedAt.Before(since) {
				continue
			}

			traktState, existsOnTrakt := localItemTraktHistoryState(item, traktHistoryByKey)
			if !existsOnTrakt {
				continue
			}
			if !item.UpdatedAt.IsZero() && item.UpdatedAt.Before(traktState.watchedAt) {
				continue
			}

			if item.MediaType == "movie" {
				var tmdbID, tvdbID int
				var imdbID string
				if item.ExternalIDs != nil {
					if id, ok := item.ExternalIDs["tmdb"]; ok {
						tmdbID, _ = strconv.Atoi(id)
					}
					if id, ok := item.ExternalIDs["tvdb"]; ok {
						tvdbID, _ = strconv.Atoi(id)
					}
					if id, ok := item.ExternalIDs["imdb"]; ok {
						imdbID = id
					}
				}
				if tmdbID == 0 && tvdbID == 0 && imdbID == "" {
					continue
				}
				if dryRun {
					result.ToRemove = append(result.ToRemove, config.DryRunItem{
						Name:      item.Name,
						MediaType: "movie",
						ID:        item.ItemID,
					})
					removed++
					continue
				}
				removeMovies = append(removeMovies, trakt.SyncMovie{
					IDs: trakt.SyncIDs{
						TMDB: tmdbID,
						TVDB: tvdbID,
						IMDB: imdbID,
					},
				})
				removed++
			} else if item.MediaType == "episode" {
				sk, syncIDs, ok := traktShowKeyForItem(item)
				if !ok || item.SeasonNumber < 0 || item.EpisodeNumber <= 0 {
					continue
				}
				if dryRun {
					result.ToRemove = append(result.ToRemove, config.DryRunItem{
						Name:      fmt.Sprintf("%s S%02dE%02d", item.SeriesName, item.SeasonNumber, item.EpisodeNumber),
						MediaType: "episode",
						ID:        item.ItemID,
					})
					removed++
					continue
				}
				if removeShowEpisodes[sk] == nil {
					removeShowEpisodes[sk] = make(map[int][]trakt.SyncEpisode)
				}
				removeShowEpisodes[sk][item.SeasonNumber] = append(removeShowEpisodes[sk][item.SeasonNumber], trakt.SyncEpisode{
					Number: item.EpisodeNumber,
					IDs:    episodeIDsToSyncIDs(item.ExternalIDs),
				})
				if _, exists := removeShowIDs[sk]; !exists {
					removeShowIDs[sk] = syncIDs
				}
				removed++
			}
			continue
		}

		// Skip items before the incremental cursor
		if !since.IsZero() && item.WatchedAt.Before(since) {
			continue
		}

		// Skip items already on Trakt to avoid duplicate watch events
		if itemAlreadyOnTrakt(item, alreadyOnTrakt) {
			skipped++
			continue
		}
		if removals.removedRemotely(item, historyAliasKeys(item.MediaType, item.ItemID, item.ExternalIDs)) {
			remoteRemoved = append(remoteRemoved, item)
			if dryRun {
				result.ToRemove = append(result.ToRemove, historyRemovalDryRunItem(item))
			}
			continue
		}

		if item.MediaType == "movie" {
			var tmdbID, tvdbID int
			var imdbID string
			if item.ExternalIDs != nil {
				if id, ok := item.ExternalIDs["tmdb"]; ok {
					tmdbID, _ = strconv.Atoi(id)
				}
				if id, ok := item.ExternalIDs["tvdb"]; ok {
					tvdbID, _ = strconv.Atoi(id)
				}
				if id, ok := item.ExternalIDs["imdb"]; ok {
					imdbID = id
				}
			}
			if tmdbID == 0 && tvdbID == 0 && imdbID == "" {
				continue
			}

			if dryRun {
				result.ToAdd = append(result.ToAdd, config.DryRunItem{
					Name:      item.Name,
					MediaType: "movie",
					ID:        item.ItemID,
				})
				exported++
				continue
			}

			movies = append(movies, trakt.SyncMovie{
				WatchedAt: item.WatchedAt.UTC().Format(time.RFC3339),
				IDs: trakt.SyncIDs{
					TMDB: tmdbID,
					TVDB: tvdbID,
					IMDB: imdbID,
				},
			})
			exported++
		} else if item.MediaType == "episode" {
			sk, syncIDs, ok := traktShowKeyForItem(item)
			if !ok || item.SeasonNumber < 0 || item.EpisodeNumber <= 0 {
				continue
			}

			if dryRun {
				result.ToAdd = append(result.ToAdd, config.DryRunItem{
					Name:      fmt.Sprintf("%s S%02dE%02d", item.SeriesName, item.SeasonNumber, item.EpisodeNumber),
					MediaType: "episode",
					ID:        item.ItemID,
				})
				exported++
				continue
			}

			if showEpisodes[sk] == nil {
				showEpisodes[sk] = make(map[int][]trakt.SyncEpisode)
			}
			showEpisodes[sk][item.SeasonNumber] = append(showEpisodes[sk][item.SeasonNumber], trakt.SyncEpisode{
				Number:    item.EpisodeNumber,
				WatchedAt: item.WatchedAt.UTC().Format(time.RFC3339),
				IDs:       episodeIDsToSyncIDs(item.ExternalIDs),
			})
			if absoluteEpisode := traktAbsoluteEpisodeNumber(item.EpisodeNumber, item.ExternalIDs); absoluteEpisode != item.EpisodeNumber {
				if absoluteRetryByCoordinate[sk] == nil {
					absoluteRetryByCoordinate[sk] = make(map[int]map[int]trakt.SyncEpisode)
				}
				if absoluteRetryByCoordinate[sk][item.SeasonNumber] == nil {
					absoluteRetryByCoordinate[sk][item.SeasonNumber] = make(map[int]trakt.SyncEpisode)
				}
				absoluteRetryByCoordinate[sk][item.SeasonNumber][item.EpisodeNumber] = trakt.SyncEpisode{
					Number:    absoluteEpisode,
					WatchedAt: item.WatchedAt.UTC().Format(time.RFC3339),
					IDs:       episodeIDsToSyncIDs(item.ExternalIDs),
				}
			}
			if _, exists := showIDs[sk]; !exists {
				showIDs[sk] = syncIDs
			}
			exported++
		}
	}

	log.Printf("[scheduler] Local→Trakt: %d to export, %d to remove, %d skipped (already on Trakt), %d removed on Trakt", exported, removed, skipped, len(remoteRemoved))

	if dryRun {
		result.Count = exported + removed + len(remoteRemoved)
		return result, nil
	}

	// Build SyncShow batch structure
	buildShows := func(grouped map[showKey]map[int][]trakt.SyncEpisode, ids map[showKey]trakt.SyncIDs) []trakt.SyncShow {
		var shows []trakt.SyncShow
		for sk, seasonEps := range grouped {
			var seasons []trakt.SyncSeason
			for seasonNum, eps := range seasonEps {
				seasons = append(seasons, trakt.SyncSeason{
					Number:   seasonNum,
					Episodes: eps,
				})
			}

			shows = append(shows, trakt.SyncShow{
				IDs:     ids[sk],
				Seasons: seasons,
			})
		}
		return shows
	}

	removeShows := buildShows(removeShowEpisodes, removeShowIDs)
	if len(removeMovies) > 0 || len(removeShows) > 0 {
		removeReq := trakt.SyncHistoryRequest{
			Movies: removeMovies,
			Shows:  removeShows,
		}
		resp, err := s.traktFor(traktAccount).RemoveFromHistory(traktAccount.AccessToken, removeReq)
		if err != nil {
			return result, fmt.Errorf("remove from trakt history: %w", err)
		}
		log.Printf("[scheduler] Removed from Trakt history: %d movies, %d episodes", resp.Deleted.Movies, resp.Deleted.Episodes)
		result.Count += resp.Deleted.Movies + resp.Deleted.Episodes
	}

	shows := buildShows(showEpisodes, showIDs)

	if len(movies) > 0 || len(shows) > 0 {
		syncReq := trakt.SyncHistoryRequest{
			Movies: movies,
			Shows:  shows,
		}
		resp, err := s.traktFor(traktAccount).AddToHistory(traktAccount.AccessToken, syncReq)
		if err != nil {
			return result, fmt.Errorf("add to trakt history: %w", err)
		}
		log.Printf("[scheduler] Synced to Trakt: %d movies, %d episodes added", resp.Added.Movies, resp.Added.Episodes)
		result.Count += resp.Added.Movies + resp.Added.Episodes

		retryEpisodes := make(map[showKey]map[int][]trakt.SyncEpisode)
		for _, missingShow := range resp.NotFound.Shows {
			sk := traktShowKeyFromSyncIDs(missingShow.IDs)
			for _, season := range missingShow.Seasons {
				for _, episode := range season.Episodes {
					candidate, ok := absoluteRetryByCoordinate[sk][season.Number][episode.Number]
					if !ok {
						continue
					}
					if retryEpisodes[sk] == nil {
						retryEpisodes[sk] = make(map[int][]trakt.SyncEpisode)
					}
					retryEpisodes[sk][season.Number] = append(retryEpisodes[sk][season.Number], candidate)
				}
			}
		}
		if len(retryEpisodes) > 0 {
			absoluteShows := buildShows(retryEpisodes, showIDs)
			retryReq := trakt.SyncHistoryRequest{Shows: absoluteShows}
			retryResp, retryErr := s.traktFor(traktAccount).AddToHistory(traktAccount.AccessToken, retryReq)
			if retryErr != nil {
				return result, fmt.Errorf("Trakt absolute episode retry: %w", retryErr)
			} else {
				log.Printf("[scheduler] Trakt absolute episode retry added %d episodes", retryResp.Added.Episodes)
				result.Count += retryResp.Added.Episodes
			}
		}
	}

	mirrored, err := s.mirrorRemoteHistoryRemovals(profileID, "Trakt", remoteRemoved)
	result.Count += mirrored
	if err != nil {
		return result, err
	}
	if err := s.saveHistoryRemovalSnapshot(removals, alreadyOnTrakt, since.IsZero()); err != nil {
		return result, err
	}

	if isFullExport {
		s.markFullHistorySync(&result, exportKey, lastFullHistoryExportConfigKey)
	}
	return result, nil
}

func itemAlreadyOnTrakt(item models.WatchHistoryItem, alreadyOnTrakt map[string]bool) bool {
	for _, id := range alternateItemIDs(item.MediaType, item.ItemID, item.ExternalIDs) {
		key := strings.ToLower(item.MediaType) + ":" + strings.ToLower(id)
		if alreadyOnTrakt[key] {
			return true
		}
	}
	return false
}

func localItemTraktHistoryState(item models.WatchHistoryItem, traktHistoryByKey map[string]traktHistoryState) (traktHistoryState, bool) {
	var zero traktHistoryState
	for _, id := range alternateItemIDs(item.MediaType, item.ItemID, item.ExternalIDs) {
		key := strings.ToLower(item.MediaType) + ":" + strings.ToLower(id)
		if state, ok := traktHistoryByKey[key]; ok {
			return state, true
		}
	}
	return zero, false
}

// syncHistoryBidirectional syncs watch history in both directions
func (s *Service) syncHistoryBidirectional(task config.ScheduledTask, traktAccount *config.TraktAccount, profileID string, dryRun bool) (SyncResult, error) {
	// Run Trakt → Local first
	toLocalResult, err := s.syncTraktHistoryToLocal(task, traktAccount, profileID, dryRun)
	if err != nil {
		return toLocalResult, fmt.Errorf("trakt to local: %w", err)
	}

	// Then Local → Trakt
	toTraktResult, err := s.syncLocalHistoryToTrakt(task, traktAccount, profileID, dryRun)
	if err != nil {
		return combineHistorySyncResults(toLocalResult, toTraktResult), fmt.Errorf("local to trakt: %w", err)
	}

	// Sync playback positions in both directions for bidirectional tasks too.
	// Pull first so external-player progress on Trakt wins over stale local
	// progress; then skip exporting those same items back in this cycle.
	if !dryRun {
		justImported, err := s.syncPlaybackFromTrakt(traktAccount, profileID, nil)
		if err != nil {
			log.Printf("[scheduler] Warning: sync playback from Trakt failed: %v", err)
		}
		if _, err := s.syncPlaybackToTrakt(traktAccount, profileID, justImported); err != nil {
			log.Printf("[scheduler] Warning: sync playback to Trakt failed: %v", err)
		}
	}

	// Combine results
	combined := combineHistorySyncResults(toLocalResult, toTraktResult)
	return combined, nil
}
