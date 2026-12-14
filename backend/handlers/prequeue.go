package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/internal/mediaidentity"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/badstreams"
	content_preferences "novastream/services/content_preferences"
	"novastream/services/debrid"
	"novastream/services/history"
	"novastream/services/indexer"
	"novastream/services/playback"
	"novastream/services/trackselect"
	user_settings "novastream/services/user_settings"
)

var seriesDisplayLabelRE = regexp.MustCompile(`(?i)\s*[•·]\s*S\d{1,4}E\d{1,5}\b.*$`)

const prequeueResolutionWorkerJoinTimeout = 5 * time.Second

// SeriesDetailsProvider provides series metadata for episode counting
type SeriesDetailsProvider interface {
	SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
}

// MovieDetailsProvider provides movie metadata for anime detection
type MovieDetailsProvider interface {
	MovieInfo(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
}

// PrewarmService interface for checking pre-warmed entries and adopting ad-hoc prequeues
type PrewarmService interface {
	GetWarm(titleID, userID string) *playback.WarmRef
	GetWarmScoped(titleID, userID, settingsScopeKey string) *playback.WarmRef
	AdoptEntry(prequeueID string)
	UpdateFromPrequeue(prequeueID string)
	InvalidatePrequeue(prequeueID string)
}

type prequeueOwnershipService interface {
	BelongsToAccount(profileID, accountID string) bool
}

// prequeuePlaybackService is the subset of playback.Service the prequeue
// resolution phase depends on, so tests can substitute a controllable fake.
type prequeuePlaybackService interface {
	Resolve(ctx context.Context, candidate models.NZBResult) (*models.PlaybackResolution, error)
	QueueStatus(ctx context.Context, queueID int64) (*models.PlaybackResolution, error)
	PrepareTorrentCandidates(ctx context.Context, candidates []models.NZBResult) []models.NZBResult
}

// PrequeueHandler handles prequeue requests for pre-loading playback streams
type PrequeueHandler struct {
	store                 *playback.PrequeueStore
	indexerSvc            *indexer.Service
	playbackSvc           prequeuePlaybackService
	historySvc            *history.Service
	videoProber           VideoProber
	hlsCreator            HLSCreator
	metadataProber        VideoMetadataProber
	fullProber            VideoFullProber // Combined prober for single ffprobe call
	userSettingsSvc       *user_settings.Service
	contentPreferencesSvc *content_preferences.Service
	defaultQualityPreset  DefaultQualityPresetFunc
	titlePresets          TitlePresetMemory
	// libraryCopies finds a title's file in the profile's local libraries.
	libraryCopies LibraryCopyFinder
	// titlePresetPicks orders the remembers of picked presets: each pick
	// gets the next number per profile, device and title, and only the
	// latest pick is written (two quick picks run concurrently).
	titlePresetPicks     titlePresetPickOrder
	clientSettingsSvc    ClientSettingsProvider
	configManager        *config.Manager
	metadataSvc          SeriesDetailsProvider // For episode counting
	kidsTitleGate        func(context.Context, string, models.Title) bool
	movieMetadataSvc     MovieDetailsProvider // For movie anime detection
	subtitleExtractor    SubtitlePreExtractor // For pre-extracting subtitles
	prewarmSvc           PrewarmService       // For checking pre-warmed entries
	latencyTracker       *PlaybackLatencyTracker
	releaseContinuity    *releaseContinuityMemory
	failures             *streamFailureRegistry
	badStreamsSvc        *badstreams.Service
	externalURLValidator func(context.Context, string) error
	users                prequeueOwnershipService
	demoMode             bool
}

func (h *PrequeueHandler) canAccessUser(r *http.Request, userID string) bool {
	if h.users == nil || auth.IsMaster(r) {
		return true
	}
	accountID := auth.GetAccountID(r)
	return accountID != "" && h.users.BelongsToAccount(userID, accountID)
}

func (h *PrequeueHandler) authorizeEntry(w http.ResponseWriter, r *http.Request, entry *playback.PrequeueEntry) bool {
	if entry != nil && h.canAccessUser(r, entry.UserID) {
		return true
	}
	http.Error(w, "prequeue not found or expired", http.StatusNotFound)
	return false
}

func hasReusablePreparation(entry *playback.PrequeueEntry) bool {
	if entry == nil {
		return false
	}
	// Entries persisted before the complete DOVI record was stored can still have
	// HasDolbyVision/profile populated. Reusing one would let fast-start open the
	// stream without the decoder configuration needed to create a DV format
	// description, so force a fresh probe to backfill the record.
	if entry.HasDolbyVision &&
		(entry.DolbyVisionConfiguration == nil ||
			strings.TrimSpace(entry.DolbyVisionConfiguration.PixelFormat) == "") {
		return false
	}
	return entry.MigrationAdopted || len(entry.AudioTracks) > 0 || len(entry.SubtitleTracks) > 0
}

func prequeueEpisodeMatches(requested, existing *models.EpisodeReference) bool {
	return playback.EpisodeReferencesMatch(requested, existing)
}

// canonicalPrequeueTitleID normalizes a client-supplied title ID to its canonical
// provider form using the accompanying external IDs, so the same title opened from
// different shelves (which hand us different ID forms) maps to one prequeue store key.
// Falls back to the original ID when no canonical form can be derived.
func canonicalPrequeueTitleID(mediaType, titleID, imdbID, tmdbID, tvdbID string) string {
	canonical := mediaidentity.CanonicalTitleID(mediaType, titleID, map[string]string{
		"imdb": imdbID,
		"tmdb": tmdbID,
		"tvdb": tvdbID,
	})
	if canonical == "" {
		return titleID
	}
	return canonical
}

func isPrequeueInProgress(status playback.PrequeueStatus) bool {
	return playback.IsPrequeueInProgress(status)
}

func isExternalStreamPath(path string) bool {
	return strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://")
}

func shouldForceReresolveForStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	default:
		return false
	}
}

