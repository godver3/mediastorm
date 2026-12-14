package debrid

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/streamheaders"
	"novastream/models"
	"novastream/utils"
)

func (s *HealthService) checkHealth(ctx context.Context, result models.NZBResult, verifyUncached, quickOnly bool) (*DebridHealthCheck, error) {
	if s.cfg == nil {
		return nil, fmt.Errorf("health service not configured")
	}
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	healthCheckTimeout := debridHealthCheckTimeout(settings)

	if quickOnly && result.Attributes["preresolved"] == "true" {
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "skipped",
			Cached:       false,
			Provider:     result.Attributes["tracker"],
			ErrorMessage: "quick cache check unavailable for pre-resolved streams",
		}, nil
	}

	// Check if this is a pre-resolved stream (e.g., from AIOStreams)
	// Pre-resolved streams need to be probed to check if they're actually cached
	if result.Attributes["preresolved"] == "true" {
		streamURL := result.Attributes["stream_url"]
		if streamURL == "" {
			streamURL = result.Link
		}
		requestURL, requestHeaders := streamheaders.Extract(streamURL)
		preResolvedCacheKey := preResolvedHealthCacheKey(result)
		if rawName := strings.TrimSpace(result.Attributes["raw_name"]); rawName != "" {
			log.Printf("[debrid-health] pre-resolved raw display: title=%q raw_name=%q raw_title=%q tracker=%q scraper=%q",
				result.Title,
				rawName,
				strings.TrimSpace(result.Attributes["raw_title"]),
				strings.TrimSpace(result.Attributes["tracker"]),
				strings.TrimSpace(result.Attributes["scraper"]),
			)
		} else {
			log.Printf("[debrid-health] pre-resolved raw display: title=%q raw_title=%q tracker=%q scraper=%q",
				result.Title,
				strings.TrimSpace(result.Attributes["raw_title"]),
				strings.TrimSpace(result.Attributes["tracker"]),
				strings.TrimSpace(result.Attributes["scraper"]),
			)
		}
		if IsKnownPlaceholderURL(streamURL) {
			log.Printf("[debrid-health] pre-resolved stream %s is a known placeholder URL", result.Title)
			return &DebridHealthCheck{
				Healthy:      false,
				Status:       "not_cached",
				Cached:       false,
				Provider:     result.Attributes["tracker"],
				ErrorMessage: "stream points to a known placeholder URL",
			}, nil
		}
		log.Printf("[debrid-health] checking pre-resolved stream: %s", result.Title)

		// First, do a quick HEAD request to check if the URL is accessible
		// This catches 404s and other HTTP errors quickly without waiting for ffprobe
		if streamURL != "" {
			headCtx, headCancel := context.WithTimeout(ctx, healthCheckTimeout)
			defer headCancel()

			// Encode URL properly (handles spaces and special characters)
			encodedStreamURL, encErr := utils.EncodeURLWithSpaces(requestURL)
			if encErr != nil {
				log.Printf("[debrid-health] failed to encode stream URL: %v", encErr)
				encodedStreamURL = requestURL // Fall back without private fragment metadata
			}

			headReq, err := http.NewRequestWithContext(headCtx, http.MethodHead, encodedStreamURL, nil)
			if err == nil {
				headReq.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mediastorm/1.0)")
				streamheaders.Apply(headReq.Header, requestHeaders)
				if resp, err := http.DefaultClient.Do(headReq); err == nil {
					contentLength := resp.ContentLength
					contentType := resp.Header.Get("Content-Type")
					finalURL := resp.Request.URL.String()
					resp.Body.Close()

					log.Printf("[debrid-health] pre-resolved stream %s: HEAD status=%d content-length=%d content-type=%q final-url=%q",
						result.Title, resp.StatusCode, contentLength, contentType, safeURLForLog(finalURL))
					if IsKnownPlaceholderURL(finalURL) {
						log.Printf("[debrid-health] pre-resolved stream %s redirected to known placeholder URL", result.Title)
						return &DebridHealthCheck{
							Healthy:      false,
							Status:       "not_cached",
							Cached:       false,
							Provider:     result.Attributes["tracker"],
							ErrorMessage: "stream redirected to a known placeholder URL",
						}, nil
					}

					if resp.StatusCode == http.StatusNotFound {
						log.Printf("[debrid-health] pre-resolved stream %s returned 404 - treating as uncached", result.Title)
						return &DebridHealthCheck{
							Healthy:      false,
							Status:       "not_cached",
							Cached:       false,
							Provider:     result.Attributes["tracker"],
							ErrorMessage: "stream returned 404 (not found)",
						}, nil
					}
					// Some direct media hosts reject HEAD with 403 or 405 while serving
					// ranged GET requests normally. Verify a small range before rejecting
					// the stream; don't treat the HEAD error body's size as media size.
					if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusMethodNotAllowed {
						log.Printf("[debrid-health] pre-resolved stream %s: HEAD returned %d, trying ranged GET", result.Title, resp.StatusCode)
						placeholder, getStatus, getFinalURL, probeErr := probePreResolvedPlaceholderRedirect(ctx, encodedStreamURL, requestHeaders, healthCheckTimeout)
						if probeErr != nil {
							log.Printf("[debrid-health] placeholder redirect probe failed for pre-resolved stream %s: %v", result.Title, probeErr)
						} else {
							log.Printf("[debrid-health] pre-resolved stream %s: ranged GET status=%d final-url=%q placeholder=%t",
								result.Title, getStatus, safeURLForLog(getFinalURL), placeholder)
							if placeholder {
								return &DebridHealthCheck{
									Healthy:      false,
									Status:       "not_cached",
									Cached:       false,
									Provider:     result.Attributes["tracker"],
									ErrorMessage: "stream redirected to an unavailable-content placeholder",
								}, nil
							}
							if getStatus >= 400 {
								return &DebridHealthCheck{
									Healthy:      false,
									Status:       "not_cached",
									Cached:       false,
									Provider:     result.Attributes["tracker"],
									ErrorMessage: fmt.Sprintf("stream returned HTTP %d", getStatus),
								}, nil
							}
						}
					} else if resp.StatusCode >= 500 && isInternetArchiveDirectStream(result, streamURL) {
						log.Printf("[debrid-health] pre-resolved Internet Archive stream %s returned HEAD HTTP %d - trying ranged GET fallback", result.Title, resp.StatusCode)
						if ok, status, contentLength, contentType := probePreResolvedRange(ctx, encodedStreamURL, requestHeaders); ok {
							log.Printf("[debrid-health] pre-resolved Internet Archive stream %s verified by ranged GET: status=%d content-length=%d content-type=%q", result.Title, status, contentLength, contentType)
							return &DebridHealthCheck{
								Healthy:  true,
								Status:   "cached",
								Cached:   true,
								Provider: result.Attributes["tracker"],
							}, nil
						} else {
							log.Printf("[debrid-health] pre-resolved Internet Archive stream %s ranged GET fallback failed: status=%d content-length=%d content-type=%q", result.Title, status, contentLength, contentType)
						}
						return &DebridHealthCheck{
							Healthy:      false,
							Status:       "not_cached",
							Cached:       false,
							Provider:     result.Attributes["tracker"],
							ErrorMessage: fmt.Sprintf("stream returned HTTP %d", resp.StatusCode),
						}, nil
					} else if resp.StatusCode >= 400 {
						log.Printf("[debrid-health] pre-resolved stream %s returned HTTP %d - treating as uncached", result.Title, resp.StatusCode)
						return &DebridHealthCheck{
							Healthy:      false,
							Status:       "not_cached",
							Cached:       false,
							Provider:     result.Attributes["tracker"],
							ErrorMessage: fmt.Sprintf("stream returned HTTP %d", resp.StatusCode),
						}, nil
					} else {
						// Only check content-length for successful HEAD responses (2xx/3xx)
						// Real video files are typically > 10MB, placeholders are usually < 1MB
						if contentLength > 0 && contentLength < 1*1024*1024 {
							log.Printf("[debrid-health] pre-resolved stream %s has suspiciously small size (%d bytes) - likely a placeholder", result.Title, contentLength)
							return &DebridHealthCheck{
								Healthy:      false,
								Status:       "not_cached",
								Cached:       false,
								Provider:     result.Attributes["tracker"],
								ErrorMessage: fmt.Sprintf("stream too small (%d bytes) - likely a placeholder", contentLength),
							}, nil
						}
					}
				} else {
					log.Printf("[debrid-health] HEAD request failed for pre-resolved stream %s: %v", result.Title, err)
				}
			}
		}

		healthResult := &DebridHealthCheck{
			Healthy:  true,
			Status:   "cached",
			Cached:   true,
			Provider: result.Attributes["tracker"],
		}

		// Prefer the shared full prober so prequeue can reuse the exact result.
		// Retain the local track probe as a fallback for callers that do not wire
		// the video handler into this service.
		if streamURL != "" && (s.fullProber != nil || s.ffprobePath != "") {
			var (
				tracks     *TrackProbeResult
				mediaProbe *models.VideoFullResult
				err        error
			)
			if s.fullProber != nil {
				probeCtx, probeCancel := context.WithTimeout(ctx, healthCheckTimeout)
				mediaProbe, err = s.fullProber.ProbeVideoFull(probeCtx, streamURL)
				probeCancel()
				if err == nil && mediaProbe != nil {
					tracks = trackProbeResultFromMediaProbe(mediaProbe)
				} else if err == nil {
					err = fmt.Errorf("full media probe returned no result")
				}
			} else {
				tracks, err = s.probeAllTracksWithTimeout(ctx, streamURL, healthCheckTimeout)
			}
			if err != nil {
				log.Printf("[debrid-health] probe failed for pre-resolved stream %s: %v", result.Title, err)
				if cached, ok := s.cachedPreResolvedHealth(preResolvedCacheKey); ok {
					cached.TrackProbeError = appendProbeNote(cached.TrackProbeError, fmt.Sprintf("recent probe failed: %v", err))
					log.Printf("[debrid-health] using recent positive pre-resolved health cache for %s after probe failure", result.Title)
					return cached, nil
				}
				return &DebridHealthCheck{
					Healthy:      false,
					Status:       "not_cached",
					Cached:       false,
					Provider:     result.Attributes["tracker"],
					ErrorMessage: fmt.Sprintf("probe failed: %v", err),
				}, nil
			}
			if len(tracks.AudioTracks) == 0 {
				log.Printf("[debrid-health] pre-resolved stream %s has 0 audio streams - treating as uncached placeholder", result.Title)
				return &DebridHealthCheck{
					Healthy:      false,
					Status:       "not_cached",
					Cached:       false,
					Provider:     result.Attributes["tracker"],
					ErrorMessage: "stream appears to be a placeholder (no audio streams)",
				}, nil
			}
			healthResult.AudioTracks = tracks.AudioTracks
			healthResult.SubtitleTracks = tracks.SubtitleTracks
			healthResult.MediaProbe = cloneVideoFullResult(mediaProbe)
			log.Printf("[debrid-health] pre-resolved stream %s verified with %d audio streams", result.Title, len(tracks.AudioTracks))
		}

		s.rememberPreResolvedHealth(preResolvedCacheKey, healthResult)
		return healthResult, nil
	}

	// Extract info hash from result attributes (may be empty for torrent file uploads)
	infoHash := strings.TrimSpace(result.Attributes["infoHash"])
	if infoHash == "" {
		// Try to extract from magnet link
		if strings.HasPrefix(strings.ToLower(result.Link), "magnet:") {
			infoHash = extractInfoHashFromMagnet(result.Link)
		}
	}

	// Check if we have a torrent URL (for cases without magnet/infohash)
	torrentURL := strings.TrimSpace(result.Attributes["torrentURL"])

	// We need either infohash/magnet or torrent URL
	hasMagnet := strings.HasPrefix(strings.ToLower(result.Link), "magnet:")
	if infoHash == "" && !hasMagnet && torrentURL == "" {
		status := "error"
		if quickOnly {
			status = "skipped"
		}
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       status,
			Cached:       false,
			ErrorMessage: "missing info hash and no torrent URL available",
		}, nil
	}

	settings = config.FilterSettingsForProfile(settings, strings.TrimSpace(result.Attributes["profileId"]))

	if !verifyUncached && infoHash != "" {
		if quickResults, ok := s.checkQuickCacheAcrossProvidersBulk(ctx, settings, []models.NZBResult{result}); ok && len(quickResults) == 1 {
			return quickResults[0], nil
		}
	}

	if quickOnly {
		return &DebridHealthCheck{
			Healthy:      false,
			Status:       "skipped",
			Cached:       false,
			InfoHash:     infoHash,
			ErrorMessage: "quick cache check unavailable for enabled debrid providers",
		}, nil
	}

	return s.checkHealthAcrossProviders(ctx, settings, result, infoHash, torrentURL, verifyUncached)
}

