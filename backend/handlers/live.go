package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/livelineup"
)

const (
	defaultPlaylistTimeout   = 2 * time.Minute
	defaultStreamOpenTimeout = 15 * time.Second
	defaultMaxPlaylistSize   = 50 * 1024 * 1024 // 50 MiB
	playlistContentTypePlain = "text/plain; charset=utf-8"
	defaultCacheTTL          = 24 * time.Hour
	defaultXtreamCacheTTL    = 30 * time.Minute
	defaultXtreamFailureTTL  = 5 * time.Minute
	xtreamCategoryTimeout    = 10 * time.Second
	cacheDir                 = "cache/live"

	// liveStreamUserAgent is sent on all upstream live stream requests. Some
	// providers redirect .ts requests to tokenized CDN nodes that drop any
	// connection lacking a User-Agent, so this must always be set.
	liveStreamUserAgent = "VLC/3.0.20 LibVLC/3.0.20"

	// liveHLSSegmentMaxRetry is FFmpeg's HLS-demuxer -seg_max_retry for live HLS inputs. The
	// default (0) skips a segment on its first failed fetch; providers that answer the odd
	// segment with 502/503 under load then never get past startup.
	liveHLSSegmentMaxRetry = "3"

	// liveBrowserUserAgent is a fallback for the Xtream metadata API. Some
	// providers whitelist only real browser User-Agents and stall every other
	// request (including VLC) until it times out. When the primary UA fails we
	// retry with this so testing/category fetches still work.
	liveBrowserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
)

// xtreamUserAgents is the ordered list of User-Agents tried when fetching the
// Xtream metadata API: the VLC UA used for stream playback first, then a
// browser UA as a fallback for providers that whitelist only browsers.
var xtreamUserAgents = []string{liveStreamUserAgent, liveBrowserUserAgent}

var liveStreamRequestSequence uint64

// LiveChannel represents a parsed channel from an M3U playlist.
type LiveChannel struct {
	SportsMetadata string `json:"-"` // Provider description used to reject contradictory sports series.
	ID             string `json:"id"`
	Name           string `json:"name"`
	URL            string `json:"url"`
	Logo           string `json:"logo,omitempty"`
	Group          string `json:"group,omitempty"`
	TvgID          string `json:"tvgId,omitempty"`
	TvgName        string `json:"tvgName,omitempty"`
	TvgLanguage    string `json:"tvgLanguage,omitempty"`
	SourceID       string `json:"sourceId,omitempty"`
	SourceName     string `json:"sourceName,omitempty"`
	StreamURL      string `json:"streamUrl,omitempty"`  // Backend-proxied stream URL
	PlaybackID     string `json:"playbackId,omitempty"` // Provider-local ID used for tune-time resolution
	// Number is the provider's channel number (M3U tvg-chno, Xtream num,
	// Stalker number), empty when the source has none.
	Number string `json:"number,omitempty"`
	// Catchup is set when the provider can replay this channel's past programmes.
	Catchup       *LiveCatchup       `json:"catchup,omitempty"`
	catchupSource *liveCatchupSource // server-side only: how to build the archive URL
}

// LiveSourceOption represents a selectable M3U source exposed to clients.
type LiveSourceOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// LiveChannelsResponse is the response for the GetChannels endpoint.
type LiveChannelsResponse struct {
	Channels            []LiveChannel      `json:"channels"`
	TotalBeforeFilter   int                `json:"totalBeforeFilter"`
	Total               int                `json:"total"`
	Offset              int                `json:"offset"`
	Limit               int                `json:"limit"`
	HasMore             bool               `json:"hasMore"`
	AvailableCategories []string           `json:"availableCategories"`
	Sources             []LiveSourceOption `json:"sources,omitempty"`
}

const maxLiveChannelPageSize = 500

const (
	maxLiveChannelsRequestBody = 1 << 20 // 1 MiB
	maxLiveChannelCategories   = 2000
	maxLiveChannelFavoriteIDs  = 10000
	maxLiveChannelFilterBytes  = 512
)

