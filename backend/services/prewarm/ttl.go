package prewarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/playback"
)

// syncToDB writes the full in-memory prewarm state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	repo := s.store.Prewarm()

	// Upsert all in-memory entries
	for key, entry := range s.entries {
		data, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("marshal prewarm entry %s: %w", key, err)
		}
		if err := repo.Upsert(ctx, key, entry.TitleID, entry.UserID, data, entry.ExpiresAt); err != nil {
			return fmt.Errorf("upsert prewarm entry %s: %w", key, err)
		}
	}

	// Delete entries from DB that are no longer in memory
	dbRows, err := repo.List(ctx)
	if err != nil {
		return fmt.Errorf("list prewarm from db for cleanup: %w", err)
	}
	memKeys := make(map[string]bool, len(s.entries))
	for key := range s.entries {
		memKeys[key] = true
	}
	for _, data := range dbRows {
		var e WarmEntry
		if err := json.Unmarshal(data, &e); err != nil {
			continue
		}
		key := entryKey(e.TitleID, e.UserID, e.SettingsScopeKey)
		if !memKeys[key] {
			_ = repo.Delete(ctx, key)
		}
	}

	return nil
}

// getRefreshInterval returns the URL refresh interval from config (default: 8 minutes)
func (s *Service) getRefreshInterval() time.Duration {
	if s.configManager != nil {
		settings, err := s.configManager.Load()
		if err == nil {
			for _, task := range settings.ScheduledTasks.Tasks {
				if task.Type == config.ScheduledTaskTypePrewarm {
					if val, ok := task.Config["refreshIntervalMin"]; ok {
						if mins, err := strconv.Atoi(val); err == nil && mins > 0 {
							return time.Duration(mins) * time.Minute
						}
					}
					break
				}
			}
		}
	}
	return 8 * time.Minute
}

// getMaxAge returns how long warm entries stay valid (default: 12 hours)
func (s *Service) getMaxAge() time.Duration {
	if s.configManager != nil {
		settings, err := s.configManager.Load()
		if err == nil {
			for _, task := range settings.ScheduledTasks.Tasks {
				if task.Type == config.ScheduledTaskTypePrewarm {
					if val, ok := task.Config["maxAgeHours"]; ok {
						if hours, err := strconv.Atoi(val); err == nil && hours > 0 {
							return time.Duration(hours) * time.Hour
						}
					}
					break
				}
			}
		}
	}
	return 12 * time.Hour
}

func (s *Service) getStableReResolveInterval() time.Duration {
	days := prewarmStableReResolveDefaultDays
	if s.configManager != nil {
		settings, err := s.configManager.Load()
		if err == nil {
			for _, task := range settings.ScheduledTasks.Tasks {
				if task.Type != config.ScheduledTaskTypePrewarm {
					continue
				}
				if val, ok := task.Config["stableReresolveDays"]; ok {
					if parsed, err := strconv.Atoi(val); err == nil {
						days = parsed
					}
				}
				break
			}
		}
	}
	if days < prewarmStableReResolveMinDays {
		days = prewarmStableReResolveMinDays
	}
	if days > prewarmStableReResolveMaxDays {
		days = prewarmStableReResolveMaxDays
	}
	return time.Duration(days) * 24 * time.Hour
}

func (s *Service) dynamicTTL(titleID string, targetEpisode *models.EpisodeReference, year int, mediaType string) time.Duration {
	if targetEpisode == nil && strings.EqualFold(strings.TrimSpace(mediaType), "movie") {
		if ttl, ok := s.movieDynamicTTL(titleID, year); ok {
			return ttl
		}
	}
	var airDate, airDateTimeUTC string
	if targetEpisode != nil {
		airDate = targetEpisode.AirDate
		airDateTimeUTC = targetEpisode.AirDateTimeUTC
	}
	return playback.DynamicTTLWithStableTTL(airDate, airDateTimeUTC, year, mediaType, s.getStableReResolveInterval())
}

