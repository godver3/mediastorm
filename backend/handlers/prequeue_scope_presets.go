package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"reflect"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/indexer"
	"novastream/services/playback"
)

func configPlaybackToUserPlayback(p config.PlaybackSettings) models.PlaybackSettings {
	return models.PlaybackSettings{
		PreferredAudioLanguage:     p.PreferredAudioLanguage,
		PreferredSubtitleLanguage:  p.PreferredSubtitleLanguage,
		AllowedTrackLanguages:      models.StringSlicePtr(p.AllowedTrackLanguages),
		PreferredSubtitleMode:      p.PreferredSubtitleMode,
		ForceAACTranscoding:        models.BoolPtr(p.ForceAACTranscoding),
		IgnoreDVCompatibilityCheck: models.BoolPtr(p.IgnoreDVCompatibilityCheck),
		CreditsDetectionEnabled:    models.BoolPtr(p.CreditsDetectionEnabled),
		MaxResultsPerResolution:    models.IntPtr(p.MaxResultsPerResolution),
	}
}

func applyClientScopeOverrides(sig *prequeueScopeSignature, clientSettings *models.ClientFilterSettings) {
	if sig == nil || clientSettings == nil {
		return
	}
	if clientSettings.MaxSizeMovieGB != nil {
		sig.Filtering.MaxSizeMovieGB = clientSettings.MaxSizeMovieGB
	}
	if clientSettings.MaxSizeEpisodeGB != nil {
		sig.Filtering.MaxSizeEpisodeGB = clientSettings.MaxSizeEpisodeGB
	}
	if clientSettings.MaxResolution != nil {
		sig.Filtering.MaxResolution = models.StringPtr(*clientSettings.MaxResolution)
	}
	if clientSettings.HDRDVPolicy != nil {
		sig.Filtering.HDRDVPolicy = *clientSettings.HDRDVPolicy
	}
	if clientSettings.RequiredTerms != nil {
		sig.Filtering.RequiredTerms = append([]string(nil), (*clientSettings.RequiredTerms)...)
	}
	if clientSettings.FilterOutTerms != nil {
		sig.Filtering.FilterOutTerms = append([]string(nil), (*clientSettings.FilterOutTerms)...)
	}
	if clientSettings.PreferredTerms != nil {
		sig.Filtering.PreferredTerms = append([]string(nil), (*clientSettings.PreferredTerms)...)
	}
	if clientSettings.NonPreferredTerms != nil {
		sig.Filtering.NonPreferredTerms = append([]string(nil), (*clientSettings.NonPreferredTerms)...)
	}
	if clientSettings.DownloadPreferredTerms != nil {
		sig.Filtering.DownloadPreferredTerms = append([]string(nil), (*clientSettings.DownloadPreferredTerms)...)
	}
	if clientSettings.UnknownTrackPolicy != nil {
		sig.Filtering.UnknownTrackPolicy = *clientSettings.UnknownTrackPolicy
	}
	if clientSettings.RealDebridRestrictedTermsFilterEnabled != nil {
		sig.Filtering.RealDebridRestrictedTermsFilterEnabled = clientSettings.RealDebridRestrictedTermsFilterEnabled
	}
	if clientSettings.AnimeLanguageEnabled != nil {
		sig.AnimeFiltering.AnimeLanguageEnabled = clientSettings.AnimeLanguageEnabled
	}
	if clientSettings.AnimePreferredLanguage != nil {
		sig.AnimeFiltering.AnimePreferredLanguage = clientSettings.AnimePreferredLanguage
	}
	if clientSettings.PreferredAudioLanguage != nil {
		sig.Playback.PreferredAudioLanguage = *clientSettings.PreferredAudioLanguage
	}
	if clientSettings.PreferredSubtitleLanguage != nil {
		sig.Playback.PreferredSubtitleLanguage = *clientSettings.PreferredSubtitleLanguage
	}
	if clientSettings.AllowedTrackLanguages != nil {
		sig.Playback.AllowedTrackLanguages = append([]string(nil), (*clientSettings.AllowedTrackLanguages)...)
	}
	if clientSettings.PreferredSubtitleMode != nil {
		sig.Playback.PreferredSubtitleMode = *clientSettings.PreferredSubtitleMode
	}
	if clientSettings.ForceAACTranscoding != nil {
		sig.Playback.ForceAACTranscoding = *clientSettings.ForceAACTranscoding
	}
	if clientSettings.IgnoreDVCompatibilityCheck != nil {
		sig.Playback.IgnoreDVCompatibilityCheck = clientSettings.IgnoreDVCompatibilityCheck
	}
	if clientSettings.MaxResultsPerResolution != nil {
		sig.Playback.MaxResultsPerResolution = clientSettings.MaxResultsPerResolution
	}
	if clientSettings.RankingCriteria != nil {
		sig.ClientRanking = clientSettings.RankingCriteria
	}
	if clientSettings.NewestReleaseFirst != nil {
		sig.NewestReleaseFirst = *clientSettings.NewestReleaseFirst
	}
	if clientSettings.PreferSameRelease != nil {
		sig.PreferSameRelease = *clientSettings.PreferSameRelease
	}
	sig.QualityPresets = sig.QualityPresets.withPresets(clientSettings.QualityPresetMovie, clientSettings.QualityPresetSeries,
		clientSettings.QualityPresetAnimeMovie, clientSettings.QualityPresetAnimeSeries)
}

