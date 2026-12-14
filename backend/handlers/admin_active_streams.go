package handlers

import (
	"path/filepath"
	"strings"
	"time"

	"novastream/models"
)

// ActiveStreams returns the same consolidated stream data exposed by the
// authenticated admin dashboard endpoint. Other views should use this method
// instead of rebuilding stream state from the HLS manager independently.
func (h *AdminHandler) ActiveStreams() StreamsResponse {
	// Build user ID -> name map for profile lookup
	userNames := make(map[string]string)
	if h.userService != nil {
		for _, user := range h.userService.ListAll() {
			userNames[user.ID] = user.Name
		}
	}

	// Get all playback progress for matching
	var allProgress map[string][]models.PlaybackProgress
	if h.progressService != nil {
		allProgress = h.progressService.ListAllPlaybackProgress()
	}

	// VOD heartbeat expiry is driven by player progress updates.
	// Paused state comes from the heartbeat payload itself; missed heartbeats
	// indicate the stream has stopped/ended.
	const heartbeatEndedThreshold = 25 * time.Second

	// Transport activity remains as a fallback for streams without a canonical
	// playback heartbeat, such as streams missing stable media metadata.
	const transportPauseThreshold = 30 * time.Second
	const transportHideThreshold = 60 * time.Second
	now := time.Now()

	// Collect all raw streams first
	type rawStream struct {
		info      StreamInfo
		streamID  string
		lingering bool
	}
	var rawStreams []rawStream

	// Get HLS sessions
	hlsCount := 0
	if h.hlsManager != nil {
		h.hlsManager.mu.RLock()
		for _, session := range h.hlsManager.sessions {
			session.mu.RLock()

			// Extract filename from path
			filename := filepath.Base(session.Path)
			if filename == "" || filename == "." {
				filename = filepath.Base(session.OriginalPath)
			}

			// Look up profile name if not set
			profileName := session.ProfileName
			if profileName == "" && session.ProfileID != "" {
				if name, ok := userNames[session.ProfileID]; ok {
					profileName = name
				}
			}

			// For pause detection, use LastSegmentRequest (updated by keepalives every 10s)
			// Falls back to LastAccess if no segment requests yet
			lastActivity := session.LastSegmentRequest
			if lastActivity.IsZero() {
				lastActivity = session.LastAccess
			}

			info := StreamInfo{
				ID:              session.ID,
				Type:            "hls",
				Path:            session.Path,
				OriginalPath:    session.OriginalPath,
				Filename:        filename,
				ClientIP:        session.ClientIP,
				ProfileID:       session.ProfileID,
				ProfileName:     profileName,
				CreatedAt:       session.CreatedAt,
				LastAccess:      lastActivity,
				Duration:        session.Duration,
				BytesStreamed:   session.BytesStreamed,
				HasDV:           session.HasDV && !session.DVDisabled,
				HasHDR:          session.HasHDR,
				DVProfile:       session.DVProfile,
				Segments:        session.SegmentsCreated,
				StartOffset:     session.StartOffset,
				ItemID:          session.MediaMetadata.ItemID,
				MediaType:       session.MediaMetadata.MediaType,
				Title:           session.MediaMetadata.Title,
				Year:            session.MediaMetadata.Year,
				SeasonNumber:    session.MediaMetadata.SeasonNumber,
				EpisodeNumber:   session.MediaMetadata.EpisodeNumber,
				EpisodeName:     session.MediaMetadata.EpisodeName,
				PosterURL:       session.MediaMetadata.PosterURL,
				ExternalIDs:     session.MediaMetadata.ExternalIDs,
				LiveSourceURL:   session.MediaMetadata.LiveSourceURL,
				LiveSourceID:    session.MediaMetadata.LiveSourceID,
				LiveChannelLogo: session.MediaMetadata.LiveChannelLogo,
				ViaShareLink:    session.ViaShareLink,
			}

			session.mu.RUnlock()
			rawStreams = append(rawStreams, rawStream{info: info, streamID: session.ID})
			hlsCount++
		}
		h.hlsManager.mu.RUnlock()
	}

	// Get direct streams from the global tracker
	directCount := 0
	// Lingering streams cover the idle gaps between a native player's short
	// range requests; they are kept only while the playback heartbeat is fresh
	// (checked below), matching the admin dashboard.
	tracker := GetStreamTracker()
	trackedStreams := tracker.GetActiveStreams()
	lingeringIDs := make(map[string]bool)
	for _, stream := range tracker.GetLingeringStreams() {
		lingeringIDs[stream.ID] = true
		trackedStreams = append(trackedStreams, stream)
	}
	for _, stream := range trackedStreams {
		// Look up profile name if not set
		profileName := stream.ProfileName
		if profileName == "" && stream.ProfileID != "" {
			if name, ok := userNames[stream.ProfileID]; ok {
				profileName = name
			}
		}

		info := StreamInfo{
			ID:              stream.ID,
			Type:            "direct",
			Path:            stream.Path,
			Filename:        stream.Filename,
			ClientIP:        stream.ClientIP,
			ProfileID:       stream.ProfileID,
			ProfileName:     profileName,
			CreatedAt:       stream.StartTime,
			LastAccess:      stream.LastActivity,
			BytesStreamed:   stream.BytesStreamed,
			ContentLength:   stream.ContentLength,
			UserAgent:       stream.UserAgent,
			ItemID:          stream.MediaMetadata.ItemID,
			MediaType:       stream.MediaMetadata.MediaType,
			Title:           stream.MediaMetadata.Title,
			Year:            stream.MediaMetadata.Year,
			SeasonNumber:    stream.MediaMetadata.SeasonNumber,
			EpisodeNumber:   stream.MediaMetadata.EpisodeNumber,
			EpisodeName:     stream.MediaMetadata.EpisodeName,
			PosterURL:       stream.MediaMetadata.PosterURL,
			ExternalIDs:     stream.MediaMetadata.ExternalIDs,
			LiveSourceURL:   stream.MediaMetadata.LiveSourceURL,
			LiveSourceID:    stream.MediaMetadata.LiveSourceID,
			LiveChannelLogo: stream.MediaMetadata.LiveChannelLogo,
			ViaShareLink:    stream.ViaShareLink,
		}
		rawStreams = append(rawStreams, rawStream{info: info, streamID: stream.ID, lingering: lingeringIDs[stream.ID]})
		directCount++
	}

	// Direct-link playbacks stream from the provider, so they are known only
	// from heartbeats. The tracker already drops any that a transport stream
	// represents, and HLS-backed ones are dropped here.
	for _, playback := range dashboardDirectLinkPlaybacks(h.hlsManager) {
		profileName := userNames[playback.ProfileID]
		meta := playback.MediaMetadata
		info := StreamInfo{
			ID:              playback.ID,
			Type:            directLinkStreamType,
			Path:            playback.Path,
			Filename:        playback.Filename,
			ClientIP:        playback.ClientIP,
			ProfileID:       playback.ProfileID,
			ProfileName:     profileName,
			CreatedAt:       playback.StartTime,
			LastAccess:      playback.LastHeartbeat,
			Duration:        playback.Duration,
			CurrentPosition: playback.Position,
			ItemID:          meta.ItemID,
			MediaType:       meta.MediaType,
			Title:           meta.Title,
			Year:            meta.Year,
			SeasonNumber:    meta.SeasonNumber,
			EpisodeNumber:   meta.EpisodeNumber,
			EpisodeName:     meta.EpisodeName,
			PosterURL:       meta.PosterURL,
			ExternalIDs:     meta.ExternalIDs,
		}
		rawStreams = append(rawStreams, rawStream{info: info, streamID: playback.ID})
		directCount++
	}

	// Build reverse lookup: user name -> user ID for progress matching
	nameToUserID := make(map[string]string)
	for userID, name := range userNames {
		nameToUserID[strings.ToLower(name)] = userID
	}

	// Match streams to playback progress and consolidate by user+media
	// Key: profileID + cleaned filename base
	consolidated := make(map[string]*StreamInfo)

	for _, rs := range rawStreams {
		// Skip "default" user streams - but only if profileName is also empty/default
		// A stream with profileID="default" but valid profileName should still be shown
		// (e.g., a user profile might legitimately have ID "default")
		isDefaultProfile := strings.ToLower(rs.info.ProfileID) == "default" || rs.info.ProfileID == ""
		hasValidProfileName := rs.info.ProfileName != "" && strings.ToLower(rs.info.ProfileName) != "default"
		if isDefaultProfile && !hasValidProfileName {
			continue
		}
		info := rs.info
		matchedProgress := findProgressByMediaMetadata(allProgress, info.ProfileID, info.ProfileName, StreamMediaMetadata{
			MediaType:     info.MediaType,
			ItemID:        info.ItemID,
			SeasonNumber:  info.SeasonNumber,
			EpisodeNumber: info.EpisodeNumber,
			Title:         info.Title,
			EpisodeName:   info.EpisodeName,
			ExternalIDs:   info.ExternalIDs,
		}, nameToUserID)
		if rs.lingering && (matchedProgress == nil || matchedProgress.UpdatedAt.IsZero() ||
			now.Sub(matchedProgress.UpdatedAt) > heartbeatEndedThreshold) {
			continue
		}

		// Apply matched progress including media identification
		if matchedProgress != nil {
			info.CurrentPosition = matchedProgress.Position
			info.PercentWatched = matchedProgress.PercentWatched
			if matchedProgress.Duration > 0 {
				info.Duration = matchedProgress.Duration
			}
			// Media identification from progress
			info.MediaType = matchedProgress.MediaType
			info.ExternalIDs = matchedProgress.ExternalIDs
			if matchedProgress.MediaType == "episode" {
				info.Title = matchedProgress.SeriesName
				info.SeasonNumber = matchedProgress.SeasonNumber
				info.EpisodeNumber = matchedProgress.EpisodeNumber
				info.EpisodeName = matchedProgress.EpisodeName
			} else {
				info.Title = matchedProgress.MovieName
				info.Year = matchedProgress.Year
			}
		}

		// Consolidation key: group by media item only (not by profile)
		// This groups multiple profiles watching the same item together
		consolidationKey := cleanFilenameForConsolidation(info.Filename)

		if existing, ok := consolidated[consolidationKey]; ok {
			// Merge with existing - keep most recent, sum bytes
			existing.BytesStreamed += info.BytesStreamed
			if info.LastAccess.After(existing.LastAccess) {
				existing.LastAccess = info.LastAccess
			}
			if info.CreatedAt.Before(existing.CreatedAt) {
				existing.CreatedAt = info.CreatedAt
			}
			// Keep DV/HDR flags if either has them
			existing.HasDV = existing.HasDV || info.HasDV
			existing.HasHDR = existing.HasHDR || info.HasHDR
			// A consolidated entry is share-sourced if any contributing stream is.
			existing.ViaShareLink = existing.ViaShareLink || info.ViaShareLink
			// Keep duration if we have it
			if info.Duration > 0 && existing.Duration == 0 {
				existing.Duration = info.Duration
			}
			if info.CurrentPosition > 0 || info.PercentWatched > 0 {
				existing.CurrentPosition = info.CurrentPosition
				existing.PercentWatched = info.PercentWatched
				if info.Duration > 0 {
					existing.Duration = info.Duration
				}
				if info.ItemID != "" {
					existing.ItemID = info.ItemID
				}
			}
			// Add this profile to the list if not already present
			profileID := info.ProfileID
			profileName := info.ProfileName
			if profileName == "" {
				profileName = profileID
			}
			if profileName != "" {
				// Check if profile already added
				found := false
				for _, name := range existing.ProfileNames {
					if name == profileName {
						found = true
						break
					}
				}
				if !found {
					existing.ProfileNames = append(existing.ProfileNames, profileName)
					if profileID != "" {
						existing.ProfileIDs = append(existing.ProfileIDs, profileID)
					}
				}
			}
			// Keep media info from whichever has it
			if existing.MediaType == "" && info.MediaType != "" {
				existing.MediaType = info.MediaType
				existing.Title = info.Title
				existing.Year = info.Year
				existing.SeasonNumber = info.SeasonNumber
				existing.EpisodeNumber = info.EpisodeNumber
				existing.EpisodeName = info.EpisodeName
				existing.PosterURL = info.PosterURL
				existing.ExternalIDs = info.ExternalIDs
			}
			if existing.PosterURL == "" && info.PosterURL != "" {
				existing.PosterURL = info.PosterURL
			}
		} else {
			// New entry - initialize with this profile
			infoCopy := info
			profileName := info.ProfileName
			if profileName == "" {
				profileName = info.ProfileID
			}
			if profileName != "" {
				infoCopy.ProfileNames = []string{profileName}
				if info.ProfileID != "" {
					infoCopy.ProfileIDs = []string{info.ProfileID}
				}
			}
			consolidated[consolidationKey] = &infoCopy
		}
	}

	// Build final response
	response := StreamsResponse{
		Streams: make([]StreamInfo, 0, len(consolidated)),
		HLS:     hlsCount,
		Direct:  directCount,
	}

	for _, info := range consolidated {
		// Skip streams with 0 bytes transferred (not actually playing). Direct
		// links never move bytes through the backend; a fresh heartbeat is
		// their evidence of playback.
		if info.BytesStreamed == 0 && info.Type != directLinkStreamType {
			continue
		}

		matchedProgress := findProgressByMediaMetadata(allProgress, info.ProfileID, info.ProfileName, StreamMediaMetadata{
			MediaType:     info.MediaType,
			ItemID:        info.ItemID,
			SeasonNumber:  info.SeasonNumber,
			EpisodeNumber: info.EpisodeNumber,
			Title:         info.Title,
			EpisodeName:   info.EpisodeName,
			ExternalIDs:   info.ExternalIDs,
		}, nameToUserID)
		// Prefer fresh progress heartbeats; once they go stale (e.g. a client
		// stops scrobbling after crossing the 90% watched threshold) fall back to
		// raw transport activity so a still-streaming entry isn't dropped or
		// frozen at the last reported position.
		heartbeatFresh := matchedProgress != nil && !matchedProgress.UpdatedAt.IsZero() &&
			now.Sub(matchedProgress.UpdatedAt) <= heartbeatEndedThreshold
		if heartbeatFresh {
			if matchedProgress.IsPaused {
				info.IsPaused = true
				info.PausedSince = matchedProgress.UpdatedAt
			}
		} else {
			// Pause detection: mark as paused if no recent transport activity
			idleDuration := now.Sub(info.LastAccess)
			if idleDuration > transportPauseThreshold {
				// Hide streams that have been idle too long
				if idleDuration > transportHideThreshold {
					continue
				}
				info.IsPaused = true
				info.PausedSince = info.LastAccess
			}
		}

		response.Streams = append(response.Streams, *info)
	}
	response.Count = len(response.Streams)

	return response
}

