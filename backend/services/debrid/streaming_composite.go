package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/torboxrate"
	"novastream/services/streaming"
)

func (p *StreamingProvider) streamWithProviderInfo(ctx context.Context, req streaming.Request, client Provider, torrentID, fileID string, retryCachedFailure bool, prefetchedInfo *TorrentInfo) (*streaming.Response, error) {
	providerName := client.Name()
	httpClient, err := p.downloadClient(providerName)
	if err != nil {
		return nil, err
	}
	var downloadURL string
	var filename string
	var rarOffset, rarSize int64
	var fromCache bool

	cacheKey := cacheKeyFor(torrentID, fileID)

	// Check cache first
	if cachedURL, cachedFilename, cachedRarOffset, cachedRarSize, found := p.getCachedURL(cacheKey); found {
		log.Printf("[debrid-stream] using cached URL for torrent %s file %s", torrentID, fileID)
		downloadURL = cachedURL
		filename = cachedFilename
		rarOffset = cachedRarOffset
		rarSize = cachedRarSize
		fromCache = true
	} else {
		// Cache miss - need to unrestrict the link
		// Get fresh torrent info to get download links
		info := prefetchedInfo
		var err error
		if info == nil {
			info, err = client.GetTorrentInfo(ctx, torrentID)
		}
		if err != nil && isStaleTorrentError(err) {
			// Torrent expired/deleted — try to re-add from magnet registry
			newID, retryErr := p.readdFromRegistry(ctx, client, providerName, torrentID)
			if retryErr != nil {
				log.Printf("[debrid-stream] stale torrent %s and re-add failed: %v (original: %v)", torrentID, retryErr, err)
				return nil, fmt.Errorf("%w: %v", streaming.ErrStaleTorrent, err)
			}
			// Retry with new torrent ID
			log.Printf("[debrid-stream] stale torrent %s re-added as %s, retrying", torrentID, newID)
			torrentID = newID
			cacheKey = cacheKeyFor(torrentID, fileID)
			info, err = client.GetTorrentInfo(ctx, torrentID)
		}
		if err != nil {
			return nil, fmt.Errorf("get torrent info: %w", err)
		}

		restrictedLink, resolvedFilename, _, matched := resolveRestrictedLink(info, fileID)
		if restrictedLink == "" {
			return nil, fmt.Errorf("no download links available for torrent %s", torrentID)
		}
		if fileID != "" && !matched {
			log.Printf("[debrid-stream] requested file id %s not available for torrent %s; defaulting to first link", fileID, torrentID)
		}
		if resolvedFilename != "" {
			log.Printf("[debrid-stream] resolved filename: %s", resolvedFilename)
		}

		log.Printf("[debrid-stream] unrestricting link: %s", safeURLForLog(restrictedLink))

		// Unrestrict the link to get the actual download URL
		unrestricted, err := client.UnrestrictLink(ctx, restrictedLink)
		if err != nil {
			return nil, fmt.Errorf("unrestrict link: %w", err)
		}

		// Use the direct download URL
		downloadURL = unrestricted.DownloadURL

		// Use filename from provider if available, otherwise use the resolved filename from torrent info
		if unrestricted.Filename != "" {
			filename = unrestricted.Filename
		} else {
			filename = resolvedFilename
		}

		// Detect RAR-packed torrents and parse file offsets
		if isRARPacked(info) {
			log.Printf("[debrid-stream] RAR file detected for torrent %s, parsing headers", torrentID)
			entries, parseErr := parseRAR4StoredFiles(ctx, httpClient, downloadURL)
			if parseErr != nil {
				log.Printf("[debrid-stream] RAR parse failed: %v — falling back to raw stream", parseErr)
			} else {
				for i, e := range entries {
					log.Printf("[debrid-stream] RAR entry[%d]: %q offset=%d size=%d", i, e.Name, e.DataOffset, e.Size)
				}
				entry := findRAREntry(entries, resolvedFilename)
				if entry != nil {
					rarOffset = entry.DataOffset
					rarSize = entry.Size
					filename = filepath.Base(entry.Name)
					log.Printf("[debrid-stream] RAR entry matched: %q → offset=%d size=%d", resolvedFilename, rarOffset, rarSize)
				} else {
					log.Printf("[debrid-stream] RAR entry not found for %q in %d entries", resolvedFilename, len(entries))
				}
			}
		}

		// Cache the URL and filename for future requests
		p.setCachedURL(cacheKey, downloadURL, filename, rarOffset, rarSize)

		log.Printf("[debrid-stream] proxying to unrestricted URL: %s", safeURLForLog(downloadURL))
	}

	// Create HTTP request to the provider
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Translate range headers for RAR-packed files
	if rarOffset > 0 && rarSize > 0 {
		if req.RangeHeader != "" {
			httpReq.Header.Set("Range", translateRangeForRAR(req.RangeHeader, rarOffset, rarSize))
		} else if req.Method == http.MethodGet {
			// No range header on GET — request just the file's extent within the RAR
			httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rarOffset, rarOffset+rarSize-1))
		}
	} else if req.RangeHeader != "" {
		// Normal (non-RAR) range forwarding
		httpReq.Header.Set("Range", req.RangeHeader)
	}

	// Use shared HTTP client with connection pooling — rapid seek requests
	// reuse warm TCP+TLS connections to the CDN instead of handshaking each time
	var resp *http.Response
	isTorboxDownload := strings.EqualFold(providerName, "torbox") && torboxrate.IsDownloadURL(downloadURL)
	for attempt := 0; ; attempt++ {
		if isTorboxDownload {
			if err := torboxrate.Downloads.Wait(ctx, downloadURL); err != nil {
				return nil, &SourceError{Provider: providerName, URL: downloadURL, Err: err}
			}
		}

		resp, err = httpClient.Do(httpReq.Clone(ctx))
		if err != nil || !isTorboxDownload || resp.StatusCode != http.StatusTooManyRequests {
			break
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		delay := torboxrate.Downloads.Record(downloadURL, resp.Header.Get("Retry-After"), body)
		if attempt >= 1 {
			return nil, &SourceError{
				Provider:   providerName,
				URL:        downloadURL,
				StatusCode: resp.StatusCode,
				Status:     resp.Status,
				Body:       string(body),
			}
		}
		log.Printf("[debrid-stream] TorBox CDN rate limited torrent %s file %s; retrying same URL after %s", torrentID, fileID, delay.Round(time.Millisecond))
	}
	if err != nil {
		// The caller went away (player seek/stop). The URL is not proven bad, so
		// keep it cached: evicting here forced a fresh unlock on the next range
		// request, which on AllDebrid counts as another generated link.
		if ctx.Err() != nil {
			return nil, &SourceError{Provider: providerName, URL: downloadURL, Err: err}
		}
		if p.shouldRetryFailedURL(providerName, fromCache, retryCachedFailure) {
			p.forgetFailedURL(providerName, cacheKey, downloadURL)
			log.Printf("[debrid-stream] dropped URL for torrent %s file %s after request failure: %v", torrentID, fileID, err)
			return p.streamWithProvider(ctx, req, client, torrentID, fileID, false)
		}
		return nil, &SourceError{
			Provider: providerName,
			URL:      downloadURL,
			Err:      err,
		}
	}

	// For failed requests, close and return error
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable && p.shouldRetryFailedURL(providerName, fromCache, retryCachedFailure) {
			p.forgetFailedURL(providerName, cacheKey, downloadURL)
			log.Printf("[debrid-stream] dropped URL for torrent %s file %s after %s response: %s", torrentID, fileID, providerName, resp.Status)
			return p.streamWithProvider(ctx, req, client, torrentID, fileID, false)
		}
		return nil, &SourceError{
			Provider:   providerName,
			URL:        downloadURL,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(body),
		}
	}

	log.Printf("[debrid-stream] %s response: status=%d content-length=%d range=%q",
		providerName, resp.StatusCode, resp.ContentLength, resp.Header.Get("Content-Range"))

	// Build streaming response
	headers := make(http.Header)
	for key, values := range resp.Header {
		for _, value := range values {
			headers.Add(key, value)
		}
	}

	// Ensure Accept-Ranges header is set
	if headers.Get("Accept-Ranges") == "" {
		headers.Set("Accept-Ranges", "bytes")
	}

	// Rewrite response headers for RAR-packed files
	contentLength := resp.ContentLength
	if rarOffset > 0 && rarSize > 0 {
		if cr := headers.Get("Content-Range"); cr != "" {
			headers.Set("Content-Range", rewriteContentRangeForRAR(cr, rarOffset, rarSize))
		}
		if contentLength > 0 {
			// Content-Length from CDN is already correct for the range we requested
			// but for a full GET without client range, report the file size
		}
	}

	// Handle HEAD requests - close body immediately
	if req.Method == http.MethodHead {
		resp.Body.Close()
		headContentLength := contentLength
		if rarOffset > 0 && rarSize > 0 {
			headContentLength = rarSize
		}
		return &streaming.Response{
			Status:        resp.StatusCode,
			Headers:       headers,
			ContentLength: headContentLength,
			Body:          io.NopCloser(strings.NewReader("")),
			Filename:      filename,
		}, nil
	}

	return &streaming.Response{
		Status:        resp.StatusCode,
		Headers:       headers,
		ContentLength: contentLength,
		Body:          &drainOnCloseBody{body: resp.Body},
		Filename:      filename,
	}, nil
}

