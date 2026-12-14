package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	internalusenet "novastream/internal/usenet"

	"novastream/models"
	"novastream/services/history"
)

// GetDashboardStats returns scoped account/profile watch stats for the status page.
func (h *AdminUIHandler) GetDashboardStats(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	w.Header().Set("Content-Type", "application/json")

	if h.historyService == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"recent":         []dashboardRecentWatchItem{},
			"watchTime":      dashboardWatchTimeStats{},
			"usenetActivity": h.dashboardUsenetActivity(),
		})
		return
	}

	usersList := h.getScopedUsers(isAdmin, accountID)
	profiles := make([]dashboardProfileOption, 0, len(usersList))
	for _, user := range usersList {
		profileName := user.Name
		if profileName == "" {
			profileName = user.ID
		}
		profiles = append(profiles, dashboardProfileOption{
			ID:    user.ID,
			Name:  profileName,
			Color: user.Color,
		})
	}
	watchUsers := filterDashboardStatsUsers(usersList, strings.TrimSpace(r.URL.Query().Get("profileId")))
	watchMediaType := normalizeDashboardWatchMediaType(r.URL.Query().Get("mediaType"))
	now := time.Now().UTC()
	weekCutoff := now.AddDate(0, 0, -7)
	monthCutoff := now.AddDate(0, -1, 0)

	recentSources := make([]dashboardRecentWatchSource, 0, 16)
	watchTime := dashboardWatchTimeStats{}
	includeMarked := includeMarkedWatches(r)

	for _, user := range usersList {
		profileName := user.Name
		if profileName == "" {
			profileName = user.ID
		}

		items, err := h.historyService.ListWatchHistory(user.ID)
		if err == nil {
			watched := make([]models.WatchHistoryItem, 0, len(items))
			for _, item := range items {
				if !item.Watched {
					continue
				}
				watched = append(watched, item)
			}
			// Collapse the same watch recorded under multiple identifier forms
			// (absolute vs seasonal episode numbering, tmdb- vs tvdb-form IDs) so a
			// single watch yields one card with the seasonal episode form.
			recentItems := history.DedupeWatchHistory(watched)
			if !includeMarked {
				recentItems = history.FilterRealWatches(recentItems)
			}
			for _, item := range recentItems {
				recentSources = append(recentSources, dashboardRecentWatchSource{
					item:         item,
					profileID:    user.ID,
					profileName:  profileName,
					profileColor: user.Color,
				})
			}
		}
	}

	watchUserIDs := make(map[string]bool, len(watchUsers))
	for _, user := range watchUsers {
		watchUserIDs[user.ID] = true
	}
	for _, user := range usersList {
		if !watchUserIDs[user.ID] {
			continue
		}
		items, err := h.historyService.ListWatchHistory(user.ID)
		if err == nil {
			for _, item := range items {
				if !item.Watched {
					continue
				}
				if !dashboardWatchMediaTypeMatches(item.MediaType, watchMediaType) {
					continue
				}
				addDashboardWatchSeconds(&watchTime, item.MediaType, item.WatchedSeconds, item.WatchedAt, weekCutoff, monthCutoff)
			}
		}

		progressItems, err := h.historyService.ListPlaybackProgress(user.ID)
		if err == nil {
			for _, progress := range progressItems {
				if !dashboardWatchMediaTypeMatches(progress.MediaType, watchMediaType) {
					continue
				}
				addDashboardWatchSeconds(&watchTime, progress.MediaType, progress.WatchedSeconds, progress.UpdatedAt, weekCutoff, monthCutoff)
			}
		}
	}

	sort.Slice(recentSources, func(i, j int) bool {
		if recentSources[i].item.WatchedAt.Equal(recentSources[j].item.WatchedAt) {
			return dashboardHistoryTitle(recentSources[i].item) < dashboardHistoryTitle(recentSources[j].item)
		}
		return recentSources[i].item.WatchedAt.After(recentSources[j].item.WatchedAt)
	})
	if len(recentSources) > 5 {
		recentSources = recentSources[:5]
	}

	recent := make([]dashboardRecentWatchItem, 0, len(recentSources))
	for _, source := range recentSources {
		artworkURL, artworkType := h.dashboardRecentArtworkURL(r.Context(), source.item)
		recent = append(recent, dashboardRecentWatchItem{
			Title:          dashboardHistoryTitle(source.item),
			Subtitle:       dashboardHistorySubtitle(source.item),
			MediaType:      source.item.MediaType,
			ArtworkURL:     artworkURL,
			ArtworkType:    artworkType,
			ProfileID:      source.profileID,
			ProfileName:    source.profileName,
			ProfileColor:   source.profileColor,
			WatchedAt:      source.item.WatchedAt,
			WatchedSeconds: source.item.WatchedSeconds,
			Source:         source.item.Source,
		})
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"recent":         recent,
		"watchTime":      watchTime,
		"profiles":       profiles,
		"usenetActivity": h.dashboardUsenetActivity(),
	})
}