// IsPlaybackActive exposes the dashboard's canonical active-stream decision to
// the realtime scrobble cleanup worker.
func (h *AdminHandler) IsPlaybackActive(userID string, update models.PlaybackProgressUpdate) bool {
	for _, stream := range h.ActiveStreams().Streams {
		profileMatch := stream.ProfileID == userID
		for _, profileID := range stream.ProfileIDs {
			if profileID == userID {
				profileMatch = true
				break
			}
		}
		mediaTypeMatch := strings.EqualFold(stream.MediaType, update.MediaType) ||
			(strings.EqualFold(update.MediaType, "episode") && strings.EqualFold(stream.MediaType, "series"))
		if !profileMatch || !mediaTypeMatch {
			continue
		}
		if stream.ItemID != "" && strings.EqualFold(stream.ItemID, update.ItemID) {
			return true
		}
		if update.MediaType == "episode" && stream.SeasonNumber == update.SeasonNumber &&
			stream.EpisodeNumber == update.EpisodeNumber && realtimeStreamIDsOverlap(stream.ExternalIDs, update.ExternalIDs) {
			return true
		}
		if update.MediaType == "movie" && realtimeStreamIDsOverlap(stream.ExternalIDs, update.ExternalIDs) {
			return true
		}
	}
	return false
}

func realtimeStreamIDsOverlap(streamIDs, updateIDs map[string]string) bool {
	for _, key := range []string{"tmdb", "tvdb", "imdb", "episodeTmdb", "episodeTvdb"} {
		left, right := strings.TrimSpace(streamIDs[key]), strings.TrimSpace(updateIDs[key])
		if left != "" && right != "" && strings.EqualFold(left, right) {
			return true
		}
	}
	return false
}