// StreamRelatedFile locates and streams a companion file from the same debrid
// torrent without requiring callers to know its provider-specific file ID.
func (p *StreamingProvider) StreamRelatedFile(ctx context.Context, sourcePath, relatedPath string) (*streaming.Response, error) {
	providerName, torrentID, _, err := parseDebridPath(sourcePath)
	if err != nil {
		return nil, streaming.ErrNotFound
	}

	settings, err := p.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}

	var providerConfig *config.DebridProviderSettings
	for i := range settings.Streaming.DebridProviders {
		candidate := &settings.Streaming.DebridProviders[i]
		if candidate.Enabled && strings.EqualFold(candidate.Provider, providerName) {
			providerConfig = candidate
			break
		}
	}
	if providerConfig == nil {
		return nil, streaming.ErrNotFound
	}

	client, err := NewProviderFromSettings(*providerConfig)
	if err != nil {
		return nil, err
	}

	info, err := client.GetTorrentInfo(ctx, torrentID)
	if err != nil {
		return nil, fmt.Errorf("get torrent info: %w", err)
	}

	target := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(relatedPath)), "/")
	fileID := ""
	for _, file := range info.Files {
		candidate := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(file.Path)), "/")
		if strings.EqualFold(candidate, target) {
			fileID = strconv.Itoa(file.ID)
			break
		}
	}
	if fileID == "" {
		return nil, streaming.ErrNotFound
	}

	return p.streamWithProviderInfo(ctx, streaming.Request{
		Path:   sourcePath,
		Method: http.MethodGet,
	}, client, torrentID, fileID, true, info)
}

