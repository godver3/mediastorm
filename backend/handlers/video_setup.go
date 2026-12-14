package handlers

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/credits"
	"novastream/services/libraryaccess"
	"novastream/services/playback"
	"novastream/services/streaming"
)

// setTotal records the full file length for a path. First writer wins; the
// value is immutable for a given file so later callers cannot regress it.
func (c *rangeBlockCache) setTotal(path string, total int64) {
	if total <= 0 {
		return
	}
	c.totalMu.Lock()
	defer c.totalMu.Unlock()
	if c.totals == nil {
		c.totals = make(map[string]int64)
	}
	if _, ok := c.totals[path]; !ok {
		c.totals[path] = total
	}
}

// total returns the known full file length, or 0 when it has not been learned.
func (c *rangeBlockCache) total(path string) int64 {
	c.totalMu.RLock()
	defer c.totalMu.RUnlock()
	return c.totals[path]
}

// contentRangeValue formats a Content-Range for a partial response, naming the
// real instance length when known and falling back to "*" only when it is not.
func (c *rangeBlockCache) contentRangeValue(path string, start, end int64) string {
	if total := c.total(path); total > 0 {
		return fmt.Sprintf("bytes %d-%d/%d", start, end, total)
	}
	return fmt.Sprintf("bytes %d-%d/*", start, end)
}

// parseContentRangeTotal extracts the instance length from an upstream
// "bytes START-END/TOTAL" header. Returns 0 when the total is absent or "*".
func parseContentRangeTotal(value string) int64 {
	slash := strings.LastIndexByte(value, '/')
	if slash < 0 {
		return 0
	}
	total, err := strconv.ParseInt(strings.TrimSpace(value[slash+1:]), 10, 64)
	if err != nil || total <= 0 {
		return 0
	}
	return total
}

// parseContentRangeStart lives in stream_pool.go (shared handlers package helper).

func (c *rangeBlockCache) get(path string, start, end int64) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocks == nil {
		return nil, false
	}
	now := time.Now()
	blocks := c.blocks[path]
	for _, b := range blocks {
		if now.After(b.expiry) {
			continue
		}
		blockEnd := b.offset + int64(len(b.data))
		if start >= b.offset && end <= blockEnd {
			s := start - b.offset
			e := end - b.offset
			return b.data[s:e], true
		}
	}
	return nil, false
}

// tryStartFetch attempts to claim ownership of a fetch for the given path+offset.
// Returns true if this caller should perform the fetch (and must call finishFetch when done).
// Returns false if another goroutine is already fetching this window — caller should wait
// on the returned channel, then re-check the cache.
func (c *rangeBlockCache) tryStartFetch(path string, fetchStart int64) (bool, chan struct{}) {
	key := fmt.Sprintf("%s:%d", path, fetchStart)
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	if c.inFlight == nil {
		c.inFlight = make(map[string]chan struct{})
	}
	if ch, ok := c.inFlight[key]; ok {
		return false, ch
	}
	ch := make(chan struct{})
	c.inFlight[key] = ch
	return true, ch
}

// finishFetch signals all waiters that the fetch for path+offset is complete.
func (c *rangeBlockCache) finishFetch(path string, fetchStart int64) {
	key := fmt.Sprintf("%s:%d", path, fetchStart)
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	if ch, ok := c.inFlight[key]; ok {
		close(ch)
		delete(c.inFlight, key)
	}
}

func (c *rangeBlockCache) put(path string, offset int64, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocks == nil {
		c.blocks = make(map[string][]rangeCacheBlock)
	}
	// Evict expired blocks
	now := time.Now()
	blocks := c.blocks[path]
	live := blocks[:0]
	for _, b := range blocks {
		if !now.After(b.expiry) {
			live = append(live, b)
		}
	}
	// Add new block (evict oldest if at capacity)
	if len(live) >= rangeCacheMaxBlocks {
		live = live[1:]
	}
	buf := make([]byte, len(data))
	copy(buf, data)
	c.blocks[path] = append(live, rangeCacheBlock{
		offset: offset,
		data:   buf,
		expiry: now.Add(rangeCacheTTL),
	})
}

// UserSettingsProvider interface for accessing user settings
type UserSettingsProvider interface {
	Get(userID string) (*models.UserSettings, error)
}

// ConfigProvider interface for accessing global config
type ConfigProvider interface {
	Load() (config.Settings, error)
}

// NewVideoHandler creates a new video handler without an attached provider.
func NewVideoHandler(transmuxEnabled bool, ffmpegPath, ffprobePath string) *VideoHandler {
	return newVideoHandler(transmuxEnabled, ffmpegPath, ffprobePath, "", nil)
}

// NewVideoHandlerWithProvider creates a handler that prefers the provided stream source.
func NewVideoHandlerWithProvider(transmuxEnabled bool, ffmpegPath, ffprobePath, hlsTempDir string, provider streaming.Provider) *VideoHandler {
	return newVideoHandler(transmuxEnabled, ffmpegPath, ffprobePath, hlsTempDir, provider)
}

