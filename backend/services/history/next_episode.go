package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/calendar"
)

// findNextUnwatchedEpisode finds the next unwatched episode after the most recently watched one.
func (s *Service) findNextUnwatchedEpisode(
	seriesDetails *models.SeriesDetails,
	lastWatched models.WatchHistoryItem,
	watchedEpisodes []models.WatchHistoryItem,
) *models.EpisodeReference {
	if seriesDetails == nil {
		return nil
	}

	// History can legitimately contain both season-relative and absolute-numbered
	// rows for the same episode (for example One Piece S23E18 and S23E1173).
	// Keep the source rows intact, but canonicalize their numbering for the
	// derived on-deck calculation so an absolute-numbered latest row can still be
	// located in season metadata.
	numbering := newEpisodeNumberingIndex(seriesDetails)
	lastWatchedSeason, lastWatchedEpisode := numbering.canonical(lastWatched.SeasonNumber, lastWatched.EpisodeNumber)
	if lastWatchedSeason <= 0 {
		// Imported specials must not seed a queue of more specials or restart
		// the regular series. Continue from the newest regular watched episode.
		var regular *models.WatchHistoryItem
		for i := range watchedEpisodes {
			ep := &watchedEpisodes[i]
			if ep.SeasonNumber > 0 && (regular == nil || ep.WatchedAt.After(regular.WatchedAt)) {
				regular = ep
			}
		}
		if regular == nil {
			return nil
		}
		lastWatchedSeason, lastWatchedEpisode = numbering.canonical(regular.SeasonNumber, regular.EpisodeNumber)
	}

	// Build set of watched episodes for O(1) lookup
	watchedSet := make(map[string]bool)
	for _, ep := range watchedEpisodes {
		if ep.SeasonNumber <= 0 {
			continue
		}
		season, episode := numbering.canonical(ep.SeasonNumber, ep.EpisodeNumber)
		key := episodeKey(season, episode)
		watchedSet[key] = true
	}

	// Flatten all episodes in series order
	type orderedEpisode struct {
		season  int
		episode int
		details models.SeriesEpisode
	}
	var allEpisodes []orderedEpisode

	for _, season := range seriesDetails.Seasons {
		for _, ep := range season.Episodes {
			// Specials remain playable/resumable, but are not automatic next-up
			// candidates, including when season containers use mixed numbering.
			if ep.SeasonNumber <= 0 {
				continue
			}
			allEpisodes = append(allEpisodes, orderedEpisode{
				season:  ep.SeasonNumber,
				episode: ep.EpisodeNumber,
				details: ep,
			})
		}
	}

	// Sort by season, then episode number
	sort.Slice(allEpisodes, func(i, j int) bool {
		if allEpisodes[i].season != allEpisodes[j].season {
			return allEpisodes[i].season < allEpisodes[j].season
		}
		return allEpisodes[i].episode < allEpisodes[j].episode
	})

	latestReleasedSeason, latestReleasedEpisode := latestReleasedEpisodeOrder(seriesDetails)

	// Find the last watched episode in the list, then scan forward for next unwatched.
	// Track the first unreleased episode as a fallback so the frontend can show
	// "coming soon" instead of hiding the series entirely.
	foundLast := false
	var firstUnreleased *models.EpisodeReference
	for _, ep := range allEpisodes {
		if ep.season == lastWatchedSeason && ep.episode == lastWatchedEpisode {
			foundLast = true
			continue
		}

		if foundLast {
			key := episodeKey(ep.season, ep.episode)
			if watchedSet[key] {
				continue
			}

			// Check if this episode is unreleased using precise air time
			isUnreleased := false
			if ep.details.AiredDate != "" {
				airDateTime := calendar.ParseAirDateTime(ep.details.AiredDate, seriesDetails.Title.AirsTime, seriesDetails.Title.AirsTimezone)
				if !airDateTime.IsZero() && airDateTime.After(time.Now()) {
					isUnreleased = true
				}
			} else if latestReleasedSeason > 0 || latestReleasedEpisode > 0 {
				// TVDB often creates placeholder episodes for future seasons before
				// they have an air date. If an undated episode is ordered after the
				// latest known released episode, treat it as unreleased.
				if compareEpisodeOrder(ep.season, ep.episode, latestReleasedSeason, latestReleasedEpisode) > 0 {
					isUnreleased = true
				}
			}

			ref := &models.EpisodeReference{
				Numbering:             ep.details.Numbering,
				SeasonNumber:          ep.details.SeasonNumber,
				EpisodeNumber:         ep.details.EpisodeNumber,
				AbsoluteEpisodeNumber: ep.details.AbsoluteEpisodeNumber,
				EpisodeID:             ep.details.ID,
				Title:                 ep.details.Name,
				Overview:              ep.details.Overview,
				RuntimeMinutes:        ep.details.Runtime,
				AirDate:               ep.details.AiredDate,
				Image:                 ep.details.Image,
			}
			if ep.details.AiredDate != "" {
				utc := calendar.ParseAirDateTime(ep.details.AiredDate, seriesDetails.Title.AirsTime, seriesDetails.Title.AirsTimezone)
				if !utc.IsZero() {
					ref.AirDateTimeUTC = utc.Format(time.RFC3339)
					ref.AirTimeEstimated = seriesDetails.Title.AirsTime == "" || seriesDetails.Title.AirsTimezone == "" || utc.Format("15:04:05") == "23:59:59"
				}
			}

			if isUnreleased {
				// Remember the first unreleased episode as fallback
				if firstUnreleased == nil {
					firstUnreleased = ref
				}
				continue
			}

			// Found a released, unwatched episode
			return ref
		}
	}

	// No released unwatched episode found. Only surface an upcoming episode when
	// it is close enough to be considered "coming soon"; otherwise omit the item
	// from continue watching until a nearer follow-up exists.
	if releaseTime, ok := continueWatchingComingSoonTime(firstUnreleased); ok {
		firstUnreleased.AirDateTimeUTC = releaseTime.Format(time.RFC3339)
		return firstUnreleased
	}
	return nil
}

