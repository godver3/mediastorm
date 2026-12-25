package history

import (
	"sort"
	"time"

	"novastream/models"
	"novastream/services/calendar"
)

const (
	// rewatchMinReplayGap separates a replay from the same viewing. Finishing an
	// already watched episode moves UpdatedAt but keeps WatchedAt, and so does
	// playing on through the credits, or resuming them later that evening.
	rewatchMinReplayGap = 12 * time.Hour

	// rewatchMinNextAge recognises a replay whose WatchedAt was moved forward by
	// a history sync (a scrobbled replay comes back as a new watch): the episode
	// after it was last watched long before.
	rewatchMinNextAge = 30 * 24 * time.Hour
)

// replayedEpisode reports whether a watched episode was played to the end again
// some time after it was first watched.
func replayedEpisode(item models.WatchHistoryItem) bool {
	return item.Watched && item.Source == models.WatchSourcePlayed && !item.WatchedAt.IsZero() &&
		item.UpdatedAt.Sub(item.WatchedAt) >= rewatchMinReplayGap
}

// latestRegularEpisode returns the regular (non-special) watched episode with
// the newest activity, which unlike WatchedAt includes replays.
func latestRegularEpisode(episodes []models.WatchHistoryItem) (models.WatchHistoryItem, bool) {
	var latest models.WatchHistoryItem
	found := false
	for _, ep := range episodes {
		if !ep.Watched || ep.SeasonNumber <= 0 {
			continue
		}
		if !found || watchHistoryActivityTime(ep).After(watchHistoryActivityTime(latest)) {
			latest, found = ep, true
		}
	}
	return latest, found
}

// addRewatchedSeries keeps series on the list whose first viewing is outside
// the recent window but which were replayed inside it: a replay does not move
// WatchedAt, so the window alone would drop them.
func (sb *seriesStateBuild) addRewatchedSeries(cutoff time.Time) {
	for seriesID, episodes := range sb.seriesLifetimeEpisodes {
		if _, ok := sb.seriesInfo[seriesID]; ok {
			continue
		}
		latest, ok := latestRegularEpisode(episodes)
		if ok && replayedEpisode(latest) && latest.UpdatedAt.After(cutoff) {
			sb.seriesInfo[seriesID] = latest
		}
	}
}

// findNextRewatchEpisode returns the episode that follows the one just
// rewatched, and that rewatched episode, when the newest activity in the series
// is a replay. episodes is the whole watched history, whatever its age. It
// returns nil when the last viewing was a first one or the series has no later
// released episode, so a finished show or a finished rewatch stays finished.
func findNextRewatchEpisode(
	seriesDetails *models.SeriesDetails,
	episodes []models.WatchHistoryItem,
	cutoff time.Time,
) (*models.EpisodeReference, models.WatchHistoryItem) {
	latest, ok := latestRegularEpisode(episodes)
	latestAt := watchHistoryActivityTime(latest)
	if seriesDetails == nil || !ok || latest.Source != models.WatchSourcePlayed || !latestAt.After(cutoff) {
		return nil, models.WatchHistoryItem{}
	}

	numbering := newEpisodeNumberingIndex(seriesDetails)
	season, episode := numbering.canonical(latest.SeasonNumber, latest.EpisodeNumber)
	ordered := orderedRegularEpisodes(seriesDetails)
	next := -1
	for i, ep := range ordered {
		if ep.SeasonNumber == season && ep.EpisodeNumber == episode {
			next = i + 1
			break
		}
	}
	if next <= 0 || next >= len(ordered) {
		return nil, models.WatchHistoryItem{}
	}
	following := ordered[next]
	latestSeason, latestEpisode := latestReleasedEpisodeOrder(seriesDetails)
	if episodeUnreleased(seriesDetails, following, latestSeason, latestEpisode) {
		return nil, models.WatchHistoryItem{}
	}

	if !replayedEpisode(latest) {
		var followingAt time.Time
		for _, ep := range episodes {
			s, e := numbering.canonical(ep.SeasonNumber, ep.EpisodeNumber)
			if ep.Watched && s == following.SeasonNumber && e == following.EpisodeNumber {
				if at := watchHistoryActivityTime(ep); at.After(followingAt) {
					followingAt = at
				}
			}
		}
		if followingAt.IsZero() || latestAt.Sub(followingAt) < rewatchMinNextAge {
			return nil, models.WatchHistoryItem{}
		}
	}
	return seriesEpisodeReference(seriesDetails, following), latest
}

// orderedRegularEpisodes flattens a series into season / episode order. Specials
// remain playable and resumable, but are not automatic next-up candidates,
// including when season containers use mixed numbering.
func orderedRegularEpisodes(seriesDetails *models.SeriesDetails) []models.SeriesEpisode {
	var all []models.SeriesEpisode
	for _, season := range seriesDetails.Seasons {
		for _, ep := range season.Episodes {
			if ep.SeasonNumber > 0 {
				all = append(all, ep)
			}
		}
	}
	sort.Slice(all, func(i, j int) bool {
		return compareEpisodeOrder(all[i].SeasonNumber, all[i].EpisodeNumber, all[j].SeasonNumber, all[j].EpisodeNumber) < 0
	})
	return all
}

// episodeUnreleased checks an episode against its precise air time. The latest
// released season and episode come from latestReleasedEpisodeOrder.
func episodeUnreleased(seriesDetails *models.SeriesDetails, ep models.SeriesEpisode, latestSeason, latestEpisode int) bool {
	if ep.AiredDate != "" {
		airs := calendar.ParseAirDateTime(ep.AiredDate, seriesDetails.Title.AirsTime, seriesDetails.Title.AirsTimezone)
		return !airs.IsZero() && airs.After(time.Now())
	}
	// TVDB often creates placeholder episodes for future seasons before they have
	// an air date. If an undated episode is ordered after the latest known
	// released episode, treat it as unreleased.
	return (latestSeason > 0 || latestEpisode > 0) &&
		compareEpisodeOrder(ep.SeasonNumber, ep.EpisodeNumber, latestSeason, latestEpisode) > 0
}

// seriesEpisodeReference converts a metadata episode to an EpisodeReference.
func seriesEpisodeReference(seriesDetails *models.SeriesDetails, ep models.SeriesEpisode) *models.EpisodeReference {
	ref := &models.EpisodeReference{
		Numbering:             ep.Numbering,
		SeasonNumber:          ep.SeasonNumber,
		EpisodeNumber:         ep.EpisodeNumber,
		AbsoluteEpisodeNumber: ep.AbsoluteEpisodeNumber,
		EpisodeID:             ep.ID,
		Title:                 ep.Name,
		Overview:              ep.Overview,
		RuntimeMinutes:        ep.Runtime,
		AirDate:               ep.AiredDate,
		Image:                 ep.Image,
	}
	if ep.AiredDate != "" {
		title := seriesDetails.Title
		utc := calendar.ParseAirDateTime(ep.AiredDate, title.AirsTime, title.AirsTimezone)
		if !utc.IsZero() {
			ref.AirDateTimeUTC = utc.Format(time.RFC3339)
			ref.AirTimeEstimated = title.AirsTime == "" || title.AirsTimezone == "" || utc.Format("15:04:05") == "23:59:59"
		}
	}
	return ref
}
