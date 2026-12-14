package prewarm

import (
	"context"
	"errors"
	"log"
	"math/rand"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

func (s *Service) warmContinueWatchingScope(
	ctx context.Context,
	state models.SeriesWatchState,
	user models.User,
	mediaType string,
	imdbID string,
	targetEpisode *models.EpisodeReference,
	settingsScopeKey string,
	clientID string,
	maxAge time.Duration,
	resolveCount *int,
	result *SyncResult,
) error {
	key := entryKey(state.SeriesID, user.ID, settingsScopeKey)

	s.mu.RLock()
	existing, hasExisting := s.entries[key]
	s.mu.RUnlock()

	if hasExisting && existing.PrequeueID != "" {
		if entry, ok := s.prequeueStore.Get(existing.PrequeueID); ok && prequeueReadyForWarmReuse(entry) {
			// Only reuse the warmed stream if it still targets the current next-up
			// episode. For actively-airing series (e.g. anime with absolute numbering
			// like One Piece) the next-up episode advances while the old stream stays
			// healthy; without this guard the worker would keep the stale episode warm
			// forever and the user would face a cold resolve on open.
			if playback.EpisodeReferencesMatch(targetEpisode, entry.TargetEpisode) {
				expiresAt := s.prequeueExpiry(existing.LastResolve, entry, targetEpisode, state.Year, mediaType)
				s.setPrequeueExpiry(existing.PrequeueID, expiresAt)
				s.mu.Lock()
				if current, ok := s.entries[key]; ok {
					current.Error = ""
					if current.StreamPath == "" {
						current.StreamPath = entry.StreamPath
					}
					if current.ExpiresAt.Before(expiresAt) {
						current.ExpiresAt = expiresAt
					}
					current.LastRefresh = time.Now()
				}
				s.mu.Unlock()
				result.Skipped++
				return nil
			}
			log.Printf("[prewarm] Re-warming %q for user %s scope=%s: next-up episode advanced (warm=%s, next=%s)",
				state.SeriesTitle, user.Name, settingsScopeKey,
				episodeRefLabel(entry.TargetEpisode), episodeRefLabel(targetEpisode))
		} else if existing.Error != "" && time.Now().Before(existing.ExpiresAt) && !transientPrewarmFailureReady(existing, time.Now()) {
			log.Printf("[prewarm] Skipping %q for user %s scope=%s: previous failure retry at %v (%s)",
				state.SeriesTitle, user.Name, settingsScopeKey, existing.ExpiresAt, existing.Error)
			result.Skipped++
			return nil
		} else {
			log.Printf("[prewarm] Re-warming %q for user %s scope=%s: existing prequeue missing track metadata or not ready",
				state.SeriesTitle, user.Name, settingsScopeKey)
		}
	}

	if pqEntry, ok := s.prequeueStore.GetByTitleUserScope(state.SeriesID, user.ID, settingsScopeKey); ok &&
		prequeueReadyForWarmReuse(pqEntry) &&
		playback.EpisodeReferencesMatch(targetEpisode, pqEntry.TargetEpisode) {
		expiresAt := s.prequeueExpiry(pqEntry.CreatedAt, pqEntry, targetEpisode, state.Year, mediaType)
		s.setPrequeueExpiry(pqEntry.ID, expiresAt)
		s.mu.Lock()
		s.entries[key] = &WarmEntry{
			TitleID:          state.SeriesID,
			TitleName:        state.SeriesTitle,
			UserID:           user.ID,
			SettingsScopeKey: settingsScopeKey,
			MediaType:        mediaType,
			Year:             state.Year,
			ImdbID:           imdbID,
			TargetEpisode:    targetEpisode,
			PrequeueID:       pqEntry.ID,
			StreamPath:       pqEntry.StreamPath,
			LastResolve:      pqEntry.CreatedAt,
			LastRefresh:      time.Now(),
			ExpiresAt:        expiresAt,
		}
		s.mu.Unlock()
		log.Printf("[prewarm] Adopted existing prequeue entry %s for %q scope=%s (skipping resolve)", pqEntry.ID, state.SeriesTitle, settingsScopeKey)
		result.Skipped++
		return nil
	}

	if shared := s.findReusableWarmEntry(state.SeriesID, user.ID, settingsScopeKey, targetEpisode); shared != nil {
		if pqEntry, ok := s.prequeueStore.Get(shared.PrequeueID); ok &&
			prequeueReadyForWarmReuse(pqEntry) &&
			playback.EpisodeReferencesMatch(targetEpisode, pqEntry.TargetEpisode) {
			expiresAt := s.prequeueExpiry(shared.LastResolve, pqEntry, targetEpisode, state.Year, mediaType)
			s.setPrequeueExpiry(pqEntry.ID, expiresAt)
			s.mu.Lock()
			s.entries[key] = &WarmEntry{
				TitleID:          state.SeriesID,
				TitleName:        state.SeriesTitle,
				UserID:           user.ID,
				SettingsScopeKey: settingsScopeKey,
				MediaType:        mediaType,
				Year:             state.Year,
				ImdbID:           imdbID,
				TargetEpisode:    targetEpisode,
				PrequeueID:       pqEntry.ID,
				StreamPath:       pqEntry.StreamPath,
				LastResolve:      shared.LastResolve,
				LastRefresh:      time.Now(),
				ExpiresAt:        expiresAt,
			}
			s.mu.Unlock()
			log.Printf("[prewarm] Reused shared warm entry %s for %q user %s scope=%s (source user=%s)",
				pqEntry.ID, state.SeriesTitle, user.Name, settingsScopeKey, shared.UserID)
			result.Skipped++
			return nil
		}
	}

	if *resolveCount > 0 {
		var jitter time.Duration
		if s.jitterFn != nil {
			jitter = s.jitterFn()
		} else {
			jitter = time.Duration(30+rand.Intn(91)) * time.Second
		}
		if jitter > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(jitter):
			}
		}
	}

	log.Printf("[prewarm] Warming: %q (%s) for user %s client=%s scope=%s", state.SeriesTitle, mediaType, user.Name, clientID, settingsScopeKey)
	(*resolveCount)++

	prequeueID, err := s.runWorker(ctx, state.SeriesID, state.SeriesTitle, imdbID, mediaType, state.Year, user.ID, clientID, settingsScopeKey, targetEpisode)
	if errors.Is(err, playback.ErrPrequeueLibraryCopy) {
		// Played from a local library: nothing to warm, and not a failure.
		result.Skipped++
		return nil
	}
	if errors.Is(err, playback.ErrPrequeueInProgress) {
		// A client-initiated prequeue for this title is mid-resolve. Leave it
		// running and record nothing, so the next cycle adopts it once ready.
		log.Printf("[prewarm] Skipping %q for user %s scope=%s: %v", state.SeriesTitle, user.Name, settingsScopeKey, err)
		result.Skipped++
		return nil
	}
	lastResolve := time.Now()

	warmEntry := &WarmEntry{
		TitleID:          state.SeriesID,
		TitleName:        state.SeriesTitle,
		UserID:           user.ID,
		SettingsScopeKey: settingsScopeKey,
		MediaType:        mediaType,
		Year:             state.Year,
		ImdbID:           imdbID,
		TargetEpisode:    targetEpisode,
		PrequeueID:       prequeueID,
		LastResolve:      lastResolve,
		ExpiresAt:        lastResolve.Add(maxAge),
	}

	if err != nil {
		warmEntry.Error = err.Error()
		warmEntry.ExpiresAt = time.Now().Add(prewarmFailureRetryDelay(err, targetEpisode, state.Year, mediaType))
		result.Failed++
		log.Printf("[prewarm] Failed to warm %q for user %s client=%s scope=%s (retry after %v): %v",
			state.SeriesTitle, user.Name, clientID, settingsScopeKey, time.Until(warmEntry.ExpiresAt).Round(time.Minute), err)
	} else {
		if pqEntry, ok := s.prequeueStore.Get(prequeueID); !ok || !prequeueReadyForWarmReuse(pqEntry) {
			warmEntry.Error = "prequeue resolved without reusable preparation metadata"
			warmEntry.PrequeueID = ""
			warmEntry.StreamPath = ""
			warmEntry.ExpiresAt = time.Now().Add(prewarmNoResultsReleaseRetryDelay)
			result.Failed++
			log.Printf("[prewarm] Failed to warm %q for user %s client=%s scope=%s (retry after %v): resolved prequeue %s is not reusable",
				state.SeriesTitle, user.Name, clientID, settingsScopeKey, time.Until(warmEntry.ExpiresAt).Round(time.Minute), prequeueID)
		} else {
			warmEntry.StreamPath = pqEntry.StreamPath
			warmEntry.LastRefresh = time.Now()
			warmEntry.ExpiresAt = s.prequeueExpiry(lastResolve, pqEntry, targetEpisode, state.Year, mediaType)
			s.prequeueStore.Update(prequeueID, func(e *playback.PrequeueEntry) {
				e.ExpiresAt = warmEntry.ExpiresAt
			})
			result.Warmed++
			log.Printf("[prewarm] Warmed: %q for user %s client=%s scope=%s (prequeueID=%s)", state.SeriesTitle, user.Name, clientID, settingsScopeKey, prequeueID)
		}
	}

	s.mu.Lock()
	s.entries[key] = warmEntry
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist after warming %q: %v", state.SeriesTitle, err)
	}
	s.mu.Unlock()
	return nil
}

