package debrid

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/internal/streamheaders"
	"novastream/models"
)

func isInternetArchiveDirectStream(result models.NZBResult, streamURL string) bool {
	if strings.EqualFold(strings.TrimSpace(result.Attributes["scraper"]), "internetarchive") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(result.Attributes["tracker"]), "archive.org") {
		return true
	}
	parsed, err := url.Parse(streamURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "archive.org" || strings.HasSuffix(host, ".archive.org")
}

func probePreResolvedRange(ctx context.Context, streamURL string, requestHeaders map[string]string) (ok bool, status int, contentLength int64, contentType string) {
	rangeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(rangeCtx, http.MethodGet, streamURL, nil)
	if err != nil {
		return false, 0, 0, ""
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mediastorm/1.0)")
	streamheaders.Apply(req.Header, requestHeaders)
	req.Header.Set("Range", "bytes=0-1023")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[debrid-health] ranged GET request failed for pre-resolved stream: %v", err)
		return false, 0, 0, ""
	}
	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	contentLength = resp.ContentLength
	contentType = resp.Header.Get("Content-Type")
	if contentLength <= 0 && resp.Header.Get("Content-Range") != "" {
		contentLength = 1024
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false, resp.StatusCode, contentLength, contentType
	}
	if IsKnownPlaceholderURL(resp.Request.URL.String()) {
		return false, resp.StatusCode, contentLength, contentType
	}
	if contentLength > 0 && contentLength < 512 {
		return false, resp.StatusCode, contentLength, contentType
	}
	return true, resp.StatusCode, contentLength, contentType
}

func probePreResolvedPlaceholderRedirect(ctx context.Context, streamURL string, requestHeaders map[string]string, timeout time.Duration) (placeholder bool, status int, finalURL string, err error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, streamURL, nil)
	if err != nil {
		return false, 0, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mediastorm/1.0)")
	streamheaders.Apply(req.Header, requestHeaders)
	req.Header.Set("Range", "bytes=0-4095")
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, 0, "", err
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if readErr != nil {
		return false, resp.StatusCode, resp.Request.URL.String(), readErr
	}

	finalURL = resp.Request.URL.String()
	return IsKnownPlaceholderResponse(finalURL, body), resp.StatusCode, finalURL, nil
}

// providerRoutesThroughProxy reports whether providerName's traffic must go
// through a proxy. A misconfigured proxy or unreadable settings count as
// proxied so callers fail closed and never fetch directly.
func (s *HealthService) providerRoutesThroughProxy(providerName string) bool {
	if s == nil || s.cfg == nil {
		return false
	}
	settings, err := s.cfg.Load()
	if err != nil {
		return true
	}
	proxyURL, err := proxyURLForProvider(&settings, providerName)
	return err != nil || proxyURL != ""
}