type liveChannelsRequest struct {
	ProfileID     string   `json:"profileId"`
	SourceID      string   `json:"sourceId"`
	SourceIndex   *int     `json:"sourceIndex,omitempty"`
	Offset        *int     `json:"offset,omitempty"`
	Limit         *int     `json:"limit,omitempty"`
	Filter        string   `json:"filter,omitempty"`
	Categories    []string `json:"categories,omitempty"`
	FavoriteIDs   []string `json:"favoriteIds,omitempty"`
	FavoritesOnly bool     `json:"favoritesOnly,omitempty"`
}

func parseLiveChannelPagination(r *http.Request) (offset, limit int, paginated bool, err error) {
	query := r.URL.Query()
	offsetValue, hasOffset := query["offset"]
	limitValue, hasLimit := query["limit"]
	if !hasOffset && !hasLimit {
		return 0, 0, false, nil
	}

	paginated = true
	limit = 250
	if hasOffset {
		offset, err = strconv.Atoi(strings.TrimSpace(offsetValue[len(offsetValue)-1]))
		if err != nil || offset < 0 {
			return 0, 0, false, errors.New("offset must be a non-negative integer")
		}
	}
	if hasLimit {
		limit, err = strconv.Atoi(strings.TrimSpace(limitValue[len(limitValue)-1]))
		if err != nil || limit <= 0 || limit > maxLiveChannelPageSize {
			return 0, 0, false, fmt.Errorf("limit must be between 1 and %d", maxLiveChannelPageSize)
		}
	}
	return offset, limit, true, nil
}

func parseLiveChannelsRequest(w http.ResponseWriter, r *http.Request) (liveChannelsRequest, bool, error) {
	if r.Method != http.MethodPost {
		offset, limit, paginated, err := parseLiveChannelPagination(r)
		if err != nil {
			return liveChannelsRequest{}, false, err
		}
		query := r.URL.Query()
		request := liveChannelsRequest{
			ProfileID:     query.Get("profileId"),
			SourceID:      query.Get("sourceId"),
			Filter:        query.Get("filter"),
			Categories:    query["category"],
			FavoriteIDs:   query["favoriteId"],
			FavoritesOnly: parseOptionalBool(query.Get("favoritesOnly")),
		}
		if raw, ok := query["sourceIndex"]; ok {
			index, err := strconv.Atoi(strings.TrimSpace(raw[len(raw)-1]))
			if err != nil || index < 0 {
				return liveChannelsRequest{}, false, errors.New("sourceIndex must be a non-negative integer")
			}
			request.SourceIndex = &index
		}
		if paginated {
			request.Offset = &offset
			request.Limit = &limit
		}
		return normalizeLiveChannelsRequest(request)
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxLiveChannelsRequestBody)
	decoder := json.NewDecoder(r.Body)
	var request liveChannelsRequest
	if err := decoder.Decode(&request); err != nil {
		return liveChannelsRequest{}, false, fmt.Errorf("invalid JSON request: %w", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return liveChannelsRequest{}, false, err
	}
	return normalizeLiveChannelsRequest(request)
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain one JSON object")
		}
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	return nil
}

func normalizeLiveChannelsRequest(request liveChannelsRequest) (liveChannelsRequest, bool, error) {
	request.ProfileID = strings.TrimSpace(request.ProfileID)
	request.SourceID = strings.TrimSpace(request.SourceID)
	request.Filter = strings.TrimSpace(request.Filter)

	if len(request.Categories) > maxLiveChannelCategories {
		return liveChannelsRequest{}, false, fmt.Errorf("categories must contain at most %d values", maxLiveChannelCategories)
	}
	if len(request.FavoriteIDs) > maxLiveChannelFavoriteIDs {
		return liveChannelsRequest{}, false, fmt.Errorf("favoriteIds must contain at most %d values", maxLiveChannelFavoriteIDs)
	}
	if len(request.Filter) > maxLiveChannelFilterBytes {
		return liveChannelsRequest{}, false, fmt.Errorf("filter must be at most %d bytes", maxLiveChannelFilterBytes)
	}
	request.Categories = normalizedLiveChannelValues(request.Categories)
	request.FavoriteIDs = normalizedLiveChannelValues(request.FavoriteIDs)

	paginated := request.Offset != nil || request.Limit != nil
	if !paginated {
		return request, false, nil
	}
	offset := 0
	limit := 250
	if request.Offset != nil {
		offset = *request.Offset
		if offset < 0 {
			return liveChannelsRequest{}, false, errors.New("offset must be a non-negative integer")
		}
	}
	if request.Limit != nil {
		limit = *request.Limit
		if limit <= 0 || limit > maxLiveChannelPageSize {
			return liveChannelsRequest{}, false, fmt.Errorf("limit must be between 1 and %d", maxLiveChannelPageSize)
		}
	}
	request.Offset = &offset
	request.Limit = &limit
	return request, true, nil
}

