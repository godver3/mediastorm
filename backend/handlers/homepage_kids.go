package handlers

import (
	"strings"

	"novastream/services/kids"
)

// dashboardShelfKidsLimits applies the viewing profile's kids limits to the
// Dashboard shelf, which shows what other profiles are playing.
type dashboardShelfKidsLimits struct {
	enabled        bool
	blockAll       bool
	maxMovieRating string
	maxTVRating    string
}

func dashboardShelfKidsLimitsFor(index dashboardShelfPrivacyIndex, userID string) dashboardShelfKidsLimits {
	user, ok := index.byID[strings.TrimSpace(userID)]
	if !ok || !user.IsKidsProfile {
		return dashboardShelfKidsLimits{}
	}
	if user.KidsMode == kidsModeContentList {
		// Curated profiles see only their allowed lists; other profiles'
		// playback is never on one of them.
		return dashboardShelfKidsLimits{enabled: true, blockAll: true}
	}
	movie, tv := user.KidsMaxMovieRating, user.KidsMaxTVRating
	if strings.TrimSpace(movie) == "" && strings.TrimSpace(tv) == "" {
		movie, tv = user.KidsMaxRating, user.KidsMaxRating
	}
	if strings.TrimSpace(movie) == "" && strings.TrimSpace(tv) == "" {
		return dashboardShelfKidsLimits{}
	}
	return dashboardShelfKidsLimits{enabled: true, maxMovieRating: movie, maxTVRating: tv}
}

// allows reports whether a stream of mediaType ("movie" / "episode" / other)
// with the given title certification may be shown. Unrated titles and
// anything that is not a movie or episode (e.g. live TV) fail closed.
func (l dashboardShelfKidsLimits) allows(mediaType, certification string) bool {
	if !l.enabled {
		return true
	}
	if l.blockAll {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie":
		if strings.TrimSpace(l.maxMovieRating) == "" {
			return true
		}
		return kids.IsRatingAllowed(certification, l.maxMovieRating, "movie")
	case "episode":
		if strings.TrimSpace(l.maxTVRating) == "" {
			return true
		}
		return kids.IsRatingAllowed(certification, l.maxTVRating, "series")
	default:
		return false
	}
}
