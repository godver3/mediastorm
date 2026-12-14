package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/internal/streamheaders"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/streaming"
	"novastream/utils"
)

// SetSessionPrequeue links an HLS session back to the prequeue request that
// produced it so first-frame latency can be measured end to end.
func (m *HLSManager) SetSessionPrequeue(sessionID, prequeueID, serviceType, serviceProvider string) {
	if m == nil || prequeueID == "" {
		return
	}
	session, ok := m.GetSession(sessionID)
	if !ok {
		return
	}
	session.mu.Lock()
	session.PrequeueID = prequeueID
	if serviceType != "" {
		session.ServiceType = serviceType
	}
	if serviceProvider != "" {
		session.ServiceProvider = serviceProvider
	}
	session.mu.Unlock()
}

// UpdateSharePlaybackProgress records live dashboard-only progress for
// share-link HLS sessions without persisting anything to watch history.
func (m *HLSManager) UpdateSharePlaybackProgress(sessionID, profileID, profileName string, update models.PlaybackProgressUpdate) int {
	if m == nil {
		return 0
	}

	percent := update.PercentWatched
	if percent <= 0 && update.Duration > 0 {
		percent = (update.Position / update.Duration) * 100
	}
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	when := update.Timestamp
	if when.IsZero() {
		when = time.Now()
	}

	target := streamMediaIdentity(StreamMediaMetadata{
		MediaType:     update.MediaType,
		ItemID:        update.ItemID,
		SeasonNumber:  update.SeasonNumber,
		EpisodeNumber: update.EpisodeNumber,
		SeriesID:      update.SeriesID,
		ExternalIDs:   update.ExternalIDs,
	})
	if target.MediaType == "" || target.ID == "" {
		return 0
	}
	targetKeys := make(map[string]struct{}, len(target.CandidateKeys)+1)
	targetKeys[target.Key] = struct{}{}
	for _, key := range target.CandidateKeys {
		targetKeys[key] = struct{}{}
	}

	m.mu.RLock()
	candidates := make([]*HLSSession, 0, len(m.sessions))
	if sessionID != "" {
		if session := m.sessions[sessionID]; session != nil {
			candidates = append(candidates, session)
		}
	} else {
		for _, session := range m.sessions {
			candidates = append(candidates, session)
		}
	}
	m.mu.RUnlock()

	matches := 0
	for _, session := range candidates {
		session.mu.Lock()
		if !session.ViaShareLink {
			session.mu.Unlock()
			continue
		}
		if profileID != "" && session.ProfileID != "" && session.ProfileID != profileID {
			session.mu.Unlock()
			continue
		}
		if profileName != "" && session.ProfileName != "" && !strings.EqualFold(session.ProfileName, profileName) {
			session.mu.Unlock()
			continue
		}
		if !streamMetadataMatchesIdentity(session.MediaMetadata, target, targetKeys) {
			session.mu.Unlock()
			continue
		}
		session.SharePosition = update.Position
		session.ShareDuration = update.Duration
		session.SharePercent = percent
		session.ShareUpdatedAt = when
		session.SharePaused = update.IsPaused
		session.ShareBuffering = update.IsBuffering
		session.mu.Unlock()
		matches++
	}
	return matches
}

// inputLooksLikeHLS reports whether a live source URL is an HLS playlist. The
// `-allowed_extensions`, `-allowed_segment_extensions` and `-extension_picky`
// options are private to FFmpeg's HLS demuxer; passing them for a direct
// MPEG-TS (.ts) input — which selects the mpegts demuxer — aborts the whole
// command with "Option <name> not found".
func inputLooksLikeHLS(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	if i := strings.IndexAny(lower, "?#"); i >= 0 {
		lower = lower[:i]
	}
	if strings.HasSuffix(lower, ".m3u8") || strings.Contains(lower, ".m3u8") {
		return true
	}
	// Some Stremio live providers resolve stream resources to signed playlist
	// endpoints without a .m3u8 suffix, e.g. /playlist/<token>. FFmpeg still
	// selects the HLS demuxer from the response body, so it needs the HLS
	// demuxer options that permit extensionless or disguised segment URLs.
	return strings.Contains(lower, "/playlist/")
}

// NewHLSManager creates a new HLS session manager
func NewHLSManager(baseDir, ffmpegPath, ffprobePath string, streamer streaming.Provider) *HLSManager {
	if baseDir == "" {
		// Use /tmp for HLS segment storage with proper cleanup
		baseDir = filepath.Join("/tmp", "novastream-hls")
	}

	// Ensure base directory exists
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		log.Printf("[hls] failed to create base directory %q: %v", baseDir, err)
	}

	manager := &HLSManager{
		sessions:    make(map[string]*HLSSession),
		baseDir:     baseDir,
		ffmpegPath:  ffmpegPath,
		ffprobePath: ffprobePath,
		streamer:    streamer,
		cleanupDone: make(chan struct{}),
		probeCache:  make(map[string]*cachedProbeEntry),
	}

	// Clean up any orphaned directories from previous runs
	manager.cleanupOrphanedDirectories()

	// Start cleanup goroutine
	go manager.cleanupLoop()

	return manager
}

