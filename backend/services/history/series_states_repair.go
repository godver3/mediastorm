package history

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

func (s *Service) buildSeriesStatesWithIdentityRepair(ctx context.Context, userID string, onlyInProgress, allowRepair bool) ([]models.SeriesWatchState, error) {
	s.mu.RLock()
	metadataSvc := s.metadataService
	s.mu.RUnlock()

	if metadataSvc == nil {
		// Metadata service not available, return empty list
		return []models.SeriesWatchState{}, nil
	}

	// Get playback progress for in-progress items
	progressItems, err := s.ListPlaybackProgress(userID)
	if err != nil {
		return nil, err
	}

	// Get all watch history items
	items, err := s.ListWatchHistory(userID)
	if err != nil {
		return nil, err
	}

	// Build a canonical series ID map to merge series that share external IDs
	// (e.g., player uses "tvdb:series:353546" while Trakt sync uses "tmdb:tv:82728" for the same show)
	// This must happen before any grouping by seriesID.
	canonicalSeriesID := buildCanonicalSeriesIDMap(items, progressItems)

	// Global watched-episode index keyed by provider-scoped tokens
	// ("tvdb:371980:s01e01"). Series groups that share no stored external IDs
	// (tmdb-only progress vs tvdb-only history for the same show) can't be
	// merged by the canonical map above; this index lets the per-series pass
	// recognise — via its metadata-enriched IDs — that an in-progress episode
	// was already watched under the other provider's rows.
	watchedEpisodeProviderTokens := make(map[string]time.Time)
	for _, item := range items {
		if item.MediaType != "episode" || !item.Watched || item.EpisodeNumber <= 0 {
			continue
		}
		for idType, idValue := range canonicalSeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs) {
			if idValue == "" {
				continue
			}
			token := idType + ":" + strings.ToLower(idValue) + ":" + episodeKey(item.SeasonNumber, item.EpisodeNumber)
			if at := watchHistoryActivityTime(item); at.After(watchedEpisodeProviderTokens[token]) {
				watchedEpisodeProviderTokens[token] = at
			}
		}
	}

	// Collect hidden markers for the late suppression pass below. Early
	// suppression (hiddenSeriesIDs) only catches rows the canonical map can
	// link; once states are metadata-enriched we can also suppress groups that
	// match a marker only through metadata external IDs.
	type hiddenMarkerInfo struct {
		mediaType   string
		seriesID    string
		itemID      string
		externalIDs map[string]string
		updatedAt   time.Time
	}
	var hiddenMarkers []hiddenMarkerInfo
	for _, prog := range progressItems {
		if !prog.HiddenFromContinueWatching {
			continue
		}
		hiddenMarkers = append(hiddenMarkers, hiddenMarkerInfo{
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
	for _, prog := range progressItems {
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
	inProgressBySeriesCache := make(map[string]*models.PlaybackProgress)
	for i := range progressItems {
		prog := &progressItems[i]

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
			existing := inProgressBySeriesCache[seriesID]
			if existing == nil || prog.UpdatedAt.After(existing.UpdatedAt) {
				// Store with inferred seriesID if it was missing
				if prog.SeriesID == "" {
					prog.SeriesID = seriesID
				}
				inProgressBySeriesCache[seriesID] = prog
			}
		}
	}
	// Filter to watched episodes from the past 365 days
	cutoffDate := time.Now().UTC().AddDate(-1, 0, 0) // 365 days ago
	seriesEpisodes := make(map[string][]models.WatchHistoryItem)
	// Every watched episode regardless of age. The 365-day window above only
	// decides which series surface on continue watching; episode counts must
	// span the whole history or a show watched over several years reports its
	// older seasons as unwatched.
	seriesLifetimeEpisodes := make(map[string][]models.WatchHistoryItem)
	seriesLifetimeUnwatched := make(map[string][]models.WatchHistoryItem)
	seriesHistory := make(map[string][]models.WatchHistoryItem)
	seriesActivityAt := make(map[string]time.Time)
	seriesInfo := make(map[string]models.WatchHistoryItem) // Track series metadata
	corruptedUnwatchedBySeries := make(map[string][]models.WatchHistoryItem)
	promotedCorruptedGapsBySeries := make(map[string]map[string]struct{})
	watchedEpisodeSetBySeries := make(map[string]map[string]struct{})
	type episodePosition struct {
		season  int
		episode int
	}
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
				seriesHistory[resolvedID] = append(seriesHistory[resolvedID], item)
				if activityAt.After(seriesActivityAt[resolvedID]) {
					seriesActivityAt[resolvedID] = activityAt
				}
			}
			if hasContradictorySeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs) && !item.Watched {
				corruptedUnwatchedBySeries[resolvedID] = append(corruptedUnwatchedBySeries[resolvedID], item)
				continue
			}
			if item.Watched {
				seriesLifetimeEpisodes[resolvedID] = append(seriesLifetimeEpisodes[resolvedID], item)
			} else {
				seriesLifetimeUnwatched[resolvedID] = append(seriesLifetimeUnwatched[resolvedID], item)
			}
			if item.Watched && item.WatchedAt.After(cutoffDate) {
				seriesEpisodes[resolvedID] = append(seriesEpisodes[resolvedID], item)
				if watchedEpisodeSetBySeries[resolvedID] == nil {
					watchedEpisodeSetBySeries[resolvedID] = make(map[string]struct{})
				}
				watchedEpisodeSetBySeries[resolvedID][episodeKey(item.SeasonNumber, item.EpisodeNumber)] = struct{}{}
				furthest := furthestWatchedBySeries[resolvedID]
				if furthest.season == 0 || compareEpisodeOrder(item.SeasonNumber, item.EpisodeNumber, furthest.season, furthest.episode) > 0 {
					furthestWatchedBySeries[resolvedID] = episodePosition{season: item.SeasonNumber, episode: item.EpisodeNumber}
				}
				if _, exists := seriesInfo[resolvedID]; !exists {
					seriesInfo[resolvedID] = item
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
			seriesEpisodes[seriesID] = append(seriesEpisodes[seriesID], item)
			if promotedCorruptedGapsBySeries[seriesID] == nil {
				promotedCorruptedGapsBySeries[seriesID] = make(map[string]struct{})
			}
			promotedCorruptedGapsBySeries[seriesID][key] = struct{}{}
			watchedEpisodeSetBySeries[seriesID][key] = struct{}{}
			if _, exists := seriesInfo[seriesID]; !exists {
				seriesInfo[seriesID] = item
			}
		}
	}

	// Series last watched outside the 365-day window still belong on continue
	// watching when a new season has aired since; the per-series pass checks that.
	returningSeries := make(map[string]bool)
	if onlyInProgress {
		for seriesID, item := range returningSeriesCandidates(seriesLifetimeEpisodes, seriesInfo, cutoffDate) {
			seriesInfo[seriesID] = item
			seriesEpisodes[seriesID] = seriesLifetimeEpisodes[seriesID]
			returningSeries[seriesID] = true
		}
	}

	// Also consider series with only in-progress items (no completed episodes).
	// Without other watch history, a below-floor episode is a sample rather than
	// a started show, so it doesn't put the series on continue watching.
	for seriesID, prog := range inProgressBySeriesCache {
		if _, exists := seriesInfo[seriesID]; exists {
			continue
		}
		if !MeetsResumeFloor(prog.Position, prog.PercentWatched) {
			delete(inProgressBySeriesCache, seriesID)
			continue
		}
		if prog.SeriesName != "" {
			// Create a minimal watch history item for metadata purposes
			seriesInfo[seriesID] = models.WatchHistoryItem{
				SeriesID:      prog.SeriesID,
				SeriesName:    prog.SeriesName,
				ExternalIDs:   prog.ExternalIDs,
				Year:          prog.Year,
				SeasonNumber:  prog.SeasonNumber,
				EpisodeNumber: prog.EpisodeNumber,
			}
		}
	}

	recordingTitleSet := s.recordingTitleSetForUser(userID)

	// Collect movies that need processing (filter out <5% watched and hidden)
	var moviesToProcess []*models.PlaybackProgress
	for i := range progressItems {
		prog := &progressItems[i]

		// Skip hidden movies
		if prog.HiddenFromContinueWatching {
			continue
		}
		if isLiveTVRecordingProgress(*prog) {
			continue
		}
		if isLegacyRecordingTitleProgress(*prog, recordingTitleSet) {
			continue
		}
		// Home videos / unmatched library files without catalog IDs must not
		// appear on continue watching (and must not be name/ID-collided into
		// unrelated TMDB/TVDB titles).
		if isUntaggedMediaProgress(*prog) {
			continue
		}

		// Only include movies past the resume floor and under 90% (resume
		// watching); anything shorter likely wasn't really started.
		if prog.MediaType == "movie" && MeetsResumeFloor(prog.Position, prog.PercentWatched) && prog.PercentWatched < 90 {
			moviesToProcess = append(moviesToProcess, prog)
		}
	}

	// === PARALLEL METADATA LOOKUPS ===
	// Use a semaphore to limit concurrent metadata requests
	const maxConcurrent = 10
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	var mu sync.Mutex

	// Results will be collected here
	var continueWatching []models.SeriesWatchState
	var identityRepairs []episodeSeriesIdentityRepair
	var repairLookups sync.Map

	// Process series in parallel
	type seriesTask struct {
		seriesID   string
		info       models.WatchHistoryItem
		episodes   []models.WatchHistoryItem
		lifetime   []models.WatchHistoryItem
		unwatched  []models.WatchHistoryItem
		history    []models.WatchHistoryItem
		activityAt time.Time
		inProgress *models.PlaybackProgress
		promoted   map[string]struct{}
		returning  bool
	}

	var seriesTasks []seriesTask
	for seriesID := range seriesInfo {
		seriesTasks = append(seriesTasks, seriesTask{
			seriesID:   seriesID,
			info:       seriesInfo[seriesID],
			episodes:   seriesEpisodes[seriesID],
			lifetime:   seriesLifetimeEpisodes[seriesID],
			unwatched:  seriesLifetimeUnwatched[seriesID],
			history:    seriesHistory[seriesID],
			activityAt: seriesActivityAt[seriesID],
			inProgress: inProgressBySeriesCache[seriesID],
			promoted:   promotedCorruptedGapsBySeries[seriesID],
			returning:  returningSeries[seriesID],
		})
	}

	for _, task := range seriesTasks {
		wg.Add(1)
		go func(t seriesTask) {
			defer wg.Done()

			// Acquire semaphore
			sem <- struct{}{}
			defer func() { <-sem }()

			var state models.SeriesWatchState
			var nextEpisode *models.EpisodeReference

			// Fetch series metadata once (cached) so the in-progress reconciliation,
			// next-episode lookup, and enrichment below can all reuse it.
			seriesDetails, seriesErr := s.getSeriesMetadataWithCache(ctx, t.seriesID, t.info.SeriesName, t.info.ExternalIDs)
			if allowRepair {
				repairDetails := seriesDetails
				if seriesErr != nil && strings.TrimSpace(t.info.SeriesName) != "" {
					// A legacy Plex import can contain an episode ID in the series
					// slot. Search by name only to obtain a candidate, then require
					// an exact episode-provider ID match before changing history.
					name := normalizeSeriesName(t.info.SeriesName)
					entry, _ := repairLookups.LoadOrStore(strings.ToLower(name), &episodeSeriesRepairLookup{})
					lookup := entry.(*episodeSeriesRepairLookup)
					lookup.once.Do(func() { lookup.details = s.getEpisodeSeriesRepairMetadata(ctx, name) })
					repairDetails = lookup.details
				}
				for _, item := range t.history {
					if repaired, ok := repairEpisodeSeriesIdentity(item, repairDetails); ok {
						mu.Lock()
						identityRepairs = append(identityRepairs, episodeSeriesIdentityRepair{before: item, after: repaired})
						mu.Unlock()
					}
				}
			}
			if t.returning && (seriesErr != nil || !seriesMayReturn(seriesDetails)) {
				return
			}
			numbering := newEpisodeNumberingIndex(seriesDetails)
			t.episodes = watchedEpisodesAfterManualUnwatch(t.episodes, t.history, numbering)
			lifetimeWatchedCount := countLifetimeWatchedEpisodes(
				watchedEpisodesAfterManualUnwatch(t.lifetime, t.unwatched, numbering), t.episodes, t.promoted, numbering,
				releasedEpisodeSet(seriesDetails))

			// Priority 1: In-progress episode (resume watching)
			// Skip if the in-progress episode is already marked as watched in history
			// (e.g. Trakt sync marked it complete while stale playback progress remains),
			// or if it points behind the furthest watched episode and is not newer than
			// the latest watch-history activity for the series.
			inProgressAlreadyWatched := false
			inProgressStaleBehindLatestWatched := false
			// The watched event that made the in-progress entry count as watched.
			var inProgressWatchedAt time.Time
			if t.inProgress != nil {
				// Reconcile absolute episode numbering before comparing against watch
				// history so a finished episode recorded under its absolute number
				// (e.g. One Piece S23E1163) is recognised as the season-relative entry
				// already in history (S23E08) instead of resurfacing as "next up".
				inProgressSeason, inProgressEpisode := numbering.canonical(t.inProgress.SeasonNumber, t.inProgress.EpisodeNumber)
				var latestWatchedAt time.Time
				var matchingWatchedAt time.Time
				var furthestSeason, furthestEpisode int
				haveFurthest := false
				for _, ep := range t.episodes {
					watchedSeason, watchedEpisode := numbering.canonical(ep.SeasonNumber, ep.EpisodeNumber)
					if watchedSeason == inProgressSeason && watchedEpisode == inProgressEpisode {
						if at := watchHistoryActivityTime(ep); at.After(matchingWatchedAt) {
							matchingWatchedAt = at
						}
					}
					if ep.WatchedAt.After(latestWatchedAt) {
						latestWatchedAt = ep.WatchedAt
					}
					if !haveFurthest || compareEpisodeOrder(watchedSeason, watchedEpisode, furthestSeason, furthestEpisode) > 0 {
						furthestSeason, furthestEpisode = watchedSeason, watchedEpisode
						haveFurthest = true
					}
				}
				// Progress at or before the watched event is stale. Newer progress
				// counts as a rewatch only once it passes the resume floor, then
				// replaces the on-deck resume target.
				inProgressAlreadyWatched = !matchingWatchedAt.IsZero() &&
					(!MeetsResumeFloor(t.inProgress.Position, t.inProgress.PercentWatched) || !t.inProgress.UpdatedAt.After(matchingWatchedAt))
				inProgressWatchedAt = matchingWatchedAt
				if !inProgressAlreadyWatched && haveFurthest &&
					compareEpisodeOrder(furthestSeason, furthestEpisode, inProgressSeason, inProgressEpisode) > 0 &&
					!t.inProgress.UpdatedAt.After(latestWatchedAt) {
					inProgressStaleBehindLatestWatched = true
				}
				// Cross-provider check: the episode may be marked watched under
				// rows keyed by another provider that share no external IDs with
				// this group. Use the metadata-enriched provider IDs to look it
				// up in the global watched-episode index.
				if !inProgressAlreadyWatched {
					groupProviderIDs := make(map[string]string, 4)
					for k, v := range t.inProgress.ExternalIDs {
						switch k {
						case "imdb", "tmdb", "tvdb":
							groupProviderIDs[k] = v
						}
					}
					if seriesErr == nil && seriesDetails != nil {
						if seriesDetails.Title.IMDBID != "" {
							groupProviderIDs["imdb"] = seriesDetails.Title.IMDBID
						}
						if seriesDetails.Title.TMDBID > 0 {
							groupProviderIDs["tmdb"] = fmt.Sprintf("%d", seriesDetails.Title.TMDBID)
						}
						if seriesDetails.Title.TVDBID > 0 {
							groupProviderIDs["tvdb"] = fmt.Sprintf("%d", seriesDetails.Title.TVDBID)
						}
					}
					episodeKeys := []string{episodeKey(inProgressSeason, inProgressEpisode)}
					if rawKey := episodeKey(t.inProgress.SeasonNumber, t.inProgress.EpisodeNumber); rawKey != episodeKeys[0] {
						episodeKeys = append(episodeKeys, rawKey)
					}
					for idType, idValue := range groupProviderIDs {
						if idValue == "" {
							continue
						}
						for _, ek := range episodeKeys {
							if watchedAt, ok := watchedEpisodeProviderTokens[idType+":"+strings.ToLower(idValue)+":"+ek]; ok &&
								(!MeetsResumeFloor(t.inProgress.Position, t.inProgress.PercentWatched) || !t.inProgress.UpdatedAt.After(watchedAt)) {
								inProgressAlreadyWatched = true
								inProgressWatchedAt = watchedAt
								break
							}
						}
						if inProgressAlreadyWatched {
							break
						}
					}
				}
				if inProgressAlreadyWatched || inProgressStaleBehindLatestWatched {
					// Clean up stale progress entries for this series: progress on an
					// episode that is no newer than that episode's watched event, and
					// the in-progress entry when it is stale. Progress newer than the
					// watched event is a rewatch and is kept, however short, so the
					// episode can still resume from details.
					watchedEps := make(map[string]time.Time, len(t.episodes))
					for _, ep := range t.episodes {
						key := episodeKey(ep.SeasonNumber, ep.EpisodeNumber)
						if at := watchHistoryActivityTime(ep); at.After(watchedEps[key]) {
							watchedEps[key] = at
						}
					}
					seriesExtIDs := t.inProgress.ExternalIDs
					targetSeason := t.inProgress.SeasonNumber
					targetEpisode := t.inProgress.EpisodeNumber
					removeTarget := inProgressStaleBehindLatestWatched || !t.inProgress.UpdatedAt.After(inProgressWatchedAt)
					userID := userID
					go func() {
						s.mu.Lock()
						defer s.mu.Unlock()
						perUser, ok := s.playbackProgress[userID]
						if !ok {
							return
						}
						var cleaned int
						for key, prog := range perUser {
							if prog.MediaType != "episode" || prog.SeasonNumber <= 0 {
								continue
							}
							if !hasMatchingExternalID(prog.ExternalIDs, seriesExtIDs) {
								continue
							}
							watchedAt, watched := watchedEps[episodeKey(prog.SeasonNumber, prog.EpisodeNumber)]
							isTarget := prog.SeasonNumber == targetSeason && prog.EpisodeNumber == targetEpisode
							if (watched && !prog.UpdatedAt.After(watchedAt)) || (isTarget && removeTarget) {
								log.Printf("[history] cleaning up stale progress %s (episode already watched)", key)
								s.removePlaybackProgressEntryLocked(userID, perUser, key, prog)
								cleaned++
							}
						}
						if cleaned > 0 {
							_ = s.savePlaybackProgressLocked()
							s.invalidateContinueWatchingLocked(userID)
						}
					}()
				}
			}
			if t.inProgress != nil && !inProgressAlreadyWatched && !inProgressStaleBehindLatestWatched {
				// The in-progress episode IS the next episode to watch
				nextEpisode = &models.EpisodeReference{
					SeasonNumber:  t.inProgress.SeasonNumber,
					EpisodeNumber: t.inProgress.EpisodeNumber,
					Title:         t.inProgress.EpisodeName,
				}

				// Use the most recent timestamp between the in-progress entry and
				// any watched episode (e.g. a Trakt sync may mark many episodes
				// watched today while the in-progress entry is older).
				updatedAt := t.inProgress.UpdatedAt
				for _, ep := range t.episodes {
					if ep.WatchedAt.After(updatedAt) {
						updatedAt = ep.WatchedAt
					}
				}
				if t.activityAt.After(updatedAt) {
					updatedAt = t.activityAt
				}

				// For in-progress, use the in-progress episode as both last and next
				// Copy ExternalIDs to avoid concurrent map writes from parallel goroutines
				extIDs := make(map[string]string, len(t.inProgress.ExternalIDs))
				for k, v := range t.inProgress.ExternalIDs {
					extIDs[k] = v
				}
				state = models.SeriesWatchState{
					SeriesID:       t.seriesID,
					SeriesTitle:    t.inProgress.SeriesName,
					Year:           t.inProgress.Year,
					ExternalIDs:    extIDs,
					UpdatedAt:      updatedAt,
					LastWatched:    *nextEpisode,
					NextEpisode:    nextEpisode,
					PercentWatched: t.inProgress.PercentWatched,
					ResumePercent:  t.inProgress.PercentWatched,
				}

				// Use full series details for poster, backdrop, IDs, and episode counts
				if seriesErr == nil && seriesDetails != nil {
					// Add overview from metadata
					if seriesDetails.Title.Overview != "" {
						state.Overview = seriesDetails.Title.Overview
					}
					enrichSeriesWatchStateArtwork(&state, &seriesDetails.Title)

					// Enrich external IDs from metadata (prioritize metadata over history)
					if state.ExternalIDs == nil {
						state.ExternalIDs = make(map[string]string)
					}
					if seriesDetails.Title.IMDBID != "" {
						state.ExternalIDs["imdb"] = seriesDetails.Title.IMDBID
					}
					if seriesDetails.Title.TMDBID > 0 {
						state.ExternalIDs["tmdb"] = fmt.Sprintf("%d", seriesDetails.Title.TMDBID)
					}
					if seriesDetails.Title.TVDBID > 0 {
						state.ExternalIDs["tvdb"] = fmt.Sprintf("%d", seriesDetails.Title.TVDBID)
					}

					// Use metadata year if available
					if seriesDetails.Title.Year > 0 {
						state.Year = seriesDetails.Title.Year
					}

					// Enrich next episode with metadata (title, overview, runtime, air date)
					// when the playback progress entry doesn't have them.
					if state.NextEpisode != nil {
						enrichEpisodeFromMetadata(state.NextEpisode, seriesDetails)
						state.LastWatched = *state.NextEpisode
					}

					// Calculate episode counts for series completion tracking
					state.TotalEpisodeCount = releasedEpisodeSet(seriesDetails).Len()
					state.Status = seriesDetails.Title.Status
					state.LifecycleStatus = seriesDetails.Title.LifecycleStatus
					state.WatchedEpisodeCount = lifetimeWatchedCount
				}
			} else if len(t.episodes) > 0 {
				// Priority 2: Next unwatched episode after most recently completed
				// For this case we DO need full series details to find the next episode
				// Sort episodes by watch date (most recent first)
				episodes := make([]models.WatchHistoryItem, len(t.episodes))
				copy(episodes, t.episodes)
				sort.Slice(episodes, func(i, j int) bool {
					return episodes[i].WatchedAt.After(episodes[j].WatchedAt)
				})

				mostRecentEpisode := episodes[0]

				// Series details (with all episodes) are required to find next unwatched
				if seriesErr != nil {
					// Skip this series if metadata unavailable
					return
				}

				// Find next unwatched episode
				nextEpisode = s.findNextUnwatchedEpisode(seriesDetails, mostRecentEpisode, episodes)
				if onlyInProgress && seriesDetails != nil {
					s.enrichContinueWatchingAirtime(ctx, seriesDetails.Title, mostRecentEpisode.ExternalIDs, nextEpisode)
				}
				if nextEpisode == nil && onlyInProgress {
					// No next episode available and only in-progress requested, skip this series
					return
				}
				if t.returning && !episodeAiredAfter(nextEpisode, mostRecentEpisode.WatchedAt) {
					// Outside the recency window only a new season brings a series back,
					// not older episodes the user left unwatched.
					return
				}

				// Copy ExternalIDs to avoid concurrent map writes from parallel goroutines
				extIDs := make(map[string]string, len(mostRecentEpisode.ExternalIDs))
				for k, v := range mostRecentEpisode.ExternalIDs {
					extIDs[k] = v
				}
				state = models.SeriesWatchState{
					SeriesID:    t.seriesID,
					SeriesTitle: mostRecentEpisode.SeriesName,
					Year:        mostRecentEpisode.Year,
					ExternalIDs: extIDs,
					UpdatedAt:   mostRecentEpisode.WatchedAt,
					LastWatched: s.convertToEpisodeRef(mostRecentEpisode),
					NextEpisode: nextEpisode,
				}
				if t.activityAt.After(state.UpdatedAt) {
					state.UpdatedAt = t.activityAt
				}
				if releaseAt, ok := continueWatchingReleaseTime(nextEpisode); ok && releaseAt.After(state.UpdatedAt) {
					state.SortAt = releaseAt
				}

				// Build watched episodes map
				watchedMap := make(map[string]models.EpisodeReference)
				for _, ep := range episodes {
					key := episodeKey(ep.SeasonNumber, ep.EpisodeNumber)
					watchedMap[key] = s.convertToEpisodeRef(ep)
				}
				state.WatchedEpisodes = watchedMap

				// Enrich with metadata from series details
				if seriesDetails != nil {
					// Add overview from metadata
					if seriesDetails.Title.Overview != "" {
						state.Overview = seriesDetails.Title.Overview
					}
					enrichSeriesWatchStateArtwork(&state, &seriesDetails.Title)

					// Enrich external IDs from metadata (prioritize metadata over history)
					if state.ExternalIDs == nil {
						state.ExternalIDs = make(map[string]string)
					}
					if seriesDetails.Title.IMDBID != "" {
						state.ExternalIDs["imdb"] = seriesDetails.Title.IMDBID
					}
					if seriesDetails.Title.TMDBID > 0 {
						state.ExternalIDs["tmdb"] = fmt.Sprintf("%d", seriesDetails.Title.TMDBID)
					}
					if seriesDetails.Title.TVDBID > 0 {
						state.ExternalIDs["tvdb"] = fmt.Sprintf("%d", seriesDetails.Title.TVDBID)
					}

					// Use metadata year if available
					if seriesDetails.Title.Year > 0 {
						state.Year = seriesDetails.Title.Year
					}

					// Calculate episode counts for series completion tracking
					state.TotalEpisodeCount = releasedEpisodeSet(seriesDetails).Len()
					state.Status = seriesDetails.Title.Status
					state.LifecycleStatus = seriesDetails.Title.LifecycleStatus
					state.WatchedEpisodeCount = lifetimeWatchedCount
				}
			} else {
				// No episodes and no in-progress (shouldn't happen)
				return
			}
			if state.Status == "" {
				state.Status = models.SeriesReleaseStatusReleased
			}

			// Add to results
			mu.Lock()
			continueWatching = append(continueWatching, state)
			mu.Unlock()
		}(task)
	}

	// Process movies in parallel
	for _, prog := range moviesToProcess {
		wg.Add(1)
		go func(p *models.PlaybackProgress) {
			defer wg.Done()

			// Acquire semaphore
			sem <- struct{}{}
			defer func() { <-sem }()

			// Enrich with metadata first (poster, backdrop, overview, etc)
			var movieDetails *models.Title
			if details, err := s.getMovieMetadataWithCache(ctx, p.ItemID, p.MovieName, p.Year, p.ExternalIDs); err == nil && details != nil {
				movieDetails = details
			}
			if isUnresolvedTitleOnlyMovieProgress(*p, movieDetails) {
				return
			}

			// Build the movie state with metadata
			movieState := models.SeriesWatchState{
				SeriesID:       p.ItemID,
				SeriesTitle:    p.MovieName,
				Year:           p.Year,
				ExternalIDs:    p.ExternalIDs,
				UpdatedAt:      p.UpdatedAt,
				PercentWatched: p.PercentWatched,
				// For movies, use LastWatched to store movie info with metadata overview
				LastWatched: models.EpisodeReference{
					Title:    p.MovieName,
					Overview: "", // Will be populated from metadata below
				},
				NextEpisode: nil, // nil indicates this is a movie resume, not a series
			}

			// Apply metadata enrichment if available
			if movieDetails != nil {
				enrichSeriesWatchStateArtwork(&movieState, movieDetails)

				// Use metadata overview (the key fix - populate overview from metadata)
				if movieDetails.Overview != "" {
					movieState.Overview = movieDetails.Overview
					movieState.LastWatched.Overview = movieDetails.Overview
				}
				movieState.Status = movieDetails.Status
				movieState.LifecycleStatus = movieDetails.LifecycleStatus
				movieState.Theatrical = movieDetails.Theatrical
				movieState.HomeRelease = movieDetails.HomeRelease

				// Enrich external IDs from metadata (prioritize metadata over progress)
				if movieState.ExternalIDs == nil {
					movieState.ExternalIDs = make(map[string]string)
				}
				if movieDetails.IMDBID != "" {
					movieState.ExternalIDs["imdb"] = movieDetails.IMDBID
				}
				if movieDetails.TMDBID > 0 {
					movieState.ExternalIDs["tmdb"] = fmt.Sprintf("%d", movieDetails.TMDBID)
				}
				if movieDetails.TVDBID > 0 {
					movieState.ExternalIDs["tvdb"] = fmt.Sprintf("%d", movieDetails.TVDBID)
				}

				// Use metadata year if available and more accurate
				if movieDetails.Year > 0 {
					movieState.Year = movieDetails.Year
				}

				// Use metadata title if available (better localization)
				if movieDetails.Name != "" {
					movieState.SeriesTitle = movieDetails.Name
					movieState.LastWatched.Title = movieDetails.Name
				}
			}

			// Add to results
			mu.Lock()
			continueWatching = append(continueWatching, movieState)
			mu.Unlock()
		}(prog)
	}

	// Wait for all metadata lookups to complete
	wg.Wait()
	if len(identityRepairs) > 0 {
		changed, err := s.applyEpisodeSeriesIdentityRepairs(userID, identityRepairs)
		if err != nil {
			return nil, err
		}
		if changed {
			// Re-group using the repaired stored identities before selecting next
			// episodes; merging finished shelf cards loses watched-episode sets.
			return s.buildSeriesStatesWithIdentityRepair(ctx, userID, onlyInProgress, false)
		}
	}

	continueWatching = dedupeContinueWatchingEntries(continueWatching)

	// Late hidden-marker suppression: now that states carry metadata-enriched
	// external IDs, drop any state the user hid even when the hide marker and
	// the surviving rows are keyed under different providers and share no
	// stored external IDs ("dismissed but came back" under the other ID form).
	// Newer activity beats the marker so resuming playback still unhides.
	if len(hiddenMarkers) > 0 && len(continueWatching) > 0 {
		type resolvedMarker struct {
			movie     mediaidentity.Identity
			series    mediaidentity.Identity
			isMovie   bool
			updatedAt time.Time
		}
		resolved := make([]resolvedMarker, 0, len(hiddenMarkers))
		for _, m := range hiddenMarkers {
			markerID := strings.TrimSpace(m.seriesID)
			if markerID == "" {
				markerID = strings.TrimSpace(m.itemID)
			}
			if markerID == "" {
				continue
			}
			resolved = append(resolved, resolvedMarker{
				movie:     mediaidentity.Resolve(mediaidentity.Input{MediaType: "movie", ID: markerID, ExternalIDs: m.externalIDs}),
				series:    mediaidentity.Resolve(mediaidentity.Input{MediaType: "series", ID: markerID, ExternalIDs: m.externalIDs}),
				isMovie:   strings.EqualFold(m.mediaType, "movie"),
				updatedAt: m.updatedAt,
			})
		}
		filtered := make([]models.SeriesWatchState, 0, len(continueWatching))
		for _, state := range continueWatching {
			suppressed := false
			stateIsMovie := state.NextEpisode == nil && len(state.WatchedEpisodes) == 0 && state.LastWatched.EpisodeNumber == 0
			for _, m := range resolved {
				if state.UpdatedAt.After(m.updatedAt) {
					continue
				}
				if m.isMovie != stateIsMovie {
					continue
				}
				target := m.series
				mediaType := "series"
				if m.isMovie {
					target = m.movie
					mediaType = "movie"
				}
				current := mediaidentity.Resolve(mediaidentity.Input{
					MediaType:   mediaType,
					ID:          state.SeriesID,
					ExternalIDs: state.ExternalIDs,
				})
				if identitiesReferToSameTitle(current, target) {
					suppressed = true
					break
				}
			}
			if suppressed {
				log.Printf("[history] continue-watching: suppressed %q (%s) via hidden marker", state.SeriesTitle, state.SeriesID)
				continue
			}
			filtered = append(filtered, state)
		}
		continueWatching = filtered
	}

	// Sort by genuine activity or, for an available next episode, the episode's
	// release time. Release ordering is intentionally durable: the frontend owns
	// the separate 72-hour "New" badge window, while the shelf position drifts
	// down naturally as newer activity and releases arrive.
	sort.Slice(continueWatching, func(i, j int) bool {
		iSortAt := continueWatchingSortTime(continueWatching[i])
		jSortAt := continueWatchingSortTime(continueWatching[j])
		if iSortAt.Equal(jSortAt) {
			return continueWatching[i].SeriesID < continueWatching[j].SeriesID
		}
		return iSortAt.After(jSortAt)
	})

	return continueWatching, nil
}
