package history

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"novastream/models"
)

func (sb *seriesStateBuild) resolveSeriesStates() {

	for _, task := range sb.seriesTasks {
		sb.wg.Add(1)
		go func(t seriesTask) {
			defer sb.wg.Done()

			// Acquire semaphore
			sb.sem <- struct{}{}
			defer func() { <-sb.sem }()

			var state models.SeriesWatchState
			var nextEpisode *models.EpisodeReference

			// Fetch series metadata once (cached) so the in-progress reconciliation,
			// next-episode lookup, and enrichment below can all reuse it.
			seriesDetails, seriesErr := sb.s.getSeriesMetadataWithCache(sb.ctx, t.seriesID, t.info.SeriesName, t.info.ExternalIDs)
			if sb.allowRepair {
				repairDetails := seriesDetails
				if seriesErr != nil && strings.TrimSpace(t.info.SeriesName) != "" {
					// A legacy Plex import can contain an episode ID in the series
					// slot. Search by name only to obtain a candidate, then require
					// an exact episode-provider ID match before changing history.
					name := normalizeSeriesName(t.info.SeriesName)
					entry, _ := sb.repairLookups.LoadOrStore(strings.ToLower(name), &episodeSeriesRepairLookup{})
					lookup := entry.(*episodeSeriesRepairLookup)
					lookup.once.Do(func() { lookup.details = sb.s.getEpisodeSeriesRepairMetadata(sb.ctx, name) })
					repairDetails = lookup.details
				}
				for _, item := range t.history {
					if repaired, ok := repairEpisodeSeriesIdentity(item, repairDetails); ok {
						sb.mu.Lock()
						sb.identityRepairs = append(sb.identityRepairs, episodeSeriesIdentityRepair{before: item, after: repaired})
						sb.mu.Unlock()
					}
				}
			}
			numbering := newEpisodeNumberingIndex(seriesDetails)
			lifetime := watchedEpisodesAfterManualUnwatch(t.lifetime, t.unwatched, numbering)
			rewatchNext, rewatched := findNextRewatchEpisode(seriesDetails, lifetime, sb.recentCutoff)
			if t.returning && (seriesErr != nil || !seriesMayReturn(seriesDetails)) {
				if rewatchNext == nil {
					return
				}
				// Nothing new can air, but the show is being rewatched.
				t.returning, t.episodes = false, nil
			}
			t.episodes = watchedEpisodesAfterManualUnwatch(t.episodes, t.history, numbering)
			lifetimeWatchedCount := countLifetimeWatchedEpisodes(
				lifetime, t.episodes, t.promoted, numbering, releasedEpisodeSet(seriesDetails))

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
							if watchedAt, ok := sb.watchedEpisodeProviderTokens[idType+":"+strings.ToLower(idValue)+":"+ek]; ok &&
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
					userID := sb.userID
					go func() {
						sb.s.mu.Lock()
						defer sb.s.mu.Unlock()
						perUser, ok := sb.s.playbackProgress[userID]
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
								sb.s.removePlaybackProgressEntryLocked(userID, perUser, key, prog)
								cleaned++
							}
						}
						if cleaned > 0 {
							_ = sb.s.savePlaybackProgressLocked()
							sb.s.invalidateContinueWatchingLocked(userID)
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
			} else if len(t.episodes) > 0 || rewatchNext != nil {
				// Priority 2: Next unwatched episode after most recently completed,
				// or, when there is none, the one after the episode just rewatched
				// For this case we DO need full series details to find the next episode
				// Sort episodes by watch date (most recent first)
				episodes := make([]models.WatchHistoryItem, len(t.episodes))
				copy(episodes, t.episodes)
				sort.Slice(episodes, func(i, j int) bool {
					return episodes[i].WatchedAt.After(episodes[j].WatchedAt)
				})

				// Series details (with all episodes) are required to find next unwatched
				if seriesErr != nil {
					// Skip this series if metadata unavailable
					return
				}

				var mostRecentEpisode models.WatchHistoryItem
				if len(episodes) > 0 {
					mostRecentEpisode = episodes[0]
					// Find next unwatched episode
					nextEpisode = sb.s.findNextUnwatchedEpisode(seriesDetails, mostRecentEpisode, episodes)
					if sb.onlyInProgress && seriesDetails != nil {
						sb.s.enrichContinueWatchingAirtime(sb.ctx, seriesDetails.Title, mostRecentEpisode.ExternalIDs, nextEpisode)
					}
					if t.returning && !episodeAiredAfter(nextEpisode, mostRecentEpisode.WatchedAt) {
						// Outside the recency window only a new season brings a series back,
						// not older episodes the user left unwatched.
						if rewatchNext == nil {
							return
						}
						nextEpisode = nil
					}
				}
				if nextEpisode == nil && rewatchNext != nil {
					nextEpisode, mostRecentEpisode, episodes = rewatchNext, rewatched, lifetime
				}
				if nextEpisode == nil && sb.onlyInProgress {
					// No next episode available and only in-progress requested, skip this series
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
					LastWatched: sb.s.convertToEpisodeRef(mostRecentEpisode),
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
					watchedMap[key] = sb.s.convertToEpisodeRef(ep)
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
			sb.mu.Lock()
			sb.continueWatching = append(sb.continueWatching, state)
			sb.mu.Unlock()
		}(task)
	}
}