func trackProbeResultFromMediaProbe(probe *models.VideoFullResult) *TrackProbeResult {
	result := &TrackProbeResult{
		AudioTracks:    make([]AudioTrackInfo, 0, len(probe.AudioStreams)),
		SubtitleTracks: make([]SubtitleTrackInfo, 0, len(probe.SubtitleStreams)),
	}
	for _, track := range probe.AudioStreams {
		result.AudioTracks = append(result.AudioTracks, AudioTrackInfo{
			Index: track.Index, Language: track.Language, Codec: track.Codec,
			Profile: track.Profile, Title: track.Title,
		})
	}
	for _, track := range probe.SubtitleStreams {
		bitmapType, isBitmap := bitmapSubtitleCodecs[strings.ToLower(strings.TrimSpace(track.Codec))]
		result.SubtitleTracks = append(result.SubtitleTracks, SubtitleTrackInfo{
			Index: track.Index, Language: track.Language, Codec: track.Codec,
			Title: track.Title, Forced: track.IsForced, IsBitmap: isBitmap, BitmapType: bitmapType,
		})
	}
	return result
}

// checkHealthAcrossProviders performs the mutating add/check/remove health probe
// on every enabled provider. A cached result from any provider makes the item
// cached and playable, regardless of failures or misses elsewhere.
func (s *HealthService) checkHealthAcrossProviders(ctx context.Context, settings config.Settings, result models.NZBResult, infoHash, torrentURL string, verifyUncached bool) (*DebridHealthCheck, error) {
	type configuredProvider struct {
		name   string
		client Provider
	}
	providers := make([]configuredProvider, 0, len(settings.Streaming.DebridProviders))
	for i := range settings.Streaming.DebridProviders {
		providerConfig := &settings.Streaming.DebridProviders[i]
		if !providerConfig.Enabled || strings.TrimSpace(providerConfig.APIKey) == "" {
			continue
		}
		client, err := NewProviderFromSettings(*providerConfig)
		if err != nil {
			log.Printf("[debrid-health] skipping provider %q: %v", providerConfig.Name, err)
			continue
		}
		providers = append(providers, configuredProvider{name: client.Name(), client: client})
	}
	if len(providers) == 0 {
		return &DebridHealthCheck{Status: "error", InfoHash: infoHash, ErrorMessage: "no debrid provider configured or enabled"}, nil
	}

	type providerHealthResult struct {
		name   string
		health *DebridHealthCheck
		err    error
	}
	results := make(chan providerHealthResult, len(providers))
	for _, provider := range providers {
		go func(provider configuredProvider) {
			health, err := s.checkProviderHealth(ctx, provider.client, result, infoHash, torrentURL, verifyUncached)
			results <- providerHealthResult{name: provider.name, health: health, err: err}
		}(provider)
	}

	var cached *DebridHealthCheck
	allNotCached := true
	errors := make([]string, 0, len(providers))
	for range providers {
		providerResult := <-results
		if providerResult.err != nil {
			allNotCached = false
			errors = append(errors, fmt.Sprintf("%s: %v", providerResult.name, providerResult.err))
			continue
		}
		if providerResult.health != nil && providerResult.health.Cached {
			if cached == nil {
				cached = providerResult.health
			}
			continue
		}
		if providerResult.health == nil || providerResult.health.Status != "not_cached" {
			allNotCached = false
			if providerResult.health != nil && providerResult.health.ErrorMessage != "" {
				errors = append(errors, fmt.Sprintf("%s: %s", providerResult.name, providerResult.health.ErrorMessage))
			}
		}
	}
	if cached != nil {
		log.Printf("[debrid-health] multi-provider health result cached=true provider=%s", cached.Provider)
		return cached, nil
	}
	if allNotCached {
		return &DebridHealthCheck{Healthy: false, Status: "not_cached", Cached: false, Provider: "all", InfoHash: infoHash}, nil
	}
	return &DebridHealthCheck{
		Healthy:      false,
		Status:       "error",
		Cached:       false,
		Provider:     "multiple",
		InfoHash:     infoHash,
		ErrorMessage: "no provider confirmed a cached copy: " + strings.Join(errors, "; "),
	}, nil
}

