package history

import (
	"fmt"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// preferProgressID reports whether candidate should win over current as the
// canonical key: higher provider rank first, then a stable lexical order so the
// outcome is independent of map iteration order.
func preferProgressID(candidate, current string) bool {
	rc, rcur := seriesIDProviderRank(candidate), seriesIDProviderRank(current)
	if rc != rcur {
		return rc > rcur
	}
	return candidate < current
}

// unionExternalIDs copies non-empty external IDs from src into dst without
// overwriting existing values, preserving the richest set so the read-side
// canonical resolver keeps its choice stable when rows are consolidated.
func unionExternalIDs(dst, src map[string]string) map[string]string {
	if dst == nil {
		dst = make(map[string]string, len(src))
	}
	for k, v := range src {
		if v == "" {
			continue
		}
		if _, ok := dst[k]; !ok {
			dst[k] = v
		}
	}
	return dst
}

// consolidateMovieProgressLocked collapses duplicate movie progress rows stored
// under alternate ID schemes onto a single deterministic key. It returns the
// canonical key/itemID the incoming progress should be written under and the
// union of external IDs across every merged row. Non-survivor rows are deleted
// (hidden-from-continue-watching state preserved). Callers must hold s.mu.
func (s *Service) consolidateMovieProgressLocked(userID string, perUser map[string]models.PlaybackProgress, incomingKey, incomingItemID string, incomingExternalIDs map[string]string) (canonicalKey, canonicalItemID string, merged map[string]string) {
	canonicalKey, canonicalItemID = incomingKey, incomingItemID
	merged = unionExternalIDs(nil, incomingExternalIDs)
	if len(incomingExternalIDs) == 0 {
		return canonicalKey, canonicalItemID, merged
	}

	var matchedKeys []string
	for key, progress := range perUser {
		if key == incomingKey || progress.MediaType != "movie" {
			continue
		}
		if !hasMatchingExternalID(progress.ExternalIDs, incomingExternalIDs) {
			continue
		}
		matchedKeys = append(matchedKeys, key)
		merged = unionExternalIDs(merged, progress.ExternalIDs)
		if preferProgressID(progress.ItemID, canonicalItemID) {
			canonicalKey, canonicalItemID = key, progress.ItemID
		}
	}

	for _, key := range matchedKeys {
		if key == canonicalKey {
			continue
		}
		progress := perUser[key]
		s.removePlaybackProgressEntryLocked(userID, perUser, key, progress)
		s.clearActivePlaybackProgressKeyLocked(userID, key)
	}
	return canonicalKey, canonicalItemID, merged
}

// consolidateEpisodeProgressLocked collapses duplicate same-episode progress
// rows stored under alternate series-ID schemes onto a single deterministic key.
// It returns the canonical key/itemID/seriesID the incoming progress should be
// written under and the union of external IDs across every merged row.
// Non-survivor rows are deleted (hidden state preserved). Callers must hold s.mu.
func (s *Service) consolidateEpisodeProgressLocked(userID string, perUser map[string]models.PlaybackProgress, incomingKey, incomingItemID, incomingSeriesID string, seasonNumber, episodeNumber int, incomingExternalIDs map[string]string) (canonicalKey, canonicalItemID, canonicalSeriesID string, merged map[string]string) {
	canonicalKey, canonicalItemID, canonicalSeriesID = incomingKey, incomingItemID, incomingSeriesID
	merged = unionExternalIDs(nil, incomingExternalIDs)
	if seasonNumber <= 0 || episodeNumber <= 0 || len(incomingExternalIDs) == 0 {
		return canonicalKey, canonicalItemID, canonicalSeriesID, merged
	}

	var matchedKeys []string
	for key, progress := range perUser {
		if key == incomingKey {
			continue
		}
		if progress.MediaType != "episode" ||
			progress.SeasonNumber != seasonNumber ||
			progress.EpisodeNumber != episodeNumber {
			continue
		}
		if !hasMatchingEpisodeIdentityForProgressDedupe(progress, incomingSeriesID, incomingExternalIDs) {
			continue
		}
		matchedKeys = append(matchedKeys, key)
		merged = unionExternalIDs(merged, progress.ExternalIDs)
		if preferProgressID(progress.ItemID, canonicalItemID) {
			canonicalKey, canonicalItemID, canonicalSeriesID = key, progress.ItemID, progress.SeriesID
		}
	}

	for _, key := range matchedKeys {
		if key == canonicalKey {
			continue
		}
		progress := perUser[key]
		s.removePlaybackProgressEntryLocked(userID, perUser, key, progress)
		s.clearActivePlaybackProgressKeyLocked(userID, key)
	}
	return canonicalKey, canonicalItemID, canonicalSeriesID, merged
}

// preserveSeriesHiddenMarkerLocked ensures the hidden-from-continue-watching state
// survives when an episode's playback progress is cleared (e.g. by Trakt sync marking
// the episode as watched). It creates a minimal series-level marker entry if one
// doesn't already exist for this series.
// Callers must hold s.mu before invoking this helper.
func (s *Service) preserveSeriesHiddenMarkerLocked(perUser map[string]models.PlaybackProgress, deleted models.PlaybackProgress) {
	seriesID := deleted.SeriesID
	if seriesID == "" {
		seriesID = deleted.ItemID
	}
	if seriesID == "" {
		return
	}

	target := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   "series",
		ID:          seriesID,
		ExternalIDs: canonicalSeriesExternalIDs(seriesID, deleted.ItemID, deleted.ExternalIDs),
	})

	// Check if another hidden entry already covers this series
	for _, p := range perUser {
		if p.HiddenFromContinueWatching && progressSeriesMatchesIdentity(p, target) {
			return // already covered
		}
	}

	// Create a minimal series-level hidden marker (same format as HideFromContinueWatching fallback)
	mediaType := "episode"
	if strings.Contains(seriesID, ":movie:") {
		mediaType = "movie"
	}
	key := makeWatchKey(mediaType, seriesID)
	perUser[key] = models.PlaybackProgress{
		ID:                         key,
		MediaType:                  mediaType,
		ItemID:                     seriesID,
		SeriesID:                   seriesID,
		ExternalIDs:                canonicalSeriesExternalIDs(seriesID, deleted.ItemID, deleted.ExternalIDs),
		UpdatedAt:                  deleted.UpdatedAt,
		HiddenFromContinueWatching: true,
	}
}

