package handlers

import (
	"net/http"
	"strings"

	"novastream/config"
	"novastream/internal/liveusage"
	"novastream/models"
)

// liveTargetsForProfile returns the Live TV targets profileID may use.
func liveTargetsForProfile(settings config.Settings, users UsersProvider, userSettings LiveUserSettingsProvider, profileID string) []liveStreamTarget {
	var us *models.UserSettings
	if profileID != "" && userSettings != nil {
		if loaded, err := userSettings.Get(profileID); err == nil && loaded != nil {
			us = loaded
		}
	}
	return resolveProfileLiveStreamTargets(settings, profileID, us, liveAccountForProfile(users, profileID))
}

// newLiveRecordingResolver maps a recording to the source it records from.
// Settings load once per resolver, so build one per count.
func newLiveRecordingResolver(cfg interface {
	Load() (config.Settings, error)
}, users UsersProvider, userSettings LiveUserSettingsProvider) liveRecordingResolver {
	if cfg == nil {
		return nil
	}
	settings, err := cfg.Load()
	if err != nil {
		return nil
	}
	cache := map[string][]liveStreamTarget{}
	return func(rec liveusage.ActiveRecording) (liveStreamTarget, bool) {
		targets, ok := cache[rec.ProfileID]
		if !ok {
			targets = liveTargetsForProfile(settings, users, userSettings, rec.ProfileID)
			cache[rec.ProfileID] = targets
		}
		if len(targets) == 0 {
			return liveStreamTarget{}, false
		}
		return pickLiveStreamTargetForStream(targets, "", rec.ChannelID, rec.SourceURL), true
	}
}

// liveTargetForStreamRequest finds the provider target a /live/stream request
// draws on: its profile's source by sourceId, channel ID or stream host.
func (h *LiveHandler) liveTargetForStreamRequest(r *http.Request, streamURL string) liveStreamTarget {
	if h == nil || h.cfgManager == nil {
		return liveStreamTarget{}
	}
	settings, err := h.cfgManager.Load()
	if err != nil {
		return liveStreamTarget{}
	}
	query := r.URL.Query()
	sourceID := strings.TrimSpace(query.Get("sourceId"))
	if sourceID == "" {
		sourceID = strings.TrimSpace(query.Get("liveSourceId"))
	}
	targets := liveTargetsForProfile(settings, h.usersSvc, h.userSettingsSvc, strings.TrimSpace(query.Get("profileId")))
	if len(targets) == 0 {
		return liveStreamTarget{}
	}
	return pickLiveStreamTargetForStream(targets, sourceID, query.Get("channelId"), streamURL)
}

func (h *LiveHandler) liveSlotEntry(r *http.Request, target liveStreamTarget, upstreamKey string) liveDirectEntry {
	query := r.URL.Query()
	return liveDirectEntry{
		Provider: target.Provider, BucketKey: target.BucketKey, UpstreamKey: upstreamKey,
		ProfileID: strings.TrimSpace(query.Get("profileId")), ProfileName: strings.TrimSpace(query.Get("profileName")),
	}
}

func (h *LiveHandler) liveRecordingResolver() liveRecordingResolver {
	if h == nil || h.cfgManager == nil {
		return nil
	}
	return newLiveRecordingResolver(h.cfgManager, h.usersSvc, h.userSettingsSvc)
}
