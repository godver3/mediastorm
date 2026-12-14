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

func canonicalSeriesExternalIDs(seriesID, itemID string, extIDs map[string]string) map[string]string {
	return mediaidentity.CanonicalSeriesExternalIDs(seriesID, itemID, extIDs)
}

func seriesProviderAndID(seriesID string) (string, string) {
	return mediaidentity.SeriesProviderAndID(seriesID)
}

func hasContradictorySeriesExternalIDs(seriesID, itemID string, extIDs map[string]string) bool {
	return mediaidentity.HasContradictorySeriesExternalIDs(seriesID, itemID, extIDs)
}

func enrichSeriesWatchStateArtwork(state *models.SeriesWatchState, title *models.Title) {
	if state == nil || title == nil {
		return
	}
	if title.Poster != nil {
		state.PosterURL = title.Poster.URL
	}
	if title.TextPoster != nil {
		state.TextPosterURL = title.TextPoster.URL
	}
	if title.Backdrop != nil {
		state.BackdropURL = title.Backdrop.URL
	}
	if title.TextBackdrop != nil {
		state.TextBackdropURL = title.TextBackdrop.URL
	}
	if title.Logo != nil {
		state.LogoURL = title.Logo.URL
	}

	seen := make(map[string]struct{})
	state.BackdropURLs = state.BackdropURLs[:0]
	for _, image := range title.Backdrops {
		if image.URL == "" {
			continue
		}
		if _, ok := seen[image.URL]; ok {
			continue
		}
		seen[image.URL] = struct{}{}
		state.BackdropURLs = append(state.BackdropURLs, image.URL)
	}
}

// countTotalEpisodes counts the total number of released episodes in a series,
// excluding specials (season 0). Only counts episodes that have aired.
// enrichEpisodeFromMetadata fills in missing episode fields (title, overview,
// runtime, air date) from series metadata.
func enrichEpisodeFromMetadata(ref *models.EpisodeReference, details *models.SeriesDetails) {
	if ref == nil || details == nil {
		return
	}
	for _, season := range details.Seasons {
		for _, ep := range season.Episodes {
			if ep.SeasonNumber == ref.SeasonNumber && ep.EpisodeNumber == ref.EpisodeNumber {
				applyEpisodeMetadata(ref, ep)
				return
			}
		}
	}
	if ref.AbsoluteEpisodeNumber > 0 {
		if ep, ok := findEpisodeByAbsoluteNumber(details, ref.AbsoluteEpisodeNumber); ok {
			applyEpisodeMetadata(ref, ep)
		}
		return
	}
	if ref.EpisodeNumber > 0 {
		if ep, ok := findEpisodeByAbsoluteNumber(details, ref.EpisodeNumber); ok && legacyAbsoluteRemapAllowed(ref.SeasonNumber, ep.SeasonNumber) {
			log.Printf("[history] normalized legacy absolute episode S%02dE%02d to S%02dE%02d (abs: %d)",
				ref.SeasonNumber, ref.EpisodeNumber, ep.SeasonNumber, ep.EpisodeNumber, ep.AbsoluteEpisodeNumber)
			applyEpisodeMetadata(ref, ep)
		}
	}
}

// episodeNumberingIndex reconciles episodes that were recorded under a series'
// absolute episode numbering back to canonical season-relative numbers. This is
// common for long-running anime (e.g. One Piece) where some clients/scrobbles
// record progress as S23E1163 while watch history uses S23E08.
type episodeNumberingIndex struct {
	valid    map[string]struct{} // keys of real season-relative episodes
	absolute map[int][2]int      // absolute number -> {season, episode}
}

func newEpisodeNumberingIndex(details *models.SeriesDetails) *episodeNumberingIndex {
	idx := &episodeNumberingIndex{
		valid:    make(map[string]struct{}),
		absolute: make(map[int][2]int),
	}
	if details == nil {
		return idx
	}
	for _, season := range details.Seasons {
		for _, ep := range season.Episodes {
			idx.valid[episodeKey(ep.SeasonNumber, ep.EpisodeNumber)] = struct{}{}
			if ep.AbsoluteEpisodeNumber > 0 {
				idx.absolute[ep.AbsoluteEpisodeNumber] = [2]int{ep.SeasonNumber, ep.EpisodeNumber}
			}
		}
	}
	return idx
}

// canonical returns the season-relative season/episode for the given numbers. It
// returns the input unchanged when it already references a real episode, and only
// remaps when the episode number matches a known absolute episode number.
func (idx *episodeNumberingIndex) canonical(season, episode int) (int, int) {
	if idx == nil || season <= 0 || episode <= 0 {
		return season, episode
	}
	if _, ok := idx.valid[episodeKey(season, episode)]; ok {
		return season, episode
	}
	if mapped, ok := idx.absolute[episode]; ok && legacyAbsoluteRemapAllowed(season, mapped[0]) {
		return mapped[0], mapped[1]
	}
	return season, episode
}

