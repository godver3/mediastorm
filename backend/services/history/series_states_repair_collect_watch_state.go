package history

import (
	"strings"
	"time"

	"novastream/models"
)

func (sb *seriesStateBuild) collectWatchState() (done bool) {
	sb.s.mu.RLock()
	metadataSvc := sb.s.metadataService
	sb.s.mu.RUnlock()

	if metadataSvc == nil {
		// Metadata service not available, return empty list
		sb.ret0, sb.ret1 = []models.SeriesWatchState{}, nil
		return true
	}

	// Get playback progress for in-progress items
	var err error
	sb.progressItems, err = sb.s.ListPlaybackProgress(sb.userID)
	if err != nil {
		sb.ret0, sb.ret1 = nil, err
		return true
	}

	// Get all watch history items
	items, err := sb.s.ListWatchHistory(sb.userID)
	if err != nil {
		sb.ret0, sb.ret1 = nil, err
		return true
	}

	// Build a canonical series ID map to merge series that share external IDs
	// (e.g., player uses "tvdb:series:353546" while Trakt sync uses "tmdb:tv:82728" for the same show)
	// This must happen before any grouping by seriesID.
	canonicalSeriesID := buildCanonicalSeriesIDMap(items, sb.progressItems)

	// Global watched-episode index keyed by provider-scoped tokens
	// ("tvdb:371980:s01e01"). Series groups that share no stored external IDs
	// (tmdb-only progress vs tvdb-only history for the same show) can't be
	// merged by the canonical map above; this index lets the per-series pass
	// recognise — via its metadata-enriched IDs — that an in-progress episode
	// was already watched under the other provider's rows.
	sb.watchedEpisodeProviderTokens = make(map[string]time.Time)
	for _, item := range items {
		if item.MediaType != "episode" || !item.Watched || item.EpisodeNumber <= 0 {
			continue
		}
		for idType, idValue := range canonicalSeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs) {
			if idValue == "" {
				continue
			}
			token := idType + ":" + strings.ToLower(idValue) + ":" + episodeKey(item.SeasonNumber, item.EpisodeNumber)
			if at := watchHistoryActivityTime(item); at.After(sb.watchedEpisodeProviderTokens[token]) {
				sb.watchedEpisodeProviderTokens[token] = at
			}
		}
	}

	for _, prog := range sb.progressItems {
		if !prog.HiddenFromContinueWatching {
			continue
		}
		sb.hiddenMarkers = append(sb.hiddenMarkers, hiddenMarkerInfo{
			mediaType:   prog.MediaType,
			seriesID:    prog.SeriesID,
			itemID:      prog.ItemID,
			externalIDs: prog.ExternalIDs,
			updatedAt:   prog.UpdatedAt,
		})
	}

	// Track the newest hidden marker per series. A marker only suppresses activity
	// at or before the hide time; playback that happened later must make the
	// series visible again even if a legacy/stale marker row survived persistence.
	hiddenSeriesAt := make(map[string]time.Time)
	markHidden := func(seriesID string, hiddenAt time.Time) {
		seriesID = resolveCanonicalID(canonicalSeriesID, seriesID)
		if seriesID == "" {
			return
		}
		if existing, ok := hiddenSeriesAt[seriesID]; !ok || hiddenAt.After(existing) {
			hiddenSeriesAt[seriesID] = hiddenAt
		}
	}
	for _, prog := range sb.progressItems {
		if prog.HiddenFromContinueWatching {
			// Add both the itemID (for movies) and seriesID (for episodes)
			if prog.ItemID != "" {
				markHidden(prog.ItemID, prog.UpdatedAt)
			}
			if prog.SeriesID != "" {
				markHidden(prog.SeriesID, prog.UpdatedAt)
			}
			// Also extract series ID from episode itemId (format: "tvdb:series:12345:S01E01")
			// This handles cases where seriesId wasn't stored but can be inferred
			if prog.MediaType == "episode" || (prog.SeasonNumber > 0 && prog.EpisodeNumber > 0) {
				parts := strings.Split(prog.ItemID, ":")
				// Look for :S pattern to find where episode info starts
				for i := len(parts) - 1; i >= 0; i-- {
					if strings.HasPrefix(parts[i], "S") && len(parts[i]) > 1 {
						inferredSeriesID := strings.Join(parts[:i], ":")
						if inferredSeriesID != "" {
							markHidden(inferredSeriesID, prog.UpdatedAt)
						}
						break
					}
				}
			}
		}
	}
	// Map of seriesID -> in-progress episode (0-90% watched)
	// Note: Check both MediaType=="episode" AND presence of season/episode numbers
	// (in case mediaType wasn't properly set but it has episode data)
	sb.inProgressBySeriesCache = make(map[string]*models.PlaybackProgress)
	for i := range sb.progressItems {
		prog := &sb.progressItems[i]

		// Skip hidden items
		if prog.HiddenFromContinueWatching {
			continue
		}
		if isSeriesLevelPlaybackMarker(*prog) {
			continue
		}
		// Untagged library media (home videos / no TVDB/IMDB/TMDB) must not
		// enter continue watching — same policy as live TV.
		if isUntaggedMediaProgress(*prog) {
			continue
		}

		isEpisode := prog.MediaType == "episode" || (prog.SeasonNumber > 0 && prog.EpisodeNumber > 0)

		// Try to infer series ID if missing (from itemId or external IDs)
		seriesID := prog.SeriesID
		if seriesID == "" && isEpisode {
			// Try to extract from itemId (format: "seriesId:S01E02")
			parts := strings.Split(prog.ItemID, ":")
			if len(parts) >= 2 && strings.HasPrefix(parts[len(parts)-1], "S") {
				// ItemId is like "tvdb:123:S01E02", extract everything before the :S pattern
				for i := len(parts) - 1; i >= 0; i-- {
					if strings.HasPrefix(parts[i], "S") && len(parts[i]) > 1 {
						seriesID = strings.Join(parts[:i], ":")
						break
					}
				}
			} else {
				// ItemId might just be the series ID
				seriesID = prog.ItemID
			}
		}

		// Resolve to canonical ID so player and Trakt entries merge
		seriesID = resolveCanonicalID(canonicalSeriesID, seriesID)

		hiddenAt, hidden := hiddenSeriesAt[seriesID]
		if isEpisode && seriesID != "" && prog.PercentWatched < 90 && (!hidden || prog.UpdatedAt.After(hiddenAt)) {
			// Keep the most recently updated in-progress episode per series
			existing := sb.inProgressBySeriesCache[seriesID]
			if existing == nil || prog.UpdatedAt.After(existing.UpdatedAt) {
				// Store with inferred seriesID if it was missing
				if prog.SeriesID == "" {
					prog.SeriesID = seriesID
				}
				sb.inProgressBySeriesCache[seriesID] = prog
			}
		}
	}
	// Filter to watched episodes from the past 365 days
	cutoffDate := time.Now().UTC().AddDate(-1, 0, 0) // 365 days ago
	sb.seriesEpisodes = make(map[string][]models.WatchHistoryItem)
	// Every watched episode regardless of age. The 365-day window above only
	// decides which series surface on continue watching; episode counts must
	// span the whole history or a show watched over several years reports its
	// older seasons as unwatched.
	sb.seriesLifetimeEpisodes = make(map[string][]models.WatchHistoryItem)
	sb.seriesLifetimeUnwatched = make(map[string][]models.WatchHistoryItem)
	sb.seriesHistory = make(map[string][]models.WatchHistoryItem)
	sb.seriesActivityAt = make(map[string]time.Time)
	sb.seriesInfo = make(map[string]models.WatchHistoryItem) // Track series metadata
	corruptedUnwatchedBySeries := make(map[string][]models.WatchHistoryItem)
	sb.promotedCorruptedGapsBySeries = make(map[string]map[string]struct{})
	watchedEpisodeSetBySeries := make(map[string]map[string]struct{})
	furthestWatchedBySeries := make(map[string]episodePosition)

	for _, item := range items {
		if item.MediaType == "episode" && item.SeriesID != "" {
			resolvedID := resolveCanonicalID(canonicalSeriesID, item.SeriesID)
			// Skip a series only when its hide marker is at least as recent as
			// this history activity. Newer viewing must supersede the marker.
			if hiddenAt, hidden := hiddenSeriesAt[resolvedID]; hidden && !watchHistoryActivityTime(item).After(hiddenAt) {
				continue
			}
			activityAt := watchHistoryActivityTime(item)
			if activityAt.After(cutoffDate) {
				sb.seriesHistory[resolvedID] = append(sb.seriesHistory[resolvedID], item)
				if activityAt.After(sb.seriesActivityAt[resolvedID]) {
					sb.seriesActivityAt[resolvedID] = activityAt
				}
			}
			if hasContradictorySeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs) && !item.Watched {
				corruptedUnwatchedBySeries[resolvedID] = append(corruptedUnwatchedBySeries[resolvedID], item)
				continue
			}
			if item.Watched {
				sb.seriesLifetimeEpisodes[resolvedID] = append(sb.seriesLifetimeEpisodes[resolvedID], item)
			} else {
				sb.seriesLifetimeUnwatched[resolvedID] = append(sb.seriesLifetimeUnwatched[resolvedID], item)
			}
			if item.Watched && item.WatchedAt.After(cutoffDate) {
				sb.seriesEpisodes[resolvedID] = append(sb.seriesEpisodes[resolvedID], item)
				if watchedEpisodeSetBySeries[resolvedID] == nil {
					watchedEpisodeSetBySeries[resolvedID] = make(map[string]struct{})
				}
				watchedEpisodeSetBySeries[resolvedID][episodeKey(item.SeasonNumber, item.EpisodeNumber)] = struct{}{}
				furthest := furthestWatchedBySeries[resolvedID]
				if furthest.season == 0 || compareEpisodeOrder(item.SeasonNumber, item.EpisodeNumber, furthest.season, furthest.episode) > 0 {
					furthestWatchedBySeries[resolvedID] = episodePosition{season: item.SeasonNumber, episode: item.EpisodeNumber}
				}
				if _, exists := sb.seriesInfo[resolvedID]; !exists {
					sb.seriesInfo[resolvedID] = item
				}
			}
		}
	}

	for seriesID, corruptedItems := range corruptedUnwatchedBySeries {
		furthest := furthestWatchedBySeries[seriesID]
		if furthest.season == 0 {
			continue
		}
		for _, item := range corruptedItems {
			if compareEpisodeOrder(item.SeasonNumber, item.EpisodeNumber, furthest.season, furthest.episode) > 0 {
				continue
			}
			key := episodeKey(item.SeasonNumber, item.EpisodeNumber)
			if _, exists := watchedEpisodeSetBySeries[seriesID][key]; exists {
				continue
			}
			item.Watched = true
			if item.WatchedAt.IsZero() {
				item.WatchedAt = watchHistoryActivityTime(item)
			}
			sb.seriesEpisodes[seriesID] = append(sb.seriesEpisodes[seriesID], item)
			if sb.promotedCorruptedGapsBySeries[seriesID] == nil {
				sb.promotedCorruptedGapsBySeries[seriesID] = make(map[string]struct{})
			}
			sb.promotedCorruptedGapsBySeries[seriesID][key] = struct{}{}
			watchedEpisodeSetBySeries[seriesID][key] = struct{}{}
			if _, exists := sb.seriesInfo[seriesID]; !exists {
				sb.seriesInfo[seriesID] = item
			}
		}
	}

	// Series last watched outside the 365-day window still belong on continue
	// watching when a new season has aired since; the per-series pass checks that.
	sb.returningSeries = make(map[string]bool)
	sb.recentCutoff = cutoffDate
	if sb.onlyInProgress {
		for seriesID, item := range returningSeriesCandidates(sb.seriesLifetimeEpisodes, sb.seriesInfo, cutoffDate) {
			sb.seriesInfo[seriesID] = item
			sb.seriesEpisodes[seriesID] = sb.seriesLifetimeEpisodes[seriesID]
			sb.returningSeries[seriesID] = true
		}
	}
	sb.addRewatchedSeries(cutoffDate)
	return false
}
