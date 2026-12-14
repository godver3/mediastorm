package history

import (
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// clearPlaybackProgressEntryLocked removes a stored playback entry for the supplied item.
// Callers must hold s.mu before invoking this helper.
func (s *Service) clearPlaybackProgressEntryLocked(userID, mediaType, itemID string) bool {
	userID = strings.TrimSpace(userID)
	mediaType = strings.TrimSpace(mediaType)
	itemID = strings.TrimSpace(itemID)
	if userID == "" || mediaType == "" || itemID == "" {
		return false
	}

	perUser, ok := s.playbackProgress[userID]
	if !ok {
		return false
	}

	identity := mediaidentity.Resolve(mediaidentity.Input{MediaType: mediaType, ID: itemID})
	removed := false
	for _, key := range identity.CandidateKeys {
		if entry, exists := perUser[key]; exists {
			s.removePlaybackProgressEntryLocked(userID, perUser, key, entry)
			removed = true
		}
	}

	for existingKey, entry := range perUser {
		if !playbackProgressMatchesIdentity(entry, identity) {
			continue
		}
		s.removePlaybackProgressEntryLocked(userID, perUser, existingKey, entry)
		removed = true
	}

	return removed
}

func (s *Service) removePlaybackProgressEntryLocked(userID string, perUser map[string]models.PlaybackProgress, key string, entry models.PlaybackProgress) {
	delete(perUser, key)
	if entry.HiddenFromContinueWatching {
		s.preserveSeriesHiddenMarkerLocked(perUser, entry)
	}
}

func (s *Service) clearActivePlaybackProgressKeyLocked(userID, key string) {
	if perUser, ok := s.activePlaybackProgress[userID]; ok {
		delete(perUser, key)
		if len(perUser) == 0 {
			delete(s.activePlaybackProgress, userID)
		}
	}
}

func (s *Service) clearActivePlaybackProgressIdentityLocked(userID string, identity mediaidentity.Identity) {
	perUser, ok := s.activePlaybackProgress[userID]
	if !ok {
		return
	}
	for _, key := range identity.CandidateKeys {
		delete(perUser, key)
	}
	for key, progress := range perUser {
		if playbackProgressMatchesIdentity(progress, identity) {
			delete(perUser, key)
		}
	}
	if len(perUser) == 0 {
		delete(s.activePlaybackProgress, userID)
	}
}

// HideFromContinueWatching marks an item as hidden from the continue watching list.
// The item will reappear if new progress is logged.
func (s *Service) HideFromContinueWatching(userID, seriesID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ErrUserIDRequired
	}
	seriesID = strings.TrimSpace(seriesID)
	if seriesID == "" {
		return ErrSeriesIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpWatchStateRevisionLocked(userID)

	perUser := s.ensurePlaybackProgressUserLocked(userID)

	// Collect every external ID we already know for this series/movie so the
	// incoming ID can be resolved to its canonical form and matched against
	// rows stored under any alias (tmdb:tv:X vs tvdb:series:Y vs imdb).
	hiddenAt := time.Now().UTC()
	markerExternalIDs := s.collectExternalIDsForSeriesLocked(userID, seriesID)
	movieTarget := mediaidentity.Resolve(mediaidentity.Input{MediaType: "movie", ID: seriesID, ExternalIDs: markerExternalIDs})
	seriesTarget := mediaidentity.Resolve(mediaidentity.Input{MediaType: "series", ID: seriesID, ExternalIDs: markerExternalIDs})

	found := false
	movieMatched := false
	markedCount := 0
	for key, progress := range perUser {
		match := false
		if progress.MediaType != "episode" && playbackProgressMatchesIdentity(progress, movieTarget) {
			match = true
			movieMatched = true
		}
		if !match && progressSeriesMatchesIdentity(progress, seriesTarget) {
			match = true
		}
		if match {
			if markerExternalIDs == nil {
				markerExternalIDs = make(map[string]string)
			}
			for _, k := range []string{"imdb", "tvdb", "tmdb"} {
				if v, ok := progress.ExternalIDs[k]; ok && v != "" {
					if _, exists := markerExternalIDs[k]; !exists {
						markerExternalIDs[k] = v
					}
				}
			}
			progress.HiddenFromContinueWatching = true
			progress.UpdatedAt = hiddenAt
			perUser[key] = progress
			found = true
			markedCount++
			log.Printf("[history] HideFromContinueWatching: marked entry hidden key=%q itemID=%q seriesID=%q", key, progress.ItemID, progress.SeriesID)
		}
	}

	// Movie hides are tracked by the hidden flag on the matched rows themselves;
	// series hides additionally keep a series-level marker so the hidden state
	// survives episode-row churn (e.g. Trakt sync clearing watched progress).
	isMovieHide := movieMatched || strings.Contains(strings.ToLower(seriesID), ":movie:")
	markerSeriesID := seriesTarget.ID
	markerMediaType := "episode"
	if isMovieHide {
		markerSeriesID = movieTarget.ID
		markerMediaType = "movie"
	}

	if !found {
		// No progress entry exists — create a minimal marker just to track the
		// hidden state, keyed under the canonical ID form.
		key := makeWatchKey(markerMediaType, markerSeriesID)
		perUser[key] = models.PlaybackProgress{
			ID:                         key,
			MediaType:                  markerMediaType,
			ItemID:                     markerSeriesID,
			SeriesID:                   markerSeriesID,
			ExternalIDs:                markerExternalIDs,
			UpdatedAt:                  hiddenAt,
			HiddenFromContinueWatching: true,
		}
		log.Printf("[history] HideFromContinueWatching: no existing entry found, created marker key=%q for seriesID=%q externalIDs=%v", key, markerSeriesID, markerExternalIDs)
	} else {
		if !isMovieHide {
			key := makeWatchKey("episode", markerSeriesID)
			perUser[key] = models.PlaybackProgress{
				ID:                         key,
				MediaType:                  "episode",
				ItemID:                     markerSeriesID,
				SeriesID:                   markerSeriesID,
				ExternalIDs:                markerExternalIDs,
				UpdatedAt:                  hiddenAt,
				HiddenFromContinueWatching: true,
			}
			log.Printf("[history] HideFromContinueWatching: upserted series hidden marker key=%q for seriesID=%q externalIDs=%v", key, markerSeriesID, markerExternalIDs)
		}
		log.Printf("[history] HideFromContinueWatching: marked %d existing entries hidden for seriesID=%q", markedCount, seriesID)
	}

	// Invalidate continue watching cache
	s.invalidateContinueWatchingLocked(userID)

	if err := s.savePlaybackProgressLocked(); err != nil {
		log.Printf("[history] HideFromContinueWatching: save failed: %v", err)
		return err
	}
	log.Printf("[history] HideFromContinueWatching: saved successfully for user=%q seriesID=%q", userID, seriesID)
	return nil
}

// clearEarlierEpisodesProgressLocked removes playback progress for the current episode
// and all earlier episodes of the same series when an episode is marked as watched.
// Callers must hold s.mu before invoking this helper.
func (s *Service) clearEarlierEpisodesProgressLocked(userID, seriesID string, seasonNumber, episodeNumber int) bool {
	if userID == "" || seriesID == "" {
		return false
	}

	perUser, ok := s.playbackProgress[userID]
	if !ok {
		return false
	}

	// Extract provider and numeric ID from seriesID (e.g. "tvdb:series:73762" -> "tvdb","73762")
	// for fallback matching against progress entries that use a different ID format.
	var idProvider, idValue string
	parts := strings.Split(seriesID, ":")
	if len(parts) >= 2 {
		idProvider = strings.ToLower(parts[0])
		idValue = parts[len(parts)-1]
	}

	anyCleared := false
	for key, progress := range perUser {
		if progress.MediaType != "episode" {
			continue
		}
		// Direct seriesID match, or fallback: check if the progress entry's external IDs
		// contain a matching provider+value (handles cross-ID-format mismatches,
		// e.g. Trakt imports with tvdb:series:73762 vs player progress with seriesId "1416").
		if progress.SeriesID != seriesID {
			matched := false
			if idProvider != "" && idValue != "" {
				if v, ok := progress.ExternalIDs[idProvider]; ok && v == idValue {
					matched = true
				}
			}
			if !matched {
				continue
			}
		}

		// Skip series-level hidden markers (no real episode data, just hidden state)
		if progress.HiddenFromContinueWatching && progress.SeasonNumber == 0 && progress.EpisodeNumber == 0 {
			continue
		}

		// Check if this episode is the current one or earlier
		isCurrentOrEarlier := false
		if progress.SeasonNumber < seasonNumber {
			isCurrentOrEarlier = true
		} else if progress.SeasonNumber == seasonNumber && progress.EpisodeNumber <= episodeNumber {
			isCurrentOrEarlier = true
		}

		if isCurrentOrEarlier {
			s.removePlaybackProgressEntryLocked(userID, perUser, key, progress)
			anyCleared = true
		}
	}

	return anyCleared
}

// collectExternalIDsForSeriesLocked gathers external IDs (imdb, tvdb, tmdb) from
// watch history and progress entries that match the given seriesID. This enriches
// hidden markers so they can be found by cross-provider ID matching when unhiding.
// Callers must hold s.mu before invoking this helper.
func (s *Service) collectExternalIDsForSeriesLocked(userID, seriesID string) map[string]string {
	collected := make(map[string]string)
	target := mediaidentity.Resolve(mediaidentity.Input{MediaType: "series", ID: seriesID})
	collect := func(ids map[string]string) {
		for _, k := range []string{"imdb", "tvdb", "tmdb"} {
			if v, ok := ids[k]; ok && v != "" {
				if _, exists := collected[k]; !exists {
					collected[k] = v
				}
			}
		}
	}

	// Check watch history
	if perUser, ok := s.watchHistory[userID]; ok {
		for _, item := range perUser {
			itemIdentity := mediaidentity.Resolve(mediaidentity.Input{
				MediaType:   "series",
				ID:          item.SeriesID,
				ExternalIDs: item.ExternalIDs,
			})
			if identitiesReferToSameTitle(itemIdentity, target) {
				collect(item.ExternalIDs)
			}
		}
	}

	// Also check playback progress
	if perUser, ok := s.playbackProgress[userID]; ok {
		for _, prog := range perUser {
			if progressSeriesMatchesIdentity(prog, target) {
				collect(prog.ExternalIDs)
			}
		}
	}

	if len(collected) == 0 {
		return nil
	}
	return collected
}

// clearProgressByExternalIDMatchLocked removes playback progress entries for a
// specific episode that match by season+episode number and refer to the same
// series. It accepts either shared external IDs or compatible series IDs so
// sparse local progress rows are cleared by bulk manual unwatch actions too.
// Callers must hold s.mu before invoking this helper.
func (s *Service) clearProgressByExternalIDMatchLocked(userID, seriesID string, seasonNumber, episodeNumber int, externalIDs map[string]string) bool {
	if seasonNumber <= 0 || episodeNumber <= 0 || (strings.TrimSpace(seriesID) == "" && len(externalIDs) == 0) {
		return false
	}

	perUser, ok := s.playbackProgress[userID]
	if !ok {
		return false
	}

	anyCleared := false
	for key, progress := range perUser {
		if progress.MediaType != "episode" || progress.SeasonNumber != seasonNumber {
			continue
		}
		if !episodeNumbersMatchForProgressClear(progress.EpisodeNumber, episodeNumber, progress.ExternalIDs, externalIDs) {
			continue
		}

		if episodeProgressMatchesSeries(progress, seriesID, externalIDs) {
			s.removePlaybackProgressEntryLocked(userID, perUser, key, progress)
			anyCleared = true
		}
	}

	return anyCleared
}

func episodeProgressMatchesSeries(progress models.PlaybackProgress, seriesID string, externalIDs map[string]string) bool {
	seriesID = strings.TrimSpace(seriesID)
	if seriesID != "" {
		if progress.SeriesID == seriesID {
			return true
		}
		provider, value := providerAndValue(seriesID)
		if provider != "" && value != "" {
			if v, ok := progress.ExternalIDs[provider]; ok && v == value {
				return true
			}
		}
		progressProvider, progressValue := providerAndValue(progress.SeriesID)
		if progressProvider != "" && progressValue != "" {
			if v, ok := externalIDs[progressProvider]; ok && v == progressValue {
				return true
			}
		}
	}
	return hasMatchingExternalID(progress.ExternalIDs, externalIDs)
}

func providerAndValue(id string) (string, string) {
	parts := strings.Split(strings.TrimSpace(id), ":")
	if len(parts) < 2 {
		return "", ""
	}
	return strings.ToLower(parts[0]), parts[len(parts)-1]
}

func episodeNumbersMatchForProgressClear(progressEpisode, updateEpisode int, progressExternalIDs, updateExternalIDs map[string]string) bool {
	if progressEpisode == updateEpisode {
		return true
	}
	progressAbsolute, progressHasAbsolute := positiveExternalIDInt(progressExternalIDs, "absoluteEpisode")
	updateAbsolute, updateHasAbsolute := positiveExternalIDInt(updateExternalIDs, "absoluteEpisode")
	if progressHasAbsolute && progressEpisode == progressAbsolute && updateAbsolute == progressAbsolute {
		return true
	}
	if updateHasAbsolute && updateEpisode == updateAbsolute && progressAbsolute == updateAbsolute {
		return true
	}
	return false
}

func positiveExternalIDInt(externalIDs map[string]string, key string) (int, bool) {
	if len(externalIDs) == 0 {
		return 0, false
	}
	value, ok := externalIDs[key]
	if !ok {
		return 0, false
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0, false
	}
	return parsed, true
}

// clearMovieProgressByExternalIDMatchLocked removes playback progress entries for a movie
// when the stored row shares any canonical external ID with the incoming watched update.
// This handles cross-provider mismatches like a watched TMDB import that should clear a
// stale TVDB resume row for the same movie.
// Callers must hold s.mu before invoking this helper.
func (s *Service) clearMovieProgressByExternalIDMatchLocked(userID string, externalIDs map[string]string) bool {
	if len(externalIDs) == 0 {
		return false
	}

	perUser, ok := s.playbackProgress[userID]
	if !ok {
		return false
	}

	anyCleared := false
	for key, progress := range perUser {
		if progress.MediaType != "movie" {
			continue
		}
		if !hasMatchingExternalID(progress.ExternalIDs, externalIDs) {
			continue
		}
		s.removePlaybackProgressEntryLocked(userID, perUser, key, progress)
		anyCleared = true
	}

	return anyCleared
}

// seriesIDProviderRank ranks an item/series ID string by provider so duplicate
// progress rows stored under different schemes collapse onto a single
// deterministic key. TMDB is preferred because the native details page and the
// continue-watching metadata path both resolve episodes via TMDB; ranking it
// highest keeps stored progress aligned with how it is displayed. This affects
// only which storage key survives — episode numbering and metadata are resolved
// at read time from external IDs (buildCanonicalSeriesIDMap +
// getSeriesMetadataWithCache) and are unaffected by the choice here.
func seriesIDProviderRank(id string) int {
	lower := strings.ToLower(strings.TrimSpace(id))
	switch {
	case strings.HasPrefix(lower, "tmdb:"):
		return 3
	case strings.HasPrefix(lower, "tvdb:"):
		return 2
	case strings.HasPrefix(lower, "imdb:"), strings.HasPrefix(lower, "tt"):
		return 1
	default:
		return 0
	}
}
