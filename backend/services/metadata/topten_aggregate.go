package metadata

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"novastream/models"
)

func aggregateTopTenWithDebug(sources []topTenSource, limit int) ([]models.TrendingItem, map[string]topTenDebugEntry) {
	type candidate struct {
		best      models.TrendingItem
		score     float64
		listCount int
		sourceSet map[string]struct{}
	}

	candidates := make(map[string]*candidate)

	// Prefer the item with more metadata fields populated.
	richer := func(a, b models.TrendingItem) models.TrendingItem {
		score := func(t models.Title) int {
			n := 0
			if t.IMDBID != "" {
				n++
			}
			if t.TMDBID > 0 {
				n++
			}
			if t.TVDBID > 0 {
				n++
			}
			if t.Poster != nil {
				n++
			}
			if t.Backdrop != nil {
				n++
			}
			if t.Overview != "" {
				n++
			}
			return n
		}
		if score(b.Title) > score(a.Title) {
			return b
		}
		return a
	}

	for _, src := range sources {
		for i, item := range src.items {
			rank := i + 1
			// Log2-based scoring compresses rank differences so lower-ranked items
			// on authoritative lists aren't brutally penalised vs rank-1 items on
			// smaller lists. rank 1 = 100, rank 2 = 63, rank 10 = 29, rank 50 = 17.
			rankScore := src.weight * (100.0 / math.Log2(float64(rank)+1))
			key := topTenCandidateKey(item.Title)
			if c, ok := candidates[key]; ok {
				c.score += rankScore
				c.listCount++
				c.sourceSet[src.name] = struct{}{}
				c.best = richer(c.best, item)
			} else {
				candidates[key] = &candidate{
					best:      item,
					score:     rankScore,
					listCount: 1,
					sourceSet: map[string]struct{}{src.name: {}},
				}
			}
		}
	}

	// Apply cross-list bonus: each additional list adds +30% to total score.
	// Apply a light year-based recency multiplier. Stronger "today" recency is
	// layered in a second pass with actual episode/release timing data.
	currentYear := time.Now().Year()
	results := make([]models.TrendingItem, 0, len(candidates))
	debugEntries := make(map[string]topTenDebugEntry, len(candidates))
	for _, c := range candidates {
		bonus := 1.0 + 0.3*float64(c.listCount-1)
		item := c.best
		score := c.score * bonus
		// Recency boost: newer releases score higher to surface fresh content.
		yearDiff := currentYear - item.Title.Year
		yearMultiplier := 1.0
		switch {
		case yearDiff <= 0: // current year
			yearMultiplier = 1.5
		case yearDiff == 1: // last year
			yearMultiplier = 1.25
		case yearDiff == 2: // two years ago
			yearMultiplier = 1.1
		}
		score *= yearMultiplier
		diversityMultiplier := topTenSourceDiversityMultiplier(item.Title, c.listCount)
		score *= diversityMultiplier
		item.Title.Popularity = score
		results = append(results, item)
		sourceNames := make([]string, 0, len(c.sourceSet))
		providerListCount := 0
		for name := range c.sourceSet {
			sourceNames = append(sourceNames, name)
			if isTopTenProviderSource(name) {
				providerListCount++
			}
		}
		sort.Strings(sourceNames)
		key := topTenCandidateKey(item.Title)
		debugEntries[key] = topTenDebugEntry{
			Name:                item.Title.Name,
			MediaType:           item.Title.MediaType,
			Year:                item.Title.Year,
			ListCount:           c.listCount,
			SourceNames:         sourceNames,
			ProviderListCount:   providerListCount,
			BaseScore:           score,
			YearMultiplier:      yearMultiplier,
			DiversityMultiplier: diversityMultiplier,
			TodayMultiplier:     1.0,
			FinalScore:          score,
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Title.Popularity > results[j].Title.Popularity
	})

	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	for i := range results {
		results[i].Rank = i + 1
	}
	return results, debugEntries
}

func applyTopTenTVProviderGate(items []models.TrendingItem, debugEntries map[string]topTenDebugEntry) {
	for i := range items {
		entry := items[i]
		if !isTopTenTVTitle(entry.Title) {
			continue
		}
		debugEntry, ok := debugEntries[topTenCandidateKey(entry.Title)]
		if !ok {
			continue
		}
		providerCount := debugEntry.ProviderListCount
		hasTrendingOnly := debugEntry.ListCount > providerCount
		if providerCount == 0 {
			items[i].Title.Popularity *= 0.35
			continue
		}
		if providerCount == 1 && hasTrendingOnly {
			items[i].Title.Popularity *= 0.9
		}
		if providerCount >= 2 && hasTrendingOnly && debugEntry.Year <= time.Now().Year()-10 {
			items[i].Title.Popularity *= 0.6
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Title.Popularity > items[j].Title.Popularity
	})
}

func applyTopTenCrossMediaBalance(items []models.TrendingItem, debugEntries map[string]topTenDebugEntry) {
	const tvOverallMultiplier = 1.18
	for i := range items {
		if !isTopTenTVTitle(items[i].Title) {
			continue
		}
		items[i].Title.Popularity *= tvOverallMultiplier
		if entry, ok := debugEntries[topTenCandidateKey(items[i].Title)]; ok {
			entry.FinalScore = items[i].Title.Popularity
			debugEntries[topTenCandidateKey(items[i].Title)] = entry
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Title.Popularity > items[j].Title.Popularity
	})
}

func topTenCandidateKey(t models.Title) string {
	if t.IMDBID != "" {
		return "imdb:" + t.IMDBID
	}
	if t.TMDBID > 0 {
		return fmt.Sprintf("tmdb:%s:%d", t.MediaType, t.TMDBID)
	}
	return fmt.Sprintf("name:%s:%d:%s", strings.ToLower(strings.TrimSpace(t.Name)), t.Year, t.MediaType)
}