// convertToEpisodeRef converts a WatchHistoryItem to an EpisodeReference.
func (s *Service) convertToEpisodeRef(item models.WatchHistoryItem) models.EpisodeReference {
	tvdbID := ""
	if item.ExternalIDs != nil {
		if id, ok := item.ExternalIDs["tvdb"]; ok {
			tvdbID = id
		}
	}

	return models.EpisodeReference{
		SeasonNumber:  item.SeasonNumber,
		EpisodeNumber: item.EpisodeNumber,
		Title:         item.Name,
		WatchedAt:     item.WatchedAt,
		TvdbID:        tvdbID,
	}
}

// enrichEpisodeFromMetadata adds metadata details to an episode reference.
func (s *Service) enrichEpisodeFromMetadata(episodeRef *models.EpisodeReference, seriesDetails *models.SeriesDetails) {
	if episodeRef == nil || seriesDetails == nil {
		return
	}

	if episodeRef.Numbering != nil && !models.SameEpisodeNumbering(episodeRef.Numbering, seriesDetails.Numbering) {
		return
	}
	// Find the matching episode in metadata
	for _, season := range seriesDetails.Seasons {
		if season.Number == episodeRef.SeasonNumber {
			for _, episode := range season.Episodes {
				if episode.EpisodeNumber == episodeRef.EpisodeNumber {
					applyEpisodeMetadata(episodeRef, episode)
					return
				}
			}
		}
	}

	if episodeRef.AbsoluteEpisodeNumber > 0 {
		if episode, ok := findEpisodeByAbsoluteNumber(seriesDetails, episodeRef.AbsoluteEpisodeNumber); ok {
			applyEpisodeMetadata(episodeRef, episode)
		}
		return
	}
	if episodeRef.EpisodeNumber > 0 {
		if episode, ok := findEpisodeByAbsoluteNumber(seriesDetails, episodeRef.EpisodeNumber); ok {
			log.Printf("[history] normalized legacy absolute episode S%02dE%02d to S%02dE%02d (abs: %d)",
				episodeRef.SeasonNumber, episodeRef.EpisodeNumber, episode.SeasonNumber, episode.EpisodeNumber, episode.AbsoluteEpisodeNumber)
			applyEpisodeMetadata(episodeRef, episode)
		}
	}
}

