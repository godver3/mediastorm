package handlers

import (
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	internalusenet "novastream/internal/usenet"

	"novastream/models"
)

// directLinkDashboardRow renders a direct-link playback as a dashboard row.
func directLinkDashboardRow(playback DirectLinkPlayback, profileName string, clientsByID map[string]models.Client) map[string]interface{} {
	meta := playback.MediaMetadata
	percent := 0.0
	if playback.Duration > 0 {
		percent = math.Min(100, playback.Position/playback.Duration*100)
	}
	row := map[string]interface{}{
		"id":               playback.ID,
		"type":             directLinkStreamType,
		"direct_link":      true,
		"is_live":          false,
		"service_type":     dashboardStreamServiceType(false, "", playback.Path),
		"debrid_provider":  dashboardDebridProvider("", "", playback.Path),
		"path":             playback.Path,
		"filename":         playback.Filename,
		"item_id":          meta.ItemID,
		"profile_id":       playback.ProfileID,
		"profile_name":     profileName,
		"account_id":       playback.AccountID,
		"client_ip":        playback.ClientIP,
		"created_at":       playback.StartTime,
		"last_access":      playback.LastHeartbeat,
		"last_updated":     playback.LastHeartbeat,
		"duration":         playback.Duration,
		"current_position": playback.Position,
		"percent_watched":  percent,
		"bytes_streamed":   int64(0),
		"throughput_bps":   int64(0),
		"media_type":       meta.MediaType,
		"title":            meta.Title,
		"year":             meta.Year,
		"season_number":    meta.SeasonNumber,
		"episode_number":   meta.EpisodeNumber,
		"episode_name":     meta.EpisodeName,
		"posterUrl":        meta.PosterURL,
		"externalIds":      streamExternalIDs(meta.ItemID, meta.ExternalIDs),
	}
	if playback.IsPaused {
		row["is_paused"] = true
	} else if playback.IsBuffering {
		row["is_buffering"] = true
	}
	addDashboardDeviceInfo(row, playback.ClientID, clientsByID)
	return row
}

// dashboardProgressUpdatedAt returns an interpolation anchor only for a fresh
// playback heartbeat. A stale progress row may belong to an earlier viewing
// session; exposing that old timestamp makes the dashboard add the entire gap
// to the resume position and can immediately display 100%.
func dashboardProgressUpdatedAt(
	progress *models.PlaybackProgress,
	progressFresh bool,
	shareUpdatedAt time.Time,
	shareFresh bool,
) (time.Time, bool) {
	if shareFresh && !shareUpdatedAt.IsZero() {
		return shareUpdatedAt, true
	}
	if progressFresh && progress != nil && !progress.UpdatedAt.IsZero() {
		return progress.UpdatedAt, true
	}
	return time.Time{}, false
}

// mergeDashboardStreamRows collapses dashboard stream entries that represent the
// same playback (same profile + media item) into a single row. Native players open
// multiple concurrent byte-range connections per file, each tracked separately; this
// dedupes them so the dashboard shows one card per playback. The grouping key matches
// streamSlotKey so it is consistent with the stream-limit accounting.
//
// For each group the most-recently-active entry is kept as the representative (so its
// progress/state/position are the freshest), while bytes transferred and throughput
// are summed across all member connections to reflect the true aggregate.
// applyPlaybackSlotStats replaces each direct row's per-request bytes and
// throughput with its playback's totals across range requests.
func applyPlaybackSlotStats(rows []map[string]interface{}, stats map[string]PlaybackSlotStats) {
	str := func(m map[string]interface{}, k string) string {
		v, _ := m[k].(string)
		return v
	}
	for _, row := range rows {
		if str(row, "type") != "direct" {
			continue
		}
		key := streamSlotKey(str(row, "profile_id"), str(row, "profile_name"), str(row, "client_ip"), str(row, "media_type"), str(row, "item_id"), str(row, "path"))
		if st, ok := stats[key]; ok {
			row["bytes_streamed"] = st.BytesStreamed
			row["throughput_bps"] = st.ThroughputBps
		}
	}
}

