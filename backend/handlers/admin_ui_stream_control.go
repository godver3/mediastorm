package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/config"

	"github.com/gorilla/mux"
	"novastream/models"
	"novastream/services/debrid"
)

func dashboardEpisodeImageURL(details models.SeriesDetails, seasonNumber, episodeNumber int) string {
	for _, season := range details.Seasons {
		if season.Number != seasonNumber {
			continue
		}
		for _, episode := range season.Episodes {
			if episode.EpisodeNumber == episodeNumber && episode.Image != nil && strings.TrimSpace(episode.Image.URL) != "" {
				return episode.Image.URL
			}
		}
	}
	return ""
}

func dashboardLandscapeTitleArtwork(title models.Title) string {
	if title.TextBackdrop != nil && strings.TrimSpace(title.TextBackdrop.URL) != "" {
		return title.TextBackdrop.URL
	}
	if title.Backdrop != nil && strings.TrimSpace(title.Backdrop.URL) != "" {
		return title.Backdrop.URL
	}
	for _, image := range title.Backdrops {
		if strings.TrimSpace(image.URL) != "" {
			return image.URL
		}
	}
	if title.TextPoster != nil && strings.TrimSpace(title.TextPoster.URL) != "" {
		return title.TextPoster.URL
	}
	if title.Poster != nil && strings.TrimSpace(title.Poster.URL) != "" {
		return title.Poster.URL
	}
	return ""
}

// hlsTerminateGrace is how long a terminated HLS session survives so a
// heartbeat (every 10 s) can stop its player before the session is removed.
const hlsTerminateGrace = 15 * time.Second

// TerminateStream stops an active stream from the admin/account dashboard.
func (h *AdminUIHandler) TerminateStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	vars := mux.Vars(r)
	streamID := strings.TrimSpace(vars["streamID"])
	if streamID == "" {
		http.Error(w, `{"error":"missing stream ID"}`, http.StatusBadRequest)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if h.hlsManager != nil {
		session, exists := h.hlsManager.GetSession(streamID)
		if exists {
			session.mu.RLock()
			profileID := session.ProfileID
			profileName := session.ProfileName
			mediaType := session.MediaMetadata.MediaType
			itemID := session.MediaMetadata.ItemID
			meta := session.MediaMetadata
			session.mu.RUnlock()

			if !isAdmin && !h.profileBelongsToAccount(profileID, accountID) {
				http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
				return
			}

			// Players that don't heartbeat (live TV) or ignore the stop never
			// leave on their own, so the session is torn down after a grace that
			// lets a heartbeat stop a well-behaved player cleanly first. Live
			// players don't heartbeat, so a live session goes straight away and its
			// channel is blocked: the player's automatic retune is refused.
			grace := time.Duration(0)
			if GetStreamTracker().MarkStopLivePlayback(profileID, profileName, meta) {
				log.Printf("[admin-ui] blocked live channel of HLS stream %s", streamID)
			} else if GetStreamTracker().MarkStopPlaybackForProfileMedia(profileID, profileName, mediaType, itemID) {
				log.Printf("[admin-ui] marked HLS stream %s to stop on heartbeat", streamID)
				grace = hlsTerminateGrace
			}
			manager := h.hlsManager
			time.AfterFunc(grace, func() {
				if _, still := manager.GetSession(streamID); still {
					log.Printf("[admin-ui] tearing down terminated HLS stream %s", streamID)
					manager.CleanupSession(streamID)
				}
			})

			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"terminated": true,
				"id":         streamID,
				"type":       "hls",
			})
			return
		}
	}

	tracker := GetStreamTracker()
	if playback, ok := tracker.GetDirectLinkPlayback(streamID); ok {
		if !isAdmin && playback.AccountID != accountID && !h.profileBelongsToAccount(playback.ProfileID, accountID) {
			http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
			return
		}
		// The backend has no transport to cut; the client is told to stop on
		// its next heartbeat.
		if !tracker.MarkStopPlaybackForProfileMedia(playback.ProfileID, "", playback.MediaMetadata.MediaType, playback.MediaMetadata.ItemID) {
			http.Error(w, `{"error":"stream cannot be controlled"}`, http.StatusBadRequest)
			return
		}
		log.Printf("[admin-ui] marked direct-link playback %s to stop on heartbeat", streamID)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"terminated": true,
			"id":         streamID,
			"type":       directLinkStreamType,
		})
		return
	}

	stream, exists := tracker.GetStream(streamID)
	lingering := false
	if !exists {
		// Native players read in short range requests; between two of them
		// the dashboard lists the request that just ended.
		stream, exists = tracker.GetEndedStream(streamID)
		lingering = exists
	}
	if !exists {
		http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
		return
	}

	if !isAdmin && stream.AccountID != accountID && !h.profileBelongsToAccount(stream.ProfileID, accountID) {
		http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
		return
	}

	// Stop the playback, not only this request: a player that only loses
	// its connection opens the next range request.
	marked := tracker.MarkStopPlayback(streamID)
	if !lingering && tracker.TerminateStream(streamID) {
		log.Printf("[admin-ui] terminated direct stream transport %s", streamID)

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"terminated": true,
			"id":         streamID,
			"type":       "direct",
		})
		return
	}

	if !marked {
		http.Error(w, `{"error":"stream cannot be controlled"}`, http.StatusBadRequest)
		return
	}
	log.Printf("[admin-ui] marked direct stream %s to stop on heartbeat", streamID)

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"terminated": true,
		"id":         streamID,
		"type":       "direct",
	})
}