func normalizeUnknownTrackPolicy(policy string) string {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "audio", "subtitles", "both":
		return strings.ToLower(strings.TrimSpace(policy))
	default:
		return "none"
	}
}

func unknownTrackPolicyNeedsProbe(policy string) bool {
	return normalizeUnknownTrackPolicy(policy) != "none"
}

func isM2TSStreamPath(streamPath string) bool {
	trimmed := strings.TrimSpace(streamPath)
	if trimmed == "" {
		return false
	}
	if value, _, ok := strings.Cut(trimmed, "?"); ok {
		trimmed = value
	}
	if value, _, ok := strings.Cut(trimmed, "#"); ok {
		trimmed = value
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimRight(trimmed, "/")), ".m2ts")
}

func trackTextKnown(language, title string) bool {
	return strings.TrimSpace(language) != "" || strings.TrimSpace(title) != ""
}

func hasKnownAudioTrack(streams []AudioStreamInfo) bool {
	if len(streams) == 0 {
		return true
	}
	for _, stream := range streams {
		if trackTextKnown(stream.Language, stream.Title) {
			return true
		}
	}
	return false
}

func hasKnownSubtitleTrack(streams []SubtitleStreamInfo) bool {
	if len(streams) == 0 {
		return true
	}
	for _, stream := range streams {
		if trackTextKnown(stream.Language, stream.Title) {
			return true
		}
	}
	return false
}

func unknownTrackPolicyRejects(policy string, audioStreams []AudioStreamInfo, subtitleStreams []SubtitleStreamInfo) (bool, string) {
	switch normalizeUnknownTrackPolicy(policy) {
	case "audio":
		if !hasKnownAudioTrack(audioStreams) {
			return true, "audio tracks have unknown language metadata"
		}
	case "subtitles":
		if !hasKnownSubtitleTrack(subtitleStreams) {
			return true, "subtitle tracks have unknown language metadata"
		}
	case "both":
		audioUnknown := !hasKnownAudioTrack(audioStreams)
		subtitleUnknown := !hasKnownSubtitleTrack(subtitleStreams)
		switch {
		case audioUnknown && subtitleUnknown:
			return true, "audio and subtitle tracks have unknown language metadata"
		case audioUnknown:
			return true, "audio tracks have unknown language metadata"
		case subtitleUnknown:
			return true, "subtitle tracks have unknown language metadata"
		}
	}
	return false, ""
}

func normalizeAllowedTrackLanguages(languages []string) []string {
	return trackselect.NormalizeAllowedLanguages(languages)
}

