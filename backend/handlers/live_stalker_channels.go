package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// channelsForCategories returns the first maxItems channels across the named
// portal genres plus the provider-reported total. GetChannels uses the total
// for frontend paging, so a category can reach beyond get_all_channels without
// downloading the portal's entire live catalogue.
func (s *stalkerPortalSession) channelsForCategories(ctx context.Context, categories []string, maxItems int) ([]LiveChannel, int, []string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxItems <= 0 {
		return nil, 0, nil, nil
	}
	genresRaw, err := s.authorizedRequestLocked(ctx, url.Values{"type": {"itv"}, "action": {"get_genres"}})
	if err != nil {
		return nil, 0, nil, fmt.Errorf("fetch stalker genres: %w", err)
	}
	var genres []stalkerGenre
	if err := decodeStalkerList(genresRaw, &genres); err != nil {
		return nil, 0, nil, fmt.Errorf("decode stalker genres: %w", err)
	}
	genreIDs := make(map[string]string, len(genres))
	genreNames := make(map[string]string, len(genres))
	availableCategories := make([]string, 0, len(genres))
	for _, genre := range genres {
		name := strings.TrimSpace(genre.Title)
		id := strings.TrimSpace(string(genre.ID))
		if name != "" && id != "" {
			genreIDs[strings.ToLower(name)] = id
			genreNames[id] = name
			availableCategories = append(availableCategories, name)
		}
	}
	requestedCategories := categories
	if len(requestedCategories) == 0 {
		requestedCategories = []string{"*"}
		genreIDs["*"] = "*"
	}

	var rawChannels []stalkerChannel
	total := 0
	for _, category := range requestedCategories {
		genreID := genreIDs[strings.ToLower(strings.TrimSpace(category))]
		if genreID == "" {
			continue
		}
		firstPage, err := s.fetchOrderedChannelPageLocked(ctx, genreID, 1)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("fetch stalker category %q: %w", category, err)
		}
		categoryTotal := firstPage.total
		if categoryTotal <= 0 {
			categoryTotal = len(firstPage.data)
		}
		total += categoryTotal
		remaining := maxItems - len(rawChannels)
		if remaining <= 0 {
			continue
		}
		rawChannels = append(rawChannels, firstPage.data[:min(len(firstPage.data), remaining)]...)
		pageSize := firstPage.pageSize
		if pageSize <= 0 {
			continue
		}
		for pageNumber := 2; len(rawChannels) < maxItems && (pageNumber-1)*pageSize < categoryTotal; pageNumber++ {
			page, err := s.fetchOrderedChannelPageLocked(ctx, genreID, pageNumber)
			if err != nil {
				return nil, 0, nil, fmt.Errorf("fetch stalker category %q page %d: %w", category, pageNumber, err)
			}
			if len(page.data) == 0 {
				break
			}
			remaining = maxItems - len(rawChannels)
			rawChannels = append(rawChannels, page.data[:min(len(page.data), remaining)]...)
		}
	}
	return s.convertPortalChannelsLocked(rawChannels, genreNames), total, availableCategories, nil
}

func (s *stalkerPortalSession) convertPortalChannelsLocked(portalChannels []stalkerChannel, genreNames map[string]string) []LiveChannel {
	channels := make([]LiveChannel, 0, len(portalChannels))
	if s.channelCommands == nil {
		s.channelCommands = make(map[string]string, len(portalChannels))
	}
	for _, channel := range portalChannels {
		id := strings.TrimSpace(string(channel.ID))
		if id == "" || strings.TrimSpace(channel.Name) == "" {
			continue
		}
		logo := strings.TrimSpace(channel.Logo)
		if logo != "" {
			if parsed, parseErr := url.Parse(logo); parseErr == nil && !parsed.IsAbs() {
				if base, baseErr := url.Parse(s.endpoint); baseErr == nil {
					logo = base.ResolveReference(parsed).String()
				}
			}
		}
		tvgID := strings.TrimSpace(channel.XMLTVID)
		if tvgID == "" {
			tvgID = id
		}
		channels = append(channels, LiveChannel{
			ID: id, PlaybackID: id, Name: strings.TrimSpace(channel.Name), URL: s.config.PortalURL,
			Logo: logo, Group: genreNames[string(channel.GenreID)], TvgID: tvgID, TvgName: strings.TrimSpace(channel.Name),
			Number: strings.TrimSpace(string(channel.Number)),
		})
		s.channelCommands[id] = strings.TrimSpace(channel.Cmd)
	}
	return channels
}

