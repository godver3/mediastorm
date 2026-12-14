package scheduler

import (
	"encoding/json"
	"fmt"
	"log"
	"novastream/config"
	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/mdblist"
	"time"
)

// syncLocalHistoryToMDBList exports local watch history to MDBList.
func (s *Service) syncLocalHistoryToMDBList(task config.ScheduledTask, account *config.MDBListAccount, profileID string, dryRun bool) (SyncResult, error) {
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

	// Incremental export uses LastRunAt - 5min. That misses older watches that
	// never landed on MDBList (sparse-ID scrobble failures). Periodically do a
	// full export; MDBList /sync/watched is idempotent so re-export is safe.
	// Force with task config fullExport=true for one-shot healing.
	const fullExportInterval = 6 * time.Hour
	exportKey := task.ID + ":mdblist_export"
	forceFull := task.Config["fullExport"] == "true" || task.Config["fullSync"] == "true"

	lastFull, ok := s.lastFullHistorySync(task, exportKey, lastFullHistoryExportConfigKey)

	isFullExport := forceFull || !ok || time.Since(lastFull) >= fullExportInterval
	var since time.Time
	if !isFullExport && historySyncLastRun(task) != nil {
		since = historySyncLastRun(task).Add(-5 * time.Minute)
	}
	var removalSince time.Time
	if historySyncLastRun(task) != nil {
		removalSince = historySyncLastRun(task).Add(-5 * time.Minute)
	}

	// Bidirectional full exports list the whole MDBList watched history first so
	// plays removed on MDBList since the last snapshot are not re-sent. The
	// incremental import (since=) cannot prove that a play is gone.
	removals, err := s.newHistoryRemovalTracker(task, "mdblist", account.ID, profileID, startedAt)
	if err != nil {
		return result, err
	}
	var remoteKeys map[string]bool
	if removals != nil && since.IsZero() {
		remoteKeys, err = s.fetchMDBListRemoteHistoryKeys(task, account)
		if err != nil {
			return result, err
		}
		removals.setCompleteRemote(remoteKeys)
	}

	var toSync, toRemove, remoteRemoved []models.WatchHistoryItem
	for _, item := range items {
		if item.Watched {
			if since.IsZero() || item.WatchedAt.After(since) {
				if removals.removedRemotely(item, mdblistLocalHistoryKeys(item)) {
					remoteRemoved = append(remoteRemoved, item)
					continue
				}
				toSync = append(toSync, item)
			}
		} else if task.Config["fullSync"] == "true" || (!removalSince.IsZero() && item.UpdatedAt.After(removalSince)) {
			toRemove = append(toRemove, item)
		}
	}

	log.Printf("[scheduler] Found %d watched items to sync, %d recent unwatches to remove from MDBList and %d plays removed on MDBList (since %v fullExport=%v force=%v)",
		len(toSync), len(toRemove), len(remoteRemoved), since, isFullExport, forceFull)

	// Mirror MDBList-side removals and record the listing once the export succeeds.
	finish := func() error {
		mirrored, err := s.mirrorRemoteHistoryRemovals(profileID, "MDBList", remoteRemoved)
		result.Count += mirrored
		if err != nil {
			return err
		}
		if remoteKeys != nil {
			if err := s.saveHistoryRemovalSnapshot(removals, remoteKeys, true); err != nil {
				return err
			}
		}
		if isFullExport {
			s.markFullHistorySync(&result, exportKey, lastFullHistoryExportConfigKey)
		}
		return nil
	}

	if dryRun {
		for _, item := range toSync {
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      item.Name,
				MediaType: item.MediaType,
				ID:        item.ItemID,
			})
		}
		for _, item := range toRemove {
			result.ToRemove = append(result.ToRemove, config.DryRunItem{Name: item.Name, MediaType: item.MediaType, ID: item.ItemID})
		}
		for _, item := range remoteRemoved {
			result.ToRemove = append(result.ToRemove, historyRemovalDryRunItem(item))
		}
		result.Count = len(result.ToAdd) + len(result.ToRemove)
		return result, nil
	}

	if len(toSync) == 0 && len(toRemove) == 0 {
		return result, finish()
	}

	// Build MDBList sync requests batched by type.
	// MDBList format: movies=[{"ids":{...}, "watched_at":"..."}],
	//                 shows=[{"ids":{...}, "seasons":[{"number":N, "episodes":[{"number":N, "watched_at":"..."}]}]}]
	apiKey := account.APIKey

	// Collect movies
	skippedNoIDs := 0
	var moviePayloads []map[string]interface{}
	for _, item := range toSync {
		if item.MediaType != "movie" {
			continue
		}
		ids := extractMDBListIDs(item.ExternalIDs)
		if ids.imdb == "" && ids.tmdb == 0 {
			skippedNoIDs++
			continue
		}
		m := map[string]interface{}{
			"ids": formatMDBListIDsMap(ids),
		}
		if !item.WatchedAt.IsZero() {
			m["watched_at"] = item.WatchedAt.UTC().Format(time.RFC3339)
		}
		moviePayloads = append(moviePayloads, m)
	}

	// Collect episodes grouped by show
	type showKey struct {
		imdb string
		tmdb int
	}
	type epEntry struct {
		season    int
		episode   int
		watchedAt time.Time
		absolute  int // distinct absoluteEpisode for hybrid retry; 0 if N/A
	}
	showMap := make(map[showKey][]epEntry)
	showOrder := make([]showKey, 0)
	for _, item := range toSync {
		if item.MediaType != "episode" {
			continue
		}
		// Enrich sparse rows that only store titleId (e.g. tmdb:tv:82782)
		// so bidirectional history export can heal MDBList after missed scrobbles.
		ids := extractMDBListIDs(mediaidentity.EnrichShowExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs))
		if ids.imdb == "" && ids.tmdb == 0 {
			skippedNoIDs++
			continue
		}
		key := showKey{imdb: ids.imdb, tmdb: ids.tmdb}
		if _, exists := showMap[key]; !exists {
			showOrder = append(showOrder, key)
		}
		// Pure seasonal first. Hybrid absolute retry happens after not_found
		// responses (absoluteEpisode is common on non-anime shows too).
		showMap[key] = append(showMap[key], epEntry{
			season:    item.SeasonNumber,
			episode:   item.EpisodeNumber,
			watchedAt: item.WatchedAt,
			absolute:  mdblist.HybridEpisodeNumber(item.EpisodeNumber, item.ExternalIDs),
		})
	}

	var showPayloads []map[string]interface{}
	for _, key := range showOrder {
		eps := showMap[key]
		ids := mdblistIDs{imdb: key.imdb, tmdb: key.tmdb}

		// Group episodes by season
		seasonMap := make(map[int][]map[string]interface{})
		for _, ep := range eps {
			epObj := map[string]interface{}{
				"number": ep.episode,
			}
			if !ep.watchedAt.IsZero() {
				epObj["watched_at"] = ep.watchedAt.UTC().Format(time.RFC3339)
			}
			seasonMap[ep.season] = append(seasonMap[ep.season], epObj)
		}

		var seasons []map[string]interface{}
		for sNum, sEps := range seasonMap {
			seasons = append(seasons, map[string]interface{}{
				"number":   sNum,
				"episodes": sEps,
			})
		}

		showPayloads = append(showPayloads, map[string]interface{}{
			"ids":     formatMDBListIDsMap(ids),
			"seasons": seasons,
		})
	}

	// Send batched request
	syncCount := 0
	batchSize := 100

	// Sync movies in batches
	for i := 0; i < len(moviePayloads); i += batchSize {
		end := i + batchSize
		if end > len(moviePayloads) {
			end = len(moviePayloads)
		}
		batch := map[string]interface{}{
			"movies": moviePayloads[i:end],
		}
		body, _ := json.Marshal(batch)
		respBody, err := postToMDBListBody(apiKey, "/sync/watched", string(body))
		if err != nil {
			result.Count = syncCount
			return result, fmt.Errorf("MDBList sync movies batch: %w", err)
		}
		var response struct {
			NotFound struct {
				Movies []json.RawMessage `json:"movies"`
			} `json:"not_found"`
		}
		if len(respBody) > 0 {
			if err := json.Unmarshal(respBody, &response); err != nil {
				result.Count = syncCount
				return result, fmt.Errorf("decode MDBList movie sync response: %w", err)
			}
		}
		syncCount += end - i - len(response.NotFound.Movies)
	}

	// Sync shows in batches (seasonal numbering). Collect not_found for hybrid retry.
	type hybridRetry struct {
		key       showKey
		season    int
		absolute  int
		watchedAt time.Time
	}
	var hybridRetries []hybridRetry

	for i := 0; i < len(showPayloads); i += batchSize {
		end := i + batchSize
		if end > len(showPayloads) {
			end = len(showPayloads)
		}
		batch := map[string]interface{}{
			"shows": showPayloads[i:end],
		}
		body, _ := json.Marshal(batch)
		respBody, err := postToMDBListBody(apiKey, "/sync/watched", string(body))
		if err != nil {
			result.Count = syncCount
			return result, fmt.Errorf("MDBList sync shows batch: %w", err)
		}
		notFound := parseMDBListNotFoundEpisodes(respBody)
		accepted := 0
		for _, show := range showPayloads[i:end] {
			for _, season := range show["seasons"].([]map[string]interface{}) {
				accepted += len(season["episodes"].([]map[string]interface{}))
			}
		}
		accepted -= len(notFound)
		if accepted > 0 {
			syncCount += accepted
		}
		// Map not_found seasonal keys back to absolute candidates (scoped by show ids).
		for _, key := range showOrder {
			for _, ep := range showMap[key] {
				if ep.absolute <= 0 {
					continue
				}
				nfKey := mdblistNotFoundKey(key.imdb, key.tmdb, ep.season, ep.episode)
				if !notFound[nfKey] {
					continue
				}
				hybridRetries = append(hybridRetries, hybridRetry{
					key:       key,
					season:    ep.season,
					absolute:  ep.absolute,
					watchedAt: ep.watchedAt,
				})
			}
		}
	}

	if len(hybridRetries) > 0 {
		log.Printf("[scheduler] MDBList hybrid absolute retry for %d not_found episodes", len(hybridRetries))
		// Group hybrid retries by show
		hybridByShow := make(map[showKey][]hybridRetry)
		var hybridOrder []showKey
		for _, hr := range hybridRetries {
			if _, ok := hybridByShow[hr.key]; !ok {
				hybridOrder = append(hybridOrder, hr.key)
			}
			hybridByShow[hr.key] = append(hybridByShow[hr.key], hr)
		}
		var hybridPayloads []map[string]interface{}
		for _, key := range hybridOrder {
			seasonMap := make(map[int][]map[string]interface{})
			for _, hr := range hybridByShow[key] {
				epObj := map[string]interface{}{"number": hr.absolute}
				if !hr.watchedAt.IsZero() {
					epObj["watched_at"] = hr.watchedAt.UTC().Format(time.RFC3339)
				}
				seasonMap[hr.season] = append(seasonMap[hr.season], epObj)
			}
			var seasons []map[string]interface{}
			for sNum, sEps := range seasonMap {
				seasons = append(seasons, map[string]interface{}{"number": sNum, "episodes": sEps})
			}
			hybridPayloads = append(hybridPayloads, map[string]interface{}{
				"ids":     formatMDBListIDsMap(mdblistIDs{imdb: key.imdb, tmdb: key.tmdb}),
				"seasons": seasons,
			})
		}
		for i := 0; i < len(hybridPayloads); i += batchSize {
			end := i + batchSize
			if end > len(hybridPayloads) {
				end = len(hybridPayloads)
			}
			batch := map[string]interface{}{"shows": hybridPayloads[i:end]}
			body, _ := json.Marshal(batch)
			respBody, err := postToMDBListBody(apiKey, "/sync/watched", string(body))
			if err != nil {
				result.Count = syncCount
				return result, fmt.Errorf("MDBList hybrid sync batch: %w", err)
			}
			nf := parseMDBListNotFoundEpisodes(respBody)
			count := 0
			for _, show := range hybridPayloads[i:end] {
				for _, season := range show["seasons"].([]map[string]interface{}) {
					count += len(season["episodes"].([]map[string]interface{}))
				}
			}
			count -= len(nf)
			if count > 0 {
				syncCount += count
			}
		}
	}

	removeMovies, removeShows, removeSkipped := buildMDBListRemovalPayload(toRemove)
	skippedNoIDs += removeSkipped
	for i := 0; i < len(removeMovies); i += batchSize {
		end := i + batchSize
		if end > len(removeMovies) {
			end = len(removeMovies)
		}
		body, _ := json.Marshal(map[string]interface{}{"movies": removeMovies[i:end]})
		if err := postToMDBList(apiKey, "/sync/watched/remove", string(body)); err != nil {
			result.Count = syncCount
			return result, fmt.Errorf("MDBList remove movies batch: %w", err)
		}
		syncCount += end - i
	}
	for i := 0; i < len(removeShows); i += batchSize {
		end := i + batchSize
		if end > len(removeShows) {
			end = len(removeShows)
		}
		body, _ := json.Marshal(map[string]interface{}{"shows": removeShows[i:end]})
		if err := postToMDBList(apiKey, "/sync/watched/remove", string(body)); err != nil {
			result.Count = syncCount
			return result, fmt.Errorf("MDBList remove shows batch: %w", err)
		}
		for _, show := range removeShows[i:end] {
			for _, season := range show["seasons"].([]map[string]interface{}) {
				syncCount += len(season["episodes"].([]map[string]interface{}))
			}
		}
	}

	result.Count = syncCount
	log.Printf("[scheduler] Synced %d/%d changes to MDBList (skippedNoIDs=%d fullExport=%v)",
		syncCount, len(toSync)+len(toRemove), skippedNoIDs, isFullExport)

	if err := finish(); err != nil {
		return result, err
	}
	if isFullExport {
		log.Printf("[scheduler] Full MDBList history export complete, next full export in %v", fullExportInterval)
	}

	return result, nil
}
