package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
)

// fetchXtreamWithUAFallback performs a GET against an Xtream metadata URL,
// trying each candidate User-Agent until one returns a usable (non-error)
// response. It returns the live response, the User-Agent that worked (so the
// caller can reuse it for follow-up requests), or the last error encountered.
// The caller owns closing the returned body.
func (h *LiveHandler) fetchXtreamWithUAFallback(ctx context.Context, client *http.Client, requestURL string) (*http.Response, string, error) {
	var lastErr error
	attemptClient := *client
	if attemptClient.Timeout == 0 || attemptClient.Timeout > xtreamCategoryTimeout {
		attemptClient.Timeout = xtreamCategoryTimeout
	}
	for _, ua := range xtreamUserAgents {
		// Stop early if the caller's context is already done — retrying with a
		// different UA won't help a cancelled/expired request.
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return nil, "", lastErr
			}
			return nil, "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
		if err != nil {
			return nil, "", fmt.Errorf("failed to create request: %w", err)
		}
		req.Header.Set("User-Agent", ua)

		resp, err := attemptClient.Do(req)
		if err != nil {
			lastErr = xtreamRequestError(err)
			log.Printf("[live] Xtream request failed with UA %q: %v", ua, lastErr)
			continue
		}
		if resp.StatusCode == 429 || resp.StatusCode == 401 {
			return resp, ua, nil
		}
		if resp.StatusCode >= http.StatusBadRequest {
			resp.Body.Close()
			lastErr = metadataResponseError(resp)
			log.Printf("[live] Xtream request returned status %d with UA %q", resp.StatusCode, ua)
			continue
		}
		return resp, ua, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no User-Agent candidates configured")
	}
	return nil, "", lastErr
}

// net/http includes the full credential-bearing request URL in *url.Error.
func xtreamRequestError(err error) error {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return requestErr.Err
	}
	return err
}

// fetchXtreamChannels fetches live channels from the Xtream Codes API.
func (h *LiveHandler) fetchXtreamChannels(ctx context.Context, host, username, password, proxyURL string) ([]LiveChannel, error) {
	identity := host + "\x00" + username + "\x00" + password + "\x00" + proxyURL
	keyBytes := sha256.Sum256([]byte(identity))
	cacheKey := hex.EncodeToString(keyBytes[:])

	h.xtreamMu.Lock()
	cached, hasCache := h.xtreamCache[cacheKey]
	if hasCache && time.Now().Before(cached.expiresAt) {
		channels := cached.channels
		h.xtreamMu.Unlock()
		log.Printf("[live] serving %d Xtream channels from memory cache", len(channels))
		return channels, nil
	}
	if hasCache && time.Now().Before(cached.retryAfter) {
		h.xtreamMu.Unlock()
		if !cached.expiresAt.IsZero() {
			log.Printf("[live] serving %d stale Xtream channels during provider failure cooldown", len(cached.channels))
			return cached.channels, nil
		}
		return nil, cached.lastErr
	}
	if inFlight, ok := h.xtreamInFlight[cacheKey]; ok {
		h.xtreamMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-inFlight.done:
			return inFlight.channels, inFlight.err
		}
	}
	inFlight := &xtreamChannelsFetch{done: make(chan struct{})}
	h.xtreamInFlight[cacheKey] = inFlight
	h.xtreamMu.Unlock()

	// Finish and retain a catalog refresh even if the initiating app request is
	// cancelled. Other concurrent requests share this fetch, and the next cold
	// app launch can use the populated backend cache.
	go func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), defaultPlaylistTimeout)
		channels, err := h.fetchXtreamChannelsUncached(fetchCtx, host, username, password, proxyURL)
		cancel()

		h.xtreamMu.Lock()
		if err == nil {
			h.xtreamCache[cacheKey] = xtreamChannelsCacheEntry{
				channels:  channels,
				expiresAt: time.Now().Add(defaultXtreamCacheTTL),
			}
		} else {
			cached := h.xtreamCache[cacheKey]
			cached.retryAfter = time.Now().Add(defaultXtreamFailureTTL)
			cached.lastErr = err
			h.xtreamCache[cacheKey] = cached
			if !cached.expiresAt.IsZero() {
				channels, err = cached.channels, nil
				log.Printf("[live] Xtream refresh failed; serving %d stale channels for %s", len(channels), defaultXtreamFailureTTL)
			} else {
				log.Printf("[live] Xtream refresh failed; suppressing retries for %s", defaultXtreamFailureTTL)
			}
		}
		inFlight.channels = channels
		inFlight.err = err
		delete(h.xtreamInFlight, cacheKey)
		close(inFlight.done)
		h.xtreamMu.Unlock()

	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-inFlight.done:
		return inFlight.channels, inFlight.err
	}
}

