package debrid

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"path"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	// "novastream/utils" // TESTING: commented out while HEAD verification is disabled
)

// resolveSingleProvider handles resolution when a specific provider is requested or only one is enabled.
func (s *PlaybackService) resolveSingleProvider(
	ctx context.Context,
	candidate models.NZBResult,
	explicitProvider string,
	settings config.Settings,
	infoHash, torrentURL string,
) (*models.PlaybackResolution, error) {
	var providerConfig *config.DebridProviderSettings
	for i := range settings.Streaming.DebridProviders {
		p := &settings.Streaming.DebridProviders[i]
		if !p.Enabled || strings.TrimSpace(p.APIKey) == "" {
			continue
		}
		// If provider specified, match it; otherwise use first enabled
		if explicitProvider == "" || strings.EqualFold(p.Provider, explicitProvider) {
			providerConfig = p
			break
		}
	}

	if providerConfig == nil {
		if explicitProvider == "" {
			return nil, fmt.Errorf("no debrid provider configured or enabled")
		}
		return nil, fmt.Errorf("provider %q not configured or not enabled", explicitProvider)
	}
	if err := realDebridRestrictionForCandidate(settings, *providerConfig, candidate); err != nil {
		log.Printf("[debrid-playback] %s; title=%q", err, strings.TrimSpace(candidate.Title))
		return nil, err
	}

	// Get provider from registry
	client, err := NewProviderFromSettings(*providerConfig)
	if err != nil {
		return nil, err
	}
	client = s.circuit.wrap(client)

	if shouldUseQuickTorboxCacheCheck(settings.Streaming.DebridProviders, providerConfig, explicitProvider, infoHash) {
		cached, err := client.CheckInstantAvailability(ctx, infoHash)
		if err != nil {
			return nil, fmt.Errorf("torbox quick cache check: %w", err)
		}
		log.Printf("[debrid-playback] torbox quick cache check hash=%s cached=%t", infoHash, cached)
		if !cached {
			return nil, fmt.Errorf("torrent not cached on torbox")
		}
	}

	return s.resolveWithProvider(ctx, client, candidate, infoHash, torrentURL)
}

// completeResolution finishes resolution for a winning provider from multi-provider check.
// The torrent is already added and verified as cached, we just need to get links and build the path.
func (s *PlaybackService) completeResolution(
	ctx context.Context,
	client Provider,
	torrentID string,
	candidate models.NZBResult,
) (*models.PlaybackResolution, error) {
	providerName := client.Name()
	log.Printf("[debrid-playback] completing resolution with %s torrent %s", providerName, torrentID)

	// Get torrent info to get file list and links
	info, err := client.GetTorrentInfo(ctx, torrentID)
	if err != nil {
		_ = client.DeleteTorrent(ctx, torrentID)
		return nil, fmt.Errorf("get torrent info: %w", err)
	}

	// Select the most relevant media file
	selection := selectMediaFiles(info.Files, buildSelectionHints(candidate, info.Filename))
	if selection == nil || len(selection.OrderedIDs) == 0 {
		_ = client.DeleteTorrent(ctx, torrentID)
		return nil, fmt.Errorf("no media files found in torrent")
	}

	if selection.PreferredID != "" {
		log.Printf("[debrid-playback] primary file candidate: %q (reason: %s, id=%s)", selection.PreferredLabel, selection.PreferredReason, selection.PreferredID)
	}

	logSelectedFileDetails(info.Files, selection)

	if len(info.Links) == 0 {
		_ = client.DeleteTorrent(ctx, torrentID)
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
		_ = client.DeleteTorrent(ctx, torrentID)
		return nil, err
	} else if validatedURL != "" {
		downloadURL = validatedURL
		if filename == "" && validatedFilename != "" {
			filename = validatedFilename
		}
	}

	log.Printf("[debrid-playback] keeping torrent %s in %s for playback", torrentID, providerName)
	if s.healthService != nil {
		s.healthService.MarkTorrentActive(providerName, torrentID)
		go func(hs *HealthService, prov, tid string) {
			time.Sleep(5 * time.Minute)
			hs.MarkTorrentInactive(prov, tid)
		}(s.healthService, providerName, torrentID)
	}

	// Build WebDAV path
	webdavPath := fmt.Sprintf("/debrid/%s/%s", providerName, torrentID)
	if selection.PreferredID != "" {
		webdavPath = fmt.Sprintf("%s/file/%s", webdavPath, selection.PreferredID)
	}
	if filename != "" {
		webdavPath = fmt.Sprintf("%s/%s", webdavPath, filename)
	}

	// Verify download URL if it's an actual URL
	isActualURL := strings.HasPrefix(downloadURL, "http://") || strings.HasPrefix(downloadURL, "https://")

	if isActualURL {
		if archiveExt := detectArchiveExtension(downloadURL); archiveExt != "" {
			_ = client.DeleteTorrent(ctx, torrentID)
			return nil, fmt.Errorf("download URL points to unsupported archive (%s)", archiveExt)
		}

		log.Printf("[debrid-playback] selected link validated via provider unrestrict for multi-provider resolution")
	} else {
		log.Printf("[debrid-playback] download link is internal reference, will be resolved at stream time: %s", downloadURL)
	}

	resolvedFileSize := preferredFileSize(info.Files, selection, candidate.SizeBytes)
	if resolvedFileSize != candidate.SizeBytes {
		log.Printf("[debrid-playback] using actual file size %d bytes (scraper reported %d bytes)", resolvedFileSize, candidate.SizeBytes)
	}

	resolution := &models.PlaybackResolution{
		QueueID:        0,
		WebDAVPath:     webdavPath,
		HealthStatus:   "cached",
		DebridProvider: providerName,
		FileSize:       resolvedFileSize,
		SourceNZBPath:  downloadURL,
	}

	log.Printf("[debrid-playback] resolution successful: webdavPath=%s downloadURL=%s", safeURLForLog(webdavPath), safeURLForLog(downloadURL))
	return resolution, nil
}