// legacyAbsoluteRemapAllowed rejects reading a season-relative episode number
// as an absolute number when that would move it to an earlier season. Absolute
// numbers only grow across seasons, so a legacy S23E1163 maps forward or within
// S23; an S17E03 missing from stale or truncated metadata is not absolute #3.
func legacyAbsoluteRemapAllowed(season, mappedSeason int) bool {
	return season <= 0 || mappedSeason >= season
}

func findEpisodeByAbsoluteNumber(details *models.SeriesDetails, absoluteEpisodeNumber int) (models.SeriesEpisode, bool) {
	if details == nil || absoluteEpisodeNumber <= 0 {
		return models.SeriesEpisode{}, false
	}
	for _, season := range details.Seasons {
		for _, ep := range season.Episodes {
			if ep.AbsoluteEpisodeNumber == absoluteEpisodeNumber {
				return ep, true
			}
		}
	}
	return models.SeriesEpisode{}, false
}

func applyEpisodeMetadata(ref *models.EpisodeReference, ep models.SeriesEpisode) {
	if ref == nil {
		return
	}
	ref.Numbering = ep.Numbering
	ref.SeasonNumber = ep.SeasonNumber
	ref.EpisodeNumber = ep.EpisodeNumber
	if ep.AbsoluteEpisodeNumber > 0 {
		ref.AbsoluteEpisodeNumber = ep.AbsoluteEpisodeNumber
	}
	if ref.Title == "" {
		ref.Title = ep.Name
	}
	if ref.Overview == "" {
		ref.Overview = ep.Overview
	}
	if ref.RuntimeMinutes == 0 && ep.Runtime > 0 {
		ref.RuntimeMinutes = ep.Runtime
	}
	if ref.AirDate == "" {
		ref.AirDate = ep.AiredDate
	}
	if ref.Image == nil && ep.Image != nil {
		ref.Image = ep.Image
	}
	if ep.TVDBID > 0 {
		ref.TvdbID = fmt.Sprintf("%d", ep.TVDBID)
	}
	if ref.EpisodeID == "" {
		ref.EpisodeID = ep.ID
	}
}

// releasedEpisodeSet is the set of aired regular-season episodes that make up
// a series' total episode count.
func releasedEpisodeSet(seriesDetails *models.SeriesDetails) *models.ReleasedEpisodeSet {
	if seriesDetails == nil {
		return models.NewReleasedEpisodeSet(nil)
	}
	var released []models.ReleasedEpisode
	add := func(ep models.SeriesEpisode) {
		released = append(released, models.ReleasedEpisode{
			Season: ep.SeasonNumber, Episode: ep.EpisodeNumber, Absolute: ep.AbsoluteEpisodeNumber,
		})
	}
	now := time.Now()
	latestReleasedSeason, latestReleasedEpisode := latestReleasedEpisodeOrder(seriesDetails)
	for _, season := range seriesDetails.Seasons {
		// Skip specials (season 0)
		if season.Number == 0 {
			continue
		}
		for _, ep := range season.Episodes {
			// Only count episodes that have aired
			if ep.AiredDate != "" {
				if airDate, err := time.Parse("2006-01-02", ep.AiredDate); err == nil {
					if airDate.Before(now) || airDate.Equal(now) {
						add(ep)
					}
				} else {
					// If we can't parse the date, assume it's released
					add(ep)
				}
			} else if latestReleasedSeason == 0 && latestReleasedEpisode == 0 ||
				compareEpisodeOrder(ep.SeasonNumber, ep.EpisodeNumber, latestReleasedSeason, latestReleasedEpisode) <= 0 {
				// Older catalog entries occasionally lack dates; keep counting those.
				// But do not count undated placeholder episodes that appear after the
				// latest known released episode.
				add(ep)
			}
		}
	}
	return models.NewReleasedEpisodeSet(released)
}

func latestReleasedEpisodeOrder(seriesDetails *models.SeriesDetails) (int, int) {
	if seriesDetails == nil {
		return 0, 0
	}

	now := time.Now()
	latestSeason := 0
	latestEpisode := 0
	for _, season := range seriesDetails.Seasons {
		if season.Number == 0 {
			continue
		}
		for _, ep := range season.Episodes {
			if strings.TrimSpace(ep.AiredDate) == "" {
				continue
			}
			airDate, err := time.Parse("2006-01-02", ep.AiredDate)
			if err != nil {
				continue
			}
			if airDate.After(now) {
				continue
			}
			if compareEpisodeOrder(ep.SeasonNumber, ep.EpisodeNumber, latestSeason, latestEpisode) > 0 {
				latestSeason = ep.SeasonNumber
				latestEpisode = ep.EpisodeNumber
			}
		}
	}
	return latestSeason, latestEpisode
}

