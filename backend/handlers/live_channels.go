package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/livelineup"
)

func (h *LiveHandler) getChannels(w http.ResponseWriter, r *http.Request, admin bool) {
	requestStartedAt := time.Now()
	var allChannels []LiveChannel
	var categorySourceChannels []LiveChannel
	stalkerCategoryTotal := -1
	var stalkerAvailableCategories []string
	request, paginated, err := parseLiveChannelsRequest(w, r)
	if err != nil {
		status := http.StatusBadRequest
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), status)
		return
	}
	offset := 0
	limit := 0
	if paginated {
		offset = *request.Offset
		limit = *request.Limit
	}
	profileID := request.ProfileID
	requestedSourceID := request.SourceID
	if !liveProfileAccessible(r, h.usersSvc, profileID) {
		http.Error(w, `{"error":"profile not found"}`, http.StatusNotFound)
		return
	}
	log.Printf(
		"[live] GetChannels request start profileId=%q sourceId=%q paginated=%t offset=%d limit=%d categoryCount=%d favoriteCount=%d favoritesOnly=%q filter=%+q",
		profileID,
		requestedSourceID,
		paginated,
		offset,
		limit,
		len(request.Categories),
		len(request.FavoriteIDs),
		strconv.FormatBool(request.FavoritesOnly),
		request.Filter,
	)

	settings, err := h.cfgManager.Load()
	if err != nil {
		log.Printf("[live] GetChannels error loading settings: %v", err)
		http.Error(w, `{"error":"failed to load settings"}`, http.StatusInternalServerError)
		return
	}

	var src models.ResolvedLiveSource
	if admin && profileID == "" {
		src = globalResolvedLiveSource(settings)
	} else {
		src = h.resolveProfileLiveSourceForID(profileID, settings)
	}
	filter := config.LiveTVFilterSettings{
		EnabledCategories: src.EnabledCategories,
		MaxChannels:       src.MaxChannels,
	}
	// The admin's global view (no profile) lists the providers' channels as
	// they are; every profile request goes through its lineup.
	var lineup *livelineup.View
	if !(admin && profileID == "") {
		if lineup, err = h.lineupView(r, profileID); err != nil {
			log.Printf("[live] GetChannels error loading lineup: %v", err)
			http.Error(w, `{"error":"live lineup unavailable"}`, http.StatusServiceUnavailable)
			return
		}
	}

	sources := resolvedLiveSources(src)
	if len(sources) == 0 {
		log.Printf(
			"[live] GetChannels error: no configured source profileId=%q sourceId=%q duration=%s",
			profileID,
			requestedSourceID,
			time.Since(requestStartedAt).Round(time.Millisecond),
		)
		http.Error(w, fmt.Sprintf(`{"error":%q}`, h.noLiveSourceMessage(profileID)), http.StatusConflict)
		return
	}
	selectedSources := selectM3USources(sources, requestedSourceID)
	if request.SourceIndex != nil {
		// Settings-list position: sources saved without an explicit id get a
		// generated one the admin UI cannot know, so it selects by index.
		selectedSources = selectLiveSourceByConfigIndex(sources, strconv.Itoa(*request.SourceIndex))
	}
	if len(selectedSources) == 0 {
		log.Printf(
			"[live] GetChannels error: unknown source profileId=%q sourceId=%q resolvedSourceCount=%d",
			profileID,
			requestedSourceID,
			len(sources),
		)
		http.Error(w, `{"error":"unknown source"}`, http.StatusBadRequest)
		return
	}
	selectedModes := make([]string, 0, len(selectedSources))
	for _, source := range selectedSources {
		selectedModes = append(selectedModes, source.Mode)
	}
	log.Printf(
		"[live] GetChannels sources resolved profileId=%q sourceId=%q resolved=%d selected=%d modes=%v filterCategoryCount=%d maxChannels=%d",
		profileID,
		requestedSourceID,
		len(sources),
		len(selectedSources),
		selectedModes,
		len(filter.EnabledCategories),
		filter.MaxChannels,
	)
	includeSourceInID := len(sources) > 1
	totalBeforeFilter := 0
	successfulSources := 0
	failedSources := 0
	// Sources are fetched concurrently: a cold load used to wait for each provider in
	// turn (on a 5-source lineup ~14 s Stremio + ~2 s Xtream + ...). Results are then
	// combined in configured order, so output is unchanged.
	fetched := fetchLiveSourcesConcurrently(r.Context(), selectedSources, func(liveSource resolvedM3USource) bool {
		return request.FavoritesOnly && !liveSourceMayContainFavorites(liveSource.ID, request.FavoriteIDs, includeSourceInID)
	}, func(ctx context.Context, liveSource resolvedM3USource) liveSourceFetch {
		result := liveSourceFetch{errorMessage: "failed to fetch channels", stalkerTotal: -1}
		switch liveSource.Mode {
		case "xtream":
			result.channels, result.err = h.fetchXtreamChannels(ctx, liveSource.XtreamHost, liveSource.XtreamUsername, liveSource.XtreamPassword, liveSource.ProxyURL)
		case "stremio":
			result.channels, result.err = h.fetchStremioChannels(ctx, liveSource.ManifestURL, liveSource.ProxyURL)
		case "stalker":
			// Category paging asks the portal for one page of one category, so
			// it cannot rename, reorder or drop single channels: a lineup that
			// does more than remove whole categories needs the full list.
			if paginated && request.Filter == "" && !request.FavoritesOnly && len(selectedSources) == 1 &&
				!lineup.Ordered() && lineup.Source(liveSource.ID).CategoriesOnly() {
				result.channels, result.stalkerTotal, result.stalkerCategories, result.err = fetchStalkerCategoryChannels(
					ctx, stalkerConfigFromResolvedSource(liveSource), request.Categories, offset+limit,
				)
			} else {
				result.channels, result.err = fetchStalkerChannels(ctx, stalkerConfigFromResolvedSource(liveSource))
			}
		default:
			var contents string
			contents, result.err = h.fetchPlaylistContents(ctx, liveSource.PlaylistURL, liveSource.ProxyURL)
			if result.err == nil {
				result.channels = h.parsedPlaylists.parse(contents)
			}
			result.errorMessage = "failed to fetch playlist"
		}
		return result
	})
	for index, liveSource := range selectedSources {
		result := fetched[index]
		if result.skipped {
			continue
		}
		sourceFilter := filter
		if liveSource.HasFilterOverride {
			sourceFilter = liveSource.Filter
		}
		sourceChannels := result.channels
		var availabilityChannels []LiveChannel
		sourceErr := result.err
		sourceErrorMessage := result.errorMessage
		if result.stalkerTotal >= 0 {
			stalkerCategoryTotal = result.stalkerTotal
			stalkerAvailableCategories = result.stalkerCategories
			availabilityChannels = make([]LiveChannel, 0, len(stalkerAvailableCategories))
			for _, category := range stalkerAvailableCategories {
				availabilityChannels = append(availabilityChannels, LiveChannel{Group: category})
			}
		}
		if sourceErr != nil {
			log.Printf("[live] GetChannels %s error for source %q: %v", liveSource.Mode, liveSource.ID, sourceErr)
			failedSources++
			if len(selectedSources) == 1 {
				http.Error(w, fmt.Sprintf(`{"error":%q}`, sourceErrorMessage), http.StatusBadGateway)
				return
			}
			continue
		}
		successfulSources++
		if availabilityChannels == nil {
			availabilityChannels = sourceChannels
		}
		totalBeforeFilter += len(sourceChannels)
		enabledAvailabilityChannels := filterChannelsByEnabledCategories(availabilityChannels, sourceFilter.EnabledCategories)
		enabledChannels := filterChannelsByEnabledCategories(sourceChannels, sourceFilter.EnabledCategories)
		if sourceLineup := lineup.Source(liveSource.ID); sourceLineup != nil {
			enabledChannels = applyLiveLineup(enabledChannels, sourceLineup, false)
			if result.stalkerTotal >= 0 {
				// Category paging (see the Stalker note above): the lineup
				// only removes categories, also from the portal's own list.
				enabledAvailabilityChannels = applyLiveLineup(enabledAvailabilityChannels, sourceLineup, false)
			} else {
				enabledAvailabilityChannels = enabledChannels
			}
		}
		categorySourceChannels = append(categorySourceChannels, enabledAvailabilityChannels...)
		selectedChannels := filterChannelsByRequestedCategories(
			enabledChannels, request.Categories, request.FavoriteIDs, liveSource.ID, includeSourceInID,
		)
		if sourceFilter.MaxChannels > 0 && len(selectedChannels) > sourceFilter.MaxChannels {
			selectedChannels = selectedChannels[:sourceFilter.MaxChannels]
			if stalkerCategoryTotal > sourceFilter.MaxChannels {
				stalkerCategoryTotal = sourceFilter.MaxChannels
			}
		}
		allChannels = append(allChannels, tagChannelsWithSource(selectedChannels, liveSource, includeSourceInID)...)
	}
	if successfulSources == 0 && failedSources > 0 {
		http.Error(w, `{"error":"failed to fetch channels"}`, http.StatusBadGateway)
		return
	}
	if failedSources > 0 {
		log.Printf("[live] GetChannels returned available sources after %d of %d sources failed", failedSources, len(selectedSources))
	}

	sortLiveChannelsByLineup(allChannels, lineup)
	filteredChannels := allChannels

	// Extract available categories from filtered channels (only categories with actual channels)
	categoryInfos := extractCategories(categorySourceChannels)
	availableCategories := make([]string, len(categoryInfos))
	for i, cat := range categoryInfos {
		availableCategories[i] = cat.Name
	}
	sortLiveCategoryNamesByLineup(availableCategories, lineup)

	requestedCategories := make(map[string]struct{})
	for _, category := range request.Categories {
		if category = strings.TrimSpace(category); category != "" {
			requestedCategories[category] = struct{}{}
		}
	}
	requestedFavoriteIDs := make(map[string]struct{})
	for _, channelID := range request.FavoriteIDs {
		if channelID = strings.TrimSpace(channelID); channelID != "" {
			requestedFavoriteIDs[channelID] = struct{}{}
		}
	}
	favoritesOnly := request.FavoritesOnly
	hasValidCategorySelection := false
	for _, category := range availableCategories {
		if _, selected := requestedCategories[category]; selected {
			hasValidCategorySelection = true
			break
		}
	}
	if favoritesOnly || hasValidCategorySelection {
		selected := make([]LiveChannel, 0, len(filteredChannels))
		for _, channel := range filteredChannels {
			_, favorite := requestedFavoriteIDs[channel.ID]
			_, categorySelected := requestedCategories[channel.Group]
			if (favoritesOnly && favorite) || (!favoritesOnly && (favorite || categorySelected)) {
				selected = append(selected, channel)
			}
		}
		filteredChannels = selected
	}
	// A search keeps favorites pinned in the full list, but in favorites-only mode every
	// channel is a favorite, so pinning them would make the search match everything.
	searchPinnedIDs := requestedFavoriteIDs
	if favoritesOnly {
		searchPinnedIDs = nil
	}
	filteredChannels = filterLiveChannelsByText(
		filteredChannels,
		request.Filter,
		searchPinnedIDs,
		h.epgService,
		time.Duration(src.EPGTimeOffsetMinutes)*time.Minute,
	)
	filteredChannels = orderFavoriteChannelsFirst(filteredChannels, requestedFavoriteIDs)

	total := len(filteredChannels)
	responseTotal := total
	if stalkerCategoryTotal >= 0 {
		responseTotal = stalkerCategoryTotal
	}
	pageChannels := filteredChannels
	responseOffset := 0
	responseLimit := total
	if paginated {
		responseOffset = offset
		responseLimit = limit
		start := min(offset, total)
		end := min(start+limit, total)
		pageChannels = filteredChannels[start:end]
	}

	// Note: StreamURL will be set by frontend based on channel.url
	// The frontend calls buildLiveStreamUrl to create the proxied URL

	pageChannels = fillLogosFromGuide(pageChannels, h.epgService)
	if pageChannels == nil {
		// An empty source must encode as [], not null; the native clients fail to decode null.
		pageChannels = []LiveChannel{}
	}

	response := LiveChannelsResponse{
		Channels:            pageChannels,
		TotalBeforeFilter:   totalBeforeFilter,
		Total:               responseTotal,
		Offset:              responseOffset,
		Limit:               responseLimit,
		HasMore:             responseOffset+len(pageChannels) < responseTotal,
		AvailableCategories: availableCategories,
		Sources:             liveSourceOptions(resolvedLiveSources(src)),
	}
	log.Printf(
		"[live] GetChannels response profileId=%q sourceId=%q returned=%d total=%d totalBeforeFilter=%d availableCategories=%d hasMore=%t duration=%s",
		profileID,
		requestedSourceID,
		len(pageChannels),
		total,
		totalBeforeFilter,
		len(availableCategories),
		response.HasMore,
		time.Since(requestStartedAt).Round(time.Millisecond),
	)

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("[live] GetChannels JSON encode error: %v", err)
	}
}

