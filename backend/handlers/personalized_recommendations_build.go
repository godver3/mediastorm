package handlers

import (
	"context"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
	"novastream/services/kids"
	metadatapkg "novastream/services/metadata"
)

func (h *MetadataHandler) buildPersonalizedRecommendations(
	ctx context.Context,
	userID string,
	history []models.WatchHistoryItem,
	progress []models.PlaybackProgress,
	days int,
	limitPerType int,
	kidsRatingFilter personalizedKidsRatingFilter,
	taste *tasteProfile,
	watchlist []models.WatchlistItem,
	deferArtwork ...bool,
) PersonalizedRecommendationsResponse {
	startedAt := time.Now()
	service := h.serviceForUser(userID)
	now := time.Now().UTC()
	cutoff := now.AddDate(0, 0, -days)
	excluded := buildPersonalizedExclusion(history, progress)
	addWatchlistExclusion(excluded, watchlist)
	seeds := buildPersonalizedSeeds(userID, history, progress, cutoff, now, personalizedSeedSampleSize)
	seeds = appendWatchlistSeeds(seeds, watchlist, now, personalizedSeedSampleSize+personalizedWatchlistSeedLimit)
	negative := taste.negativeCandidateKeys()
	diagnostics := summarizePersonalizedSeedEligibility(history, progress, cutoff)
	diagnostics.SeedCount = len(seeds)
	if len(seeds) == 0 {
		logPersonalizedBuildDiagnostics(userID, diagnostics, 0, nil, time.Since(startedAt))
		return PersonalizedRecommendationsResponse{
			Items:  []models.TrendingItem{},
			Movies: []models.TrendingItem{},
			Series: []models.TrendingItem{},
			Total:  0,
		}
	}

	movieCandidates := make(map[string]*personalizedCandidate)
	seriesCandidates := make(map[string]*personalizedCandidate)

	topTenRank := make(map[string]int)
	addTopTenRanks := func(items []models.TrendingItem) {
		for idx, item := range items {
			rank := item.Rank
			if rank <= 0 {
				rank = idx + 1
			}
			for key := range titleExclusionKeys(item.Title) {
				if existing, ok := topTenRank[key]; !ok || rank < existing {
					topTenRank[key] = rank
				}
			}
		}
	}

	topTenAll, topTenMovies, topTenSeries := h.fetchPersonalizedTopTen(ctx, userID)
	diagnostics.TopTenItemCount = len(topTenAll) + len(topTenMovies) + len(topTenSeries)
	addTopTenRanks(topTenAll)
	addTopTenRanks(topTenMovies)
	addTopTenRanks(topTenSeries)

	addCandidate := func(title models.Title, genreIDs []int64, score float64, primarySeed string) {
		mediaType := normalizePersonalizedMediaType(title.MediaType)
		if mediaType == "" || title.Adult {
			return
		}
		title.MediaType = mediaType
		if kidsRatingFilter.enabled && !isPersonalizedRatingAllowed(title, kidsRatingFilter) {
			return
		}
		keys := titleExclusionKeys(title)
		if intersectsStringSet(keys, excluded) {
			return
		}
		canonical := personalizedCanonicalTitleKey(title)
		if canonical == "" {
			return
		}

		bucket := movieCandidates
		if mediaType == "series" {
			bucket = seriesCandidates
		}
		adjustedScore := score * personalizedPopularityWeight(title)
		candidate := bucket[canonical]
		if candidate == nil {
			candidate = &personalizedCandidate{Title: title}
			candidate.Score += personalizedCandidateQualityScore(title)
			candidate.Score += taste.genreAffinity(mediaType, genreIDs) * personalizedTasteAffinityWeight
			if intersectsStringSet(keys, negative) {
				candidate.Score -= personalizedNegativePenalty
			}
			if !strings.HasPrefix(primarySeed, "top-ten") {
				for key := range keys {
					if rank, ok := topTenRank[key]; ok {
						candidate.TopTenRank = rank
						candidate.Score += maxFloat(0, personalizedTopTenBonus-float64(rank)*personalizedTopTenBonus/14)
						break
					}
				}
			}
			bucket[canonical] = candidate
		}
		candidate.Score += adjustedScore
		candidate.SourceCount++
		if primarySeed != "" && adjustedScore > candidate.PrimarySeedScore {
			candidate.PrimarySeed = primarySeed
			candidate.PrimarySeedScore = adjustedScore
		}
	}

	type similarResult struct {
		titles  []models.Title
		recs    []metadatapkg.TasteCandidate
		recsErr error
		err     error
	}
	tasteSvc, _ := service.(tasteSignalsService)
	similarResults := make([]similarResult, len(seeds))
	sem := make(chan struct{}, personalizedSimilarConcurrency)
	var similarWG sync.WaitGroup
	for index, seed := range seeds {
		index, seed := index, seed
		similarWG.Add(1)
		go func() {
			defer similarWG.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				similarResults[index].err = ctx.Err()
				return
			}
			if signals, ok := taste.signalsFor(seed.Key); ok {
				similarResults[index].recs = signals.Recommendations
			} else if tasteSvc != nil {
				signals, err := tasteSvc.TasteSignals(ctx, seed.MediaType, seed.TMDBID)
				similarResults[index].recs, similarResults[index].recsErr = signals.Recommendations, err
			}
			similarResults[index].titles, similarResults[index].err = service.Similar(ctx, seed.MediaType, seed.TMDBID)
		}()
	}
	similarWG.Wait()

	for index, seed := range seeds {
		result := similarResults[index]
		recencyScore := personalizedRecencyScore(seed.Activity, cutoff, now) * 14
		// TMDB /recommendations (audience co-watching) leads; the genre and
		// keyword Similar engine fills in behind it.
		diagnostics.RecommendationItemCount += len(result.recs)
		for idx, rec := range result.recs {
			if idx >= personalizedSimilarLimitPerSeed {
				break
			}
			rankScore := maxFloat(0, 60-float64(idx)*1.8)
			addCandidate(rec.Title, rec.GenreIDs, rankScore*seed.Strength+recencyScore, seed.Key)
		}
		if result.err != nil {
			diagnostics.SimilarErrorCount++
			log.Printf("[metadata] personalized recommendations similar skipped user=%s seedIndex=%d type=%s: %v", userID, index, seed.MediaType, result.err)
			continue
		}
		diagnostics.SimilarItemCount += len(result.titles)
		for idx, title := range result.titles {
			if idx >= personalizedSimilarLimitPerSeed {
				break
			}
			rankScore := maxFloat(0, 40-float64(idx)*1.5)
			addCandidate(title, nil, rankScore*seed.Strength+recencyScore, seed.Key)
		}
	}

	if ctx.Err() != nil {
		movies := finalizePersonalizedBucket(movieCandidates, limitPerType)
		series := finalizePersonalizedBucket(seriesCandidates, limitPerType)
		items := interleavePersonalizedItems(movies, series, limitPerType)
		diagnostics.MovieCandidateCount = len(movieCandidates)
		diagnostics.SeriesCandidateCount = len(seriesCandidates)
		logPersonalizedBuildDiagnostics(userID, diagnostics, len(items), ctx.Err(), time.Since(startedAt))
		return PersonalizedRecommendationsResponse{
			Items:       items,
			Movies:      movies,
			Series:      series,
			Total:       len(items),
			SeedCount:   len(seeds),
			Explanation: buildPersonalizedExplanation(seeds, days, len(topTenAll)+len(topTenMovies)+len(topTenSeries) > 0),
		}
	}

	// Today's Top 10 and Trending only backfill a short shelf: they are on
	// Home already, so they add no discovery.
	if len(movieCandidates) < limitPerType || len(seriesCandidates) < limitPerType {
		for idx, item := range topTenAll {
			addCandidate(item.Title, nil, maxFloat(0, 4-float64(idx)*0.3), "top-ten")
		}
		for idx, item := range topTenMovies {
			addCandidate(item.Title, nil, maxFloat(0, 6-float64(idx)*0.4), "top-ten-movie")
		}
		for idx, item := range topTenSeries {
			addCandidate(item.Title, nil, maxFloat(0, 6-float64(idx)*0.4), "top-ten-series")
		}
	}

	if len(movieCandidates) < limitPerType {
		if items, err := service.Trending(ctx, "movie"); err == nil {
			diagnostics.TrendingItemCount += len(items)
			for idx, item := range items {
				addCandidate(item.Title, nil, maxFloat(0, 10-float64(idx)*0.08), "trending-movie")
			}
		} else {
			diagnostics.TrendingErrorCount++
			log.Printf("[metadata] personalized recommendations movie trending skipped user=%s: %v", userID, err)
		}
	}
	if len(seriesCandidates) < limitPerType {
		if items, err := service.Trending(ctx, "series"); err == nil {
			diagnostics.TrendingItemCount += len(items)
			for idx, item := range items {
				addCandidate(item.Title, nil, maxFloat(0, 10-float64(idx)*0.08), "trending-series")
			}
		} else {
			diagnostics.TrendingErrorCount++
			log.Printf("[metadata] personalized recommendations series trending skipped user=%s: %v", userID, err)
		}
	}

	movies := finalizePersonalizedBucket(movieCandidates, limitPerType)
	series := finalizePersonalizedBucket(seriesCandidates, limitPerType)
	enrichPersonalizedArtwork(ctx, movies, service, deferArtwork...)
	enrichPersonalizedArtwork(ctx, series, service, deferArtwork...)
	items := interleavePersonalizedItems(movies, series, limitPerType)
	diagnostics.MovieCandidateCount = len(movieCandidates)
	diagnostics.SeriesCandidateCount = len(seriesCandidates)
	logPersonalizedBuildDiagnostics(userID, diagnostics, len(items), ctx.Err(), time.Since(startedAt))
	return PersonalizedRecommendationsResponse{
		Items:       items,
		Movies:      movies,
		Series:      series,
		Total:       len(items),
		SeedCount:   len(seeds),
		Explanation: buildPersonalizedExplanation(seeds, days, len(topTenAll)+len(topTenMovies)+len(topTenSeries) > 0),
	}
}

