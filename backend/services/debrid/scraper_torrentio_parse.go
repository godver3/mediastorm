package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"novastream/internal/apiusage"
)

const torrentioRequestAttempts = 2

// incompatibleAudioCodecs lists audio codecs that VLC and many mobile players cannot decode
var incompatibleAudioCodecs = []string{
	"truehd",
	"atmos",
	"dts-hd",
	"dts-x",
	"dts:x",
}

// hasIncompatibleAudioCodec checks if a stream contains audio codecs that VLC cannot decode
func hasIncompatibleAudioCodec(name, rawTitle string) bool {
	combined := strings.ToLower(name + " " + rawTitle)
	for _, codec := range incompatibleAudioCodecs {
		if strings.Contains(combined, codec) {
			return true
		}
	}
	return false
}

func (t *TorrentioScraper) fetchStreams(ctx context.Context, mediaType MediaType, id string) ([]torrentioStream, error) {
	if id == "" {
		return nil, fmt.Errorf("empty torrentio id")
	}
	// Build endpoint with optional path options
	// Format: baseURL/[options/]stream/mediaType/id.json
	var endpoint string
	if t.options != "" {
		endpoint = fmt.Sprintf("%s/%s/stream/%s/%s.json", t.baseURL, t.options, mediaType, url.PathEscape(id))
	} else {
		endpoint = fmt.Sprintf("%s/stream/%s/%s.json", t.baseURL, mediaType, url.PathEscape(id))
	}
	var resp *http.Response
	for attempt := 1; attempt <= torrentioRequestAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		addBrowserHeaders(req)
		resp, err = apiusage.Do(t.httpClient, "Torrentio", "Stream search", req)
		if err == nil {
			break
		}
		if attempt == torrentioRequestAttempts || ctx.Err() != nil || !isTorrentioTransientRequestError(err) {
			return nil, err
		}
		log.Printf("[torrentio] Stream request for %s timed out; retrying once", id)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("torrentio %s returned %d: %s", id, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload torrentioResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode torrentio response: %w", err)
	}

	streams := make([]torrentioStream, 0, len(payload.Streams))
	for _, stream := range payload.Streams {
		infoHash := strings.ToLower(strings.TrimSpace(stream.InfoHash))
		var urlFileIdx *int
		if infoHash == "" {
			// With a debrid key in the Torrentio config (e.g. torbox=KEY),
			// streams carry a resolve URL instead of infoHash/fileIdx.
			infoHash, urlFileIdx = parseTorrentioResolveURL(stream.URL)
		}
		if infoHash == "" {
			continue
		}

		name := strings.TrimSpace(stream.Name)
		rawTitle := strings.TrimSpace(stream.Title)

		// Skip streams with incompatible audio codecs that VLC can't decode
		if hasIncompatibleAudioCodec(name, rawTitle) {
			continue
		}

		fileIdx := 0
		if stream.FileIdx != nil {
			fileIdx = *stream.FileIdx
		} else if urlFileIdx != nil {
			fileIdx = *urlFileIdx
		}
		titleText := deriveTitle(rawTitle)
		sizeBytes := parseSize(rawTitle)
		seeders := parseInt(stream.Seeders, rawTitle)
		provider := parseProvider(rawTitle)
		languages := parseLanguages(rawTitle)
		resolution := detectResolution(name, rawTitle)
		trackers := parseTrackers(stream.BehaviorHints)

		if sizeBytes == 0 {
			if alt := parseSizeFromInterface(stream.Size); alt > 0 {
				sizeBytes = alt
			}
		}
		if seeders == 0 {
			if alt := parseInt(stream.Seeders, ""); alt > 0 {
				seeders = alt
			}
		}
		if provider == "" && stream.Tracker != nil {
			if val := fmt.Sprint(stream.Tracker); val != "" {
				provider = val
			}
		}

		streams = append(streams, torrentioStream{
			titleText:  titleText,
			infoHash:   infoHash,
			fileIdx:    fileIdx,
			sizeBytes:  sizeBytes,
			seeders:    seeders,
			provider:   provider,
			languages:  languages,
			resolution: resolution,
			trackers:   trackers,
			rawTitle:   rawTitle,
			name:       name,
		})
	}

	return streams, nil
}

