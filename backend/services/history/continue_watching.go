package history

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// doScrobble performs the actual scrobbling. This is separated from scrobbleWatchedItem
// to allow callers holding the lock to pass the scrobbler directly without re-acquiring the lock.
func (s *Service) doScrobble(scrobbler TraktScrobbler, userID string, item models.WatchHistoryItem) {
	if scrobbler == nil || !scrobbler.IsEnabledForUser(userID) {
		return
	}

	// Promote show-level IDs from seriesID / titleId so sparse history rows
	// (e.g. only {"titleId":"tmdb:tv:82782"}) still scrobble to providers.
	externalIDs := mediaidentity.EnrichShowExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs)

	// Extract IDs from the enriched map
	var tmdbID, tvdbID int
	var imdbID string

	if externalIDs != nil {
		if id, ok := externalIDs["tmdb"]; ok {
			tmdbID, _ = strconv.Atoi(id)
		}
		if id, ok := externalIDs["tvdb"]; ok {
			tvdbID, _ = strconv.Atoi(id)
		}
		if id, ok := externalIDs["imdb"]; ok {
			imdbID = id
		}
	}

	watchedAt := item.WatchedAt
	if watchedAt.IsZero() {
		watchedAt = time.Now().UTC()
	}

	switch item.MediaType {
	case "movie":
		if tmdbID > 0 || tvdbID > 0 || imdbID != "" {
			go func() {
				if err := scrobbler.ScrobbleMovie(userID, tmdbID, tvdbID, imdbID, watchedAt); err != nil {
					log.Printf("[trakt] failed to scrobble movie %s for user %s: %v", item.Name, userID, err)
				} else {
					log.Printf("[trakt] scrobbled movie: %s for user %s", item.Name, userID)
				}
			}()
		}
	case "episode":
		// Skip scrobbling when the user is viewing this series under a non-official
		// TVDB ordering: season/episode numbers diverge from the canonical aired
		// order that Trakt/Simkl/MDBList expect, so any sync would be wrong.
		if s.seriesOrderingIsAlternate(userID, tvdbID) {
			log.Printf("[trakt] skipping episode scrobble: alternate ordering active for series tvdb=%d user=%s", tvdbID, userID)
			return
		}
		// For episodes we need season/episode numbers plus at least one show
		// identifier. The scrobblers receive the full external-ID map and pick
		// whatever provider IDs they support (tvdb/tmdb/imdb), so a tvdb-less
		// row (e.g. tmdb-only player metadata) must not be dropped here.
		if (tvdbID > 0 || tmdbID > 0 || imdbID != "") && item.SeasonNumber > 0 && item.EpisodeNumber > 0 {
			season := item.SeasonNumber
			episode := item.EpisodeNumber
			seriesName := item.SeriesName
			go func() {
				if err := scrobbler.ScrobbleEpisode(userID, tvdbID, season, episode, watchedAt, externalIDs); err != nil {
					log.Printf("[trakt] failed to scrobble episode %s S%02dE%02d for user %s: %v", seriesName, season, episode, userID, err)
				} else {
					log.Printf("[trakt] scrobbled episode: %s S%02dE%02d for user %s", seriesName, season, episode, userID)
				}
			}()
		} else {
			log.Printf("[trakt] skipping episode scrobble: missing show IDs (tvdb=%d tmdb=%d imdb=%q), season=%d, or episode=%d", tvdbID, tmdbID, imdbID, item.SeasonNumber, item.EpisodeNumber)
		}
	}
}

