package prewarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/playback"
)

// RunOnceWithConfig performs a prewarm cycle for the configured home shelves.
func (s *Service) RunOnceWithConfig(ctx context.Context, taskConfig map[string]string) (SyncResult, error) {
	if s.historySvc == nil || s.usersSvc == nil || (s.workerFn == nil && s.scopedWorkerFn == nil) {
		return SyncResult{}, fmt.Errorf("prewarm service not fully configured")
	}
	selections, err := ParseShelfSelections(taskConfig)
	if err != nil {
		return SyncResult{}, err
	}
	for _, selection := range selections {
		if selection.ID != "continue-watching" && s.shelfProvider == nil {
			return SyncResult{}, fmt.Errorf("prewarm home shelf provider is not configured for %q", selection.ID)
		}
	}

	var result SyncResult

	// Get all profiles
	users := s.usersSvc.ListAll()
	if len(users) == 0 {
		log.Printf("[prewarm] No profiles found, skipping")
		return result, nil
	}

	maxAge := s.getMaxAge()
	// Track which entries are still selected by at least one configured shelf.
	activeKeys := make(map[string]bool)

	// Track which keys have been processed in this cycle to avoid duplicates
	// (can happen when multiple profiles share the same user ID)
	processedKeys := make(map[string]bool)

	for _, user := range users {
		states, err := s.historySvc.ListContinueWatching(user.ID)
		if err != nil {
			log.Printf("[prewarm] Failed to get continue watching for user %s: %v", user.Name, err)
			continue
		}

		continueByID := make(map[string]models.SeriesWatchState, len(states))
		continueByIMDB := make(map[string]models.SeriesWatchState, len(states))
		for _, state := range states {
			continueByID[state.SeriesID] = state
			if imdbID := continueWatchingIMDBID(state); imdbID != "" {
				continueByIMDB[imdbID] = state
			}
		}

		resolveCount := 0
		for _, selection := range selections {
			candidates := make([]models.SeriesWatchState, 0)
			if selection.ID == "continue-watching" {
				activityCutoff := time.Now().UTC().Add(-time.Duration(selection.PlayedWithinDays) * 24 * time.Hour)
				for _, state := range states {
					if !isRecentContinueWatchingActivity(state, activityCutoff) {
						result.Skipped++
						continue
					}
					candidates = append(candidates, state)
				}
			} else {
				shelfItems, shelfErr := s.shelfProvider.ListPrewarmShelfItems(ctx, user.ID, selection.ID, selection.ItemScope)
				if shelfErr != nil {
					return result, fmt.Errorf("load pre-warm shelf %q for profile %s: %w", selection.ID, user.Name, shelfErr)
				}
				for _, item := range shelfItems {
					state, ok := shelfItemWatchState(item, continueByID, continueByIMDB)
					if !ok {
						result.Skipped++
						continue
					}
					candidates = append(candidates, state)
				}
			}

			for _, state := range candidates {

				profileScopeKey := s.scopeKey(user.ID, "", state.SeriesID)
				key := entryKey(state.SeriesID, user.ID, profileScopeKey)
				activeKeys[key] = true
				activeKeys[entryKey(state.SeriesID, user.ID)] = true

				// A title may appear on multiple selected shelves; resolve it once.
				if processedKeys[key] {
					result.Skipped++
					continue
				}
				processedKeys[key] = true

				// Determine target episode.
				var targetEpisode *models.EpisodeReference
				mediaType := "movie"

				if state.NextEpisode != nil && state.NextEpisode.SeasonNumber > 0 {
					targetEpisode = state.NextEpisode
					mediaType = "series"
				} else if state.LastWatched.SeasonNumber > 0 {
					// Has episode info but no next episode — it's a series that's been fully watched.
					continue
				}

				imdbID := continueWatchingIMDBID(state)

				if err := s.warmContinueWatchingScope(ctx, state, user, mediaType, imdbID, targetEpisode, profileScopeKey, "", maxAge, &resolveCount, &result); err != nil {
					return result, err
				}

				if s.clientsSvc == nil {
					continue
				}
				seenScopes := map[string]bool{profileScopeKey: true}
				for _, client := range s.clientsSvc.ListByUser(user.ID) {
					clientScopeKey := s.scopeKey(user.ID, client.ID, state.SeriesID)
					if seenScopes[clientScopeKey] {
						continue
					}
					seenScopes[clientScopeKey] = true
					clientKey := entryKey(state.SeriesID, user.ID, clientScopeKey)
					activeKeys[clientKey] = true
					processedKeys[clientKey] = true
					if err := s.warmContinueWatchingScope(ctx, state, user, mediaType, imdbID, targetEpisode, clientScopeKey, client.ID, maxAge, &resolveCount, &result); err != nil {
						return result, err
					}
				}
			}
		}
	}

	// Persist any adopted entries in bulk
	s.mu.Lock()
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist after adoption pass: %v", err)
	}
	s.mu.Unlock()

	// Remove entries that are no longer selected (but keep ad-hoc adopted ones).
	s.mu.Lock()
	for key := range s.entries {
		if !activeKeys[key] && !s.isAdoptedEntry(s.entries[key]) {
			log.Printf("[prewarm] Removing stale warm entry: %s", key)
			delete(s.entries, key)
			result.Removed++
		}
	}
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist warm entries: %v", err)
	}
	s.mu.Unlock()

	// Re-resolve expired prequeue entries (dynamic TTL refresh)
	reResolved := s.reResolveExpired(ctx)

	// Prune ad-hoc entries older than 24h that aren't in continue watching
	pruned := s.pruneAdhocEntries(activeKeys)

	log.Printf("[prewarm] Cycle complete: warmed=%d skipped=%d failed=%d removed=%d reResolved=%d adhocPruned=%d",
		result.Warmed, result.Skipped, result.Failed, result.Removed, reResolved, pruned)

	return result, nil
}

