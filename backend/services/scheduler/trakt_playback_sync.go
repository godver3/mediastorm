package scheduler

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/trakt"
)

// syncPlaybackToTrakt exports playback progress to Trakt.
// Partial progress below the watched threshold remains incomplete locally.
// Scheduled sync always uses scrobble/pause for incomplete progress; scrobble/stop
// creates watched history entries on Trakt and would be repeated on every sync.
// 90%+ is exported through the explicit watched-history path.
// Returns the set of exported item keys (mediaType:itemID) so the caller can
// exclude them from a subsequent pull to avoid the push→pull timestamp round-trip.
func (s *Service) syncPlaybackToTrakt(traktAccount *config.TraktAccount, profileID string, skipExport map[string]bool) (map[string]bool, error) {
	exported := make(map[string]bool)
	if s.historyService == nil {
		return exported, nil
	}

	items, err := s.historyService.ListPlaybackProgress(profileID)
	if err != nil {
		return exported, fmt.Errorf("list playback progress: %w", err)
	}

	accessToken := traktAccount.AccessToken
	var moviesToHistory []trakt.SyncMovie
	type playbackShowKey struct {
		tvdbID int
		tmdbID int
		imdbID string
	}
	showSeasonsToHistory := make(map[playbackShowKey]map[int][]trakt.SyncEpisode)
	showIDsToHistory := make(map[playbackShowKey]trakt.SyncIDs)

	for _, item := range items {
		itemIDs := alternateItemIDs(item.MediaType, item.ItemID, item.ExternalIDs)
		skipItem := false
		for _, id := range itemIDs {
			if skipExport[strings.ToLower(item.MediaType)+":"+strings.ToLower(id)] {
				skipItem = true
				break
			}
		}
		if skipItem {
			continue
		}

		if item.HiddenFromContinueWatching {
			continue
		}

		if item.PercentWatched <= 1 {
			continue
		}

		// Need valid external IDs to match on Trakt
		if len(item.ExternalIDs) == 0 {
			continue
		}

		if playbackPercentCountsAsWatched(item.PercentWatched) {
			switch item.MediaType {
			case "movie":
				moviesToHistory = append(moviesToHistory, trakt.SyncMovie{
					WatchedAt: item.UpdatedAt.UTC().Format(time.RFC3339),
					IDs:       externalIDsToSyncIDs(item.ExternalIDs),
				})
			case "episode":
				ids := seriesIDToSyncIDs(item.SeriesID, item.ExternalIDs)
				if ids.TVDB == 0 && ids.TMDB == 0 && ids.IMDB == "" {
					continue
				}
				if item.SeasonNumber == 0 || item.EpisodeNumber == 0 {
					continue
				}
				sk := playbackShowKey{tvdbID: ids.TVDB, tmdbID: ids.TMDB, imdbID: ids.IMDB}
				if showSeasonsToHistory[sk] == nil {
					showSeasonsToHistory[sk] = make(map[int][]trakt.SyncEpisode)
				}
				showSeasonsToHistory[sk][item.SeasonNumber] = append(showSeasonsToHistory[sk][item.SeasonNumber], trakt.SyncEpisode{
					Number:    item.EpisodeNumber,
					WatchedAt: item.UpdatedAt.UTC().Format(time.RFC3339),
					IDs:       episodeIDsToSyncIDs(item.ExternalIDs),
				})
				showIDsToHistory[sk] = ids
			}
			exported[strings.ToLower(item.MediaType)+":"+strings.ToLower(item.ItemID)] = true
			continue
		}

		if !playbackPercentCountsAsProgress(item.PercentWatched) {
			continue
		}

		req := trakt.ScrobbleRequest{
			Progress: item.PercentWatched,
		}

		if item.MediaType == "movie" {
			req.Movie = &trakt.ScrobbleMovie{
				Title: item.MovieName,
				Year:  item.Year,
				IDs:   externalIDsToSyncIDs(item.ExternalIDs),
			}
		} else if item.MediaType == "episode" {
			req.Episode = &trakt.ScrobbleEpisode{
				Season:    item.SeasonNumber,
				Number:    item.EpisodeNumber,
				NumberAbs: traktAbsoluteEpisodeNumber(item.EpisodeNumber, item.ExternalIDs),
				Title:     item.EpisodeName,
				IDs:       episodeIDsToSyncIDs(item.ExternalIDs),
			}
			req.Show = &trakt.ScrobbleShow{
				Title: item.SeriesName,
				IDs:   seriesIDToSyncIDs(item.SeriesID, item.ExternalIDs),
			}
		} else {
			continue
		}

		// ScrobblePause saves the position on Trakt without adding a watched event.
		_, syncErr := s.traktFor(traktAccount).ScrobblePause(accessToken, req)
		if errors.Is(syncErr, trakt.ErrNotFound) && req.Episode != nil && req.Episode.NumberAbs > 0 && req.Episode.NumberAbs != req.Episode.Number {
			fallbackReq := req
			episode := *req.Episode
			episode.Number = episode.NumberAbs
			fallbackReq.Episode = &episode
			_, syncErr = s.traktFor(traktAccount).ScrobblePause(accessToken, fallbackReq)
			if syncErr == nil {
				log.Printf("[scheduler] Synced playback for %s using Trakt absolute episode number %d", item.ItemID, episode.Number)
			}
		}
		if syncErr != nil {
			if errors.Is(syncErr, trakt.ErrNotFound) {
				continue
			}
			log.Printf("[scheduler] Failed to sync playback for %s %s: %v", item.MediaType, item.ItemID, syncErr)
			continue
		}
		exported[strings.ToLower(item.MediaType)+":"+strings.ToLower(item.ItemID)] = true
	}

	if len(moviesToHistory) > 0 || len(showSeasonsToHistory) > 0 {
		var shows []trakt.SyncShow
		for sk, seasonEpisodes := range showSeasonsToHistory {
			var seasons []trakt.SyncSeason
			for seasonNumber, episodes := range seasonEpisodes {
				if len(episodes) == 0 {
					continue
				}
				seasons = append(seasons, trakt.SyncSeason{
					Number:   seasonNumber,
					Episodes: episodes,
				})
			}
			shows = append(shows, trakt.SyncShow{
				IDs:     showIDsToHistory[sk],
				Seasons: seasons,
			})
		}
		syncReq := trakt.SyncHistoryRequest{
			Movies: moviesToHistory,
			Shows:  shows,
		}
		if _, err := s.traktFor(traktAccount).AddToHistory(traktAccount.AccessToken, syncReq); err != nil {
			return exported, fmt.Errorf("add high-progress playback to trakt history: %w", err)
		}
	}

	if len(exported) > 0 {
		log.Printf("[scheduler] Exported %d playback positions to Trakt", len(exported))
	}
	return exported, nil
}

