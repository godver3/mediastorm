package debrid

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/dnscache"
	"novastream/services/streaming"
)

// isStaleTorrentError returns true if the error indicates the torrent ID
// no longer exists on the debrid provider (expired, deleted, or invalid).
func isStaleTorrentError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	// AllDebrid: "This magnet ID does not exists or is invalid"
	// RealDebrid: "torrent not found" / "bad token" on expired IDs
	// Torbox: "not found in Torbox response"
	return strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "magnet id") ||
		(strings.Contains(msg, "torrent") && strings.Contains(msg, "not found"))
}

// readdFromRegistry looks up the magnet link for a stale torrent and re-adds it.
// Returns the new torrent ID on success.
func (p *StreamingProvider) readdFromRegistry(ctx context.Context, client Provider, provider, oldTorrentID string) (string, error) {
	magnetLink, ok := LookupMagnet(provider, oldTorrentID)
	if !ok {
		return "", fmt.Errorf("no magnet registered for %s torrent %s", provider, oldTorrentID)
	}

	log.Printf("[debrid-stream] re-adding magnet for stale torrent %s on %s", oldTorrentID, provider)
	addResp, err := client.AddMagnet(ctx, magnetLink)
	if err != nil {
		return "", fmt.Errorf("re-add magnet failed: %w", err)
	}

	newID := addResp.ID
	// Register the new torrent ID with the same magnet
	RegisterMagnet(provider, newID, magnetLink)

	log.Printf("[debrid-stream] re-added stale torrent %s as %s on %s", oldTorrentID, newID, provider)
	return newID, nil
}

// cachedURL represents a cached unrestricted URL with expiration.
type cachedURL struct {
	url       string
	filename  string
	expiresAt time.Time
	rarOffset int64 // 0 = normal file, >0 = byte offset within RAR
	rarSize   int64 // 0 = normal file, >0 = file size within RAR
}

// StreamingProvider implements streaming.Provider for debrid content.
type StreamingProvider struct {
	cfg        *config.Manager
	urlCache   map[string]cachedURL
	cacheMux   sync.RWMutex
	cacheTTL   time.Duration
	httpClient *http.Client
}

func parseDebridPath(path string) (provider, torrentID, fileID string, err error) {
	trimmed := strings.TrimSpace(path)
	if idx := strings.Index(trimmed, "?"); idx != -1 {
		trimmed = trimmed[:idx]
	}
	if idx := strings.Index(trimmed, "#"); idx != -1 {
		trimmed = trimmed[:idx]
	}
	if !strings.HasPrefix(trimmed, "/debrid/") {
		err = fmt.Errorf("invalid debrid path format: %s", path)
		return
	}

	segments := strings.Split(strings.TrimPrefix(trimmed, "/debrid/"), "/")
	if len(segments) < 2 {
		err = fmt.Errorf("invalid debrid path format: %s", path)
		return
	}

	provider = segments[0]
	torrentID = segments[1]

	if len(segments) >= 4 && segments[2] == "file" {
		fileID = segments[3]
	}

	return
}

func cacheKeyFor(torrentID, fileID string) string {
	if strings.TrimSpace(fileID) == "" {
		return torrentID
	}
	return fmt.Sprintf("%s:%s", torrentID, fileID)
}

// NewStreamingProvider creates a new debrid streaming provider.
func NewStreamingProvider(cfg *config.Manager) *StreamingProvider {
	transport := &http.Transport{
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          20,
		MaxIdleConnsPerHost:   8,
		MaxConnsPerHost:       0, // unlimited
		IdleConnTimeout:       5 * time.Minute,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	dnscache.ConfigureTransport(transport, dnscache.DefaultTTL)

	return &StreamingProvider{
		cfg:      cfg,
		urlCache: make(map[string]cachedURL),
		cacheTTL: 10 * time.Minute,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   0, // no overall timeout; context handles cancellation
		},
	}
}

// downloadClient returns the HTTP client for fetching providerName's CDN
// links: the shared direct client, or a pooled client through the
// provider's proxy. A misconfigured proxy is an error (fail closed).
func (p *StreamingProvider) downloadClient(providerName string) (*http.Client, error) {
	if p.cfg == nil {
		// No settings means no provider (and so no proxy) is configured.
		return p.httpClient, nil
	}
	settings, err := p.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	return streamHTTPClientFor(p.httpClient, &settings, providerName)
}

