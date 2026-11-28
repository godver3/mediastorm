package playback

import (
	"time"
)

const DefaultStableDynamicTTL = 7 * 24 * time.Hour

// currentYearMovieTTL re-resolves a current-year movie (no release date known)
// twice a day, so newer or better releases still turn up.
const currentYearMovieTTL = 12 * time.Hour

// DynamicTTL computes TTL based on distance from air date (V-shaped curve).
// Uses airDateTimeUTC (RFC3339) if available, falls back to airDate (YYYY-MM-DD),
// then year+mediaType, then a 30-minute default.
func DynamicTTL(airDate string, airDateTimeUTC string, year int, mediaType string) time.Duration {
	return DynamicTTLWithStableTTL(airDate, airDateTimeUTC, year, mediaType, DefaultStableDynamicTTL)
}

func DynamicTTLWithStableTTL(airDate string, airDateTimeUTC string, year int, mediaType string, stableTTL time.Duration) time.Duration {
	if stableTTL <= 0 {
		stableTTL = DefaultStableDynamicTTL
	}
	now := time.Now()

	// Try to parse precise air time first (RFC3339)
	if airDateTimeUTC != "" {
		if t, err := time.Parse(time.RFC3339, airDateTimeUTC); err == nil {
			return ttlFromDistance(now.Sub(t), stableTTL)
		}
	}

	// Fall back to date-only (assume noon UTC as midpoint)
	if airDate != "" {
		if t, err := time.Parse("2006-01-02", airDate); err == nil {
			midday := t.Add(12 * time.Hour)
			return ttlFromDistance(now.Sub(midday), stableTTL)
		}
	}

	// Fall back to year + media type
	if year > 0 {
		currentYear := now.Year()
		if year >= currentYear {
			// A movie carries no release date here, and pre-warm only holds
			// movies someone has already started, so it is out: hourly
			// re-resolves just re-search every indexer for the same releases.
			if mediaType == "movie" {
				return currentYearMovieTTL
			}
			return 1 * time.Hour // Current year content
		}
		return stableTTL // Older content
	}

	// No date info at all
	return 1 * time.Hour
}

// ttlFromDistance returns TTL based on signed distance from air date.
// Negative = before air date, positive = after air date.
//
//	>7 days before → 1h before:  12h
//	 1h before → 2h after:       15min
//	 2h after → 24h after:       1h
//	>24h after:                   stable TTL
func ttlFromDistance(distance time.Duration, stableTTL time.Duration) time.Duration {
	hours := distance.Hours()

	if hours < -1 { // More than 1 hour before airtime
		return 12 * time.Hour
	}
	if hours <= 2 { // 1h before to 2h after airtime
		return 15 * time.Minute
	}
	if hours <= 24 { // 2h to 24h after airtime
		return 1 * time.Hour
	}
	// > 24h after airtime
	return stableTTL
}

// DynamicTTL is a convenience method on PrequeueEntry that extracts fields
// and delegates to the package-level DynamicTTL function.
func (e *PrequeueEntry) DynamicTTL() time.Duration {
	var airDate, airDateTimeUTC string
	if e.TargetEpisode != nil {
		airDate = e.TargetEpisode.AirDate
		airDateTimeUTC = e.TargetEpisode.AirDateTimeUTC
	}
	return DynamicTTL(airDate, airDateTimeUTC, e.Year, e.MediaType)
}
