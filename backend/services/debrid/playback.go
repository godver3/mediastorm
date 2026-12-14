package debrid

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	// "novastream/utils" // TESTING: commented out while HEAD verification is disabled
)

// PlaybackService handles debrid playback resolution.
type PlaybackService struct {
	cfg           *config.Manager
	healthService *HealthService
	multiProvider *MultiProviderService
	circuit       *providerResolutionCircuit
	preflightData *torrentMetainfoCache
}

// NewPlaybackService creates a new debrid playback service.
func NewPlaybackService(cfg *config.Manager, healthService *HealthService) *PlaybackService {
	if healthService == nil {
		healthService = NewHealthService(cfg)
		// Try to set ffprobe path from settings for pre-resolved stream validation
		if cfg != nil {
			if settings, err := cfg.Load(); err == nil && settings.Transmux.FFprobePath != "" {
				healthService.SetFFProbePath(settings.Transmux.FFprobePath)
			}
		}
	}
	circuit := newProviderResolutionCircuit()
	return &PlaybackService{
		cfg:           cfg,
		healthService: healthService,
		multiProvider: NewMultiProviderService(cfg, circuit),
		circuit:       circuit,
		preflightData: newTorrentMetainfoCache(),
	}
}

// SetFullProber wires the shared full media prober into pre-resolved health checks.
func (s *PlaybackService) SetFullProber(prober PreResolvedFullProber) {
	if s == nil || s.healthService == nil {
		return
	}
	s.healthService.SetFullProber(prober)
}