func (s *Service) prequeueExpiry(lastResolve time.Time, entry *playback.PrequeueEntry, targetEpisode *models.EpisodeReference, year int, mediaType string) time.Time {
	if entry != nil {
		if targetEpisode == nil {
			targetEpisode = entry.TargetEpisode
		}
		if year == 0 {
			year = entry.Year
		}
		if strings.TrimSpace(mediaType) == "" {
			mediaType = entry.MediaType
		}
		if lastResolve.IsZero() {
			lastResolve = entry.CreatedAt
		}
	}
	if lastResolve.IsZero() {
		lastResolve = time.Now()
	}
	titleID := ""
	if entry != nil {
		titleID = entry.TitleID
	}
	ttl := s.dynamicTTL(titleID, targetEpisode, year, mediaType)
	if ttl <= 0 {
		ttl = s.getStableReResolveInterval()
	}
	return lastResolve.Add(ttl)
}

// reResolveExpired renews prequeue entries shortly before their dynamic TTL
// expires so cleanup cannot create a cold interval between scheduler cycles.
// Returns the number of entries re-resolved.
func (s *Service) reResolveExpired(ctx context.Context) int {
	if s.prequeueStore == nil || (s.workerFn == nil && s.scopedWorkerFn == nil) {
		return 0
	}

	expired := s.prequeueStore.ListExpiringBefore(time.Now().Add(prewarmRenewalLead))
	if len(expired) == 0 {
		return 0
	}

	reResolved := 0
	for _, entry := range expired {
		select {
		case <-ctx.Done():
			return reResolved
		default:
		}

		log.Printf("[prewarm] Re-resolving expired prequeue %s (%s) for user %s",
			entry.ID, entry.TitleName, entry.UserID)

		var imdbID string
		var targetEpisode *models.EpisodeReference
		if entry.TargetEpisode != nil {
			targetEpisode = entry.TargetEpisode
		}

		key := entryKey(entry.TitleID, entry.UserID, entry.SettingsScopeKey)
		s.mu.RLock()
		if warmEntry := s.entries[key]; warmEntry != nil {
			imdbID = warmEntry.ImdbID
		}
		s.mu.RUnlock()

		// Renew with the same effective preferences as the original entry.
		// A scope restricted to the video a client plays as it is (Avoid Video
		// Transcoding) is renewed under the same restriction: the scope
		// carries it, and it is compared without it.
		var clientID string
		baseScopeKey := playback.WithoutCopyVideoScope(entry.SettingsScopeKey)
		if s.clientsSvc != nil && baseScopeKey != s.scopeKey(entry.UserID, "", entry.TitleID) {
			for _, client := range s.clientsSvc.ListByUser(entry.UserID) {
				if s.scopeKey(entry.UserID, client.ID, entry.TitleID) == baseScopeKey {
					clientID = client.ID
					break
				}
			}
			if clientID == "" {
				log.Printf("[prewarm] Skipping renewal of %s: settings scope no longer matches a client", entry.ID)
				continue
			}
		}
		newPqID, err := s.runWorker(ctx, entry.TitleID, entry.TitleName, imdbID, entry.MediaType, entry.Year, entry.UserID, clientID, entry.SettingsScopeKey, targetEpisode)
		if errors.Is(err, playback.ErrPrequeueLibraryCopy) {
			continue // a local library has it now: playing it opens the file
		}
		if err != nil {
			log.Printf("[prewarm] Re-resolve failed for %s (%s): %v", entry.ID, entry.TitleName, err)
			continue
		}
		lastResolve := time.Now()
		if pqEntry, ok := s.prequeueStore.Get(newPqID); ok {
			expiresAt := s.prequeueExpiry(lastResolve, pqEntry, targetEpisode, entry.Year, entry.MediaType)
			s.prequeueStore.Update(newPqID, func(e *playback.PrequeueEntry) {
				e.ExpiresAt = expiresAt
			})
		}

		// Update warm entry if we have one
		s.mu.Lock()
		if warmEntry, ok := s.entries[key]; ok {
			warmEntry.PrequeueID = newPqID
			warmEntry.LastResolve = lastResolve
			warmEntry.Error = ""
			if pqEntry, ok := s.prequeueStore.Get(newPqID); ok {
				warmEntry.StreamPath = pqEntry.StreamPath
				warmEntry.LastRefresh = time.Now()
				warmEntry.ExpiresAt = s.prequeueExpiry(lastResolve, pqEntry, targetEpisode, entry.Year, entry.MediaType)
			}
		}
		s.mu.Unlock()

		reResolved++
		log.Printf("[prewarm] Re-resolved %s → %s", entry.ID, newPqID)
	}

	if reResolved > 0 {
		s.mu.Lock()
		if err := s.saveLocked(); err != nil {
			log.Printf("[prewarm] Warning: failed to persist after re-resolve: %v", err)
		}
		s.mu.Unlock()
	}

	return reResolved
}