// getCachedURL retrieves a cached unrestricted URL if it exists and hasn't expired.
func (p *StreamingProvider) getCachedURL(cacheKey string) (url string, filename string, rarOffset int64, rarSize int64, found bool) {
	p.cacheMux.RLock()
	defer p.cacheMux.RUnlock()

	cached, exists := p.urlCache[cacheKey]
	if !exists {
		return "", "", 0, 0, false
	}

	if time.Now().After(cached.expiresAt) {
		return "", "", 0, 0, false
	}

	return cached.url, cached.filename, cached.rarOffset, cached.rarSize, true
}

// setCachedURL stores an unrestricted URL in the cache.
func (p *StreamingProvider) setCachedURL(cacheKey, url, filename string, rarOffset, rarSize int64) {
	p.cacheMux.Lock()
	defer p.cacheMux.Unlock()

	p.urlCache[cacheKey] = cachedURL{
		url:       url,
		filename:  filename,
		expiresAt: time.Now().Add(p.cacheTTL),
		rarOffset: rarOffset,
		rarSize:   rarSize,
	}

	// Clean up expired entries while we have the lock
	for id, cached := range p.urlCache {
		if time.Now().After(cached.expiresAt) {
			delete(p.urlCache, id)
		}
	}
}

func (p *StreamingProvider) evictCachedURL(cacheKey string) bool {
	p.cacheMux.Lock()
	defer p.cacheMux.Unlock()

	if _, exists := p.urlCache[cacheKey]; !exists {
		return false
	}
	delete(p.urlCache, cacheKey)
	return true
}

// shouldRetryFailedURL reports whether a failed download URL should be
// dropped and re-resolved once. URLs from this proxy's cache always qualify.
// AllDebrid URLs also qualify on a proxy cache miss because the AllDebrid
// client keeps its own longer-lived unlock cache, which may have handed back
// a link that has since died.
func (p *StreamingProvider) shouldRetryFailedURL(providerName string, fromCache, retryCachedFailure bool) bool {
	if !retryCachedFailure {
		return false
	}
	return fromCache || strings.EqualFold(providerName, "alldebrid")
}

// forgetFailedURL drops a download URL that was proven unusable from every
// cache that could hand it out again.
func (p *StreamingProvider) forgetFailedURL(providerName, cacheKey, downloadURL string) {
	p.evictCachedURL(cacheKey)
	if strings.EqualFold(providerName, "alldebrid") {
		InvalidateAllDebridDownloadURL(downloadURL)
	}
}