// SetConfigManager allows HLS proxy fetches to authenticate against external Usenet WebDAV engines.
func (m *HLSManager) SetConfigManager(cfgManager ConfigProvider) {
	if m == nil {
		return
	}
	m.configManager = cfgManager
}

func (m *HLSManager) applyExternalUsenetWebDAVAuth(req *http.Request) {
	if m == nil || m.configManager == nil {
		return
	}
	applyExternalUsenetWebDAVAuthFromConfig(m.configManager, req)
}

func (m *HLSManager) externalFFmpegHeaders(rawURL string) []string {
	rawURL, requestHeaders := streamheaders.Extract(rawURL)
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsedURL == nil {
		return nil
	}

	req := &http.Request{URL: parsedURL, Header: make(http.Header)}
	if parsedURL.User != nil {
		password, _ := parsedURL.User.Password()
		req.SetBasicAuth(parsedURL.User.Username(), password)
	} else {
		m.applyExternalUsenetWebDAVAuth(req)
	}

	headerValue := streamheaders.FFmpegValue(requestHeaders)
	if authHeader := req.Header.Get("Authorization"); authHeader != "" {
		headerValue += "Authorization: " + authHeader + "\r\n"
	}
	if headerValue == "" {
		return nil
	}
	return []string{"-headers", headerValue}
}

// ConfigureLocalWebDAVAccess allows the manager to build direct URLs against the local WebDAV server.
// baseURL should be something like http://127.0.0.1:7777. prefix is the configured WebDAV prefix (e.g., /webdav).
func (m *HLSManager) ConfigureLocalWebDAVAccess(baseURL, prefix, username, password string) {
	if m == nil {
		return
	}

	base := strings.TrimSpace(baseURL)
	if base == "" {
		m.localAccessMu.Lock()
		m.localWebDAVBaseURL = ""
		m.localWebDAVPrefix = ""
		m.localAccessMu.Unlock()
		return
	}

	parsed, err := url.Parse(base)
	if err != nil {
		log.Printf("[hls] invalid local WebDAV base URL %q: %v", baseURL, err)
		return
	}

	if username != "" {
		parsed.User = url.UserPassword(username, password)
	} else {
		parsed.User = nil
	}
	parsed.Path = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""

	normalizedBase := strings.TrimRight(parsed.String(), "/")
	normalizedPrefix := normalizeWebDAVPrefix(prefix)

	m.localAccessMu.Lock()
	m.localWebDAVBaseURL = normalizedBase
	m.localWebDAVPrefix = normalizedPrefix
	m.localAccessMu.Unlock()

	log.Printf("[hls] configured local WebDAV direct access: base=%q prefix=%q", requestsecurity.URLForLog(normalizedBase), normalizedPrefix)
}

// generateSessionID creates a random session ID
func generateSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("session-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// resolveExternalURL follows HTTP redirects to get the final direct URL.
// This is important for AIOstreams/Comet URLs which are API endpoints that redirect
// to the actual debrid CDN URL. By resolving once upfront, we avoid repeated redirect
// resolution during probing and FFmpeg input, which can cause timeouts.
func (m *HLSManager) resolveExternalURL(ctx context.Context, externalURL string) (string, error) {
	videoTracef("[hls] resolving external URL")
	requestURL, requestHeaders := streamheaders.Extract(externalURL)

	// Create a request-scoped client that follows redirects while sharing the
	// CDN transport and DNS cache.
	client := *hlsRedirectHTTPClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		videoTracef("[hls] following external URL redirect")
		return nil
	}

	// Encode URL properly (handles spaces and special characters)
	encodedURL, err := utils.EncodeURLWithSpaces(requestURL)
	if err != nil {
		return "", fmt.Errorf("encode URL: %w", err)
	}

	// First try HEAD request (faster, no body)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, encodedURL, nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", "VLC/3.0.18 LibVLC/3.0.18")
	streamheaders.Apply(req.Header, requestHeaders)
	m.applyExternalUsenetWebDAVAuth(req)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("HEAD request failed: %w", err)
	}
	resp.Body.Close()
	resolvedURL := resp.Request.URL.String()
	if debrid.IsKnownPlaceholderURL(resolvedURL) {
		return "", fmt.Errorf("%w: %s", errExternalStreamPlaceholder, requestsecurity.URLForLog(resolvedURL))
	}

	// If HEAD succeeded, check for redirects
	if resp.StatusCode < 400 {
		if resolvedURL != requestURL {
			videoTracef("[hls] resolved external URL via HEAD")
			return streamheaders.Attach(resolvedURL, requestHeaders), nil
		}
		videoTracef("[hls] external URL has no redirects (HEAD)")
		return externalURL, nil
	}

	// HEAD failed (e.g., 405 Method Not Allowed), try GET with Range header
	// This minimizes data transfer while still following redirects
	log.Printf("[hls] HEAD returned %d, trying GET with Range header", resp.StatusCode)

	req, err = http.NewRequestWithContext(ctx, http.MethodGet, encodedURL, nil)
	if err != nil {
		return "", fmt.Errorf("create GET request: %w", err)
	}
	req.Header.Set("User-Agent", "VLC/3.0.18 LibVLC/3.0.18")
	streamheaders.Apply(req.Header, requestHeaders)
	req.Header.Set("Range", "bytes=0-0") // Request only 1 byte
	m.applyExternalUsenetWebDAVAuth(req)

	resp, err = client.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET request failed: %w", err)
	}
	resp.Body.Close() // Close immediately, we only needed the redirect resolution
	resolvedURL = resp.Request.URL.String()
	if debrid.IsKnownPlaceholderURL(resolvedURL) {
		return "", fmt.Errorf("%w: %s", errExternalStreamPlaceholder, requestsecurity.URLForLog(resolvedURL))
	}

	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("GET request returned status %d", resp.StatusCode)
	}

	// If we followed redirects, use the final URL
	if resolvedURL != requestURL {
		videoTracef("[hls] resolved external URL via GET")
		return streamheaders.Attach(resolvedURL, requestHeaders), nil
	}

	// No redirects, use the original URL
	videoTracef("[hls] external URL has no redirects (GET)")
	return externalURL, nil
}