// hasMatchingExternalID returns true if two external ID maps share at least one
// common provider key+value pair (excluding titleId and episode numbering).
func hasMatchingExternalID(a, b map[string]string) bool {
	return mediaidentity.HasMatchingExternalID(a, b)
}

func hasMatchingEpisodeIdentityForProgressDedupe(existing models.PlaybackProgress, incomingSeriesID string, incomingExternalIDs map[string]string) bool {
	if progressSeriesMatchesIdentity(existing, mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   "series",
		ID:          incomingSeriesID,
		ExternalIDs: canonicalSeriesExternalIDs(incomingSeriesID, "", incomingExternalIDs),
	})) {
		return true
	}
	return hasMatchingConcreteEpisodeExternalID(existing.ExternalIDs, incomingExternalIDs)
}

func hasMatchingConcreteEpisodeExternalID(a, b map[string]string) bool {
	a = mediaidentity.NormalizeExternalIDs(a)
	b = mediaidentity.NormalizeExternalIDs(b)
	for _, key := range []string{"episodeTvdb", "episodeTmdb", "episodeImdb", "episodeTrakt"} {
		if value := strings.TrimSpace(a[key]); value != "" && value == strings.TrimSpace(b[key]) {
			return true
		}
	}
	return false
}

func isSeriesLevelPlaybackMarker(progress models.PlaybackProgress) bool {
	return strings.EqualFold(strings.TrimSpace(progress.MediaType), "episode") &&
		progress.ItemID != "" &&
		progress.ItemID == progress.SeriesID &&
		progress.SeasonNumber == 0 &&
		progress.EpisodeNumber == 0
}

