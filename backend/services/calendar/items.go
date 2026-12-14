package calendar

import (
	"context"
	"fmt"
	"novastream/models"
	"strconv"
	"strings"
	"time"
)

func calendarBackdropURL(title *models.Title) string {
	if title == nil {
		return ""
	}
	if title.Backdrop != nil && title.Backdrop.URL != "" {
		return title.Backdrop.URL
	}
	for _, backdrop := range title.Backdrops {
		if backdrop.URL != "" {
			return backdrop.URL
		}
	}
	if title.TextBackdrop != nil && title.TextBackdrop.URL != "" {
		return title.TextBackdrop.URL
	}
	return ""
}

func calendarTextBackdropURL(title *models.Title) string {
	if title == nil || title.TextBackdrop == nil {
		return ""
	}
	return title.TextBackdrop.URL
}

func calendarBackdropURLs(title *models.Title) []string {
	if title == nil || len(title.Backdrops) == 0 {
		return nil
	}
	urls := make([]string, 0, len(title.Backdrops))
	seen := make(map[string]struct{}, len(title.Backdrops))
	for _, backdrop := range title.Backdrops {
		url := strings.TrimSpace(backdrop.URL)
		if url == "" {
			continue
		}
		if _, ok := seen[url]; ok {
			continue
		}
		seen[url] = struct{}{}
		urls = append(urls, url)
	}
	return urls
}

func calendarTextPosterURL(title *models.Title) string {
	if title == nil || title.TextPoster == nil {
		return ""
	}
	return title.TextPoster.URL
}

// makeMovieReleaseItem creates a CalendarItem from a movie release, if it's in the date window.
func makeMovieReleaseItem(title *models.Title, rel *models.Release, posterURL, textPosterURL, backdropURL, textBackdropURL string, backdropURLs []string, extIDs map[string]string, source string, windowStart, cutoff time.Time, state *buildState) (models.CalendarItem, bool) {
	releaseDate, err := parseDate(rel.Date)
	if err != nil || releaseDate.Before(windowStart) || releaseDate.After(cutoff) {
		return models.CalendarItem{}, false
	}
	key := fmt.Sprintf("movie:%d:%s", title.TMDBID, rel.Type)
	if !state.claimItem(key) {
		return models.CalendarItem{}, false
	}

	item := models.CalendarItem{
		Title:           title.Name,
		MediaType:       "movie",
		AirDate:         releaseDate.Format("2006-01-02"),
		ReleaseType:     rel.Type,
		PosterURL:       posterURL,
		TextPosterURL:   textPosterURL,
		BackdropURL:     backdropURL,
		TextBackdropURL: textBackdropURL,
		BackdropURLs:    backdropURLs,
		Year:            title.Year,
		ExternalIDs:     extIDs,
		Source:          source,
	}
	enrichCalendarItemFromTitle(&item, title)
	return item, true
}