func summarizePersonalizedSeedEligibility(
	history []models.WatchHistoryItem,
	progress []models.PlaybackProgress,
	cutoff time.Time,
) personalizedBuildDiagnostics {
	diagnostics := personalizedBuildDiagnostics{
		HistoryCount:  len(history),
		ProgressCount: len(progress),
	}
	for _, item := range history {
		if !item.Watched {
			continue
		}
		activity := firstNonZeroTime(item.WatchedAt, item.UpdatedAt)
		if activity.Before(cutoff) {
			continue
		}
		diagnostics.RecentWatchedCount++
		mediaType, _, id, ids := personalizedHistoryIdentity(item)
		if mediaType != "" && extractTMDBID(mediaType, id, ids) <= 0 {
			diagnostics.MissingTMDBCount++
		}
	}
	for _, item := range progress {
		if item.HiddenFromContinueWatching || item.PercentWatched < 20 || item.UpdatedAt.Before(cutoff) {
			continue
		}
		diagnostics.RecentProgressCount++
		mediaType, _, id, ids := personalizedProgressIdentity(item)
		if mediaType != "" && extractTMDBID(mediaType, id, ids) <= 0 {
			diagnostics.MissingTMDBCount++
		}
	}
	return diagnostics
}

func logPersonalizedBuildDiagnostics(
	userID string,
	diagnostics personalizedBuildDiagnostics,
	itemCount int,
	buildErr error,
	duration time.Duration,
) {
	log.Printf(
		"[metadata] personalized recommendations build user=%s history=%d progress=%d recentWatched=%d recentProgress20=%d missingTMDB=%d seeds=%d similarItems=%d similarErrors=%d topTenItems=%d trendingItems=%d trendingErrors=%d movieCandidates=%d seriesCandidates=%d items=%d duration=%s contextErr=%v",
		userID,
		diagnostics.HistoryCount,
		diagnostics.ProgressCount,
		diagnostics.RecentWatchedCount,
		diagnostics.RecentProgressCount,
		diagnostics.MissingTMDBCount,
		diagnostics.SeedCount,
		diagnostics.SimilarItemCount,
		diagnostics.SimilarErrorCount,
		diagnostics.TopTenItemCount,
		diagnostics.TrendingItemCount,
		diagnostics.TrendingErrorCount,
		diagnostics.MovieCandidateCount,
		diagnostics.SeriesCandidateCount,
		itemCount,
		duration.Round(time.Millisecond),
		buildErr,
	)
}