// doUnscrobble removes an item's watched state from all enabled providers.
// Provider calls run asynchronously, matching watched scrobble behavior.
func (s *Service) doUnscrobble(scrobbler TraktScrobbler, userID string, item models.WatchHistoryItem) {
	if scrobbler == nil || !scrobbler.IsEnabledForUser(userID) {
		return
	}

	externalIDs := mediaidentity.EnrichShowExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs)
	var tmdbID, tvdbID int
	var imdbID string
	if externalIDs != nil {
		tmdbID, _ = strconv.Atoi(externalIDs["tmdb"])
		tvdbID, _ = strconv.Atoi(externalIDs["tvdb"])
		imdbID = externalIDs["imdb"]
	}

	switch item.MediaType {
	case "movie":
		if tmdbID > 0 || tvdbID > 0 || imdbID != "" {
			go func() {
				if err := scrobbler.UnscrobbleMovie(userID, tmdbID, tvdbID, imdbID); err != nil {
					log.Printf("[history] failed to sync unwatched movie %s for user %s: %v", item.Name, userID, err)
				}
			}()
		}
	case "episode":
		if s.seriesOrderingIsAlternate(userID, tvdbID) {
			log.Printf("[history] skipping episode unwatch sync: alternate ordering active for series tvdb=%d user=%s", tvdbID, userID)
			return
		}
		if (tvdbID > 0 || tmdbID > 0 || imdbID != "") && item.SeasonNumber > 0 && item.EpisodeNumber > 0 {
			season, episode := item.SeasonNumber, item.EpisodeNumber
			go func() {
				if err := scrobbler.UnscrobbleEpisode(userID, tvdbID, season, episode, externalIDs); err != nil {
					log.Printf("[history] failed to sync unwatched episode %s S%02dE%02d for user %s: %v", item.SeriesName, season, episode, userID, err)
				}
			}()
		}
	}
}

// RecordEpisode notes that the user has started watching the supplied episode.
// This now records to watch history instead of the old states map.
func (s *Service) RecordEpisode(userID string, payload models.EpisodeWatchPayload) (models.SeriesWatchState, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return models.SeriesWatchState{}, ErrUserIDRequired
	}

	seriesID := strings.TrimSpace(payload.SeriesID)
	if seriesID == "" {
		return models.SeriesWatchState{}, ErrSeriesIDRequired
	}

	episode := normaliseEpisode(payload.Episode)

	// Record episode to watch history
	// Build episode-specific ItemID: seriesID:s01e02 format (lowercase for consistency)
	episodeItemID := fmt.Sprintf("%s:s%02de%02d", seriesID, episode.SeasonNumber, episode.EpisodeNumber)
	watched := true
	update := models.WatchHistoryUpdate{
		MediaType:     "episode",
		ItemID:        episodeItemID,
		Name:          episode.Title,
		Year:          payload.Year,
		Watched:       &watched,
		WatchedAt:     time.Now().UTC(), // Always use current time for active user watches
		ExternalIDs:   payload.ExternalIDs,
		SeasonNumber:  episode.SeasonNumber,
		EpisodeNumber: episode.EpisodeNumber,
		SeriesID:      seriesID,
		SeriesName:    payload.SeriesTitle,
	}

	if _, err := s.UpdateWatchHistory(userID, update); err != nil {
		return models.SeriesWatchState{}, err
	}

	// Invalidate continue watching cache for this user since they watched something new
	s.mu.Lock()
	s.invalidateContinueWatchingLocked(userID)
	s.mu.Unlock()

	// Build and return current state from watch history
	generation := s.airtimeGeneration()
	ctx := context.Background()
	states, err := s.buildSeriesStatesFromHistory(ctx, userID, true)
	if err != nil {
		return models.SeriesWatchState{}, err
	}

	// Cache the newly built result
	s.mu.Lock()
	s.cacheContinueWatchingLocked(userID, states, generation)
	s.mu.Unlock()

	// Find the state for this series
	for _, state := range states {
		if state.SeriesID == seriesID {
			return state, nil
		}
	}

	// If not in continue watching (e.g., no next episode), build a minimal state
	return models.SeriesWatchState{
		SeriesID:    seriesID,
		SeriesTitle: payload.SeriesTitle,
		PosterURL:   payload.PosterURL,
		BackdropURL: payload.BackdropURL,
		Year:        payload.Year,
		ExternalIDs: payload.ExternalIDs,
		Status:      models.SeriesReleaseStatusReleased,
		LastWatched: episode,
		NextEpisode: payload.NextEpisode,
		UpdatedAt:   time.Now().UTC(),
		WatchedEpisodes: map[string]models.EpisodeReference{
			episodeKey(episode.SeasonNumber, episode.EpisodeNumber): episode,
		},
	}, nil
}