func isTopTenProviderSource(name string) bool {
	return strings.HasSuffix(name, "-shows") || strings.HasSuffix(name, "-movies") || strings.HasPrefix(name, "mdblist:")
}

func isTopTenTVTitle(title models.Title) bool {
	mediaType := strings.ToLower(strings.TrimSpace(title.MediaType))
	return mediaType == "series" || mediaType == "tv" || mediaType == "show" || mediaType == "shows"
}

func topTenMovieReleaseMultiplier(title models.Title, now time.Time) float64 {
	if !strings.EqualFold(strings.TrimSpace(title.MediaType), "movie") {
		return 1.0
	}

	candidates := make([]time.Time, 0, 4)
	if title.HomeRelease != nil {
		if d := parseTopTenDate(title.HomeRelease.Date); !d.IsZero() && !d.After(now) {
			candidates = append(candidates, d)
		}
	}
	if title.Theatrical != nil {
		if d := parseTopTenDate(title.Theatrical.Date); !d.IsZero() && !d.After(now) {
			candidates = append(candidates, d)
		}
	}
	for _, release := range title.Releases {
		if d := parseTopTenDate(release.Date); !d.IsZero() && !d.After(now) {
			candidates = append(candidates, d)
		}
	}

	if len(candidates) == 0 {
		return 1.0
	}

	latest := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.After(latest) {
			latest = candidate
		}
	}

	days := now.Sub(latest).Hours() / 24
	switch {
	case days <= 14:
		return 1.3
	case days <= 30:
		return 1.18
	case days <= 60:
		return 1.08
	default:
		return 1.0
	}
}

func topTenSourceDiversityMultiplier(title models.Title, listCount int) float64 {
	if listCount >= 3 {
		return 1.0
	}

	year := title.Year
	if year <= 0 {
		return 1.0
	}

	ageYears := time.Now().Year() - year
	if ageYears <= 2 {
		return 1.0
	}

	if isTopTenTVTitle(title) {
		switch listCount {
		case 1:
			if ageYears >= 8 {
				return 0.72
			}
			if ageYears >= 5 {
				return 0.82
			}
		case 2:
			if ageYears >= 8 {
				return 0.88
			}
		}
		return 1.0
	}

	if strings.EqualFold(strings.TrimSpace(title.MediaType), "movie") && listCount == 1 && ageYears >= 5 {
		return 0.85
	}

	return 1.0
}

func topTenTVEpisodeRecencyMultiplier(details models.SeriesDetails, now time.Time) float64 {
	latestPast, nearestFuture := topTenEpisodeWindows(details, now)
	multiplier := 1.0

	if !latestPast.IsZero() {
		days := now.Sub(latestPast).Hours() / 24
		switch {
		case days <= 3:
			multiplier *= 1.55
		case days <= 7:
			multiplier *= 1.4
		case days <= 14:
			multiplier *= 1.25
		case days <= 30:
			multiplier *= 1.12
		}
	}

	if !nearestFuture.IsZero() {
		days := nearestFuture.Sub(now).Hours() / 24
		switch {
		case days <= 3:
			multiplier *= 1.08
		case days <= 7:
			multiplier *= 1.04
		}
	}

	if multiplier == 1.0 && strings.EqualFold(strings.TrimSpace(details.Title.LifecycleStatus), "Continuing") {
		multiplier = 1.03
	}

	return multiplier
}

func topTenEpisodeWindows(details models.SeriesDetails, now time.Time) (time.Time, time.Time) {
	var latestPast time.Time
	var nearestFuture time.Time

	for _, season := range details.Seasons {
		for _, episode := range season.Episodes {
			airTime := parseTopTenEpisodeTime(episode)
			if airTime.IsZero() {
				continue
			}
			if airTime.After(now) {
				if nearestFuture.IsZero() || airTime.Before(nearestFuture) {
					nearestFuture = airTime
				}
				continue
			}
			if latestPast.IsZero() || airTime.After(latestPast) {
				latestPast = airTime
			}
		}
	}

	return latestPast, nearestFuture
}

func parseTopTenEpisodeTime(episode models.SeriesEpisode) time.Time {
	if ts := strings.TrimSpace(episode.AiredDateTimeUTC); ts != "" {
		if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			return parsed
		}
	}
	return parseTopTenDate(strings.TrimSpace(episode.AiredDate))
}

func parseTopTenDate(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}

	layouts := []string{
		time.RFC3339,
		"2006-01-02",
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func isDateBasedSeriesClassification(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.NewReplacer("_", " ", "-", " ").Replace(normalized)
	normalized = strings.Join(strings.Fields(normalized), " ")
	switch normalized {
	case "talk", "talk show", "news", "game show", "soap", "soap opera":
		return true
	default:
		return false
	}
}

// Big Brother (US) releases use season/episode numbering despite its Game Show
// genre. Match stable IDs so localized titles and cached metadata behave alike.
func hasSeasonEpisodeReleaseException(title *models.Title) bool {
	return title != nil && (title.TVDBID == 76706 || title.TMDBID == 10160 ||
		strings.EqualFold(strings.TrimSpace(title.IMDBID), "tt0251497"))
}

func applyDateBasedSeriesClassification(title *models.Title) (bool, string) {
	if title == nil {
		return false, ""
	}
	if hasSeasonEpisodeReleaseException(title) {
		changed := title.IsDaily
		title.IsDaily = false
		return changed, "season/episode exception"
	}
	if title.IsDaily {
		return false, ""
	}
	for _, genre := range title.Genres {
		if isDateBasedSeriesClassification(genre) {
			title.IsDaily = true
			return true, genre
		}
	}
	return false, ""
}