func mergeDashboardStreamRows(rows []map[string]interface{}) []map[string]interface{} {
	if len(rows) <= 1 {
		return rows
	}

	str := func(m map[string]interface{}, k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	num := func(m map[string]interface{}, k string) int64 {
		switch v := m[k].(type) {
		case int64:
			return v
		case int:
			return int64(v)
		case float64:
			return int64(v)
		}
		return 0
	}
	activityOf := func(m map[string]interface{}) time.Time {
		for _, k := range []string{"last_updated", "last_access", "created_at"} {
			if t, ok := m[k].(time.Time); ok && !t.IsZero() {
				return t
			}
		}
		return time.Time{}
	}
	rowKey := func(m map[string]interface{}) string {
		key := streamSlotKey(str(m, "profile_id"), str(m, "profile_name"), str(m, "client_ip"), str(m, "media_type"), str(m, "item_id"), str(m, "path"))
		if key == "" {
			return str(m, "id")
		}
		return key
	}

	order := make([]string, 0, len(rows))
	groups := make(map[string][]map[string]interface{})
	for _, row := range rows {
		key := rowKey(row)
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], row)
	}

	merged := make([]map[string]interface{}, 0, len(order))
	for _, key := range order {
		group := groups[key]
		if len(group) == 1 {
			merged = append(merged, group[0])
			continue
		}

		// Representative = most-recently-active member.
		rep := group[0]
		repAct := activityOf(rep)
		var totalBytes, totalThroughput int64
		viaShareLink := false
		for _, member := range group {
			totalBytes += num(member, "bytes_streamed")
			totalThroughput += num(member, "throughput_bps")
			if shared, ok := member["via_share_link"].(bool); ok && shared {
				viaShareLink = true
			}
			if act := activityOf(member); act.After(repAct) {
				rep = member
				repAct = act
			}
		}

		rep["bytes_streamed"] = totalBytes
		rep["throughput_bps"] = totalThroughput
		rep["connection_count"] = len(group)
		if viaShareLink {
			rep["via_share_link"] = true
		}
		merged = append(merged, rep)
	}
	return merged
}

func streamMetadataIsLive(meta StreamMediaMetadata, path string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(meta.MediaType))
	if mediaType == "live" || mediaType == "livetv" || mediaType == "live-tv" || mediaType == "channel" || mediaType == "channels" {
		return true
	}

	itemID := strings.ToLower(strings.TrimSpace(meta.ItemID))
	return strings.Contains(itemID, "/live/") || strings.Contains(strings.ToLower(strings.TrimSpace(path)), "/live/")
}

// dashboardStreamServiceType returns the playback source category shown by the
// active-stream dashboard. Live TV is intentionally labelled "stream" while
// VOD paths resolve to the two searchable playback services.
func dashboardStreamServiceType(isLive bool, sourceServiceType string, paths ...string) string {
	if isLive {
		return "stream"
	}
	if serviceType := normalizeStreamSourceServiceType(sourceServiceType); serviceType != "" {
		return serviceType
	}
	for _, sourcePath := range paths {
		normalized := strings.ToLower(strings.TrimSpace(sourcePath))
		normalized = strings.TrimPrefix(normalized, "/")
		normalized = strings.TrimPrefix(normalized, "webdav/")
		switch {
		case strings.HasPrefix(normalized, "localmedia:"):
			return "local"
		case strings.HasPrefix(normalized, "plexmedia:"):
			return "plex"
		case strings.HasPrefix(normalized, "jellyfinmedia:"):
			return "jellyfin"
		case strings.HasPrefix(normalized, "debrid/") || strings.Contains(normalized, "/debrid/"):
			return "debrid"
		}
	}
	return "usenet"
}

// dashboardDebridProvider prefers provider metadata carried by the playback
// request, then falls back to the provider segment in canonical debrid paths.
func dashboardDebridProvider(sourceServiceType, explicitProvider string, paths ...string) string {
	if normalizeStreamSourceServiceType(sourceServiceType) != "debrid" && dashboardStreamServiceType(false, sourceServiceType, paths...) != "debrid" {
		return ""
	}
	if provider := normalizeStreamDebridProvider(explicitProvider); provider != "" {
		return provider
	}

	for _, sourcePath := range paths {
		candidate := strings.TrimSpace(sourcePath)
		if parsed, err := url.Parse(candidate); err == nil && parsed.Path != "" {
			candidate = parsed.Path
		}
		normalized := "/" + strings.TrimLeft(strings.ToLower(candidate), "/")
		marker := "/debrid/"
		index := strings.Index(normalized, marker)
		if index < 0 {
			continue
		}
		provider := strings.SplitN(normalized[index+len(marker):], "/", 2)[0]
		switch strings.NewReplacer("-", "", "_", "", " ", "").Replace(provider) {
		case "realdebrid":
			return "realdebrid"
		case "torbox":
			return "torbox"
		case "alldebrid":
			return "alldebrid"
		case "premiumize":
			return "premiumize"
		case "torrin":
			return "torrin"
		default:
			return provider
		}
	}
	return ""
}

