package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

const (
	forYouMaxItems = 40
	// Hidden gems: well rated, enough votes to trust, not widely seen.
	forYouGemsQuery = "rating.gte=7.2&votes.gte=300&vote_count.lte=3000"
	// A language counts as one the profile watches from this share of its
	// weighted history; gems in other languages are dropped.
	forYouLanguageMinShare = 0.1
	// Person rows skip talk-show and cameo credits nobody rated.
	forYouPersonQuery = "votes.gte=100"
)

type forYouRequest struct {
	Kind      string // byw, gems, director, cast, streaming
	MediaType string // movie | series (byw, gems)
	ID        int64  // seed title, genre or person
}

func parseForYouSourceID(raw string) (forYouRequest, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	var req forYouRequest
	switch {
	case len(parts) == 3 && (parts[0] == "byw" || parts[0] == "gems"):
		req.Kind, req.MediaType = parts[0], normalizePersonalizedMediaType(parts[1])
		req.ID, _ = strconv.ParseInt(parts[2], 10, 64)
	case strings.Join(parts, ":") == forYouStreamingSourceID:
		return forYouRequest{Kind: "streaming"}, nil
	case len(parts) == 2 && (parts[0] == "director" || parts[0] == "cast"):
		req.Kind = parts[0]
		req.ID, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	if req.Kind == "" || req.ID <= 0 || (req.MediaType == "" && (req.Kind == "byw" || req.Kind == "gems")) {
		return forYouRequest{}, fmt.Errorf("invalid for-you source %q", raw)
	}
	return req, nil
}

// forYouList serves one discovery row (tmdb-list, sourceType "for-you").
// Every row drops what the profile has watched, started or watchlisted.
func (h *MetadataHandler) forYouList(w http.ResponseWriter, r *http.Request) {
	req, err := parseForYouSourceID(r.URL.Query().Get("sourceId"))
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	service := h.serviceForUser(userID)
	ctx := r.Context()

	var history []models.WatchHistoryItem
	var progress []models.PlaybackProgress
	if h.HistoryService != nil && userID != "" {
		history, _ = h.HistoryService.ListWatchHistory(userID)
		progress, _ = h.HistoryService.ListPlaybackProgress(userID)
	}
	watchlist := h.listWatchlist(userID)
	excluded := buildPersonalizedExclusion(history, progress)
	addWatchlistExclusion(excluded, watchlist)

	fingerprint := personalizedRecommendationsCacheKey(userID, 0, 0, history, progress) + ":" + watchlistFingerprint(watchlist)
	taste := h.tasteProfileFor(ctx, userID, fingerprint, history, progress, watchlist)
	var items []models.TrendingItem
	switch req.Kind {
	case "byw":
		items = h.becauseYouWatchedItems(ctx, service, req, taste)
	case "streaming":
		items = h.popularOnStreamingItems(ctx, service, taste)
	default:
		items, err = h.forYouTMDBItems(ctx, service, req)
		if req.Kind == "gems" {
			items = filterByLanguages(items, taste.watchedLanguages(forYouLanguageMinShare))
		}
	}
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusBadGateway)
		return
	}

	kids := h.personalizedKidsRatingFilter(userID)
	kept := make([]models.TrendingItem, 0, len(items))
	for _, item := range items {
		if item.Title.Adult || intersectsStringSet(titleExclusionKeys(item.Title), excluded) {
			continue
		}
		if kids.enabled && !isPersonalizedRatingAllowed(item.Title, kids) {
			continue
		}
		kept = append(kept, item)
		if len(kept) >= forYouMaxItems {
			break
		}
	}
	policy := resolveUnreleasedVisibilityPolicy(h.CfgManager, h.UserSettings, h.ClientSettings, userID, requestClientID(r), unreleasedVisibilityLists)
	if strings.EqualFold(r.URL.Query().Get("hideUnreleased"), "true") {
		policy.IncludeMovies, policy.IncludeShows = false, false
	}
	enrichTrendingMovieReleaseVisibility(ctx, kept, service, !policy.IncludeMovies)
	kept = filterTrendingItemsByUnreleasedVisibility(kept, policy)
	kept = h.filterTrendingByKids(ctx, userID, service, kept)
	for i := range kept {
		kept[i].Rank = i + 1
	}
	total := len(kept)
	limit, offset := parseLimitOffset(r)
	kept = paginateTrendingItems(kept, offset, limit)
	enrichTrendingRatings(kept, service)
	// Discovery candidates rarely sit in another shelf's cache, so fetch the
	// missing logos/backdrops like Recommended For You does. The cards phase
	// stays cache-only and asks the client to come back for artwork.
	deferArtwork := parseShelfLoadOptions(r).DeferArtwork || strings.EqualFold(r.URL.Query().Get("shelfPhase"), "cards")
	enrichPersonalizedArtwork(ctx, kept, service, deferArtwork)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(DiscoverNewResponse{Items: kept, Total: total, MetadataPending: deferArtwork})
}