// Resolve checks if a debrid item is cached and returns playback information.
// For debrid, we add the torrent, select files, and get the download link.
func (s *PlaybackService) Resolve(ctx context.Context, candidate models.NZBResult) (*models.PlaybackResolution, error) {
	resolveStart := time.Now()
	cacheHint := strings.TrimSpace(candidate.Attributes[directCacheStatusAttribute])
	cacheEvidence := strings.TrimSpace(candidate.Attributes[directCacheEvidenceAttribute])
	log.Printf("[debrid-playback] TIMING: resolve start title=%q link=%q sourceCacheStatus=%q sourceCacheEvidence=%q", strings.TrimSpace(candidate.Title), safeURLForLog(candidate.Link), cacheHint, cacheEvidence)

	// Check if this is a pre-resolved stream (e.g., from AIOStreams)
	// Pre-resolved streams already have a direct playback URL, but we need to verify they're cached
	if candidate.Attributes["preresolved"] == "true" {
		if candidate.Attributes["scraper"] == directStremioType {
			settings, err := s.cfg.Load()
			if err != nil {
				return nil, fmt.Errorf("load settings for direct Stremio refresh: %w", err)
			}
			settings = config.FilterSettingsForProfile(settings, strings.TrimSpace(candidate.Attributes["profileId"]))
			candidate, err = refreshDirectStremioCandidate(ctx, settings, candidate)
			if err != nil {
				return nil, err
			}
		}
		streamURL := strings.TrimSpace(candidate.Attributes["stream_url"])
		if streamURL == "" {
			// Fallback: check TorrentURL field (where we stored the stream URL in the scraper)
			streamURL = strings.TrimSpace(candidate.Attributes["torrentURL"])
		}
		if streamURL == "" {
			return nil, fmt.Errorf("pre-resolved stream missing stream_url")
		}
		if IsKnownPlaceholderURL(streamURL) {
			return nil, fmt.Errorf("stream not cached: known placeholder stream URL")
		}

		log.Printf("[debrid-playback] using pre-resolved stream URL: %s", safeURLForLog(streamURL))

		// Verify the pre-resolved stream is actually cached (not a placeholder)
		var mediaProbe *models.VideoFullResult
		if s.healthService != nil {
			healthCheck, err := s.healthService.CheckHealth(ctx, candidate, false)
			if err != nil {
				log.Printf("[debrid-playback] health check failed for pre-resolved stream: %v", err)
				return nil, fmt.Errorf("health check failed: %w", err)
			}
			if !healthCheck.Healthy || !healthCheck.Cached {
				log.Printf("[debrid-playback] pre-resolved stream not cached: sourceCacheStatus=%q actualStatus=%q actualCached=%t error=%s", cacheHint, healthCheck.Status, healthCheck.Cached, healthCheck.ErrorMessage)
				return nil, fmt.Errorf("stream not cached: %s", healthCheck.ErrorMessage)
			}
			mediaProbe = cloneVideoFullResult(healthCheck.MediaProbe)
			log.Printf("[debrid-playback] pre-resolved stream verified as cached: sourceCacheStatus=%q actualStatus=%q actualCached=%t", cacheHint, healthCheck.Status, healthCheck.Cached)
		}

		// Extract filename from attributes or URL
		filename := strings.TrimSpace(candidate.Attributes["raw_title"])
		if filename == "" {
			filename = strings.TrimSpace(candidate.Title)
		}

		// For pre-resolved streams, the WebDAV path is the direct URL
		// The video handler will detect this and stream directly
		resolution := &models.PlaybackResolution{
			QueueID:        0,
			WebDAVPath:     streamURL, // Direct stream URL
			HealthStatus:   "cached",  // Use "cached" for frontend compatibility
			DebridProvider: firstNonEmpty(candidate.Attributes["debridProvider"], candidate.Attributes["provider"]),
			FileSize:       candidate.SizeBytes,
			SourceNZBPath:  streamURL,
			Probe:          mediaProbe,
		}

		log.Printf("[debrid-playback] TIMING: pre-resolved resolution complete (took: %v): url=%s filename=%s", time.Since(resolveStart), safeURLForLog(streamURL), filename)
		return resolution, nil
	}

	// Extract info hash from candidate (may be empty if using torrent file upload)
	infoHash := strings.TrimSpace(candidate.Attributes["infoHash"])
	if infoHash == "" {
		if strings.HasPrefix(strings.ToLower(candidate.Link), "magnet:") {
			infoHash = extractInfoHashFromMagnet(candidate.Link)
		}
	}

	// Check if we have a torrent URL (for cases without magnet/infohash)
	torrentURL := strings.TrimSpace(candidate.Attributes["torrentURL"])

	// We need either infohash/magnet or torrent URL
	hasMagnet := strings.HasPrefix(strings.ToLower(candidate.Link), "magnet:")
	if infoHash == "" && !hasMagnet && torrentURL == "" {
		return nil, fmt.Errorf("missing info hash and no torrent URL available")
	}

	// Get provider config
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	settings = config.FilterSettingsForProfile(settings, strings.TrimSpace(candidate.Attributes["profileId"]))

	// Check if provider is explicitly specified in the result
	explicitProvider := strings.TrimSpace(candidate.Attributes["provider"])

	if explicitProvider != "" {
		// Provider specified - use single provider path
		log.Printf("[debrid-playback] TIMING: using explicit provider %q (elapsed: %v)", explicitProvider, time.Since(resolveStart))
		res, err := s.resolveSingleProvider(ctx, candidate, explicitProvider, settings, infoHash, torrentURL)
		if err == nil {
			log.Printf("[debrid-playback] TIMING: single provider resolution complete (TOTAL: %v)", time.Since(resolveStart))
		}
		return res, err
	}

	// Count enabled providers with API keys
	enabledCount := 0
	for _, p := range settings.Streaming.DebridProviders {
		if p.Enabled && strings.TrimSpace(p.APIKey) != "" {
			enabledCount++
		}
	}

	if enabledCount == 0 {
		return nil, fmt.Errorf("no debrid providers configured or enabled")
	}

	if enabledCount == 1 {
		// Only one provider - use single provider path
		log.Printf("[debrid-playback] TIMING: using single enabled provider (elapsed: %v)", time.Since(resolveStart))
		res, err := s.resolveSingleProvider(ctx, candidate, "", settings, infoHash, torrentURL)
		if err == nil {
			log.Printf("[debrid-playback] TIMING: single provider resolution complete (TOTAL: %v)", time.Since(resolveStart))
		}
		return res, err
	}

	// Multiple providers enabled - use multi-provider checking
	log.Printf("[debrid-playback] TIMING: checking %d providers concurrently (elapsed: %v)", enabledCount, time.Since(resolveStart))

	result, err := s.multiProvider.CheckCacheAcrossProviders(ctx, candidate)
	if err != nil {
		return nil, err
	}

	// We have a winning provider with cached result - complete the resolution
	res, err := s.completeResolution(ctx, result.Client, result.TorrentID, candidate)
	if err == nil {
		log.Printf("[debrid-playback] TIMING: multi-provider resolution complete (TOTAL: %v)", time.Since(resolveStart))
	}
	return res, err
}

