package history

import (
	"novastream/models"
)

func (sb *seriesStateBuild) planMetadataLookups() {

	// Also consider series with only in-progress items (no completed episodes).
	// Without other watch history, a below-floor episode is a sample rather than
	// a started show, so it doesn't put the series on continue watching.
	for seriesID, prog := range sb.inProgressBySeriesCache {
		if _, exists := sb.seriesInfo[seriesID]; exists {
			continue
		}
		if !MeetsResumeFloor(prog.Position, prog.PercentWatched) {
			delete(sb.inProgressBySeriesCache, seriesID)
			continue
		}
		if prog.SeriesName != "" {
			// Create a minimal watch history item for metadata purposes
			sb.seriesInfo[seriesID] = models.WatchHistoryItem{
				SeriesID:      prog.SeriesID,
				SeriesName:    prog.SeriesName,
				ExternalIDs:   prog.ExternalIDs,
				Year:          prog.Year,
				SeasonNumber:  prog.SeasonNumber,
				EpisodeNumber: prog.EpisodeNumber,
			}
		}
	}

	recordingTitleSet := sb.s.recordingTitleSetForUser(sb.userID)

	// Collect movies that need processing (filter out <5% watched and hidden)

	for i := range sb.progressItems {
		prog := &sb.progressItems[i]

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
			sb.moviesToProcess = append(sb.moviesToProcess, prog)
		}
	}

	// === PARALLEL METADATA LOOKUPS ===
	// Use a semaphore to limit concurrent metadata requests
	const maxConcurrent = 10
	sb.sem = make(chan struct{}, maxConcurrent)

	// Results will be collected here

	for seriesID := range sb.seriesInfo {
		sb.seriesTasks = append(sb.seriesTasks, seriesTask{
			seriesID:   seriesID,
			info:       sb.seriesInfo[seriesID],
			episodes:   sb.seriesEpisodes[seriesID],
			lifetime:   sb.seriesLifetimeEpisodes[seriesID],
			unwatched:  sb.seriesLifetimeUnwatched[seriesID],
			history:    sb.seriesHistory[seriesID],
			activityAt: sb.seriesActivityAt[seriesID],
			inProgress: sb.inProgressBySeriesCache[seriesID],
			promoted:   sb.promotedCorruptedGapsBySeries[seriesID],
			returning:  sb.returningSeries[seriesID],
		})
	}
}
