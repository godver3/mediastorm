package indexer

import (
	"strconv"
	"strings"

	"novastream/services/debrid"
)

// appendDailySeasonEpisodeFallbacks guarantees that a daily-tier search still
// tries the episode's real season/episode numbering after the bounded date
// attempts. The daily loop stops once anything matched, so these only cost
// queries when every date format came back empty.
func appendDailySeasonEpisodeFallbacks(ordered, all []dailyUsenetCandidate, opts SearchOptions, parsed debrid.ParsedQuery) []dailyUsenetCandidate {
	if parsed.Season <= 0 || parsed.Episode <= 0 {
		return ordered
	}
	tried := make(map[string]bool, len(ordered))
	for _, candidate := range ordered {
		tried[candidate.key] = true
	}
	var fallbacks []dailyUsenetCandidate
	if opts.TVDBID > 0 || strings.TrimSpace(opts.IMDBID) != "" {
		fallbacks = append(fallbacks, dailyUsenetCandidate{
			key:         "structured-id-season-episode",
			description: "structured ID + season/episode",
			query:       opts.Query,
			searchType:  "tvsearch",
			useID:       true,
			season:      strconv.Itoa(parsed.Season),
			episode:     strconv.Itoa(parsed.Episode),
		})
	}
	// all lists the canonical title's candidates before alternates; keep only
	// the first title so the fallback adds at most two queries.
	for _, candidate := range all {
		if strings.HasPrefix(candidate.key, "text-season-episode:") {
			fallbacks = append(fallbacks, candidate)
			break
		}
	}
	for _, candidate := range fallbacks {
		if !tried[candidate.key] {
			tried[candidate.key] = true
			ordered = append(ordered, candidate)
		}
	}
	return ordered
}
