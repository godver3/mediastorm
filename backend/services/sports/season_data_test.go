package sports

import (
	"fmt"
	"testing"
	"time"
)

// Season-bound data has to be refreshed by hand each year (see
// docs/TODO.md). This flags it from the start of December so a new season is
// never entered silently without it.
func TestSeasonDataCoversUpcomingYear(t *testing.T) {
	now := time.Now().UTC()
	year := now.Year()
	if now.Month() == time.December {
		year++
	}
	var missing []string
	if _, err := organizerCalendars.ReadFile(fmt.Sprintf("calendars/organizer-%d.json", year)); err != nil {
		missing = append(missing, fmt.Sprintf("calendars/organizer-%d.json", year))
	}
	if cyclingSubscriptionURLs[year] == "" {
		missing = append(missing, fmt.Sprintf("cyclingSubscriptionURLs[%d] (inrng.com/calendar)", year))
	}
	if len(missing) > 0 {
		t.Skipf("season data not yet added for %d: %v", year, missing)
	}
}
