package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
	"novastream/services/trackselect"

	"github.com/gorilla/mux"
)

// AdoptMigration replaces a ready prequeue's stream payload after native playback
// migrates to another candidate. This keeps details-page reuse aligned with the
// stream the player actually handed over to.
func (h *PrequeueHandler) AdoptMigration(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	prequeueID := strings.TrimSpace(vars["prequeueID"])
	if prequeueID == "" {
		http.Error(w, "prequeueID is required", http.StatusBadRequest)
		return
	}
	current, exists := h.store.Get(prequeueID)
	if !exists || !h.authorizeEntry(w, r, current) {
		return
	}

	var req adoptMigrationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.StreamPath = strings.TrimSpace(req.StreamPath)
	if req.StreamPath == "" {
		http.Error(w, "streamPath is required", http.StatusBadRequest)
		return
	}
	if isM2TSStreamPath(req.StreamPath) {
		http.Error(w, "unsupported .m2ts migration source", http.StatusUnprocessableEntity)
		return
	}
	if isExternalStreamPath(req.StreamPath) {
		checkCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		err := h.ValidateExternalURL(checkCtx, req.StreamPath)
		cancel()
		if err != nil {
			http.Error(w, "streamPath is not an allowed external URL", http.StatusBadRequest)
			return
		}
	}
	h.store.CancelWork(prequeueID)

	updated := h.store.Update(prequeueID, func(e *playback.PrequeueEntry) {
		e.Status = playback.PrequeueStatusReady
		e.StreamPath = req.StreamPath
		e.LibraryItem, e.LibraryCopy = "", false // no longer the library's copy
		e.HLSSessionID = ""
		e.HLSPlaylistURL = ""
		e.HasDolbyVision = false
		e.HasHDR10 = false
		e.DolbyVisionProfile = ""
		e.DolbyVisionConfiguration = nil
		e.NeedsAudioTranscode = false
		e.SelectedAudioTrack = -1
		e.SelectedSubtitleTrack = -1
		e.TrackSelection = nil
		e.AudioTracks = nil
		e.SubtitleTracks = nil
		e.SubtitleSessions = nil
		e.Error = ""
		e.MigrationAdopted = true

		if req.Result.Title != "" || req.Result.GUID != "" {
			resultCopy := req.Result
			e.SelectedResult = &resultCopy
			e.SelectedResultIndex = req.SelectedResultIndex
			e.ServiceType = string(req.Result.ServiceType)
			e.ResultAttributes = req.Result.Attributes
			if len(req.ResultAttributes) > 0 {
				e.ResultAttributes = req.ResultAttributes
			}
			if req.Result.SizeBytes > 0 {
				e.FileSize = req.Result.SizeBytes
			}
		}
		if e.ServiceType == "" {
			lowerPath := strings.ToLower(req.StreamPath)
			if strings.HasPrefix(lowerPath, "/debrid/") || strings.Contains(lowerPath, "/debrid/") {
				e.ServiceType = "debrid"
			} else {
				e.ServiceType = "usenet"
			}
		}
		if req.FileSize > 0 {
			e.FileSize = req.FileSize
		}
		if req.HealthStatus != "" {
			e.HealthStatus = req.HealthStatus
		} else if e.HealthStatus == "" {
			e.HealthStatus = "migrated"
		}
		if len(req.MigrationCandidates) > 0 {
			e.MigrationCandidates = append([]models.NZBResult(nil), req.MigrationCandidates...)
		}
		attrs := e.ResultAttributes
		if attrs != nil && attrs["passthrough_format"] == "true" {
			e.PassthroughName = attrs["raw_name"]
			e.PassthroughDescription = attrs["raw_description"]
		} else {
			e.PassthroughName = strings.TrimSpace(req.PassthroughName)
			e.PassthroughDescription = strings.TrimSpace(req.PassthroughDesc)
		}
	})
	if !updated {
		http.Error(w, "prequeue not found or expired", http.StatusNotFound)
		return
	}
	if req.Result.Title != "" {
		resultCopy := req.Result
		h.releaseContinuity.recordAndLog("switched-to pick", current.TitleID, current.UserID, current.MediaType, &resultCopy, time.Time{})
	}
	h.refreshAdoptedMigrationMetadata(prequeueID, req.StreamPath, normalizeClientID(r.Header.Get("X-Client-ID")))
	h.latencyTracker.NotePrequeueReady(prequeueID)
	if h.prewarmSvc != nil {
		h.prewarmSvc.UpdateFromPrequeue(prequeueID)
	}

	entry, exists := h.store.Get(prequeueID)
	if !exists {
		http.Error(w, "prequeue not found or expired", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(entry.ToResponse())
}

type adoptedMigrationMetadata struct {
	audioStreams             []AudioStreamInfo
	subtitleStreams          []SubtitleStreamInfo
	hasDolbyVision           bool
	hasHDR10                 bool
	dolbyVisionProfile       string
	dolbyVisionConfiguration *models.DolbyVisionConfiguration
	hasTrueHD                bool
	duration                 float64
	avgFrameRate             string
}

func (h *PrequeueHandler) refreshAdoptedMigrationMetadata(prequeueID, streamPath, clientID string) {
	if h == nil || h.store == nil {
		return
	}
	streamPath = strings.TrimSpace(streamPath)
	if streamPath == "" {
		return
	}
	if h.fullProber == nil && h.metadataProber == nil && h.videoProber == nil {
		return
	}

	entry, ok := h.store.Get(prequeueID)
	if !ok || strings.TrimSpace(entry.StreamPath) != streamPath {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	metadata, err := h.probeAdoptedMigrationMetadata(ctx, streamPath)
	if err != nil {
		log.Printf("[prequeue] adopted migration metadata probe failed for %s: %v", prequeueID, err)
		return
	}

	trackPrefs := h.trackPreferenceResolver().Resolve(entry.UserID, clientID, entry.TitleID)
	trackSelection := trackselect.Select(metadata.audioStreams, metadata.subtitleStreams, trackPrefs)
	selectedAudioTrack := trackSelection.AudioStreamIndex()
	selectedSubtitleTrack := trackSelection.SubtitleStreamIndex()
	audioTracks := playbackAudioTracksFromStreams(metadata.audioStreams)
	subtitleTracks := playbackSubtitleTracksFromStreams(metadata.subtitleStreams)

	h.store.Update(prequeueID, func(e *playback.PrequeueEntry) {
		if strings.TrimSpace(e.StreamPath) != streamPath {
			return
		}
		if metadata.duration > 0 {
			e.Duration = metadata.duration
		}
		e.FrameRate = metadata.avgFrameRate
		e.HasDolbyVision = metadata.hasDolbyVision
		e.HasHDR10 = metadata.hasHDR10
		e.DolbyVisionProfile = metadata.dolbyVisionProfile
		e.DolbyVisionConfiguration = metadata.dolbyVisionConfiguration
		e.NeedsAudioTranscode = metadata.hasTrueHD
		e.SelectedAudioTrack = selectedAudioTrack
		e.SelectedSubtitleTrack = selectedSubtitleTrack
		e.TrackSelection = trackSelection
		e.AudioTracks = audioTracks
		e.SubtitleTracks = subtitleTracks
		e.SubtitleSessions = nil
		e.Error = ""
		e.MigrationAdopted = true
	})
	log.Printf("[prequeue] refreshed adopted migration metadata prequeue=%s audioTracks=%d subtitleTracks=%d selectedAudio=%d selectedSubtitle=%d duration=%.2fs",
		prequeueID, len(audioTracks), len(subtitleTracks), selectedAudioTrack, selectedSubtitleTrack, metadata.duration)
}

func (h *PrequeueHandler) probeAdoptedMigrationMetadata(ctx context.Context, streamPath string) (adoptedMigrationMetadata, error) {
	var metadata adoptedMigrationMetadata
	if h.fullProber != nil {
		fullResult, err := h.fullProber.ProbeVideoFull(ctx, streamPath)
		if err != nil {
			return metadata, err
		}
		if fullResult != nil {
			metadata.audioStreams = fullResult.AudioStreams
			metadata.subtitleStreams = fullResult.SubtitleStreams
			metadata.hasDolbyVision = fullResult.HasDolbyVision
			metadata.hasHDR10 = fullResult.HasHDR10
			metadata.dolbyVisionProfile = fullResult.DolbyVisionProfile
			metadata.dolbyVisionConfiguration = fullResult.DolbyVisionConfiguration
			metadata.hasTrueHD = fullResult.HasTrueHD
			metadata.duration = fullResult.Duration
			metadata.avgFrameRate = fullResult.AvgFrameRate
		}
		return metadata, nil
	}

	var lastErr error
	if h.metadataProber != nil {
		result, err := h.metadataProber.ProbeVideoMetadata(ctx, streamPath)
		if err != nil {
			lastErr = err
		} else if result != nil {
			metadata.audioStreams = result.AudioStreams
			metadata.subtitleStreams = result.SubtitleStreams
		}
	}
	if h.videoProber != nil {
		result, err := h.videoProber.ProbeVideoPath(ctx, streamPath)
		if err != nil {
			lastErr = err
		} else if result != nil {
			metadata.hasDolbyVision = result.HasDolbyVision
			metadata.hasHDR10 = result.HasHDR10
			metadata.dolbyVisionProfile = result.DolbyVisionProfile
			metadata.dolbyVisionConfiguration = result.DolbyVisionConfiguration
		}
	}
	if len(metadata.audioStreams) == 0 && len(metadata.subtitleStreams) == 0 && !metadata.hasDolbyVision && !metadata.hasHDR10 && lastErr != nil {
		return metadata, lastErr
	}
	return metadata, nil
}

// TrackPreferenceResolver returns a track-preference resolver backed by the
// settings services configured on this handler, for sharing with other
// playback entry points (manual resolve).
func (h *PrequeueHandler) TrackPreferenceResolver() *trackselect.Resolver {
	return h.trackPreferenceResolver()
}

// trackPreferenceResolver builds the shared track-preference resolver from
// whichever settings services are configured.
func (h *PrequeueHandler) trackPreferenceResolver() *trackselect.Resolver {
	resolver := &trackselect.Resolver{}
	if h == nil {
		return resolver
	}
	if h.configManager != nil {
		resolver.Config = h.configManager
	}
	if h.userSettingsSvc != nil {
		resolver.UserSettings = h.userSettingsSvc
	}
	if h.clientSettingsSvc != nil {
		resolver.ClientSettings = h.clientSettingsSvc
	}
	if h.contentPreferencesSvc != nil {
		resolver.ContentPreferences = h.contentPreferencesSvc
	}
	return resolver
}

func playbackAudioTracksFromStreams(streams []AudioStreamInfo) []playback.AudioTrackInfo {
	if len(streams) == 0 {
		return nil
	}
	tracks := make([]playback.AudioTrackInfo, len(streams))
	for i, stream := range streams {
		tracks[i] = playback.AudioTrackInfo{
			Index:    stream.Index,
			Language: stream.Language,
			Codec:    stream.Codec,
			Profile:  stream.Profile,
			Title:    stream.Title,
		}
	}
	return tracks
}

func playbackSubtitleTracksFromStreams(streams []SubtitleStreamInfo) []playback.SubtitleTrackInfo {
	if len(streams) == 0 {
		return nil
	}
	tracks := make([]playback.SubtitleTrackInfo, len(streams))
	for i, stream := range streams {
		tracks[i] = playback.SubtitleTrackInfo{
			Index:         stream.Index,
			AbsoluteIndex: stream.Index,
			Language:      stream.Language,
			Title:         stream.Title,
			Codec:         stream.Codec,
			Forced:        stream.IsForced,
			IsBitmap:      trackselect.IsBitmapSubtitleCodec(stream.Codec),
		}
	}
	return tracks
}

// buildDisplayName creates a display name from title, year, and episode info
func buildDisplayName(titleName string, year int, episode *models.EpisodeReference) string {
	if titleName == "" {
		return "Media"
	}

	// For series with episode info
	if episode != nil && episode.SeasonNumber >= 0 && episode.EpisodeNumber > 0 {
		return fmt.Sprintf("%s S%02dE%02d", titleName, episode.SeasonNumber, episode.EpisodeNumber)
	}

	// For movies with year
	if year > 0 {
		return fmt.Sprintf("%s (%d)", titleName, year)
	}

	return titleName
}

// Options handles CORS preflight
func (h *PrequeueHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

type prequeueWorkerMode int

const (
	prequeueWorkerInteractive prequeueWorkerMode = iota
	prequeueWorkerScheduledPrewarm
)

func resolveFirstReadySourceForWorker(configured bool, mode prequeueWorkerMode) bool {
	return configured && mode == prequeueWorkerInteractive
}
