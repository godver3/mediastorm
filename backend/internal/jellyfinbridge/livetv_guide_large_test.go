package jellyfinbridge

import (
	"fmt"
	"net/http"
	"runtime"
	"testing"
	"time"

	"novastream/models"
)

// largeGuide is a lineup of n channels with half-hour programmes from a
// day ago to a week ahead, like a big IPTV guide.
func largeGuide(n int) ([]map[string]any, listEPG) {
	now := time.Now().Truncate(time.Hour)
	channels := make([]map[string]any, 0, n)
	guide := listEPG{}
	for c := 0; c < n; c++ {
		id := fmt.Sprintf("tvg%d", c)
		channels = append(channels, map[string]any{"id": fmt.Sprintf("ch-%d", c), "name": id, "url": "http://tv.example/" + id, "tvgId": id})
		for i := -48; i < 7*48; i++ {
			start := now.Add(time.Duration(i) * 30 * time.Minute)
			guide[id] = append(guide[id], models.EPGProgram{Title: fmt.Sprintf("Show %d", i%40), Description: "An episode of a long-running series.",
				Categories: []string{"Series", "Drama"}, Episode: "S1 E2", Start: start, Stop: start.Add(30 * time.Minute)})
		}
	}
	return channels, guide
}

// The Live TV home rows (Android TV's "Coming up", jellyfin-web's
// suggestions) ask for a handful of programmes, several at once: on a large
// lineup each request reads about a day of the guide, not the whole week,
// and copies no programme beyond that read.
func TestProgrammeQueriesStayCheapOnLargeLineups(t *testing.T) {
	channels, guide := largeGuide(200)
	h, tok := guideHarness(t, channels, guide)
	for _, query := range []string{
		"/LiveTv/Programs/Recommended?IsAiring=false&HasAired=false&Limit=150",
		"/LiveTv/Programs/Recommended?IsAiring=false&HasAired=false&IsSeries=true&Limit=12",
		"/LiveTv/Programs?HasAired=false&Limit=20",
	} {
		h.do(http.MethodGet, query, tok, nil) // channel list and IDs cached
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		rec := h.do(http.MethodGet, query, tok, nil)
		runtime.ReadMemStats(&after)
		// Reading the day costs a few MB here (the guide service's copy and
		// the cleaned schedule); reading the whole week, as before, cost
		// about 1 GB for 1000 such channels.
		if allocated := after.TotalAlloc - before.TotalAlloc; rec.Code != http.StatusOK || allocated > 32<<20 {
			t.Errorf("%s: %d, allocated %d MB", query, rec.Code, allocated>>20)
		}
	}
}
