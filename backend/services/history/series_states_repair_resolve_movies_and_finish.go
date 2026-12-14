package history

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

func (sb *seriesStateBuild) resolveMoviesAndFinish() (done bool) {

	// Process movies in parallel
	for _, prog := range sb.moviesToProcess {
		sb.wg.Add(1)
		go func(p *models.PlaybackProgress) {
			defer sb.wg.Done()

			// Acquire semaphore
			sb.sem <- struct{}{}
			defer func() { <-sb.sem }()

			// Enrich with metadata first (poster, backdrop, overview, etc)
			var movieDetails *models.Title
			if details, err := sb.s.getMovieMetadataWithCache(sb.ctx, p.ItemID, p.MovieName, p.Year, p.ExternalIDs); err == nil && details != nil {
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
			sb.mu.Lock()
			sb.continueWatching = append(sb.continueWatching, movieState)
			sb.mu.Unlock()
		}(prog)
	}

	// Wait for all metadata lookups to complete
	sb.wg.Wait()
	if len(sb.identityRepairs) > 0 {
		changed, err := sb.s.applyEpisodeSeriesIdentityRepairs(sb.userID, sb.identityRepairs)
		if err != nil {
			sb.ret0, sb.ret1 = nil, err
			return true
		}
		if changed {
			// Re-group using the repaired stored identities before selecting next
			// episodes; merging finished shelf cards loses watched-episode sets.
			sb.ret0, sb.ret1 = sb.s.buildSeriesStatesWithIdentityRepair(sb.ctx, sb.userID, sb.onlyInProgress, false)
			return true
		}
	}

	sb.continueWatching = dedupeContinueWatchingEntries(sb.continueWatching)

	// Late hidden-marker suppression: now that states carry metadata-enriched
	// external IDs, drop any state the user hid even when the hide marker and
	// the surviving rows are keyed under different providers and share no
	// stored external IDs ("dismissed but came back" under the other ID form).
	// Newer activity beats the marker so resuming playback still unhides.
	if len(sb.hiddenMarkers) > 0 && len(sb.continueWatching) > 0 {
		type resolvedMarker struct {
			movie     mediaidentity.Identity
			series    mediaidentity.Identity
			isMovie   bool
			updatedAt time.Time
		}
		resolved := make([]resolvedMarker, 0, len(sb.hiddenMarkers))
		for _, m := range sb.hiddenMarkers {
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
		filtered := make([]models.SeriesWatchState, 0, len(sb.continueWatching))
		for _, state := range sb.continueWatching {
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
		sb.continueWatching = filtered
	}

	// Sort by genuine activity or, for an available next episode, the episode's
	// release time. Release ordering is intentionally durable: the frontend owns
	// the separate 72-hour "New" badge window, while the shelf position drifts
	// down naturally as newer activity and releases arrive.
	sort.Slice(sb.continueWatching, func(i, j int) bool {
		iSortAt := continueWatchingSortTime(sb.continueWatching[i])
		jSortAt := continueWatchingSortTime(sb.continueWatching[j])
		if iSortAt.Equal(jSortAt) {
			return sb.continueWatching[i].SeriesID < sb.continueWatching[j].SeriesID
		}
		return iSortAt.After(jSortAt)
	})

	sb.ret0, sb.ret1 = sb.continueWatching, nil
	return true
}
