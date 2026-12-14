package handlers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/netproxy"
	"novastream/internal/requestsecurity"
	"novastream/models"
)

// liveEPGTitleSearcher is the guide's programme-title search (epg.Service).
type liveEPGTitleSearcher interface {
	ChannelsAiring(channelIDs []string, from, to time.Time, match func(title string) bool) map[string]struct{}
}

func filterLiveChannelsByText(
	channels []LiveChannel,
	filterText string,
	favoriteIDs map[string]struct{},
	epgService LiveEPGNowPlayingProvider,
	epgTimeOffset time.Duration,
) []LiveChannel {
	query := liveSearchKey(filterText)
	if query == "" {
		return channels
	}

	matches := make(map[string]struct{}, len(channels))
	channelIDs := make([]string, 0, len(channels))
	channelIDsToLiveIDs := make(map[string][]string, len(channels))
	for _, channel := range channels {
		if _, favorite := favoriteIDs[channel.ID]; favorite {
			matches[channel.ID] = struct{}{}
			continue
		}
		if strings.Contains(liveSearchKey(channel.Name), query) {
			matches[channel.ID] = struct{}{}
			continue
		}
		if epgService != nil && strings.TrimSpace(channel.TvgID) != "" {
			channelIDs = append(channelIDs, channel.TvgID)
			lookupID := strings.ToLower(channel.TvgID)
			channelIDsToLiveIDs[lookupID] = append(channelIDsToLiveIDs[lookupID], channel.ID)
		}
	}

	if len(channelIDs) > 0 {
		if airing, ok := epgService.(liveEPGTitleSearcher); ok {
			now := time.Now().UTC().Add(-epgTimeOffset)
			found := airing.ChannelsAiring(channelIDs, now, now.Add(liveProgramSearchWindow), func(title string) bool {
				return strings.Contains(liveSearchKey(title), query)
			})
			for tvgID := range found {
				for _, channelID := range channelIDsToLiveIDs[strings.ToLower(tvgID)] {
					matches[channelID] = struct{}{}
				}
			}
			channelIDs = nil
		}
	}
	if len(channelIDs) > 0 {
		for _, nowPlaying := range epgService.GetNowPlaying(channelIDs, -epgTimeOffset) {
			currentMatches := nowPlaying.Current != nil && strings.Contains(liveSearchKey(nowPlaying.Current.Title), query)
			nextMatches := nowPlaying.Next != nil && strings.Contains(liveSearchKey(nowPlaying.Next.Title), query)
			if !currentMatches && !nextMatches {
				continue
			}
			for _, channelID := range channelIDsToLiveIDs[strings.ToLower(nowPlaying.ChannelID)] {
				matches[channelID] = struct{}{}
			}
		}
	}

	filtered := make([]LiveChannel, 0, len(matches))
	for _, channel := range channels {
		if _, match := matches[channel.ID]; match {
			filtered = append(filtered, channel)
		}
	}
	return filtered
}

// fillLogosFromGuide gives logo-less channels their guide icon. HDHomeRun's
// lineup.m3u carries no tvg-logo; its XMLTV guide has the station logos. The
// slice is copied first because it can share the cached channel list.
func fillLogosFromGuide(channels []LiveChannel, epgService LiveEPGNowPlayingProvider) []LiveChannel {
	guide, ok := epgService.(interface {
		ChannelIcons(channelIDs []string) map[string]string
	})
	if !ok {
		return channels
	}
	var lookupIDs []string
	for _, channel := range channels {
		if strings.TrimSpace(channel.Logo) == "" && strings.TrimSpace(channel.TvgID) != "" {
			lookupIDs = append(lookupIDs, channel.TvgID)
		}
	}
	if len(lookupIDs) == 0 {
		return channels
	}
	icons := guide.ChannelIcons(lookupIDs)
	if len(icons) == 0 {
		return channels
	}
	filled := append([]LiveChannel(nil), channels...)
	for i, channel := range filled {
		if strings.TrimSpace(channel.Logo) == "" {
			filled[i].Logo = icons[channel.TvgID]
		}
	}
	return filled
}

func orderFavoriteChannelsFirst(channels []LiveChannel, favoriteIDs map[string]struct{}) []LiveChannel {
	if len(favoriteIDs) == 0 {
		return channels
	}

	ordered := make([]LiveChannel, 0, len(channels))
	for _, channel := range channels {
		if _, favorite := favoriteIDs[channel.ID]; favorite {
			ordered = append(ordered, channel)
		}
	}
	for _, channel := range channels {
		if _, favorite := favoriteIDs[channel.ID]; !favorite {
			ordered = append(ordered, channel)
		}
	}
	return ordered
}