// parseTorrentioResolveURL extracts the info hash and file index from a
// debrid-configured Torrentio stream URL:
// {base}/resolve/{provider}/{apiKey}/{infoHash}/{cachedEntryInfo}/{fileIndex}/{filename}
func parseTorrentioResolveURL(raw string) (string, *int) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", nil
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i, p := range parts {
		if p != "resolve" || i+3 >= len(parts) {
			continue
		}
		hash := parts[i+3]
		if !reInfoHash.MatchString(hash) {
			return "", nil
		}
		var idx *int
		if i+5 < len(parts) {
			if n, err := strconv.Atoi(parts[i+5]); err == nil && n >= 0 {
				idx = &n
			}
		}
		return strings.ToLower(hash), idx
	}
	return "", nil
}

func isTorrentioTransientRequestError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

func deriveTitle(raw string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) == 0 {
		return strings.TrimSpace(raw)
	}
	return strings.TrimSpace(lines[0])
}

func parseSize(raw string) int64 {
	match := reSize.FindStringSubmatch(raw)
	if len(match) != 3 {
		return 0
	}
	value, err := strconv.ParseFloat(strings.ReplaceAll(match[1], ",", ""), 64)
	if err != nil {
		return 0
	}
	unit := strings.ToUpper(match[2])
	multipliers := map[string]float64{
		"KB": 1024,
		"MB": 1024 * 1024,
		"GB": 1024 * 1024 * 1024,
		"TB": 1024 * 1024 * 1024 * 1024,
		"PB": 1024 * 1024 * 1024 * 1024 * 1024,
	}
	if mult, exists := multipliers[unit]; exists {
		return int64(value * mult)
	}
	return 0
}

func parseSizeFromInterface(src interface{}) int64 {
	switch v := src.(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case string:
		return parseSize(v)
	default:
		return 0
	}
}

func parseInt(src interface{}, fallback string) int {
	switch v := src.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		if val, err := v.Int64(); err == nil {
			return int(val)
		}
	case string:
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			if val, err := strconv.Atoi(trimmed); err == nil {
				return val
			}
		}
	}
	if fallback != "" {
		if match := reSeeders.FindStringSubmatch(fallback); len(match) == 2 {
			if val, err := strconv.Atoi(match[1]); err == nil {
				return val
			}
		}
	}
	return 0
}

func parseProvider(raw string) string {
	match := reProvider.FindStringSubmatch(raw)
	if len(match) != 2 {
		return ""
	}
	provider := strings.TrimSpace(match[1])
	provider = strings.TrimSuffix(provider, "Multi Audio")
	return strings.TrimSpace(provider)
}

func parseLanguages(raw string) []string {
	languageMatches := reLanguages.FindAllString(raw, -1)
	if len(languageMatches) == 0 {
		return nil
	}
	norm := make([]string, 0, len(languageMatches))
	for _, symbol := range languageMatches {
		symbol = strings.TrimSpace(symbol)
		if symbol == "" {
			continue
		}
		switch symbol {
		case "👤", "💾", "⚙️":
			continue
		}
		norm = append(norm, symbol)
	}
	return norm
}

func detectResolution(name, raw string) string {
	release := name + " " + raw
	switch {
	case resolution2160Pattern.MatchString(release):
		return "2160p"
	case resolution1080Pattern.MatchString(release):
		return "1080p"
	case resolution720Pattern.MatchString(release):
		return "720p"
	case resolution480Pattern.MatchString(release):
		return "480p"
	default:
		return ""
	}
}

func parseTrackers(hints map[string]interface{}) []string {
	if len(hints) == 0 {
		return nil
	}
	raw, ok := hints["openTrackers"]
	if !ok {
		return nil
	}
	arr, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	trackers := make([]string, 0, len(arr))
	for _, item := range arr {
		if str, ok := item.(string); ok {
			if trimmed := strings.TrimSpace(str); trimmed != "" {
				trackers = append(trackers, trimmed)
			}
		}
	}
	return trackers
}

func buildMagnet(infoHash string, trackers []string) string {
	if infoHash == "" {
		return ""
	}
	builder := strings.Builder{}
	builder.WriteString("magnet:?xt=urn:btih:")
	builder.WriteString(strings.ToUpper(infoHash))
	for _, tracker := range trackers {
		builder.WriteString("&tr=")
		builder.WriteString(url.QueryEscape(tracker))
	}
	return builder.String()
}

func parseYear(value string) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if len(value) >= 4 {
		value = value[:4]
	}
	year, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return year
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func addBrowserHeaders(req *http.Request) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json,text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	// Don't set Accept-Encoding - Go's Transport handles this automatically
	req.Header.Set("DNT", "1")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
}
