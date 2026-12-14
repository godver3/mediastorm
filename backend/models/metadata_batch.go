package models

import (
	"strings"
	"time"
)

// BatchSeriesDetailsRequest represents a batch request for multiple series
type BatchSeriesDetailsRequest struct {
	Queries []SeriesDetailsQuery `json:"queries"`
	Fields  []string             `json:"fields,omitempty"`
}

// BatchSeriesDetailsItem represents a single result in a batch response
type BatchSeriesDetailsItem struct {
	Query   SeriesDetailsQuery `json:"query"`
	Details *SeriesDetails     `json:"details,omitempty"`
	Error   string             `json:"error,omitempty"`
}

// BatchSeriesDetailsResponse represents the response for a batch request
type BatchSeriesDetailsResponse struct {
	Results []BatchSeriesDetailsItem `json:"results"`
}

// BatchMovieTitleFieldsRequest represents a batch request for compact movie title fields.
type BatchMovieTitleFieldsRequest struct {
	Queries []MovieDetailsQuery `json:"queries"`
	Fields  []string            `json:"fields,omitempty"`
}

// BatchMovieTitleFieldsItem represents a single compact movie title result.
type BatchMovieTitleFieldsItem struct {
	Query MovieDetailsQuery `json:"query"`
	Title *Title            `json:"title,omitempty"`
	Error string            `json:"error,omitempty"`
}

// BatchMovieTitleFieldsResponse represents the response for compact movie title fields.
type BatchMovieTitleFieldsResponse struct {
	Results []BatchMovieTitleFieldsItem `json:"results"`
}

// BatchMovieReleasesQuery represents a query for movie release data
type BatchMovieReleasesQuery struct {
	TitleID string `json:"titleId,omitempty"`
	TMDBID  int64  `json:"tmdbId,omitempty"`
	IMDBID  string `json:"imdbId,omitempty"`
}

// BatchMovieReleasesRequest represents a batch request for movie releases
type BatchMovieReleasesRequest struct {
	Queries []BatchMovieReleasesQuery `json:"queries"`
}

// BatchMovieReleasesItem represents a single result in a batch response
type BatchMovieReleasesItem struct {
	Query       BatchMovieReleasesQuery `json:"query"`
	Status      string                  `json:"status,omitempty"`
	Theatrical  *Release                `json:"theatricalRelease,omitempty"`
	HomeRelease *Release                `json:"homeRelease,omitempty"`
	Error       string                  `json:"error,omitempty"`
}

// BatchMovieReleasesResponse represents the response for a batch releases request
type BatchMovieReleasesResponse struct {
	Results []BatchMovieReleasesItem `json:"results"`
}

// MovieHomeAvailabilityAt returns when a movie became watchable at home: the
// earliest digital, physical or TV release already out, else the earliest one
// still to come. ok is false when TMDB lists no dated home release.
func MovieHomeAvailabilityAt(title Title, now time.Time) (time.Time, bool) {
	var released, upcoming time.Time
	for i := range title.Releases {
		switch strings.ToLower(strings.TrimSpace(title.Releases[i].Type)) {
		case "digital", "physical", "tv":
		default:
			continue
		}
		ts, ok := parseReleaseDate(title.Releases[i].Date)
		if !ok {
			continue
		}
		if !ts.After(now) {
			if released.IsZero() || ts.Before(released) {
				released = ts
			}
		} else if upcoming.IsZero() || ts.Before(upcoming) {
			upcoming = ts
		}
	}
	if !released.IsZero() {
		return released, true
	}
	if !upcoming.IsZero() {
		return upcoming, true
	}
	return time.Time{}, false
}

// MovieReleaseDateAt parses a movie's primary ReleaseDate.
func MovieReleaseDateAt(title Title) (time.Time, bool) {
	return parseReleaseDate(title.ReleaseDate)
}