// pruneAdhocEntries removes ad-hoc entries older than 24h that aren't in continue watching.
// Returns the number pruned.
func (s *Service) pruneAdhocEntries(activeKeys map[string]bool) int {
	s.adhocMu.Lock()
	defer s.adhocMu.Unlock()

	now := time.Now()
	pruned := 0
	const adhocMaxAge = 24 * time.Hour

	for pqID, adoptedAt := range s.adhocEntries {
		if now.Sub(adoptedAt) < adhocMaxAge {
			continue
		}

		// Check if this prequeue entry's title+user is in continue watching
		if pqEntry, ok := s.prequeueStore.Get(pqID); ok {
			key := entryKey(pqEntry.TitleID, pqEntry.UserID)
			if activeKeys[key] {
				continue // In continue watching, keep it
			}
		}

		delete(s.adhocEntries, pqID)
		pruned++
		log.Printf("[prewarm] Pruned ad-hoc entry %s (adopted %v ago)", pqID, now.Sub(adoptedAt).Round(time.Minute))
	}

	return pruned
}

// isAdoptedEntry checks if a warm entry corresponds to an adopted ad-hoc prequeue.
func (s *Service) isAdoptedEntry(entry *WarmEntry) bool {
	if entry == nil || entry.PrequeueID == "" {
		return false
	}
	return s.isAdoptedPrequeueID(entry.PrequeueID)
}

func (s *Service) isAdoptedPrequeueID(prequeueID string) bool {
	s.adhocMu.RLock()
	defer s.adhocMu.RUnlock()
	_, adopted := s.adhocEntries[prequeueID]
	return adopted
}

// isExternalStreamURL reports whether a stream path is a pre-resolved external
// HTTP(S) URL (e.g. AIOStreams/Comet proxy links) rather than a debrid/webdav path.
func isExternalStreamURL(streamPath string) bool {
	p := strings.TrimSpace(streamPath)
	return strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://")
}

// isAllDebridStreamPath reports whether a stream path is served by AllDebrid.
func isAllDebridStreamPath(streamPath string) bool {
	p := strings.ToLower(strings.TrimSpace(streamPath))
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimPrefix(p, "webdav/")
	return strings.HasPrefix(p, "debrid/alldebrid/")
}

func entryKey(titleID, userID string, settingsScopeKey ...string) string {
	if len(settingsScopeKey) > 0 {
		return titleID + ":" + userID + ":" + normalizeEntryScopeKey(settingsScopeKey[0])
	}
	return titleID + ":" + userID + ":" + playback.DefaultPrequeueSettingsScopeKey
}

func normalizeEntryScopeKey(scopeKey string) string {
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" {
		return playback.DefaultPrequeueSettingsScopeKey
	}
	return scopeKey
}

// episodeRefLabel renders an episode reference for logging.
func episodeRefLabel(ep *models.EpisodeReference) string {
	if ep == nil {
		return "none"
	}
	if ep.AbsoluteEpisodeNumber > 0 {
		return fmt.Sprintf("S%02dE%02d(abs%d)", ep.SeasonNumber, ep.EpisodeNumber, ep.AbsoluteEpisodeNumber)
	}
	return fmt.Sprintf("S%02dE%02d", ep.SeasonNumber, ep.EpisodeNumber)
}