// fetchPlaylistContents fetches the M3U playlist from the given URL.
func (h *LiveHandler) fetchPlaylistContents(ctx context.Context, playlistURL, proxyURL string) (string, error) {
	if strings.TrimSpace(playlistURL) == "" {
		return "", errors.New("no playlist URL configured")
	}

	targetURL, err := h.parseRemoteURL(ctx, playlistURL)
	if err != nil {
		return "", err
	}

	// Check cache first
	cacheKey := h.getCacheKey(targetURL.String() + "\x00" + proxyURL)
	cachedData, _, err := h.getFromCache(cacheKey)
	if err == nil && cachedData != nil {
		log.Printf("[live] serving playlist from cache for channels endpoint")
		return string(cachedData), nil
	}

	// Fetch from source
	log.Printf("[live] fetching playlist from: %s", targetURL.String())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return "", fmt.Errorf("failed to construct playlist request: %w", err)
	}
	// Some providers block requests lacking a recognized player/browser
	// User-Agent, so set the same UA used for stream playback.
	req.Header.Set("User-Agent", liveStreamUserAgent)

	resp, err := h.discoveryClient(h.liveHTTPClient(proxyURL), proxyURL, time.Minute).Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download playlist: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		return "", metadataResponseError(resp)
	}

	limited := io.LimitReader(resp.Body, h.maxSize+1)
	body, err := io.ReadAll(limited)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("failed to read playlist: %w", err)
	}

	if int64(len(body)) > h.maxSize {
		return "", errors.New("playlist exceeds size limit")
	}

	// Cache the playlist
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = playlistContentTypePlain
	}
	if err := h.saveToCache(cacheKey, body, contentType); err != nil {
		log.Printf("[live] failed to cache playlist: %v", err)
	}

	return string(body), nil
}

func (h *LiveHandler) fetchM3UCategories(ctx context.Context, playlistURL, proxyURL string) ([]CategoryInfo, error) {
	if strings.TrimSpace(playlistURL) == "" {
		return nil, errors.New("no playlist URL configured")
	}

	targetURL, err := h.parseRemoteURL(ctx, playlistURL)
	if err != nil {
		return nil, err
	}

	cacheKey := h.getCacheKey(targetURL.String())
	if cachedData, _, err := h.getFromCache(cacheKey); err == nil && cachedData != nil {
		return extractCategories(parseM3UPlaylist(string(cachedData))), nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to construct playlist request: %w", err)
	}

	resp, err := h.discoveryClient(h.livePlaylistScanHTTPClient(proxyURL), proxyURL, time.Minute).Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download playlist: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, metadataResponseError(resp)
	}

	var counts categoryCounter
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	pendingGroup := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF") {
			pendingGroup = ""
			parts := strings.SplitN(line, "#EXTINF:", 2)
			if len(parts) < 2 {
				continue
			}
			metadataPart, _ := splitM3ULine(parts[1])
			matches := attributeRegex.FindAllStringSubmatch(metadataPart, -1)
			for _, match := range matches {
				if len(match) == 3 && strings.EqualFold(match[1], "group-title") {
					pendingGroup = strings.TrimSpace(match[2])
					break
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if pendingGroup != "" {
			counts.add(pendingGroup, 1)
			pendingGroup = ""
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read playlist categories: %w", err)
	}

	return counts.infos(), nil
}

func (h *LiveHandler) liveHTTPClient(proxyURL string) *http.Client {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return h.client
	}
	client, err := netproxy.NewHTTPClient(defaultPlaylistTimeout, proxyURL)
	if err != nil {
		log.Printf("[live] invalid proxy URL %q: %v", proxyURL, err)
		return h.client
	}
	return secureLiveRedirects(client, configuredProfileLiveHostPolicy(h.cfgManager, h.userSettingsSvc))
}

func (h *LiveHandler) livePlaylistScanHTTPClient(proxyURL string) *http.Client {
	client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{
		ResponseHeaderTimeout: defaultPlaylistTimeout,
	}, proxyURL)
	if err != nil {
		log.Printf("[live] invalid playlist scan proxy URL %q: %v", proxyURL, err)
		client, _ = netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{
			ResponseHeaderTimeout: defaultPlaylistTimeout,
		}, "")
	}
	return secureLiveRedirects(client, configuredProfileLiveHostPolicy(h.cfgManager, h.userSettingsSvc))
}

func (h *LiveHandler) liveStreamHTTPClient(proxyURL string) *http.Client {
	return h.liveStreamHTTPClientWithTimeout(proxyURL, defaultStreamOpenTimeout)
}