// GetSeriesWatchState returns the watch state for a specific series, or nil if not found.
func (s *Service) GetSeriesWatchState(userID, seriesID string) (*models.SeriesWatchState, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	seriesID = strings.TrimSpace(seriesID)
	if seriesID == "" {
		return nil, ErrSeriesIDRequired
	}

	s.mu.RLock()
	// Try deprecated map first for backward compatibility
	if perUser, ok := s.states[userID]; ok {
		if state, ok := perUser[seriesID]; ok {
			s.mu.RUnlock()
			return &state, nil
		}
	}
	s.mu.RUnlock()

	// Not in deprecated map, compute from current history
	// We use the same logic as ListSeriesStates but filter to the specific seriesID.
	// This ensures consistency across the app.
	states, err := s.ListSeriesStates(userID)
	if err != nil {
		return nil, err
	}

	// Exact match first so identical-form lookups stay cheap and deterministic.
	for _, state := range states {
		if state.SeriesID == seriesID {
			return &state, nil
		}
	}

	// Fall back to identity matching: the state list advertises whichever ID
	// form the most recent rows carried (e.g. tvdb:series:X from a Trakt sync),
	// while clients may query by the tmdb:tv:Y form they know the show as.
	target := mediaidentity.Resolve(mediaidentity.Input{MediaType: "series", ID: seriesID})
	for _, state := range states {
		if seriesWatchStateMatchesIdentity(state, target) {
			return &state, nil
		}
	}

	return nil, nil
}

// seriesWatchStateMatchesIdentity reports whether a series watch state refers to
// the same show as the target identity, using the state's external IDs (which
// the continue-watching builder enriches from metadata) to bridge provider forms.
func seriesWatchStateMatchesIdentity(state models.SeriesWatchState, target mediaidentity.Identity) bool {
	current := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   "series",
		ID:          state.SeriesID,
		ExternalIDs: state.ExternalIDs,
	})
	return identitiesReferToSameTitle(current, target)
}

// identitiesReferToSameTitle compares two resolved identities of the same media
// type across canonical keys, alias candidate keys, and identity tokens.
func identitiesReferToSameTitle(a, b mediaidentity.Identity) bool {
	if a.Key != "" && a.Key == b.Key {
		return true
	}
	for _, key := range a.CandidateKeys {
		if key == b.Key {
			return true
		}
	}
	for _, key := range b.CandidateKeys {
		if key == a.Key {
			return true
		}
	}
	return mediaidentity.Equivalent(a, b)
}

// ListContinueWatching returns series where a follow-up episode is available.
// This is now generated from watch history instead of explicit RecordEpisode calls.
// Results are cached for a short TTL (10 min) to reduce frequent rebuilds,
// but metadata is cached for 24 hours to detect new episodes/seasons.
func (s *Service) ListContinueWatching(userID string) ([]models.SeriesWatchState, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	recordingTitleSet := s.recordingTitleSetForUser(userID)

	// Check cache first
	s.mu.RLock()
	cached, exists := s.continueWatchingCache[userID]
	generation := s.airtimeState.generation
	revision := s.watchStateRevisionLocked(userID)
	s.mu.RUnlock()

	if exists && time.Now().Before(cached.expiresAt) {
		return filterRecordingContinueWatchingItems(cached.items, recordingTitleSet), nil
	}

	// Cache miss or expired - rebuild (only in-progress items for continue watching)
	ctx := context.Background()
	items, err := s.buildSeriesStatesFromHistory(ctx, userID, true)
	if err != nil {
		return nil, err
	}
	items = filterRecordingContinueWatchingItems(items, recordingTitleSet)

	// Cache the result unless watch state changed while building; otherwise an
	// in-flight build could re-populate the cache with pre-mutation state right
	// after the mutation invalidated it.
	s.mu.Lock()
	if s.watchStateRevisionLocked(userID) == revision {
		s.cacheContinueWatchingLocked(userID, items, generation)
	}
	s.mu.Unlock()

	return items, nil
}

func isLiveTVRecordingProgress(progress models.PlaybackProgress) bool {
	itemID := strings.ToLower(strings.TrimSpace(progress.ItemID))
	id := strings.ToLower(strings.TrimSpace(progress.ID))
	return strings.Contains(itemID, liveTVRecordingPathSegment) || strings.Contains(id, liveTVRecordingPathSegment)
}

func isLiveTVRecordingProgressUpdate(update models.PlaybackProgressUpdate) bool {
	itemID := strings.ToLower(strings.TrimSpace(update.ItemID))
	seriesID := strings.ToLower(strings.TrimSpace(update.SeriesID))
	return strings.Contains(itemID, liveTVRecordingPathSegment) || strings.Contains(seriesID, liveTVRecordingPathSegment)
}