func detectArchiveExtension(downloadURL string) string {
	if strings.TrimSpace(downloadURL) == "" {
		return ""
	}
	parsed, err := url.Parse(downloadURL)
	if err != nil {
		return ""
	}
	ext := strings.ToLower(path.Ext(parsed.Path))
	switch ext {
	case ".rar", ".zip", ".7z", ".tar", ".tar.gz", ".tgz":
		return ext
	default:
		return ""
	}
}

func validatePlayableRestrictedLink(ctx context.Context, client Provider, restrictedLink, label string) (string, string, error) {
	link := strings.TrimSpace(restrictedLink)
	if link == "" {
		return "", "", fmt.Errorf("selected file has no download link")
	}
	if !(strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://")) {
		return "", "", nil
	}
	if archiveExt := detectArchiveExtension(link); archiveExt != "" {
		return "", "", fmt.Errorf("download URL points to unsupported archive (%s)", archiveExt)
	}

	unrestricted, err := client.UnrestrictLink(ctx, link)
	if err != nil {
		if IsBlockedContentError(err) {
			if strings.TrimSpace(label) != "" {
				return "", "", fmt.Errorf("selected file blocked by provider (%s): %w", label, err)
			}
			return "", "", fmt.Errorf("selected file blocked by provider: %w", err)
		}
		return "", "", fmt.Errorf("validate selected file link: %w", err)
	}
	if unrestricted == nil || strings.TrimSpace(unrestricted.DownloadURL) == "" {
		return "", "", fmt.Errorf("provider returned no download URL for selected file")
	}
	if archiveExt := detectArchiveExtension(unrestricted.DownloadURL); archiveExt != "" {
		return "", "", fmt.Errorf("download URL points to unsupported archive (%s)", archiveExt)
	}
	return unrestricted.DownloadURL, unrestricted.Filename, nil
}

// preferredFileSize returns the byte size of the preferred file from the torrent's file list.
// Falls back to the candidate's scraper-reported size if the preferred file can't be found.
// This is important for pack results where candidate.SizeBytes is the total pack size,
// but the actual selected file is much smaller (or a different size).
func preferredFileSize(files []File, selection *mediaFileSelection, fallback int64) int64 {
	if selection == nil || selection.PreferredID == "" {
		return fallback
	}
	for _, f := range files {
		if fmt.Sprintf("%d", f.ID) == selection.PreferredID {
			if f.Bytes > 0 {
				return f.Bytes
			}
			return fallback
		}
	}
	return fallback
}