func streamExternalIDs(itemID string, ids map[string]string) map[string]string {
	merged := make(map[string]string)
	for key, value := range ids {
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if key != "" && value != "" {
			merged[key] = value
		}
	}

	trimmedItemID := strings.TrimSpace(itemID)
	parts := strings.Split(strings.ToLower(trimmedItemID), ":")
	if len(parts) >= 3 {
		switch parts[0] {
		case "tmdb":
			if merged["tmdb"] == "" {
				merged["tmdb"] = parts[2]
			}
		case "tvdb":
			if merged["tvdb"] == "" {
				merged["tvdb"] = parts[2]
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(trimmedItemID), "tt") && merged["imdb"] == "" {
		merged["imdb"] = trimmedItemID
	}

	if len(merged) == 0 {
		return nil
	}
	return merged
}

// GetStreams returns active streams as JSON
func (h *AdminUIHandler) GetStreams(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	w.Header().Set("Content-Type", "application/json")
	data, err := h.buildStreamsPayload(isAdmin, accountID)
	if err != nil {
		http.Error(w, `{"error":"Failed to build streams payload"}`, http.StatusInternalServerError)
		return
	}
	w.Write(data)
}

type dashboardRecentWatchItem struct {
	Title          string    `json:"title"`
	Subtitle       string    `json:"subtitle,omitempty"`
	MediaType      string    `json:"mediaType"`
	ArtworkURL     string    `json:"artworkUrl,omitempty"`
	ArtworkType    string    `json:"artworkType,omitempty"`
	ProfileID      string    `json:"profileId"`
	ProfileName    string    `json:"profileName"`
	ProfileColor   string    `json:"profileColor,omitempty"`
	WatchedAt      time.Time `json:"watchedAt"`
	WatchedSeconds float64   `json:"watchedSeconds,omitempty"`
	Source         string    `json:"source,omitempty"`
}

// includeMarkedWatches reports whether a history listing should include items
// only marked watched by hand (source=all). By default listings show real
// viewings: played here or synced from a service where they were watched.
func includeMarkedWatches(r *http.Request) bool {
	return r.URL.Query().Get("source") == "all"
}

type dashboardWatchTimeStats struct {
	WeekSeconds    float64                      `json:"weekSeconds"`
	MonthSeconds   float64                      `json:"monthSeconds"`
	EverSeconds    float64                      `json:"everSeconds"`
	MovieSeconds   float64                      `json:"movieSeconds"`
	EpisodeSeconds float64                      `json:"episodeSeconds"`
	LiveSeconds    float64                      `json:"liveSeconds"`
	OtherSeconds   float64                      `json:"otherSeconds"`
	ByRange        dashboardWatchTimeRangeStats `json:"byRange"`
	HasTracked     bool                         `json:"hasTracked"`
}

type dashboardWatchTimeRangeStats struct {
	Week  dashboardWatchTimeTypeStats `json:"week"`
	Month dashboardWatchTimeTypeStats `json:"month"`
	Ever  dashboardWatchTimeTypeStats `json:"ever"`
}

type dashboardWatchTimeTypeStats struct {
	TotalSeconds   float64 `json:"totalSeconds"`
	MovieSeconds   float64 `json:"movieSeconds"`
	EpisodeSeconds float64 `json:"episodeSeconds"`
	LiveSeconds    float64 `json:"liveSeconds"`
	OtherSeconds   float64 `json:"otherSeconds"`
}

type dashboardUsenetProviderActivity struct {
	ProviderID           string  `json:"providerId"`
	Host                 string  `json:"host"`
	State                string  `json:"state"`
	AcquiredConnections  int32   `json:"acquiredConnections"`
	AvailableConnections int32   `json:"availableConnections"`
	MaxConnections       int32   `json:"maxConnections"`
	DownloadedBytes      int64   `json:"downloadedBytes"`
	ArticlesRetrieved    int64   `json:"articlesRetrieved"`
	SuccessRate          float64 `json:"successRate"`
}

type dashboardUsenetActivity struct {
	Available         bool                              `json:"available"`
	ActiveReaders     int64                             `json:"activeReaders"`
	ActiveSegments    int64                             `json:"activeSegments"`
	EstimatedMemoryMB int64                             `json:"estimatedMemoryMB"`
	RecentBytesPerSec float64                           `json:"recentBytesPerSec"`
	Providers         []dashboardUsenetProviderActivity `json:"providers"`
	Usages            []internalusenet.ActivityUsage    `json:"usages"`
}

type dashboardProfileOption struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

type dashboardRecentWatchSource struct {
	item         models.WatchHistoryItem
	profileID    string
	profileName  string
	profileColor string
}