// fetchUpcomingEpisodes fetches series details and returns calendar items for future episodes.
func (s *Service) fetchUpcomingEpisodes(
	ctx context.Context,
	seriesName string,
	year int,
	externalIDs map[string]string,
	posterURL string,
	textPosterURL string,
	source string,
	windowStart, cutoff time.Time,
	state *buildState,
) []models.CalendarItem {
	seriesKey := buildSeriesFetchKey(seriesName, year, externalIDs)
	if !state.claimSeries(seriesKey) {
		return nil
	}

	query := buildSeriesQuery(seriesName, year, externalIDs)
	details, err := s.md(state).SeriesDetailsLite(ctx, query)
	if err != nil || details == nil {
		return nil
	}

	// Use poster from metadata if not provided
	if posterURL == "" && details.Title.Poster != nil {
		posterURL = details.Title.Poster.URL
	}
	if textPosterURL == "" {
		textPosterURL = calendarTextPosterURL(&details.Title)
	}
	backdropURL := calendarBackdropURL(&details.Title)
	textBackdropURL := calendarTextBackdropURL(&details.Title)
	backdropURLs := calendarBackdropURLs(&details.Title)

	extIDs := buildExternalIDs(details.Title.IMDBID, details.Title.TMDBID, details.Title.TVDBID)

	// Build the actual air datetime using the series' air time and timezone.
	// Without this, episodes are compared as midnight UTC which causes items
	// airing later in the day (e.g. 9pm EST) to be incorrectly filtered as
	// "already aired" when it's still earlier that day in UTC.
	airsTime := details.Title.AirsTime
	airsTimezone := details.Title.AirsTimezone

	var items []models.CalendarItem
	for _, season := range details.Seasons {
		if season.Number == 0 {
			continue // skip specials
		}
		for _, ep := range season.Episodes {
			if ep.AiredDate == "" {
				continue
			}
			airDateTime := ParseAirDateTime(ep.AiredDate, airsTime, airsTimezone)
			if airDateTime.Before(windowStart) || airDateTime.After(cutoff) {
				continue
			}

			key := calendarEpisodeIdentity(details.Title, ep.SeasonNumber, ep.EpisodeNumber)
			if !state.claimItem(key) {
				continue
			}

			item := models.CalendarItem{
				Title:           details.Title.Name,
				EpisodeTitle:    ep.Name,
				EpisodeOverview: strings.TrimSpace(ep.Overview),
				MediaType:       "series",
				SeasonNumber:    ep.SeasonNumber,
				EpisodeNumber:   ep.EpisodeNumber,
				AirDate:         ep.AiredDate,
				AirTime:         airsTime,
				AirTimezone:     airsTimezone,
				Network:         details.Title.Network,
				PosterURL:       posterURL,
				TextPosterURL:   textPosterURL,
				BackdropURL:     backdropURL,
				TextBackdropURL: textBackdropURL,
				BackdropURLs:    backdropURLs,
				Year:            details.Title.Year,
				ExternalIDs:     extIDs,
				Source:          source,
			}
			enrichCalendarItemFromTitle(&item, &details.Title)
			items = append(items, item)
		}
	}
	return items
}

func calendarEpisodeIdentity(title models.Title, seasonNumber, episodeNumber int) string {
	switch {
	case title.TVDBID > 0:
		return fmt.Sprintf("tvdb:series:%d:s%02de%02d", title.TVDBID, seasonNumber, episodeNumber)
	case title.TMDBID > 0:
		return fmt.Sprintf("tmdb:tv:%d:s%02de%02d", title.TMDBID, seasonNumber, episodeNumber)
	case strings.TrimSpace(title.IMDBID) != "":
		return fmt.Sprintf("imdb:%s:s%02de%02d", strings.TrimSpace(title.IMDBID), seasonNumber, episodeNumber)
	default:
		return fmt.Sprintf("series:%s:%d:s%02de%02d", strings.ToLower(strings.TrimSpace(title.Name)), title.Year, seasonNumber, episodeNumber)
	}
}

func enrichCalendarItemFromTitle(item *models.CalendarItem, title *models.Title) {
	if item == nil || title == nil {
		return
	}
	if item.Overview == "" {
		item.Overview = strings.TrimSpace(title.Overview)
	}
	if item.PosterURL == "" && title.Poster != nil {
		item.PosterURL = title.Poster.URL
	}
	if item.TextPosterURL == "" && title.TextPoster != nil {
		item.TextPosterURL = title.TextPoster.URL
	}
	if item.BackdropURL == "" && title.Backdrop != nil {
		item.BackdropURL = title.Backdrop.URL
	}
	if item.TextBackdropURL == "" && title.TextBackdrop != nil {
		item.TextBackdropURL = title.TextBackdrop.URL
	}
	if len(item.BackdropURLs) == 0 {
		item.BackdropURLs = calendarBackdropURLs(title)
	}
	if item.Year == 0 {
		item.Year = title.Year
	}
	item.Logo = title.Logo
	item.Ratings = title.Ratings
	if title.Certification != "" {
		item.Certification = title.Certification
	}
	item.Genres = title.Genres
	item.RuntimeMinutes = title.RuntimeMinutes
	item.Theatrical = title.Theatrical
	item.HomeRelease = title.HomeRelease
}