// drainOnCloseBody wraps an io.ReadCloser so that on Close(), it drains a small
// amount of unread data in the background instead of immediately closing the
// connection. With HTTP/1.1 CDNs (like Real-Debrid), an unread response body
// forces the TCP connection to be destroyed. By draining briefly, we allow the
// connection to return to the pool for reuse by the next range request,
// eliminating the ~500ms TLS handshake cost during rapid seek storms.
type drainOnCloseBody struct {
	body io.ReadCloser
}

func (d *drainOnCloseBody) Read(p []byte) (int, error) {
	return d.body.Read(p)
}

const (
	drainMaxBytes = 2 * 1024 * 1024 // drain up to 2MB
	drainTimeout  = 2 * time.Second
)

func (d *drainOnCloseBody) Close() error {
	go func() {
		defer d.body.Close()
		timer := time.NewTimer(drainTimeout)
		defer timer.Stop()

		done := make(chan struct{})
		go func() {
			// Discard up to drainMaxBytes to return the connection to the pool
			io.CopyN(io.Discard, d.body, drainMaxBytes)
			close(done)
		}()

		select {
		case <-done:
			// Drained successfully — connection returns to pool
		case <-timer.C:
			// Took too long — just close (kills connection)
			d.body.Close()
		}
	}()
	return nil
}