// countLifetimeWatchedEpisodes counts distinct regular-season episodes watched
// across the series' whole history plus the windowed episode list (which
// already carries canonical numbering), skipping corrupted gaps that were
// promoted to watched only for next-episode selection.
//
// When released is non-empty, only watched episodes in it count: the result is
// subtracted from released.Len() for the unwatched badge, so a history row for
// an episode the catalog does not list must not reduce it.
func countLifetimeWatchedEpisodes(lifetime, windowed []models.WatchHistoryItem, promoted map[string]struct{}, numbering *episodeNumberingIndex, released *models.ReleasedEpisodeSet) int {
	seen := make(map[string]struct{}, len(lifetime))
	add := func(ep models.WatchHistoryItem) {
		season, episode := numbering.canonical(ep.SeasonNumber, ep.EpisodeNumber)
		if season <= 0 || episode <= 0 {
			return
		}
		if released.Len() > 0 && !released.Contains(season, episode) {
			return
		}
		key := episodeKey(season, episode)
		if _, skip := promoted[key]; skip {
			return
		}
		seen[key] = struct{}{}
	}
	for _, ep := range lifetime {
		add(ep)
	}
	for _, ep := range windowed {
		if ep.Watched {
			add(ep)
		}
	}
	return len(seen)
}

func normaliseEpisode(ref models.EpisodeReference) models.EpisodeReference {
	if ref.SeasonNumber < 0 {
		ref.SeasonNumber = 0
	}
	if ref.EpisodeNumber < 0 {
		ref.EpisodeNumber = 0
	}
	ref.Title = strings.TrimSpace(ref.Title)
	ref.Overview = strings.TrimSpace(ref.Overview)
	ref.EpisodeID = strings.TrimSpace(ref.EpisodeID)
	ref.TvdbID = strings.TrimSpace(ref.TvdbID)
	if ref.WatchedAt.IsZero() {
		ref.WatchedAt = time.Now().UTC()
	} else {
		ref.WatchedAt = ref.WatchedAt.UTC()
	}
	ref.AirDate = strings.TrimSpace(ref.AirDate)
	if ref.RuntimeMinutes < 0 {
		ref.RuntimeMinutes = 0
	}
	return ref
}

func normaliseState(state models.SeriesWatchState) models.SeriesWatchState {
	state.SeriesID = strings.TrimSpace(state.SeriesID)
	state.SeriesTitle = strings.TrimSpace(state.SeriesTitle)
	state.PosterURL = strings.TrimSpace(state.PosterURL)
	state.BackdropURL = strings.TrimSpace(state.BackdropURL)
	if state.Year < 0 {
		state.Year = 0
	}
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = time.Now().UTC()
	} else {
		state.UpdatedAt = state.UpdatedAt.UTC()
	}
	state.LastWatched = normaliseEpisode(state.LastWatched)
	if state.NextEpisode != nil {
		next := normaliseEpisode(*state.NextEpisode)
		state.NextEpisode = &next
	}
	if state.WatchedEpisodes == nil {
		state.WatchedEpisodes = make(map[string]models.EpisodeReference)
	} else {
		cleaned := make(map[string]models.EpisodeReference, len(state.WatchedEpisodes))
		for key, episode := range state.WatchedEpisodes {
			cleaned[strings.TrimSpace(key)] = normaliseEpisode(episode)
		}
		state.WatchedEpisodes = cleaned
	}
	return state
}

// Watch History Methods (unified manual watch tracking for all media)

// ListWatchHistory returns all watched items for a user.
func (s *Service) ListWatchHistory(userID string) ([]models.WatchHistoryItem, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	items := make([]models.WatchHistoryItem, 0)
	if perUser, ok := s.watchHistory[userID]; ok {
		items = make([]models.WatchHistoryItem, 0, len(perUser))
		for _, item := range perUser {
			items = append(items, item)
		}
	}

	// Sort by most recently watched
	sort.Slice(items, func(i, j int) bool {
		if items[i].WatchedAt.Equal(items[j].WatchedAt) {
			return items[i].ID < items[j].ID
		}
		return items[i].WatchedAt.After(items[j].WatchedAt)
	})

	return items, nil
}

// WatchHistoryPage represents a paginated response of watch history items.
type WatchHistoryPage struct {
	Items      []models.WatchHistoryItem `json:"items"`
	Total      int                       `json:"total"`
	Page       int                       `json:"page"`
	PageSize   int                       `json:"pageSize"`
	TotalPages int                       `json:"totalPages"`
}