func buildSeriesFetchKey(name string, year int, externalIDs map[string]string) string {
	if externalIDs != nil {
		if tvdb := strings.TrimSpace(externalIDs["tvdb"]); tvdb != "" {
			return "tvdb:" + tvdb
		}
		if tmdb := strings.TrimSpace(externalIDs["tmdb"]); tmdb != "" {
			return "tmdb:" + tmdb
		}
		if imdb := strings.TrimSpace(externalIDs["imdb"]); imdb != "" {
			return "imdb:" + imdb
		}
	}

	normalizedName := strings.ToLower(strings.TrimSpace(name))
	return fmt.Sprintf("name:%s:%d", normalizedName, year)
}

func buildSeriesQuery(name string, year int, externalIDs map[string]string) models.SeriesDetailsQuery {
	query := models.SeriesDetailsQuery{
		Name: name,
		Year: year,
	}
	if externalIDs != nil {
		if tvdbStr, ok := externalIDs["tvdb"]; ok {
			if id, err := strconv.ParseInt(tvdbStr, 10, 64); err == nil {
				query.TVDBID = id
			}
		}
		if tmdbStr, ok := externalIDs["tmdb"]; ok {
			if id, err := strconv.ParseInt(tmdbStr, 10, 64); err == nil {
				query.TMDBID = id
			}
		}
	}
	return query
}

func buildMovieQuery(name string, year int, externalIDs map[string]string) models.MovieDetailsQuery {
	query := models.MovieDetailsQuery{
		Name: name,
		Year: year,
	}
	if externalIDs != nil {
		if imdbID, ok := externalIDs["imdb"]; ok {
			query.IMDBID = imdbID
		}
		if tmdbStr, ok := externalIDs["tmdb"]; ok {
			if id, err := strconv.ParseInt(tmdbStr, 10, 64); err == nil {
				query.TMDBID = id
			}
		}
		if tvdbStr, ok := externalIDs["tvdb"]; ok {
			if id, err := strconv.ParseInt(tvdbStr, 10, 64); err == nil {
				query.TVDBID = id
			}
		}
	}
	return query
}

func buildExternalIDs(imdbID string, tmdbID, tvdbID int64) map[string]string {
	ids := make(map[string]string)
	if imdbID != "" {
		ids["imdb"] = imdbID
	}
	if tmdbID > 0 {
		ids["tmdb"] = strconv.FormatInt(tmdbID, 10)
	}
	if tvdbID > 0 {
		ids["tvdb"] = strconv.FormatInt(tvdbID, 10)
	}
	return ids
}

// ParseAirDateTime combines a date string with an optional air time and timezone
// to produce an accurate UTC datetime for comparison. If air time or timezone is
// missing, falls back to end-of-day UTC (23:59) to avoid prematurely filtering
// items that haven't actually aired yet.
func ParseAirDateTime(dateStr, airsTime, airsTimezone string) time.Time {
	airDate, err := time.Parse("2006-01-02", strings.TrimSpace(dateStr))
	if err != nil {
		return time.Time{}
	}

	if airsTime != "" && airsTimezone != "" {
		loc, err := time.LoadLocation(airsTimezone)
		if err == nil {
			parts := strings.SplitN(airsTime, ":", 2)
			if len(parts) == 2 {
				hour, e1 := strconv.Atoi(parts[0])
				minute, e2 := strconv.Atoi(parts[1])
				if e1 == nil && e2 == nil {
					localDT := time.Date(airDate.Year(), airDate.Month(), airDate.Day(), hour, minute, 0, 0, loc)
					return localDT.UTC()
				}
			}
		}
	}

	// Fallback: use end-of-day UTC so we don't prematurely filter out episodes
	// that air in the evening of their listed date.
	return time.Date(airDate.Year(), airDate.Month(), airDate.Day(), 23, 59, 59, 0, time.UTC)
}

func parseDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t, nil
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("unparseable date: %s", s)
}
