package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/models"
)

// Stremio Live TV source support.
//
// A Stremio addon exposes an HTTP API: a manifest.json describing catalogs, and
// catalog/meta/stream resources. We treat such an addon as a Live TV source by
// turning its catalog "metas" into channels. Because addon stream URLs are
// frequently short-lived (signed, expiring), a channel's URL points at the
// addon's stream resource (".../stream/{type}/{id}.json") and is resolved to a
// concrete playable URL at tune-in time by StreamChannel.

const (
	// stremioChannelsTTL is how long a fetched catalog (channel list) counts as
	// fresh. Kept short because live/event catalogs change often. An older list
	// is still served while a background refresh replaces it, so the Live tab
	// never waits on an addon's catalogs once it has loaded them.
	stremioChannelsTTL = 5 * time.Minute
	// stremioChannelsMaxStale is the oldest list served while refreshing; past it
	// (an addon down for a long time) the caller waits for a fresh fetch.
	stremioChannelsMaxStale = time.Hour
	// stremioRefreshTimeout bounds a background refresh, which has no request.
	stremioRefreshTimeout = 2 * time.Minute
	// stremioCatalogHostSlots is how many catalog requests run at once against an
	// addon host. Measured on 2026-11-22 against the Highfly sports addon
	// (Cloudflare-fronted): 17 concurrent and ~26 requests/s drew no 429 and no
	// rate-limit headers; this stays well under that.
	stremioCatalogHostSlots = 8
	// stremioMaxCatalogPages caps catalog pagination to avoid unbounded fetches.
	stremioMaxCatalogPages = 10
)

type stremioManifest struct {
	ID        string              `json:"id"`
	Version   string              `json:"version"`
	Name      string              `json:"name"`
	Resources []json.RawMessage   `json:"resources"`
	Types     []string            `json:"types"`
	Catalogs  []stremioCatalogDef `json:"catalogs"`
}

type stremioCatalogDef struct {
	Type     string             `json:"type"`
	ID       string             `json:"id"`
	Name     string             `json:"name"`
	PageSize int                `json:"pageSize,omitempty"`
	Extra    []stremioExtraProp `json:"extra"`
}

type stremioExtraProp struct {
	Name       string   `json:"name"`
	IsRequired bool     `json:"isRequired"`
	Options    []string `json:"options"`
}

type stremioMeta struct {
	ID          string      `json:"id"`
	Type        string      `json:"type"`
	Name        string      `json:"name"`
	Poster      string      `json:"poster"`
	Background  string      `json:"background"`
	Genres      []string    `json:"genres"`
	Description string      `json:"description"`
	ReleaseInfo string      `json:"releaseInfo"`
	Released    string      `json:"released"`
	IMDBRating  interface{} `json:"imdbRating"`
	Rank        int         `json:"rank"`
}

type stremioCatalogResponse struct {
	Metas []stremioMeta `json:"metas"`
}

type stremioStream struct {
	// Addon metadata is optional and not standardized; tolerate unexpected types.
	Resolution    json.RawMessage      `json:"resolution"`
	Quality       json.RawMessage      `json:"quality"`
	Bitrate       json.RawMessage      `json:"bitrate"`
	Name          string               `json:"name"`
	Title         string               `json:"title"`
	Description   string               `json:"description"`
	URL           string               `json:"url"`
	BehaviorHints stremioBehaviorHints `json:"behaviorHints"`
}

type stremioBehaviorHints struct {
	ProxyHeaders stremioProxyHeaders `json:"proxyHeaders"`
}

type stremioProxyHeaders struct {
	Request map[string]string `json:"request"`
}

type stremioStreamResponse struct {
	Streams []stremioStream `json:"streams"`
}

type StremioStreamOption struct {
	ReportedQuality *models.SportsReportedQuality `json:"reportedQuality,omitempty"`
	Index           int                           `json:"index"`
	Name            string                        `json:"name,omitempty"`
	Title           string                        `json:"title,omitempty"`
	Description     string                        `json:"description,omitempty"`
	Label           string                        `json:"label"`
}