func copyOptionalStringSlice(values *[]string) []string {
	if values == nil {
		return nil
	}
	return append([]string(nil), (*values)...)
}

func findAllowedAudioTrack(streams []AudioStreamInfo, allowedLanguages []string, preferredLanguage string) int {
	return trackselect.FindAllowedAudioTrack(streams, allowedLanguages, preferredLanguage)
}

func defaultExternalURLValidator(ctx context.Context, streamURL string) error {
	return validateExternalStreamURL(ctx, streamURL, nil, nil)
}

// ValidateExternalURL validates a cached stream URL using the same network
// policy and credentials as playback: explicitly configured private provider
// hosts are allowed, and external Usenet engine WebDAV URLs carry the engine's
// Basic auth (without it every engine answers 401 and each ready prequeue was
// discarded as stale).
func (h *PrequeueHandler) ValidateExternalURL(ctx context.Context, streamURL string) error {
	var authorize func(*http.Request)
	if h.configManager != nil {
		cfg := h.configManager
		authorize = func(req *http.Request) { applyExternalUsenetWebDAVAuthFromConfig(cfg, req) }
	}
	return validateExternalStreamURL(ctx, streamURL, configuredProviderHostPolicy(h.configManager), authorize)
}

func validateExternalStreamURL(ctx context.Context, streamURL string, allowRestricted requestsecurity.RestrictedHostPolicy, authorize func(*http.Request)) error {
	if err := requestsecurity.ValidateOutboundURL(ctx, streamURL, allowRestricted); err != nil {
		return err
	}
	client := requestsecurity.NewSafeHTTPClient(5*time.Second, 5, allowRestricted)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, streamURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mediastorm/1.0)")
	if authorize != nil {
		authorize(req)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	finalURL := resp.Request.URL.String()
	_ = resp.Body.Close()

	if debrid.IsKnownPlaceholderURL(finalURL) {
		return fmt.Errorf("external stream redirected to unavailable-content placeholder")
	}
	if shouldForceReresolveForStatus(resp.StatusCode) {
		return fmt.Errorf("external stream validation returned %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed &&
		!isElfHostedStreamURL(streamURL) &&
		!isElfHostedStreamURL(finalURL) {
		return nil
	}

	rangeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return err
	}
	rangeReq.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mediastorm/1.0)")
	rangeReq.Header.Set("Range", "bytes=0-4095")
	rangeReq.Header.Set("Accept-Encoding", "identity")
	if authorize != nil {
		authorize(rangeReq)
	}

	rangeResp, err := client.Do(rangeReq)
	if err != nil {
		return err
	}
	defer rangeResp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(rangeResp.Body, 4096))
	if err != nil {
		return err
	}
	if debrid.IsKnownPlaceholderResponse(rangeResp.Request.URL.String(), body) {
		return fmt.Errorf("external stream returned unavailable-content placeholder")
	}
	if shouldForceReresolveForStatus(rangeResp.StatusCode) {
		return fmt.Errorf("external stream validation returned %d", rangeResp.StatusCode)
	}

	return nil
}

func isElfHostedStreamURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "elfhosted.com" || strings.HasSuffix(host, ".elfhosted.com")
}

func (h *PrequeueHandler) validateReadyEntryForReuse(ctx context.Context, entry *playback.PrequeueEntry) error {
	if entry == nil || !isExternalStreamPath(entry.StreamPath) {
		return nil
	}

	validator := h.externalURLValidator
	if validator == nil {
		validator = h.ValidateExternalURL
	}

	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return validator(checkCtx, entry.StreamPath)
}

// ClientSettingsProvider interface for accessing per-(device, person) filter settings
type ClientSettingsProvider interface {
	Get(clientID, userID string) (*models.ClientFilterSettings, error)
}

type prequeueScopePlayback struct {
	PreferredAudioLanguage     string   `json:"preferredAudioLanguage,omitempty"`
	PreferredSubtitleLanguage  string   `json:"preferredSubtitleLanguage,omitempty"`
	AllowedTrackLanguages      []string `json:"allowedTrackLanguages,omitempty"`
	PreferredSubtitleMode      string   `json:"preferredSubtitleMode,omitempty"`
	ForceAACTranscoding        bool     `json:"forceAacTranscoding,omitempty"`
	IgnoreDVCompatibilityCheck *bool    `json:"ignoreDolbyVisionCompatibilityCheck,omitempty"`
	MaxResultsPerResolution    *int     `json:"maxResultsPerResolution,omitempty"`
}