// clearSupersededSeriesHiddenMarkers removes series-level hide markers older
// than a concrete, visible episode progress row for the same series. New
// playback is the documented unhide signal; comparing timestamps also repairs
// legacy rows where the write-side marker deletion was missed.
func clearSupersededSeriesHiddenMarkers(perUser map[string]models.PlaybackProgress, candidate models.PlaybackProgress) int {
	if candidate.HiddenFromContinueWatching || isSeriesLevelPlaybackMarker(candidate) ||
		!strings.EqualFold(strings.TrimSpace(candidate.MediaType), "episode") ||
		candidate.SeasonNumber <= 0 || candidate.EpisodeNumber <= 0 || candidate.UpdatedAt.IsZero() {
		return 0
	}

	target := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   "series",
		ID:          candidate.SeriesID,
		ExternalIDs: canonicalSeriesExternalIDs(candidate.SeriesID, candidate.ItemID, candidate.ExternalIDs),
	})
	removed := 0
	for key, marker := range perUser {
		if !marker.HiddenFromContinueWatching || !isSeriesLevelPlaybackMarker(marker) ||
			!candidate.UpdatedAt.After(marker.UpdatedAt) || !progressSeriesMatchesIdentity(marker, target) {
			continue
		}
		delete(perUser, key)
		removed++
	}
	return removed
}

func clearSupersededSeriesHiddenMarkersFromStoredProgress(perUser map[string]models.PlaybackProgress) int {
	removed := 0
	for _, progress := range perUser {
		removed += clearSupersededSeriesHiddenMarkers(perUser, progress)
	}
	return removed
}

func dedupeContinueWatchingEntries(items []models.SeriesWatchState) []models.SeriesWatchState {
	if len(items) < 2 {
		return items
	}

	deduped := make([]models.SeriesWatchState, 0, len(items))
	seriesIndexByID := make(map[string]int)
	seriesIndexBySignature := make(map[string]int)
	movieIndexBySignature := make(map[string]int)

	for _, item := range items {
		if item.NextEpisode != nil {
			if existingIndex, ok := seriesIndexByID[item.SeriesID]; ok {
				if preferContinueWatchingEntry(item, deduped[existingIndex]) {
					deduped[existingIndex] = item
				}
				continue
			}

			signature := continueWatchingSeriesSignature(item)
			if signature != "" {
				if existingIndex, ok := seriesIndexBySignature[signature]; ok {
					if preferContinueWatchingEntry(item, deduped[existingIndex]) {
						deduped[existingIndex] = item
					}
					continue
				}
				seriesIndexBySignature[signature] = len(deduped)
			}

			seriesIndexByID[item.SeriesID] = len(deduped)
			deduped = append(deduped, item)
			continue
		}

		signature := continueWatchingMovieSignature(item)
		if signature == "" {
			deduped = append(deduped, item)
			continue
		}

		if existingIndex, ok := movieIndexBySignature[signature]; ok {
			if preferContinueWatchingEntry(item, deduped[existingIndex]) {
				deduped[existingIndex] = item
			}
			continue
		}

		movieIndexBySignature[signature] = len(deduped)
		deduped = append(deduped, item)
	}

	return deduped
}

func continueWatchingSeriesSignature(item models.SeriesWatchState) string {
	if item.NextEpisode == nil {
		return ""
	}

	if item.ExternalIDs != nil {
		if imdbID := strings.TrimSpace(item.ExternalIDs["imdb"]); imdbID != "" {
			return "imdb:" + strings.ToLower(imdbID)
		}
		if tmdbID := strings.TrimSpace(item.ExternalIDs["tmdb"]); tmdbID != "" {
			return "tmdb:" + tmdbID
		}
		if tvdbID := strings.TrimSpace(item.ExternalIDs["tvdb"]); tvdbID != "" {
			return "tvdb:" + tvdbID
		}
	}

	title := strings.ToLower(strings.TrimSpace(item.SeriesTitle))
	if title == "" {
		return ""
	}

	episodeRef := item.LastWatched
	if item.NextEpisode != nil {
		episodeRef = *item.NextEpisode
	}

	if item.Year > 0 {
		return fmt.Sprintf("title:%s:%d:s%02de%02d", title, item.Year, episodeRef.SeasonNumber, episodeRef.EpisodeNumber)
	}
	return fmt.Sprintf("title:%s:s%02de%02d", title, episodeRef.SeasonNumber, episodeRef.EpisodeNumber)
}