func targetEpisodeAirDate(ep *models.EpisodeReference) string {
	if ep == nil {
		return ""
	}
	return ep.AirDate
}

func targetEpisodeAirDateTimeUTC(ep *models.EpisodeReference) string {
	if ep == nil {
		return ""
	}
	return ep.AirDateTimeUTC
}

func prewarmFailureRetryDelay(err error, targetEpisode *models.EpisodeReference, year int, mediaType string) time.Duration {
	return prewarmFailureRetryDelayAt(err, targetEpisode, year, mediaType, time.Now())
}

func prewarmFailureRetryDelayAt(err error, targetEpisode *models.EpisodeReference, year int, mediaType string, now time.Time) time.Duration {
	if isTransientPrewarmFailure(err) {
		return prewarmTransientFailureRetryDelay
	}
	baseTTL := playback.DynamicTTL(
		targetEpisodeAirDate(targetEpisode),
		targetEpisodeAirDateTimeUTC(targetEpisode),
		year,
		mediaType,
	)
	if err == nil || !isNoResultsPrewarmFailure(err) || targetEpisode == nil {
		return baseTTL
	}

	if retry, ok := noResultsRetryFromAirDateTime(targetEpisode.AirDateTimeUTC, now); ok {
		return retry
	}
	if retry, ok := noResultsRetryFromAirDate(targetEpisode.AirDate, now); ok {
		return retry
	}
	if targetEpisode.AirDate == "" && targetEpisode.AirDateTimeUTC == "" && year >= now.Year() && strings.EqualFold(mediaType, "series") {
		return prewarmNoResultsCurrentYearRetryDelay
	}
	return baseTTL
}

func isTransientPrewarmFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	errText := strings.ToLower(err.Error())
	return strings.Contains(errText, "cancelled") ||
		strings.Contains(errText, "canceled") ||
		strings.Contains(errText, "deadline exceeded") ||
		strings.Contains(errText, "timed out") ||
		strings.Contains(errText, "timeout")
}

func transientPrewarmFailureReady(entry *WarmEntry, now time.Time) bool {
	if entry == nil || !isTransientPrewarmFailure(errors.New(entry.Error)) {
		return false
	}
	return entry.LastResolve.IsZero() || !now.Before(entry.LastResolve.Add(prewarmTransientFailureRetryDelay))
}

func isNoResultsPrewarmFailure(err error) bool {
	errText := strings.ToLower(err.Error())
	return strings.Contains(errText, "no results found") || strings.Contains(errText, "no results")
}

func noResultsRetryFromAirDateTime(airDateTimeUTC string, now time.Time) (time.Duration, bool) {
	if strings.TrimSpace(airDateTimeUTC) == "" {
		return 0, false
	}
	airTime, err := time.Parse(time.RFC3339, airDateTimeUTC)
	if err != nil {
		return 0, false
	}
	untilAir := airTime.Sub(now.UTC())
	if untilAir <= 24*time.Hour && untilAir > time.Hour {
		return prewarmNoResultsUpcomingRetryDelay, true
	}
	if untilAir <= time.Hour && untilAir >= -24*time.Hour {
		return prewarmNoResultsReleaseRetryDelay, true
	}
	return 0, false
}

func noResultsRetryFromAirDate(airDate string, now time.Time) (time.Duration, bool) {
	if strings.TrimSpace(airDate) == "" {
		return 0, false
	}
	airDay, err := time.Parse("2006-01-02", airDate)
	if err != nil {
		return 0, false
	}
	nowUTC := now.UTC()
	today := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	days := int(airDay.Sub(today).Hours() / 24)
	switch days {
	case -1, 0:
		return prewarmNoResultsReleaseRetryDelay, true
	case 1:
		return prewarmNoResultsUpcomingRetryDelay, true
	default:
		return 0, false
	}
}