func (h *LiveHandler) fetchXtreamChannelsUncached(ctx context.Context, host, username, password, proxyURL string, categoryNames ...string) ([]LiveChannel, error) {
	host = strings.TrimRight(host, "/")

	// Fetch categories first to build a category ID -> name map
	categoriesURL := fmt.Sprintf("%s/player_api.php?username=%s&password=%s&action=get_live_categories",
		host, url.QueryEscape(username), url.QueryEscape(password))

	log.Printf("[live] fetching Xtream categories host=%q", host)

	ttl := time.Duration(0) // The full catalog has its own shared cache.
	if len(categoryNames) > 0 {
		ttl = 5 * time.Minute
	}
	client := h.discoveryClient(h.liveHTTPClient(proxyURL), proxyURL, ttl)

	// Try each candidate User-Agent in turn: some providers whitelist only VLC,
	// others only real browsers, and stall every other request until it times
	// out. Remember whichever UA succeeded so the streams call reuses it instead
	// of paying the fallback cost twice.
	catResp, workingUA, err := h.fetchXtreamWithUAFallback(ctx, client, categoriesURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch categories: %w", err)
	}
	defer catResp.Body.Close()
	if catResp.StatusCode >= 400 {
		return nil, metadataResponseError(catResp)
	}

	var categories []XtreamCategory
	if err := json.NewDecoder(catResp.Body).Decode(&categories); err != nil {
		return nil, fmt.Errorf("failed to decode categories: %w", err)
	}

	// Build category ID -> name and ID -> panel position maps
	categoryMap := make(map[string]string)
	categoryRank := make(map[string]int, len(categories))
	for i, cat := range categories {
		categoryMap[cat.CategoryID] = cat.CategoryName
		if _, seen := categoryRank[cat.CategoryID]; !seen {
			categoryRank[cat.CategoryID] = i
		}
	}

	// Fetch streams
	streamsURL := fmt.Sprintf("%s/player_api.php?username=%s&password=%s&action=get_live_streams",
		host, url.QueryEscape(username), url.QueryEscape(password))

	log.Printf("[live] fetching Xtream streams host=%q", host)

	endpoints := []string{streamsURL}
	if len(categoryNames) > 0 {
		endpoints = nil
		for _, cat := range categories {
			for _, name := range categoryNames {
				if strings.EqualFold(strings.TrimSpace(cat.CategoryName), strings.TrimSpace(name)) {
					endpoints = append(endpoints, streamsURL+"&category_id="+url.QueryEscape(cat.CategoryID))
					break
				}
			}
		}
	}
	var streams []XtreamStream
	for _, endpoint := range endpoints {
		streamReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		streamReq.Header.Set("User-Agent", workingUA)
		streamResp, err := client.Do(streamReq)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch streams: %w", xtreamRequestError(err))
		}
		if streamResp.StatusCode >= 400 {
			streamResp.Body.Close()
			return nil, metadataResponseError(streamResp)
		}
		var page []XtreamStream
		err = json.NewDecoder(streamResp.Body).Decode(&page)
		streamResp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to decode streams: %w", err)
		}
		streams = append(streams, page...)
	}

	// Categories are listed in first-seen channel order, and get_live_streams is
	// often ordered by channel number rather than by category. Group streams in
	// the panel's get_live_categories order, keeping each category's own order.
	sortXtreamStreamsByCategory(streams, categoryRank)

	// Convert to LiveChannel format
	// Stream URL format: http://host:port/username/password/stream_id.ts
	channels := make([]LiveChannel, 0, len(streams))
	for _, stream := range streams {
		if stream.StreamType != "live" {
			continue
		}

		streamURL := fmt.Sprintf("%s/live/%s/%s/%d.ts",
			host, username, password, stream.StreamID)

		channel := LiveChannel{
			ID:      fmt.Sprintf("%d", stream.StreamID),
			Name:    stream.Name,
			URL:     streamURL,
			Logo:    stream.StreamIcon,
			Group:   categoryMap[stream.CategoryID],
			TvgID:   stream.EpgID,
			TvgName: stream.Name,
		}
		if stream.Num > 0 {
			channel.Number = strconv.Itoa(stream.Num)
		}
		channel.Catchup, channel.catchupSource = xtreamCatchup(stream, host, username, password, proxyURL)
		channels = append(channels, channel)
	}

	log.Printf("[live] fetched %d channels from Xtream API", len(channels))
	return channels, nil
}