func (s *PlaybackService) resolveWithProvider(ctx context.Context, client Provider, candidate models.NZBResult, infoHash, torrentURL string) (*models.PlaybackResolution, error) {
	providerName := client.Name()
	resolveStart := time.Now()

	var addResp *AddMagnetResult
	var err error

	// Determine how to add the torrent: magnet link or torrent file upload
	if strings.HasPrefix(strings.ToLower(candidate.Link), "magnet:") {
		// Use magnet link
		log.Printf("[debrid-playback] TIMING: adding magnet to %s", providerName)
		addStart := time.Now()
		addResp, err = addMagnetUnlessUncached(ctx, client, candidate.Link)
		if err != nil {
			return nil, fmt.Errorf("add magnet: %w", err)
		}
		log.Printf("[debrid-playback] TIMING: AddMagnet took %v", time.Since(addStart))
	} else if torrentURL != "" {
		// Reuse metainfo fetched during cache preflight when possible. Besides
		// avoiding a second tracker request, this preserves the exact private
		// tracker metadata that produced the checked info hash.
		source, reused, downloadErr := s.torrentSourceForResolution(ctx, infoHash, torrentURL)
		if downloadErr != nil {
			return nil, fmt.Errorf("download torrent file: %w", downloadErr)
		}
		if reused {
			log.Printf("[debrid-playback] reusing preflight torrent file hash=%s (%d bytes)", infoHash, len(source.data))
		}
		addResp, err = source.add(ctx, client)
		if source.magnet != "" {
			candidate.Link = source.magnet
		}
		if err != nil {
			return nil, fmt.Errorf("add torrent source: %w", err)
		}
	} else {
		return nil, fmt.Errorf("no magnet link or torrent URL available")
	}

	torrentID := addResp.ID
	// Clean-up deletes use a detached context: when this candidate loses the
	// race its ctx is already cancelled, and a delete on that ctx never leaves,
	// stranding the torrent (often stuck in magnet_conversion or
	// waiting_files_selection) in the user's account.
	dropTorrent := func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := client.DeleteTorrent(dctx, torrentID); err != nil {
			log.Printf("[debrid-playback] warning: failed to delete torrent %s from %s: %v", torrentID, providerName, err)
		}
	}
	if addResp.CacheStatusKnown && !addResp.Cached {
		// The add response already said "not cached" (e.g. AllDebrid's ready
		// flag): skip the file listing/selection round trips. The add helper has
		// already remembered the hash.
		log.Printf("[debrid-playback] torrent %s reported not cached on add, removing from %s account", torrentID, providerName)
		dropTorrent()
		return nil, fmt.Errorf("torrent not cached (reported on add)")
	}
	// Register magnet link so the streaming layer can re-add if the torrent expires
	if strings.HasPrefix(strings.ToLower(candidate.Link), "magnet:") {
		RegisterMagnet(providerName, torrentID, candidate.Link)
	}
	log.Printf("[debrid-playback] TIMING: torrent added with ID %s (elapsed: %v)", torrentID, time.Since(resolveStart))

	// Get torrent info to see available files
	getInfoStart := time.Now()
	info, err := client.GetTorrentInfo(ctx, torrentID)
	if err != nil {
		dropTorrent()
		return nil, fmt.Errorf("get torrent info: %w", err)
	}
	log.Printf("[debrid-playback] TIMING: GetTorrentInfo (1st) took %v (elapsed: %v)", time.Since(getInfoStart), time.Since(resolveStart))

	// Select the most relevant media file (but send all files to trigger caching)
	selection := selectMediaFiles(info.Files, buildSelectionHints(candidate, info.Filename))
	if selection == nil {
		dropTorrent()
		return nil, fmt.Errorf("no media files found in torrent")
	}
	if selection.RejectionReason != "" {
		dropTorrent()
		return nil, fmt.Errorf("%s", selection.RejectionReason)
	}
	if len(selection.OrderedIDs) == 0 {
		dropTorrent()
		return nil, fmt.Errorf("no media files found in torrent")
	}

	if selection.PreferredID != "" {
		log.Printf("[debrid-playback] primary file candidate: %q (reason: %s, id=%s)", selection.PreferredLabel, selection.PreferredReason, selection.PreferredID)
	}

	fileSelection := strings.Join(selection.OrderedIDs, ",")
	log.Printf("[debrid-playback] selecting %d media files for caching: %s", len(selection.OrderedIDs), fileSelection)
	logSelectedFileDetails(info.Files, selection)

	selectStart := time.Now()
	if err := client.SelectFiles(ctx, torrentID, fileSelection); err != nil {
		dropTorrent()
		return nil, fmt.Errorf("select files: %w", err)
	}
	log.Printf("[debrid-playback] TIMING: SelectFiles took %v (elapsed: %v)", time.Since(selectStart), time.Since(resolveStart))

	// Get torrent info again to get download links
	getInfo2Start := time.Now()
	info, err = client.GetTorrentInfo(ctx, torrentID)
	if err != nil {
		dropTorrent()
		return nil, fmt.Errorf("get torrent info after selection: %w", err)
	}
	log.Printf("[debrid-playback] TIMING: GetTorrentInfo (2nd) took %v (elapsed: %v)", time.Since(getInfo2Start), time.Since(resolveStart))

	// Check if cached
	isCached := strings.ToLower(info.Status) == "downloaded"
	log.Printf("[debrid-playback] torrent %s status=%s cached=%t links=%d", torrentID, info.Status, isCached, len(info.Links))

	if !isCached {
		// Torrent is not cached - it may be downloading. We must remove it from the account
		// to avoid leaving orphaned downloads (especially important for Torbox).
		log.Printf("[debrid-playback] torrent %s is not cached (status=%s), removing from %s account", torrentID, info.Status, providerName)
		RememberUncached(providerName, infoHash, extractInfoHashFromMagnet(candidate.Link), info.Hash)
		dropTorrent()
		return nil, fmt.Errorf("torrent not cached (status: %s)", info.Status)
	}

	if len(info.Links) == 0 {
		dropTorrent()
		return nil, fmt.Errorf("no download links available")
	}

	restrictedLink, filename, preferredLinkIdx, matched := resolveRestrictedLink(info, selection.PreferredID)
	if !matched && selection.PreferredID != "" {
		log.Printf("[debrid-playback] preferred file id %s not found among %s links; defaulting to index %d", selection.PreferredID, providerName, preferredLinkIdx)
	}
	if filename != "" {
		log.Printf("[debrid-playback] resolved filename: %s", filename)
	}

	downloadURL := restrictedLink
	if selection.PreferredLabel != "" {
		log.Printf("[debrid-playback] using download link #%d for %q (reason: %s)", preferredLinkIdx, selection.PreferredLabel, selection.PreferredReason)
	} else {
		log.Printf("[debrid-playback] using download link #%d for selected file (id=%s)", preferredLinkIdx, selection.PreferredID)
	}

	if validatedURL, validatedFilename, err := validatePlayableRestrictedLink(ctx, client, restrictedLink, selection.PreferredLabel); err != nil {
		dropTorrent()
		return nil, err
	} else if validatedURL != "" {
		downloadURL = validatedURL
		if filename == "" && validatedFilename != "" {
			filename = validatedFilename
		}
	}

	// Keep torrent in provider for playback
	// Note: We don't delete the torrent here because we need it for streaming.
	// Mark it as active so concurrent health checks won't delete it.
	log.Printf("[debrid-playback] keeping torrent %s in %s for playback", torrentID, providerName)
	if s.healthService != nil {
		s.healthService.MarkTorrentActive(providerName, torrentID)
		// Auto-release after 5 minutes — long enough for probing and stream start,
		// after which the streaming provider has cached the unrestricted URL.
		go func(hs *HealthService, prov, tid string) {
			time.Sleep(5 * time.Minute)
			hs.MarkTorrentInactive(prov, tid)
		}(s.healthService, providerName, torrentID)
	}

	// Return webdavPath as a path that the streaming provider can recognize
	// Format: /debrid/{provider}/TORRENT_ID[/file/ID][/FILENAME]
	// This works with both web (/api/video/stream?path=...) and mobile (direct URL)
	// We append the filename so it can be displayed in the player UI
	webdavPath := fmt.Sprintf("/debrid/%s/%s", providerName, torrentID)
	if selection.PreferredID != "" {
		webdavPath = fmt.Sprintf("%s/file/%s", webdavPath, selection.PreferredID)
	}
	// Append filename for display purposes (will be ignored by streaming provider)
	if filename != "" {
		webdavPath = fmt.Sprintf("%s/%s", webdavPath, filename)
	}

	// If the link is an actual URL (not an internal reference like torrent_id:file_id),
	// verify it's accessible and check for archives
	isActualURL := strings.HasPrefix(downloadURL, "http://") || strings.HasPrefix(downloadURL, "https://")

	if isActualURL {
		// Check for unsupported archives
		if archiveExt := detectArchiveExtension(downloadURL); archiveExt != "" {
			dropTorrent()
			return nil, fmt.Errorf("download URL points to unsupported archive (%s)", archiveExt)
		}

		log.Printf("[debrid-playback] TIMING: selected link validated via provider unrestrict - total elapsed: %v", time.Since(resolveStart))

		// TODO: Re-enable HEAD verification if needed, or make it configurable
		// headStart := time.Now()
		// log.Printf("[debrid-playback] TIMING: verifying download URL is accessible")
		//
		// encodedDownloadURL, encErr := utils.EncodeURLWithSpaces(downloadURL)
		// if encErr != nil {
		// 	log.Printf("[debrid-playback] failed to encode download URL: %v", encErr)
		// 	encodedDownloadURL = downloadURL
		// }
		//
		// headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, encodedDownloadURL, nil)
		// if err != nil {
		// 	dropTorrent()
		// 	return nil, fmt.Errorf("failed to create HEAD request: %w", err)
		// }
		//
		// headResp, err := http.DefaultClient.Do(headReq)
		// if err != nil {
		// 	dropTorrent()
		// 	return nil, fmt.Errorf("download URL not accessible: %w", err)
		// }
		// defer headResp.Body.Close()
		//
		// if headResp.StatusCode >= 400 {
		// 	dropTorrent()
		// 	return nil, fmt.Errorf("download URL returned error status: %d %s", headResp.StatusCode, headResp.Status)
		// }
		//
		// log.Printf("[debrid-playback] TIMING: HEAD verify took %v (status: %d, total elapsed: %v)", time.Since(headStart), headResp.StatusCode, time.Since(resolveStart))
	} else {
		// For providers like Torbox that use internal references (torrent_id:file_id),
		// the actual URL is resolved at stream time via UnrestrictLink
		log.Printf("[debrid-playback] download link is internal reference, will be resolved at stream time: %s", downloadURL)
	}

	// Use the actual selected file size from the torrent info rather than the scraper-reported size.
	// For pack results, candidate.SizeBytes is the total pack size (e.g. 6.5GB for a season),
	// while the individual episode file is a different size (e.g. 6.9GB for one episode in higher quality).
	resolvedFileSize := preferredFileSize(info.Files, selection, candidate.SizeBytes)
	if resolvedFileSize != candidate.SizeBytes {
		log.Printf("[debrid-playback] using actual file size %d bytes (scraper reported %d bytes)", resolvedFileSize, candidate.SizeBytes)
	}

	resolution := &models.PlaybackResolution{
		QueueID:        0, // Debrid doesn't use queues
		WebDAVPath:     webdavPath,
		HealthStatus:   "cached",
		DebridProvider: providerName,
		FileSize:       resolvedFileSize,
		SourceNZBPath:  downloadURL, // Store the actual download URL here
	}

	log.Printf("[debrid-playback] resolution successful: webdavPath=%s downloadURL=%s", safeURLForLog(webdavPath), safeURLForLog(downloadURL))
	return resolution, nil
}