func prequeueScopeHash(sig prequeueScopeSignature) string {
	data, err := json.Marshal(sig)
	if err != nil {
		return playback.DefaultPrequeueSettingsScopeKey
	}
	sum := sha256.Sum256(data)
	return "scope_" + hex.EncodeToString(sum[:])[:16]
}

// applyAdaptiveScopePolicy keeps capability changes that alter what the prepared
// stream can play (HDR/DV) in the cache identity. Throughput-derived size caps
// are deliberately excluded: a new speed sample should not invalidate a ready
// stream that is still small enough for the new cap.
func applyAdaptiveScopePolicy(filtering *models.FilterSettings, caps models.AdaptiveCaps) {
	if filtering == nil || caps.HDRDVPolicy == nil {
		return
	}
	filtering.HDRDVPolicy = *caps.HDRDVPolicy
}

func readyEntryFitsAdaptiveCaps(entry *playback.PrequeueEntry, caps models.AdaptiveCaps) bool {
	if entry == nil {
		return false
	}
	var capGB *float64
	if strings.EqualFold(entry.MediaType, "movie") {
		capGB = caps.MaxSizeMovieGB
	} else {
		capGB = caps.MaxSizeEpisodeGB
	}
	if capGB == nil || *capGB <= 0 {
		return true
	}
	if entry.FileSize <= 0 {
		return false
	}
	return float64(entry.FileSize)/(1024*1024*1024) <= *capGB
}

