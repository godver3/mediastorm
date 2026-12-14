package metadata

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
	"novastream/services/calendar"
)

func (s *Service) enrichCachedTMDBEpisodeMetadata(ctx context.Context, details *models.SeriesDetails, requestedTMDBID int64) bool {
	if details == nil || details.EpisodeTMDBEnriched || s.tmdb == nil || !s.tmdb.isConfigured() {
		return false
	}
	tmdbID := details.Title.TMDBID
	if tmdbID <= 0 {
		tmdbID = requestedTMDBID
	}
	if tmdbID <= 0 {
		return false
	}
	changed, complete := s.enrichTMDBEpisodeMetadata(ctx, details, tmdbID)
	if complete {
		details.EpisodeTMDBEnriched = true
	}
	return changed || complete
}

type cachedTMDBSeasonDetails struct {
	Season   models.SeriesSeason `json:"season"`
	NotFound bool                `json:"notFound,omitempty"`
}

func (s *Service) cachedTMDBSeason(ctx context.Context, tmdbID int64, summary tmdbSeasonSummary) (models.SeriesSeason, bool, error) {
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return models.SeriesSeason{}, false, errors.New("tmdb api key not configured")
	}
	if s.cache == nil {
		season, err := s.tmdb.seriesSeasonDetails(ctx, tmdbID, summary)
		if isTMDBNotFound(err) {
			return models.SeriesSeason{}, false, nil
		}
		return season, err == nil, err
	}
	key := cacheKey("tmdb", "tv-season", "v1", s.tmdb.language, strconv.FormatInt(tmdbID, 10), strconv.Itoa(summary.Number))
	var cached cachedTMDBSeasonDetails
	if ok, _ := s.cache.get(key, &cached); ok {
		return cached.Season, !cached.NotFound, nil
	}

	value, err := s.singleflightCachedFetch(ctx, key, func() (any, error) {
		var cached cachedTMDBSeasonDetails
		if ok, _ := s.cache.get(key, &cached); ok {
			return cached, nil
		}
		season, err := s.tmdb.seriesSeasonDetails(ctx, tmdbID, summary)
		if err != nil {
			if isTMDBNotFound(err) {
				result := cachedTMDBSeasonDetails{NotFound: true}
				_ = s.cache.set(key, result)
				return result, nil
			}
			return cachedTMDBSeasonDetails{}, err
		}
		result := cachedTMDBSeasonDetails{Season: season}
		_ = s.cache.set(key, result)
		return result, nil
	})
	if err != nil {
		return models.SeriesSeason{}, false, err
	}
	result, _ := value.(cachedTMDBSeasonDetails)
	return result.Season, !result.NotFound, nil
}

