package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"novastream/internal/requestsecurity"
)

// relayLiveBody streams a live provider body (its own connection, or a joined shared upstream) to
// the client. The status waits for the first body bytes (see liveDirectFirstByteTimeout).
func (h *LiveHandler) relayLiveBody(w http.ResponseWriter, r *http.Request, body io.ReadCloser, contentType string, targetURL *url.URL, requestID uint64, requestStartedAt time.Time) {
	buf := make([]byte, 256*1024)
	firstN, firstErr := readFirstLiveChunk(body, buf, liveDirectFirstByteTimeout, func() { _ = body.Close() })
	if firstN == 0 {
		status := http.StatusBadGateway
		if errors.Is(firstErr, errLiveFirstByteTimeout) {
			status = http.StatusGatewayTimeout
		}
		log.Printf("[live-request] id=%d end mode=direct-proxy reason=no-first-byte status=%d error=%v elapsed=%s", requestID, status, firstErr, time.Since(requestStartedAt).Round(time.Millisecond))
		http.Error(w, "live stream sent no data", status)
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.Header().Set("Accept-Ranges", "none")
	w.WriteHeader(http.StatusOK)

	tracker := GetStreamTracker()
	streamID, bytesCounter, activityCounter := tracker.StartStream(r, targetURL.String(), 0, 0, 0)
	tracker.MarkStreamLive(streamID)
	defer tracker.EndStream(streamID)

	var total int64
	endReason := "upstream-eof"
	defer func() {
		log.Printf("[live-request] id=%d end mode=direct-proxy reason=%s bytes=%d elapsed=%s", requestID, endReason, total, time.Since(requestStartedAt).Round(time.Millisecond))
	}()
	for {
		n, readErr := firstN, firstErr
		if firstN > 0 {
			firstN, firstErr = 0, nil
		} else {
			n, readErr = body.Read(buf)
		}
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				endReason = "client-write-error"
				if !errors.Is(writeErr, context.Canceled) && !errors.Is(writeErr, io.EOF) && !isConnectionError(writeErr) {
					log.Printf("[live] proxied stream writer error for %q: %v", targetURL.String(), writeErr)
				}
				return
			}
			total += int64(n)
			atomic.StoreInt64(bytesCounter, total)
			atomic.StoreInt64(activityCounter, time.Now().UnixNano())
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				endReason = "upstream-read-error"
			}
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, context.Canceled) {
				log.Printf("[live] proxied stream reader error for %q: %v", targetURL.String(), readErr)
			}
			return
		}
	}
}

// audioTranscodingDisabled reports the server-wide "Disable Audio Transcoding" setting.
func (h *LiveHandler) audioTranscodingDisabled() bool {
	if h.cfgManager == nil {
		return false
	}
	settings, err := h.cfgManager.Load()
	return err == nil && settings.Transmux.DisableAudioTranscoding
}

// liveTransmuxOutput is the ffmpeg output half of the live transmux and its Content-Type.
// Fragmented MP4 is the default. A client may ask for MPEG-TS with container=ts: the tvOS
// engine keeps a live source's AVIO context seekable, and on a seekable fragmented MP4 the
// mov demuxer walks every fragment looking for an index before avformat_open_input returns,
// which on an endless live stream it never does (a Stremio HLS sports channel sat 21 s in
// open_input, missed the client's 25 s first-frame deadline and fell back to HLS). MPEG-TS
// has no index to look for.
func liveTransmuxOutput(r *http.Request) ([]string, string) {
	args := []string{
		"-c:v", "copy",
		"-c:a", "aac",
		"-ac", "2",
		"-b:a", "128k",
		"-ar", "48000",
	}
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("container")), "ts") {
		args = append(args, "-f", "mpegts", "pipe:1")
		return args, "video/mp2t"
	}
	args = append(args,
		"-movflags", "frag_keyframe+empty_moov+default_base_moof+omit_tfhd_offset",
		"-f", "mp4",
		"-reset_timestamps", "1",
		"pipe:1",
	)
	return args, "video/mp4"
}

func isNativeLiveStreamRequest(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("target")), "native")
}

func isWebLiveStreamRequest(r *http.Request) bool {
	target := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("target")))
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	return target == "web" || format == "mp4"
}