type prequeueScopeSignature struct {
	Filtering          models.FilterSettings            `json:"filtering"`
	AnimeFiltering     models.AnimeFilteringSettings    `json:"animeFiltering"`
	Ranking            *models.UserRankingSettings      `json:"ranking,omitempty"`
	ClientRanking      *[]models.ClientRankingCriterion `json:"clientRanking,omitempty"`
	NewestReleaseFirst bool                             `json:"newestReleaseFirst,omitempty"`
	PreferSameRelease  bool                             `json:"preferSameRelease,omitempty"`
	Playback           prequeueScopePlayback            `json:"playback"`
	ContentPreference  *models.ContentPreference        `json:"contentPreference,omitempty"`
	// TitlePreset is the preset remembered for the title on this device.
	TitlePreset string `json:"titlePreset,omitempty"`
	// QualityPresets are the profile's and device's preset choices; the
	// server's selection is the same for everyone.
	QualityPresets *prequeueScopePresets `json:"qualityPresets,omitempty"`
}

type prequeueScopePresets struct {
	Movie       *string `json:"movie,omitempty"`
	Series      *string `json:"series,omitempty"`
	AnimeMovie  *string `json:"animeMovie,omitempty"`
	AnimeSeries *string `json:"animeSeries,omitempty"`
}

// withPresets lays non-nil choices over the current ones.
func (p *prequeueScopePresets) withPresets(movie, series, animeMovie, animeSeries *string) *prequeueScopePresets {
	if movie == nil && series == nil && animeMovie == nil && animeSeries == nil {
		return p
	}
	var next prequeueScopePresets
	if p != nil {
		next = *p
	}
	if movie != nil {
		next.Movie = movie
	}
	if series != nil {
		next.Series = series
	}
	if animeMovie != nil {
		next.AnimeMovie = animeMovie
	}
	if animeSeries != nil {
		next.AnimeSeries = animeSeries
	}
	return &next
}

func configFilterToUserFilter(f config.FilterSettings) models.FilterSettings {
	return models.FilterSettings{
		MaxSizeMovieGB:                         models.FloatPtr(f.MaxSizeMovieGB),
		MaxSizeEpisodeGB:                       models.FloatPtr(f.MaxSizeEpisodeGB),
		MaxResolution:                          models.StringPtr(f.MaxResolution),
		HDRDVPolicy:                            models.HDRDVPolicy(f.HDRDVPolicy),
		RequiredTerms:                          append([]string(nil), f.RequiredTerms...),
		FilterOutTerms:                         append([]string(nil), f.FilterOutTerms...),
		PreferredTerms:                         append([]string(nil), f.PreferredTerms...),
		NonPreferredTerms:                      append([]string(nil), f.NonPreferredTerms...),
		DownloadPreferredTerms:                 append([]string(nil), f.DownloadPreferredTerms...),
		PreferredScraper:                       models.StringPtr(f.PreferredScraper),
		ServicePriority:                        models.StringPtr(string(f.ServicePriority)),
		UnknownTrackPolicy:                     string(f.UnknownTrackPolicy),
		AdaptivePlaybackEnabled:                models.BoolPtr(f.AdaptivePlaybackEnabled),
		AdaptiveTargetBufferFactor:             models.FloatPtr(f.AdaptiveTargetBufferFactor),
		RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(f.RealDebridRestrictedTermsFilterEnabled),
	}
}

func configAnimeToUserAnime(a config.AnimeFilteringSettings) models.AnimeFilteringSettings {
	return models.AnimeFilteringSettings{
		AnimeLanguageEnabled:   models.BoolPtr(a.AnimeLanguageEnabled),
		AnimePreferredLanguage: models.StringPtr(a.AnimePreferredLanguage),
	}
}

// errNoSearchCandidates signals that the resolution phase received no
// candidates at all (the stream exhausted empty). The worker maps it to the
// user-facing "no results found" / "all search sources failed" messages.
var errNoSearchCandidates = errors.New("no candidates to resolve")
