package handlers

import (
	"time"

	"novastream/models"
)

// episodeCountWarmWait bounds how long a list request that asked for unwatched
// counts waits for the episode totals it just started fetching, so a series
// seen for the first time gets its badge on this load instead of the next.
// Totals that take longer still land in the cache for the next request.
var (
	episodeCountWarmWait = time.Second
	episodeCountWarmPoll = 50 * time.Millisecond
)

// pendingEpisodeCount is a series whose released episodes weren't cached when
// the list was built; apply records them once they are.
type pendingEpisodeCount struct {
	query models.SeriesDetailsQuery
	apply func([]models.ReleasedEpisode)
}

// awaitWarmedEpisodeCounts polls the cache for the pending series until all
// have arrived or episodeCountWarmWait passes.
func awaitWarmedEpisodeCounts(provider releasedEpisodeCountProvider, pending []pendingEpisodeCount) {
	if len(pending) == 0 || episodeCountWarmWait <= 0 {
		return
	}
	deadline := time.Now().Add(episodeCountWarmWait)
	for {
		remaining := pending[:0]
		for _, p := range pending {
			if episodes, cached := provider.GetCachedReleasedEpisodes(p.query); cached {
				p.apply(episodes)
				continue
			}
			remaining = append(remaining, p)
		}
		pending = remaining
		if len(pending) == 0 || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(episodeCountWarmPoll)
	}
}