func (s *Service) enrichTMDBEpisodeMetadata(ctx context.Context, details *models.SeriesDetails, tmdbID int64) (changed bool, complete bool) {
	if details == nil || tmdbID <= 0 || s.tmdb == nil || !s.tmdb.isConfigured() || len(details.Seasons) == 0 {
		return false, false
	}

	type seasonEpisodeResult struct {
		seasonNumber int
		episodes     []models.SeriesEpisode
		poster       *models.Image
		err          error
	}

	seasonCount := 0
	results := make(chan seasonEpisodeResult, len(details.Seasons))
	sem := make(chan struct{}, 5)
	var wg sync.WaitGroup

	for _, season := range details.Seasons {
		if season.Number < 0 || len(season.Episodes) == 0 {
			continue
		}
		seasonNumber := season.Number
		seasonName := season.Name
		episodeCount := season.EpisodeCount
		seasonCount++
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			tmdbSeason, found, err := s.cachedTMDBSeason(ctx, tmdbID, tmdbSeasonSummary{
				Number:       seasonNumber,
				Name:         seasonName,
				EpisodeCount: episodeCount,
			})
			if err != nil {
				results <- seasonEpisodeResult{seasonNumber: seasonNumber, err: err}
				return
			}
			if !found {
				results <- seasonEpisodeResult{seasonNumber: seasonNumber}
				return
			}

			episodes := make([]models.SeriesEpisode, 0, len(tmdbSeason.Episodes))
			for _, episode := range tmdbSeason.Episodes {
				if episode.EpisodeNumber <= 0 {
					continue
				}
				episodes = append(episodes, episode)
			}
			results <- seasonEpisodeResult{seasonNumber: seasonNumber, episodes: episodes, poster: tmdbSeason.Image}
		}()
	}

	if seasonCount == 0 {
		return false, false
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var tmdbEpisodes []models.SeriesEpisode
	failedSeasons := 0
	changeCount := 0
	for result := range results {
		if result.err != nil {
			failedSeasons++
			log.Printf("[metadata] TMDB episode metadata fetch failed tmdbId=%d season=%d err=%v", tmdbID, result.seasonNumber, result.err)
			continue
		}
		if len(result.episodes) > 0 {
			tmdbEpisodes = append(tmdbEpisodes, result.episodes...)
		}
		if applyTMDBSeasonPoster(details, result.seasonNumber, result.poster) {
			changeCount++
		}
	}
	if len(tmdbEpisodes) == 0 {
		return changeCount > 0, failedSeasons == 0
	}

	// TMDB episodes claimed by an exact season/episode match can't also be
	// attached to another episode through a looser fallback (air date, title):
	// a TVDB-only special airing alongside a regular episode would otherwise
	// share its TMDB ID, and watch-history imports keyed by that ID then land
	// on the special instead of the real episode.
	claimed := make(map[int64]bool)
	for i := range details.Seasons {
		for _, episode := range details.Seasons[i].Episodes {
			for _, candidate := range tmdbEpisodes {
				if candidate.TMDBID > 0 && candidate.SeasonNumber == episode.SeasonNumber && candidate.EpisodeNumber == episode.EpisodeNumber {
					claimed[candidate.TMDBID] = true
				}
			}
		}
	}
	for i := range details.Seasons {
		for j := range details.Seasons[i].Episodes {
			episode := &details.Seasons[i].Episodes[j]
			tmdbEpisode := matchTMDBEpisodeMetadata(*episode, tmdbEpisodes, claimed)
			if tmdbEpisode == nil {
				continue
			}
			if tmdbEpisode.TMDBID > 0 && episode.TMDBID != tmdbEpisode.TMDBID {
				episode.TMDBID = tmdbEpisode.TMDBID
				changeCount++
			}
			if episode.TMDBSeasonNumber != tmdbEpisode.SeasonNumber || episode.TMDBEpisodeNumber != tmdbEpisode.EpisodeNumber {
				episode.TMDBSeasonNumber = tmdbEpisode.SeasonNumber
				episode.TMDBEpisodeNumber = tmdbEpisode.EpisodeNumber
				changeCount++
			}
			if tmdbEpisode.Image != nil && strings.TrimSpace(tmdbEpisode.Image.URL) != "" &&
				(episode.Image == nil || episode.Image.URL != tmdbEpisode.Image.URL) {
				image := *tmdbEpisode.Image
				episode.Image = &image
				changeCount++
			}
		}
	}

	if changeCount > 0 {
		log.Printf("[metadata] enriched TMDB episode metadata tmdbId=%d changed=%d", tmdbID, changeCount)
	}
	return changeCount > 0, failedSeasons == 0
}

func matchTMDBEpisodeMetadata(episode models.SeriesEpisode, candidates []models.SeriesEpisode, claimed map[int64]bool) *models.SeriesEpisode {
	var absolute, airedDate, title *models.SeriesEpisode
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.SeasonNumber == episode.SeasonNumber && candidate.EpisodeNumber == episode.EpisodeNumber {
			return candidate
		}
		// Fallbacks never cross between specials and regular seasons, and never
		// reuse a TMDB episode another episode matched exactly.
		if (candidate.SeasonNumber == 0) != (episode.SeasonNumber == 0) || claimed[candidate.TMDBID] {
			continue
		}
		if absolute == nil && episode.AbsoluteEpisodeNumber > 0 && candidate.EpisodeNumber == episode.AbsoluteEpisodeNumber {
			absolute = candidate
		}
		if airedDate == nil && strings.TrimSpace(episode.AiredDate) != "" && candidate.AiredDate == episode.AiredDate {
			airedDate = candidate
		}
		if title == nil && strings.TrimSpace(episode.Name) != "" && strings.EqualFold(strings.TrimSpace(candidate.Name), strings.TrimSpace(episode.Name)) {
			title = candidate
		}
	}
	if absolute != nil {
		return absolute
	}
	if airedDate != nil {
		return airedDate
	}
	return title
}

// populateAiredDateTimeUTC sets AiredDateTimeUTC on every episode using the
// series' air time and timezone so the frontend can do precise UTC comparisons.
func populateAiredDateTimeUTC(details *models.SeriesDetails) {
	airsTime := details.Title.AirsTime
	airsTimezone := details.Title.AirsTimezone
	for i := range details.Seasons {
		for j := range details.Seasons[i].Episodes {
			ep := &details.Seasons[i].Episodes[j]
			if ep.AiredDate == "" {
				continue
			}
			utc := calendar.ParseAirDateTime(ep.AiredDate, airsTime, airsTimezone)
			if !utc.IsZero() {
				ep.AiredDateTimeUTC = utc.Format(time.RFC3339)
			}
		}
	}
}