// sortXtreamStreamsByCategory stably orders streams by their category's
// position in get_live_categories. Streams with an unknown category go last.
func sortXtreamStreamsByCategory(streams []XtreamStream, categoryRank map[string]int) {
	rank := func(stream XtreamStream) int {
		if r, ok := categoryRank[stream.CategoryID]; ok {
			return r
		}
		return len(categoryRank)
	}
	slices.SortStableFunc(streams, func(a, b XtreamStream) int {
		return rank(a) - rank(b)
	})
}

// resolveProfileLiveSource resolves the IPTV source for a legacy query-based
// request. If the profile has per-profile IPTV overrides, those are merged
// with the global settings.
//
// A caller may only resolve its own household's profiles (master and internal
// callers excepted); any other profileId resolves to no sources at all.
func (h *LiveHandler) resolveProfileLiveSource(r *http.Request, globalSettings config.Settings) models.ResolvedLiveSource {
	profileID := r.URL.Query().Get("profileId")
	if !liveProfileAccessible(r, h.usersSvc, profileID) {
		return models.ResolvedLiveSource{}
	}
	return h.resolveProfileLiveSourceForID(profileID, globalSettings)
}

func (h *LiveHandler) resolveProfileLiveSourceForID(profileID string, globalSettings config.Settings) models.ResolvedLiveSource {
	accountID := liveAccountForProfile(h.usersSvc, profileID)
	accountSettings := config.FilterLiveSettingsForAccount(globalSettings, accountID)
	global := globalResolvedLiveSource(config.FilterSettingsForProfile(accountSettings, profileID))

	if profileID == "" || h.userSettingsSvc == nil {
		return global
	}

	userSettings, err := h.userSettingsSvc.Get(profileID)
	if err != nil || userSettings == nil {
		return global
	}

	return applyProfileLiveSources(global, globalSettings, profileID, userSettings, accountID)
}

// applyProfileLiveSources merges a profile's Live TV settings onto global,
// which must already be filtered by config.FilterSettingsForProfile. Every
// caller that decides or reports which Live TV sources a profile can use goes
// through here so access checks, stream limits and the admin dashboard agree.
func applyProfileLiveSources(global models.ResolvedLiveSource, globalSettings config.Settings, profileID string, userSettings *models.UserSettings, accountID string) models.ResolvedLiveSource {
	if config.LiveAccountsManaged(globalSettings.Live) {
		userSettings = accountManagedLivePreferences(userSettings)
	}
	if userSettings == nil {
		return global
	}
	resolved := models.ResolveLiveSource(&userSettings.LiveTV, &global)
	if profileHasOwnLiveSources(&userSettings.LiveTV) {
		// A profile source list is a copy of the global list taken when the
		// admin first edited it, so it can still hold sources the global
		// Allowed Profiles setting has since withheld from this profile.
		withheld := append(append([]config.LivePlaylistSource(nil), globalSettings.Live.Sources...), globalSettings.Live.PlaylistSources...)
		resolved.Sources = dropWithheldLiveSources(resolved.Sources, withheld, profileID, accountID, globalSettings.Live.RequireAccountAssignment)
		resolved.PlaylistSources = dropWithheldLiveSources(resolved.PlaylistSources, withheld, profileID, accountID, globalSettings.Live.RequireAccountAssignment)
	}
	return resolved
}