type StremioStreamOptionsResponse struct {
	Streams []StremioStreamOption `json:"streams"`
}

type stremioChannelsCacheEntry struct {
	channels   []LiveChannel
	fetched    time.Time
	refreshing bool
}

type resolvedStremioStream struct {
	URL              string
	OriginalURL      string
	RequestHeaders   map[string]string
	IsHLS            bool
	Index            int
	AvailableIndexes []int
}

// normalizeStremioBaseURL strips a trailing slash and an optional
// "/manifest.json" suffix, preserving any addon config path segment.
func normalizeStremioBaseURL(raw string) string {
	base := strings.TrimSpace(raw)
	// Resources hang off the path, so a query or fragment on the manifest URL
	// (".../manifest.json?f=all") would swallow every resource path and each
	// catalog request would come back as the manifest again.
	if i := strings.IndexAny(base, "?#"); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimSuffix(base, "/")
	base = strings.TrimSuffix(base, "/manifest.json")
	return strings.TrimSuffix(base, "/")
}

// stremioStreamResourceURL builds the stream resource URL for a meta id.
func stremioStreamResourceURL(baseURL, mediaType, id string) string {
	return fmt.Sprintf("%s/stream/%s/%s.json", baseURL, mediaType, url.PathEscape(id))
}

// isStremioStreamResourceURL reports whether a URL points at a Stremio stream
// resource (".../stream/{type}/{id}.json"), which must be resolved before play.
func isStremioStreamResourceURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	path := u.Path
	return strings.Contains(path, "/stream/") && strings.HasSuffix(path, ".json")
}

func isUnplayableStremioStreamURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return true
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(strings.TrimSuffix(u.EscapedPath(), "/"))
	// Addons that need action from the user answer with a placeholder stream pointing at a
	// web page instead of media: /subscribe, or the addon's own /configure page (highfly's
	// "Please reinstall the addon"). Treating those as playable makes a tune spend ~30 s
	// transcoding an HTML page before it fails.
	return strings.HasSuffix(host, ".invalid") || host == "stremverse.invalid" ||
		path == "/subscribe" || path == "/configure" || strings.HasSuffix(path, "/configure")
}

func playableStremioStream(streams []stremioStream, selectedIndex int) (resolvedStremioStream, bool) {
	availableIndexes := playableStremioStreamIndexes(streams)
	for _, i := range availableIndexes {
		stream := streams[i]
		u, headers := normalizeStremioPlayableURL(stream.URL, stream.BehaviorHints.ProxyHeaders.Request)
		if u == "" || isUnplayableStremioStreamURL(u) {
			continue
		}
		if selectedIndex >= 0 && i != selectedIndex {
			continue
		}
		return resolvedStremioStream{
			URL:              u,
			OriginalURL:      strings.TrimSpace(stream.URL),
			RequestHeaders:   headers,
			IsHLS:            stremioStreamLooksLikeHLS(stream, u),
			Index:            i,
			AvailableIndexes: availableIndexes,
		}, true
	}
	return resolvedStremioStream{}, false
}

func stremioStreamLooksLikeHLS(stream stremioStream, normalizedURL string) bool {
	if inputLooksLikeHLS(normalizedURL) || inputLooksLikeHLS(stream.URL) {
		return true
	}
	// Some sports resolvers expose an extensionless worker endpoint and signal
	// the actual format only in a query value such as `ext=.m3u8`. The generic
	// URL detector intentionally ignores queries, but Stremio stream metadata is
	// trusted as a format hint and must retain this signal.
	if strings.Contains(strings.ToLower(normalizedURL), ".m3u8") || strings.Contains(strings.ToLower(stream.URL), ".m3u8") {
		return true
	}
	hint := strings.ToLower(strings.Join([]string{stream.Name, stream.Title, stream.Description}, " "))
	return strings.Contains(hint, "m3u8") || strings.Contains(hint, "hls")
}