func newVideoHandler(transmuxEnabled bool, ffmpegPath, ffprobePath, hlsTempDir string, provider streaming.Provider) *VideoHandler {
	resolvedFFmpeg := strings.TrimSpace(ffmpegPath)
	if resolvedFFmpeg == "" {
		resolvedFFmpeg = "ffmpeg"
	}

	if transmuxEnabled {
		if path, err := exec.LookPath(resolvedFFmpeg); err == nil {
			resolvedFFmpeg = path
		} else {
			log.Printf("[video] disabling transmux: unable to locate ffmpeg at %q: %v", resolvedFFmpeg, err)
			transmuxEnabled = false
		}
	}

	resolvedFFprobe := strings.TrimSpace(ffprobePath)
	if resolvedFFprobe == "" {
		resolvedFFprobe = "ffprobe"
	}

	if path, err := exec.LookPath(resolvedFFprobe); err == nil {
		resolvedFFprobe = path
	} else {
		log.Printf("[video] warning: ffprobe unavailable at %q: %v", resolvedFFprobe, err)
		resolvedFFprobe = ""
	}

	// Initialize HLS manager if transmux is enabled
	var hlsMgr *HLSManager
	if transmuxEnabled {
		hlsMgr = NewHLSManager(hlsTempDir, resolvedFFmpeg, resolvedFFprobe, provider)
		log.Printf("[video] initialized HLS manager for Dolby Vision streaming (temp dir: %s)", hlsMgr.baseDir)
	}

	// Initialize subtitle extraction manager
	var subtitleMgr *SubtitleExtractManager
	if resolvedFFmpeg != "" && resolvedFFprobe != "" && provider != nil {
		subtitleBaseDir := filepath.Join(os.TempDir(), "strmr-subtitles")
		subtitleMgr = NewSubtitleExtractManager(subtitleBaseDir, resolvedFFmpeg, resolvedFFprobe, provider)
		log.Printf("[video] initialized subtitle extraction manager (base dir: %s)", subtitleBaseDir)
	}

	h := &VideoHandler{
		transmux:               transmuxEnabled,
		ffmpegPath:             resolvedFFmpeg,
		ffprobePath:            resolvedFFprobe,
		streamer:               provider,
		hlsManager:             hlsMgr,
		failures:               defaultStreamFailureRegistry,
		subtitleExtractManager: subtitleMgr,
		metadataCache:          make(map[string]*cachedMetadataEntry),
		streamPool:             newStreamPool(defaultStreamFailureRegistry),
		externalRedirects:      make(map[string]cachedExternalRedirect),
		liveDirectTargets:      make(map[string]*liveDirectTarget),
	}
	h.externalProxyHTTPClient = requestsecurity.NewSafeHTTPClientWithPolicyProvider(
		0,
		10,
		func() requestsecurity.RestrictedHostPolicy {
			return h.configuredExternalHostPolicy()
		},
	)
	if resolvedFFmpeg != "" {
		h.thumbnailManager = NewThumbnailManager(filepath.Join(os.TempDir(), "strmr-thumbnails"), resolvedFFmpeg)
	}
	if hlsMgr != nil {
		hlsMgr.onFailedPath = h.invalidatePrequeuesForFailedPath
	}

	// Start background cleanup for metadata cache
	go h.runMetadataCacheCleanup()

	return h
}

func (h *VideoHandler) cachedExternalRedirectURL(origin string) (string, bool) {
	h.externalRedirectMu.Lock()
	defer h.externalRedirectMu.Unlock()
	entry, ok := h.externalRedirects[origin]
	if !ok {
		return origin, false
	}
	if time.Now().After(entry.expiry) {
		delete(h.externalRedirects, origin)
		return origin, false
	}
	return entry.url, true
}

func (h *VideoHandler) rememberExternalRedirect(origin, final string) {
	if origin == "" || final == "" || origin == final {
		return
	}
	h.externalRedirectMu.Lock()
	h.externalRedirects[origin] = cachedExternalRedirect{
		url:    final,
		expiry: time.Now().Add(externalRedirectCacheTTL),
	}
	h.externalRedirectMu.Unlock()
}

func (h *VideoHandler) forgetExternalRedirect(origin string) {
	h.externalRedirectMu.Lock()
	delete(h.externalRedirects, origin)
	h.externalRedirectMu.Unlock()
}

// SetUserSettingsService sets the user settings service for policy checks
func (h *VideoHandler) SetUserSettingsService(svc UserSettingsProvider) {
	h.userSettingsSvc = svc
}

// SetConfigManager sets the config manager for global settings fallback
func (h *VideoHandler) SetConfigManager(cfgManager ConfigProvider) {
	h.configManager = cfgManager
	if h.hlsManager != nil {
		h.hlsManager.SetConfigManager(cfgManager)
	}
}