// GetCategories returns all available categories from the configured playlist.
func (h *LiveHandler) GetCategories(w http.ResponseWriter, r *http.Request) {
	h.getCategories(w, r, false)
}

// AdminGetCategories serves the admin settings category picker. Without a
// profileId it edits the global source list, so profile-restricted sources
// must stay visible and keep their settings-list indexes.
func (h *LiveHandler) AdminGetCategories(w http.ResponseWriter, r *http.Request) {
	h.getCategories(w, r, true)
}

func (h *LiveHandler) getCategories(w http.ResponseWriter, r *http.Request, admin bool) {
	var categoryCounts categoryCounter

	settings, err := h.cfgManager.Load()
	if err != nil {
		log.Printf("[live] GetCategories error loading settings: %v", err)
		http.Error(w, `{"error":"failed to load settings"}`, http.StatusInternalServerError)
		return
	}

	var src models.ResolvedLiveSource
	if admin && strings.TrimSpace(r.URL.Query().Get("profileId")) == "" {
		src = globalResolvedLiveSource(settings)
	} else {
		src = h.resolveProfileLiveSource(r, settings)
	}

	sources := resolvedLiveSources(src)
	if len(sources) == 0 {
		log.Printf("[live] GetCategories error: no playlist URL configured")
		http.Error(w, `{"error":"failed to fetch playlist"}`, http.StatusBadGateway)
		return
	}
	selectedSources := selectM3USources(sources, r.URL.Query().Get("sourceId"))
	if _, hasIndex := r.URL.Query()["sourceIndex"]; hasIndex {
		selectedSources = selectLiveSourceByConfigIndex(sources, r.URL.Query().Get("sourceIndex"))
	}
	if len(selectedSources) == 0 {
		http.Error(w, `{"error":"unknown source"}`, http.StatusBadRequest)
		return
	}
	for _, liveSource := range selectedSources {
		if liveSource.Mode == "xtream" {
			channels, err := h.fetchXtreamChannels(r.Context(), liveSource.XtreamHost, liveSource.XtreamUsername, liveSource.XtreamPassword, liveSource.ProxyURL)
			if err != nil {
				log.Printf("[live] GetCategories Xtream error for source %q: %v", liveSource.ID, err)
				http.Error(w, `{"error":"failed to fetch categories"}`, http.StatusBadGateway)
				return
			}
			for _, category := range extractCategories(channels) {
				categoryCounts.add(category.Name, category.ChannelCount)
			}
			continue
		}
		if liveSource.Mode == "stremio" {
			channels, err := h.fetchStremioChannels(r.Context(), liveSource.ManifestURL, liveSource.ProxyURL)
			if err != nil {
				log.Printf("[live] GetCategories Stremio error for source %q: %v", liveSource.ID, err)
				http.Error(w, `{"error":"failed to fetch categories"}`, http.StatusBadGateway)
				return
			}
			for _, category := range extractCategories(channels) {
				categoryCounts.add(category.Name, category.ChannelCount)
			}
			continue
		}
		if liveSource.Mode == "stalker" {
			channels, err := fetchStalkerChannels(r.Context(), stalkerConfigFromResolvedSource(liveSource))
			if err != nil {
				log.Printf("[live] GetCategories Stalker error for source %q: %v", liveSource.ID, err)
				http.Error(w, `{"error":"failed to fetch categories"}`, http.StatusBadGateway)
				return
			}
			for _, category := range extractCategories(channels) {
				categoryCounts.add(category.Name, category.ChannelCount)
			}
			continue
		}
		categories, err := h.fetchM3UCategories(r.Context(), liveSource.PlaylistURL, liveSource.ProxyURL)
		if err != nil {
			log.Printf("[live] GetCategories error for source %q: %v", liveSource.ID, err)
			http.Error(w, `{"error":"failed to fetch playlist"}`, http.StatusBadGateway)
			return
		}
		for _, category := range categories {
			categoryCounts.add(category.Name, category.ChannelCount)
		}
	}

	response := CategoriesResponse{
		Categories: categoryCounts.infos(),
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("[live] GetCategories JSON encode error: %v", err)
	}
}

// Favorites use source-prefixed IDs in multi-source catalogs. Avoid contacting
// unrelated providers just to discard their entire catalogs afterward.
func liveSourceMayContainFavorites(sourceID string, favoriteIDs []string, includeSourceInID bool) bool {
	for _, id := range favoriteIDs {
		id = strings.TrimSpace(id)
		if id != "" && (!includeSourceInID || sourceID == "" || strings.HasPrefix(id, sourceID+":")) {
			return true
		}
	}
	return false
}
