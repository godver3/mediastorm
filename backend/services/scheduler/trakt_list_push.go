package scheduler

import (
	"fmt"
	"log"
	"strconv"
	"time"

	"novastream/config"
	"novastream/services/trakt"
)

// syncLocalToTrakt exports items from local watchlist to Trakt watchlist.
// "mirror" removes every Trakt item missing locally; "delete" removes only the
// items the user removed locally after since.
// Note: Trakt only supports adding to watchlist via API, not to collection/favorites/custom lists
func (s *Service) syncLocalToTrakt(traktAccount *config.TraktAccount, profileID, syncSource, deleteBehavior string, since *time.Time, dryRun bool) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}

	// Get local watchlist items
	localItems, err := s.watchlistService.List(profileID)
	if err != nil {
		return result, fmt.Errorf("list local items: %w", err)
	}

	// Get current Trakt watchlist to check what's already there
	traktItems, err := s.traktFor(traktAccount).GetAllWatchlist(traktAccount.AccessToken)
	if err != nil {
		return result, fmt.Errorf("fetch trakt watchlist: %w", err)
	}

	// Build set of Trakt item keys for quick lookup
	traktItemKeys := make(map[string]bool)
	for _, item := range traktItems {
		var itemID string
		var mediaType string
		extIDs := map[string]string{}
		if item.Movie != nil {
			mediaType = "movie"
			extIDs = trakt.IDsToMap(item.Movie.IDs)
			if item.Movie.IDs.TMDB != 0 {
				itemID = strconv.Itoa(item.Movie.IDs.TMDB)
			} else if item.Movie.IDs.IMDB != "" {
				itemID = item.Movie.IDs.IMDB
			}
		} else if item.Show != nil {
			mediaType = "series"
			extIDs = trakt.IDsToMap(item.Show.IDs)
			if item.Show.IDs.TMDB != 0 {
				itemID = strconv.Itoa(item.Show.IDs.TMDB)
			} else if item.Show.IDs.IMDB != "" {
				itemID = item.Show.IDs.IMDB
			}
		}
		if itemID != "" {
			for _, key := range schedulerWatchlistMatchKeys(mediaType, itemID, extIDs) {
				traktItemKeys[key] = true
			}
		}
	}

	// Build set of local item keys for deletion checking
	localItemKeys := make(map[string]bool)

	var moviesToAdd []trakt.SyncMovie
	var showsToAdd []trakt.SyncShow
	exported := 0

	for _, localItem := range localItems {
		for _, key := range schedulerWatchlistMatchKeys(localItem.MediaType, localItem.ID, localItem.ExternalIDs) {
			localItemKeys[key] = true
		}

		// Check if already in Trakt
		if schedulerWatchlistHasAnyKey(traktItemKeys, localItem.MediaType, localItem.ID, localItem.ExternalIDs) {
			continue // Already in Trakt
		}

		// Get IDs for Trakt API
		var tmdbID int
		var imdbID string
		if localItem.ExternalIDs != nil {
			if tmdbStr, ok := localItem.ExternalIDs["tmdb"]; ok {
				tmdbID, _ = strconv.Atoi(tmdbStr)
			}
			imdbID = localItem.ExternalIDs["imdb"]
		}

		// Fall back to trying to parse the ID as TMDB ID
		if tmdbID == 0 && imdbID == "" {
			tmdbID, _ = strconv.Atoi(localItem.ID)
		}

		if tmdbID == 0 && imdbID == "" {
			log.Printf("[scheduler] Skipping item %s: no valid IDs for Trakt", localItem.Name)
			continue
		}

		if dryRun {
			log.Printf("[scheduler] DRY RUN: Would add to Trakt watchlist: %s", localItem.Name)
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      localItem.Name,
				MediaType: localItem.MediaType,
				ID:        localItem.ID,
			})
			exported++
			continue
		}

		if localItem.MediaType == "movie" {
			moviesToAdd = append(moviesToAdd, trakt.SyncMovie{
				IDs: trakt.SyncIDs{
					TMDB: tmdbID,
					IMDB: imdbID,
				},
			})
		} else if localItem.MediaType == "series" {
			showsToAdd = append(showsToAdd, trakt.SyncShow{
				IDs: trakt.SyncIDs{
					TMDB: tmdbID,
					IMDB: imdbID,
				},
			})
		}
		exported++
	}

	// Add items to Trakt
	if !dryRun && (len(moviesToAdd) > 0 || len(showsToAdd) > 0) {
		err := s.traktFor(traktAccount).AddToWatchlist(traktAccount.AccessToken, moviesToAdd, showsToAdd)
		// Drop cached Home-shelf data for this account; even a failed call may
		// have partially applied.
		s.traktClient.InvalidateListCache(traktAccount.ID)
		if err != nil {
			return result, fmt.Errorf("add to trakt watchlist: %w", err)
		}
		log.Printf("[scheduler] Added %d movies and %d shows to Trakt watchlist", len(moviesToAdd), len(showsToAdd))
	}

	// Handle deletions from Trakt for delete/mirror modes
	if deleteBehavior != "additive" {
		var moviesToRemove []trakt.SyncMovie
		var showsToRemove []trakt.SyncShow
		removed := 0

		for _, traktItem := range traktItems {
			var itemID string
			var mediaType string
			extIDs := map[string]string{}
			var movie *trakt.Movie
			var show *trakt.Show

			if traktItem.Movie != nil {
				movie = traktItem.Movie
				mediaType = "movie"
				extIDs = trakt.IDsToMap(movie.IDs)
				if movie.IDs.TMDB != 0 {
					itemID = strconv.Itoa(movie.IDs.TMDB)
				} else if movie.IDs.IMDB != "" {
					itemID = movie.IDs.IMDB
				}
			} else if traktItem.Show != nil {
				show = traktItem.Show
				mediaType = "series"
				extIDs = trakt.IDsToMap(show.IDs)
				if show.IDs.TMDB != 0 {
					itemID = strconv.Itoa(show.IDs.TMDB)
				} else if show.IDs.IMDB != "" {
					itemID = show.IDs.IMDB
				}
			}

			if itemID == "" {
				continue
			}

			// Check if item exists in local watchlist
			if schedulerWatchlistHasAnyKey(localItemKeys, mediaType, itemID, extIDs) {
				continue // Item in local, keep in Trakt
			}

			// For "delete" mode: only remove items the user removed locally since
			// the last run, leaving items that were only ever on Trakt.
			if deleteBehavior == "delete" && (since == nil || !s.watchlistService.RemovedSince(profileID, mediaType, itemID, extIDs, *since)) {
				continue
			}

			// For "mirror" mode: remove from Trakt if not in local
			if dryRun {
				name := ""
				if movie != nil {
					name = movie.Title
				} else if show != nil {
					name = show.Title
				}
				log.Printf("[scheduler] DRY RUN: Would remove from Trakt watchlist: %s", name)
				result.ToRemove = append(result.ToRemove, config.DryRunItem{
					Name:      name,
					MediaType: mediaType,
					ID:        itemID,
				})
				removed++
				continue
			}

			if movie != nil {
				moviesToRemove = append(moviesToRemove, trakt.SyncMovie{
					IDs: trakt.SyncIDs{
						TMDB: movie.IDs.TMDB,
						IMDB: movie.IDs.IMDB,
					},
				})
				removed++
				log.Printf("[scheduler] Will remove from Trakt watchlist: %s", movie.Title)
			} else if show != nil {
				showsToRemove = append(showsToRemove, trakt.SyncShow{
					IDs: trakt.SyncIDs{
						TMDB: show.IDs.TMDB,
						IMDB: show.IDs.IMDB,
					},
				})
				removed++
				log.Printf("[scheduler] Will remove from Trakt watchlist: %s", show.Title)
			}
		}

		if !dryRun && (len(moviesToRemove) > 0 || len(showsToRemove) > 0) {
			err := s.traktFor(traktAccount).RemoveFromWatchlist(traktAccount.AccessToken, moviesToRemove, showsToRemove)
			s.traktClient.InvalidateListCache(traktAccount.ID)
			if err != nil {
				log.Printf("[scheduler] Failed to remove items from Trakt watchlist: %v", err)
				// Keep the previous cursor so the next run retries the removals.
				result.Count = exported
				return result, nil
			}
			log.Printf("[scheduler] Removed %d items from Trakt watchlist", removed)
		}
	}

	result.Config = map[string]string{watchlistSyncCursorKey: now.Format(time.RFC3339Nano)}
	result.Count = exported
	return result, nil
}

// traktSyncIDsFor returns the TMDB/IMDb identity the Trakt sync API accepts for
// a watchlist entry, or ok=false when it has neither.
func traktSyncIDsFor(id string, externalIDs map[string]string) (trakt.SyncIDs, bool) {
	var ids trakt.SyncIDs
	if externalIDs != nil {
		ids.TMDB, _ = strconv.Atoi(externalIDs["tmdb"])
		ids.IMDB = externalIDs["imdb"]
	}
	if ids.TMDB == 0 && ids.IMDB == "" {
		ids.TMDB, _ = strconv.Atoi(id)
	}
	return ids, ids.TMDB != 0 || ids.IMDB != ""
}