func (h *LiveHandler) liveStreamHTTPClientWithTimeout(proxyURL string, headerTimeout time.Duration) *http.Client {
	client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{
		ResponseHeaderTimeout: headerTimeout,
	}, proxyURL)
	if err != nil {
		log.Printf("[live] invalid stream proxy URL %q: %v", proxyURL, err)
		client, _ = netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{
			ResponseHeaderTimeout: headerTimeout,
		}, "")
	}
	return secureLiveRedirects(client, configuredProfileLiveHostPolicy(h.cfgManager, h.userSettingsSvc))
}

func configuredLiveHostPolicy(manager *config.Manager) requestsecurity.RestrictedHostPolicy {
	if manager == nil {
		return nil
	}
	return configuredProviderHostPolicy(manager)
}

func secureLiveRedirects(client *http.Client, policy requestsecurity.RestrictedHostPolicy) *http.Client {
	return secureLiveRedirectsWithPolicyProvider(client, func() requestsecurity.RestrictedHostPolicy {
		return policy
	})
}

func secureLiveRedirectsWithPolicyProvider(client *http.Client, policyProvider func() requestsecurity.RestrictedHostPolicy) *http.Client {
	if client == nil {
		return requestsecurity.NewSafeHTTPClientWithPolicyProvider(defaultPlaylistTimeout, 10, policyProvider)
	}
	copyClient := *client
	previous := copyClient.CheckRedirect
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if err := requestsecurity.ValidateOutboundURL(req.Context(), req.URL.String(), policyProvider()); err != nil {
			return err
		}
		if previous != nil {
			return previous(req, via)
		}
		return nil
	}
	return &copyClient
}

// WarmPlaylistCache fetches configured Live TV sources so later category/channel
// requests can use the backend playlist cache.
func (h *LiveHandler) WarmPlaylistCache(ctx context.Context) (int, error) {
	if h.cfgManager == nil {
		return 0, errors.New("settings manager not configured")
	}

	settings, err := h.cfgManager.Load()
	if err != nil {
		return 0, fmt.Errorf("failed to load settings: %w", err)
	}

	src := models.ResolvedLiveSource{
		Mode:                settings.Live.Mode,
		PlaylistURL:         settings.Live.PlaylistURL,
		HDHomeRunHost:       settings.Live.HDHomeRunHost,
		ManifestURL:         settings.Live.ManifestURL,
		ProxyURL:            settings.Live.ProxyURL,
		XtreamHost:          settings.Live.XtreamHost,
		XtreamUsername:      settings.Live.XtreamUsername,
		XtreamPassword:      settings.Live.XtreamPassword,
		StalkerPortalURL:    settings.Live.StalkerPortalURL,
		StalkerMAC:          settings.Live.StalkerMAC,
		StalkerSerialNumber: settings.Live.StalkerSerialNumber,
		StalkerDeviceID:     settings.Live.StalkerDeviceID,
		StalkerDeviceID2:    settings.Live.StalkerDeviceID2,
		StalkerSignature:    settings.Live.StalkerSignature,
		StalkerModel:        settings.Live.StalkerModel,
		PlaylistSources:     configPlaylistSourcesToModel(settings.Live.PlaylistSources),
		Sources:             configPlaylistSourcesToModel(settings.Live.Sources),
	}

	sources := resolvedLiveSources(src)
	if len(sources) == 0 {
		return 0, errors.New("no Live TV source configured")
	}

	totalChannels := 0
	for _, liveSource := range sources {
		if liveSource.Mode == "xtream" {
			channels, err := h.fetchXtreamChannels(ctx, liveSource.XtreamHost, liveSource.XtreamUsername, liveSource.XtreamPassword, liveSource.ProxyURL)
			if err != nil {
				return totalChannels, fmt.Errorf("failed to warm Xtream source %q: %w", liveSource.ID, err)
			}
			totalChannels += len(channels)
			continue
		}
		if liveSource.Mode == "stremio" {
			channels, err := h.fetchStremioChannels(ctx, liveSource.ManifestURL, liveSource.ProxyURL)
			if err != nil {
				return totalChannels, fmt.Errorf("failed to warm Stremio source %q: %w", liveSource.ID, err)
			}
			totalChannels += len(channels)
			continue
		}
		if liveSource.Mode == "stalker" {
			channels, err := fetchStalkerChannels(ctx, stalkerConfigFromResolvedSource(liveSource))
			if err != nil {
				return totalChannels, fmt.Errorf("failed to warm Stalker source %q: %w", liveSource.ID, err)
			}
			totalChannels += len(channels)
			continue
		}

		contents, err := h.fetchPlaylistContents(ctx, liveSource.PlaylistURL, liveSource.ProxyURL)
		if err != nil {
			return totalChannels, fmt.Errorf("failed to warm M3U source %q: %w", liveSource.ID, err)
		}
		totalChannels += len(parseM3UPlaylist(contents))
	}

	return totalChannels, nil
}