func (s *Service) ensureUserLocked(userID string) map[string]models.SeriesWatchState {
	perUser, ok := s.states[userID]
	if !ok {
		perUser = make(map[string]models.SeriesWatchState)
		s.states[userID] = perUser
	}
	return perUser
}

func (s *Service) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpAllWatchStateRevisionsLocked()

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.states = make(map[string]map[string]models.SeriesWatchState)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open history: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("read history: %w", err)
	}
	if len(data) == 0 {
		s.states = make(map[string]map[string]models.SeriesWatchState)
		return nil
	}

	var decoded map[string]map[string]models.SeriesWatchState
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("decode history: %w", err)
	}

	s.states = make(map[string]map[string]models.SeriesWatchState, len(decoded))
	for userID, perUser := range decoded {
		cleanedUserID := strings.TrimSpace(userID)
		if cleanedUserID == "" {
			continue
		}
		perSeries := make(map[string]models.SeriesWatchState, len(perUser))
		for seriesID, state := range perUser {
			state = normaliseState(state)
			perSeries[seriesID] = state
		}
		s.states[cleanedUserID] = perSeries
	}

	return nil
}

func (s *Service) saveLocked() error {
	data, err := json.MarshalIndent(s.states, "", "  ")
	if err != nil {
		return fmt.Errorf("encode history: %w", err)
	}

	if err := writeFileAtomic(s.path, data, 0o644); err != nil {
		return fmt.Errorf("write history: %w", err)
	}

	return nil
}

func episodeKey(season, episode int) string {
	return fmt.Sprintf("s%02de%02d", season, episode)
}

func compareEpisodeOrder(seasonA, episodeA, seasonB, episodeB int) int {
	if seasonA != seasonB {
		return seasonA - seasonB
	}
	return episodeA - episodeB
}