func (h *LiveHandler) resolveProxyURLForStream(r *http.Request, targetURL *url.URL) string {
	if h.cfgManager == nil {
		return ""
	}
	settings, err := h.cfgManager.Load()
	if err != nil {
		log.Printf("[live] failed to load settings for stream proxy resolution: %v", err)
		return ""
	}
	src := h.resolveProfileLiveSource(r, settings)
	targetHost := normalizeHost(targetURL.Scheme + "://" + targetURL.Host)
	for _, source := range resolvedLiveSources(src) {
		if strings.TrimSpace(source.ProxyURL) == "" {
			continue
		}
		if liveSourceMatchesStreamHost(source, targetHost) {
			return source.ProxyURL
		}
	}
	return strings.TrimSpace(src.ProxyURL)
}

func liveSourceMatchesStreamHost(source resolvedM3USource, targetHost string) bool {
	for _, rawURL := range []string{source.XtreamHost, source.PlaylistURL, source.ManifestURL} {
		if strings.TrimSpace(rawURL) == "" {
			continue
		}
		if normalizeHost(rawURL) == targetHost {
			return true
		}
	}
	return false
}

func (h *LiveHandler) parseRemoteURL(ctx context.Context, raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("missing url query parameter")
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil {
		return nil, errors.New("invalid playlist url")
	}

	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported url scheme %q", parsed.Scheme)
	}
	if err := requestsecurity.ValidateOutboundURL(ctx, parsed.String(), configuredProfileLiveHostPolicy(h.cfgManager, h.userSettingsSvc)); err != nil {
		return nil, errors.New("remote URL is not allowed")
	}

	return parsed, nil
}

func (h *LiveHandler) getCacheKey(playlistURL string) string {
	hash := sha256.Sum256([]byte(playlistURL))
	return hex.EncodeToString(hash[:])
}

func (h *LiveHandler) getCacheFilePath(key string) string {
	return filepath.Join(cacheDir, key+".m3u")
}

func (h *LiveHandler) getMetaFilePath(key string) string {
	return filepath.Join(cacheDir, key+".meta")
}

func (h *LiveHandler) getFromCache(key string) ([]byte, string, error) {
	h.cacheMu.RLock()
	defer h.cacheMu.RUnlock()

	cacheFile := h.getCacheFilePath(key)
	metaFile := h.getMetaFilePath(key)

	// Check if cache file exists and is not expired
	stat, err := os.Stat(cacheFile)
	if err != nil {
		return nil, "", err
	}

	// Check if cache is expired
	if time.Since(stat.ModTime()) > h.cacheTTL {
		return nil, "", errors.New("cache expired")
	}

	// Read cached playlist
	data, err := os.ReadFile(cacheFile)
	if err != nil {
		return nil, "", err
	}

	// Read content type from meta file
	contentType := playlistContentTypePlain
	if metaData, err := os.ReadFile(metaFile); err == nil {
		contentType = strings.TrimSpace(string(metaData))
	}

	return data, contentType, nil
}

func (h *LiveHandler) saveToCache(key string, data []byte, contentType string) error {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()

	// Ensure cache directory exists
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return fmt.Errorf("failed to create cache directory: %w", err)
	}

	cacheFile := h.getCacheFilePath(key)
	metaFile := h.getMetaFilePath(key)

	// Write playlist data
	if err := os.WriteFile(cacheFile, data, 0644); err != nil {
		return fmt.Errorf("failed to write cache file: %w", err)
	}

	// Write content type to meta file
	if err := os.WriteFile(metaFile, []byte(contentType), 0644); err != nil {
		log.Printf("[live] failed to write meta file: %v", err)
	}

	return nil
}

