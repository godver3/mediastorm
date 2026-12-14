package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"

	"novastream/config"
	"novastream/models"
	"novastream/services/recordings"
)

// globalResolvedLiveSource converts global Live settings without applying any
// per-profile source restrictions.
func globalResolvedLiveSource(globalSettings config.Settings) models.ResolvedLiveSource {
	return models.ResolvedLiveSource{
		Mode:                    globalSettings.Live.Mode,
		PlaylistURL:             globalSettings.Live.PlaylistURL,
		HDHomeRunHost:           globalSettings.Live.HDHomeRunHost,
		ManifestURL:             globalSettings.Live.ManifestURL,
		Sources:                 configPlaylistSourcesToModel(globalSettings.Live.Sources),
		PlaylistSources:         configPlaylistSourcesToModel(globalSettings.Live.PlaylistSources),
		XtreamHost:              globalSettings.Live.XtreamHost,
		XtreamUsername:          globalSettings.Live.XtreamUsername,
		XtreamPassword:          globalSettings.Live.XtreamPassword,
		StalkerPortalURL:        globalSettings.Live.StalkerPortalURL,
		StalkerMAC:              globalSettings.Live.StalkerMAC,
		StalkerSerialNumber:     globalSettings.Live.StalkerSerialNumber,
		StalkerDeviceID:         globalSettings.Live.StalkerDeviceID,
		StalkerDeviceID2:        globalSettings.Live.StalkerDeviceID2,
		StalkerSignature:        globalSettings.Live.StalkerSignature,
		StalkerModel:            globalSettings.Live.StalkerModel,
		ProxyURL:                globalSettings.Live.ProxyURL,
		MaxStreams:              globalSettings.Live.MaxStreams,
		PlaylistCacheTTLHours:   globalSettings.Live.PlaylistCacheTTLHours,
		ProbeSizeMB:             globalSettings.Live.ProbeSizeMB,
		AnalyzeDurationSec:      globalSettings.Live.AnalyzeDurationSec,
		LowLatency:              globalSettings.Live.LowLatency,
		StreamFormat:            globalSettings.Live.StreamFormat,
		EnabledCategories:       globalSettings.Live.Filtering.EnabledCategories,
		MaxChannels:             globalSettings.Live.Filtering.MaxChannels,
		EPGEnabled:              globalSettings.Live.EPG.Enabled,
		EPGXmltvUrl:             globalSettings.Live.EPG.XmltvUrl,
		EPGRefreshIntervalHours: globalSettings.Live.EPG.RefreshIntervalHours,
		EPGRetentionDays:        globalSettings.Live.EPG.RetentionDays,
		EPGTimeOffsetMinutes:    globalSettings.Live.EPG.TimeOffsetMinutes,
	}
}

