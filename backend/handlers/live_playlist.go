package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"novastream/config"
	"novastream/internal/auth"
)

func (h *LiveHandler) FetchPlaylist(w http.ResponseWriter, r *http.Request) {
	settings, err := h.cfgManager.Load()
	if err != nil {
		http.Error(w, "live access unavailable", http.StatusServiceUnavailable)
		return
	}
	// A raw provider playlist lists every channel, so it is not handed out
	// while a lineup blocks any of them.
	if blocks, err := h.liveAccessRestricted(r.Context(), false); err != nil || (blocks && !auth.IsMaster(r)) {
		http.NotFound(w, r)
		return
	}
	if config.LiveAccountsManaged(settings.Live) {
		allowed := false
		for _, source := range resolvedLiveSources(h.resolveProfileLiveSource(r, settings)) {
			if source.PlaylistURL != "" && strings.TrimSpace(source.PlaylistURL) == strings.TrimSpace(r.URL.Query().Get("url")) {
				allowed = true
				break
			}
		}
		if !allowed {
			http.NotFound(w, r)
			return
		}
	}
	targetURL, err := h.parseRemoteURL(r.Context(), r.URL.Query().Get("url"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Check cache first
	cacheKey := h.getCacheKey(targetURL.String())
	cachedData, contentType, err := h.getFromCache(cacheKey)
	if err == nil && cachedData != nil {
		log.Printf("[live] serving playlist from cache for %s", targetURL.String())
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Cache", "HIT")
		_, _ = w.Write(cachedData)
		return
	}

	// Cache miss or expired, fetch from source
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, targetURL.String(), nil)
	if err != nil {
		http.Error(w, "failed to construct playlist request", http.StatusInternalServerError)
		return
	}

	resp, err := h.client.Do(req)
	if err != nil {
		http.Error(w, "failed to download playlist", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		http.Error(w, http.StatusText(resp.StatusCode), resp.StatusCode)
		return
	}

	limited := io.LimitReader(resp.Body, h.maxSize+1)
	body, err := io.ReadAll(limited)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		http.Error(w, "failed to read playlist", http.StatusBadGateway)
		return
	}

	if int64(len(body)) > h.maxSize {
		http.Error(w, "playlist exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}

	contentType = resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = playlistContentTypePlain
	}

	// Store in cache
	if err := h.saveToCache(cacheKey, body, contentType); err != nil {
		log.Printf("[live] failed to cache playlist: %v", err)
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Cache", "MISS")
	_, _ = w.Write(body)
}

// liveStoppedMessage is the refusal a player shows for a channel stopped from the dashboard.
const liveStoppedMessage = "The server admin stopped this playback."

// writeLivePlaybackStopped refuses a live tune or stream with the error envelope
// the apps show as is.
func writeLivePlaybackStopped(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": liveStoppedMessage, "code": "playback_stopped"})
}