// syncPlaybackFromTrakt imports partial playback progress from Trakt to local storage.
// justExported contains item keys that were just pushed to Trakt in this sync cycle;
// those are skipped to avoid the push→pull round-trip that would bump all timestamps to "now".
func (s *Service) syncPlaybackFromTrakt(traktAccount *config.TraktAccount, profileID string, justExported map[string]bool) (map[string]bool, error) {
	importedKeys := make(map[string]bool)
	if s.historyService == nil {
		return importedKeys, nil
	}

	accessToken := traktAccount.AccessToken

	// Build a reverse index from IMDB ID → local itemID for existing movie progress.
	// Trakt often doesn't return TVDB IDs, so we need IMDB as a bridge to find
	// local entries that use TVDB-prefixed IDs.
	imdbToLocalID := make(map[string]string)
	if allProgress, err := s.historyService.ListPlaybackProgress(profileID); err == nil {
		for _, p := range allProgress {
			if p.MediaType == "movie" && p.ExternalIDs != nil {
				if imdbID, ok := p.ExternalIDs["imdb"]; ok && imdbID != "" {
					imdbToLocalID[imdbID] = p.ItemID
				}
			}
		}
	}

	imported := 0
	watchedImported := 0

	for _, mediaType := range []string{"movies", "episodes"} {
		traktItems, err := s.traktFor(traktAccount).GetPlaybackProgress(accessToken, mediaType)
		if err != nil {
			log.Printf("[scheduler] Failed to get Trakt playback progress for %s: %v", mediaType, err)
			continue
		}

		for _, traktItem := range traktItems {
			update := s.traktPlaybackItemToUpdate(traktItem)
			if update == nil {
				continue
			}

			// Build all possible ID variants for this item (TVDB, TMDB, IMDB).
			// The same movie/episode may exist locally under a different provider ID.
			// Trakt often lacks TVDB IDs, so also check via IMDB reverse index.
			altIDs := alternateItemIDs(update.MediaType, update.ItemID, update.ExternalIDs)
			if update.MediaType == "movie" {
				if imdbID, ok := update.ExternalIDs["imdb"]; ok && imdbID != "" {
					if localID, found := imdbToLocalID[imdbID]; found {
						// Add the local ID variant if not already present
						alreadyHave := false
						for _, a := range altIDs {
							if strings.EqualFold(a, localID) {
								alreadyHave = true
								break
							}
						}
						if !alreadyHave {
							altIDs = append(altIDs, localID)
						}
					}
				}
			}

			// Skip items we just pushed to Trakt in this sync cycle — their
			// paused_at on Trakt is artificially fresh from the ScrobblePause call.
			exported := false
			for _, aid := range altIDs {
				exportKey := strings.ToLower(update.MediaType) + ":" + strings.ToLower(aid)
				if justExported[exportKey] {
					exported = true
					break
				}
			}
			if exported {
				continue
			}

			hiddenMarker := s.findHiddenPlaybackMarker(profileID, *update)
			if hiddenMarker != nil && !traktItem.PausedAt.After(hiddenMarker.UpdatedAt) {
				if traktItem.ID > 0 {
					if err := s.traktFor(traktAccount).RemovePlaybackItem(accessToken, traktItem.ID); err != nil {
						log.Printf("[scheduler] Failed to remove hidden Trakt playback item %d for %s %s: %v",
							traktItem.ID, update.MediaType, update.ItemID, err)
					} else {
						log.Printf("[scheduler] Removed hidden Trakt playback item %d for %s %s",
							traktItem.ID, update.MediaType, update.ItemID)
					}
				}
				continue
			}

			if playbackPercentCountsAsWatched(traktItem.Progress) {
				historyUpdate := s.traktPlaybackItemToHistoryUpdate(traktItem)
				if historyUpdate == nil {
					continue
				}
				if _, err := s.historyService.ImportWatchHistory(profileID, []models.WatchHistoryUpdate{*historyUpdate}); err != nil {
					log.Printf("[scheduler] Failed to import Trakt playback as watch history for %s: %v", update.ItemID, err)
					continue
				}
				watchedImported++
				continue
			}

			if s.historyService.IsWatchedProgressUpdate(profileID, *update) {
				continue
			}

			// Check if local progress exists under any provider ID variant.
			// If found under a different ID, use that ID so we update the existing
			// entry instead of creating a duplicate.
			var localProgress *models.PlaybackProgress
			for _, aid := range altIDs {
				lp, lpErr := s.historyService.GetPlaybackProgress(profileID, update.MediaType, aid)
				if lpErr == nil && lp != nil {
					localProgress = lp
					if aid != update.ItemID {
						update.ItemID = aid
					}
					break
				}
			}

			if localProgress != nil {
				if localProgress.HiddenFromContinueWatching && !traktItem.PausedAt.After(localProgress.UpdatedAt) {
					if traktItem.ID > 0 {
						if err := s.traktFor(traktAccount).RemovePlaybackItem(accessToken, traktItem.ID); err != nil {
							log.Printf("[scheduler] Failed to remove hidden Trakt playback item %d for %s %s: %v",
								traktItem.ID, update.MediaType, update.ItemID, err)
						} else {
							log.Printf("[scheduler] Removed hidden Trakt playback item %d for %s %s",
								traktItem.ID, update.MediaType, update.ItemID)
						}
					}
					continue
				}
				if localProgress.HiddenFromContinueWatching && playbackImportPercentDelta(localProgress, traktItem.Progress) < 2.0 {
					continue
				}
				// If local progress is newer (or same), skip
				if !localProgress.UpdatedAt.Before(traktItem.PausedAt) {
					continue
				}
			}

			latestWatchState, err := s.latestWatchStateForItem(profileID, update.MediaType, altIDs)
			if err != nil {
				log.Printf("[scheduler] Failed to load local watch state for %s: %v", update.ItemID, err)
				continue
			}
			if latestWatchState != nil {
				// Compare against the newest local watch-state change for this item,
				// not just the last watched timestamp. This lets newer partial progress
				// beat older watch/unwatch state, while still rejecting stale resume
				// imports after a more recent local watch-state change.
				if !latestWatchState.UpdatedAt.IsZero() && !latestWatchState.UpdatedAt.Before(traktItem.PausedAt) {
					continue
				}
			}

			// If local progress exists, only import if Trakt progress meaningfully differs.
			// This prevents the push→pull round-trip from bumping timestamps on every sync.
			if localProgress != nil && localProgress.Duration > 0 {
				traktPosition := (traktItem.Progress / 100) * localProgress.Duration
				positionDelta := traktPosition - localProgress.Position
				if positionDelta < 0 {
					positionDelta = -positionDelta
				}
				percentDelta := (positionDelta / localProgress.Duration) * 100
				if percentDelta < 2.0 {
					continue
				}
				update.Duration = localProgress.Duration
				update.Position = traktPosition
			} else {
				// No local progress — create a new entry from Trakt.
				// First check if the item exists in watch history under a different
				// provider ID, so we use the same ID and avoid duplicates.
				for _, aid := range altIDs {
					if aid == update.ItemID {
						continue
					}
					wh, whErr := s.historyService.GetWatchHistoryItem(profileID, update.MediaType, aid)
					if whErr == nil && wh != nil {
						update.ItemID = aid
						break
					}
				}
				// We only have a percentage from Trakt, not a real duration.
				// Store duration=0, position=0 with percentWatched set directly
				// so the frontend knows to use percentage-based resume.
				update.Duration = 0
				update.Position = 0
				update.PercentWatched = traktItem.Progress
				log.Printf("[scheduler] Creating new local progress from Trakt: %s %q at %.1f%%",
					update.MediaType, update.ItemID, traktItem.Progress)
			}
			update.IsPaused = true

			if _, err := s.historyService.UpdatePlaybackProgress(profileID, *update); err != nil {
				log.Printf("[scheduler] Failed to import Trakt playback for %s: %v", update.ItemID, err)
				continue
			}
			for _, id := range alternateItemIDs(update.MediaType, update.ItemID, update.ExternalIDs) {
				importedKeys[strings.ToLower(update.MediaType)+":"+strings.ToLower(id)] = true
			}
			imported++
		}
	}

	if imported > 0 {
		log.Printf("[scheduler] Imported %d playback positions from Trakt", imported)
	}
	if watchedImported > 0 {
		log.Printf("[scheduler] Imported %d Trakt playback items as watched history", watchedImported)
	}
	return importedKeys, nil
}

func playbackImportPercentDelta(localProgress *models.PlaybackProgress, traktPercent float64) float64 {
	if localProgress == nil {
		return 100
	}
	if localProgress.Duration > 0 {
		traktPosition := (traktPercent / 100) * localProgress.Duration
		positionDelta := traktPosition - localProgress.Position
		if positionDelta < 0 {
			positionDelta = -positionDelta
		}
		if localProgress.Duration <= 0 {
			return 100
		}
		return (positionDelta / localProgress.Duration) * 100
	}

	percentDelta := traktPercent - localProgress.PercentWatched
	if percentDelta < 0 {
		percentDelta = -percentDelta
	}
	return percentDelta
}