func logSelectedFileDetails(files []File, selection *mediaFileSelection) {
	if selection == nil {
		log.Printf("[debrid-playback] no media file selection available to log")
		return
	}

	if len(selection.OrderedIDs) == 0 {
		log.Printf("[debrid-playback] selection contained zero file IDs")
		return
	}

	fileLookup := make(map[string]File, len(files))
	for _, file := range files {
		fileLookup[fmt.Sprintf("%d", file.ID)] = file
	}

	log.Printf("[debrid-playback] detailed selected files (preferred id=%s):", selection.PreferredID)
	for idx, id := range selection.OrderedIDs {
		file, ok := fileLookup[id]
		preferred := selection.PreferredID == id
		if !ok {
			log.Printf("[debrid-playback]   #%d id=%s preferred=%t (details unavailable from provider)", idx+1, id, preferred)
			continue
		}

		sizeMB := float64(file.Bytes) / (1024 * 1024)
		log.Printf(
			"[debrid-playback]   #%d id=%s preferred=%t path=%q size=%d bytes (~%.2f MB) selected=%t",
			idx+1,
			id,
			preferred,
			file.Path,
			file.Bytes,
			sizeMB,
			file.Selected == 1,
		)
	}
}

// CheckHealthQuick performs a quick cached check without adding/removing torrents.
// This is useful for filtering search results or auto-selection.
func (s *PlaybackService) CheckHealthQuick(ctx context.Context, candidate models.NZBResult) (*DebridHealthCheck, error) {
	// Quick check - don't verify by adding
	return s.healthService.CheckHealth(ctx, candidate, false)
}

// CheckHealthFull verifies cache status by allowing provider add/check probing.
func (s *PlaybackService) CheckHealthFull(ctx context.Context, candidate models.NZBResult) (*DebridHealthCheck, error) {
	return s.healthService.CheckHealth(ctx, candidate, true)
}

// CheckQuickCacheOnly performs only provider-native instant cache checks.
// It never adds/removes torrents and returns status=skipped when unavailable.
func (s *PlaybackService) CheckQuickCacheOnly(ctx context.Context, candidate models.NZBResult) (*DebridHealthCheck, error) {
	return s.healthService.CheckQuickCacheOnly(ctx, candidate)
}

// CheckQuickCacheOnlyBulk performs safe quick cache checks for multiple candidates.
func (s *PlaybackService) CheckQuickCacheOnlyBulk(ctx context.Context, candidates []models.NZBResult) ([]*DebridHealthCheck, error) {
	return s.healthService.CheckQuickCacheOnlyBulk(ctx, candidates)
}

// FilterCachedResults filters a list of results to only include cached debrid items.
// This is useful for auto-selection or pre-filtering search results.
// Only checks the first 3 results to minimize API calls.
func (s *PlaybackService) FilterCachedResults(ctx context.Context, results []models.NZBResult) []models.NZBResult {
	var cached []models.NZBResult

	log.Printf("[debrid-playback] filtering %d results for cached items (checking first 3 only)", len(results))

	checked := 0
	for i, result := range results {
		// Only check debrid items
		if result.ServiceType != models.ServiceTypeDebrid {
			log.Printf("[debrid-playback] [%d/%d] skipping non-debrid result: %s", i+1, len(results), result.Title)
			continue
		}

		// Only check first 3 debrid results to minimize API calls
		if checked >= 3 {
			log.Printf("[debrid-playback] reached limit of 3 health checks, skipping remaining results")
			break
		}
		checked++

		health, err := s.CheckHealthQuick(ctx, result)
		if err != nil {
			log.Printf("[debrid-playback] [%d/%d] health check failed for %s: %v", i+1, len(results), result.Title, err)
			continue
		}

		if health == nil {
			log.Printf("[debrid-playback] [%d/%d] health check returned nil for %s", i+1, len(results), result.Title)
			continue
		}

		if health.Status == "error" && health.ErrorMessage != "" {
			log.Printf("[debrid-playback] [%d/%d] %s: healthy=%t cached=%t status=%s error=%q",
				i+1, len(results), result.Title, health.Healthy, health.Cached, health.Status, health.ErrorMessage)
		} else {
			log.Printf("[debrid-playback] [%d/%d] %s: healthy=%t cached=%t status=%s",
				i+1, len(results), result.Title, health.Healthy, health.Cached, health.Status)
		}

		if health.Healthy && health.Cached {
			cached = append(cached, result)
		}
	}

	log.Printf("[debrid-playback] filtered results: %d cached out of %d checked", len(cached), checked)
	return cached
}

// cloneAttributes returns a shallow copy of the map so per-episode mutations are safe.
func cloneAttributes(src map[string]string) map[string]string {
	if src == nil {
		return map[string]string{}
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