func isPersonalizedRatingAllowed(title models.Title, filter personalizedKidsRatingFilter) bool {
	maxRating := filter.maxTVRating
	if strings.EqualFold(title.MediaType, "movie") {
		maxRating = filter.maxMovieRating
	}
	if strings.TrimSpace(maxRating) == "" {
		return true
	}
	return kids.IsRatingAllowed(title.Certification, maxRating, title.MediaType)
}

func buildPersonalizedSeeds(userID string, history []models.WatchHistoryItem, progress []models.PlaybackProgress, cutoff, now time.Time, limit int) []personalizedSeed {
	byKey := make(map[string]personalizedSeed)
	addSeed := func(seed personalizedSeed) {
		if seed.TMDBID <= 0 || seed.MediaType == "" || seed.Activity.Before(cutoff) {
			return
		}
		seed.Key = seed.MediaType + ":tmdb:" + strconv.FormatInt(seed.TMDBID, 10)
		existing, ok := byKey[seed.Key]
		if !ok {
			byKey[seed.Key] = seed
			return
		}
		if seed.Activity.After(existing.Activity) {
			existing.Activity = seed.Activity
			if seed.Source != "" {
				existing.Source = seed.Source
			}
		}
		if seed.Title != "" {
			existing.Title = seed.Title
		}
		existing.Strength = minFloat(1.7, existing.Strength+seed.Strength*0.35)
		byKey[seed.Key] = existing
	}

	for _, item := range history {
		if !item.Watched {
			continue
		}
		activity := firstNonZeroTime(item.WatchedAt, item.UpdatedAt)
		mediaType, title, id, ids := personalizedHistoryIdentity(item)
		tmdbID := extractTMDBID(mediaType, id, ids)
		addSeed(personalizedSeed{
			MediaType: mediaType,
			TMDBID:    tmdbID,
			Title:     title,
			Activity:  activity,
			Strength:  1.0,
			Source:    "watched",
		})
	}

	for _, item := range progress {
		if item.HiddenFromContinueWatching || item.PercentWatched < 20 {
			continue
		}
		mediaType, title, id, ids := personalizedProgressIdentity(item)
		tmdbID := extractTMDBID(mediaType, id, ids)
		strength := 0.45 + minFloat(item.PercentWatched, 95)/190
		addSeed(personalizedSeed{
			MediaType: mediaType,
			TMDBID:    tmdbID,
			Title:     title,
			Activity:  item.UpdatedAt,
			Strength:  strength,
			Source:    "progress",
		})
	}

	seeds := make([]personalizedSeed, 0, len(byKey))
	for _, seed := range byKey {
		seeds = append(seeds, seed)
	}
	dayKey := now.Format("2006-01-02")
	sort.SliceStable(seeds, func(i, j int) bool {
		a := personalizedSeedSampleScore(userID, dayKey, seeds[i], cutoff, now)
		b := personalizedSeedSampleScore(userID, dayKey, seeds[j], cutoff, now)
		if a == b {
			return seeds[i].Key < seeds[j].Key
		}
		return a > b
	})
	if len(seeds) > limit {
		seeds = seeds[:limit]
	}
	return seeds
}