func (s *HealthService) checkProviderHealth(ctx context.Context, client Provider, result models.NZBResult, infoHash, torrentURL string, verifyUncached bool) (*DebridHealthCheck, error) {
	providerName := client.Name()

	// Use add+check+remove method to verify cache status
	identifier := infoHash
	if identifier == "" {
		identifier = torrentURL
	}
	identifierForLog := identifier
	if identifier == torrentURL && torrentURL != "" {
		identifierForLog = safeURLForLog(torrentURL)
	}
	log.Printf("[debrid-health] %s checking torrent %s via add+check+remove", providerName, identifierForLog)

	var addResp *AddMagnetResult
	var err error

	// Determine how to add the torrent: magnet link or torrent file upload
	if strings.HasPrefix(strings.ToLower(result.Link), "magnet:") {
		// Use magnet link
		log.Printf("[debrid-health] adding magnet to %s", providerName)
		addResp, err = addMagnetUnlessUncached(ctx, client, result.Link)
		if err != nil {
			log.Printf("[debrid-health] %s add magnet failed for %s: %v", providerName, identifierForLog, err)
			return &DebridHealthCheck{
				Healthy:      false,
				Status:       "error",
				Cached:       false,
				Provider:     providerName,
				InfoHash:     infoHash,
				ErrorMessage: fmt.Sprintf("add magnet failed: %v", err),
			}, nil
		}
	} else if torrentURL != "" {
		// Download and upload torrent file
		log.Printf("[debrid-health] downloading torrent file from %s", safeURLForLog(torrentURL))
		source, downloadErr := downloadTorrentSource(ctx, torrentURL, 60*time.Second)
		if downloadErr != nil {
			log.Printf("[debrid-health] %s download torrent failed for %s: %v", providerName, identifierForLog, downloadErr)
			return &DebridHealthCheck{
				Healthy:      false,
				Status:       "error",
				Cached:       false,
				Provider:     providerName,
				InfoHash:     infoHash,
				ErrorMessage: fmt.Sprintf("download torrent file failed: %v", downloadErr),
			}, nil
		}
		addResp, err = source.add(ctx, client)
		if source.magnet != "" {
			result.Link = source.magnet
			infoHash = extractInfoHashFromMagnet(source.magnet)
		}
		if err != nil {
			log.Printf("[debrid-health] %s add torrent source failed for %s: %v", providerName, identifierForLog, err)
			return &DebridHealthCheck{
				Healthy:      false,
				Status:       "error",
				Cached:       false,
				Provider:     providerName,
				InfoHash:     infoHash,
				ErrorMessage: fmt.Sprintf("add torrent source failed: %v", err),
			}, nil
		}
	} else {
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "error",
			Cached:       false,
			Provider:     providerName,
			InfoHash:     infoHash,
			ErrorMessage: "no magnet link or torrent URL available",
		}, nil
	}

	torrentID := addResp.ID
	providerCacheKnown := addResp.CacheStatusKnown
	providerReportedCached := providerCacheKnown && addResp.Cached
	if strings.HasPrefix(strings.ToLower(result.Link), "magnet:") {
		RegisterMagnet(providerName, torrentID, result.Link)
	}
	log.Printf("[debrid-health] %s torrent added with ID %s, getting file list", providerName, torrentID)
	if providerCacheKnown && !addResp.Cached {
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		log.Printf("[debrid-health] %s add response authoritatively reported torrent %s is not cached", providerName, torrentID)
		return &DebridHealthCheck{
			Healthy:  false,
			Status:   "not_cached",
			Cached:   false,
			Provider: providerName,
			InfoHash: infoHash,
		}, nil
	}

	knownCachedProbeFailure := func(message string) (*DebridHealthCheck, error) {
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		return &DebridHealthCheck{
			Healthy:         true,
			Status:          "cached",
			Cached:          true,
			Provider:        providerName,
			InfoHash:        infoHash,
			TrackProbeError: message,
		}, nil
	}

	// First, get the torrent info to see what files are available
	info, err := client.GetTorrentInfo(ctx, torrentID)
	if err != nil {
		if providerReportedCached {
			return knownCachedProbeFailure(fmt.Sprintf("get torrent info failed: %v", err))
		}
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		log.Printf("[debrid-health] %s get initial torrent info failed for %s: %v", providerName, torrentID, err)
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "error",
			Cached:       false,
			Provider:     providerName,
			InfoHash:     infoHash,
			ErrorMessage: fmt.Sprintf("get torrent info failed: %v", err),
		}, nil
	}

	// Select all files for caching, but track the preferred playable target
	selection := selectMediaFiles(info.Files, buildSelectionHints(result, info.Filename))
	if selection == nil {
		if providerReportedCached {
			return knownCachedProbeFailure("no media files found in torrent")
		}
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		log.Printf("[debrid-health] %s torrent %s has no media files", providerName, torrentID)
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "error",
			Cached:       false,
			Provider:     providerName,
			InfoHash:     infoHash,
			ErrorMessage: "no media files found in torrent",
		}, nil
	}
	if selection.RejectionReason != "" {
		if providerReportedCached {
			return knownCachedProbeFailure(selection.RejectionReason)
		}
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		log.Printf("[debrid-health] %s torrent %s rejected: %s", providerName, torrentID, selection.RejectionReason)
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "error",
			Cached:       false,
			Provider:     providerName,
			InfoHash:     infoHash,
			ErrorMessage: selection.RejectionReason,
		}, nil
	}
	if len(selection.OrderedIDs) == 0 {
		if providerReportedCached {
			return knownCachedProbeFailure("no media files found in torrent")
		}
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		log.Printf("[debrid-health] %s torrent %s has no media files", providerName, torrentID)
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "error",
			Cached:       false,
			Provider:     providerName,
			InfoHash:     infoHash,
			ErrorMessage: "no media files found in torrent",
		}, nil
	}

	if selection.PreferredID != "" {
		log.Printf("[debrid-health] primary file candidate: %q (reason: %s, id=%s)", selection.PreferredLabel, selection.PreferredReason, selection.PreferredID)
	}

	fileSelection := strings.Join(selection.OrderedIDs, ",")
	log.Printf("[debrid-health] %s torrent %s selecting %d media files: %s", providerName, torrentID, len(selection.OrderedIDs), fileSelection)

	// Select media files - this is required to trigger the provider to check cache status
	if err := client.SelectFiles(ctx, torrentID, fileSelection); err != nil {
		if providerReportedCached {
			return knownCachedProbeFailure(fmt.Sprintf("select files failed: %v", err))
		}
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		log.Printf("[debrid-health] %s select files failed for %s: %v", providerName, torrentID, err)
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "error",
			Cached:       false,
			Provider:     providerName,
			InfoHash:     infoHash,
			ErrorMessage: fmt.Sprintf("select files failed: %v", err),
		}, nil
	}

	// Check the torrent info again to see if it's cached or needs download
	info, err = client.GetTorrentInfo(ctx, torrentID)
	if err != nil {
		if providerReportedCached {
			return knownCachedProbeFailure(fmt.Sprintf("get torrent info failed: %v", err))
		}
		// Try to clean up even if we got an error
		s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)
		log.Printf("[debrid-health] %s get torrent info failed for %s: %v", providerName, torrentID, err)
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "error",
			Cached:       false,
			Provider:     providerName,
			InfoHash:     infoHash,
			ErrorMessage: fmt.Sprintf("get torrent info failed: %v", err),
		}, nil
	}

	// Check if the torrent is already downloaded (cached)
	isCached := providerReportedCached || strings.ToLower(info.Status) == "downloaded"
	log.Printf("[debrid-health] %s torrent %s status=%s cached=%t", providerName, torrentID, info.Status, isCached)
	if !isCached {
		RememberUncached(providerName, infoHash, extractInfoHashFromMagnet(result.Link), info.Hash)
	}

	// Prepare the result
	healthResult := &DebridHealthCheck{
		Healthy:  isCached,
		Status:   "not_cached",
		Cached:   isCached,
		Provider: providerName,
		InfoHash: infoHash,
	}
	if isCached {
		healthResult.Status = "cached"
	}

	// Use infoHash as track cache key; fall back to torrentURL when infoHash is unavailable (e.g. Jackett torrent file uploads)
	trackCacheKey := infoHash
	if trackCacheKey == "" && torrentURL != "" {
		trackCacheKey = "url:" + torrentURL
	}

	// If cached and has links, check track cache or start async probe
	if isCached && len(info.Links) > 0 && s.ffprobePath != "" && trackCacheKey != "" {
		// Find the link for the preferred file (not just the first link)
		// Links are ordered by original file ID, not selection order
		preferredLinkIdx := 0
		if selection != nil && selection.PreferredID != "" {
			preferredFileID := 0
			fmt.Sscanf(selection.PreferredID, "%d", &preferredFileID)
			if preferredFileID > 0 {
				// Build list of selected file IDs in order (this matches links order)
				var selectedFileIDs []int
				for _, f := range info.Files {
					if f.Selected == 1 {
						selectedFileIDs = append(selectedFileIDs, f.ID)
					}
				}
				// Find index of preferred file in selected files list
				for idx, fid := range selectedFileIDs {
					if fid == preferredFileID {
						preferredLinkIdx = idx
						break
					}
				}
				log.Printf("[debrid-health] preferred file ID=%d, link index=%d (of %d links)",
					preferredFileID, preferredLinkIdx, len(info.Links))
			}
		}
		// Ensure link index is valid
		if preferredLinkIdx >= len(info.Links) {
			preferredLinkIdx = 0
		}

		// Check track cache first
		s.trackCacheMu.RLock()
		cached, hasCached := s.trackCache[trackCacheKey]
		s.trackCacheMu.RUnlock()

		if hasCached && time.Now().Before(cached.expiresAt) {
			// Return cached tracks
			healthResult.AudioTracks = cached.audioTracks
			healthResult.SubtitleTracks = cached.subtitleTracks
			healthResult.TrackProbeError = cached.probeError
			log.Printf("[debrid-health] track cache HIT for %s: %d audio, %d subtitle",
				trackCacheKey, len(cached.audioTracks), len(cached.subtitleTracks))
		} else {
			// Check if already probing
			s.probingMu.Lock()
			isProbing := s.probing[trackCacheKey]
			if !isProbing {
				s.probing[trackCacheKey] = true
			}
			s.probingMu.Unlock()

			if isProbing {
				// Already probing, return loading state
				healthResult.TracksLoading = true
				log.Printf("[debrid-health] track probe in progress for %s", trackCacheKey)
			} else if s.providerRoutesThroughProxy(providerName) {
				// ffprobe would fetch the CDN link directly from the server,
				// bypassing the provider's proxy, so skip the track probe.
				s.probingMu.Lock()
				delete(s.probing, trackCacheKey)
				s.probingMu.Unlock()
				log.Printf("[debrid-health] skipping track probe for %s: %s routes through a proxy", trackCacheKey, providerName)
			} else {
				// Start async probe - need to unrestrict link first (before torrent is deleted)
				unrestricted, err := client.UnrestrictLink(ctx, info.Links[preferredLinkIdx])
				if err != nil {
					log.Printf("[debrid-health] failed to unrestrict link for track probe: %v", err)
					healthResult.TrackProbeError = fmt.Sprintf("unrestrict failed: %v", err)
					// Clear probing state
					s.probingMu.Lock()
					delete(s.probing, trackCacheKey)
					s.probingMu.Unlock()
				} else if unrestricted.DownloadURL != "" {
					// Start async probe with the download URL
					downloadURL := unrestricted.DownloadURL
					healthResult.TracksLoading = true
					go s.probeTracksAsync(trackCacheKey, downloadURL)
					log.Printf("[debrid-health] started async track probe for %s (link %d: %s)",
						trackCacheKey, preferredLinkIdx, unrestricted.Filename)
				}
			}
		}
	}

	// Always remove the torrent after checking - especially important for non-cached torrents
	// which may have started downloading (e.g., Torbox starts downloads immediately).
	// But skip deletion if playback has marked this torrent as active — deleting it would
	// break the in-progress stream (TorBox reuses the same torrent ID for the same hash).
	if !isCached {
		log.Printf("[debrid-health] torrent %s is not cached (status=%s), removing from %s account", torrentID, info.Status, providerName)
	}
	s.deleteHealthCheckTorrent(ctx, client, providerName, torrentID)

	return healthResult, nil
}