func (h *PrequeueHandler) prequeueSettingsScope(userID, clientID, titleID string, throughput *models.AdaptiveThroughputContext) (string, models.AdaptiveCaps) {
	var global prequeueScopeSignature
	var adaptiveCaps models.AdaptiveCaps
	defaults := models.UserSettings{}
	if h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil {
			defaults.Filtering = configFilterToUserFilter(globalSettings.Filtering)
			defaults.AnimeFiltering = configAnimeToUserAnime(globalSettings.AnimeFiltering)
			defaults.Playback = configPlaybackToUserPlayback(globalSettings.Playback)
			global.Filtering = defaults.Filtering
			global.AnimeFiltering = defaults.AnimeFiltering
			global.NewestReleaseFirst = globalSettings.Ranking.NewestReleaseFirst
			global.PreferSameRelease = globalSettings.Ranking.PreferSameRelease
			global.Playback = prequeueScopePlayback{
				PreferredAudioLanguage:     defaults.Playback.PreferredAudioLanguage,
				PreferredSubtitleLanguage:  defaults.Playback.PreferredSubtitleLanguage,
				AllowedTrackLanguages:      append([]string(nil), globalSettings.Playback.AllowedTrackLanguages...),
				PreferredSubtitleMode:      defaults.Playback.PreferredSubtitleMode,
				ForceAACTranscoding:        models.BoolVal(defaults.Playback.ForceAACTranscoding, false),
				IgnoreDVCompatibilityCheck: defaults.Playback.IgnoreDVCompatibilityCheck,
				MaxResultsPerResolution:    defaults.Playback.MaxResultsPerResolution,
			}
		}
	}

	effective := global
	if h.userSettingsSvc != nil {
		if userSettings, err := h.userSettingsSvc.GetWithDefaults(userID, defaults); err == nil {
			effective.Filtering = userSettings.Filtering
			effective.AnimeFiltering = userSettings.AnimeFiltering
			effective.Ranking = userSettings.Ranking
			if userSettings.Ranking != nil && userSettings.Ranking.NewestReleaseFirst != nil {
				effective.NewestReleaseFirst = *userSettings.Ranking.NewestReleaseFirst
			}
			if userSettings.Ranking != nil && userSettings.Ranking.PreferSameRelease != nil {
				effective.PreferSameRelease = *userSettings.Ranking.PreferSameRelease
			}
			effective.Playback = prequeueScopePlayback{
				PreferredAudioLanguage:     userSettings.Playback.PreferredAudioLanguage,
				PreferredSubtitleLanguage:  userSettings.Playback.PreferredSubtitleLanguage,
				AllowedTrackLanguages:      copyOptionalStringSlice(userSettings.Playback.AllowedTrackLanguages),
				PreferredSubtitleMode:      userSettings.Playback.PreferredSubtitleMode,
				ForceAACTranscoding:        models.BoolVal(userSettings.Playback.ForceAACTranscoding, false),
				IgnoreDVCompatibilityCheck: userSettings.Playback.IgnoreDVCompatibilityCheck,
				MaxResultsPerResolution:    userSettings.Playback.MaxResultsPerResolution,
			}
			if q := userSettings.QualityPresets; q != nil {
				effective.QualityPresets = effective.QualityPresets.withPresets(q.MoviePreset, q.SeriesPreset, q.AnimeMoviePreset, q.AnimeSeriesPreset)
			}
		} else if err != nil {
			log.Printf("[prequeue] Failed to build profile prequeue settings scope (using global): %v", err)
		}
	}

	var clientSettings *models.ClientFilterSettings
	if clientID != "" && userID != "" && h.clientSettingsSvc != nil {
		if cs, err := h.clientSettingsSvc.Get(clientID, userID); err == nil {
			clientSettings = cs
			applyClientScopeOverrides(&effective, cs)
		} else {
			log.Printf("[prequeue] Failed to build client prequeue settings scope (using profile/global): %v", err)
		}
	}

	// Display capability remains part of the scope because it can change the
	// prepared stream format. Throughput caps are checked against a ready entry's
	// actual file size at reuse time, allowing harmless speed changes to retain a
	// valid prewarm while still rejecting entries that are now too large.
	if h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil {
			var adaptive *models.AdaptivePlaybackSettings
			if clientSettings != nil {
				adaptive = clientSettings.AdaptivePlayback
			}
			adaptiveCaps = models.ComputeAdaptiveCaps(
				models.BoolVal(effective.Filtering.AdaptivePlaybackEnabled, globalSettings.Filtering.AdaptivePlaybackEnabled),
				models.FloatVal(effective.Filtering.AdaptiveTargetBufferFactor, globalSettings.Filtering.AdaptiveTargetBufferFactor),
				models.AdaptiveSettingsForRequest(adaptive, throughput),
				time.Now(),
			)
			applyAdaptiveScopePolicy(&effective.Filtering, adaptiveCaps)
		}
	}

	if h.contentPreferencesSvc != nil && userID != "" && titleID != "" {
		if pref, err := h.contentPreferencesSvc.Get(userID, titleID); err == nil && pref != nil {
			effective.ContentPreference = pref
		} else if err != nil {
			log.Printf("[prequeue] Failed to include content preference in prequeue scope (non-fatal): %v", err)
		}
	}

	if h.titlePresets != nil && userID != "" && titleID != "" {
		if id, err := h.titlePresets.TitlePreset(context.Background(), userID, clientID, titleID); err == nil {
			effective.TitlePreset = id
		} else {
			log.Printf("[prequeue] Failed to include the title quality preset in prequeue scope (non-fatal): %v", err)
		}
	}

	if reflect.DeepEqual(effective, global) {
		return playback.DefaultPrequeueSettingsScopeKey, adaptiveCaps
	}
	return prequeueScopeHash(effective), adaptiveCaps
}