func personalizedSeedSampleScore(userID, dayKey string, seed personalizedSeed, cutoff, now time.Time) float64 {
	random := stableUnitFloat(userID + "|" + dayKey + "|" + seed.Key)
	recency := personalizedRecencyScore(seed.Activity, cutoff, now)
	return random*0.58 + recency*0.28 + minFloat(seed.Strength, 1.7)/1.7*0.14
}

func buildPersonalizedExplanation(seeds []personalizedSeed, days int, popularityBoost bool) *PersonalizedRecommendationExplanation {
	if len(seeds) == 0 {
		return nil
	}
	displayCount := min(3, len(seeds))
	names := make([]string, 0, displayCount)
	for _, seed := range seeds {
		if strings.TrimSpace(seed.Title) == "" {
			continue
		}
		names = append(names, seed.Title)
		if len(names) >= displayCount {
			break
		}
	}
	summary := "Based on your recent watch activity"
	if len(names) > 0 {
		summary = "Because you watched " + joinPersonalizedNames(names)
	}

	details := make([]PersonalizedRecommendationSeed, 0, min(len(seeds), 12))
	for _, seed := range seeds {
		title := strings.TrimSpace(seed.Title)
		if title == "" {
			continue
		}
		source := seed.Source
		if source == "" {
			source = "watched"
		}
		activity := ""
		if !seed.Activity.IsZero() {
			activity = seed.Activity.UTC().Format(time.RFC3339)
		}
		details = append(details, PersonalizedRecommendationSeed{
			Title:     title,
			MediaType: seed.MediaType,
			TMDBID:    seed.TMDBID,
			Source:    source,
			Activity:  activity,
		})
		if len(details) >= 12 {
			break
		}
	}

	return &PersonalizedRecommendationExplanation{
		Summary:         summary,
		Days:            days,
		SeedCount:       len(seeds),
		Seeds:           details,
		PopularityBoost: popularityBoost,
		ExcludesKnown:   true,
	}
}

func joinPersonalizedNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	default:
		return strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1]
	}
}