func (h *AdminUIHandler) dashboardUsenetActivity() dashboardUsenetActivity {
	activity := internalusenet.ActivityStats()
	result := dashboardUsenetActivity{
		ActiveReaders:     activity.ActiveReaders,
		ActiveSegments:    activity.ActiveSegments,
		EstimatedMemoryMB: activity.EstimatedMemoryMB,
		Usages:            activity.Usages,
	}

	if h.usenetPoolManager == nil || !h.usenetPoolManager.HasPool() {
		return result
	}

	cp, err := h.usenetPoolManager.GetPool()
	if err != nil || cp == nil {
		return result
	}

	snapshot := cp.GetMetricsSnapshot()
	result.Available = true
	result.RecentBytesPerSec = h.usenetSpeed.sample(time.Now(), snapshot.BytesDownloaded)
	result.Providers = make([]dashboardUsenetProviderActivity, 0, len(snapshot.ProviderMetrics))
	for _, p := range snapshot.ProviderMetrics {
		available := p.MaxConnections - p.ActiveConnections
		if available < 0 {
			available = 0
		}
		var successRate float64
		if attempts := p.ArticlesDownloaded + p.TotalErrors; attempts > 0 {
			successRate = float64(p.ArticlesDownloaded) / float64(attempts) * 100
		}
		result.Providers = append(result.Providers, dashboardUsenetProviderActivity{
			ProviderID:           p.Host,
			Host:                 p.Host,
			State:                p.State,
			AcquiredConnections:  int32(p.ActiveConnections),
			AvailableConnections: int32(available),
			MaxConnections:       int32(p.MaxConnections),
			DownloadedBytes:      p.BytesDownloaded,
			ArticlesRetrieved:    p.ArticlesDownloaded,
			SuccessRate:          successRate,
		})
	}
	sort.Slice(result.Providers, func(i, j int) bool {
		if result.Providers[i].AcquiredConnections == result.Providers[j].AcquiredConnections {
			return result.Providers[i].Host < result.Providers[j].Host
		}
		return result.Providers[i].AcquiredConnections > result.Providers[j].AcquiredConnections
	})

	return result
}

func filterDashboardStatsUsers(usersList []models.User, profileID string) []models.User {
	if profileID == "" || profileID == "all" {
		return usersList
	}
	for _, user := range usersList {
		if user.ID == profileID {
			return []models.User{user}
		}
	}
	return usersList
}

func normalizeDashboardWatchMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies":
		return "movie"
	case "episode", "episodes":
		return "episode"
	case "live", "livetv", "live-tv", "channel", "channels":
		return "live"
	default:
		return ""
	}
}

func dashboardWatchMediaTypeMatches(itemMediaType, filter string) bool {
	if filter == "" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(itemMediaType), filter)
}

func addDashboardWatchSeconds(stats *dashboardWatchTimeStats, mediaType string, seconds float64, at time.Time, weekCutoff, monthCutoff time.Time) {
	if seconds <= 0 {
		return
	}
	stats.HasTracked = true
	stats.EverSeconds += seconds
	addDashboardWatchTypeSeconds(&stats.ByRange.Ever, mediaType, seconds)
	stats.MovieSeconds = stats.ByRange.Ever.MovieSeconds
	stats.EpisodeSeconds = stats.ByRange.Ever.EpisodeSeconds
	stats.LiveSeconds = stats.ByRange.Ever.LiveSeconds
	stats.OtherSeconds = stats.ByRange.Ever.OtherSeconds
	if !at.IsZero() {
		t := at.UTC()
		if !t.Before(weekCutoff) {
			stats.WeekSeconds += seconds
			addDashboardWatchTypeSeconds(&stats.ByRange.Week, mediaType, seconds)
		}
		if !t.Before(monthCutoff) {
			stats.MonthSeconds += seconds
			addDashboardWatchTypeSeconds(&stats.ByRange.Month, mediaType, seconds)
		}
	}
}