// buildCanonicalSeriesIDMap scans watch history and progress items to find series
// that share the same IMDB or TVDB external IDs but have different seriesID values
// (e.g., "tvdb:series:353546" from the player vs "tmdb:tv:82728" from Trakt sync).
// Returns a map from each seriesID to its canonical (preferred) ID.
func buildCanonicalSeriesIDMap(items []models.WatchHistoryItem, progressItems []models.PlaybackProgress) map[string]string {
	// Map external ID -> list of seriesIDs that reference it
	type seriesEntry struct {
		seriesID string
		hasMore  bool // has richer external IDs
	}
	imdbToSeries := make(map[string][]string)
	tvdbToSeries := make(map[string][]string)
	tmdbToSeries := make(map[string][]string)
	seriesExternalIDCount := make(map[string]int) // track richness

	recordIDs := func(seriesID string, extIDs map[string]string, countOverride ...int) {
		if seriesID == "" || extIDs == nil {
			return
		}
		count := 0
		if id, ok := extIDs["imdb"]; ok && id != "" {
			imdbToSeries[id] = append(imdbToSeries[id], seriesID)
			count++
		}
		if id, ok := extIDs["tvdb"]; ok && id != "" {
			tvdbToSeries[id] = append(tvdbToSeries[id], seriesID)
			count++
		}
		if id, ok := extIDs["tmdb"]; ok && id != "" {
			tmdbToSeries[id] = append(tmdbToSeries[id], seriesID)
			count++
		}
		if len(countOverride) > 0 {
			count = countOverride[0]
		}
		if existing, ok := seriesExternalIDCount[seriesID]; !ok || count > existing {
			seriesExternalIDCount[seriesID] = count
		}
	}

	recordSeriesAliases := func(seriesID, itemID string, extIDs map[string]string) {
		canonicalExtIDs := canonicalSeriesExternalIDs(seriesID, itemID, extIDs)
		canonicalSeriesID := mediaidentity.Resolve(mediaidentity.Input{
			MediaType:   "series",
			ID:          seriesID,
			ExternalIDs: canonicalExtIDs,
		}).ID
		if canonicalSeriesID == "" {
			canonicalSeriesID = seriesID
		}
		if seriesID != canonicalSeriesID {
			recordIDs(seriesID, canonicalExtIDs, 0)
		} else {
			recordIDs(seriesID, canonicalExtIDs)
		}
		if canonicalExtIDs == nil {
			return
		}
		recordIDs(canonicalSeriesID, canonicalExtIDs)
		if id := strings.TrimSpace(canonicalExtIDs["tmdb"]); id != "" {
			recordIDs("tmdb:tv:"+id, canonicalExtIDs)
		}
		if id := strings.TrimSpace(canonicalExtIDs["tvdb"]); id != "" {
			recordIDs("tvdb:series:"+id, canonicalExtIDs)
		}
		if id := strings.TrimSpace(canonicalExtIDs["imdb"]); id != "" {
			recordIDs(id, canonicalExtIDs)
		}
	}

	for _, item := range items {
		if item.MediaType == "episode" && item.SeriesID != "" {
			recordSeriesAliases(item.SeriesID, item.ItemID, item.ExternalIDs)
		}
	}
	for _, prog := range progressItems {
		if isSeriesLevelPlaybackMarker(prog) {
			continue
		}
		if (prog.MediaType == "episode" || prog.SeasonNumber > 0) && prog.SeriesID != "" {
			recordSeriesAliases(prog.SeriesID, prog.ItemID, prog.ExternalIDs)
		}
	}

	// Build union-find: group seriesIDs that share an external ID
	// Pick the one with the most external IDs as canonical (richer metadata)
	canonical := make(map[string]string)

	mergeGroup := func(group []string) {
		if len(group) < 2 {
			return
		}
		// Deduplicate
		seen := make(map[string]bool)
		var unique []string
		for _, id := range group {
			if !seen[id] {
				seen[id] = true
				unique = append(unique, id)
			}
		}
		if len(unique) < 2 {
			return
		}
		// Pick canonical: prefer the one with the most external IDs, then the
		// most display-compatible provider when aliases have equivalent data.
		best := unique[0]
		for _, id := range unique[1:] {
			if seriesExternalIDCount[id] > seriesExternalIDCount[best] ||
				(seriesExternalIDCount[id] == seriesExternalIDCount[best] && preferProgressID(id, best)) {
				best = id
			}
		}
		for _, id := range unique {
			canonical[id] = best
		}
	}

	for _, group := range imdbToSeries {
		mergeGroup(group)
	}
	for _, group := range tvdbToSeries {
		mergeGroup(group)
	}
	for _, group := range tmdbToSeries {
		mergeGroup(group)
	}

	// Ensure every seriesID maps to something (itself if not in a group)
	addSelf := func(seriesID string) {
		if _, ok := canonical[seriesID]; !ok {
			canonical[seriesID] = seriesID
		}
	}
	for _, item := range items {
		if item.SeriesID != "" {
			addSelf(item.SeriesID)
		}
	}
	for _, prog := range progressItems {
		if prog.SeriesID != "" {
			addSelf(prog.SeriesID)
		}
	}
	return canonical
}

// resolveCanonicalID looks up a seriesID in the canonical map, returning
// the canonical ID or the original ID if not found.
func resolveCanonicalID(canonical map[string]string, seriesID string) string {
	if resolved, ok := canonical[seriesID]; ok {
		return resolved
	}
	return seriesID
}