func continueWatchingIMDBID(state models.SeriesWatchState) string {
	if state.ExternalIDs == nil {
		return ""
	}
	if imdbID := strings.TrimSpace(state.ExternalIDs["imdbId"]); imdbID != "" {
		return imdbID
	}
	return strings.TrimSpace(state.ExternalIDs["imdb"])
}

func shelfItemWatchState(item ShelfItem, continueByID, continueByIMDB map[string]models.SeriesWatchState) (models.SeriesWatchState, bool) {
	item.TitleID = strings.TrimSpace(item.TitleID)
	item.TitleName = strings.TrimSpace(item.TitleName)
	if item.TitleID == "" || item.TitleName == "" {
		return models.SeriesWatchState{}, false
	}
	if state, ok := continueByID[item.TitleID]; ok {
		return state, true
	}
	imdbID := strings.TrimSpace(item.ImdbID)
	if imdbID == "" && item.ExternalIDs != nil {
		imdbID = strings.TrimSpace(item.ExternalIDs["imdbId"])
		if imdbID == "" {
			imdbID = strings.TrimSpace(item.ExternalIDs["imdb"])
		}
	}
	if imdbID != "" {
		if state, ok := continueByIMDB[imdbID]; ok {
			return state, true
		}
	}

	mediaType := strings.ToLower(strings.TrimSpace(item.MediaType))
	state := models.SeriesWatchState{
		SeriesID:    item.TitleID,
		SeriesTitle: item.TitleName,
		Year:        item.Year,
		ExternalIDs: item.ExternalIDs,
	}
	if state.ExternalIDs == nil {
		state.ExternalIDs = map[string]string{}
	}
	if imdbID != "" {
		state.ExternalIDs["imdbId"] = imdbID
	}
	if mediaType == "series" || mediaType == "tv" || mediaType == "show" {
		state.NextEpisode = &models.EpisodeReference{SeasonNumber: 1, EpisodeNumber: 1}
	} else if mediaType != "movie" {
		return models.SeriesWatchState{}, false
	}
	return state, true
}

// RefreshURLs refreshes debrid URLs for all warm entries to keep them alive
func (s *Service) RefreshURLs(ctx context.Context) error {
	if s.debridStreaming == nil {
		return nil
	}

	refreshInterval := s.getRefreshInterval()

	s.mu.RLock()
	entries := make([]*WarmEntry, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e)
	}
	s.mu.RUnlock()

	refreshed := 0
	for _, entry := range entries {
		if entry.StreamPath == "" || entry.Error != "" {
			continue
		}

		// Pre-resolved external URLs (e.g. AIOStreams/Comet "/api/v1/proxy/..."
		// links) are not debrid paths and can't be kept alive by re-unrestricting.
		// They expire when the upstream addon refreshes and must be re-searched
		// instead. Attempting GetDirectURL on them only logs a spurious
		// "invalid debrid path format" warning every cycle. Staleness is handled
		// by the stream-path validator (which probes the URL) and by 404
		// invalidation at playback time, both of which force a fresh resolve.
		if isExternalStreamURL(entry.StreamPath) {
			continue
		}

		// AllDebrid counts every unlock as a generated link and suspends
		// accounts that create many links without downloading them. Its
		// unlocked links stay valid for hours and are resolved lazily (and
		// cached) when playback starts, so a timed refresh only adds links.
		if isAllDebridStreamPath(entry.StreamPath) {
			continue
		}

		if time.Since(entry.LastRefresh) < refreshInterval {
			continue
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		_, err := s.debridStreaming.GetDirectURL(ctx, entry.StreamPath)
		// A proxied provider resolves and caches the link but withholds it.
		if err != nil && !errors.Is(err, debrid.ErrDirectURLProxied) {
			log.Printf("[prewarm] URL refresh warning for %q: %v (URL may still work)", entry.TitleName, err)
			continue
		}

		s.mu.Lock()
		entry.LastRefresh = time.Now()
		s.mu.Unlock()
		refreshed++
	}

	if refreshed > 0 {
		log.Printf("[prewarm] Refreshed %d URLs", refreshed)
	}
	return nil
}