// ClearCache removes all cached playlists and marks the in-memory provider
// catalogues stale, forcing a fresh fetch on the next request.
func (h *LiveHandler) ClearCache(w http.ResponseWriter, r *http.Request) {
	if n := h.invalidateCatalogCaches(); n > 0 {
		log.Printf("[live] invalidated %d in-memory catalogue entries", n)
	}

	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()

	// Read all files in cache directory
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		if os.IsNotExist(err) {
			// Cache directory doesn't exist, nothing to clear
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok","cleared":0}`))
			return
		}
		http.Error(w, fmt.Sprintf(`{"error":"failed to read cache directory: %v"}`, err), http.StatusInternalServerError)
		return
	}

	cleared := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		// Only remove .m3u and .meta files
		if strings.HasSuffix(name, ".m3u") || strings.HasSuffix(name, ".meta") {
			path := filepath.Join(cacheDir, name)
			if err := os.Remove(path); err != nil {
				log.Printf("[live] failed to remove cache file %s: %v", name, err)
			} else {
				cleared++
			}
		}
	}

	log.Printf("[live] cleared %d cached playlist files", cleared)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"ok","cleared":%d}`, cleared)))
}

// m3uChannelNumber is an #EXTINF line's channel number: tvg-chno, or
// channel-number (HDHomeRun lineups), when it is a number such as "7" or
// "2.1".
func m3uChannelNumber(attributes map[string]string) string {
	for _, key := range []string{"tvg-chno", "channel-number"} {
		value := strings.TrimSpace(attributes[key])
		if _, err := strconv.ParseFloat(value, 64); err == nil && value[0] >= '0' && value[0] <= '9' {
			return value
		}
	}
	return ""
}

// parseM3UPlaylist parses an M3U playlist and returns a list of channels.
func parseM3UPlaylist(contents string) []LiveChannel {
	if strings.TrimSpace(contents) == "" {
		return nil
	}

	lines := strings.Split(contents, "\n")
	var channels []LiveChannel
	usedIDs := make(map[string]bool)

	assignID := func(baseID string) string {
		sanitized := strings.TrimSpace(baseID)
		if sanitized == "" {
			sanitized = "channel"
		}
		if !usedIDs[sanitized] {
			usedIDs[sanitized] = true
			return sanitized
		}
		suffix := 1
		candidate := fmt.Sprintf("%s-%d", sanitized, suffix)
		for usedIDs[candidate] {
			suffix++
			candidate = fmt.Sprintf("%s-%d", sanitized, suffix)
		}
		usedIDs[candidate] = true
		return candidate
	}

	var pending *LiveChannel
	var pendingAttributes map[string]string
	// Playlist-wide attributes on #EXTM3U (catch-up defaults).
	header := map[string]string{}
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTM3U") {
			for _, match := range attributeRegex.FindAllStringSubmatch(line, -1) {
				if len(match) == 3 {
					header[strings.ToLower(match[1])] = match[2]
				}
			}
			continue
		}

		if strings.HasPrefix(line, "#EXTINF") {
			parts := strings.SplitN(line, "#EXTINF:", 2)
			if len(parts) < 2 {
				pending = nil
				continue
			}

			metaAndName := parts[1]
			metadataPart, namePart := splitM3ULine(metaAndName)

			attributes := make(map[string]string)
			matches := attributeRegex.FindAllStringSubmatch(metadataPart, -1)
			for _, match := range matches {
				if len(match) == 3 {
					attributes[strings.ToLower(match[1])] = match[2]
				}
			}

			name := strings.TrimSpace(namePart)
			if name == "" {
				name = strings.TrimSpace(attributes["tvg-name"])
			}
			if name == "" {
				name = "Channel"
			}

			idFallbackSource := strings.TrimSpace(attributes["tvg-id"])
			if idFallbackSource == "" {
				idFallbackSource = name
			}
			if idFallbackSource == "" {
				idFallbackSource = fmt.Sprintf("channel-%d", len(channels)+1)
			}

			pending = &LiveChannel{
				ID:          idFallbackSource,
				Name:        name,
				Logo:        strings.TrimSpace(attributes["tvg-logo"]),
				Group:       strings.TrimSpace(attributes["group-title"]),
				TvgID:       strings.TrimSpace(attributes["tvg-id"]),
				TvgName:     strings.TrimSpace(attributes["tvg-name"]),
				TvgLanguage: strings.TrimSpace(attributes["tvg-language"]),
				Number:      m3uChannelNumber(attributes),
			}
			pendingAttributes = attributes
			continue
		}

		if strings.HasPrefix(line, "#") {
			continue
		}

		if pending != nil {
			assignedID := assignID(pending.ID)
			if pending.Name == "" {
				pending.Name = assignedID
			}
			pending.ID = assignedID
			pending.URL = line
			pending.Catchup, pending.catchupSource = m3uCatchup(pendingAttributes, header, line)
			channels = append(channels, *pending)
			pending = nil
		}
	}

	return channels
}
