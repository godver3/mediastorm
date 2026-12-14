package handlers

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"novastream/models"
)

func (h *AdminUIHandler) buildStreamsPayload(isAdmin bool, accountID string) ([]byte, error) {
	// Pause detection thresholds
	const heartbeatEndedThreshold = 25 * time.Second
	const transportPauseThreshold = 30 * time.Second
	const transportHideThreshold = 60 * time.Second
	now := time.Now()
	clientsByID := make(map[string]models.Client)
	if h.clientsService != nil {
		for _, client := range h.clientsService.List() {
			clientsByID[client.ID] = client
		}
	}

	// Get allowed profile IDs for this account (for filtering)
	scopedUsers := h.getScopedUsers(isAdmin, accountID)
	allowedProfileIDs := make(map[string]bool)
	if !isAdmin {
		for _, u := range scopedUsers {
			allowedProfileIDs[u.ID] = true
		}
	}

	// Get all playback progress for matching
	var allProgress map[string][]models.PlaybackProgress
	if h.historyService != nil {
		allProgress = h.historyService.ListAllPlaybackProgress()
	}

	// Build user name -> ID map for reverse lookup
	nameToUserID := make(map[string]string)
	userIDToName := make(map[string]string)
	if h.usersService != nil {
		for _, user := range h.usersService.ListAll() {
			nameToUserID[strings.ToLower(user.Name)] = user.ID
			userIDToName[user.ID] = user.Name
		}
	}

	streams := []map[string]interface{}{}

	// Get HLS sessions
	if h.hlsManager != nil {
		h.hlsManager.mu.RLock()
		for _, session := range h.hlsManager.sessions {
			session.mu.RLock()
			// Skip "default" user streams - but only if profileName is also empty/default
			// (A stream with profileID="default" but valid profileName should still be shown)
			isDefaultProfile := strings.ToLower(session.ProfileID) == "default" || session.ProfileID == ""
			hasValidProfileName := session.ProfileName != "" && strings.ToLower(session.ProfileName) != "default"
			if isDefaultProfile && !hasValidProfileName {
				session.mu.RUnlock()
				continue
			}
			// Skip streams with 0 bytes transferred (not actually playing)
			if session.BytesStreamed == 0 {
				session.mu.RUnlock()
				continue
			}
			// Pause detection for HLS: use LastSegmentRequest (updated by keepalives)
			hlsActivity := session.LastSegmentRequest
			if hlsActivity.IsZero() {
				hlsActivity = session.LastAccess
			}
			// Skip streams that don't belong to this account's profiles
			if !isAdmin && !allowedProfileIDs[session.ProfileID] {
				session.mu.RUnlock()
				continue
			}
			filename := filepath.Base(session.Path)
			if filename == "" || filename == "." {
				filename = filepath.Base(session.OriginalPath)
			}

			// Match playback progress for position and media identification
			var matchedProgress *models.PlaybackProgress
			if !session.ViaShareLink {
				matchedProgress = findProgressByMediaMetadata(allProgress, session.ProfileID, session.ProfileName, session.MediaMetadata, nameToUserID)
			}
			duration := session.Duration
			var position, percent float64
			mediaType := session.MediaMetadata.MediaType
			title := session.MediaMetadata.Title
			if mediaType == "episode" && session.MediaMetadata.SeriesName != "" {
				title = session.MediaMetadata.SeriesName
			}
			episodeName := session.MediaMetadata.EpisodeName
			seasonNumber := session.MediaMetadata.SeasonNumber
			episodeNumber := session.MediaMetadata.EpisodeNumber
			year := session.MediaMetadata.Year
			posterURL := session.MediaMetadata.PosterURL
			externalIDs := streamExternalIDs(session.MediaMetadata.ItemID, session.MediaMetadata.ExternalIDs)

			if matchedProgress != nil {
				position = matchedProgress.Position
				percent = matchedProgress.PercentWatched
				if matchedProgress.Duration > 0 {
					duration = matchedProgress.Duration
				}
				// Media identification
				mediaType = matchedProgress.MediaType
				externalIDs = streamExternalIDs(matchedProgress.ItemID, matchedProgress.ExternalIDs)
				if matchedProgress.MediaType == "episode" {
					title = matchedProgress.SeriesName
					seasonNumber = matchedProgress.SeasonNumber
					episodeNumber = matchedProgress.EpisodeNumber
					episodeName = matchedProgress.EpisodeName
				} else {
					title = matchedProgress.MovieName
					year = matchedProgress.Year
				}
			}
			if session.ViaShareLink && !session.ShareUpdatedAt.IsZero() {
				position = session.SharePosition
				percent = session.SharePercent
				duration = session.ShareDuration
			}
			// HLS keepalives are the live playback source of truth. History and
			// share progress remain useful as fallback metadata for older clients.
			playbackStatePresent := !session.PlaybackUpdatedAt.IsZero()
			playbackStateFresh := playbackStatePresent && now.Sub(session.PlaybackUpdatedAt) <= heartbeatEndedThreshold
			if playbackStatePresent {
				position = session.PlaybackPosition
				if session.Duration > 0 {
					duration = session.Duration
				}
				if duration > 0 {
					percent = (position / duration) * 100
				}
			}

			hlsStreamData := map[string]interface{}{
				"id":               session.ID,
				"type":             "hls",
				"is_live":          session.IsLive,
				"service_type":     dashboardStreamServiceType(session.IsLive, session.MediaMetadata.SourceServiceType, session.Path, session.OriginalPath),
				"debrid_provider":  dashboardDebridProvider(session.MediaMetadata.SourceServiceType, session.MediaMetadata.DebridProvider, session.Path, session.OriginalPath),
				"path":             session.Path,
				"original_path":    session.OriginalPath,
				"filename":         filename,
				"item_id":          session.MediaMetadata.ItemID,
				"profile_id":       session.ProfileID,
				"profile_name":     session.ProfileName,
				"client_ip":        session.ClientIP,
				"created_at":       session.CreatedAt,
				"last_access":      hlsActivity,
				"duration":         duration,
				"current_position": position,
				"percent_watched":  percent,
				"bytes_streamed":   session.BytesStreamed,
				"throughput_bps":   sampleThroughput(session.BytesStreamed, &session.throughputLastBytes, &session.throughputLastNanos, &session.throughputBps),
				"via_share_link":   session.ViaShareLink,
				"has_dv":           session.HasDV && !session.DVDisabled,
				"has_hdr":          session.HasHDR,
				"dv_profile":       session.DVProfile,
				"segments":         session.SegmentsCreated,
				// Media identification
				"media_type":     mediaType,
				"title":          title,
				"year":           year,
				"season_number":  seasonNumber,
				"episode_number": episodeNumber,
				"episode_name":   episodeName,
				"posterUrl":      posterURL,
				"externalIds":    externalIDs,
			}
			addDashboardDeviceInfo(hlsStreamData, session.ClientID, clientsByID)
			// Prefer fresh progress heartbeats; once they go stale (e.g. a client
			// stops scrobbling after crossing the 90% watched threshold) fall back
			// to raw transport activity so the dashboard keeps advancing via
			// interpolation instead of freezing at the last reported position.
			shareHeartbeatFresh := session.ViaShareLink && !session.ShareUpdatedAt.IsZero() && now.Sub(session.ShareUpdatedAt) <= heartbeatEndedThreshold
			heartbeatFresh := matchedProgress != nil && now.Sub(matchedProgress.UpdatedAt) <= heartbeatEndedThreshold
			if playbackStateFresh {
				if session.PlaybackPaused || session.PlaybackEnded {
					hlsStreamData["is_paused"] = true
				} else if session.PlaybackBuffering {
					hlsStreamData["is_buffering"] = true
				}
			} else if heartbeatFresh {
				if matchedProgress.IsPaused {
					hlsStreamData["is_paused"] = true
				} else if matchedProgress.IsBuffering {
					hlsStreamData["is_buffering"] = true
				}
			} else if shareHeartbeatFresh {
				if session.SharePaused {
					hlsStreamData["is_paused"] = true
				} else if session.ShareBuffering {
					hlsStreamData["is_buffering"] = true
				}
			} else {
				hlsIdleDuration := now.Sub(hlsActivity)
				if hlsIdleDuration > transportHideThreshold {
					session.mu.RUnlock()
					continue // Hidden: transport idle too long
				}
				if hlsIdleDuration > transportPauseThreshold {
					hlsStreamData["is_paused"] = true
				}
			}
			if playbackStateFresh {
				hlsStreamData["last_updated"] = session.PlaybackUpdatedAt
			} else {
				if updatedAt, ok := dashboardProgressUpdatedAt(
					matchedProgress,
					heartbeatFresh,
					session.ShareUpdatedAt,
					shareHeartbeatFresh,
				); ok {
					hlsStreamData["last_updated"] = updatedAt
				}
			}
			streams = append(streams, hlsStreamData)
			session.mu.RUnlock()
		}
		h.hlsManager.mu.RUnlock()
	}

	// Get direct streams from the global tracker. Lingering streams cover the
	// idle gaps between a native player's short range requests; they are listed
	// only while the playback heartbeat is fresh.
	tracker := GetStreamTracker()
	slotStats := tracker.PlaybackSlotStats()
	activeStreams := tracker.GetActiveStreams()
	lingering := make(map[string]bool)
	for _, stream := range tracker.GetLingeringStreams() {
		lingering[stream.ID] = true
		activeStreams = append(activeStreams, stream)
	}
	for _, stream := range activeStreams {
		// Skip streams that don't belong to this account's profiles
		if !isAdmin && !allowedProfileIDs[stream.ProfileID] {
			continue
		}

		// Pause detection: check how long since last byte transfer
		// Match playback progress for position and media identification
		var matchedProgress *models.PlaybackProgress
		if !stream.ViaShareLink {
			matchedProgress = findProgressByMediaMetadata(allProgress, stream.ProfileID, stream.ProfileName, stream.MediaMetadata, nameToUserID)
		}
		var position, percent, duration float64
		mediaType := stream.MediaMetadata.MediaType
		title := stream.MediaMetadata.Title
		if mediaType == "episode" && stream.MediaMetadata.SeriesName != "" {
			title = stream.MediaMetadata.SeriesName
		}
		episodeName := stream.MediaMetadata.EpisodeName
		seasonNumber := stream.MediaMetadata.SeasonNumber
		episodeNumber := stream.MediaMetadata.EpisodeNumber
		year := stream.MediaMetadata.Year
		posterURL := stream.MediaMetadata.PosterURL
		externalIDs := streamExternalIDs(stream.MediaMetadata.ItemID, stream.MediaMetadata.ExternalIDs)

		if matchedProgress != nil {
			position = matchedProgress.Position
			percent = matchedProgress.PercentWatched
			duration = matchedProgress.Duration
			// Media identification
			mediaType = matchedProgress.MediaType
			externalIDs = streamExternalIDs(matchedProgress.ItemID, matchedProgress.ExternalIDs)
			if matchedProgress.MediaType == "episode" {
				title = matchedProgress.SeriesName
				seasonNumber = matchedProgress.SeasonNumber
				episodeNumber = matchedProgress.EpisodeNumber
				episodeName = matchedProgress.EpisodeName
			} else {
				title = matchedProgress.MovieName
				year = matchedProgress.Year
			}
		}
		if stream.ViaShareLink && !stream.ShareUpdatedAt.IsZero() {
			position = stream.SharePosition
			percent = stream.SharePercent
			duration = stream.ShareDuration
		}

		streamIsLive := stream.IsLive || streamMetadataIsLive(stream.MediaMetadata, stream.Path)
		streamData := map[string]interface{}{
			"id":               stream.ID,
			"type":             "direct",
			"is_live":          streamIsLive,
			"service_type":     dashboardStreamServiceType(streamIsLive, stream.MediaMetadata.SourceServiceType, stream.Path),
			"debrid_provider":  dashboardDebridProvider(stream.MediaMetadata.SourceServiceType, stream.MediaMetadata.DebridProvider, stream.Path),
			"path":             stream.Path,
			"filename":         stream.Filename,
			"item_id":          stream.MediaMetadata.ItemID,
			"profile_id":       stream.ProfileID,
			"profile_name":     stream.ProfileName,
			"account_id":       stream.AccountID,
			"client_ip":        stream.ClientIP,
			"created_at":       stream.StartTime,
			"last_access":      stream.LastActivity,
			"duration":         duration,
			"current_position": position,
			"percent_watched":  percent,
			"bytes_streamed":   stream.BytesStreamed,
			"throughput_bps":   stream.ThroughputBps,
			"content_length":   stream.ContentLength,
			"user_agent":       stream.UserAgent,
			"via_share_link":   stream.ViaShareLink,
			// Media identification
			"media_type":     mediaType,
			"title":          title,
			"year":           year,
			"season_number":  seasonNumber,
			"episode_number": episodeNumber,
			"episode_name":   episodeName,
			"posterUrl":      posterURL,
			"externalIds":    externalIDs,
		}
		addDashboardDeviceInfo(streamData, stream.ClientID, clientsByID)
		// Prefer fresh progress heartbeats; once they go stale (e.g. a client
		// stops scrobbling after crossing the 90% watched threshold) fall back to
		// raw transport activity so the dashboard keeps advancing via
		// interpolation instead of freezing at the last reported position.
		shareHeartbeatFresh := stream.ViaShareLink && !stream.ShareUpdatedAt.IsZero() && now.Sub(stream.ShareUpdatedAt) <= heartbeatEndedThreshold
		heartbeatFresh := matchedProgress != nil && now.Sub(matchedProgress.UpdatedAt) <= heartbeatEndedThreshold
		if lingering[stream.ID] && !heartbeatFresh {
			continue
		}
		if heartbeatFresh {
			if matchedProgress.IsPaused {
				streamData["is_paused"] = true
			} else if matchedProgress.IsBuffering {
				streamData["is_buffering"] = true
			}
		} else if shareHeartbeatFresh {
			if stream.SharePaused {
				streamData["is_paused"] = true
			} else if stream.ShareBuffering {
				streamData["is_buffering"] = true
			}
		} else {
			idleDuration := now.Sub(stream.LastActivity)
			if idleDuration > transportHideThreshold {
				continue // Hidden: transport idle too long
			}
			if idleDuration > transportPauseThreshold {
				streamData["is_paused"] = true
			}
		}
		if updatedAt, ok := dashboardProgressUpdatedAt(
			matchedProgress,
			heartbeatFresh,
			stream.ShareUpdatedAt,
			shareHeartbeatFresh,
		); ok {
			streamData["last_updated"] = updatedAt
		}
		streams = append(streams, streamData)
	}

	// Direct-link playbacks: the client streams from the provider, so the row is
	// driven entirely by its heartbeats. Ones already represented by a tracked
	// transport stream or an HLS session are excluded upstream.
	for _, playback := range dashboardDirectLinkPlaybacks(h.hlsManager) {
		if !isAdmin && !allowedProfileIDs[playback.ProfileID] {
			continue
		}
		streams = append(streams, directLinkDashboardRow(playback, userIDToName[playback.ProfileID], clientsByID))
	}

	// A single native player (KSPlayer/ExoPlayer) opens many concurrent/short-lived
	// byte-range connections for one file, each registered as its own tracked stream.
	// Collapse those into one dashboard row per playback so a single playback doesn't
	// appear as several duplicate cards. Keyed identically to the stream-limit slot
	// logic (profile + media), so two distinct profiles watching the same title stay
	// as separate rows.
	streams = mergeDashboardStreamRows(streams)
	applyPlaybackSlotStats(streams, slotStats)

	liveUsage, liveUsageByUser, liveUsageBuckets := h.buildDashboardLiveUsage(isAdmin, scopedUsers, allowedProfileIDs)

	// Build VOD stream usage by account
	vodUsageByAccount := h.buildVODStreamUsage(isAdmin, scopedUsers, allowedProfileIDs)

	// Global VOD stream limit
	var globalVODLimit int
	if h.configManager != nil {
		if cfg, err := h.configManager.Load(); err == nil {
			globalVODLimit = cfg.Playback.MaxConcurrentStreams
		}
	}
	// The slot count the global limit check uses, not the dashboard's merged rows.
	globalVODCurrent := GetStreamTracker().CountPlaybackSlots()

	return json.Marshal(map[string]interface{}{
		"streams":           streams,
		"server_time":       now.UTC(),
		"liveUsage":         liveUsage,
		"liveUsageByUser":   liveUsageByUser,
		"liveUsageBuckets":  liveUsageBuckets,
		"vodUsageByAccount": vodUsageByAccount,
		"globalVODLimit":    globalVODLimit,
		"globalVODCurrent":  globalVODCurrent,
	})
}