// GetWarm returns a warm entry for the given title+user, or nil if not found
func (s *Service) GetWarm(titleID, userID string) *playback.WarmRef {
	return s.GetWarmScoped(titleID, userID, playback.DefaultPrequeueSettingsScopeKey)
}

// GetWarmScoped returns a warm entry for the given title+user+settings scope.
func (s *Service) GetWarmScoped(titleID, userID, settingsScopeKey string) *playback.WarmRef {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now()
	entry := s.entries[entryKey(titleID, userID, settingsScopeKey)]
	if !warmEntryReusableAt(entry, now) {
		entry = s.findWarmEntryLocked(titleID, userID, settingsScopeKey, now)
	}
	if entry == nil {
		return nil
	}

	return &playback.WarmRef{
		PrequeueID: entry.PrequeueID,
	}
}

func (s *Service) findReusableWarmEntry(titleID, userID, settingsScopeKey string, targetEpisode *models.EpisodeReference) *WarmEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry := s.findWarmEntryLocked(titleID, userID, settingsScopeKey, time.Now())
	if entry == nil {
		return nil
	}
	if entry.TargetEpisode != nil && !playback.EpisodeReferencesMatch(targetEpisode, entry.TargetEpisode) {
		return nil
	}
	return entry
}

func (s *Service) findWarmEntryLocked(titleID, userID, settingsScopeKey string, now time.Time) *WarmEntry {
	scopeKey := normalizeEntryScopeKey(settingsScopeKey)
	var newest *WarmEntry
	for _, entry := range s.entries {
		if !warmEntryReusableAt(entry, now) ||
			entry.TitleID != titleID ||
			entry.UserID == userID ||
			normalizeEntryScopeKey(entry.SettingsScopeKey) != scopeKey {
			continue
		}
		if newest == nil || entry.LastRefresh.After(newest.LastRefresh) || entry.LastResolve.After(newest.LastResolve) {
			newest = entry
		}
	}
	return newest
}

func warmEntryReusableAt(entry *WarmEntry, now time.Time) bool {
	return entry != nil &&
		entry.Error == "" &&
		entry.PrequeueID != "" &&
		!now.After(entry.ExpiresAt)
}

// ListAll returns all warm entries (for admin viewer)
func (s *Service) ListAll() []*WarmEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]*WarmEntry, 0, len(s.entries))
	for _, e := range s.entries {
		result = append(result, e)
	}
	return result
}

// load reads persisted warm entries from disk or database
func (s *Service) load() error {
	if s.useDB() {
		rows, err := s.store.Prewarm().List(context.Background())
		if err != nil {
			return fmt.Errorf("load prewarm from db: %w", err)
		}
		s.entries = make(map[string]*WarmEntry, len(rows))
		for _, data := range rows {
			var e WarmEntry
			if err := json.Unmarshal(data, &e); err != nil {
				log.Printf("[prewarm] Warning: failed to unmarshal db entry: %v", err)
				continue
			}
			s.entries[entryKey(e.TitleID, e.UserID, e.SettingsScopeKey)] = &e
		}
		log.Printf("[prewarm] Loaded %d warm entries from database", len(s.entries))
		return nil
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // First run
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", s.path, err)
	}
	defer file.Close()

	var stored []*WarmEntry
	if err := json.NewDecoder(file).Decode(&stored); err != nil {
		return fmt.Errorf("decode %s: %w", s.path, err)
	}

	s.entries = make(map[string]*WarmEntry, len(stored))
	for _, e := range stored {
		s.entries[entryKey(e.TitleID, e.UserID, e.SettingsScopeKey)] = e
	}
	log.Printf("[prewarm] Loaded %d warm entries from disk", len(stored))
	return nil
}

// saveLocked writes warm entries to disk or database atomically. Caller must hold s.mu.
func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	if s.path == "" {
		return nil
	}

	items := make([]*WarmEntry, 0, len(s.entries))
	for _, e := range s.entries {
		items = append(items, e)
	}

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(items); err != nil {
		file.Close()
		os.Remove(tmp)
		return fmt.Errorf("encode: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(tmp)
		return fmt.Errorf("sync: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}