func shouldUseQuickTorboxCacheCheck(providers []config.DebridProviderSettings, selected *config.DebridProviderSettings, requestedProvider, infoHash string) bool {
	if selected == nil || strings.TrimSpace(infoHash) == "" {
		return false
	}
	if requestedProvider != "" && !strings.EqualFold(requestedProvider, "torbox") {
		return false
	}
	if !strings.EqualFold(selected.Provider, "torbox") {
		return false
	}

	return selected.Enabled && strings.TrimSpace(selected.APIKey) != ""
}

// QuickCacheKey returns the provider+info-hash key used to dedupe quick cache
// checks, or "" when the result has no info hash (no safe quick check).
func QuickCacheKey(result models.NZBResult) string {
	return quickCacheDedupKey(result)
}

func quickCacheDedupKey(result models.NZBResult) string {
	provider := strings.ToLower(strings.TrimSpace(result.Attributes["provider"]))
	infoHash := quickCacheInfoHash(result)
	if infoHash == "" {
		return ""
	}
	return provider + ":" + infoHash
}

func quickCacheInfoHash(result models.NZBResult) string {
	infoHash := strings.ToLower(strings.TrimSpace(result.Attributes["infoHash"]))
	if infoHash == "" && strings.HasPrefix(strings.ToLower(result.Link), "magnet:") {
		infoHash = extractInfoHashFromMagnet(result.Link)
	}
	return infoHash
}

func debridHealthCheckTimeout(settings config.Settings) time.Duration {
	timeoutSec := settings.Streaming.HealthCheckTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	return time.Duration(timeoutSec) * time.Second
}