// becauseYouWatchedItems ranks TMDB's recommendations for the seed ahead of
// the Similar engine's, nudged by the profile's genre taste.
func (h *MetadataHandler) becauseYouWatchedItems(ctx context.Context, service metadataService, req forYouRequest, taste *tasteProfile) []models.TrendingItem {
	key := tasteKey(req.MediaType, req.ID)
	type scored struct {
		title models.Title
		score float64
	}
	byKey := make(map[string]*scored)
	add := func(title models.Title, genreIDs []int64, score float64) {
		canonical := personalizedCanonicalTitleKey(title)
		if canonical == "" {
			return
		}
		score += taste.genreAffinity(req.MediaType, genreIDs) * personalizedTasteAffinityWeight
		score *= personalizedPopularityWeight(title)
		if existing := byKey[canonical]; existing != nil {
			existing.score += score * 0.5
			return
		}
		byKey[canonical] = &scored{title: title, score: score}
	}

	signals, ok := taste.signalsFor(key)
	if !ok {
		if svc, isTaste := service.(tasteSignalsService); isTaste {
			signals, _ = svc.TasteSignals(ctx, req.MediaType, req.ID)
		}
	}
	for idx, rec := range signals.Recommendations {
		add(rec.Title, rec.GenreIDs, 60-float64(idx)*1.5)
	}
	if similar, err := service.Similar(ctx, req.MediaType, req.ID); err == nil {
		for idx, title := range similar {
			add(title, nil, 40-float64(idx)*1.2)
		}
	}

	list := make([]*scored, 0, len(byKey))
	for _, candidate := range byKey {
		list = append(list, candidate)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score == list[j].score {
			return list[i].title.Name < list[j].title.Name
		}
		return list[i].score > list[j].score
	})
	items := make([]models.TrendingItem, 0, len(list))
	for _, candidate := range list {
		items = append(items, models.TrendingItem{Title: candidate.title})
	}
	return items
}

// filterByLanguages keeps titles in the given original languages; an empty
// set (no language signal yet) keeps everything.
func filterByLanguages(items []models.TrendingItem, languages map[string]bool) []models.TrendingItem {
	if len(languages) == 0 {
		return items
	}
	kept := items[:0:0]
	for _, item := range items {
		if languages[strings.ToLower(strings.TrimSpace(item.Title.Language))] {
			kept = append(kept, item)
		}
	}
	return kept
}

func (h *MetadataHandler) forYouTMDBItems(ctx context.Context, service metadataService, req forYouRequest) ([]models.TrendingItem, error) {
	svc, ok := service.(tmdbListService)
	if !ok {
		return nil, fmt.Errorf("TMDB lists are unavailable")
	}
	opts := metadatapkg.TMDBListOptions{SourceID: strconv.FormatInt(req.ID, 10), Limit: 120}
	switch req.Kind {
	case "gems":
		opts.SourceType = metadatapkg.TMDBSourceCustomDiscover
		opts.SourceID = ""
		opts.MediaType = tmdbMediaTypeFor(req.MediaType)
		opts.Sort = "vote_average.desc"
		opts.DiscoverQuery = "genres=" + strconv.FormatInt(req.ID, 10) + "&" + forYouGemsQuery
	case "director":
		opts.SourceType = metadatapkg.TMDBSourceDirectorCredits
		opts.MediaType = "all"
		opts.DiscoverQuery = forYouPersonQuery
	case "cast":
		opts.SourceType = metadatapkg.TMDBSourcePersonCredits
		opts.MediaType = "all"
		opts.DiscoverQuery = forYouPersonQuery
	}
	items, _, err := svc.GetTMDBList(ctx, opts)
	return items, err
}
