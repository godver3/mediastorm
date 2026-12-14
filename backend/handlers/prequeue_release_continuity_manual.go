package handlers

import (
	"log"
	"strings"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

// SetReleaseContinuityStore keeps the Prefer Same Release memory in the
// datastore, so remembered releases survive a restart.
func (h *PrequeueHandler) SetReleaseContinuityStore(store *datastore.DataStore) {
	if h == nil || store == nil {
		return
	}
	h.releaseContinuity.useStore(store.ReleaseContinuity())
}

// manualReleaseRecorder lets the playback handler report a source the viewer
// picked by hand, so the next series prequeue continues that release.
type manualReleaseRecorder interface {
	RecordManualReleasePick(titleID, userID string, result models.NZBResult)
}

// RecordManualReleasePick remembers a hand-picked release as the one to
// continue for the series. The resolve request carries no media type, so
// only titles known to be movies are skipped; a movie record is never looked
// up, because only series prequeues read this memory.
func (h *PrequeueHandler) RecordManualReleasePick(titleID, userID string, result models.NZBResult) {
	if h == nil || manualPickIsMovie(titleID, result) {
		return
	}
	h.releaseContinuity.recordAndLog("hand pick", strings.TrimSpace(titleID), strings.TrimSpace(userID), "series", &result, time.Time{})
}

func manualPickIsMovie(titleID string, result models.NZBResult) bool {
	if strings.Contains(strings.ToLower(titleID), ":movie:") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(result.NZBIdentity().MediaType)) {
	case "movie", "movies":
		return true
	}
	return false
}

func isSeriesMediaType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "series", "tv", "show", "episode":
		return true
	}
	return false
}

// preferSameReleaseEnabled resolves the setting with the usual layering:
// global, then profile, then device.
func (h *PrequeueHandler) preferSameReleaseEnabled(userID, clientID string) bool {
	enabled := false
	if h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil {
			enabled = globalSettings.Ranking.PreferSameRelease
		}
	}
	if h.userSettingsSvc != nil && userID != "" {
		if userSettings, err := h.userSettingsSvc.Get(userID); err == nil && userSettings != nil &&
			userSettings.Ranking != nil && userSettings.Ranking.PreferSameRelease != nil {
			enabled = *userSettings.Ranking.PreferSameRelease
		}
	}
	if h.clientSettingsSvc != nil && clientID != "" && userID != "" {
		if clientSettings, err := h.clientSettingsSvc.Get(clientID, userID); err == nil && clientSettings != nil &&
			clientSettings.PreferSameRelease != nil {
			enabled = *clientSettings.PreferSameRelease
		}
	}
	return enabled
}

// previousReleaseFor returns the release to continue for a series prequeue,
// or an invalid fingerprint when the setting is off or nothing is known.
func (h *PrequeueHandler) previousReleaseFor(titleID, userID, clientID, mediaType string) releaseFingerprint {
	if !isSeriesMediaType(mediaType) || !h.preferSameReleaseEnabled(userID, clientID) {
		return releaseFingerprint{}
	}
	fp, ok := h.releaseContinuity.lookup(titleID, userID, h.store)
	if !ok {
		log.Printf("[prequeue] Prefer same release: no previous release known for title=%s user=%s", titleID, userID)
		return releaseFingerprint{}
	}
	return fp
}