func (s *stalkerPortalSession) channelsForPortal(ctx context.Context) ([]LiveChannel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.channels) > 0 && time.Now().Before(s.cacheExpiry) {
		return append([]LiveChannel(nil), s.channels...), nil
	}
	genresRaw, err := s.authorizedRequestLocked(ctx, url.Values{"type": {"itv"}, "action": {"get_genres"}})
	if err != nil {
		return nil, fmt.Errorf("fetch stalker genres: %w", err)
	}
	var genres []stalkerGenre
	if err := decodeStalkerList(genresRaw, &genres); err != nil {
		return nil, fmt.Errorf("decode stalker genres: %w", err)
	}
	genreNames := make(map[string]string, len(genres))
	for _, genre := range genres {
		genreNames[string(genre.ID)] = strings.TrimSpace(genre.Title)
	}
	portalChannels, err := s.fetchPortalChannelsLocked(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch stalker channels: %w", err)
	}
	channels := make([]LiveChannel, 0, len(portalChannels))
	commands := make(map[string]string, len(portalChannels))
	for _, channel := range portalChannels {
		id := strings.TrimSpace(string(channel.ID))
		if id == "" || strings.TrimSpace(channel.Name) == "" {
			continue
		}
		logo := strings.TrimSpace(channel.Logo)
		if logo != "" {
			if parsed, parseErr := url.Parse(logo); parseErr == nil && !parsed.IsAbs() {
				if base, baseErr := url.Parse(s.endpoint); baseErr == nil {
					logo = base.ResolveReference(parsed).String()
				}
			}
		}
		tvgID := strings.TrimSpace(channel.XMLTVID)
		if tvgID == "" {
			tvgID = id
		}
		channels = append(channels, LiveChannel{
			ID: id, PlaybackID: id, Name: strings.TrimSpace(channel.Name), URL: s.config.PortalURL,
			Logo: logo, Group: genreNames[string(channel.GenreID)], TvgID: tvgID, TvgName: strings.TrimSpace(channel.Name),
			Number: strings.TrimSpace(string(channel.Number)),
		})
		commands[id] = strings.TrimSpace(channel.Cmd)
	}
	s.channels = channels
	s.channelCommands = commands
	s.cacheExpiry = time.Now().Add(stalkerCatalogCacheTTL)
	return append([]LiveChannel(nil), channels...), nil
}

func cleanStalkerStreamCommand(command string) (string, error) {
	command = strings.TrimSpace(command)
	for _, prefix := range []string{"ffmpeg ", "ffrt ", "auto "} {
		if strings.HasPrefix(strings.ToLower(command), prefix) {
			command = strings.TrimSpace(command[len(prefix):])
			break
		}
	}
	if fields := strings.Fields(command); len(fields) > 1 {
		for _, field := range fields {
			if strings.HasPrefix(field, "http://") || strings.HasPrefix(field, "https://") {
				command = field
				break
			}
		}
	}
	parsed, err := url.Parse(command)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", errors.New("stalker portal returned an invalid stream URL")
	}
	if values, exists := parsed.Query()["stream"]; exists && (len(values) == 0 || strings.TrimSpace(values[0]) == "") {
		return "", errors.New("stalker portal returned a stream URL without a stream ID")
	}
	return parsed.String(), nil
}