// getDirectURL attempts to get a direct HTTP URL for the session source
// Returns the URL and true if available, empty string and false otherwise
func (m *HLSManager) getDirectURL(ctx context.Context, session *HLSSession) (string, bool) {
	// If the path is already an external URL, return it directly
	// Note: The URL should already be resolved in CreateSession, so we just return it
	if strings.HasPrefix(session.Path, "http://") || strings.HasPrefix(session.Path, "https://") {
		videoTracef("[hls] path is already an external URL")
		return session.Path, true
	}

	// Check if the streaming provider supports direct URLs
	directProvider, ok := m.streamer.(streaming.DirectURLProvider)
	if !ok {
		log.Printf("[hls] streaming provider does not implement DirectURLProvider interface")
		if directURL, ok := m.buildLocalWebDAVURL(session); ok {
			return directURL, true
		}
		return "", false
	}

	log.Printf("[hls] streaming provider supports DirectURLProvider, fetching URL for path: %s", session.Path)

	// Get the direct URL
	url, err := directProvider.GetDirectURL(ctx, session.Path)
	if err != nil {
		if errors.Is(err, streaming.ErrStaleTorrent) {
			log.Printf("[hls] stale torrent for %s — cannot recover", requestsecurity.URLForLog(session.Path))
			return "", false
		}
		log.Printf("[hls] failed to get direct URL for %s: %v", requestsecurity.URLForLog(session.Path), err)
		if directURL, ok := m.buildLocalWebDAVURL(session); ok {
			return directURL, true
		}
		return "", false
	}

	log.Printf("[hls] successfully got direct URL for %s: %s", requestsecurity.URLForLog(session.Path), requestsecurity.URLForLog(url))
	return url, true
}

func (m *HLSManager) buildLocalWebDAVURL(session *HLSSession) (string, bool) {
	if session == nil {
		return "", false
	}
	if isRemoteMediaProviderPath(session.Path) || isRemoteMediaProviderPath(session.OriginalPath) {
		return "", false
	}

	m.localAccessMu.RLock()
	base := m.localWebDAVBaseURL
	prefix := m.localWebDAVPrefix
	m.localAccessMu.RUnlock()

	if base == "" || prefix == "" {
		return "", false
	}

	original := strings.TrimSpace(session.OriginalPath)
	if original == "" {
		return "", false
	}

	if !strings.HasPrefix(original, "/") {
		original = "/" + original
	}

	if !strings.HasPrefix(original, prefix) {
		log.Printf("[hls] buildLocalWebDAVURL: original %q does not start with prefix %q (base=%s) — dropping to other paths",
			original, prefix, requestsecurity.URLForLog(base))
		return "", false
	}

	full := strings.TrimRight(base, "/") + original
	log.Printf("[hls] buildLocalWebDAVURL: resolved to %s (original=%q)", logWebDAVURL(full), original)
	return full, true
}

// logWebDAVURL logs a WebDAV URL with any embedded credentials masked but the
// path retained, so latency/diagnostic logs show exactly which file is targeted
// without leaking the username/password.
func logWebDAVURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	parsed.User = nil
	return parsed.String()
}
