package history

import (
	"context"
	"fmt"
	"strings"
	"time"

	"novastream/models"
)

func filterRecordingContinueWatchingItems(items []models.SeriesWatchState, recordingTitleSet map[string]struct{}) []models.SeriesWatchState {
	if len(items) == 0 {
		return items
	}

	filtered := make([]models.SeriesWatchState, 0, len(items))
	for _, item := range items {
		if isLiveTVRecordingContinueWatchingItem(item, recordingTitleSet) {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func normaliseRecordingTitleKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func (s *Service) recordingTitleSetForUser(userID string) map[string]struct{} {
	if s.store == nil {
		return nil
	}

	recordings, err := s.store.Recordings().List(context.Background(), models.RecordingListFilter{
		UserID:     userID,
		IncludeAll: true,
	})
	if err != nil || len(recordings) == 0 {
		return nil
	}

	titles := make(map[string]struct{}, len(recordings))
	for _, recording := range recordings {
		if title := normaliseRecordingTitleKey(recording.Title); title != "" {
			titles[title] = struct{}{}
		}
	}
	if len(titles) == 0 {
		return nil
	}
	return titles
}

func (s *Service) GetContinueWatchingRevision(userID string) (string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := continueWatchingRevisionStats{}
	if perUser := s.watchHistory[userID]; perUser != nil {
		stats.watchHistoryCount = len(perUser)
		for _, item := range perUser {
			if item.UpdatedAt.After(stats.watchHistoryUpdated) {
				stats.watchHistoryUpdated = item.UpdatedAt
			}
		}
	}
	if perUser := s.playbackProgress[userID]; perUser != nil {
		stats.playbackProgressCount = len(perUser)
		for _, item := range perUser {
			if item.HiddenFromContinueWatching {
				stats.hiddenCount++
			}
			if item.UpdatedAt.After(stats.playbackUpdated) {
				stats.playbackUpdated = item.UpdatedAt
			}
		}
	}

	return fmt.Sprintf(
		"wh:%d:%d:%x|pp:%d:%d:%d|air:%d",
		stats.watchHistoryCount,
		stats.watchHistoryUpdated.UTC().UnixNano(),
		watchHistoryIdentityRevision(s.watchHistory[userID]),
		stats.playbackProgressCount,
		stats.hiddenCount,
		stats.playbackUpdated.UTC().UnixNano(),
		s.airtimeState.generation,
	), nil
}

func (s *Service) GetWatchHistoryRevision(userID string) (string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	count := 0
	var newest time.Time
	if perUser := s.watchHistory[userID]; perUser != nil {
		count = len(perUser)
		for _, item := range perUser {
			if item.UpdatedAt.After(newest) {
				newest = item.UpdatedAt
			}
		}
	}

	return fmt.Sprintf("wh:%d:%d:%x", count, newest.UTC().UnixNano(), watchHistoryIdentityRevision(s.watchHistory[userID])), nil
}

// ListSeriesStates returns the watch state for ALL series the user has watched,
// including those with no next episode (fully watched).
func (s *Service) ListSeriesStates(userID string) ([]models.SeriesWatchState, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	// Callers (watchlist/shelf enrichment) want the freshest state, so the
	// cache is keyed by the watch state revision: any history/progress
	// mutation, store reload or airtime refinement produces a new revision and
	// forces a rebuild. The TTL is only a safety net for time-dependent inputs.
	s.mu.RLock()
	revision := s.watchStateRevisionLocked(userID)
	cached := s.seriesStatesCache[userID]
	s.mu.RUnlock()
	if cached != nil && cached.revision == revision && time.Now().Before(cached.expiresAt) {
		return cloneSeriesWatchStates(cached.items), nil
	}

	buildKey := fmt.Sprintf("%s\x00%d:%d:%d", userID, revision.user, revision.global, revision.airtime)
	built, err, _ := s.seriesStatesBuilds.Do(buildKey, func() (any, error) {
		items, err := s.buildSeriesStatesFromHistory(context.Background(), userID, false)
		if err != nil {
			return nil, err
		}

		s.mu.Lock()
		// Only cache when nothing changed while building: a concurrent mutation
		// (or an identity repair performed by the build itself) means the result may
		// reflect pre-mutation inputs.
		if s.watchStateRevisionLocked(userID) == revision && s.metadataService != nil {
			if s.seriesStatesCache == nil {
				s.seriesStatesCache = make(map[string]*cachedSeriesStates)
			}
			s.seriesStatesCache[userID] = &cachedSeriesStates{
				revision:  revision,
				items:     cloneSeriesWatchStates(items),
				expiresAt: s.seriesStatesExpiryLocked(userID, time.Now()),
			}
		}
		s.mu.Unlock()
		return items, nil
	})
	if err != nil {
		return nil, err
	}
	// The build result is shared by every caller that joined it.
	items, _ := built.([]models.SeriesWatchState)
	return cloneSeriesWatchStates(items), nil
}

// seriesStatesExpiryLocked returns when a series state cache entry built now
// must expire: the TTL safety net, or earlier if a live heartbeat overlaid on
// playback progress will age out (changing ListPlaybackProgress output without
// a mutation). Callers must hold s.mu.
func (s *Service) seriesStatesExpiryLocked(userID string, now time.Time) time.Time {
	expiresAt := now.Add(seriesStatesCacheTTL)
	for _, progress := range s.activePlaybackProgress[userID] {
		if activeExpiry := progress.UpdatedAt.Add(activeProgressTTL); activeExpiry.After(now) && activeExpiry.Before(expiresAt) {
			expiresAt = activeExpiry
		}
	}
	return expiresAt
}

// cloneSeriesWatchStates deep-copies series watch states so cached results
// cannot be mutated by callers (or vice versa).
func cloneSeriesWatchStates(items []models.SeriesWatchState) []models.SeriesWatchState {
	if items == nil {
		return nil
	}
	out := make([]models.SeriesWatchState, len(items))
	for i, item := range items {
		out[i] = cloneSeriesWatchState(item)
	}
	return out
}

func cloneSeriesWatchState(item models.SeriesWatchState) models.SeriesWatchState {
	if item.BackdropURLs != nil {
		item.BackdropURLs = append([]string(nil), item.BackdropURLs...)
	}
	if item.ExternalIDs != nil {
		ids := make(map[string]string, len(item.ExternalIDs))
		for k, v := range item.ExternalIDs {
			ids[k] = v
		}
		item.ExternalIDs = ids
	}
	item.LastWatched = cloneEpisodeReference(item.LastWatched)
	if item.NextEpisode != nil {
		next := cloneEpisodeReference(*item.NextEpisode)
		item.NextEpisode = &next
	}
	if item.WatchedEpisodes != nil {
		eps := make(map[string]models.EpisodeReference, len(item.WatchedEpisodes))
		for k, v := range item.WatchedEpisodes {
			eps[k] = cloneEpisodeReference(v)
		}
		item.WatchedEpisodes = eps
	}
	if item.Theatrical != nil {
		release := *item.Theatrical
		item.Theatrical = &release
	}
	if item.HomeRelease != nil {
		release := *item.HomeRelease
		item.HomeRelease = &release
	}
	return item
}

func cloneEpisodeReference(ep models.EpisodeReference) models.EpisodeReference {
	if ep.Numbering != nil {
		numbering := *ep.Numbering
		ep.Numbering = &numbering
	}
	if ep.Image != nil {
		image := *ep.Image
		ep.Image = &image
	}
	return ep
}

// buildSeriesStatesFromHistory generates watch state for series from watch history and playback progress.
// If onlyInProgress is true, it only returns series with an available next episode or active progress.
// Prioritizes in-progress episodes (partially watched) over completed episodes.
// Metadata lookups are parallelized for better performance.
func (s *Service) buildSeriesStatesFromHistory(ctx context.Context, userID string, onlyInProgress bool) ([]models.SeriesWatchState, error) {
	return s.buildSeriesStatesWithIdentityRepair(ctx, userID, onlyInProgress, true)
}
