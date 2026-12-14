package debrid

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/internal/apiusage"
)

func (c *CometScraper) fetchStreams(ctx context.Context, mediaType, id, fallbackTitle string) ([]cometStream, error) {
	if id == "" {
		return nil, fmt.Errorf("empty stream id")
	}

	// Build endpoint with optional path options
	// Format: baseURL/[options/]stream/mediaType/id.json
	var endpoint string
	if c.options != "" {
		endpoint = fmt.Sprintf("%s/%s/stream/%s/%s.json", c.baseURL, c.options, mediaType, url.PathEscape(id))
	} else {
		endpoint = fmt.Sprintf("%s/stream/%s/%s.json", c.baseURL, mediaType, url.PathEscape(id))
	}
	log.Printf("[comet] Fetching: %s", safeURLForLog(endpoint))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	addBrowserHeaders(req)

	resp, err := apiusage.Do(c.httpClient, c.Name(), "Stream search", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("comet %s returned %d: %s", id, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload cometResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode comet response: %w", err)
	}

	streams := make([]cometStream, 0, len(payload.Streams))
	for _, stream := range payload.Streams {
		infoHash := strings.ToLower(strings.TrimSpace(stream.InfoHash))
		streamURL := strings.TrimSpace(stream.URL)

		// Must have either infoHash (torrent) or URL (pre-resolved debrid stream)
		if infoHash == "" && streamURL == "" {
			continue
		}

		name := strings.TrimSpace(stream.Name)
		rawTitle := strings.TrimSpace(stream.Title)

		// Try to get filename from behaviorHints for URL-based streams
		filename := ""
		if stream.BehaviorHints != nil {
			if fn, ok := stream.BehaviorHints["filename"].(string); ok {
				filename = strings.TrimSpace(fn)
			}
		}

		// Skip streams with incompatible audio codecs that VLC can't decode
		if hasIncompatibleAudioCodec(name, rawTitle) || hasIncompatibleAudioCodec(filename, "") {
			continue
		}

		fileIdx := 0
		if stream.FileIdx != nil {
			fileIdx = *stream.FileIdx
		}

		// For URL-based streams, prefer filename from behaviorHints.
		// Some Comet streams omit both filename and title text while still
		// returning a valid URL/infohash for a fully-resolved IMDb/episode lookup.
		// Fall back to the resolved metadata title so downstream filtering
		// doesn't reject an otherwise valid stream with an empty title.
		titleText := filename
		if titleText == "" {
			titleText = deriveTitle(rawTitle)
		}
		if titleText == "" {
			titleText = strings.TrimSpace(fallbackTitle)
		}

		sizeBytes := parseSize(rawTitle)
		// Check behaviorHints.videoSize for URL-based streams
		if sizeBytes == 0 && stream.BehaviorHints != nil {
			if vs, ok := stream.BehaviorHints["videoSize"].(float64); ok && vs > 0 {
				sizeBytes = int64(vs)
			}
		}

		seeders := parseInt(stream.Seeders, rawTitle)
		provider := parseProvider(rawTitle)
		debridProvider := parseCometDebridProvider(stream.BehaviorHints, name)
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

		streams = append(streams, cometStream{
			titleText:      titleText,
			infoHash:       infoHash,
			fileIdx:        fileIdx,
			sizeBytes:      sizeBytes,
			seeders:        seeders,
			provider:       provider,
			debridProvider: debridProvider,
			languages:      languages,
			resolution:     resolution,
			trackers:       trackers,
			rawTitle:       rawTitle,
			name:           name,
			url:            streamURL,
		})
	}

	return streams, nil
}

func parseCometDebridProvider(behaviorHints map[string]interface{}, streamName string) string {
	if behaviorHints != nil {
		if bingeGroup, ok := behaviorHints["bingeGroup"].(string); ok {
			parts := strings.Split(strings.TrimSpace(bingeGroup), "|")
			if len(parts) >= 3 && strings.EqualFold(strings.TrimSpace(parts[0]), "comet") {
				if provider := normalizeCometDebridProvider(parts[1]); provider != "" {
					return provider
				}
			}
		}
	}

	name := strings.TrimSpace(streamName)
	if strings.HasPrefix(name, "[") {
		if end := strings.Index(name, "]"); end > 1 {
			badge := strings.TrimSpace(name[1:end])
			for _, suffix := range []string{"⚡", "⬇️", "⬇", "🔄"} {
				badge = strings.ReplaceAll(badge, suffix, "")
			}
			return normalizeCometDebridProvider(badge)
		}
	}
	return ""
}

func normalizeCometDebridProvider(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.NewReplacer("-", "", "_", "", " ", "").Replace(normalized)
	switch normalized {
	case "rd", "realdebrid":
		return "realdebrid"
	case "ad", "alldebrid":
		return "alldebrid"
	case "pm", "premiumize":
		return "premiumize"
	case "tb", "torbox":
		return "torbox"
	case "tr", "torrin":
		return "torrin"
	case "dl", "debridlink":
		return "debridlink"
	case "st", "stremthru":
		return "stremthru"
	case "db", "debrider":
		return "debrider"
	case "ed", "easydebrid":
		return "easydebrid"
	case "oc", "offcloud":
		return "offcloud"
	case "pp", "pikpak":
		return "pikpak"
	default:
		return ""
	}
}

// TestConnection verifies the Comet endpoint is reachable by fetching the manifest.
func (c *CometScraper) TestConnection(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}

	// Build manifest URL with options if present
	var endpoint string
	if c.options != "" {
		endpoint = fmt.Sprintf("%s/%s/manifest.json", c.baseURL, c.options)
	} else {
		endpoint = fmt.Sprintf("%s/manifest.json", c.baseURL)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	addBrowserHeaders(req)

	resp, err := apiusage.Do(c.httpClient, c.Name(), "Connection test", req)
	if err != nil {
		return fmt.Errorf("failed to connect to Comet: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Comet returned status %d", resp.StatusCode)
	}

	return nil
}
