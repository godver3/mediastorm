package prewarm

import (
	"context"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

// MovieInfoProvider returns cached movie metadata, including TMDB release
// windows (metadata.Service.MovieInfo).
type MovieInfoProvider interface {
	MovieInfo(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
}

// movieMemoTTL bounds how long a looked-up movie is reused. Release windows
// change rarely; the metadata service keeps its own longer cache behind this.
const movieMemoTTL = 6 * time.Hour

// movieWaitingTTL re-searches a movie that is only in theatres or not out yet
// (no dated home release) twice a day, so its first web release is picked up.
const movieWaitingTTL = 12 * time.Hour

type movieMemoEntry struct {
	title     *models.Title
	fetchedAt time.Time
}

// movieDynamicTTL is the re-search interval for a movie from its release
// windows, using the same air-date tiers as episodes with the home release
// (digital, physical or TV) as the air date: 12h while it is due, 15min around
// the drop, 1h for the next day, then the stable interval. ok is false when no
// metadata is available, leaving the year-based fallback.
func (s *Service) movieDynamicTTL(titleID string, year int) (time.Duration, bool) {
	title := s.lookupMovie(titleID, year)
	if title == nil {
		return 0, false
	}
	return movieTTLFromTitle(*title, time.Now(), s.getStableReResolveInterval())
}

func movieTTLFromTitle(title models.Title, now time.Time, stable time.Duration) (time.Duration, bool) {
	if at, ok := models.MovieHomeAvailabilityAt(title, now); ok {
		return playback.DynamicTTLWithStableTTL("", at.UTC().Format(time.RFC3339), 0, "movie", stable), true
	}
	if title.MediaType == "" {
		title.MediaType = "movie"
	}
	switch models.MovieReleaseStatusAt(title, now) {
	case models.MovieReleaseStatusReleased:
		if at, ok := models.MovieReleaseDateAt(title); ok {
			return playback.DynamicTTLWithStableTTL("", at.UTC().Format(time.RFC3339), 0, "movie", stable), true
		}
		return stable, true
	case models.MovieReleaseStatusTheatrical, models.MovieReleaseStatusUpcoming:
		return movieWaitingTTL, true
	}
	return 0, false
}

func (s *Service) lookupMovie(titleID string, year int) *models.Title {
	titleID = strings.TrimSpace(titleID)
	if s.movieInfo == nil || titleID == "" {
		return nil
	}
	now := time.Now()
	s.movieMemoMu.Lock()
	if e, ok := s.movieMemo[titleID]; ok && now.Sub(e.fetchedAt) < movieMemoTTL {
		s.movieMemoMu.Unlock()
		return e.title
	}
	s.movieMemoMu.Unlock()

	query := models.MovieDetailsQuery{TitleID: titleID, Year: year}
	if rest, ok := strings.CutPrefix(titleID, "tmdb:movie:"); ok {
		if id, err := strconv.ParseInt(rest, 10, 64); err == nil {
			query.TMDBID = id
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	title, err := s.movieInfo.MovieInfo(ctx, query)
	fetchedAt := now
	if err != nil || title == nil {
		// Remember a miss for ten minutes so a metadata outage does not cost
		// a lookup on every expiry calculation.
		title = nil
		fetchedAt = now.Add(-movieMemoTTL + 10*time.Minute)
	}
	s.movieMemoMu.Lock()
	if s.movieMemo == nil {
		s.movieMemo = make(map[string]movieMemoEntry)
	}
	s.movieMemo[titleID] = movieMemoEntry{title: title, fetchedAt: fetchedAt}
	s.movieMemoMu.Unlock()
	return title
}
