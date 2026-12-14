package handlers

import (
	"context"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

func buildPersonalizedExclusion(history []models.WatchHistoryItem, progress []models.PlaybackProgress) map[string]struct{} {
	excluded := make(map[string]struct{})
	add := func(mediaType, id, title string, year int, ids map[string]string) {
		for key := range identityExclusionKeys(mediaType, id, title, year, ids) {
			excluded[key] = struct{}{}
		}
	}
	for _, item := range history {
		mediaType, title, id, ids := personalizedHistoryIdentity(item)
		add(mediaType, id, title, item.Year, ids)
	}
	for _, item := range progress {
		mediaType, title, id, ids := personalizedProgressIdentity(item)
		add(mediaType, id, title, item.Year, ids)
	}
	return excluded
}

func personalizedHistoryIdentity(item models.WatchHistoryItem) (string, string, string, map[string]string) {
	mediaType := normalizePersonalizedMediaType(item.MediaType)
	title := item.Name
	id := item.ItemID
	if item.MediaType == "episode" {
		mediaType = "series"
		if item.SeriesName != "" {
			title = item.SeriesName
		}
		if item.SeriesID != "" {
			id = item.SeriesID
		}
	}
	return mediaType, title, id, item.ExternalIDs
}

func personalizedProgressIdentity(item models.PlaybackProgress) (string, string, string, map[string]string) {
	mediaType := normalizePersonalizedMediaType(item.MediaType)
	title := item.MovieName
	id := item.ItemID
	if item.MediaType == "episode" {
		mediaType = "series"
		title = item.SeriesName
		if item.SeriesID != "" {
			id = item.SeriesID
		}
	}
	return mediaType, title, id, item.ExternalIDs
}

func identityExclusionKeys(mediaType, id, title string, year int, ids map[string]string) map[string]struct{} {
	mediaType = normalizePersonalizedMediaType(mediaType)
	keys := make(map[string]struct{})
	if mediaType == "" {
		return keys
	}
	if normalizedID := normalizePersonalizedID(id); normalizedID != "" {
		keys[mediaType+":id:"+normalizedID] = struct{}{}
	}
	if tmdbID := extractTMDBID(mediaType, id, ids); tmdbID > 0 {
		keys[mediaType+":tmdb:"+strconv.FormatInt(tmdbID, 10)] = struct{}{}
	}
	if imdb := normalizeExternalID(ids["imdb"]); imdb != "" {
		keys[mediaType+":imdb:"+imdb] = struct{}{}
	}
	if tvdb := normalizeExternalID(ids["tvdb"]); tvdb != "" {
		keys[mediaType+":tvdb:"+tvdb] = struct{}{}
	}
	if normalizedTitle := normalizePersonalizedTitle(title); normalizedTitle != "" {
		keys[mediaType+":title:"+normalizedTitle] = struct{}{}
		if year > 0 {
			keys[mediaType+":title-year:"+normalizedTitle+":"+strconv.Itoa(year)] = struct{}{}
		}
	}
	return keys
}

func titleExclusionKeys(title models.Title) map[string]struct{} {
	mediaType := normalizePersonalizedMediaType(title.MediaType)
	ids := map[string]string{}
	if title.TMDBID > 0 {
		ids["tmdb"] = strconv.FormatInt(title.TMDBID, 10)
	}
	if title.IMDBID != "" {
		ids["imdb"] = title.IMDBID
	}
	if title.TVDBID > 0 {
		ids["tvdb"] = strconv.FormatInt(title.TVDBID, 10)
	}
	return identityExclusionKeys(mediaType, title.ID, title.Name, title.Year, ids)
}

func personalizedCanonicalTitleKey(title models.Title) string {
	mediaType := normalizePersonalizedMediaType(title.MediaType)
	if mediaType == "" {
		return ""
	}
	if title.TMDBID > 0 {
		return mediaType + ":tmdb:" + strconv.FormatInt(title.TMDBID, 10)
	}
	if title.IMDBID != "" {
		return mediaType + ":imdb:" + normalizeExternalID(title.IMDBID)
	}
	if title.TVDBID > 0 {
		return mediaType + ":tvdb:" + strconv.FormatInt(title.TVDBID, 10)
	}
	if title.ID != "" {
		return mediaType + ":id:" + normalizePersonalizedID(title.ID)
	}
	if name := normalizePersonalizedTitle(title.Name); name != "" {
		return mediaType + ":title:" + name
	}
	return ""
}

func extractTMDBID(mediaType, id string, ids map[string]string) int64 {
	if ids != nil {
		if tmdb := parseProviderNumericID(ids["tmdb"]); tmdb > 0 {
			return tmdb
		}
	}
	lowerID := strings.ToLower(strings.TrimSpace(id))
	if !strings.Contains(lowerID, "tmdb") {
		return 0
	}
	parts := strings.Split(lowerID, ":")
	for i := len(parts) - 1; i >= 0; i-- {
		if parsed := parseProviderNumericID(parts[i]); parsed > 0 {
			return parsed
		}
	}
	return 0
}

func parseProviderNumericID(value string) int64 {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return 0
	}
	if strings.Contains(value, ":") {
		parts := strings.Split(value, ":")
		for i := len(parts) - 1; i >= 0; i-- {
			if parsed := parseProviderNumericID(parts[i]); parsed > 0 {
				return parsed
			}
		}
		return 0
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		return 0
	}
	return parsed
}

func normalizePersonalizedMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies":
		return "movie"
	case "series", "tv", "show", "shows", "episode":
		return "series"
	default:
		return ""
	}
}

func normalizePersonalizedID(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func normalizeExternalID(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func normalizePersonalizedTitle(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	var b strings.Builder
	lastSpace := false
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastSpace = false
			continue
		}
		if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func personalizedRecencyScore(activity, cutoff, now time.Time) float64 {
	if activity.IsZero() || !activity.After(cutoff) || !now.After(cutoff) {
		return 0
	}
	elapsed := now.Sub(activity).Seconds()
	window := now.Sub(cutoff).Seconds()
	if window <= 0 {
		return 0
	}
	score := 1 - elapsed/window
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

func personalizedPopularityWeight(title models.Title) float64 {
	popularity := title.Popularity
	if popularity <= 0 {
		return 0.65
	}
	switch {
	case popularity < 1:
		return 0.35
	case popularity < 3:
		return 0.55
	case popularity < 6:
		return 0.75
	case popularity < 12:
		return 0.9
	case popularity < 30:
		return 1.0
	default:
		return 1.08
	}
}

func personalizedCandidateQualityScore(title models.Title) float64 {
	score := 0.0
	if title.Popularity > 0 {
		score += minFloat(title.Popularity/6, 14)
		if title.Popularity < 1 {
			score -= 8
		} else if title.Popularity < 3 {
			score -= 4
		}
	}
	if normalizePersonalizedMediaType(title.MediaType) == "movie" && title.Year > 0 && title.Year < 1970 && title.Popularity < 3 {
		score -= 18
	}
	return score
}

func finalizePersonalizedBucket(candidates map[string]*personalizedCandidate, limit int) []models.TrendingItem {
	list := make([]*personalizedCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		candidate.Score += float64(maxInt(0, candidate.SourceCount-1)) * 10
		list = append(list, candidate)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Score == list[j].Score {
			return list[i].Title.Name < list[j].Title.Name
		}
		return list[i].Score > list[j].Score
	})

	selected := make([]*personalizedCandidate, 0, limit)
	deferred := make([]*personalizedCandidate, 0)
	seedCounts := make(map[string]int)
	for _, candidate := range list {
		if len(selected) >= limit {
			break
		}
		if candidate.PrimarySeed != "" &&
			(strings.HasPrefix(candidate.PrimarySeed, "movie:tmdb:") || strings.HasPrefix(candidate.PrimarySeed, "series:tmdb:")) {
			if seedCounts[candidate.PrimarySeed] >= personalizedMaxPerPrimarySeed {
				deferred = append(deferred, candidate)
				continue
			}
			seedCounts[candidate.PrimarySeed]++
		}
		selected = append(selected, candidate)
	}
	for _, candidate := range deferred {
		if len(selected) >= limit {
			break
		}
		selected = append(selected, candidate)
	}

	items := make([]models.TrendingItem, 0, len(selected))
	for i, candidate := range selected {
		items = append(items, models.TrendingItem{Rank: i + 1, Title: candidate.Title})
	}
	return items
}

func enrichPersonalizedArtwork(ctx context.Context, items []models.TrendingItem, meta metadataService, deferArtwork ...bool) {
	if meta == nil {
		return
	}

	missingArtwork := make([]int, 0, len(items))
	for i := range items {
		title := &items[i].Title
		if title.TMDBID <= 0 && title.TVDBID <= 0 {
			continue
		}

		textPosterURL, textBackdropURL, backdropURLs := meta.GetCachedArtworkURLs(title.MediaType, title.TMDBID, title.TVDBID)
		if textPosterURL != "" {
			title.TextPoster = &models.Image{URL: textPosterURL, Type: "poster"}
		}
		if textBackdropURL != "" {
			title.TextBackdrop = &models.Image{URL: textBackdropURL, Type: "backdrop"}
		}
		if len(backdropURLs) > 0 {
			backdrops := make([]models.Image, 0, len(backdropURLs))
			for _, url := range backdropURLs {
				if strings.TrimSpace(url) == "" {
					continue
				}
				backdrops = append(backdrops, models.Image{URL: url, Type: "backdrop"})
			}
			if len(backdrops) > 0 {
				title.Backdrops = backdrops
			}
		}
		if personalizedArtworkURLCount(*title) < 2 {
			missingArtwork = append(missingArtwork, i)
		}
	}

	if len(deferArtwork) > 0 && deferArtwork[0] {
		fillMissingTitleLogos(ctx, items, meta, true)
		return
	}

	// Personalized candidates often come from Similar() and have not appeared
	// in another shelf yet, so a cache-only lookup leaves most of them with one
	// backdrop. Fetch only the missing artwork, with the same bounded fan-out
	// used by shelf enrichment, and retain it in the metadata cache.
	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	for _, index := range missingArtwork {
		index := index
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			meta.ApplyLocalizedArtwork(ctx, &items[index].Title)
		}()
	}
	wg.Wait()
	fillMissingTitleLogos(ctx, items, meta, false)
}

func personalizedArtworkURLCount(title models.Title) int {
	seen := make(map[string]struct{}, len(title.Backdrops)+2)
	add := func(image *models.Image) {
		if image == nil {
			return
		}
		url := strings.TrimSpace(image.URL)
		if url != "" {
			seen[url] = struct{}{}
		}
	}
	add(title.Backdrop)
	add(title.TextBackdrop)
	for i := range title.Backdrops {
		add(&title.Backdrops[i])
	}
	return len(seen)
}

func interleavePersonalizedItems(movies, series []models.TrendingItem, limitPerType int) []models.TrendingItem {
	totalLimit := limitPerType * 2
	items := make([]models.TrendingItem, 0, minInt(totalLimit, len(movies)+len(series)))
	maxLen := maxInt(len(movies), len(series))
	for i := 0; i < maxLen && len(items) < totalLimit; i++ {
		if i < len(movies) {
			items = append(items, movies[i])
		}
		if i < len(series) && len(items) < totalLimit {
			items = append(items, series[i])
		}
	}
	for i := range items {
		items[i].Rank = i + 1
	}
	return items
}

func firstNonZeroTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value
		}
	}
	return time.Time{}
}

func intersectsStringSet(a, b map[string]struct{}) bool {
	for key := range a {
		if _, ok := b[key]; ok {
			return true
		}
	}
	return false
}

func stableUnitFloat(value string) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(value))
	return float64(h.Sum64()%1_000_000) / 1_000_000
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