// GetDirectURL returns the unrestricted HTTP download URL for the given debrid path.
// This URL can be used directly by FFmpeg for seekable input.
func (p *StreamingProvider) GetDirectURL(ctx context.Context, path string) (string, error) {
	provider, torrentID, fileID, err := parseDebridPath(path)
	if err != nil {
		return "", err
	}

	// Check cache first
	cacheKey := cacheKeyFor(torrentID, fileID)

	// Get provider config
	settings, err := p.cfg.Load()
	if err != nil {
		return "", fmt.Errorf("load settings: %w", err)
	}

	// Find the provider configuration
	var providerConfig *config.DebridProviderSettings
	for i := range settings.Streaming.DebridProviders {
		debridProvider := &settings.Streaming.DebridProviders[i]
		if strings.EqualFold(debridProvider.Provider, provider) && debridProvider.Enabled && strings.TrimSpace(debridProvider.APIKey) != "" {
			providerConfig = debridProvider
			break
		}
	}

	if providerConfig == nil {
		return "", fmt.Errorf("provider %s not configured or not enabled", provider)
	}

	// A proxied provider never hands out its CDN URL: FFmpeg, probes and
	// client apps would fetch it directly and bypass the proxy. Fail closed
	// on a misconfigured proxy too.
	proxyURL, err := providerConfig.EffectiveProxyURL()
	if err != nil {
		return "", err
	}
	proxied := proxyURL != ""

	if cachedURL, _, rarOffset, _, found := p.getCachedURL(cacheKey); found {
		if rarOffset > 0 {
			// RAR-packed files must go through the proxy for range translation
			return "", fmt.Errorf("RAR-packed file requires proxy streaming")
		}
		if proxied {
			return "", ErrDirectURLProxied
		}
		log.Printf("[debrid-stream] using cached URL for torrent %s file %s", torrentID, fileID)
		return cachedURL, nil
	}

	client, err := NewProviderFromSettings(*providerConfig)
	if err != nil {
		return "", err
	}

	info, err := client.GetTorrentInfo(ctx, torrentID)
	if err != nil && isStaleTorrentError(err) {
		newID, retryErr := p.readdFromRegistry(ctx, client, provider, torrentID)
		if retryErr != nil {
			log.Printf("[debrid-stream] stale torrent %s (direct URL) and re-add failed: %v (original: %v)", torrentID, retryErr, err)
			return "", fmt.Errorf("%w: %v", streaming.ErrStaleTorrent, err)
		}
		log.Printf("[debrid-stream] stale torrent %s re-added as %s (direct URL), retrying", torrentID, newID)
		torrentID = newID
		cacheKey = cacheKeyFor(torrentID, fileID)
		info, err = client.GetTorrentInfo(ctx, torrentID)
	}
	if err != nil {
		return "", fmt.Errorf("get torrent info: %w", err)
	}

	// RAR-packed torrents can't use direct URLs — force proxy path
	if isRARPacked(info) {
		return "", fmt.Errorf("RAR-packed file requires proxy streaming")
	}

	restrictedLink, filename, _, matched := resolveRestrictedLink(info, fileID)
	if restrictedLink == "" {
		return "", fmt.Errorf("no download links available for torrent %s", torrentID)
	}
	if fileID != "" && !matched {
		log.Printf("[debrid-stream] requested file id %s not found for torrent %s; defaulting to first link", fileID, torrentID)
	}
	if filename != "" {
		log.Printf("[debrid-stream] resolved filename: %s", filename)
	}

	unrestricted, err := client.UnrestrictLink(ctx, restrictedLink)
	if err != nil {
		return "", fmt.Errorf("unrestrict link: %w", err)
	}

	downloadURL := unrestricted.DownloadURL
	if downloadURL == "" {
		return "", fmt.Errorf("no download URL returned from provider")
	}

	// Cache the URL and filename for future requests
	p.setCachedURL(cacheKey, downloadURL, filename, 0, 0)

	if proxied {
		// The link stays cached for Stream, which fetches it through the proxy.
		log.Printf("[debrid-stream] resolved URL for path %s behind provider proxy; not exposing direct URL", path)
		return "", ErrDirectURLProxied
	}

	log.Printf("[debrid-stream] resolved direct URL for path %s: %s (filename: %s)", path, safeURLForLog(downloadURL), filename)
	return downloadURL, nil
}

// Stream handles /debrid/ paths by proxying to Real-Debrid download links.
func (p *StreamingProvider) Stream(ctx context.Context, req streaming.Request) (*streaming.Response, error) {
	// Only handle /debrid/ paths
	// Normalize path by removing leading slashes and webdav prefix
	cleanPath := strings.TrimPrefix(req.Path, "/")
	cleanPath = strings.TrimPrefix(cleanPath, "webdav/")

	if !strings.HasPrefix(cleanPath, "debrid/") {
		return nil, streaming.ErrNotFound
	}

	provider, torrentID, fileID, err := parseDebridPath("/" + cleanPath)
	if err != nil {
		return nil, err
	}

	log.Printf("[debrid-stream] streaming request: provider=%s torrentID=%s fileID=%s method=%s range=%q",
		provider, torrentID, fileID, req.Method, req.RangeHeader)

	// Get provider config
	settings, err := p.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}

	var providerConfig *config.DebridProviderSettings
	for i := range settings.Streaming.DebridProviders {
		pc := &settings.Streaming.DebridProviders[i]
		if !pc.Enabled {
			continue
		}
		if strings.EqualFold(pc.Provider, provider) {
			providerConfig = pc
			break
		}
	}

	if providerConfig == nil {
		return nil, fmt.Errorf("provider %q not configured", provider)
	}

	client, err := NewProviderFromSettings(*providerConfig)
	if err != nil {
		return nil, err
	}

	return p.streamWithProvider(ctx, req, client, torrentID, fileID, true)
}

func (p *StreamingProvider) streamWithProvider(ctx context.Context, req streaming.Request, client Provider, torrentID, fileID string, retryCachedFailure bool) (*streaming.Response, error) {
	return p.streamWithProviderInfo(ctx, req, client, torrentID, fileID, retryCachedFailure, nil)
}