// noLiveSourceMessage explains why a profile resolved no Live TV sources. A
// profile with its own source list is a common trap: the list is a copy taken
// when an admin edited sources with that profile selected, so sources added to
// global settings afterwards never reach it. The web player matches the
// leading sentence, so keep it unchanged.
func (h *LiveHandler) noLiveSourceMessage(profileID string) string {
	const lead = "No Live TV source is configured for this profile."
	if profileID != "" && h.userSettingsSvc != nil {
		if userSettings, err := h.userSettingsSvc.Get(profileID); err == nil && userSettings != nil &&
			profileHasOwnLiveSources(&userSettings.LiveTV) {
			log.Printf("[live] profile %q has its own Live TV source list with no usable sources", profileID)
			return lead + " This profile has its own Live TV source list, so sources added in global settings don't reach it." +
				" In admin Settings, select this profile, open Live TV, and choose Re-inherit from Global or add a source to its list."
		}
	}
	return lead + " Add a provider in settings, or add this profile to a source's Allowed Profiles."
}

func profileHasOwnLiveSources(profile *models.LiveTVSettings) bool {
	return (profile.SourcesOverride != nil && *profile.SourcesOverride) ||
		len(profile.Sources) > 0 || len(profile.PlaylistSources) > 0
}

// dropWithheldLiveSources removes profile sources that match (by id or by
// provider identity) a global source not allowed for profileID, unless they
// also match a global source the profile is allowed to use. Sources the
// admin added only to this profile match no global source and are kept.
func dropWithheldLiveSources(sources []models.LivePlaylistSource, global []config.LivePlaylistSource, profileID, accountID string, required bool) []models.LivePlaylistSource {
	if len(sources) == 0 {
		return sources
	}
	withheld := make(map[string]bool)
	allowed := make(map[string]bool)
	for _, src := range global {
		target := allowed
		if !config.IsProfileAllowed(src.AllowedProfiles, profileID) || !config.IsLiveAccountAllowed(src.AllowedAccounts, accountID, required) {
			target = withheld
		}
		for _, key := range liveSourceMatchKeys(configPlaylistSourcesToModel([]config.LivePlaylistSource{src})[0]) {
			target[key] = true
		}
	}
	if len(withheld) == 0 {
		return sources
	}
	kept := make([]models.LivePlaylistSource, 0, len(sources))
	for _, src := range sources {
		keys := liveSourceMatchKeys(src)
		isWithheld, isAllowed := false, false
		for _, key := range keys {
			isWithheld = isWithheld || withheld[key]
			isAllowed = isAllowed || allowed[key]
		}
		if isWithheld && !isAllowed {
			continue
		}
		kept = append(kept, src)
	}
	return kept
}

func liveSourceMatchKeys(src models.LivePlaylistSource) []string {
	var keys []string
	if id := strings.ToLower(strings.TrimSpace(src.ID)); id != "" {
		keys = append(keys, "id:"+id)
	}
	if identity := strings.TrimSpace(liveSourceIdentity(src)); identity != "" && identity != "|" {
		mode := strings.ToLower(strings.TrimSpace(src.Mode))
		if mode == "" {
			mode = "m3u"
		}
		keys = append(keys, "src:"+mode+":"+identity)
	}
	return keys
}