func playableStremioStreamIndexes(streams []stremioStream) []int {
	options := playableStremioStreamOptions(streams)
	indexes := make([]int, 0, len(options))
	for _, option := range options {
		indexes = append(indexes, option.Index)
	}
	return indexes
}

// maybeRouteStremioStreamThroughAddonRelay detects the optional HLS relay used
// by some live-sports addons. Their signed upstream URLs can be bound to the
// addon's network/session context and return 404 when FFmpeg fetches them
// directly, even with behaviorHints.proxyHeaders. Keeping the request on the
// addon's origin preserves that context while MediaStorm still owns playback.
func maybeRouteStremioStreamThroughAddonRelay(ctx context.Context, client *http.Client, streamResourceURL string, stream resolvedStremioStream) resolvedStremioStream {
	if client == nil {
		return stream
	}

	resourceURL, err := url.Parse(streamResourceURL)
	if err != nil || resourceURL == nil || resourceURL.Host == "" {
		return stream
	}
	streamPathIndex := strings.Index(resourceURL.Path, "/stream/")
	if streamPathIndex < 0 {
		return stream
	}

	addonPrefix := strings.TrimSuffix(resourceURL.Path[:streamPathIndex], "/")
	candidates := make([]url.URL, 0, 3)
	seen := make(map[string]struct{})
	addCandidate := func(candidate url.URL) {
		candidate.RawPath = ""
		candidate.Fragment = ""
		key := candidate.String()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, candidate)
	}

	// Several Nuvio-compatible addons return a wrapper on an internal hostname,
	// for example /proxy/hls/manifest.m3u8?d=<signed-url>&h_Referer=.... The
	// wrapper is the playable resource; decoding `d` and contacting the signed
	// URL from MediaStorm changes the network/session context and yields 404.
	// Rebase the exact wrapper path and query onto the already-allowed addon
	// origin so the addon continues to own its upstream session.
	if original, parseErr := url.Parse(strings.TrimSpace(stream.OriginalURL)); parseErr == nil && original != nil && original.Query().Get("d") != "" {
		rebased := *resourceURL
		rebased.Path = addonPrefix + "/" + strings.TrimPrefix(original.Path, "/")
		rebased.RawQuery = original.RawQuery
		addCandidate(rebased)
		if addonPrefix != "" {
			rebased.Path = "/" + strings.TrimPrefix(original.Path, "/")
			addCandidate(rebased)
		}
	}

	// Some addons expose a generic relay rather than returning a wrapper URL.
	if len(stream.RequestHeaders) > 0 && strings.Contains(strings.ToLower(stream.URL), ".m3u8") {
		relay := *resourceURL
		relay.Path = addonPrefix + "/api/hls/playlist.m3u8"
		query := url.Values{}
		query.Set("url", stream.URL)
		if referer := requestHeaderValue(stream.RequestHeaders, "Referer"); referer != "" {
			query.Set("referer", referer)
		}
		if origin := requestHeaderValue(stream.RequestHeaders, "Origin"); origin != "" {
			query.Set("embedOrigin", origin)
		}
		relay.RawQuery = query.Encode()
		addCandidate(relay)
	}

	for _, relayURL := range candidates {
		probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		req, reqErr := http.NewRequestWithContext(probeCtx, http.MethodGet, relayURL.String(), nil)
		if reqErr != nil {
			cancel()
			continue
		}
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			cancel()
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		cancel()
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices || readErr != nil || !strings.Contains(string(body), "#EXTM3U") {
			continue
		}

		log.Printf("[live][stremio] using addon HLS relay for stream host %s", requestsecurity.URLForLog(stream.URL))
		stream.URL = relayURL.String()
		stream.RequestHeaders = nil
		stream.IsHLS = true
		return stream
	}
	if len(candidates) > 0 {
		log.Printf("[live][stremio] addon HLS relay unavailable after %d candidate(s); using direct stream host %s", len(candidates), requestsecurity.URLForLog(stream.URL))
	}
	return stream
}