func normalizedLiveChannelValues(values []string) []string {
	normalized := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	return normalized
}

func parseOptionalBool(value string) bool {
	parsed, _ := strconv.ParseBool(value)
	return parsed
}

// CategoryInfo represents category metadata.
type CategoryInfo struct {
	Name         string `json:"name"`
	ChannelCount int    `json:"channelCount"`
}

// CategoriesResponse is the response for the GetCategories endpoint.
type CategoriesResponse struct {
	Categories []CategoryInfo `json:"categories"`
}

// XtreamCategory represents a category from the Xtream API.
type XtreamCategory struct {
	CategoryID   string `json:"category_id"`
	CategoryName string `json:"category_name"`
	ParentID     int    `json:"parent_id"`
}

// XtreamStream represents a live stream from the Xtream API.
type XtreamStream struct {
	Num        int    `json:"num"`
	Name       string `json:"name"`
	StreamType string `json:"stream_type"`
	StreamID   int    `json:"stream_id"`
	StreamIcon string `json:"stream_icon"`
	CategoryID string `json:"category_id"`
	EpgID      string `json:"epg_channel_id"`
	// Catch-up: tv_archive 1 when the panel keeps an archive of tv_archive_duration days.
	TVArchive         flexString `json:"tv_archive"`
	TVArchiveDuration flexString `json:"tv_archive_duration"`
}

// Regex for parsing M3U attributes
var attributeRegex = regexp.MustCompile(`([a-zA-Z0-9\-]+)="([^"]*)"`)

// splitM3ULine splits an EXTINF line to separate metadata (duration + attributes)
// from the channel display name.
// M3U format: #EXTINF:duration [key="value" ...],Channel Name
// The channel name starts after the comma that follows the last quoted attribute.
func splitM3ULine(line string) (metadata, name string) {
	// Find the position after the last closing quote of an attribute.
	// Attributes are always key="value", so we look for the last '"' and
	// then find the first comma after it.
	lastQuoteIdx := -1
	for i := len(line) - 1; i >= 0; i-- {
		if line[i] == '"' {
			lastQuoteIdx = i
			break
		}
	}

	// Find the first comma after the last quote (or from start if no quotes)
	searchStart := 0
	if lastQuoteIdx != -1 {
		searchStart = lastQuoteIdx + 1
	}

	commaIdx := -1
	for i := searchStart; i < len(line); i++ {
		if line[i] == ',' {
			commaIdx = i
			break
		}
	}

	if commaIdx == -1 {
		// No comma found after attributes, entire line is metadata
		return line, ""
	}

	return line[:commaIdx], line[commaIdx+1:]
}

// LiveUserSettingsProvider is the minimal interface for looking up per-profile settings.
type LiveUserSettingsProvider interface {
	Get(userID string) (*models.UserSettings, error)
}

type LiveEPGNowPlayingProvider interface {
	GetNowPlaying(channelIDs []string, timeOffset ...time.Duration) []models.EPGNowPlaying
}

type xtreamChannelsCacheEntry struct {
	channels   []LiveChannel
	expiresAt  time.Time
	retryAfter time.Time
	lastErr    error
}

type xtreamChannelsFetch struct {
	done     chan struct{}
	channels []LiveChannel
	err      error
}