// GetStreamsSSE streams active streams data via Server-Sent Events every 5 seconds.
func (h *AdminUIHandler) GetStreamsSSE(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"Streaming not supported"}`, http.StatusInternalServerError)
		return
	}

	// Send initial snapshot immediately
	data, err := h.buildStreamsPayload(isAdmin, accountID)
	if err == nil {
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			data, err := h.buildStreamsPayload(isAdmin, accountID)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// ProxyHealth proxies health check requests to avoid CORS issues
func (h *AdminUIHandler) ProxyHealth(w http.ResponseWriter, r *http.Request) {
	// Since we're now running in the same process, we can just return OK
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      200,
		"ok":          true,
		"duration_ms": 0,
	})
}

func (h *AdminUIHandler) getStatus(settings config.Settings) AdminStatus {
	status := AdminStatus{
		BackendReachable: true, // We're in the same process
		Timestamp:        time.Now(),
		StartedAt:        processStartTime.UTC(),
		UptimeSeconds:    time.Since(processStartTime).Seconds(),
	}

	// Calculate usenet total connections
	for _, p := range settings.Usenet {
		if p.Enabled {
			status.UsenetTotal += p.Connections
		}
	}

	// Check debrid providers
	enabledDebrid := 0
	for _, p := range settings.Streaming.DebridProviders {
		if p.Enabled {
			enabledDebrid++
		}
	}
	if enabledDebrid > 0 {
		status.DebridStatus = fmt.Sprintf("%d provider(s) configured", enabledDebrid)
	} else {
		status.DebridStatus = "No providers enabled"
	}

	return status
}

// GetDebridStatus returns account/subscription info for all configured debrid providers
func (h *AdminUIHandler) GetDebridStatus(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings",
		})
		return
	}

	type ProviderStatus struct {
		Name          string `json:"name"`
		Provider      string `json:"provider"`
		Enabled       bool   `json:"enabled"`
		HasAPIKey     bool   `json:"has_api_key"`
		Username      string `json:"username,omitempty"`
		Email         string `json:"email,omitempty"`
		PremiumActive bool   `json:"premium_active"`
		ExpiresAt     string `json:"expires_at,omitempty"`
		DaysRemaining int    `json:"days_remaining,omitempty"`
		IsLifetime    bool   `json:"is_lifetime,omitempty"`
		Error         string `json:"error,omitempty"`
	}

	providers := make([]ProviderStatus, 0, len(settings.Streaming.DebridProviders))

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	for _, p := range settings.Streaming.DebridProviders {
		status := ProviderStatus{
			Name:      p.Name,
			Provider:  p.Provider,
			Enabled:   p.Enabled,
			HasAPIKey: p.APIKey != "",
		}

		if !p.Enabled {
			providers = append(providers, status)
			continue
		}

		if p.APIKey != "" {
			// Fetch account info only for enabled providers, through the
			// provider's proxy when it has one.
			type accountInfoProvider interface {
				GetAccountInfo(ctx context.Context) (*debrid.AccountInfo, error)
			}
			client, err := debrid.NewProviderFromSettings(p)
			if err != nil {
				status.Error = err.Error()
			} else if infoClient, ok := client.(accountInfoProvider); ok {
				if info, err := infoClient.GetAccountInfo(ctx); err == nil {
					status.Username = info.Username
					status.Email = info.Email
					status.PremiumActive = info.PremiumActive
					status.IsLifetime = info.IsLifetime
					if info.ExpiresAt != nil {
						status.ExpiresAt = info.ExpiresAt.Format("2006-01-02")
						status.DaysRemaining = info.DaysRemaining
					}
				} else {
					status.Error = err.Error()
				}
			}
		}

		providers = append(providers, status)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"providers": providers,
	})
}