func playableStremioStreamOptions(streams []stremioStream) []StremioStreamOption {
	options := make([]StremioStreamOption, 0, len(streams))
	labelCounts := make(map[string]int)
	for i, stream := range streams {
		u, _ := normalizeStremioPlayableURL(stream.URL, stream.BehaviorHints.ProxyHeaders.Request)
		if u == "" || isUnplayableStremioStreamURL(u) {
			continue
		}
		name := strings.TrimSpace(stream.Name)
		title := strings.TrimSpace(stream.Title)
		description := strings.TrimSpace(stream.Description)
		label := description
		if label == "" {
			label = title
		}
		if label == "" {
			label = name
		}
		if label == "" {
			label = fmt.Sprintf("Source %d", len(options)+1)
		}
		labelCounts[label]++
		options = append(options, StremioStreamOption{
			ReportedQuality: reportedStremioQuality(stream),
			Index:           i,
			Name:            name,
			Title:           title,
			Description:     description,
			Label:           label,
		})
	}
	seenLabels := make(map[string]int)
	for i := range options {
		label := options[i].Label
		if labelCounts[label] <= 1 {
			continue
		}
		seenLabels[label]++
		options[i].Label = fmt.Sprintf("%s (Source %d)", label, seenLabels[label])
	}
	sort.SliceStable(options, func(i, j int) bool {
		return compareSportsQuality(options[i].ReportedQuality, options[j].ReportedQuality) < 0
	})
	return options
}

func normalizeStremioPlayableURL(raw string, headers map[string]string) (string, map[string]string) {
	u := strings.TrimSpace(raw)
	requestHeaders := sanitizeStremioRequestHeaders(headers)
	parsed, err := url.Parse(u)
	if err != nil || parsed == nil {
		return u, requestHeaders
	}
	query := parsed.Query()
	target := strings.TrimSpace(query.Get("d"))
	if target == "" {
		return u, requestHeaders
	}
	targetURL, err := url.Parse(target)
	if err != nil || targetURL == nil || targetURL.Host == "" || (targetURL.Scheme != "http" && targetURL.Scheme != "https") {
		return u, requestHeaders
	}
	if requestHeaders == nil {
		requestHeaders = make(map[string]string)
	}
	for key, values := range query {
		if len(values) == 0 || !strings.HasPrefix(strings.ToLower(key), "h_") {
			continue
		}
		headerName := strings.TrimSpace(key[2:])
		headerValue := strings.TrimSpace(values[0])
		if headerName == "" || headerValue == "" || hasRequestHeader(requestHeaders, headerName) {
			continue
		}
		requestHeaders[headerName] = headerValue
	}
	return targetURL.String(), sanitizeStremioRequestHeaders(requestHeaders)
}

func sanitizeStremioRequestHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	sanitized := make(map[string]string, len(headers))
	for key, value := range headers {
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" || value == "" || strings.ContainsAny(key, "\r\n:") || strings.ContainsAny(value, "\r\n") {
			continue
		}
		sanitized[key] = value
	}
	if len(sanitized) == 0 {
		return nil
	}
	return sanitized
}

func applyRequestHeaders(target http.Header, headers map[string]string) {
	for key, value := range headers {
		target.Set(key, value)
	}
}

func ffmpegHeadersArg(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		value := strings.TrimSpace(headers[key])
		if key == "" || value == "" {
			continue
		}
		b.WriteString(key)
		b.WriteString(": ")
		b.WriteString(value)
		b.WriteString("\r\n")
	}
	return b.String()
}

func hasRequestHeader(headers map[string]string, name string) bool {
	return requestHeaderValue(headers, name) != ""
}
