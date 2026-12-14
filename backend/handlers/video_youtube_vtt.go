package handlers

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"novastream/internal/netproxy"
	"novastream/internal/requestsecurity"
)

func youtubeCaptionDebugSample(body []byte) string {
	const maxSampleRunes = 700
	const maxSampleLines = 8

	normalized := strings.ReplaceAll(string(body), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.ToValidUTF8(normalized, "\uFFFD")
	lines := strings.Split(normalized, "\n")

	sample := make([]string, 0, maxSampleLines)
	foundTiming := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.Contains(trimmed, "-->") {
			continue
		}
		foundTiming = true
		if i > 0 {
			previous := strings.TrimSpace(lines[i-1])
			if previous != "" &&
				!strings.HasPrefix(previous, "WEBVTT") &&
				!strings.HasPrefix(previous, "Kind:") &&
				!strings.HasPrefix(previous, "Language:") &&
				!strings.HasPrefix(previous, "NOTE") &&
				!strings.HasPrefix(previous, "STYLE") &&
				!strings.HasPrefix(previous, "REGION") {
				sample = append(sample, previous)
			}
		}
		sample = append(sample, trimmed)
		for j := i + 1; j < len(lines) && len(sample) < maxSampleLines; j++ {
			next := strings.TrimSpace(lines[j])
			if next == "" {
				break
			}
			sample = append(sample, next)
		}
		break
	}

	if !foundTiming {
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" ||
				strings.HasPrefix(trimmed, "WEBVTT") ||
				strings.HasPrefix(trimmed, "Kind:") ||
				strings.HasPrefix(trimmed, "Language:") ||
				strings.HasPrefix(trimmed, "NOTE") ||
				strings.HasPrefix(trimmed, "STYLE") ||
				strings.HasPrefix(trimmed, "REGION") {
				continue
			}
			sample = append(sample, trimmed)
			if len(sample) >= maxSampleLines {
				break
			}
		}
	}

	if len(sample) == 0 {
		return ""
	}

	out := strings.Join(sample, "\\n")
	runes := []rune(out)
	if len(runes) > maxSampleRunes {
		out = string(runes[:maxSampleRunes]) + "...[truncated]"
	}
	return out
}

type youtubeVTTCue struct {
	prefix []string
	start  string
	end    string
	suffix string
	text   []string
}

func normalizeYouTubeVTTCues(lines []string) []byte {
	cues := make([]youtubeVTTCue, 0)

	for i := 0; i < len(lines); {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			i++
			continue
		}

		timingIndex := i
		prefix := make([]string, 0, 1)
		timingMatch := youtubeVTTCueTimingPattern.FindStringSubmatch(line)
		if timingMatch == nil && i+1 < len(lines) {
			nextLine := strings.TrimSpace(lines[i+1])
			if nextMatch := youtubeVTTCueTimingPattern.FindStringSubmatch(nextLine); nextMatch != nil {
				prefix = append(prefix, line)
				timingIndex = i + 1
				timingMatch = nextMatch
			}
		}

		if timingMatch == nil {
			i++
			continue
		}

		text := make([]string, 0, 1)
		i = timingIndex + 1
		for i < len(lines) {
			textLine := strings.TrimSpace(lines[i])
			if textLine == "" {
				break
			}
			text = append(text, textLine)
			i++
		}

		collapsedText := collapseYouTubeVTTText(text)
		if len(collapsedText) == 0 {
			continue
		}

		cues = append(cues, youtubeVTTCue{
			prefix: prefix,
			start:  timingMatch[1],
			end:    timingMatch[2],
			suffix: timingMatch[3],
			text:   collapsedText,
		})
	}

	for i := 0; i+1 < len(cues); i++ {
		nextStart := cues[i+1].start
		if nextStart != "" && compareVTTTimestamps(nextStart, cues[i].start) > 0 && compareVTTTimestamps(nextStart, cues[i].end) < 0 {
			cues[i].end = nextStart
		}
	}

	out := []string{"WEBVTT", ""}
	for _, cue := range cues {
		out = append(out, cue.prefix...)
		out = append(out, fmt.Sprintf("%s --> %s%s", cue.start, cue.end, cue.suffix))
		out = append(out, cue.text...)
		out = append(out, "")
	}
	return []byte(strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n")
}

func collapseYouTubeVTTText(lines []string) []string {
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return []string{line}
		}
	}
	return nil
}

func compareVTTTimestamps(a string, b string) int {
	aMillis, aOK := parseVTTTimestampMillis(a)
	bMillis, bOK := parseVTTTimestampMillis(b)
	if !aOK || !bOK {
		return strings.Compare(a, b)
	}
	switch {
	case aMillis < bMillis:
		return -1
	case aMillis > bMillis:
		return 1
	default:
		return 0
	}
}

func parseVTTTimestampMillis(value string) (int64, bool) {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	secParts := strings.Split(parts[len(parts)-1], ".")
	if len(secParts) != 2 || len(secParts[1]) != 3 {
		return 0, false
	}
	seconds, err := strconv.ParseInt(secParts[0], 10, 64)
	if err != nil {
		return 0, false
	}
	millis, err := strconv.ParseInt(secParts[1], 10, 64)
	if err != nil {
		return 0, false
	}
	minutes, err := strconv.ParseInt(parts[len(parts)-2], 10, 64)
	if err != nil {
		return 0, false
	}
	hours := int64(0)
	if len(parts) == 3 {
		hours, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return 0, false
		}
	}
	return (((hours*60)+minutes)*60+seconds)*1000 + millis, true
}

func (h *VideoHandler) ytdlpCookiesPath() string {
	if h.configManager == nil {
		return ""
	}
	settings, err := h.configManager.Load()
	if err != nil || strings.TrimSpace(settings.Cache.Directory) == "" {
		return ""
	}
	p := filepath.Join(settings.Cache.Directory, "yt-dlp-cookies.txt")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func resolveStremioLiveStreamResource(ctx context.Context, streamResourceURL, proxyURL string, selectedIndex int) (resolvedStremioStream, error) {
	parsed, err := url.Parse(streamResourceURL)
	if err != nil {
		return resolvedStremioStream{}, err
	}
	if !isStremioStreamResourceURL(parsed) {
		return resolvedStremioStream{URL: streamResourceURL, Index: -1}, nil
	}

	client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{
		ResponseHeaderTimeout: defaultStreamOpenTimeout,
	}, proxyURL)
	if err != nil {
		log.Printf("[video] invalid stremio live proxy URL %q: %v", requestsecurity.URLForLog(proxyURL), err)
		client, _ = netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{
			ResponseHeaderTimeout: defaultStreamOpenTimeout,
		}, "")
	}

	var resp stremioStreamResponse
	if err := getStremioJSON(ctx, client, streamResourceURL, &resp); err != nil {
		return resolvedStremioStream{}, fmt.Errorf("stremio: resolve stream: %w", err)
	}
	if stream, ok := playableStremioStream(resp.Streams, selectedIndex); ok {
		return maybeRouteStremioStreamThroughAddonRelay(ctx, client, streamResourceURL, stream), nil
	}
	return resolvedStremioStream{}, fmt.Errorf("stremio: no playable stream for %s", streamResourceURL)
}