func (h *VideoHandler) SetLiveChannelProvider(provider LiveChannelProvider) {
	h.liveChannels = provider
}

// SetClientSettingsService sets the client settings service for per-device policy checks
func (h *VideoHandler) SetClientSettingsService(svc ClientSettingsProvider) {
	h.clientSettingsSvc = svc
}

// SetUsersService sets the users service for resolving profile → account.
func (h *VideoHandler) SetUsersService(svc UsersProvider) {
	h.usersSvc = svc
}

// SetAccountsService sets the accounts service for looking up stream limits.
func (h *VideoHandler) SetAccountsService(svc AccountsProvider) {
	h.accountsSvc = svc
}

func (h *VideoHandler) SetLibraryAccessService(svc *libraryaccess.Service) {
	h.libraryAccess = svc
}

func (h *VideoHandler) requireLibraryStreamAccess(w http.ResponseWriter, r *http.Request, streamPath string) bool {
	if h.libraryAccess == nil {
		return true
	}
	accountID := auth.GetAccountID(r)
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if profileID == "" {
		profileID = strings.TrimSpace(r.URL.Query().Get("userId"))
	}
	if profileID != "" {
		if h.usersSvc == nil {
			http.Error(w, "stream not found", http.StatusNotFound)
			return false
		}
		profile, ok := h.usersSvc.Get(profileID)
		if !ok || profile.AccountID != accountID {
			http.Error(w, "stream not found", http.StatusNotFound)
			return false
		}
	}
	recognized, allowed, err := h.libraryAccess.CanAccessStream(r.Context(), streamPath, accountID, profileID, auth.IsMaster(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	if recognized && !allowed {
		http.Error(w, "stream not found", http.StatusNotFound)
		return false
	}
	return true
}

// SetPrequeueStore lets playback failures invalidate ready prequeue entries.
func (h *VideoHandler) SetPrequeueStore(store *playback.PrequeueStore) {
	h.prequeueStore = store
}

// SetPrewarmService lets playback failures put warm entries into retry backoff.
func (h *VideoHandler) SetPrewarmService(svc PrewarmService) {
	h.prewarmSvc = svc
}

// LinkHLSSessionPrequeue tags a session created by the prequeue worker with
// its prequeue ID so click→first-frame latency can be measured end to end.
func (h *VideoHandler) LinkHLSSessionPrequeue(sessionID, prequeueID string) {
	if h == nil || h.hlsManager == nil || prequeueID == "" {
		return
	}
	h.hlsManager.SetSessionPrequeue(sessionID, prequeueID, "", "")
}

// linkPreparedSessionToPrequeue correlates an ad-hoc HLS start (POST
// /video/hls/start) back to the ready prequeue entry whose stream it opened,
// carrying service metadata forward for latency reporting.
func (h *VideoHandler) linkPreparedSessionToPrequeue(sessionID, cleanPath string) {
	if h == nil || h.hlsManager == nil || h.prequeueStore == nil {
		return
	}
	entry, ok := h.prequeueStore.FindReadyByStreamPath(cleanPath)
	if !ok || entry == nil {
		return
	}
	serviceType := entry.ServiceType
	if serviceType == "" {
		p := strings.ToLower(strings.TrimSpace(entry.StreamPath))
		if strings.HasPrefix(p, "/debrid/") {
			serviceType = "debrid"
		} else if p != "" {
			serviceType = "usenet"
		}
	}
	provider := entry.DebridProvider
	if serviceType == "usenet" && provider == "" && entry.SelectedResult != nil {
		provider = entry.SelectedResult.Indexer
	}
	h.hlsManager.SetSessionPrequeue(sessionID, entry.ID, serviceType, provider)
}

func (h *VideoHandler) invalidatePrequeuesForFailedPath(streamPath string) {
	if h == nil || h.prequeueStore == nil {
		return
	}
	for _, removed := range h.prequeueStore.DeleteByStreamPath(streamPath) {
		log.Printf("[video] Removed failed prequeue %s for title=%s user=%s path=%q",
			removed.ID, removed.TitleID, removed.UserID, removed.StreamPath)
		if h.prewarmSvc != nil {
			h.prewarmSvc.InvalidatePrequeue(removed.ID)
		}
	}
}

// SetCreditsDetector sets the credits detection service.
func (h *VideoHandler) SetCreditsDetector(d *credits.Detector) {
	h.creditsDetector = d
}

// SetThumbnailCacheDir moves the preview thumbnail cache under the configured app cache directory.
func (h *VideoHandler) SetThumbnailCacheDir(baseDir string) {
	if strings.TrimSpace(baseDir) == "" || h.ffmpegPath == "" {
		return
	}
	h.thumbnailManager = NewThumbnailManager(filepath.Join(baseDir, "thumbnails"), h.ffmpegPath)
	h.thumbnailManager.sourceBridge.streamer = h.streamer
}
