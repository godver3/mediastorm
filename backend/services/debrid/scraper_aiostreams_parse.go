package debrid

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/internal/apiusage"
)

func extractTitleFromDescription(desc string) string {
	// Title is usually after 🎬 emoji
	if idx := strings.Index(desc, "🎬"); idx >= 0 {
		rest := desc[idx+len("🎬"):]
		// Find end of line or next emoji
		end := strings.IndexAny(rest, "\n🎥📺🎞️🎧📦")
		if end > 0 {
			return strings.TrimSpace(rest[:end])
		}
		return strings.TrimSpace(rest)
	}
	// Fallback: first line
	lines := strings.Split(desc, "\n")
	if len(lines) > 0 {
		title := strings.TrimSpace(lines[0])
		for _, prefix := range []string{"✎", "☁︎", "☁"} {
			if strings.HasPrefix(title, prefix) {
				return strings.TrimSpace(strings.TrimPrefix(title, prefix))
			}
		}
		return title
	}
	return ""
}

func extractFilenameFromURL(streamURL string) string {
	parsed, err := url.Parse(streamURL)
	if err != nil {
		return ""
	}
	// Check query parameter "name"
	if name := parsed.Query().Get("name"); name != "" {
		return name
	}
	// Use last path segment
	segments := strings.Split(parsed.Path, "/")
	for i := len(segments) - 1; i >= 0; i-- {
		if seg := strings.TrimSpace(segments[i]); seg != "" {
			decoded, err := url.PathUnescape(seg)
			if err == nil {
				return decoded
			}
			return seg
		}
	}
	return ""
}

func extractLanguagesFromDesc(desc string) []string {
	var languages []string

	// Common language flags and indicators
	langPatterns := []struct {
		marker string
		name   string
	}{
		{"🇬🇧", "English"}, {"🇺🇸", "English"}, {"🇩🇪", "German"},
		{"🇫🇷", "French"}, {"🇪🇸", "Spanish"}, {"🇮🇹", "Italian"},
		{"🇷🇺", "Russian"}, {"🇯🇵", "Japanese"}, {"🇨🇳", "Chinese"},
		{"🇰🇷", "Korean"}, {"🇵🇹", "Portuguese"}, {"🇳🇱", "Dutch"},
		{"🇵🇱", "Polish"}, {"🇸🇪", "Swedish"}, {"🇨🇿", "Czech"},
		{"🇭🇺", "Hungarian"}, {"🇹🇷", "Turkish"}, {"🌎", "Multi"},
	}

	for _, pattern := range langPatterns {
		if strings.Contains(desc, pattern.marker) {
			languages = appendUniqueString(languages, pattern.name)
		}
	}

	// Current AIOStreams templates use small-cap ISO codes on the language
	// line. Only inspect the portion before the subtitle marker so subtitle
	// languages are not reported as audio languages.
	for _, line := range strings.Split(desc, "\n") {
		if !strings.Contains(line, "✓") && !strings.Contains(line, "⛿") {
			continue
		}
		if idx := strings.Index(line, "sᴜʙ"); idx >= 0 {
			line = line[:idx]
		}
		if idx := strings.Index(line, "»"); idx >= 0 {
			line = line[:idx]
		}
		for _, pattern := range []struct {
			marker string
			name   string
		}{
			{"ᴇɴ", "English"}, {"ꜰʀ", "French"}, {"ᴅᴇ", "German"},
			{"ᴇꜱ", "Spanish"}, {"ɪᴛ", "Italian"}, {"ᴘᴛ", "Portuguese"},
			{"ʀᴜ", "Russian"}, {"ᴊᴀ", "Japanese"}, {"ᴋᴏ", "Korean"},
			{"ᴢʜ", "Chinese"}, {"ɴʟ", "Dutch"}, {"ᴘʟ", "Polish"},
			{"ꜱᴠ", "Swedish"}, {"ᴄꜱ", "Czech"}, {"ʜᴜ", "Hungarian"},
			{"ᴛʀ", "Turkish"}, {"ᴍᴜʟᴛɪ", "Multi"},
		} {
			if strings.Contains(line, pattern.marker) {
				languages = appendUniqueString(languages, pattern.name)
			}
		}
	}

	// Check for "Dubbed" indicator
	if strings.Contains(strings.ToLower(desc), "dubbed") {
		if len(languages) == 0 {
			languages = append(languages, "Dubbed")
		}
	}

	return languages
}

func stripAIOFormattingRunes(value string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\u2060', '\ufe0e', '\ufe0f':
			return -1
		default:
			return r
		}
	}, value)
}

func normalizeAIOSource(value string) string {
	value = strings.TrimSpace(stripAIOFormattingRunes(value))
	switch strings.ToLower(value) {
	case "remux":
		return "REMUX"
	case "bluray", "blu-ray":
		return "BluRay"
	case "web-dl", "web dl", "webdl":
		return "WEB-DL"
	case "webrip", "web-rip", "web rip":
		return "WEBRip"
	default:
		return value
	}
}

func normalizeAIOHDR(value string) string {
	var values []string
	for _, part := range strings.FieldsFunc(value, func(r rune) bool {
		return r == '·' || r == '|' || r == ',' || r == '/'
	}) {
		upper := strings.ToUpper(strings.TrimSpace(part))
		switch {
		case strings.Contains(upper, "DOLBY VISION"), strings.Contains(upper, "DOVI"), upper == "DV":
			values = appendUniqueString(values, "DV")
		case strings.Contains(upper, "HDR10+"):
			values = appendUniqueString(values, "HDR10+")
		case strings.Contains(upper, "HDR10"):
			values = appendUniqueString(values, "HDR10")
		case upper == "HDR":
			values = appendUniqueString(values, "HDR")
		case strings.Contains(upper, "HLG"):
			values = appendUniqueString(values, "HLG")
		case upper == "SDR":
			values = appendUniqueString(values, "SDR")
		}
	}
	return strings.Join(values, " | ")
}

func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

// TestConnection verifies the AIOStreams endpoint is reachable by fetching the manifest.
func (a *AIOStreamsScraper) TestConnection() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	endpoint := fmt.Sprintf("%s/manifest.json", a.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	addBrowserHeaders(req)

	resp, err := apiusage.Do(a.httpClient, a.Name(), "Connection test", req)
	if err != nil {
		return fmt.Errorf("failed to connect to AIOStreams: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("AIOStreams returned status %d", resp.StatusCode)
	}

	return nil
}