func directStalkerStreamURL(command string) (string, bool) {
	streamURL, err := cleanStalkerStreamCommand(command)
	if err != nil {
		return "", false
	}
	parsed, err := url.Parse(streamURL)
	if err != nil {
		return "", false
	}
	values, exists := parsed.Query()["stream"]
	return streamURL, exists && len(values) > 0 && strings.TrimSpace(values[0]) != ""
}

func (s *stalkerPortalSession) resolveChannel(ctx context.Context, channelID string) (string, map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		return "", nil, errors.New("stalker channel ID is required")
	}
	cmd := strings.TrimSpace(s.channelCommands[channelID])
	if cmd == "" {
		// The catalog may not have been loaded in this process (for example, after
		// a restart followed by a recording). Refresh it before resolving.
		channels, fetchErr := s.fetchPortalChannelsLocked(ctx)
		if fetchErr == nil {
			if s.channelCommands == nil {
				s.channelCommands = make(map[string]string, len(channels))
			}
			for _, channel := range channels {
				s.channelCommands[string(channel.ID)] = strings.TrimSpace(channel.Cmd)
			}
			cmd = strings.TrimSpace(s.channelCommands[channelID])
		}
	}
	if cmd == "" {
		return "", nil, errors.New("stalker channel was not found in the portal catalog")
	}
	headers := map[string]string{
		"User-Agent":   stalkerUserAgent,
		"X-User-Agent": "Model: " + s.config.Model + "; Link: Ethernet",
		"Cookie":       "mac=" + url.QueryEscape(s.config.MAC) + "; stb_lang=en; timezone=UTC",
	}
	// Many reseller portals return fully resolved play/live.php commands from
	// get_all_channels. Sending those through create_link again can erase the
	// stream ID, so only temporary /ch/... commands need portal resolution.
	if streamURL, direct := directStalkerStreamURL(cmd); direct {
		return streamURL, headers, nil
	}

	var lastErr error
	for _, forceCheck := range []string{"0", "1"} {
		js, err := s.authorizedRequestLocked(ctx, url.Values{
			"type": {"itv"}, "action": {"create_link"}, "cmd": {cmd},
			"series": {""}, "forced_storage": {"undefined"}, "disable_ad": {"0"}, "download": {"0"},
			"force_ch_link_check": {forceCheck},
		})
		if err != nil {
			lastErr = err
			continue
		}
		var link stalkerCreateLink
		if err := json.Unmarshal(js, &link); err != nil {
			lastErr = fmt.Errorf("decode stalker stream link: %w", err)
			continue
		}
		if strings.TrimSpace(link.Error) != "" {
			lastErr = fmt.Errorf("portal reported %s", strings.TrimSpace(link.Error))
			continue
		}
		streamURL, err := cleanStalkerStreamCommand(link.Cmd)
		if err != nil {
			lastErr = err
			continue
		}
		return streamURL, headers, nil
	}
	if lastErr == nil {
		lastErr = errors.New("portal returned no playable link")
	}
	return "", nil, fmt.Errorf("create stalker stream link: %w", lastErr)
}

func fetchStalkerChannels(ctx context.Context, config stalkerSourceConfig) ([]LiveChannel, error) {
	session, err := getStalkerSession(config)
	if err != nil {
		return nil, err
	}
	return session.channelsForPortal(ctx)
}

func fetchStalkerCategoryChannels(ctx context.Context, config stalkerSourceConfig, categories []string, maxItems int) ([]LiveChannel, int, []string, error) {
	session, err := getStalkerSession(config)
	if err != nil {
		return nil, 0, nil, err
	}
	return session.channelsForCategories(ctx, categories, maxItems)
}

func resolveStalkerChannel(ctx context.Context, config stalkerSourceConfig, channelID string) (string, map[string]string, error) {
	session, err := getStalkerSession(config)
	if err != nil {
		return "", nil, err
	}
	return session.resolveChannel(ctx, channelID)
}