// LiveHandler proxies remote M3U playlists through the backend and can transmux
// individual live channel streams into browser-friendly MP4 fragments.
type LiveHandler struct {
	catchupGrants      catchupGrants
	parsedPlaylists    parsedPlaylistCache
	discoveryOnce      sync.Once
	discovery          *liveDiscovery
	client             *http.Client
	maxSize            int64
	transmuxEnabled    bool
	ffmpegPath         string
	cacheTTL           time.Duration
	cacheMu            sync.RWMutex
	probeSizeMB        int  // FFmpeg probesize in MB (0 = default)
	analyzeDurationSec int  // FFmpeg analyzeduration in seconds (0 = default)
	lowLatency         bool // Enable low-latency mode
	cfgManager         *config.Manager
	userSettingsSvc    LiveUserSettingsProvider
	usersSvc           UsersProvider
	hlsManager         *HLSManager
	epgService         LiveEPGNowPlayingProvider
	// lineups holds the per-server, per-household and per-profile lineup
	// (shown categories and channels, names, order); nil serves provider lists.
	lineups *livelineup.Service

	stremioMu    sync.Mutex
	stremioCache map[string]stremioChannelsCacheEntry
	// stremioEvents holds match start times from Stremio sports addons.
	stremioEvents stremioEventIndex

	xtreamMu       sync.Mutex
	xtreamCache    map[string]xtreamChannelsCacheEntry
	xtreamInFlight map[string]*xtreamChannelsFetch
}

// SetEPGService enables pre-pagination channel filtering by current and next
// programme title in addition to channel name.
func (h *LiveHandler) SetEPGService(service LiveEPGNowPlayingProvider) {
	h.epgService = service
}

// SetHLSManager lets direct streams count the HLS sessions against provider limits.
func (h *LiveHandler) SetHLSManager(manager *HLSManager) {
	h.hlsManager = manager
}

func (h *LiveHandler) SetUsersService(service UsersProvider) {
	h.usersSvc = service
}

// NewLiveHandler creates a handler capable of fetching remote playlists.
// The provided client may be nil, in which case a client with sensible
// defaults will be created. cacheTTLHours specifies how long to cache playlists.
func NewLiveHandler(client *http.Client, transmuxEnabled bool, ffmpegPath string, cacheTTLHours int, probeSizeMB int, analyzeDurationSec int, lowLatency bool, cfgManager *config.Manager, userSettingsSvc LiveUserSettingsProvider) *LiveHandler {
	// Source settings can change while this client is alive. Resolve the policy
	// for each new connection and redirect instead of retaining startup origins.
	policyProvider := func() requestsecurity.RestrictedHostPolicy {
		return configuredProfileLiveHostPolicy(cfgManager, userSettingsSvc)
	}
	if client == nil {
		client = requestsecurity.NewSafeHTTPClientWithPolicyProvider(defaultPlaylistTimeout, 10, policyProvider)
	} else {
		client = secureLiveRedirectsWithPolicyProvider(client, policyProvider)
	}

	// Ensure cache directory exists
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		log.Printf("[live] failed to create cache directory: %v", err)
	}

	cacheTTL := defaultCacheTTL
	if cacheTTLHours > 0 {
		cacheTTL = time.Duration(cacheTTLHours) * time.Hour
	}

	return &LiveHandler{
		client:             client,
		maxSize:            defaultMaxPlaylistSize,
		transmuxEnabled:    transmuxEnabled,
		ffmpegPath:         strings.TrimSpace(ffmpegPath),
		cacheTTL:           cacheTTL,
		probeSizeMB:        probeSizeMB,
		analyzeDurationSec: analyzeDurationSec,
		lowLatency:         lowLatency,
		cfgManager:         cfgManager,
		userSettingsSvc:    userSettingsSvc,
		stremioCache:       make(map[string]stremioChannelsCacheEntry),
		xtreamCache:        make(map[string]xtreamChannelsCacheEntry),
		xtreamInFlight:     make(map[string]*xtreamChannelsFetch),
	}
}
