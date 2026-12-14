package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/playback"

	"github.com/gorilla/mux"
)

// ProgressService provides access to playback progress data for admin dashboard
type ProgressService interface {
	ListAllPlaybackProgress() map[string][]models.PlaybackProgress
}

// UserService provides access to user profile data
type UserService interface {
	ListAll() []models.User
}

// PrequeueStoreProvider provides access to prequeue entries for admin viewer
type PrequeueStoreProvider interface {
	ListAll() []*playback.PrequeueEntry
	Delete(id string)
	DeleteAll()
}

// AdminHandler provides administrative endpoints for monitoring the server
type AdminHandler struct {
	hlsManager      *HLSManager
	progressService ProgressService
	userService     UserService
	prequeueStore   PrequeueStoreProvider
}

// NewAdminHandler creates a new admin handler
func NewAdminHandler(hlsManager *HLSManager) *AdminHandler {
	return &AdminHandler{
		hlsManager: hlsManager,
	}
}

// SetProgressService sets the playback progress service for continue watching data
func (h *AdminHandler) SetProgressService(svc ProgressService) {
	h.progressService = svc
}

// SetUserService sets the user service for profile name lookup
func (h *AdminHandler) SetUserService(svc UserService) {
	h.userService = svc
}

// SetPrequeueStore sets the prequeue store for the admin prequeue viewer
func (h *AdminHandler) SetPrequeueStore(store PrequeueStoreProvider) {
	h.prequeueStore = store
}

// GetPrequeueEntries returns all active prequeue entries as JSON for the admin viewer
func (h *AdminHandler) GetPrequeueEntries(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if h.prequeueStore == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"entries": []interface{}{},
			"count":   0,
		})
		return
	}

	entries := h.prequeueStore.ListAll()

	// Build user name map for display
	userNames := make(map[string]string)
	if h.userService != nil {
		for _, user := range h.userService.ListAll() {
			userNames[user.ID] = user.Name
		}
	}

	type prequeueInfo struct {
		ID            string                   `json:"id"`
		TitleName     string                   `json:"titleName"`
		Year          int                      `json:"year,omitempty"`
		UserID        string                   `json:"userId"`
		ProfileName   string                   `json:"profileName,omitempty"`
		MediaType     string                   `json:"mediaType"`
		TargetEpisode *models.EpisodeReference `json:"targetEpisode,omitempty"`
		Reason        string                   `json:"reason"`
		Persistent    bool                     `json:"persistent"`
		Status        playback.PrequeueStatus  `json:"status"`
		StreamPath    string                   `json:"streamPath,omitempty"`
		Error         string                   `json:"error,omitempty"`
		CreatedAt     time.Time                `json:"createdAt"`
		ExpiresAt     time.Time                `json:"expiresAt"`
	}

	result := make([]prequeueInfo, 0, len(entries))
	for _, e := range entries {
		info := prequeueInfo{
			ID:            e.ID,
			TitleName:     e.TitleName,
			Year:          e.Year,
			UserID:        e.UserID,
			ProfileName:   userNames[e.UserID],
			MediaType:     e.MediaType,
			TargetEpisode: e.TargetEpisode,
			Reason:        e.Reason,
			Persistent:    e.Persistent,
			Status:        e.Status,
			StreamPath:    e.StreamPath,
			Error:         e.Error,
			CreatedAt:     e.CreatedAt,
			ExpiresAt:     e.ExpiresAt,
		}
		result = append(result, info)
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"entries": result,
		"count":   len(result),
	})
}

// ClearPrequeueEntry removes a single prequeue entry
func (h *AdminHandler) ClearPrequeueEntry(w http.ResponseWriter, r *http.Request) {
	if h.prequeueStore == nil {
		http.Error(w, "prequeue store not available", http.StatusInternalServerError)
		return
	}

	vars := mux.Vars(r)
	prequeueID := vars["prequeueID"]
	if prequeueID == "" {
		http.Error(w, "missing prequeue ID", http.StatusBadRequest)
		return
	}

	h.prequeueStore.Delete(prequeueID)
	w.WriteHeader(http.StatusNoContent)
}

// ClearAllPrequeueEntries removes all prequeue entries
func (h *AdminHandler) ClearAllPrequeueEntries(w http.ResponseWriter, r *http.Request) {
	if h.prequeueStore == nil {
		http.Error(w, "prequeue store not available", http.StatusInternalServerError)
		return
	}

	h.prequeueStore.DeleteAll()
	w.WriteHeader(http.StatusNoContent)
}