// CompositeProvider combines multiple streaming providers.
type CompositeProvider struct {
	providers []streaming.Provider
}

// NewCompositeProvider creates a new composite provider.
func NewCompositeProvider(providers ...streaming.Provider) *CompositeProvider {
	return &CompositeProvider{providers: providers}
}

// GetDirectURL tries to get a direct URL from any provider that supports it.
func (c *CompositeProvider) GetDirectURL(ctx context.Context, path string) (string, error) {
	for _, provider := range c.providers {
		if provider == nil {
			continue
		}

		// Check if this provider supports direct URLs
		directProvider, ok := provider.(streaming.DirectURLProvider)
		if !ok {
			continue
		}

		url, err := directProvider.GetDirectURL(ctx, path)
		if err == nil && url != "" {
			return url, nil
		}

		// If not found, try next provider
		if err == streaming.ErrNotFound {
			continue
		}

		// For other errors, continue trying other providers
	}

	return "", streaming.ErrNotFound
}

// GetDuration asks the provider that owns path for its catalog duration.
func (c *CompositeProvider) GetDuration(ctx context.Context, path string) (float64, error) {
	for _, provider := range c.providers {
		durationProvider, ok := provider.(streaming.DurationProvider)
		if !ok {
			continue
		}
		duration, err := durationProvider.GetDuration(ctx, path)
		if err == nil && duration > 0 {
			return duration, nil
		}
		if err != nil && !errors.Is(err, streaming.ErrNotFound) {
			return 0, err
		}
	}
	return 0, streaming.ErrNotFound
}

// IsGrowing asks the provider that owns path whether the source is still
// being written (a running recording).
func (c *CompositeProvider) IsGrowing(ctx context.Context, path string) (bool, error) {
	for _, provider := range c.providers {
		growingProvider, ok := provider.(streaming.GrowingSourceProvider)
		if !ok {
			continue
		}
		growing, err := growingProvider.IsGrowing(ctx, path)
		if err == nil {
			return growing, nil
		}
		if !errors.Is(err, streaming.ErrNotFound) {
			return false, err
		}
	}
	return false, streaming.ErrNotFound
}

// StreamRelatedFile asks each capable provider for a companion file belonging
// to the same source collection.
func (c *CompositeProvider) StreamRelatedFile(ctx context.Context, sourcePath, relatedPath string) (*streaming.Response, error) {
	for _, provider := range c.providers {
		relatedProvider, ok := provider.(streaming.RelatedFileProvider)
		if !ok {
			continue
		}

		resp, err := relatedProvider.StreamRelatedFile(ctx, sourcePath, relatedPath)
		if err == nil {
			return resp, nil
		}
		if !errors.Is(err, streaming.ErrNotFound) {
			return nil, err
		}
	}
	return nil, streaming.ErrNotFound
}

// Stream tries each provider in order until one handles the request.
func (c *CompositeProvider) Stream(ctx context.Context, req streaming.Request) (*streaming.Response, error) {
	for _, provider := range c.providers {
		if provider == nil {
			continue
		}

		resp, err := provider.Stream(ctx, req)
		if err == nil {
			return resp, nil
		}

		// If not found, try next provider
		if err == streaming.ErrNotFound {
			continue
		}

		// For other errors, return immediately
		return nil, err
	}

	return nil, streaming.ErrNotFound
}
