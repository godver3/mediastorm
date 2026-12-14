package handlers

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/badstreams"
	content_preferences "novastream/services/content_preferences"
	"novastream/services/history"
	"novastream/services/indexer"
	"novastream/services/playback"
	"novastream/services/trackselect"
	user_settings "novastream/services/user_settings"
)

// rememberTitlePreset keeps a preset picked for playback as the title's
// preset on the device, like a picked audio language: Auto ranks the
// title's later playbacks there (the series' other episodes, the movie
// again) with it. Picking the preset the title gets anyway clears it, so
// the title follows the defaults again (and later changes to them).
func (h *PrequeueHandler) rememberTitlePreset(pick titlePresetPick) {
	if pick.seq != 0 {
		defer h.titlePresetPicks.release(pick)
	}
	if h.titlePresets == nil || strings.TrimSpace(pick.UserID) == "" || strings.TrimSpace(pick.TitleID) == "" {
		return
	}
	contentType := "movie"
	if pick.MediaType == "series" || pick.MediaType == "tv" || pick.MediaType == "show" {
		contentType = "series"
	}
	remember := strings.TrimSpace(pick.PresetID)
	if h.defaultQualityPreset != nil && !pick.keepDefault {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		def := h.defaultQualityPreset(ctx, contentType, pick.UserID, pick.ClientID, pick.TitleID, pick.Name, pick.Year, pick.ImdbID)
		cancel()
		if samePreset(remember, def) {
			remember = ""
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Write only the title's latest pick, one write per title at a time:
	// an earlier pick that gets here later finds a newer one and skips.
	if pick.seq != 0 {
		slot := h.titlePresetPicks.slot(pick)
		slot.write.Lock()
		defer slot.write.Unlock()
		if !h.titlePresetPicks.isLatest(slot, pick.seq) {
			return
		}
	}
	changed, err := h.titlePresets.RememberTitlePreset(ctx, pick.UserID, pick.ClientID, pick.TitleID, remember)
	if err != nil {
		log.Printf("[prequeue] Failed to remember quality preset %q for title=%s user=%s client=%s: %v", remember, pick.TitleID, pick.UserID, pick.ClientID, err)
		return
	}
	switch {
	case changed && remember == "":
		log.Printf("[prequeue] Picked the default quality preset %q for title=%s user=%s client=%s: forgot the remembered one", pick.PresetID, pick.TitleID, pick.UserID, pick.ClientID)
	case changed:
		log.Printf("[prequeue] Remembered quality preset %q for title=%s user=%s client=%s", remember, pick.TitleID, pick.UserID, pick.ClientID)
	}
}

// samePreset compares preset IDs; "simple" and "" both mean the simple
// ranking.
func samePreset(a, b string) bool {
	norm := func(id string) string {
		id = strings.TrimSpace(id)
		if strings.EqualFold(id, config.QualityPresetSimple) {
			return ""
		}
		return id
	}
	return norm(a) == norm(b)
}

func (h *PrequeueHandler) prequeueSettingsScopeKey(userID, clientID, titleID string) string {
	scopeKey, _ := h.prequeueSettingsScope(userID, clientID, titleID, nil)
	return scopeKey
}

// PrequeueSettingsScopeKey returns the effective prequeue settings scope for a profile/client/title.
func (h *PrequeueHandler) PrequeueSettingsScopeKey(userID, clientID, titleID string) string {
	return h.prequeueSettingsScopeKey(userID, clientID, titleID)
}

// VideoProber interface for probing video metadata
type VideoProber interface {
	ProbeVideoPath(ctx context.Context, path string) (*VideoProbeResult, error)
}

// VideoProbeResult contains the relevant HDR detection results
type VideoProbeResult struct {
	HasDolbyVision           bool
	HasHDR10                 bool
	DolbyVisionProfile       string
	DolbyVisionConfiguration *models.DolbyVisionConfiguration
}

// VideoMetadataResult contains stream metadata for track selection
type VideoMetadataResult struct {
	AudioStreams    []AudioStreamInfo
	SubtitleStreams []SubtitleStreamInfo
}

// VideoMetadataProber interface for probing video stream metadata
type VideoMetadataProber interface {
	ProbeVideoMetadata(ctx context.Context, path string) (*VideoMetadataResult, error)
}

// VideoFullResult combines HDR detection and stream metadata in a single result.
type VideoFullResult = models.VideoFullResult

// VideoFullProber interface for combined HDR and metadata probing in a single ffprobe call
type VideoFullProber interface {
	ProbeVideoFull(ctx context.Context, path string) (*VideoFullResult, error)
}

func validatePrequeueVideoProbe(result *VideoFullResult) error {
	if result == nil {
		return fmt.Errorf("metadata probe returned no result")
	}
	if strings.TrimSpace(result.VideoCodec) == "" {
		return fmt.Errorf("metadata probe found no playable video track")
	}
	return nil
}

func probeResolvedCandidate(ctx context.Context, prober VideoFullProber, resolution *models.PlaybackResolution) (*VideoFullResult, error) {
	if resolution != nil && resolution.Probe != nil {
		return resolution.Probe, nil
	}
	if prober == nil || resolution == nil {
		return nil, nil
	}
	return prober.ProbeVideoFull(ctx, resolution.WebDAVPath)
}

// Minimum share of the listed runtime a probed file must reach. Movie runtimes
// from TMDB are reliable, episode runtimes less so (often rounded up to a
// slot length), so episodes get more slack. A file below the floor is a cut,
// truncated or mislabelled release that would stop playback early.
const (
	prequeueMovieMinRuntimeRatio   = 0.75
	prequeueEpisodeMinRuntimeRatio = 0.6
)

// validatePrequeueDuration rejects a probed file whose duration does not fit
// the title's listed runtime: an episode over 3x its runtime (a whole-season
// file), or a movie or episode well short of it (a truncated release).
// runtimeMinutes is the movie's runtime; episodes use their own.
func validatePrequeueDuration(mediaType string, episode *models.EpisodeReference, runtimeMinutes int, durationSeconds float64) error {
	if durationSeconds <= 0 {
		return nil
	}
	switch mediaType {
	case "series":
		if episode == nil || episode.RuntimeMinutes <= 0 {
			return nil
		}
		expectedSeconds := float64(episode.RuntimeMinutes * 60)
		if durationSeconds > expectedSeconds*3 {
			return fmt.Errorf(
				"probed duration %.2fs exceeds 3x the expected %dm episode runtime",
				durationSeconds,
				episode.RuntimeMinutes,
			)
		}
		if durationSeconds < expectedSeconds*prequeueEpisodeMinRuntimeRatio {
			return fmt.Errorf(
				"probed duration %.2fs is under %.0f%% of the expected %dm episode runtime",
				durationSeconds,
				prequeueEpisodeMinRuntimeRatio*100,
				episode.RuntimeMinutes,
			)
		}
	case "movie":
		if runtimeMinutes <= 0 {
			return nil
		}
		expectedSeconds := float64(runtimeMinutes * 60)
		if durationSeconds < expectedSeconds*prequeueMovieMinRuntimeRatio {
			return fmt.Errorf(
				"probed duration %.2fs is under %.0f%% of the expected %dm movie runtime",
				durationSeconds,
				prequeueMovieMinRuntimeRatio*100,
				runtimeMinutes,
			)
		}
	}
	return nil
}

// HLSCreator interface for creating HLS sessions
type HLSCreator interface {
	CreateHLSSession(ctx context.Context, path string, hasDV bool, dvProfile string, hasHDR bool, audioTrackIndex int, subtitleTrackIndex int, profileID string, startOffset float64, prequeueType string) (*HLSSessionResult, error)
	// LinkHLSSessionPrequeue tags a session created by the prequeue worker with
	// its prequeue ID so end-to-end latency can be measured at first frame.
	LinkHLSSessionPrequeue(sessionID, prequeueID string)
}

// HLSSessionResult contains HLS session info
type HLSSessionResult struct {
	SessionID   string
	PlaylistURL string
}

// SubtitlePreExtractor interface for pre-extracting subtitles
type SubtitlePreExtractor interface {
	StartPreExtraction(ctx context.Context, path string, tracks []SubtitleTrackInfo, startOffset float64) map[int]*SubtitleExtractSession
}

// sanitizeLanguageCode strips stray quotes and whitespace from language codes.
func sanitizeLanguageCode(code string) string {
	return trackselect.SanitizeLanguageCode(code)
}

// normalizeSubtitleMode maps legacy subtitle mode values to canonical ones.
func normalizeSubtitleMode(mode string) string {
	return trackselect.NormalizeSubtitleMode(mode)
}

// NewPrequeueHandler creates a new prequeue handler
func NewPrequeueHandler(
	indexerSvc *indexer.Service,
	playbackSvc *playback.Service,
	historySvc *history.Service,
	videoProber VideoProber,
	hlsCreator HLSCreator,
	demoMode bool,
) *PrequeueHandler {
	// 30 minute TTL for prequeue entries (allows time for credits when triggered at 90%)
	store := playback.NewPrequeueStore(30 * time.Minute)

	return &PrequeueHandler{
		releaseContinuity: newReleaseContinuityMemory(),
		store:             store,
		indexerSvc:        indexerSvc,
		playbackSvc:       playbackSvc,
		historySvc:        historySvc,
		videoProber:       videoProber,
		hlsCreator:        hlsCreator,
		failures:          defaultStreamFailureRegistry,
		demoMode:          demoMode,
	}
}

// SetVideoProber sets the video prober for HDR detection
func (h *PrequeueHandler) SetVideoProber(prober VideoProber) {
	h.videoProber = prober
}

// SetHLSCreator sets the HLS creator for HDR content
func (h *PrequeueHandler) SetHLSCreator(creator HLSCreator) {
	h.hlsCreator = creator
}

// SetMetadataProber sets the metadata prober for track selection
func (h *PrequeueHandler) SetMetadataProber(prober VideoMetadataProber) {
	h.metadataProber = prober
}

// SetFullProber sets the combined prober for single ffprobe call
func (h *PrequeueHandler) SetFullProber(prober VideoFullProber) {
	h.fullProber = prober
}

// SetUserSettingsService sets the user settings service for track preferences
func (h *PrequeueHandler) SetUserSettingsService(svc *user_settings.Service) {
	h.userSettingsSvc = svc
}

// SetUsersService enables authenticated profile ownership enforcement.
func (h *PrequeueHandler) SetUsersService(svc prequeueOwnershipService) {
	h.users = svc
}

// SetKidsTitleGate installs the kids-profile title check: a prequeue for a
// title outside a kids profile's limits is refused.
func (h *PrequeueHandler) SetKidsTitleGate(gate func(ctx context.Context, userID string, title models.Title) bool) {
	h.kidsTitleGate = gate
}

// SetContentPreferencesService sets the content preferences service for per-content language preferences
func (h *PrequeueHandler) SetContentPreferencesService(svc *content_preferences.Service) {
	h.contentPreferencesSvc = svc
}

// SetConfigManager sets the config manager for global settings fallback
func (h *PrequeueHandler) SetConfigManager(cfgManager *config.Manager) {
	h.configManager = cfgManager
}

// SetClientSettingsService sets the client settings service for per-device filtering
func (h *PrequeueHandler) SetClientSettingsService(svc ClientSettingsProvider) {
	h.clientSettingsSvc = svc
}

// SetMetadataService sets the metadata service for episode counting
func (h *PrequeueHandler) SetMetadataService(svc SeriesDetailsProvider) {
	h.metadataSvc = svc
}

// SetMovieMetadataService sets the movie metadata service for anime detection
func (h *PrequeueHandler) SetMovieMetadataService(svc MovieDetailsProvider) {
	h.movieMetadataSvc = svc
}

// SetSubtitleExtractor sets the subtitle extractor for pre-extraction
func (h *PrequeueHandler) SetSubtitleExtractor(extractor SubtitlePreExtractor) {
	h.subtitleExtractor = extractor
}

// SetPrewarmService sets the prewarm service for checking pre-warmed entries
func (h *PrequeueHandler) SetPrewarmService(svc PrewarmService) {
	h.prewarmSvc = svc
}

// SetPlaybackLatencyTracker wires click→first-frame instrumentation.
func (h *PrequeueHandler) SetPlaybackLatencyTracker(t *PlaybackLatencyTracker) {
	h.latencyTracker = t
}

func (h *PrequeueHandler) SetBadStreamsService(svc *badstreams.Service) {
	h.badStreamsSvc = svc
}

// GetStore returns the prequeue store for external access (e.g., prewarm service, admin viewer)
func (h *PrequeueHandler) GetStore() *playback.PrequeueStore {
	return h.store
}

// RunWorkerSync runs the prequeue worker synchronously and returns the prequeue ID.
// Used by the prewarm service to pre-resolve continue watching items.
func (h *PrequeueHandler) RunWorkerSync(ctx context.Context, titleID, titleName, imdbID, mediaType string, year int, userID string, targetEpisode *models.EpisodeReference) (string, error) {
	settingsScopeKey := h.prequeueSettingsScopeKey(userID, "", titleID)
	return h.RunWorkerSyncScoped(ctx, titleID, titleName, imdbID, mediaType, year, userID, "", settingsScopeKey, targetEpisode)
}

// RunWorkerSyncScoped runs the prequeue worker synchronously for an explicit settings scope.
func (h *PrequeueHandler) RunWorkerSyncScoped(ctx context.Context, titleID, titleName, imdbID, mediaType string, year int, userID, clientID, settingsScopeKey string, targetEpisode *models.EpisodeReference) (string, error) {
	// A title a local library has is not searched for: playing it opens the
	// file (unless a preset picked for it streams it).
	if h.libraryCopyFor(nil, playback.PrequeueRequest{TitleID: titleID, ImdbID: imdbID, Year: year, UserID: userID}, mediaType, titleName, targetEpisode) != nil &&
		!h.titleHasPresetPick(userID, clientID, titleID, mediaType) {
		return "", errPrewarmLibraryCopy
	}
	// Create prequeue entry with a long TTL (inherits store TTL, prewarm service will extend)
	// Never replace an entry that is still resolving: that is usually the
	// details-page prequeue a client is polling, and replacing it cancels its
	// search and leaves the client polling a deleted ID.
	entry, err := h.store.CreateScopedUnlessInProgress(titleID, titleName, userID, mediaType, year, targetEpisode, "prewarm", settingsScopeKey)
	if err != nil {
		return entry.ID, fmt.Errorf("%w: %s (status=%s)", err, entry.ID, entry.Status)
	}

	// Run worker synchronously (blocking)
	h.runPrequeueWorker(entry.ID, titleID, titleName, imdbID, mediaType, year, userID, clientID, "", nil, targetEpisode, 0, true, prequeueWorkerScheduledPrewarm)

	// Check result
	result, exists := h.store.Get(entry.ID)
	if !exists {
		return "", fmt.Errorf("prequeue entry expired during resolution")
	}
	if result.Status == playback.PrequeueStatusFailed {
		return entry.ID, fmt.Errorf("prequeue failed: %s", result.Error)
	}

	return entry.ID, nil
}

// invalidClientIDs are sentinel values that must never be used as a client ID.
// "unknown" is what react-native-device-info's getUniqueId() returns on
// unsupported platforms (notably web); the rest guard against empty-ish values.
var invalidClientIDs = map[string]struct{}{
	"unknown": {}, "null": {}, "undefined": {}, "0": {},
}

// normalizeClientID trims a candidate client ID and drops sentinel values,
// returning "" when the value should be treated as "no client".
func normalizeClientID(raw string) string {
	id := strings.TrimSpace(raw)
	if _, bad := invalidClientIDs[strings.ToLower(id)]; bad {
		return ""
	}
	return id
}