func isLiveProgressUpdate(update models.PlaybackProgressUpdate) bool {
	return strings.EqualFold(strings.TrimSpace(update.MediaType), "live")
}

// hasCatalogExternalIDs reports whether external IDs include a real metadata
// provider identity (IMDB/TMDB/TVDB). Bare library keys stored as titleId alone
// (e.g. Plex rating keys for home videos) do not count.
func hasCatalogExternalIDs(externalIDs map[string]string) bool {
	if len(externalIDs) == 0 {
		return false
	}
	for _, key := range []string{"imdb", "tmdb", "tvdb", "episodeImdb", "episodeTmdb", "episodeTvdb"} {
		if strings.TrimSpace(externalIDs[key]) != "" {
			return true
		}
	}
	return isCatalogMediaID(externalIDs["titleId"])
}

// isCatalogMediaID reports whether an id is a provider-prefixed catalog identity
// (tmdb:/tvdb:/imdb:) or an IMDB tt… id. Bare numeric library keys are not.
func isCatalogMediaID(id string) bool {
	id = strings.TrimSpace(strings.ToLower(id))
	if id == "" {
		return false
	}
	if strings.HasPrefix(id, "tt") {
		if len(id) <= 2 {
			return false
		}
		for _, r := range id[2:] {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	provider, _, _ := strings.Cut(id, ":")
	switch provider {
	case "tmdb", "tvdb", "imdb":
		return true
	default:
		return false
	}
}

// lacksCatalogIdentity is true for playback that has no TVDB/IMDB/TMDB (etc)
// identity — home videos, unmatched Plex/Jellyfin "other" library items, and
// similar. Like live TV, these may still store progress for resume, but must
// not enter continue watching or watched history.
func lacksCatalogIdentity(mediaType, itemID, seriesID string, externalIDs map[string]string) bool {
	if strings.EqualFold(strings.TrimSpace(mediaType), "live") {
		return true
	}
	if hasCatalogExternalIDs(externalIDs) {
		return false
	}
	if isCatalogMediaID(itemID) || isCatalogMediaID(seriesID) {
		return false
	}
	return true
}

func isUntaggedMediaProgress(progress models.PlaybackProgress) bool {
	return lacksCatalogIdentity(progress.MediaType, progress.ItemID, progress.SeriesID, progress.ExternalIDs)
}

func isUntaggedMediaProgressUpdate(update models.PlaybackProgressUpdate) bool {
	return lacksCatalogIdentity(update.MediaType, update.ItemID, update.SeriesID, update.ExternalIDs)
}

func isLegacyRecordingTitleProgress(progress models.PlaybackProgress, recordingTitleSet map[string]struct{}) bool {
	if len(recordingTitleSet) == 0 || progress.MediaType != "movie" || len(progress.ExternalIDs) > 0 {
		return false
	}
	itemID := normaliseRecordingTitleKey(progress.ItemID)
	movieName := normaliseRecordingTitleKey(progress.MovieName)
	if itemID == "" || movieName == "" || itemID != movieName {
		return false
	}
	_, ok := recordingTitleSet[itemID]
	return ok
}

func isUnresolvedTitleOnlyMovieProgress(progress models.PlaybackProgress, movieDetails *models.Title) bool {
	if movieDetails != nil || progress.MediaType != "movie" || len(progress.ExternalIDs) > 0 || progress.Year > 0 {
		return false
	}
	itemID := normaliseRecordingTitleKey(progress.ItemID)
	movieName := normaliseRecordingTitleKey(progress.MovieName)
	return itemID != "" && movieName != "" && itemID == movieName
}

func isLiveTVRecordingContinueWatchingItem(item models.SeriesWatchState, recordingTitleSet map[string]struct{}) bool {
	seriesID := strings.ToLower(strings.TrimSpace(item.SeriesID))
	if strings.Contains(seriesID, liveTVRecordingPathSegment) {
		return true
	}
	if len(recordingTitleSet) == 0 || item.NextEpisode != nil || len(item.ExternalIDs) > 0 {
		return false
	}
	titleKey := normaliseRecordingTitleKey(item.SeriesID)
	if titleKey == "" || titleKey != normaliseRecordingTitleKey(item.SeriesTitle) {
		return false
	}
	_, ok := recordingTitleSet[titleKey]
	return ok
}