// FetchFilteredChannelsForRequest resolves the caller's configured Live TV sources
// (honoring profileId/sourceId query params the same way GetChannels does) and returns
// the combined, admin-filtered channel list. Used by non-Live-TV callers (e.g. the sports
// game-stream matcher) that need the same channel set a user would see in the Live TV tab.
func (h *LiveHandler) FetchFilteredChannelsForRequest(r *http.Request) ([]LiveChannel, error) {
	settings, err := h.cfgManager.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	src := h.resolveProfileLiveSource(r, settings)
	lineup, err := h.lineupView(r, r.URL.Query().Get("profileId"))
	if err != nil {
		return nil, err
	}
	filter := config.LiveTVFilterSettings{EnabledCategories: src.EnabledCategories, MaxChannels: src.MaxChannels}
	sources := resolvedLiveSources(src)
	selected := selectM3USources(sources, r.URL.Query().Get("sourceId"))
	discovery := sportsDiscoveryFrom(r.Context())
	results := make([][]LiveChannel, len(selected))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for n := 0; n < min(4, len(selected)); n++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				source := selected[index]
				if discovery != nil && !containsSource(discovery.sources, source.ID) {
					continue
				}
				sourceFilter := filter
				if source.HasFilterOverride {
					sourceFilter = source.Filter
				}
				var channels []LiveChannel
				var err error
				switch source.Mode {
				case "xtream":
					if discovery != nil && len(discovery.categories) > 0 && sourceFilter.MaxChannels == 0 {
						channels, err = h.fetchXtreamChannelsUncached(r.Context(), source.XtreamHost, source.XtreamUsername, source.XtreamPassword, source.ProxyURL, discovery.categories...)
					} else {
						channels, err = h.fetchXtreamChannels(r.Context(), source.XtreamHost, source.XtreamUsername, source.XtreamPassword, source.ProxyURL)
					}
				case "stremio":
					if discovery != nil {
						channels, err = h.fetchSportsAddon(r.Context(), source.ManifestURL, source.ProxyURL, discovery, sourceFilter)
					} else {
						channels, err = h.fetchStremioChannels(r.Context(), source.ManifestURL, source.ProxyURL)
					}
				case "stalker":
					channels, err = fetchStalkerChannels(r.Context(), stalkerConfigFromResolvedSource(source))
				default:
					var contents string
					contents, err = h.fetchPlaylistContents(r.Context(), source.PlaylistURL, source.ProxyURL)
					if err == nil {
						channels = h.parsedDiscoveryPlaylist(contents)
					}
				}
				if discovery != nil {
					discovery.record(source.ID, source.Name, err)
				}
				if err != nil && len(channels) == 0 {
					continue
				}
				// Category names stay the provider's here: callers scope channels
				// by categories picked from the provider's list.
				filtered := applyLiveLineup(filterChannelsByEnabledCategories(channels, sourceFilter.EnabledCategories), lineup.Source(source.ID), true)
				if sourceFilter.MaxChannels > 0 && len(filtered) > sourceFilter.MaxChannels {
					filtered = filtered[:sourceFilter.MaxChannels]
				}
				visible := tagChannelsWithSource(filtered, source, len(sources) > 1)
				if discovery != nil {
					visible = filterSportsChannelsByScope(visible, nil, discovery.categories)
				}
				results[index] = visible
			}
		}()
	}
	for index := range selected {
		select {
		case jobs <- index:
		case <-r.Context().Done():
			close(jobs)
			workers.Wait()
			return nil, r.Context().Err()
		}
	}
	close(jobs)
	workers.Wait()
	var all []LiveChannel
	for _, channels := range results {
		all = append(all, channels...)
	}
	return all, nil
}

// RecordingChannels resolves the complete visible channel list for a profile.
func (h *LiveHandler) RecordingChannels(ctx context.Context, profileID string) ([]recordings.Channel, error) {
	query := url.Values{}
	query.Set("profileId", profileID)
	// Recording rules keep working on channels a household hid from its
	// lineup, and match channels by the provider's names.
	request := httptest.NewRequest(http.MethodGet, "/api/live/channels?"+query.Encode(), nil).WithContext(withLiveLineupAccessOnly(ctx))
	response := httptest.NewRecorder()
	h.GetChannels(response, request)
	if response.Code < http.StatusOK || response.Code >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("load profile Live TV channels: %s", strings.TrimSpace(response.Body.String()))
	}
	var payload LiveChannelsResponse
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode profile Live TV channels: %w", err)
	}
	channels := make([]recordings.Channel, 0, len(payload.Channels))
	for _, channel := range payload.Channels {
		channels = append(channels, recordings.Channel{
			ID: channel.ID, TvgID: channel.TvgID, Name: channel.Name, SourceURL: channel.URL,
		})
	}
	return channels, nil
}

// GetChannels returns parsed and filtered channels from the configured playlist.
func (h *LiveHandler) GetChannels(w http.ResponseWriter, r *http.Request) {
	h.getChannels(w, r, false)
}

// AdminGetChannels serves the admin hidden-channel manager. Without a
// profileId it reads the global source list, so profile-restricted sources
// stay visible and keep their settings-list indexes.
func (h *LiveHandler) AdminGetChannels(w http.ResponseWriter, r *http.Request) {
	h.getChannels(w, r, true)
}