// StreamInfo represents information about an active stream
type StreamInfo struct {
	ID            string    `json:"id"`
	Type          string    `json:"type"` // "hls", "direct", "direct_link", or "debrid"
	Path          string    `json:"path"`
	OriginalPath  string    `json:"original_path,omitempty"`
	Filename      string    `json:"filename"`
	ClientIP      string    `json:"client_ip,omitempty"`
	ProfileID     string    `json:"profile_id,omitempty"`
	ProfileName   string    `json:"profile_name,omitempty"`
	ProfileIDs    []string  `json:"profile_ids,omitempty"`   // Multiple profiles watching same item
	ProfileNames  []string  `json:"profile_names,omitempty"` // Multiple profile names watching same item
	CreatedAt     time.Time `json:"created_at"`
	LastAccess    time.Time `json:"last_access"`
	Duration      float64   `json:"duration,omitempty"`
	BytesStreamed int64     `json:"bytes_streamed"`
	ContentLength int64     `json:"content_length,omitempty"`
	HasDV         bool      `json:"has_dv"`
	HasHDR        bool      `json:"has_hdr"`
	DVProfile     string    `json:"dv_profile,omitempty"`
	Segments      int       `json:"segments,omitempty"`
	UserAgent     string    `json:"user_agent,omitempty"`
	// Progress tracking
	StartOffset     float64 `json:"start_offset,omitempty"`     // Where playback started (seconds)
	CurrentPosition float64 `json:"current_position,omitempty"` // Estimated current playback position (seconds)
	PercentWatched  float64 `json:"percent_watched,omitempty"`  // Progress percentage (0-100)
	// Media identification (from matched playback progress)
	ItemID          string            `json:"item_id,omitempty"`
	MediaType       string            `json:"media_type,omitempty"`     // "movie" or "episode"
	Title           string            `json:"title,omitempty"`          // Movie name or series name
	Year            int               `json:"year,omitempty"`           // Release year (for movies)
	SeasonNumber    int               `json:"season_number,omitempty"`  // Season number (for episodes)
	EpisodeNumber   int               `json:"episode_number,omitempty"` // Episode number (for episodes)
	EpisodeName     string            `json:"episode_name,omitempty"`   // Episode title (for episodes)
	PosterURL       string            `json:"posterUrl,omitempty"`      // Poster already known by the player/search result
	ExternalIDs     map[string]string `json:"externalIds,omitempty"`    // tmdbId, tvdbId, imdbId
	LiveSourceURL   string            `json:"-"`
	LiveSourceID    string            `json:"-"`
	LiveChannelLogo string            `json:"-"`
	// Pause detection
	IsPaused    bool      `json:"is_paused,omitempty"`    // True if no recent activity (likely paused)
	PausedSince time.Time `json:"paused_since,omitempty"` // When the stream was detected as paused
	// ViaShareLink is true when the stream was opened through a one-time share link.
	ViaShareLink bool `json:"via_share_link,omitempty"`
}

// StreamsResponse is the response for the streams endpoint
type StreamsResponse struct {
	Streams []StreamInfo `json:"streams"`
	Count   int          `json:"count"`
	HLS     int          `json:"hls_count"`
	Direct  int          `json:"direct_count"`
}

func findProgressByMediaMetadata(allProgress map[string][]models.PlaybackProgress, profileID, profileName string, meta StreamMediaMetadata, nameToUserID map[string]string) *models.PlaybackProgress {
	userIDsToTry := make([]string, 0, 3)
	addUserID := func(userID string) {
		userID = strings.TrimSpace(userID)
		if userID == "" {
			return
		}
		for _, existing := range userIDsToTry {
			if existing == userID {
				return
			}
		}
		userIDsToTry = append(userIDsToTry, userID)
	}
	if profileID != "" {
		addUserID(profileID)
	}
	if profileName != "" {
		if mappedID, ok := nameToUserID[strings.ToLower(profileName)]; ok && mappedID != profileID {
			addUserID(mappedID)
		}
	}
	// Web playback historically writes progress under the default profile even
	// when the stream session carries the account profile UUID.
	addUserID("default")

	if meta.ItemID == "" {
		return nil
	}

	target := streamMediaIdentity(meta)
	if target.MediaType == "" || target.ID == "" {
		return nil
	}
	targetKeys := make(map[string]struct{}, len(target.CandidateKeys)+1)
	targetKeys[target.Key] = struct{}{}
	for _, key := range target.CandidateKeys {
		targetKeys[key] = struct{}{}
	}

	for _, userID := range userIDsToTry {
		progressList, ok := allProgress[userID]
		if !ok {
			continue
		}
		for i := range progressList {
			progress := &progressList[i]
			if playbackProgressMatchesStreamIdentity(*progress, target, targetKeys) {
				return progress
			}
		}
	}

	return nil
}

func streamMediaIdentity(meta StreamMediaMetadata) mediaidentity.Identity {
	externalIDs := streamExternalIDs(meta.ItemID, meta.ExternalIDs)
	mediaType := meta.MediaType
	if mediaType == "" && meta.SeasonNumber > 0 && meta.EpisodeNumber > 0 {
		mediaType = "episode"
	}
	return mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     mediaType,
		ID:            meta.ItemID,
		SeriesID:      meta.SeriesID,
		SeasonNumber:  meta.SeasonNumber,
		EpisodeNumber: meta.EpisodeNumber,
		ExternalIDs:   externalIDs,
	})
}

func playbackProgressMatchesStreamIdentity(progress models.PlaybackProgress, target mediaidentity.Identity, targetKeys map[string]struct{}) bool {
	identity := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:     progress.MediaType,
		ID:            progress.ItemID,
		SeriesID:      progress.SeriesID,
		SeasonNumber:  progress.SeasonNumber,
		EpisodeNumber: progress.EpisodeNumber,
		ExternalIDs:   streamExternalIDs(progress.ItemID, progress.ExternalIDs),
	})
	if identity.MediaType != target.MediaType {
		return false
	}
	if _, ok := targetKeys[identity.Key]; ok {
		return true
	}
	for _, key := range identity.CandidateKeys {
		if _, ok := targetKeys[key]; ok {
			return true
		}
	}
	return mediaidentity.Equivalent(identity, target)
}

// GetActiveStreams returns all active streams (both HLS and direct)
func (h *AdminHandler) GetActiveStreams(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(h.ActiveStreams())
}