func continueWatchingMovieSignature(item models.SeriesWatchState) string {
	if item.NextEpisode != nil {
		return ""
	}

	if item.ExternalIDs != nil {
		if imdbID := strings.TrimSpace(item.ExternalIDs["imdb"]); imdbID != "" {
			return "imdb:" + strings.ToLower(imdbID)
		}
		if tmdbID := strings.TrimSpace(item.ExternalIDs["tmdb"]); tmdbID != "" {
			return "tmdb:" + tmdbID
		}
		if tvdbID := strings.TrimSpace(item.ExternalIDs["tvdb"]); tvdbID != "" {
			return "tvdb:" + tvdbID
		}
	}

	title := strings.ToLower(strings.TrimSpace(item.SeriesTitle))
	if title == "" {
		return ""
	}
	if item.Year > 0 {
		return fmt.Sprintf("title:%s:%d", title, item.Year)
	}
	return "title:" + title
}

func preferContinueWatchingEntry(candidate, existing models.SeriesWatchState) bool {
	if candidate.UpdatedAt.After(existing.UpdatedAt) {
		return true
	}
	if existing.UpdatedAt.After(candidate.UpdatedAt) {
		return false
	}
	if len(candidate.ExternalIDs) > len(existing.ExternalIDs) {
		return true
	}
	if len(existing.ExternalIDs) > len(candidate.ExternalIDs) {
		return false
	}
	candidateHasArtwork := candidate.PosterURL != "" || candidate.BackdropURL != ""
	existingHasArtwork := existing.PosterURL != "" || existing.BackdropURL != ""
	if candidateHasArtwork != existingHasArtwork {
		return candidateHasArtwork
	}
	return candidate.PercentWatched > existing.PercentWatched
}

func (s *Service) hasConflictingInProgressPlaybackLocked(userID string, update models.WatchHistoryUpdate) bool {
	perUser, ok := s.playbackProgress[userID]
	if !ok {
		return false
	}

	for _, progress := range perUser {
		if !isMatchingPlaybackForWatchUpdate(progress, update) {
			continue
		}
		if progress.PercentWatched >= continueWatchingCompletionThreshold {
			continue
		}

		// If local playback continued or was paused after an imported completion
		// timestamp, the newer incomplete heartbeat is stronger evidence about
		// this device's current state. Preserve it instead of clearing progress.
		// The provider-side writer may be another client and cannot be inferred
		// from the imported history record alone.
		if strings.EqualFold(update.MediaType, "episode") &&
			!update.WatchedAt.IsZero() && progress.UpdatedAt.After(update.WatchedAt) {
			return true
		}

		// Preserve the existing threshold-conflict behavior for providers that
		// consider an 80%-complete stop watched while local history requires 90%.
		if progress.PercentWatched >= traktStopWatchThreshold && progress.PercentWatched < continueWatchingCompletionThreshold {
			return true
		}
	}

	return false
}

func isMatchingPlaybackForWatchUpdate(progress models.PlaybackProgress, update models.WatchHistoryUpdate) bool {
	if strings.ToLower(progress.MediaType) != strings.ToLower(update.MediaType) {
		return false
	}

	if progress.ItemID == update.ItemID {
		return true
	}

	if update.MediaType == "movie" {
		return hasMatchingExternalID(progress.ExternalIDs, update.ExternalIDs)
	}

	if update.MediaType == "episode" {
		if progress.SeasonNumber != update.SeasonNumber || progress.EpisodeNumber != update.EpisodeNumber {
			return false
		}
		if progress.SeriesID != "" && update.SeriesID != "" && progress.SeriesID == update.SeriesID {
			return true
		}
		return hasMatchingExternalID(progress.ExternalIDs, update.ExternalIDs)
	}

	return false
}