func (s *Service) setPrequeueExpiry(prequeueID string, expiresAt time.Time) {
	if s.prequeueStore == nil || strings.TrimSpace(prequeueID) == "" || expiresAt.IsZero() {
		return
	}
	s.prequeueStore.Update(prequeueID, func(e *playback.PrequeueEntry) {
		e.ExpiresAt = expiresAt
	})
}

// AdoptEntry registers an ad-hoc prequeue entry with prewarm so it stays alive.
// Called by the prequeue handler after creating an ad-hoc entry.
func (s *Service) AdoptEntry(prequeueID string) {
	s.adhocMu.Lock()
	defer s.adhocMu.Unlock()
	s.adhocEntries[prequeueID] = time.Now()
	log.Printf("[prewarm] Adopted ad-hoc prequeue entry %s", prequeueID)
}

// UpdateFromPrequeue refreshes an existing warm entry after a replacement
// prequeue finishes resolving.
func (s *Service) UpdateFromPrequeue(prequeueID string) {
	if s.prequeueStore == nil {
		return
	}

	pqEntry, ok := s.prequeueStore.Get(prequeueID)
	if !ok || !prequeueReadyForWarmReuse(pqEntry) {
		return
	}

	key := entryKey(pqEntry.TitleID, pqEntry.UserID, pqEntry.SettingsScopeKey)
	adopted := s.isAdoptedPrequeueID(prequeueID)
	s.mu.Lock()
	defer s.mu.Unlock()

	warmEntry, ok := s.entries[key]
	if !ok {
		if !adopted {
			return
		}
		warmEntry = &WarmEntry{
			ExpiresAt: pqEntry.ExpiresAt,
		}
		s.entries[key] = warmEntry
	}

	warmEntry.TitleID = pqEntry.TitleID
	warmEntry.TitleName = pqEntry.TitleName
	warmEntry.UserID = pqEntry.UserID
	warmEntry.SettingsScopeKey = pqEntry.SettingsScopeKey
	warmEntry.MediaType = pqEntry.MediaType
	warmEntry.Year = pqEntry.Year
	warmEntry.TargetEpisode = pqEntry.TargetEpisode
	warmEntry.PrequeueID = pqEntry.ID
	warmEntry.StreamPath = pqEntry.StreamPath
	warmEntry.LastRefresh = time.Now()
	warmEntry.LastResolve = time.Now()
	warmEntry.Error = ""
	if warmEntry.ExpiresAt.IsZero() || pqEntry.ExpiresAt.After(warmEntry.ExpiresAt) {
		warmEntry.ExpiresAt = pqEntry.ExpiresAt
	}

	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist updated warm entry %s: %v", key, err)
	}
	log.Printf("[prewarm] Updated warm entry %s from ready prequeue %s", key, prequeueID)
}