func addDashboardWatchTypeSeconds(stats *dashboardWatchTimeTypeStats, mediaType string, seconds float64) {
	stats.TotalSeconds += seconds
	switch normalizeDashboardWatchMediaType(mediaType) {
	case "movie":
		stats.MovieSeconds += seconds
	case "episode":
		stats.EpisodeSeconds += seconds
	case "live":
		stats.LiveSeconds += seconds
	default:
		stats.OtherSeconds += seconds
	}
}

func dashboardHistoryTitle(item models.WatchHistoryItem) string {
	if item.MediaType == "episode" && item.SeriesName != "" {
		return item.SeriesName
	}
	if item.Name != "" {
		return item.Name
	}
	if item.SeriesName != "" {
		return item.SeriesName
	}
	return item.ItemID
}

func dashboardHistorySubtitle(item models.WatchHistoryItem) string {
	if item.MediaType != "episode" {
		if item.Year > 0 {
			return strconv.Itoa(item.Year)
		}
		return ""
	}
	episode := ""
	if item.SeasonNumber > 0 || item.EpisodeNumber > 0 {
		episode = fmt.Sprintf("S%02dE%02d", item.SeasonNumber, item.EpisodeNumber)
	}
	if item.Name != "" && item.SeriesName != "" {
		if episode != "" {
			return episode + " - " + item.Name
		}
		return item.Name
	}
	return episode
}

func (h *AdminUIHandler) dashboardRecentArtworkURL(ctx context.Context, item models.WatchHistoryItem) (string, string) {
	if h.metadataService == nil {
		return "", ""
	}
	switch item.MediaType {
	case "movie":
		title, err := h.metadataService.MovieDetails(ctx, dashboardMovieDetailsQuery(item))
		if err != nil || title == nil {
			return "", ""
		}
		return dashboardLandscapeTitleArtwork(*title), "movie"
	case "episode":
		details, err := h.metadataService.SeriesDetails(ctx, dashboardSeriesDetailsQuery(item))
		if err != nil || details == nil {
			return "", ""
		}
		if imageURL := dashboardEpisodeImageURL(*details, item.SeasonNumber, item.EpisodeNumber); imageURL != "" {
			return imageURL, "episode"
		}
		return dashboardLandscapeTitleArtwork(details.Title), "series"
	default:
		return "", ""
	}
}

func dashboardMovieDetailsQuery(item models.WatchHistoryItem) models.MovieDetailsQuery {
	tmdbID, tvdbID, imdbID := dashboardHistoryIDs(item)
	return models.MovieDetailsQuery{
		TitleID: item.ItemID,
		Name:    item.Name,
		Year:    item.Year,
		IMDBID:  imdbID,
		TMDBID:  tmdbID,
		TVDBID:  tvdbID,
	}
}

func dashboardSeriesDetailsQuery(item models.WatchHistoryItem) models.SeriesDetailsQuery {
	tmdbID, tvdbID, imdbID := dashboardHistoryIDs(item)
	name := item.SeriesName
	if name == "" {
		name = item.Name
	}
	return models.SeriesDetailsQuery{
		TitleID: item.SeriesID,
		Name:    name,
		Year:    item.Year,
		IMDBID:  imdbID,
		TMDBID:  tmdbID,
		TVDBID:  tvdbID,
	}
}

func dashboardHistoryIDs(item models.WatchHistoryItem) (tmdbID, tvdbID int64, imdbID string) {
	for key, value := range item.ExternalIDs {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "tmdb":
			tmdbID = parseDashboardInt64(value)
		case "tvdb":
			tvdbID = parseDashboardInt64(value)
		case "imdb":
			imdbID = strings.TrimSpace(value)
		}
	}
	if tmdbID == 0 {
		tmdbID = dashboardIDFromStructuredID(item.ItemID, "tmdb")
	}
	if tvdbID == 0 {
		tvdbID = dashboardIDFromStructuredID(item.ItemID, "tvdb")
	}
	if tvdbID == 0 {
		tvdbID = dashboardIDFromStructuredID(item.SeriesID, "tvdb")
	}
	if tmdbID == 0 {
		tmdbID = dashboardIDFromStructuredID(item.SeriesID, "tmdb")
	}
	if imdbID == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(item.ItemID)), "tt") {
		imdbID = strings.TrimSpace(item.ItemID)
	}
	return tmdbID, tvdbID, imdbID
}

func dashboardIDFromStructuredID(id, provider string) int64 {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(id)), ":")
	if len(parts) < 2 || parts[0] != provider {
		return 0
	}
	return parseDashboardInt64(parts[len(parts)-1])
}

func parseDashboardInt64(value string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return n
}