// requestQualityPreset returns the quality preset a prequeue request may
// use, or "" when it asked for none, the preset does not exist or is for the
// other app, or the server or the profile's own picker list does not allow
// it (the same rules as a search). Only such a preset is remembered.
func (h *PrequeueHandler) requestQualityPreset(ctx context.Context, userID, mediaType, id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if h.indexerSvc != nil {
		if err := h.indexerSvc.CheckRequestedPreset(ctx, indexer.SearchOptions{QualityPreset: id, MediaType: mediaType, UserID: userID}); err != nil {
			log.Printf("[prequeue] Ignoring quality preset %q for user=%s: %v", id, userID, err)
			return ""
		}
		return id
	}
	if h.configManager == nil {
		return ""
	}
	settings, err := h.configManager.Load()
	if err != nil || !settings.QualityPresets.AllowsRequestPreset(id) {
		return ""
	}
	if userID != "" {
		var sel *models.QualityPresetSelection
		if h.userSettingsSvc != nil {
			if us, err := h.userSettingsSvc.Get(userID); err == nil && us != nil {
				sel = us.QualityPresets
			}
		}
		if !sel.AllowsPickerDefault(settings.QualityPresets.HiddenByDefault, id) {
			return ""
		}
	}
	return id
}

// titlePresetPick is a quality preset picked for playing a title.
type titlePresetPick struct {
	UserID, ClientID, TitleID, MediaType string
	Name, ImdbID                         string
	Year                                 int
	PresetID                             string
	// keepDefault remembers the preset even when it is the default one (the
	// title has a library copy, which plays without a remembered preset).
	keepDefault bool
	// seq orders picks (titlePresetPickOrder); 0 writes unconditionally.
	seq uint64
}

// DefaultQualityPresetFunc returns the preset a title gets without a
// remembered one: the anime or normal slots of the device, the profile and
// the server ("" = the simple ranking).
type DefaultQualityPresetFunc func(ctx context.Context, mediaType, userID, clientID, titleID, name string, year int, imdbID string) string

// TitlePresetMemory keeps the preset a profile last picked for a title on
// a device.
type TitlePresetMemory interface {
	TitlePreset(ctx context.Context, userID, clientID, contentID string) (string, error)
	RememberTitlePreset(ctx context.Context, userID, clientID, contentID, presetID string) (bool, error)
}

// SetTitlePresetMemory enables remembering picked presets per title and
// device.
func (h *PrequeueHandler) SetTitlePresetMemory(m TitlePresetMemory) {
	h.titlePresets = m
}

// SetDefaultQualityPreset lets picks of the default preset clear a title's
// remembered preset.
func (h *PrequeueHandler) SetDefaultQualityPreset(fn DefaultQualityPresetFunc) {
	h.defaultQualityPreset = fn
}

// titlePresetPickOrder numbers picked presets per profile, device and
// title, so a slower remember of an earlier pick never overwrites a later
// one. Remembers of one title run one at a time; other titles' do not wait.
type titlePresetPickOrder struct {
	mu    sync.Mutex
	slots map[string]*titlePresetPickSlot
	next  uint64
}

// titlePresetPickSlot is one title's picks in flight.
type titlePresetPickSlot struct {
	write  sync.Mutex // held while the title's pick is written
	latest uint64     // guarded by titlePresetPickOrder.mu
	refs   int        // picks taken and not yet released
}

func titlePresetPickKey(pick titlePresetPick) string {
	return pick.UserID + "|" + pick.ClientID + "|" + pick.TitleID
}

// take numbers a pick as the latest for its title. Every taken pick is
// released once its remember is done.
func (o *titlePresetPickOrder) take(pick titlePresetPick) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.slots == nil {
		o.slots = map[string]*titlePresetPickSlot{}
	}
	key := titlePresetPickKey(pick)
	slot := o.slots[key]
	if slot == nil {
		slot = &titlePresetPickSlot{}
		o.slots[key] = slot
	}
	o.next++
	slot.latest = o.next
	slot.refs++
	return o.next
}

// slot returns a taken pick's slot.
func (o *titlePresetPickOrder) slot(pick titlePresetPick) *titlePresetPickSlot {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.slots[titlePresetPickKey(pick)]
}

// isLatest reports whether seq is still the latest pick for its title.
func (o *titlePresetPickOrder) isLatest(slot *titlePresetPickSlot, seq uint64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slot.latest == seq
}

// release ends a taken pick; the title's slot goes with its last one.
func (o *titlePresetPickOrder) release(pick titlePresetPick) {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := titlePresetPickKey(pick)
	if slot := o.slots[key]; slot != nil {
		if slot.refs--; slot.refs <= 0 {
			delete(o.slots, key)
		}
	}
}