// InvalidatePrequeue puts warm references to a proven-bad prequeue into retry backoff.
func (s *Service) InvalidatePrequeue(prequeueID string) {
	prequeueID = strings.TrimSpace(prequeueID)
	if prequeueID == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	invalidated := 0
	retryAt := time.Now().Add(invalidatedPrequeueRetryDelay)
	for key, entry := range s.entries {
		if entry.PrequeueID != prequeueID {
			continue
		}
		entry.Error = "prequeue invalidated after playback failure"
		entry.PrequeueID = ""
		entry.StreamPath = ""
		entry.LastRefresh = time.Now()
		entry.ExpiresAt = retryAt
		s.entries[key] = entry
		invalidated++
	}

	if invalidated == 0 {
		return
	}

	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to persist invalidation for prequeue %s: %v", prequeueID, err)
	}
	log.Printf("[prewarm] Invalidated %d warm entrie(s) for prequeue %s (retry after %s)", invalidated, prequeueID, retryAt.Format(time.RFC3339))
}

// RestorePrequeueEntries re-creates PrequeueStore entries from persisted warm data.
// Call this after wiring all dependencies and before starting the service.
func (s *Service) RestorePrequeueEntries() {
	if s.prequeueStore == nil {
		log.Printf("[prewarm] RestorePrequeueEntries: no prequeue store set, skipping")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	log.Printf("[prewarm] RestorePrequeueEntries: %d entries loaded from disk (path=%s)", len(s.entries), s.path)

	now := time.Now()
	restored := 0
	removed := 0

	for key, entry := range s.entries {
		// Remove expired entries
		if now.After(entry.ExpiresAt) {
			log.Printf("[prewarm] Removing expired entry: %s (%s) expired=%v", key, entry.TitleName, entry.ExpiresAt)
			delete(s.entries, key)
			removed++
			continue
		}

		// Keep failed entries if their retry TTL hasn't expired yet
		if entry.Error != "" {
			if now.Before(entry.ExpiresAt) {
				log.Printf("[prewarm] Keeping failed entry %s (%s) until retry at %v", key, entry.TitleName, entry.ExpiresAt)
			} else {
				log.Printf("[prewarm] Removing expired failed entry: %s (%s)", key, entry.TitleName)
				delete(s.entries, key)
				removed++
			}
			continue
		}

		// Remove entries with no stream path (incomplete)
		if entry.StreamPath == "" {
			log.Printf("[prewarm] Removing entry with no stream: %s (%s)", key, entry.TitleName)
			delete(s.entries, key)
			removed++
			continue
		}

		// Check if the prequeue store already has a valid entry for this title+user
		// (loaded from prequeue.json which contains full track data)
		if existing, ok := s.prequeueStore.GetByTitleUserScope(entry.TitleID, entry.UserID, entry.SettingsScopeKey); ok && prequeueReadyForWarmReuse(existing) {
			entry.PrequeueID = existing.ID
			restored++
			log.Printf("[prewarm] Reused existing prequeue entry %s for %s (from prequeue.json)", existing.ID, entry.TitleName)
			continue
		}

		// No existing prequeue entry found with full metadata. Keep warm metadata,
		// but force a fresh resolve on next prewarm/details request instead of
		// recreating a title-only ready entry that lacks audio/subtitle tracks.
		entry.PrequeueID = ""
		log.Printf("[prewarm] Deferring restore for %s (%s): missing prequeue entry with tracks, will re-warm",
			key, entry.TitleName)
	}

	if restored > 0 || removed > 0 {
		log.Printf("[prewarm] Restored %d warm entries from disk (%d expired/removed)", restored, removed)
	}
	if err := s.saveLocked(); err != nil {
		log.Printf("[prewarm] Warning: failed to save after restore: %v", err)
	}
}

// Start begins the background URL refresh ticker
func (s *Service) Start(ctx context.Context) {
	s.ctx, s.cancel = context.WithCancel(ctx)

	refreshInterval := s.getRefreshInterval()

	go func() {
		ticker := time.NewTicker(refreshInterval)
		defer ticker.Stop()

		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				if err := s.RefreshURLs(s.ctx); err != nil {
					log.Printf("[prewarm] URL refresh error: %v", err)
				}
			}
		}
	}()

	log.Printf("[prewarm] Background URL refresh started (interval: %v)", refreshInterval)
}

// Stop stops the background refresh
func (s *Service) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
}

// RunOnce performs a legacy-compatible prewarm cycle.
func (s *Service) RunOnce(ctx context.Context) (SyncResult, error) {
	return s.RunOnceWithConfig(ctx, nil)
}
